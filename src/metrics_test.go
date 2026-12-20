package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// counterBlock renders a `show interfaces <type> <dev>` block like VyOS prints
// it. Only the byte and packet counters matter to the parser.
func counterBlock(dev string, rxBytes, rxPkts, txBytes, txPkts int64) string {
	return fmt.Sprintf(`%s: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc fq_codel state UP group default qlen 1000
    Description: WAN

    RX:         bytes    packets  errors  dropped  overrun       mcast
          %d    %d       0        0        0           0
    TX:         bytes    packets  errors  dropped  carrier  collisions
         %d   %d       0        0        0           0
`, dev, rxBytes, rxPkts, txBytes, txPkts)
}

func TestParseInterfaceCounters(t *testing.T) {
	c, ok := parseInterfaceCounters(counterBlock("eth1", 31200818567, 82684940, 202775215539, 143889019))
	if !ok {
		t.Fatal("counters not parsed")
	}
	if c.RxBytes != 31200818567 || c.RxPackets != 82684940 || c.TxBytes != 202775215539 || c.TxPackets != 143889019 {
		t.Fatalf("unexpected counters: %+v", c)
	}

	if _, ok := parseInterfaceCounters("no counters here\n"); ok {
		t.Fatal("a block without RX/TX must not report counters")
	}
}

func TestParsePing(t *testing.T) {
	text := "PING 198.51.100.1 (198.51.100.1) 56(84) bytes of data.\n" +
		"64 bytes from 198.51.100.1: icmp_seq=1 ttl=64 time=0.637 ms\n" +
		"64 bytes from 198.51.100.1: icmp_seq=2 ttl=64 time=0.236 ms\n" +
		"\n--- 198.51.100.1 ping statistics ---\n" +
		"3 packets transmitted, 3 received, 0% packet loss, time 2057ms\n" +
		"rtt min/avg/max/mdev = 0.236/0.375/0.637/0.185 ms\n"
	avg, loss, ok := parsePing(text)
	if !ok || avg != 0.375 || loss != 0 {
		t.Fatalf("parsePing = %v, %v, %v", avg, loss, ok)
	}

	// Full loss: no rtt line, 100% loss.
	_, loss, ok = parsePing("--- 203.0.113.1 ping statistics ---\n3 packets transmitted, 0 received, 100% packet loss, time 2041ms\n")
	if !ok || loss != 100 {
		t.Fatalf("expected 100%% loss, got %v, %v", loss, ok)
	}

	if _, _, ok := parsePing("not a ping output"); ok {
		t.Fatal("garbage must not parse as a ping")
	}
}

func TestParseWireguardInterfacesAndPeers(t *testing.T) {
	table := "Codes: S - State, L - Link, u - Up, D - Down, A - Admin Down\n" +
		textTable(
			[]string{"Interface", "IP Address", "S/L", "Description"},
			[][]string{{"wg01", "-", "u/u", "VPN-to-site2"}},
		)
	ifaces := parseWireguardInterfaces(table)
	if len(ifaces) != 1 || ifaces[0].Name != "wg01" || !ifaces[0].Up || ifaces[0].Description != "VPN-to-site2" {
		t.Fatalf("unexpected wireguard interfaces: %+v", ifaces)
	}

	peers := "7XDhx9ZfP1jmAfI5BGL02M3GNBmFrRmUnF6ytqr7jVo=\nIVmjmZcmGTE3d6vgTaM/tzD3bJFMso3Y2Ut8wdk26xw=\n\n"
	if got := countWireguardPeers(peers); got != 2 {
		t.Fatalf("peer count = %d, want 2", got)
	}
	if got := countWireguardPeers(""); got != 0 {
		t.Fatalf("empty peer list = %d, want 0", got)
	}
}

