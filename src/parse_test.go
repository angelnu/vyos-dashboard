package main

import (
	"strings"
	"testing"
	"time"
)

// textTable renders an aligned CLI table exactly like VyOS prints them: a
// header line, a line of dashes and the rows, with two spaces between the
// columns. Using it for the table fixtures keeps the column offsets of header,
// separator and rows consistent - hand-aligned fixtures would silently probe
// the wrong column.
func textTable(header []string, rows [][]string) string {
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if i < len(widths) && len(c) > widths[i] {
				widths[i] = len(c)
			}
		}
	}
	line := func(cells []string) string {
		parts := make([]string, 0, len(widths))
		for i := range widths {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			parts = append(parts, c+strings.Repeat(" ", widths[i]-len(c)))
		}
		return strings.TrimRight(strings.Join(parts, "  "), " ") + "\n"
	}
	dashes := make([]string, len(widths))
	for i, w := range widths {
		dashes[i] = strings.Repeat("-", w)
	}
	out := line(header) + line(dashes)
	for _, r := range rows {
		out += line(r)
	}
	return out
}

const ipRouteMaster = `
Codes: K - kernel route, C - connected, S - static, R - RIP,
       O - OSPF, I - IS-IS, B - BGP, E - EIGRP, N - NHRP,
       > - selected route, * - FIB route, q - queued, r - rejected, b - backup
       t - trapped, o - offload failure

K>* 0.0.0.0/1 [0/1] via 198.51.100.1, eth1, 09:21:05
K>* 128.0.0.0/1 [0/1] via 198.51.100.1, eth1, 09:22:11
S   0.0.0.0/0 [1/0] via 203.0.113.1, eth0
C>* 192.0.2.0/24 is directly connected, eth0, 3d04h12m
C>* 198.51.100.0/24 is directly connected, eth1, 3d04h12m
`

const ipRouteBackup = `
Codes: K - kernel route, C - connected, S - static,

K>* 0.0.0.0/0 [0/11] via 198.51.100.1, eth1, 09:21:05
C>* 192.0.2.0/24 is directly connected, eth0, 3d04h12m
`

func TestParseRoutesAndDefaultSelection(t *testing.T) {
	routes := parseRoutes(ipRouteMaster)
	if len(routes) != 4 {
		t.Fatalf("expected 4 selected routes, got %d (%+v)", len(routes), routes)
	}
	// The unselected static default route must not appear.
	for _, r := range routes {
		if r.Prefix == "0.0.0.0/0" {
			t.Fatalf("unselected route was parsed: %+v", r)
		}
	}

	wan := selectDefaultRoute(routes)
	if wan == nil {
		t.Fatal("no default route selected")
	}
	if wan.Prefix != "0.0.0.0/1" || wan.NextHop != "198.51.100.1" || wan.Interface != "eth1" {
		t.Fatalf("unexpected default route: %+v", wan)
	}
	if !wan.Fib || wan.Protocol != "K" {
		t.Fatalf("flags not parsed: %+v", wan)
	}
	if !wan.HasAge || wan.Age != 9*time.Hour+21*time.Minute+5*time.Second {
		t.Fatalf("route age not parsed: %+v", wan)
	}
}

func TestSelectDefaultRoutePlainDefault(t *testing.T) {
	wan := selectDefaultRoute(parseRoutes(ipRouteBackup))
	if wan == nil {
		t.Fatal("no default route selected")
	}
	if wan.Prefix != "0.0.0.0/0" || wan.NextHop != "198.51.100.1" || wan.Interface != "eth1" {
		t.Fatalf("unexpected default route: %+v", wan)
	}
}

func TestSelectDefaultRoutePrefersMostSpecific(t *testing.T) {
	// A /1 pair wins over a /0 that is still flagged as selected.
	text := "K>* 0.0.0.0/0 [0/11] via 203.0.113.1, eth0, 01:00:00\n" +
		"K>* 0.0.0.0/1 [0/1] via 198.51.100.1, eth1, 00:10:00\n"
	wan := selectDefaultRoute(parseRoutes(text))
	if wan == nil || wan.NextHop != "198.51.100.1" {
		t.Fatalf("expected the /1 route, got %+v", wan)
	}
}

