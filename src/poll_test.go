package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeRouter implements just enough of the VyOS HTTP API to drive the
// dashboard: GET /info, POST /show and POST /ping. Any other endpoint - in
// particular every write endpoint - fails the test, which makes this an
// executable guard for the read-only promise of the dashboard.
type fakeRouter struct {
	t         *testing.T
	version   string
	host      string
	vrrp      string
	routes    string
	leases    string
	conntrack string
	wireguard string
	counters  string // answered for any "interfaces ethernet|wireguard <dev>"
	peers     string // answered for any "interfaces wireguard <dev> peers"
	summary   string // answered for any "interfaces wireguard <dev> summary"
	// summaryErr makes the summary command answer `success: false`, like a
	// VyOS release that does not have the subcommand.
	summaryErr bool
	pingOut    string
	key        string

	mutex sync.Mutex // guards the mutable fields and the recorded paths
	extra map[string]string

	paths []string
	pings []string
}

// setCounters replaces the counters answered for interface commands.
func (f *fakeRouter) setCounters(counters string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.counters = counters
}

func (f *fakeRouter) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mutex.Lock()
		defer f.mutex.Unlock()
		f.paths = append(f.paths, r.URL.Path)
		if r.URL.Path != "/info" && r.URL.Path != "/show" && r.URL.Path != "/ping" {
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
		if r.URL.Path == "/ping" {
			var req struct {
				Op   string `json:"op"`
				Host string `json:"host"`
			}
			if err := json.Unmarshal([]byte(r.PostFormValue("data")), &req); err != nil {
				f.t.Errorf("malformed ping payload %q: %v", r.PostFormValue("data"), err)
			}
			if req.Op != "ping" {
				f.t.Errorf("unexpected ping op %q", req.Op)
			}
			f.pings = append(f.pings, req.Host)
			writeEnvelope(f.t, w, f.pingOut)
			return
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
		if f.summaryErr && strings.HasSuffix(cmd, " summary") {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "Invalid command", "data": nil}); err != nil {
				f.t.Errorf("could not encode the fake error: %v", err)
			}
			return
		}
		out, ok := map[string]string{
			"ip route":             f.routes,
			"vrrp":                 showVrrpFor(f.vrrp),
			"dhcp server leases":   f.leases,
			"conntrack table ipv4": f.conntrack,
			"interfaces":           showInterfaces,
			"interfaces wireguard": f.wireguard,
		}[cmd]
		if !ok {
			out, ok = f.extra[cmd]
		}
		if !ok {
			// Generic interface counters and peers, so a config with
			// interfaces does not need a fixture per device.
			switch {
			case strings.HasPrefix(cmd, "interfaces ethernet "):
				out, ok = f.counters, true
			case strings.HasPrefix(cmd, "interfaces wireguard ") && strings.HasSuffix(cmd, " peers"):
				out, ok = f.peers, true
			case strings.HasPrefix(cmd, "interfaces wireguard ") && strings.HasSuffix(cmd, " summary"):
				out, ok = f.summary, true
			case strings.HasPrefix(cmd, "interfaces wireguard "):
				out, ok = f.counters, true
			}
		}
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
	first := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		leases: dhcpLeaseTable, conntrack: conntrackTableText,
		// The router in MASTER state holds the LAN and uses the preferred
		// uplink through a /1 pair.
		routes: "K>* 0.0.0.0/1 [0/1] via 198.51.100.1, eth1, 09:21:05\n" +
			"K>* 128.0.0.0/1 [0/1] via 198.51.100.1, eth1, 09:21:05\n" +
			"C>* 192.0.2.0/24 is directly connected, eth0, 3d04h12m\n",
	}
	second := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge2", key: "key2", vrrp: "BACKUP",
		// The BACKUP router has no leases and no LAN flows of its own.
		routes: "K>* 0.0.0.0/0 [0/11] via 203.0.113.1, eth0, 1d02h03m\n" +
			"C>* 192.0.2.0/24 is directly connected, eth0, 3d04h12m\n",
	}
	s1 := httptest.NewServer(first.handler())
	defer s1.Close()
	s2 := httptest.NewServer(second.handler())
	defer s2.Close()

	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_ROUTERS":
			return `[{"name":"` + router1Name + `","url":"` + s1.URL + `","key":"key1"},` +
				`{"name":"` + router2Name + `","url":"` + s2.URL + `","key":"key2"}]`
		case "VYOS_UPLINKS":
			return testUplinks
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
		t.Fatalf("first router not read: %+v", prim)
	}
	if prim.Name != router1Name || prim.Version != "VyOS 2026.11" || prim.Hostname != "vyos-edge1" || prim.Vrrp != "MASTER" {
		t.Fatalf("unexpected first router: %+v", prim)
	}
	if sec.Vrrp != "BACKUP" || sec.Wan == nil || sec.Wan.Name != uplinkSecondaryLabel {
		t.Fatalf("unexpected second router: %+v", sec)
	}
	if prim.Wan == nil || prim.Wan.Name != uplinkPrimaryLabel || prim.Wan.Prefix != "0.0.0.0/1" ||
		prim.Wan.NextHop != uplinkPrimaryNextHop || prim.Wan.Interface != "eth1" || !prim.Wan.AgeKnown ||
		prim.Wan.RouteAgeSeconds != 9*3600+21*60+5 {
		t.Fatalf("unexpected WAN of the first router: %+v", prim.Wan)
	}

	// The MASTER router carries the traffic -> its uplink is the active one.
	if status.ActiveWan == nil || status.ActiveWan.Name != uplinkPrimaryLabel || status.ActiveWan.Router != router1Name {
		t.Fatalf("unexpected active WAN: %+v", status.ActiveWan)
	}
	if status.LastSwitch != nil {
		t.Fatalf("the first poll is not a failover: %+v", status.LastSwitch)
	}
	if len(status.History) != 1 || status.History[0].To != uplinkPrimaryLabel || status.History[0].From != "" {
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
	if top.IP != "192.0.2.101" || top.Hostname != "phone" || top.Flows != 2 ||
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
		t.Fatalf("expected 3 flows on the first router, got %d", prim.Flows)
	}

	// The read-only promise: only /info, /show and /ping were ever called.
	for _, f := range []*fakeRouter{first, second} {
		if len(f.paths) == 0 {
			t.Fatal("no request recorded")
		}
		for _, p := range f.paths {
			if p != "/info" && p != "/show" && p != "/ping" {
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