func TestSampleSeriesBucketsAndRanges(t *testing.T) {
	s := &sampleSeries{Label: "primary", Kind: "uplink"}
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	// Two samples in the first minute, one in the second.
	s.add(base, 100, 200)
	s.add(base.Add(30*time.Second), 300, 400)
	s.add(base.Add(90*time.Second), 500, 600)

	if len(s.Raw) != 3 {
		t.Fatalf("expected 3 raw samples, got %d", len(s.Raw))
	}
	// The first minute is closed and averaged, the second is still open.
	if len(s.Min) != 1 {
		t.Fatalf("expected 1 closed minute bucket, got %d: %+v", len(s.Min), s.Min)
	}
	if s.Min[0].RxBps != 200 || s.Min[0].TxBps != 300 {
		t.Fatalf("unexpected minute average: %+v", s.Min[0])
	}
	if len(s.points(range1h)) != 3 || len(s.points(range24h)) != 1 || len(s.points(range30d)) != 0 {
		t.Fatalf("unexpected range sizes: 1h=%d 24h=%d 30d=%d",
			len(s.points(range1h)), len(s.points(range24h)), len(s.points(range30d)))
	}

	// Pruning drops samples outside the retention window.
	s.Raw = append(s.Raw, Sample{Time: base.Add(3 * time.Hour)})
	s.Raw = pruneSamples(s.Raw, base.Add(2*time.Hour), rawSampleCap)
	if len(s.Raw) != 1 || !s.Raw[0].Time.Equal(base.Add(3*time.Hour)) {
		t.Fatalf("prune kept the wrong samples: %+v", s.Raw)
	}
}

func metricsConfig(t *testing.T, routerURL, uplinks, wireguard string) Config {
	t.Helper()
	cfg, err := LoadConfig(func(key string) string {
		switch key {
		case "VYOS_ROUTERS":
			return `[{"name":"edge1","url":"` + routerURL + `","key":"key1"}]`
		case "VYOS_UPLINKS":
			return uplinks
		case "VYOS_WIREGUARD":
			return wireguard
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

func TestSampleThroughputAndEndpoint(t *testing.T) {
	f := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		counters: counterBlock("eth1", 1000, 10, 2000, 20),
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := metricsConfig(t, srv.URL,
		`[{"nextHop":"198.51.100.1","label":"primary","interface":"eth1"}]`, "")
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	rc := app.routers[0]
	targets := app.counterTargets(nil)
	if len(targets) != 1 || targets[0].dev != "eth1" || targets[0].kind != "uplink" {
		t.Fatalf("unexpected targets: %+v", targets)
	}

	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	// First poll: only the baseline is set, no rate yet.
	if rates := app.sampleThroughput(t.Context(), rc, targets, t0); len(rates) != 0 {
		t.Fatalf("first sample must not produce a rate: %+v", rates)
	}

	// Second poll 15s later: +1500 rx bytes, +3000 tx bytes -> 100/200 B/s.
	f.setCounters(counterBlock("eth1", 2500, 30, 5000, 50))
	rates := app.sampleThroughput(t.Context(), rc, targets, t0.Add(15*time.Second))
	rate, ok := rates["uplink:primary"]
	if !ok {
		t.Fatalf("no rate recorded: %+v", rates)
	}
	if rate.RxBps != 100 || rate.TxBps != 200 {
		t.Fatalf("unexpected rate: %+v", rate)
	}

	// A counter reset (smaller value) must rebaseline, not produce a negative.
	f.setCounters(counterBlock("eth1", 10, 1, 20, 1))
	if rates := app.sampleThroughput(t.Context(), rc, targets, t0.Add(30*time.Second)); len(rates) != 0 {
		t.Fatalf("a counter reset must not produce a rate: %+v", rates)
	}

	// The endpoint serves the recorded series.
	handler := app.routes()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/throughput?range=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/throughput = %d", rec.Code)
	}
	var resp ThroughputResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("throughput is not valid json: %v", err)
	}
	if resp.Range != range1h || len(resp.Series) != 1 {
		t.Fatalf("unexpected throughput response: %+v", resp)
	}
	series := resp.Series[0]
	if series.Key != "uplink:primary" || series.Label != "primary" || series.Kind != "uplink" || len(series.Points) != 1 {
		t.Fatalf("unexpected series: %+v", series)
	}
	if series.Points[0].RxBps != 100 || series.Points[0].TxBps != 200 {
		t.Fatalf("unexpected point: %+v", series.Points[0])
	}

	// An unsupported range is rejected.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/throughput?range=7d", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("/api/throughput?range=7d = %d, want 400", rec.Code)
	}
}

func TestTunnelsAutoDetectedAndCounters(t *testing.T) {
	f := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		routes: "K>* 0.0.0.0/0 [0/1] via 198.51.100.1, eth1, 09:21:05\n",
		wireguard: "Codes: S - State, L - Link, u - Up, D - Down, A - Admin Down\n" +
			textTable(
				[]string{"Interface", "IP Address", "S/L", "Description"},
				[][]string{{"wg01", "-", "u/u", "VPN-to-site2"}},
			),
		peers:    "7XDhx9ZfP1jmAfI5BGL02M3GNBmFrRmUnF6ytqr7jVo=\nIVmjmZcmGTE3d6vgTaM/tzD3bJFMso3Y2Ut8wdk26xw=\n",
		summary:  wireguardSummary,
		counters: counterBlock("wg01", 1000, 10, 2000, 20),
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := metricsConfig(t, srv.URL,
		`[{"nextHop":"198.51.100.1","label":"primary","interface":"eth1"}]`, "")
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}

	app.pollOnce(t.Context())
	status, ready := app.Snapshot()
	if !ready {
		t.Fatal("no status after the poll")
	}
	if len(status.Tunnels) != 1 {
		t.Fatalf("expected 1 auto-detected tunnel, got %+v", status.Tunnels)
	}
	tun := status.Tunnels[0]
	if tun.Name != "wg01" || !tun.Up || tun.PeerCount != 2 {
		t.Fatalf("unexpected tunnel: %+v", tun)
	}
	// The peer list is published and its length matches the peer count.
	if len(tun.Peers) != 2 || tun.PeerCount != len(tun.Peers) {
		t.Fatalf("peer list and count disagree: %+v", tun)
	}
	if tun.Peers[0].Name != "laptop" || tun.Peers[0].Up || tun.Peers[0].HandshakeKnown {
		t.Fatalf("unexpected first peer: %+v", tun.Peers[0])
	}
	if tun.Peers[1].Name != "site-b" || !tun.Peers[1].Up || tun.Peers[1].HandshakeSeconds != 111 ||
		tun.Peers[1].RxBytes != 6<<30 || tun.Peers[1].TxBytes != 200<<30 {
		t.Fatalf("unexpected second peer: %+v", tun.Peers[1])
	}

	// A second poll with advanced counters produces a tunnel rate.
	f.setCounters(counterBlock("wg01", 1600, 20, 3200, 40))
	app.pollOnce(t.Context())
	status, _ = app.Snapshot()
	if status.Tunnels[0].RxBps <= 0 || status.Tunnels[0].TxBps <= 0 {
		t.Fatalf("tunnel throughput not sampled: %+v", status.Tunnels[0])
	}

	// The tunnel also gets a throughput series.
	resp := app.Throughput(range1h)
	found := false
	for _, s := range resp.Series {
		if s.Key == "tunnel:wg01" && s.Kind == "tunnel" && len(s.Points) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("tunnel series missing: %+v", resp.Series)
	}
}