func TestSelectDefaultRouteNone(t *testing.T) {
	if wan := selectDefaultRoute(parseRoutes("C>* 192.0.2.0/24 is directly connected, eth0\n")); wan != nil {
		t.Fatalf("expected no default route, got %+v", wan)
	}
}

func TestParseRouteAge(t *testing.T) {
	cases := map[string]struct {
		want time.Duration
		ok   bool
	}{
		"09:21:05":   {9*time.Hour + 21*time.Minute + 5*time.Second, true},
		"00:00:12":   {12 * time.Second, true},
		"1d02h03m":   {26*time.Hour + 3*time.Minute, true},
		"3w1d02h03m": {22*24*time.Hour + 2*time.Hour + 3*time.Minute, true},
		"03m":        {3 * time.Minute, true},
		"":           {0, false},
		"eth1":       {0, false},
		"123":        {0, false},
	}
	for in, want := range cases {
		got, ok := parseRouteAge(in)
		if ok != want.ok || got != want.want {
			t.Errorf("parseRouteAge(%q) = %v,%v want %v,%v", in, got, ok, want.want, want.ok)
		}
	}
}

var dhcpLeaseTable = textTable(
	[]string{"Pool", "IP Address", "MAC address", "State", "Lease start", "Lease expiration", "Remaining", "Hostname", "Origin"},
	[][]string{
		{"LAN", "192.0.2.101", "00:11:22:33:44:55", "active", "2026/12/20 09:13:12", "2026/12/20 10:13:12", "00:32:00", "phone", "local"},
		{"LAN", "192.0.2.102", "aa:bb:cc:dd:ee:ff", "active", "2026/12/20 08:00:00", "2026/12/20 09:00:00", "expired", "laptop", "local"},
	},
)

func TestParseDHCPLeases(t *testing.T) {
	leases := parseDHCPLeases(dhcpLeaseTable)
	if len(leases) != 2 {
		t.Fatalf("expected 2 leases, got %d (%+v)", len(leases), leases)
	}
	first := leases[0]
	if first.IP != "192.0.2.101" || first.MAC != "00:11:22:33:44:55" || first.State != "active" ||
		first.Hostname != "phone" || first.Remaining != "00:32:00" || first.Pool != "LAN" ||
		first.LeaseStart != "2026/12/20 09:13:12" || first.LeaseExpiration != "2026/12/20 10:13:12" ||
		first.Origin != "local" {
		t.Fatalf("unexpected lease: %+v", first)
	}
	if leases[1].Remaining != "expired" {
		t.Fatalf("unexpected remaining: %+v", leases[1])
	}
}

func TestParseDHCPLeasesColumnOrderIndependent(t *testing.T) {
	// Different column order and the "Hardware Address" spelling of the MAC.
	text := textTable(
		[]string{"IP Address", "Pool", "Hardware Address", "State", "Remaining"},
		[][]string{{"192.0.2.110", "LAN", "11:22:33:44:55:66", "active", "01:10:00"}},
	)
	leases := parseDHCPLeases(text)
	if len(leases) != 1 {
		t.Fatalf("expected 1 lease, got %d", len(leases))
	}
	if leases[0].IP != "192.0.2.110" || leases[0].MAC != "11:22:33:44:55:66" ||
		leases[0].Pool != "LAN" || leases[0].Remaining != "01:10:00" {
		t.Fatalf("unexpected lease: %+v", leases[0])
	}
}

var conntrackHeader = []string{
	"Original src", "Original dst", "Original packets", "Original bytes",
	"Reply src", "Reply dst", "Reply packets", "Reply bytes",
	"Protocol", "State", "Timeout", "Mark", "Zone",
}

