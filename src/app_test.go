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

// The fixtures model a network with two routers and two uplinks, using the
// RFC 5737 documentation addresses: edge1 holds the LAN, edge2 is the one that
// can take over.
const (
	router1Name = "edge1"
	router2Name = "edge2"

	uplinkPrimaryNextHop   = "198.51.100.1"
	uplinkSecondaryNextHop = "203.0.113.1"
	uplinkPrimaryLabel     = "primary"
	uplinkSecondaryLabel   = "secondary"
)

var testRouters = `[{"name":"` + router1Name + `","url":"https://192.0.2.1","key":"key1"},` +
	`{"name":"` + router2Name + `","url":"https://192.0.2.2","key":"key2"}]`

var testUplinks = `[{"nextHop":"` + uplinkPrimaryNextHop + `","label":"` + uplinkPrimaryLabel + `"},` +
	`{"nextHop":"` + uplinkSecondaryNextHop + `","label":"` + uplinkSecondaryLabel + `"}]`

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_ROUTERS":
			return testRouters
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
	return cfg
}

func TestLoadConfig(t *testing.T) {
	cfg := testConfig(t)
	if len(cfg.Routers) != 2 || cfg.Routers[0].Name != router1Name || cfg.Routers[1].URL != "https://192.0.2.2" {
		t.Fatalf("unexpected routers: %+v", cfg.Routers)
	}
	if len(cfg.Uplinks) != 2 || cfg.Uplinks[0].NextHop != uplinkPrimaryNextHop || cfg.Uplinks[1].Label != uplinkSecondaryLabel {
		t.Fatalf("unexpected uplinks: %+v", cfg.Uplinks)
	}
	if cfg.PollInterval != defaultPollInterval || cfg.ListenAddr != defaultListenAddr {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if got := cfg.UplinkLabel(uplinkPrimaryNextHop); got != uplinkPrimaryLabel {
		t.Fatalf("UplinkLabel(primary uplink) = %q, want %q", got, uplinkPrimaryLabel)
	}
	if got := cfg.UplinkLabel(uplinkSecondaryNextHop); got != uplinkSecondaryLabel {
		t.Fatalf("UplinkLabel(secondary uplink) = %q, want %q", got, uplinkSecondaryLabel)
	}
	if got := cfg.UplinkLabel("192.0.2.250"); got != "unknown 192.0.2.250" {
		t.Fatalf("unknown next-hop = %q", got)
	}
	if got := cfg.UplinkLabel(""); got != unknownLabel {
		t.Fatalf("unset next-hop = %q, want %q", got, unknownLabel)
	}
}

func TestLoadConfigDefaultsOfNamesAndLabels(t *testing.T) {
	// Routers without a name are numbered. An uplink without an explicit
	// label keeps it empty at load time (the dashboard resolves it per poll
	// from the interface description); Config.UplinkLabel still answers with
	// the next-hop address for it.
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "VYOS_ROUTERS":
			return `[{"url":"https://192.0.2.1","key":"k1"},{"url":"https://192.0.2.2","key":"k2"}]`
		case "VYOS_UPLINKS":
			return `[{"nextHop":"198.51.100.1","label":"uplink"},{"nextHop":"203.0.113.1"}]`
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Routers[0].Name != "router1" || cfg.Routers[1].Name != "router2" {
		t.Fatalf("unexpected default router names: %+v", cfg.Routers)
	}
	// The omitted label stays empty at load time - the dashboard resolves it
	// per poll; Config.UplinkLabel answers with the next-hop.
	if cfg.Uplinks[1].Label != "" {
		t.Fatalf("an omitted label must stay empty: %+v", cfg.Uplinks[1])
	}
	if got := cfg.UplinkLabel("198.51.100.1"); got != "uplink" {
		t.Fatalf("labelled uplink = %q", got)
	}
	if got := cfg.UplinkLabel("203.0.113.1"); got != "203.0.113.1" {
		t.Fatalf("uplink without a label = %q, want its next-hop address", got)
	}
}

func TestLoadConfigWithoutUplinks(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		if k == "VYOS_ROUTERS" {
			return `[{"url":"https://192.0.2.1","key":"k1"}]`
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Uplinks) != 0 {
		t.Fatalf("expected no uplinks, got %+v", cfg.Uplinks)
	}
	if got := cfg.UplinkLabel("198.51.100.1"); got != "198.51.100.1" {
		t.Fatalf("uplink label without configuration = %q, want the next-hop address", got)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"no router":            {},
		"empty router list":    {"VYOS_ROUTERS": "[]"},
		"routers not json":     {"VYOS_ROUTERS": "https://192.0.2.1"},
		"router without key":   {"VYOS_ROUTERS": `[{"name":"edge1","url":"https://192.0.2.1"}]`},
		"router without url":   {"VYOS_ROUTERS": `[{"name":"edge1","key":"key1"}]`},
		"duplicate router":     {"VYOS_ROUTERS": `[{"name":"edge1","url":"u","key":"k"},{"name":"edge1","url":"u","key":"k"}]`},
		"unknown router field": {"VYOS_ROUTERS": `[{"name":"edge1","url":"u","key":"k","host":"edge1"}]`},
		"uplinks not json":     {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_UPLINKS": "198.51.100.1"},
		"uplink without hop":   {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_UPLINKS": `[{"label":"primary"}]`},
		"duplicate next-hop":   {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_UPLINKS": `[{"nextHop":"198.51.100.1"},{"nextHop":"198.51.100.1","label":"other"}]`},
		"unknown uplink field": {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_UPLINKS": `[{"nextHop":"198.51.100.1","ip":"eth1"}]`},
		"wireguard not json":   {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_WIREGUARD": "wg01"},
		"wireguard empty name": {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_WIREGUARD": `[""]`},
		"wireguard duplicate":  {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "VYOS_WIREGUARD": `["wg01","wg01"]`},
		"bad interval":         {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "POLL_INTERVAL": "soon"},
		"tiny interval":        {"VYOS_ROUTERS": `[{"url":"u","key":"k"}]`, "POLL_INTERVAL": "10ms"},
	}
	for name, env := range cases {
		if _, err := LoadConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestLoadConfigUplinkExtrasAndWireguard(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "VYOS_ROUTERS":
			return `[{"url":"https://192.0.2.1","key":"k1"}]`
		case "VYOS_UPLINKS":
			// The first uplink uses the defaults (pingTarget = nextHop), the
			// second overrides everything.
			return `[{"nextHop":"198.51.100.1","label":"primary","interface":"eth1"},` +
				`{"nextHop":"203.0.113.1","label":"secondary","interface":"eth0.2","pingTarget":"192.0.2.9"}]`
		case "VYOS_WIREGUARD":
			return `["wg01"]`
		case "DATA_DIR":
			return "/data"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Uplinks[0].Interface != "eth1" || cfg.Uplinks[0].PingTarget != "198.51.100.1" {
		t.Fatalf("uplink defaults wrong: %+v", cfg.Uplinks[0])
	}
	if cfg.Uplinks[1].Interface != "eth0.2" || cfg.Uplinks[1].UplinkPingTarget() != "192.0.2.9" {
		t.Fatalf("uplink override wrong: %+v", cfg.Uplinks[1])
	}
	if len(cfg.Wireguard) != 1 || cfg.Wireguard[0] != "wg01" {
		t.Fatalf("wireguard config wrong: %+v", cfg.Wireguard)
	}
	if got, want := cfg.SampleFile(), filepath.Join(cfg.DataDir, "samples.json"); got != want {
		t.Fatalf("SampleFile() = %q, want %q", got, want)
	}
}

func TestLoadConfigSingleRouterAndInterval(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "VYOS_ROUTERS":
			return `[{"name":"edge2","url":"https://192.0.2.2","key":"key2"}]`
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
	if len(cfg.Routers) != 1 || cfg.Routers[0].Name != "edge2" {
		t.Fatalf("unexpected routers: %+v", cfg.Routers)
	}
	if cfg.PollInterval != 45*time.Second || cfg.ListenAddr != "127.0.0.1:9999" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if got := cfg.UplinkLabel("198.51.100.1"); got != "198.51.100.1" {
		t.Fatalf("uplink label without configuration = %q", got)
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
		snapWith(router1Name, "BACKUP", wanRoute("0.0.0.0/1", uplinkSecondaryNextHop, "eth0", 90*time.Minute)),
		snapWith(router2Name, "MASTER", wanRoute("0.0.0.0/0", uplinkPrimaryNextHop, "eth1", 2*time.Minute)),
	}, now)

	if status.ActiveWan == nil {
		t.Fatal("no active WAN")
	}
	if status.ActiveWan.Name != uplinkPrimaryLabel || status.ActiveWan.Router != router2Name {
		t.Fatalf("the MASTER router's uplink must win: %+v", status.ActiveWan)
	}
	if status.ActiveWan.RouteAgeSeconds != 120 || !status.ActiveWan.AgeKnown {
		t.Fatalf("unexpected route age: %+v", status.ActiveWan)
	}
	if status.LastSwitch != nil {
		t.Fatalf("the first observation is not a failover: %+v", status.LastSwitch)
	}
	if len(status.History) != 1 || status.History[0].From != "" || status.History[0].To != uplinkPrimaryLabel {
		t.Fatalf("unexpected initial history: %+v", status.History)
	}

	// The MASTER switches to the secondary uplink -> one failover event.
	status = app.buildStatus([]routerSnapshot{
		snapWith(router1Name, "BACKUP", wanRoute("0.0.0.0/1", uplinkSecondaryNextHop, "eth0", 90*time.Minute)),
		snapWith(router2Name, "MASTER", wanRoute("0.0.0.0/0", uplinkSecondaryNextHop, "eth0", 5*time.Second)),
	}, now.Add(time.Minute))

	if status.LastSwitch == nil || status.LastSwitch.From != uplinkPrimaryLabel || status.LastSwitch.To != uplinkSecondaryLabel {
		t.Fatalf("failover not recorded: %+v", status.LastSwitch)
	}
	if len(status.History) != 2 || status.History[0].To != uplinkSecondaryLabel || status.History[1].To != uplinkPrimaryLabel {
		t.Fatalf("history must be newest first: %+v", status.History)
	}

	// No change -> no new event.
	status = app.buildStatus([]routerSnapshot{
		snapWith(router1Name, "BACKUP", wanRoute("0.0.0.0/1", uplinkSecondaryNextHop, "eth0", 90*time.Minute)),
		snapWith(router2Name, "MASTER", wanRoute("0.0.0.0/0", uplinkSecondaryNextHop, "eth0", 25*time.Second)),
	}, now.Add(2*time.Minute))
	if len(status.History) != 2 {
		t.Fatalf("a steady state must not add history: %+v", status.History)
	}
	if status.LastSwitch.To != uplinkSecondaryLabel {
		t.Fatalf("unexpected last switch: %+v", status.LastSwitch)
	}
}

func TestResolveUplinksPrecedence(t *testing.T) {
	// The display label of an uplink: the explicit label wins, then the
	// description of its interface as reported by `show interfaces`, then the
	// next-hop address.
	cfg := Config{Uplinks: []Uplink{
		{NextHop: "198.51.100.1", Label: "explicit", Interface: "eth1"},
		{NextHop: "203.0.113.1", Interface: "eth0.2"},
		{NextHop: "203.0.113.9", Interface: "eth9"},
	}}
	app := &App{cfg: cfg}
	snaps := []routerSnapshot{
		{name: router1Name, ifaces: []ifaceInfo{
			{Name: "eth1", Description: "Primary WAN"},
			{Name: "eth0.2", Description: "Secondary WAN"},
			{Name: "eth2", Description: "spare"},
		}},
		{name: router2Name, ifaces: []ifaceInfo{
			// The same interface with another description, and eth9 with no
			// description at all.
			{Name: "eth0.2", Description: "Other router description"},
			{Name: "eth9", Description: ""},
		}},
	}

	got := app.resolveUplinks(snaps)
	if len(got) != 3 {
		t.Fatalf("expected 3 resolved uplinks, got %+v", got)
	}
	// (a) the explicit label beats the interface description.
	if got[0].Label != "explicit" {
		t.Fatalf("explicit label lost: %q", got[0].Label)
	}
	// (b) an empty label takes the description - and (d) the first snapshot
	// wins when two routers describe the same interface.
	if got[1].Label != "Secondary WAN" {
		t.Fatalf("interface description not used: %q", got[1].Label)
	}
	// (c) no label and no description -> the next-hop address.
	if got[2].Label != "203.0.113.9" {
		t.Fatalf("next-hop fallback lost: %q", got[2].Label)
	}
	// The configured uplinks are never modified.
	if cfg.Uplinks[1].Label != "" || cfg.Uplinks[2].Label != "" {
		t.Fatalf("the configured uplinks must not be modified: %+v", cfg.Uplinks)
	}
}

func TestPollNamesUplinksFromInterfaceDescription(t *testing.T) {
	// No explicit labels: the uplink names must come from the interface
	// descriptions that `show interfaces` reports.
	router := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		routes: "K>* 0.0.0.0/0 [0/11] via 198.51.100.1, eth1, 09:21:05\n",
	}
	srv := httptest.NewServer(router.handler())
	defer srv.Close()

	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_ROUTERS":
			return `[{"name":"` + router1Name + `","url":"` + srv.URL + `","key":"key1"}]`
		case "VYOS_UPLINKS":
			// eth1 carries a description in the fixture, eth0.2 does not.
			return `[{"nextHop":"` + uplinkPrimaryNextHop + `","interface":"eth1"},` +
				`{"nextHop":"` + uplinkSecondaryNextHop + `","interface":"eth0.2"}]`
		case "DATA_DIR":
			return t.TempDir()
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Uplinks[0].Label != "" {
		t.Fatalf("an omitted label must stay empty in the configuration: %+v", cfg.Uplinks[0])
	}

	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	// Before the first poll there is no router data: the name is the next-hop.
	if got := app.effectiveUplinks(); got[0].Label != uplinkPrimaryNextHop {
		t.Fatalf("pre-poll label = %q, want the next-hop", got[0].Label)
	}

	app.pollOnce(t.Context())

	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/status = %d", rec.Code)
	}
	var status StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("status is not valid json: %v", err)
	}

	if len(status.Uplinks) != 2 {
		t.Fatalf("expected 2 uplinks, got %+v", status.Uplinks)
	}
	if status.Uplinks[0].Label != "Primary WAN" {
		t.Fatalf("uplink name = %q, want the eth1 description", status.Uplinks[0].Label)
	}
	// eth0.2 is not described by the fixture -> the next-hop remains the name.
	if status.Uplinks[1].Label != uplinkSecondaryNextHop {
		t.Fatalf("uplink name = %q, want the next-hop fallback", status.Uplinks[1].Label)
	}
	if status.ActiveWan == nil || status.ActiveWan.Name != "Primary WAN" {
		t.Fatalf("active WAN must be named by the description: %+v", status.ActiveWan)
	}

	// The source of that name is the description of the interface.
	var eth1 *InterfaceView
	for i := range status.Routers[0].Interfaces {
		if status.Routers[0].Interfaces[i].Name == "eth1" {
			eth1 = &status.Routers[0].Interfaces[i]
		}
	}
	if eth1 == nil || eth1.Description != "Primary WAN" {
		t.Fatalf("expected the eth1 description in the status: %+v", status.Routers[0].Interfaces)
	}

	// The latency rows and the throughput series use the same resolved name.
	if len(status.Latency) != 2 || status.Latency[0].Label != "Primary WAN" {
		t.Fatalf("latency must use the resolved name: %+v", status.Latency)
	}
	targets := app.counterTargets(nil)
	if len(targets) != 2 || targets[0].key != "uplink:Primary WAN" || targets[0].label != "Primary WAN" ||
		targets[1].key != "uplink:"+uplinkSecondaryNextHop {
		t.Fatalf("throughput series must use the resolved names: %+v", targets)
	}
}

func TestFailoverHistoryPersisted(t *testing.T) {
	cfg := testConfig(t)
	app := &App{cfg: cfg}
	now := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	app.buildStatus([]routerSnapshot{snapWith(router1Name, "MASTER", wanRoute("0.0.0.0/0", uplinkPrimaryNextHop, "eth1", time.Minute))}, now)
	app.buildStatus([]routerSnapshot{snapWith(router1Name, "MASTER", wanRoute("0.0.0.0/0", uplinkSecondaryNextHop, "eth0", time.Second))}, now.Add(time.Minute))

	file := cfg.DataFile()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("history file was not written: %v", err)
	}

	restarted := &App{cfg: cfg}
	if err := restarted.loadHistory(file); err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(restarted.history) != 2 || restarted.currentWan != uplinkSecondaryLabel {
		t.Fatalf("history not restored: %+v (%s)", restarted.history, restarted.currentWan)
	}
	// The restored state must not produce a spurious failover event.
	event := restarted.observeWan(&WanState{Name: uplinkSecondaryLabel, Router: router1Name}, now)
	if event != nil {
		t.Fatalf("spurious failover after restart: %+v", event)
	}
}

func TestMergeClients(t *testing.T) {
	merged := mergeClients([]ClientView{
		{IP: "192.0.2.101", Hostname: "phone", MAC: "00:11:22:33:44:55", Leased: true, Flows: 2, OrigBytes: 510, Protocols: []ProtoCount{{Protocol: "tcp", Count: 1}}},
		{IP: "192.0.2.101", Flows: 1, OrigBytes: 100, Protocols: []ProtoCount{{Protocol: "tcp", Count: 1}, {Protocol: "udp", Count: 1}}},
		{IP: "192.0.2.150", Flows: 5, OrigBytes: 900},
	})
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged clients, got %d: %+v", len(merged), merged)
	}
	if merged[0].IP != "192.0.2.150" {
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
	cfg.Routers[0].URL = "http://127.0.0.1:1"
	cfg.Routers[1].URL = "http://127.0.0.1:1"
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
	if len(status.Uplinks) != 2 || status.Uplinks[0].Label != uplinkPrimaryLabel {
		t.Fatalf("the configured uplinks must be published: %+v", status.Uplinks)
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