func TestTunnelsPeerFallbackWithoutSummary(t *testing.T) {
	// A VyOS release without the `summary` subcommand: the command fails, the
	// peer count falls back to `show interfaces wireguard <if> peers` and the
	// peer list stays empty.
	f := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		routes: "K>* 0.0.0.0/0 [0/1] via 198.51.100.1, eth1, 09:21:05\n",
		wireguard: "Codes: S - State, L - Link, u - Up, D - Down, A - Admin Down\n" +
			textTable(
				[]string{"Interface", "IP Address", "S/L", "Description"},
				[][]string{{"wg01", "-", "u/u", "VPN-to-site2"}},
			),
		peers:      "7XDhx9ZfP1jmAfI5BGL02M3GNBmFrRmUnF6ytqr7jVo=\nIVmjmZcmGTE3d6vgTaM/tzD3bJFMso3Y2Ut8wdk26xw=\n",
		summaryErr: true,
		counters:   counterBlock("wg01", 1000, 10, 2000, 20),
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := metricsConfig(t, srv.URL, `[{"nextHop":"198.51.100.1","label":"primary"}]`, "")
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	app.pollOnce(t.Context())
	status, _ := app.Snapshot()
	if len(status.Tunnels) != 1 {
		t.Fatalf("expected 1 tunnel, got %+v", status.Tunnels)
	}
	tun := status.Tunnels[0]
	if tun.PeerCount != 2 || len(tun.Peers) != 0 {
		t.Fatalf("expected the peer count fallback with an empty peer list: %+v", tun)
	}
	// The failing command is reported as a warning, not as a router error.
	warned := false
	for _, w := range status.Routers[0].Warnings {
		if strings.Contains(w, "summary") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("the unsupported summary command must be reported: %+v", status.Routers[0].Warnings)
	}
	if !status.Routers[0].OK {
		t.Fatal("a failing op-mode command must not drop the whole router")
	}
}

