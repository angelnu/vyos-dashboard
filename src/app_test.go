package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/foltik/vyos-client-go/client"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_PRIMARY_URL":
			return "https://192.168.2.3"
		case "VYOS_PRIMARY_KEY":
			return "secret"
		case "VYOS_SECONDARY_URL":
			return "https://192.168.2.4"
		case "VYOS_SECONDARY_KEY":
			return "secret"
		case "DATA_DIR":
			return t.TempDir()
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg := testConfig(t)
	if cfg.PrimaryWanNextHop != defaultPrimaryWanNextHop || cfg.SecondaryWanNextHop != defaultSecondaryWanNextHop {
		t.Fatalf("unexpected uplink next-hops: %+v", cfg)
	}
	if cfg.PollInterval != defaultPollInterval || cfg.ListenAddr != defaultListenAddr {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.Routers()) != 2 {
		t.Fatalf("expected 2 routers, got %d", len(cfg.Routers()))
	}
	if got := cfg.WanName("192.168.63.1"); got != wan1Name {
		t.Fatalf("WanName(primary uplink) = %q, want %q", got, wan1Name)
	}
	if got := cfg.WanName("192.168.62.1"); got != wan2Name {
		t.Fatalf("WanName(secondary uplink) = %q, want %q", got, wan2Name)
	}
	if got := cfg.WanName("10.0.0.1"); got != "unknown 10.0.0.1" {
		t.Fatalf("unknown next-hop = %q", got)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"no router":     {},
		"missing key":   {"VYOS_PRIMARY_URL": "https://192.168.2.3"},
		"missing url":   {"VYOS_PRIMARY_KEY": "secret"},
		"bad interval":  {"VYOS_PRIMARY_URL": "u", "VYOS_PRIMARY_KEY": "k", "POLL_INTERVAL": "soon"},
		"tiny interval": {"VYOS_PRIMARY_URL": "u", "VYOS_PRIMARY_KEY": "k", "POLL_INTERVAL": "10ms"},
		"same nexthop": {
			"VYOS_PRIMARY_URL": "u", "VYOS_PRIMARY_KEY": "k",
			"VYOS_PRIMARY_WAN_NEXTHOP": "10.0.0.1", "VYOS_SECONDARY_WAN_NEXTHOP": "10.0.0.1",
		},
	}
	for name, env := range cases {
		if _, err := LoadConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestLoadConfigSingleRouterAndInterval(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "VYOS_SECONDARY_URL":
			return "https://192.168.2.4"
		case "VYOS_SECONDARY_KEY":
			return "secret"
		case "POLL_INTERVAL":
			return "45s"
		case "LISTEN_ADDR":
			return "127.0.0.1:9999"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Routers()) != 1 || cfg.Routers()[0].Name != "secondary" {
		t.Fatalf("unexpected routers: %+v", cfg.Routers())
	}
	if cfg.PollInterval != 45*time.Second || cfg.ListenAddr != "127.0.0.1:9999" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func snapWith(name string, vrrp string, wan *route) routerSnapshot {
	return routerSnapshot{
		name:     name,
		url:      "https://" + name,
		ok:       true,
		info:     &client.Info{Version: "VyOS 2026.11", Hostname: name + "-router"},
		vrrp:     vrrpStatus{State: vrrp},
		wan:      wan,
		polledAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC),
	}
}

func wanRoute(prefix, nextHop, iface string, age time.Duration) *route {
	return &route{Prefix: prefix, NextHop: nextHop, Interface: iface, Protocol: "K", Selected: true, Fib: true, Age: age, HasAge: true}
}

func TestBuildStatusPicksMasterWanAndRecordsSwitch(t *testing.T) {
	cfg := testConfig(t)
	app := &App{cfg: cfg}
	now := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)

	status := app.buildStatus([]routerSnapshot{
		snapWith("primary", "BACKUP", wanRoute("0.0.0.0/1", "192.168.62.1", "eth0", 90*time.Minute)),
		snapWith("secondary", "MASTER", wanRoute("0.0.0.0/0", "192.168.63.1", "eth1", 2*time.Minute)),
	}, now)

	if status.ActiveWan == nil {
		t.Fatal("no active WAN")
	}
	if status.ActiveWan.Name != wan1Name || status.ActiveWan.Router != "secondary" {
		t.Fatalf("the MASTER router's uplink must win: %+v", status.ActiveWan)
	}
	if status.ActiveWan.RouteAgeSeconds != 120 || !status.ActiveWan.AgeKnown {
		t.Fatalf("unexpected route age: %+v", status.ActiveWan)
	}
	if status.LastSwitch != nil {
		t.Fatalf("the first observation is not a failover: %+v", status.LastSwitch)
	}
	if len(status.History) != 1 || status.History[0].From != "" || status.History[0].To != wan1Name {
		t.Fatalf("unexpected initial history: %+v", status.History)
	}

	// The MASTER switches to the secondary uplink -> one failover event.
	status = app.buildStatus([]routerSnapshot{
		snapWith("primary", "BACKUP", wanRoute("0.0.0.0/1", "192.168.62.1", "eth0", 90*time.Minute)),
		snapWith("secondary", "MASTER", wanRoute("0.0.0.0/0", "192.168.62.1", "eth0", 5*time.Second)),
	}, now.Add(time.Minute))

	if status.LastSwitch == nil || status.LastSwitch.From != wan1Name || status.LastSwitch.To != wan2Name {
		t.Fatalf("failover not recorded: %+v", status.LastSwitch)
	}
	if len(status.History) != 2 || status.History[0].To != wan2Name || status.History[1].To != wan1Name {
		t.Fatalf("history must be newest first: %+v", status.History)
	}

	// No change -> no new event.
	status = app.buildStatus([]routerSnapshot{
		snapWith("primary", "BACKUP", wanRoute("0.0.0.0/1", "192.168.62.1", "eth0", 90*time.Minute)),
		snapWith("secondary", "MASTER", wanRoute("0.0.0.0/0", "192.168.62.1", "eth0", 25*time.Second)),
	}, now.Add(2*time.Minute))
	if len(status.History) != 2 {
		t.Fatalf("a steady state must not add history: %+v", status.History)
	}
	if status.LastSwitch.To != wan2Name {
		t.Fatalf("unexpected last switch: %+v", status.LastSwitch)
	}
}