var conntrackTableText = textTable(
	conntrackHeader,
	[][]string{
		{"192.0.2.101:52134", "142.250.185.78:443", "5", "420", "142.250.185.78:443", "192.0.2.101:52134", "4", "360", "tcp", "ESTABLISHED", "431998", "0", ""},
		{"192.0.2.101:52135", "8.8.8.8:53", "2", "90", "8.8.8.8:53", "192.0.2.101:52135", "2", "110", "udp", "", "29", "0", ""},
		{"192.0.2.102:53100", "1.1.1.1:53", "1", "60", "1.1.1.1:53", "192.0.2.102:53100", "1", "70", "udp", "", "12", "0", ""},
	},
)

func TestParseConntrackTableAndAggregation(t *testing.T) {
	flows := parseConntrackTable(conntrackTableText)
	if len(flows) != 3 {
		t.Fatalf("expected 3 flows, got %d (%+v)", len(flows), flows)
	}
	if flows[0].OrigSrc != "192.0.2.101" || flows[0].OrigBytes != 420 || flows[0].ReplyBytes != 360 ||
		flows[0].Protocol != "tcp" || flows[0].State != "ESTABLISHED" ||
		flows[0].OrigPackets != 5 || flows[0].ReplyPackets != 4 {
		t.Fatalf("unexpected flow: %+v", flows[0])
	}

	traffic := aggregateConntrack(flows)
	phone := traffic["192.0.2.101"]
	if phone == nil {
		t.Fatalf("no traffic for 192.0.2.101: %+v", traffic)
	}
	if phone.Flows != 2 || phone.OrigBytes != 510 || phone.ReplyBytes != 470 ||
		phone.OrigPackets != 7 || phone.ReplyPackets != 6 {
		t.Fatalf("unexpected aggregation: %+v", phone)
	}
	if phone.Protocols["tcp"] != 1 || phone.Protocols["udp"] != 1 {
		t.Fatalf("unexpected protocol breakdown: %+v", phone.Protocols)
	}
	if !bytesAccounted(flows) {
		t.Fatal("byte counters should be reported as accounted")
	}
}

func TestParseConntrackLinesFormat(t *testing.T) {
	text := `TCP state codes: INVALID, NEW, ESTABLISHED
tcp      6 431998 ESTABLISHED src=192.0.2.101 dst=142.250.185.78 sport=51234 dport=443 packets=5 bytes=420 src=142.250.185.78 dst=192.0.2.101 sport=443 dport=51234 packets=4 bytes=360 [ASSURED] mark=0 use=1
udp      17 29 src=192.0.2.101 dst=8.8.8.8 sport=53423 dport=53 [UNREPLIED] src=8.8.8.8 dst=192.0.2.101 sport=53 dport=53423 mark=0 use=1
conntrack v1.4.6 (conntrack-tools): 2 flow entries have been shown.`
	flows := parseConntrackLines(text)
	if len(flows) != 2 {
		t.Fatalf("expected 2 flows, got %d (%+v)", len(flows), flows)
	}
	if flows[0].OrigSrc != "192.0.2.101" || flows[0].OrigDst != "142.250.185.78" ||
		flows[0].ReplySrc != "142.250.185.78" || flows[0].Protocol != "tcp" || flows[0].State != "ESTABLISHED" {
		t.Fatalf("unexpected flow: %+v", flows[0])
	}
	if flows[0].OrigBytes != 420 || flows[0].ReplyBytes != 360 || flows[0].OrigPackets != 5 || flows[0].ReplyPackets != 4 {
		t.Fatalf("unexpected counters: %+v", flows[0])
	}
	if flows[1].State != "" {
		t.Fatalf("unexpected state: %+v", flows[1])
	}
	if !bytesAccounted(flows) {
		t.Fatal("byte counters should be accounted")
	}
}

func TestBytesNotAccounted(t *testing.T) {
	text := textTable(
		[]string{"Original src", "Original dst", "Original packets", "Original bytes", "Reply src", "Reply dst", "Reply packets", "Reply bytes", "Protocol", "State"},
		[][]string{{"192.0.2.101", "8.8.8.8", "2", "0", "8.8.8.8", "192.0.2.101", "2", "0", "udp", ""}},
	)
	flows := parseConntrackTable(text)
	if len(flows) != 1 {
		t.Fatalf("expected 1 flow, got %d", len(flows))
	}
	if bytesAccounted(flows) {
		t.Fatal("byte counters must be reported as not accounted")
	}
	if t2 := aggregateConntrack(flows)["192.0.2.101"]; t2 == nil || t2.Flows != 1 {
		t.Fatalf("aggregation lost the flow: %+v", t2)
	}
}