func TestTunnelsConfiguredButDown(t *testing.T) {
	f := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		routes: "K>* 0.0.0.0/0 [0/1] via 198.51.100.1, eth1, 09:21:05\n",
		// The router reports no wireguard interface at all.
		wireguard: "",
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := metricsConfig(t, srv.URL, `[{"nextHop":"198.51.100.1","label":"primary"}]`, `["wg01"]`)
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	app.pollOnce(t.Context())
	status, _ := app.Snapshot()
	if len(status.Tunnels) != 1 || status.Tunnels[0].Name != "wg01" || status.Tunnels[0].Up {
		t.Fatalf("a configured but absent tunnel must be reported down: %+v", status.Tunnels)
	}
}

func TestSampleLatency(t *testing.T) {
	f := &fakeRouter{
		t: t, version: "VyOS 2026.11", host: "vyos-edge1", key: "key1", vrrp: "MASTER",
		pingOut: "PING 198.51.100.1 (198.51.100.1) 56(84) bytes of data.\n" +
			"64 bytes from 198.51.100.1: icmp_seq=1 ttl=64 time=0.3 ms\n" +
			"\n--- 198.51.100.1 ping statistics ---\n" +
			"3 packets transmitted, 3 received, 0% packet loss, time 2009ms\n" +
			"rtt min/avg/max/mdev = 0.236/0.375/0.637/0.185 ms\n",
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := metricsConfig(t, srv.URL,
		`[{"nextHop":"198.51.100.1","label":"primary"},{"nextHop":"203.0.113.1","label":"secondary","pingTarget":"1.1.1.1"}]`, "")
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	rc := app.routers[0]
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	views := app.sampleLatency(t.Context(), rc, t0)
	if len(views) != 2 {
		t.Fatalf("expected 2 latency views, got %+v", views)
	}
	if views[0].Label != uplinkPrimaryLabel || views[0].Target != uplinkPrimaryNextHop {
		t.Fatalf("unexpected first view: %+v", views[0])
	}
	if views[0].RttMsAvg != 0.375 || views[0].LossPct != 0 || len(views[0].History) != 1 {
		t.Fatalf("unexpected latency: %+v", views[0])
	}
	// The second uplink uses its explicit ping target.
	if views[1].Target != "1.1.1.1" {
		t.Fatalf("expected the override ping target, got %q", views[1].Target)
	}

	// 30s later: not due, no new ping and the last value is still returned.
	before := len(f.pings)
	views = app.sampleLatency(t.Context(), rc, t0.Add(30*time.Second))
	if len(f.pings) != before {
		t.Fatalf("a ping was sent before the interval elapsed (%d -> %d)", before, len(f.pings))
	}
	if len(views[0].History) != 1 || views[0].RttMsAvg != 0.375 {
		t.Fatalf("stale view changed: %+v", views[0])
	}

	// 61s later: due again, a second point is appended.
	views = app.sampleLatency(t.Context(), rc, t0.Add(61*time.Second))
	if len(views[0].History) != 2 {
		t.Fatalf("expected a second latency point: %+v", views[0])
	}
}

func TestSamplesPersistedAndReloaded(t *testing.T) {
	cfg := testConfig(t)
	app := &App{cfg: cfg, samples: map[string]*sampleSeries{}, latency: map[string]*latencySeries{}}
	now := time.Now().UTC()

	s := app.seriesFor(counterTarget{key: "uplink:primary", label: uplinkPrimaryLabel, kind: "uplink", dev: "eth1"})
	s.add(now, 100, 200)
	app.latencySeriesFor(uplinkPrimaryLabel).History = append(app.latencySeriesFor(uplinkPrimaryLabel).History,
		LatencyPoint{Time: now, RttMsAvg: 0.5, LossPct: 0})
	app.saveSamples()

	restarted := &App{cfg: cfg, samples: map[string]*sampleSeries{}, latency: map[string]*latencySeries{}}
	if err := restarted.loadSamples(cfg.SampleFile()); err != nil {
		t.Fatalf("loadSamples: %v", err)
	}
	if len(restarted.samples) != 1 || len(restarted.samples["uplink:primary"].Raw) != 1 {
		t.Fatalf("throughput series not restored: %+v", restarted.samples)
	}
	if restarted.samples["uplink:primary"].Raw[0].RxBps != 100 {
		t.Fatalf("restored sample is wrong: %+v", restarted.samples["uplink:primary"].Raw[0])
	}
	if len(restarted.latency[uplinkPrimaryLabel].History) != 1 {
		t.Fatalf("latency history not restored: %+v", restarted.latency)
	}
	// A restored series must skip exactly one delta (no phantom spike).
	if restarted.samples["uplink:primary"].base.set {
		t.Fatal("the counter baseline must not be persisted")
	}
}