func TestFailoverHistoryPersisted(t *testing.T) {
	cfg := testConfig(t)
	app := &App{cfg: cfg}
	now := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	app.buildStatus([]routerSnapshot{snapWith("primary", "MASTER", wanRoute("0.0.0.0/0", "192.168.63.1", "eth1", time.Minute))}, now)
	app.buildStatus([]routerSnapshot{snapWith("primary", "MASTER", wanRoute("0.0.0.0/0", "192.168.62.1", "eth0", time.Second))}, now.Add(time.Minute))

	file := cfg.DataFile()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("history file was not written: %v", err)
	}

	restarted := &App{cfg: cfg}
	if err := restarted.loadHistory(file); err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(restarted.history) != 2 || restarted.currentWan != wan2Name {
		t.Fatalf("history not restored: %+v (%s)", restarted.history, restarted.currentWan)
	}
	// The restored state must not produce a spurious failover event.
	event := restarted.observeWan(&WanState{Name: wan2Name, Router: "primary"}, now)
	if event != nil {
		t.Fatalf("spurious failover after restart: %+v", event)
	}
}

func TestMergeClients(t *testing.T) {
	merged := mergeClients([]ClientView{
		{IP: "192.168.2.101", Hostname: "phone", MAC: "00:11:22:33:44:55", Leased: true, Flows: 2, OrigBytes: 510, Protocols: []ProtoCount{{Protocol: "tcp", Count: 1}}},
		{IP: "192.168.2.101", Flows: 1, OrigBytes: 100, Protocols: []ProtoCount{{Protocol: "tcp", Count: 1}, {Protocol: "udp", Count: 1}}},
		{IP: "192.168.2.150", Flows: 5, OrigBytes: 900},
	})
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged clients, got %d: %+v", len(merged), merged)
	}
	if merged[0].IP != "192.168.2.150" {
		t.Fatalf("clients must be sorted by traffic: %+v", merged)
	}
	if merged[1].Flows != 3 || merged[1].OrigBytes != 610 || merged[1].Hostname != "phone" || !merged[1].Leased {
		t.Fatalf("unexpected merge result: %+v", merged[1])
	}
	if len(merged[1].Protocols) != 2 || merged[1].Protocols[0].Count != 2 {
		t.Fatalf("unexpected protocol merge: %+v", merged[1].Protocols)
	}
}

func TestHandlers(t *testing.T) {
	cfg := testConfig(t)
	// Fail fast: the routers are not reachable in a unit test.
	cfg.Primary.URL = "http://127.0.0.1:1"
	cfg.Secondary.URL = "http://127.0.0.1:1"
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	handler := app.routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz = %d", rec.Code)
	}

	// Before the first poll: readyz is 503, the status still answers.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before the first poll = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/status = %d", rec.Code)
	}
	var status StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("status is not valid json: %v", err)
	}
	if status.Ready || status.PollInterval != defaultPollInterval.String() {
		t.Fatalf("unexpected status: %+v", status)
	}

	// The dashboard itself and its assets are served from the embedded files.
	for _, path := range []string{"/", "/static/app.js", "/static/style.css"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("%s = %d (%d bytes)", path, rec.Code, rec.Body.Len())
		}
	}

	// After a poll the status is published and the probes are green.
	app.pollOnce(t.Context())
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz after the first poll = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("status is not valid json: %v", err)
	}
	if !status.Ready || len(status.Routers) != 2 {
		t.Fatalf("unexpected status after the poll: %+v", status)
	}
	// The routers are unreachable in the test -> they are reported as errors.
	if status.Routers[0].OK || status.Routers[0].Error == "" {
		t.Fatalf("expected the unreachable router to be reported: %+v", status.Routers[0])
	}
}

func TestDataFileHandling(t *testing.T) {
	cfg := testConfig(t)
	cfg.DataDir = ""
	if cfg.DataFile() != "" {
		t.Fatalf("DataFile() = %q, want empty", cfg.DataFile())
	}
	cfg.DataDir = "/var/lib/vyos-dashboard/"
	if got, want := cfg.DataFile(), filepath.Join("/var/lib/vyos-dashboard", "failover-history.json"); got != want {
		t.Fatalf("DataFile() = %q, want %q", got, want)
	}
}