func TestBuildClients(t *testing.T) {
	leases := parseDHCPLeases(dhcpLeaseTable)
	flows := parseConntrackTable(conntrackTableText)
	// A LAN source without a lease (static IP client) and a router-originated
	// flow with a public source address.
	flows = append(flows,
		conntrackFlow{OrigSrc: "192.0.2.150", OrigDst: "9.9.9.9", OrigBytes: 10, ReplyBytes: 20, Protocol: "tcp", State: "ESTABLISHED"},
		conntrackFlow{OrigSrc: "8.8.8.8", OrigDst: "9.9.9.9", OrigBytes: 30, Protocol: "udp"},
	)

	clients := buildClients(leases, flows)
	if len(clients) != 3 {
		t.Fatalf("expected 3 clients (2 leases + 1 static), got %d: %+v", len(clients), clients)
	}
	if clients[0].IP != "192.0.2.101" || clients[0].Hostname != "phone" || !clients[0].Leased {
		t.Fatalf("expected the busiest leased client first: %+v", clients[0])
	}
	if clients[0].Flows != 2 || clients[0].OrigBytes != 510 {
		t.Fatalf("unexpected traffic on the leased client: %+v", clients[0])
	}
	for _, c := range clients {
		if c.IP == "8.8.8.8" {
			t.Fatal("public (router-originated) source addresses must not be listed as clients")
		}
	}
}

const interfaceBlocks = `
eth0
    Description:    LAN
    MAC address:    00:00:5E:00:53:01
    RX:  bytes    packets     errors    dropped    overrun      mcast
     1407493099    1054841          0          0          0        120
    TX:  bytes    packets     errors    dropped    carrier     collisions
      998877665     998877           0          0          0          0

eth1
    Description:    WAN
    RX:  bytes    packets     errors    dropped    overrun      mcast
       12345678     123456           0          0          0          0
    TX:  bytes    packets     errors    dropped    carrier     collisions
       8765432       65432           0          0          0          0
`

var showInterfaces = "Codes: S - State, L - Link, u - Up, D - Down, A - Admin Down\n" +
	textTable(
		[]string{"Interface", "IP Address", "S/L", "Description"},
		[][]string{
			{"eth0", "192.0.2.3/24", "u/u", "LAN"},
			{"eth1", "198.51.100.2/24", "u/u", "Primary WAN"},
			{"eth2", "-", "u/D", "spare"},
		},
	) + interfaceBlocks

func TestParseInterfaces(t *testing.T) {
	ifaces := parseInterfaces(showInterfaces)
	if len(ifaces) != 3 {
		t.Fatalf("expected 3 interfaces, got %d: %+v", len(ifaces), ifaces)
	}
	if ifaces[0].Name != "eth0" || ifaces[0].Address != "192.0.2.3/24" ||
		ifaces[0].State != "u/u" || !ifaces[0].Up || ifaces[0].Description != "LAN" {
		t.Fatalf("unexpected interface: %+v", ifaces[0])
	}
	if ifaces[0].RxBytes != 1407493099 || ifaces[0].RxPackets != 1054841 ||
		ifaces[0].TxBytes != 998877665 || ifaces[0].TxPackets != 998877 {
		t.Fatalf("unexpected counters: %+v", ifaces[0])
	}
	if ifaces[2].Name != "eth2" || ifaces[2].Up {
		t.Fatalf("eth2 (link down) must not be up: %+v", ifaces[2])
	}
	if ifaces[1].Description != "Primary WAN" {
		t.Fatalf("eth1 description not parsed: %+v", ifaces[1])
	}
	if ifaces[1].RxBytes != 12345678 || ifaces[1].TxBytes != 8765432 {
		t.Fatalf("unexpected eth1 counters: %+v", ifaces[1])
	}
}

