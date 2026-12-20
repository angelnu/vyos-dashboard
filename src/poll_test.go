package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeRouter implements just enough of the VyOS HTTP API to drive the
// dashboard: GET /info and POST /show. Any other endpoint - in particular every
// write endpoint - fails the test, which makes this an executable guard for the
// read-only promise of the dashboard.
type fakeRouter struct {
	t         *testing.T
	version   string
	host      string
	vrrp      string
	routes    string
	leases    string
	conntrack string
	key       string
	paths     []string
}

func (f *fakeRouter) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.URL.Path)
		if r.URL.Path != "/info" && r.URL.Path != "/show" {
			f.t.Errorf("read-only violation: the dashboard called %s", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/info" {
			writeEnvelope(f.t, w, map[string]any{"version": f.version, "hostname": f.host, "banner": "BANNER"})
			return
		}
		if got := r.PostFormValue("key"); got != f.key {
			f.t.Errorf("api key not sent: got %q", got)
		}
		var req struct {
			Op   string   `json:"op"`
			Path []string `json:"path"`
		}
		if err := json.Unmarshal([]byte(r.PostFormValue("data")), &req); err != nil {
			f.t.Errorf("malformed request payload %q: %v", r.PostFormValue("data"), err)
		}
		if req.Op != "show" {
			f.t.Errorf("unexpected op %q - the dashboard must only run show commands", req.Op)
		}
		cmd := strings.Join(req.Path, " ")
		out, ok := map[string]string{
			"ip route":             f.routes,
			"vrrp":                 showVrrpFor(f.vrrp),
			"dhcp server leases":   f.leases,
			"conntrack table ipv4": f.conntrack,
			"interfaces":           showInterfaces,
		}[cmd]
		if !ok {
			f.t.Errorf("unexpected show command: %q", cmd)
		}
		writeEnvelope(f.t, w, out)
	}
}

func showVrrpFor(state string) string {
	return textTable(
		[]string{"Name", "Interface", "VRID", "State", "Priority", "Last Transition"},
		[][]string{{"LAN", "eth0", "1", state, "200", "1d 02h 03m 04s"}},
	)
}

func writeEnvelope(t *testing.T, w http.ResponseWriter, data any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data}); err != nil {
		t.Errorf("could not encode the fake response: %v", err)
	}
}

func TestPollOnceEndToEnd(t *testing.T) {
	primary := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-primary", key: "primary-key", vrrp: "MASTER",
		leases: dhcpLeaseTable, conntrack: conntrackTableText,
		// The primary holds the LAN and uses the WAN1 uplink through a /1 pair.
		routes: "K>* 0.0.0.0/1 [0/1] via 192.168.63.1, eth1, 09:21:05\n" +
			"K>* 128.0.0.0/1 [0/1] via 192.168.63.1, eth1, 09:21:05\n" +
			"C>* 192.168.2.0/24 is directly connected, eth0, 3d04h12m\n",
	}
	secondary := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-secondary", key: "secondary-key", vrrp: "BACKUP",
		// The BACKUP router has no leases and no LAN flows of its own.
		routes: "K>* 0.0.0.0/0 [0/11] via 192.168.62.1, eth0, 1d02h03m\n" +
			"C>* 192.168.2.0/24 is directly connected, eth0, 3d04h12m\n",
	}
	s1 := httptest.NewServer(primary.handler())
	defer s1.Close()
	s2 := httptest.NewServer(secondary.handler())
	defer s2.Close()

	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_PRIMARY_URL":
			return s1.URL
		case "VYOS_PRIMARY_KEY":
			return "primary-key"
		case "VYOS_SECONDARY_URL":
			return s2.URL
		case "VYOS_SECONDARY_KEY":
			return "secondary-key"
		case "DATA_DIR":
			return t.TempDir()
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	app.pollOnce(t.Context())

	status, ready := app.Snapshot()
	if !ready || status == nil {
		t.Fatal("no status after the poll")
	}

	if len(status.Routers) != 2 {
		t.Fatalf("expected 2 routers, got %d", len(status.Routers))
	}
	prim, sec := status.Routers[0], status.Routers[1]
	if !prim.OK || prim.Error != "" {
		t.Fatalf("primary router not read: %+v", prim)
	}
	if prim.Version != "VyOS 2026.11" || prim.Hostname != "vyos-primary" || prim.Vrrp != "MASTER" {
		t.Fatalf("unexpected primary router: %+v", prim)
	}
	if sec.Vrrp != "BACKUP" || sec.Wan == nil || sec.Wan.Name != wan2Name {
		t.Fatalf("unexpected secondary router: %+v", sec)
	}
	if prim.Wan == nil || prim.Wan.Name != wan1Name || prim.Wan.Prefix != "0.0.0.0/1" ||
		prim.Wan.NextHop != "192.168.63.1" || prim.Wan.Interface != "eth1" || !prim.Wan.AgeKnown ||
		prim.Wan.RouteAgeSeconds != 9*3600+21*60+5 {
		t.Fatalf("unexpected primary WAN: %+v", prim.Wan)
	}

	// The MASTER router carries the traffic -> its uplink is the active one.
	if status.ActiveWan == nil || status.ActiveWan.Name != wan1Name || status.ActiveWan.Router != "primary" {
		t.Fatalf("unexpected active WAN: %+v", status.ActiveWan)
	}
	if status.LastSwitch != nil {
		t.Fatalf("the first poll is not a failover: %+v", status.LastSwitch)
	}
	if len(status.History) != 1 || status.History[0].To != wan1Name || status.History[0].From != "" {
		t.Fatalf("unexpected history: %+v", status.History)
	}

	// Clients: two DHCP leases with conntrack traffic, none of the routers
	// reported a byte accounting disabled state.
	if len(status.Clients) != 2 {
		t.Fatalf("expected 2 clients, got %d: %+v", len(status.Clients), status.Clients)
	}
	if !status.BytesAccounted {
		t.Fatal("byte counters should be reported as accounted")
	}
	top := status.Clients[0]
	if top.IP != "192.168.2.101" || top.Hostname != "phone" || top.Flows != 2 ||
		top.OrigBytes != 510 || top.ReplyBytes != 470 || len(top.Protocols) != 2 {
		t.Fatalf("unexpected client: %+v", top)
	}

	// Interfaces: the interface list and the cumulative counters.
	if len(prim.Interfaces) != 3 {
		t.Fatalf("expected 3 interfaces, got %d: %+v", len(prim.Interfaces), prim.Interfaces)
	}
	var eth0 *InterfaceView
	for i := range prim.Interfaces {
		if prim.Interfaces[i].Name == "eth0" {
			eth0 = &prim.Interfaces[i]
		}
	}
	if eth0 == nil || !eth0.Up || eth0.RxBytes != 1407493099 || eth0.TxBytes != 998877665 {
		t.Fatalf("unexpected eth0: %+v", eth0)
	}
	if prim.Flows != 3 {
		t.Fatalf("expected 3 flows on the primary, got %d", prim.Flows)
	}

	// The read-only promise: only /info and /show were ever called.
	for _, f := range []*fakeRouter{primary, secondary} {
		if len(f.paths) == 0 {
			t.Fatal("no request recorded")
		}
		for _, p := range f.paths {
			if p != "/info" && p != "/show" {
				t.Fatalf("unexpected endpoint called: %s", p)
			}
		}
	}

	// A second poll with the same data must not add a failover event.
	app.pollOnce(t.Context())
	status, _ = app.Snapshot()
	if len(status.History) != 1 {
		t.Fatalf("steady state must not add history: %+v", status.History)
	}
}