var showVrrp = textTable(
	[]string{"Name", "Interface", "VRID", "State", "Priority", "Last Transition"},
	[][]string{
		{"LAN", "eth0", "1", "MASTER", "200", "1d 02h 03m 04s"},
		{"WAN", "eth1", "2", "BACKUP", "100", "0d 00h 12m 00s"},
	},
)

func TestParseVRRP(t *testing.T) {
	st := parseVRRP(showVrrp)
	if st.State != "MASTER" {
		t.Fatalf("expected MASTER, got %q (%+v)", st.State, st.Instances)
	}
	if len(st.Instances) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(st.Instances))
	}
	if st.Instances[1]["name"] != "WAN" || st.Instances[1]["interface"] != "eth1" {
		t.Fatalf("unexpected instance: %+v", st.Instances[1])
	}
}

func TestParseVRRPEmpty(t *testing.T) {
	if st := parseVRRP(""); st.State != "" || len(st.Instances) != 0 {
		t.Fatalf("expected an empty VRRP status, got %+v", st)
	}
}

func TestParseTableIgnoresProse(t *testing.T) {
	// The fallback header detection must not fire on the route legend ...
	if tbl := parseTable("Codes: K - kernel route, C - connected\n       > - selected route, * - FIB route\n"); len(tbl.rows) != 0 {
		t.Fatalf("prose was parsed as a table: %+v", tbl)
	}
	// ... nor on the "RX:  bytes ..." lines of the interface blocks.
	if tbl := parseTable("    RX:  bytes    packets     errors    dropped    overrun      mcast\n     1407493099    1054841          0          0          0        120\n"); len(tbl.rows) != 0 {
		t.Fatalf("interface counters were parsed as a table: %+v", tbl)
	}
}

func TestParseTableWithoutSeparator(t *testing.T) {
	// Some op-mode commands print a table without the line of dashes. The
	// fixture is hand-aligned to the header, so the column offsets stay intact.
	text := "Original src     Original dst     Original bytes  Protocol\n" +
		"192.0.2.101      8.8.8.8                    420   tcp\n"
	flows := parseConntrackTable(text)
	if len(flows) != 1 || flows[0].OrigSrc != "192.0.2.101" || flows[0].OrigBytes != 420 || flows[0].Protocol != "tcp" {
		t.Fatalf("fallback table parsing failed: %+v", flows)
	}
}

// wireguardSummary is a `show interfaces wireguard <if> summary` fixture in the
// shape VyOS 2026.11 prints it (RFC 5737 addresses, generic peer names): an
// interface block, then one block per peer. "site-b" has handshaken and moved
// traffic, "laptop" never connected (no handshake, no transfer).
const wireguardSummary = `interface: wg01
  description: VPN-to-site-b
  public key: 9TQLuZBnokXhuS3Jp7oD7on71nfB5Lr7ojSqxL1m7Tw=
  private key: (hidden)
  listening port: 52891

  peer: laptop
    public key: 7XDhx9ZfP1jmAfI5BGL02M3GNBmFrRmUnF6ytqr7jVo=
    allowed ips: 192.0.2.10/32
    persistent keepalive: every 25 seconds

  peer: site-b
    public key: Pgcfr/H/3l5h5GxGU5YMaOQuGnP7Kv6ViD231LfC/1I=
    latest handshake: 0:01:51
    status: active
    endpoint: 198.51.100.7:58832
    allowed ips: 198.51.100.0/23, 0.0.0.0/0
    transfer: 6 GB received, 200 GB sent
`

func TestParseWireguardSummary(t *testing.T) {
	peers := parseWireguardSummary(wireguardSummary)
	if len(peers) != 2 {
		t.Fatalf("expected 2 peers, got %d: %+v", len(peers), peers)
	}
	// The interface-level fields (public key, listening port, description) must
	// not leak into the peer list.
	if peers[0].Name != "laptop" || peers[1].Name != "site-b" {
		t.Fatalf("unexpected peer names: %+v", peers)
	}

	never := peers[0]
	if never.HandshakeKnown || never.HasTransfer || never.Up() {
		t.Fatalf("a peer that never connected must be reported as down: %+v", never)
	}
	if never.AllowedIPs != "192.0.2.10/32" || never.Endpoint != "" {
		t.Fatalf("unexpected never-connected peer: %+v", never)
	}

	up := peers[1]
	if !up.HandshakeKnown || up.HandshakeSeconds != 111 || !up.Up() {
		t.Fatalf("handshake not parsed: %+v", up)
	}
	if up.Status != "active" || up.Endpoint != "198.51.100.7:58832" {
		t.Fatalf("unexpected peer state: %+v", up)
	}
	if up.AllowedIPs != "198.51.100.0/23, 0.0.0.0/0" {
		t.Fatalf("multiple allowed ips not kept: %+v", up)
	}
	if !up.HasTransfer || up.RxBytes != 6<<30 || up.TxBytes != 200<<30 {
		t.Fatalf("transfer not parsed: %+v", up)
	}
}

func TestParseWireguardSummaryEmpty(t *testing.T) {
	if peers := parseWireguardSummary(""); peers != nil {
		t.Fatalf("empty output must yield no peers, got %+v", peers)
	}
	// An interface without peers: only the interface block.
	only := "interface: wg01\n  description: none\n  public key: abc=\n  listening port: 51820\n"
	if peers := parseWireguardSummary(only); len(peers) != 0 {
		t.Fatalf("an interface without peers must yield no peers, got %+v", peers)
	}
}

func TestPeerUpThreshold(t *testing.T) {
	cases := map[int64]bool{0: true, 179: true, 180: true, 181: false, 3600: false}
	for secs, want := range cases {
		p := wgPeer{HandshakeKnown: true, HandshakeSeconds: secs}
		if got := p.Up(); got != want {
			t.Errorf("handshake %ds: Up() = %v, want %v", secs, got, want)
		}
	}
}

func TestParseHandshakeDuration(t *testing.T) {
	cases := map[string]struct {
		want int64
		ok   bool
	}{
		"0:01:51":                              {111, true},
		"0:00:05":                              {5, true},
		"1:02:03":                              {3723, true},
		"1 day, 2 hours":                       {26 * 3600, true},
		"1 day, 2 hours, 3 minutes, 4 seconds": {26*3600 + 3*60 + 4, true},
		"45 seconds":                           {45, true},
		"2 hours ago":                          {7200, true},
		"":                                     {0, false},
		"never":                                {0, false},
	}
	for in, want := range cases {
		got, ok := parseHandshakeDuration(in)
		if ok != want.ok || got != want.want {
			t.Errorf("parseHandshakeDuration(%q) = %d,%v want %d,%v", in, got, ok, want.want, want.ok)
		}
	}
}

func TestParseByteSizeAndTransfer(t *testing.T) {
	sizes := map[string]struct {
		want int64
		ok   bool
	}{
		"512 B":    {512, true},
		"6 GB":     {6 << 30, true},
		"1 KiB":    {1 << 10, true},
		"1.5 MiB":  {1 << 20 * 3 / 2, true},
		"2 TiB":    {2 << 40, true},
		"nonsense": {0, false},
	}
	for in, want := range sizes {
		got, ok := parseByteSize(in)
		if ok != want.ok || got != want.want {
			t.Errorf("parseByteSize(%q) = %d,%v want %d,%v", in, got, ok, want.want, want.ok)
		}
	}

	rx, tx, ok := parseTransfer("6 GB received, 200 GB sent")
	if !ok || rx != 6<<30 || tx != 200<<30 {
		t.Fatalf("parseTransfer = %d, %d, %v", rx, tx, ok)
	}
	rx, tx, ok = parseTransfer("1 KB received, 401 KB sent")
	if !ok || rx != 1<<10 || tx != 401<<10 {
		t.Fatalf("parseTransfer = %d, %d, %v", rx, tx, ok)
	}
	if _, _, ok := parseTransfer("garbage"); ok {
		t.Fatal("garbage must not parse as a transfer")
	}
}
