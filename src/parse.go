package main

import (
	"bytes"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Generic parser for the aligned tables printed by VyOS op-mode commands.
//
// Every table has a header line, a line of dashes and then the data rows. The
// column spans are derived from the header/separator line so that multi-word
// column names ("Lease expiration", "Original bytes") and column order changes
// need no code change.
// ---------------------------------------------------------------------------

type tableColumn struct {
	name  string
	start int
	end   int // -1: until the end of the row
}

type cliTable struct {
	columns []tableColumn
	rows    []map[string]string
}

var (
	multiSpaceRe   = regexp.MustCompile(` {2,}`)
	headerFieldRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 ./_()#%+-]*$`)
	clockAgeRe     = regexp.MustCompile(`^(\d+):([0-5]\d):([0-5]\d)$`)
	frrAgeRe       = regexp.MustCompile(`^(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?$`)
	conntrackProto = map[string]bool{
		"tcp": true, "udp": true, "icmp": true, "icmpv6": true, "ipv6-icmp": true,
		"dccp": true, "sctp": true, "gre": true, "unknown": true,
	}
)

func splitLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

// parseTable extracts the first aligned table of an op-mode output.
func parseTable(text string) cliTable {
	lines := splitLines(text)

	// Preferred: header line followed by a line of dashes.
	for i := 0; i+1 < len(lines); i++ {
		if !isSeparatorLine(lines[i+1]) || strings.TrimSpace(lines[i]) == "" {
			continue
		}
		cols := columnsFromSeparator(lines[i+1])
		if len(cols) < 2 {
			continue
		}
		for idx := range cols {
			cols[idx].name = normalizeHeader(sliceLine(lines[i], cols[idx].start, cols[idx].end))
		}
		return cliTable{columns: cols, rows: collectRows(lines, i+2, cols)}
	}

	// Fallback: a header whose fields are separated by two or more spaces and
	// that does not look like prose or a section header ("RX:  bytes ...").
	for i := 0; i+1 < len(lines); i++ {
		cols := columnsFromHeader(lines[i])
		if len(cols) < 3 || len(strings.Fields(lines[i+1])) < 2 {
			continue
		}
		return cliTable{columns: cols, rows: collectRows(lines, i+1, cols)}
	}

	return cliTable{}
}

func collectRows(lines []string, from int, cols []tableColumn) []map[string]string {
	var rows []map[string]string
	for i := from; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" || isSeparatorLine(lines[i]) {
			break
		}
		rows = append(rows, splitRow(lines[i], cols))
	}
	return rows
}

func isSeparatorLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	dashes := 0
	for _, r := range t {
		switch r {
		case '-':
			dashes++
		case ' ', '+', '=':
		default:
			return false
		}
	}
	return dashes >= 2
}

func columnsFromSeparator(sep string) []tableColumn {
	var cols []tableColumn
	start := -1
	for i, r := range sep {
		if r == '-' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			cols = append(cols, tableColumn{start: start, end: i})
			start = -1
		}
	}
	if start >= 0 {
		cols = append(cols, tableColumn{start: start, end: len(sep)})
	}
	for i := range cols {
		if i+1 < len(cols) {
			cols[i].end = cols[i+1].start
		} else {
			cols[i].end = -1
		}
	}
	return cols
}

func columnsFromHeader(hdr string) []tableColumn {
	var cols []tableColumn
	inField := false
	start := 0
	for i := 0; i < len(hdr); i++ {
		if hdr[i] == ' ' || hdr[i] == '\t' {
			if !inField {
				continue
			}
			run := 1
			for j := i + 1; j < len(hdr) && (hdr[j] == ' ' || hdr[j] == '\t'); j++ {
				run++
			}
			if run < 2 && i+1 < len(hdr) {
				continue
			}
			cols = append(cols, tableColumn{start: start, end: i})
			inField = false
			continue
		}
		if !inField {
			inField, start = true, i
		}
	}
	if inField {
		cols = append(cols, tableColumn{start: start, end: len(hdr)})
	}
	for i := range cols {
		name := strings.TrimSpace(hdr[cols[i].start:cols[i].end])
		if !headerFieldRe.MatchString(name) {
			return nil
		}
		cols[i].name = normalizeHeader(name)
		if i+1 < len(cols) {
			cols[i].end = cols[i+1].start
		} else {
			cols[i].end = -1
		}
	}
	return cols
}

func splitRow(line string, cols []tableColumn) map[string]string {
	row := make(map[string]string, len(cols))
	for _, c := range cols {
		if c.name == "" {
			continue
		}
		row[c.name] = sliceLine(line, c.start, c.end)
	}
	return row
}

func sliceLine(line string, start, end int) string {
	if start > len(line) {
		start = len(line)
	}
	if end < 0 || end > len(line) {
		end = len(line)
	}
	if end < start {
		end = start
	}
	return strings.TrimSpace(line[start:end])
}

func normalizeHeader(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ":")
	n = strings.Join(strings.Fields(n), " ")
	switch n {
	case "hardware address":
		return "mac address"
	case "ip", "ipv4 address":
		return "ip address"
	case "original source":
		return "original src"
	case "original destination":
		return "original dst"
	case "reply source":
		return "reply src"
	case "reply destination":
		return "reply dst"
	case "proto":
		return "protocol"
	case "expires at", "lease expire", "expire":
		return "lease expiration"
	case "starts at":
		return "lease start"
	case "host name", "client hostname":
		return "hostname"
	}
	return n
}

// cell returns the first non-empty value of the given column names.
func cell(row map[string]string, names ...string) string {
	for _, n := range names {
		if v, ok := row[n]; ok && v != "" {
			return v
		}
	}
	return ""
}

// parseCount parses an integer counter, tolerating thousands separators.
func parseCount(s string) int64 {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ---------------------------------------------------------------------------
// Routing table (`show ip route`)
// ---------------------------------------------------------------------------

type route struct {
	Raw       string
	Protocol  string // route source code, e.g. "K" (kernel), "S" (static), "C"
	Prefix    string
	PrefixLen int
	NextHop   string
	Interface string
	Age       time.Duration
	HasAge    bool
	Selected  bool // '>' - best route selected for the RIB
	Fib       bool // '*' - installed in the forwarding table
}

// parseRoutes returns every route the routing table marks as selected ('>').
func parseRoutes(text string) []route {
	var routes []route
	for _, line := range splitLines(text) {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.Contains(fields[0], ">") {
			continue
		}
		prefix := fields[1]
		if !strings.Contains(prefix, "/") {
			continue
		}
		r := route{
			Raw:      strings.TrimSpace(line),
			Protocol: strings.TrimRight(fields[0], ">*"),
			Prefix:   prefix,
			Selected: true,
			Fib:      strings.Contains(fields[0], "*"),
		}
		_, lenStr, _ := strings.Cut(prefix, "/")
		r.PrefixLen, _ = strconv.Atoi(lenStr)

		// K>* 0.0.0.0/0 [0/11] via 198.51.100.1, eth1, 09:21:05
		for i, f := range fields {
			if f != "via" || i+1 >= len(fields) {
				continue
			}
			parts := strings.Split(strings.Join(fields[i+1:], " "), ",")
			r.NextHop = strings.TrimSpace(parts[0])
			if len(parts) > 1 {
				if nf := strings.Fields(parts[1]); len(nf) > 0 {
					r.Interface = nf[0]
				}
			}
			if len(parts) > 2 {
				if d, ok := parseRouteAge(strings.TrimSpace(parts[len(parts)-1])); ok {
					r.Age, r.HasAge = d, true
				}
			}
			break
		}
		routes = append(routes, r)
	}
	return routes
}

// isDefaultPrefix reports whether a prefix can carry the internet default
// route. 0.0.0.0/1 + 128.0.0.0/1 are the two halves of IPv4: VyOS setups use
// them to shadow a 0.0.0.0/0 fallback route with a preferred uplink.
func isDefaultPrefix(prefix string) bool {
	switch prefix {
	case "0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1":
		return true
	}
	return false
}

// selectDefaultRoute picks the selected default route that is actually used for
// the traffic: the most specific prefix wins (a /1 pair shadows a /0), ties are
// broken by prefix order so the result is stable.
func selectDefaultRoute(routes []route) *route {
	var candidates []route
	for _, r := range routes {
		if r.Selected && r.NextHop != "" && isDefaultPrefix(r.Prefix) {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].PrefixLen != candidates[j].PrefixLen {
			return candidates[i].PrefixLen > candidates[j].PrefixLen
		}
		return candidates[i].Prefix < candidates[j].Prefix
	})
	return &candidates[0]
}

// parseRouteAge parses the route age FRR appends to a route: "09:21:05" below
// one day, "1d02h03m" (or "3w1d02h03m") above it.
func parseRouteAge(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if m := clockAgeRe.FindStringSubmatch(s); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		sec, _ := strconv.Atoi(m[3])
		return time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute + time.Duration(sec)*time.Second, true
	}
	m := frrAgeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	if m[1] == "" && m[2] == "" && m[3] == "" && m[4] == "" {
		return 0, false
	}
	var d time.Duration
	add := func(v string, unit time.Duration) {
		if v == "" {
			return
		}
		n, _ := strconv.Atoi(v)
		d += time.Duration(n) * unit
	}
	add(m[1], 7*24*time.Hour)
	add(m[2], 24*time.Hour)
	add(m[3], time.Hour)
	add(m[4], time.Minute)
	return d, true
}

// ---------------------------------------------------------------------------
// DHCP server leases (`show dhcp server leases`)
// ---------------------------------------------------------------------------

type dhcpLease struct {
	IP              string
	MAC             string
	State           string
	LeaseStart      string
	LeaseExpiration string
	Remaining       string
	Pool            string
	Hostname        string
	Origin          string
}

func parseDHCPLeases(text string) []dhcpLease {
	var out []dhcpLease
	for _, row := range parseTable(text).rows {
		ip := cell(row, "ip address")
		if net.ParseIP(ip) == nil {
			continue
		}
		out = append(out, dhcpLease{
			IP:              ip,
			MAC:             cell(row, "mac address"),
			State:           cell(row, "state"),
			LeaseStart:      cell(row, "lease start"),
			LeaseExpiration: cell(row, "lease expiration"),
			Remaining:       cell(row, "remaining"),
			Pool:            cell(row, "pool"),
			Hostname:        cell(row, "hostname"),
			Origin:          cell(row, "origin"),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Conntrack (`show conntrack table ipv4`)
// ---------------------------------------------------------------------------

type conntrackFlow struct {
	OrigSrc      string
	OrigDst      string
	OrigPackets  int64
	OrigBytes    int64
	ReplySrc     string
	ReplyDst     string
	ReplyPackets int64
	ReplyBytes   int64
	Protocol     string
	State        string
	Zone         string
}

// hostOf returns the address part of a `host:port` pair. The conntrack table
// prints addresses with their port ("192.0.2.1:51234"); the aggregation keys
// on the bare address. A value without a port is returned unchanged.
func hostOf(s string) string {
	if h, _, err := net.SplitHostPort(s); err == nil {
		return h
	}
	return s
}

// parseConntrackTable parses the tabular conntrack output
// (Original src / Original dst / Original bytes / ... / Protocol / State).
func parseConntrackTable(text string) []conntrackFlow {
	var out []conntrackFlow
	for _, row := range parseTable(text).rows {
		src := cell(row, "original src")
		if src == "" {
			continue
		}
		out = append(out, conntrackFlow{
			OrigSrc:      hostOf(src),
			OrigDst:      hostOf(cell(row, "original dst")),
			OrigPackets:  parseCount(cell(row, "original packets")),
			OrigBytes:    parseCount(cell(row, "original bytes")),
			ReplySrc:     hostOf(cell(row, "reply src")),
			ReplyDst:     hostOf(cell(row, "reply dst")),
			ReplyPackets: parseCount(cell(row, "reply packets")),
			ReplyBytes:   parseCount(cell(row, "reply bytes")),
			Protocol:     strings.ToLower(cell(row, "protocol")),
			State:        cell(row, "state"),
			Zone:         cell(row, "zone"),
		})
	}
	return out
}

// parseConntrackLines parses the classic one-line-per-flow output of
// `conntrack -L`, which older (and possibly some current) VyOS releases print
// for `show conntrack table`. Byte counters only exist when the router has
// nf_conntrack_acct enabled.
func parseConntrackLines(text string) []conntrackFlow {
	var out []conntrackFlow
	for _, line := range splitLines(text) {
		fields := strings.Fields(line)
		if len(fields) < 3 || !conntrackProto[strings.ToLower(fields[0])] {
			continue
		}
		f := conntrackFlow{Protocol: strings.ToLower(fields[0])}
		dir := 0
		for _, tok := range fields[1:] {
			key, val, isPair := strings.Cut(tok, "=")
			if !isPair {
				if f.State == "" && !isNumeric(tok) && !strings.HasPrefix(tok, "[") {
					f.State = tok
				}
				continue
			}
			switch key {
			case "src":
				if f.OrigSrc == "" {
					f.OrigSrc, dir = val, 0
				} else {
					f.ReplySrc, dir = val, 1
				}
			case "dst":
				if f.OrigDst == "" {
					f.OrigDst, dir = val, 0
				} else {
					f.ReplyDst, dir = val, 1
				}
			case "bytes":
				if dir == 0 {
					f.OrigBytes = parseCount(val)
				} else {
					f.ReplyBytes = parseCount(val)
				}
			case "packets":
				if dir == 0 {
					f.OrigPackets = parseCount(val)
				} else {
					f.ReplyPackets = parseCount(val)
				}
			}
		}
		if f.OrigSrc != "" {
			out = append(out, f)
		}
	}
	return out
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// clientTraffic is the per-source-IP aggregation of the conntrack table.
type clientTraffic struct {
	IP           string
	Flows        int
	OrigPackets  int64
	OrigBytes    int64
	ReplyPackets int64
	ReplyBytes   int64
	Protocols    map[string]int
	States       map[string]int
}

// aggregateConntrack groups the flows per original source address (the LAN
// client that opened them).
func aggregateConntrack(flows []conntrackFlow) map[string]*clientTraffic {
	out := make(map[string]*clientTraffic)
	for _, f := range flows {
		if net.ParseIP(f.OrigSrc) == nil {
			continue
		}
		c := out[f.OrigSrc]
		if c == nil {
			c = &clientTraffic{IP: f.OrigSrc, Protocols: map[string]int{}, States: map[string]int{}}
			out[f.OrigSrc] = c
		}
		c.Flows++
		c.OrigPackets += f.OrigPackets
		c.OrigBytes += f.OrigBytes
		c.ReplyPackets += f.ReplyPackets
		c.ReplyBytes += f.ReplyBytes
		if f.Protocol != "" {
			c.Protocols[f.Protocol]++
		}
		if f.State != "" {
			c.States[f.State]++
		}
	}
	return out
}

// bytesAccounted reports whether the router collects per-flow byte counters
// (nf_conntrack_acct). When it does not, every byte counter is zero and the
// dashboard blanks the byte columns instead of showing misleading zeros.
func bytesAccounted(flows []conntrackFlow) bool {
	for _, f := range flows {
		if f.OrigBytes > 0 || f.ReplyBytes > 0 {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Interfaces (`show interfaces`)
// ---------------------------------------------------------------------------

type ifaceInfo struct {
	Name        string
	Address     string
	State       string // "u/u" style state/link code
	Description string
	Up          bool
	RxBytes     int64
	RxPackets   int64
	TxBytes     int64
	TxPackets   int64
}

func parseInterfaces(text string) []ifaceInfo {
	lines := splitLines(text)
	tbl := parseTable(text)

	index := map[string]*ifaceInfo{}
	var order []string
	get := func(name string) *ifaceInfo {
		it := index[name]
		if it == nil {
			it = &ifaceInfo{Name: name}
			index[name] = it
			order = append(order, name)
		}
		return it
	}

	for _, row := range tbl.rows {
		name := cell(row, "interface", "ifname", "name")
		if name == "" {
			continue
		}
		if _, seen := index[name]; seen {
			continue
		}
		sl := cell(row, "s/l", "state/link")
		admin, link, _ := strings.Cut(sl, "/")
		it := get(name)
		it.Address = cell(row, "ip address", "address")
		it.State = sl
		it.Description = cell(row, "description")
		it.Up = strings.EqualFold(admin, "u") && strings.EqualFold(link, "u")
	}

	// Per-interface blocks hold the cumulative RX/TX counters.
	cur := ""
	rxPending, txPending := false, false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			rxPending, txPending = false, false
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			if _, ok := index[t]; ok || blockStartsWith(lines, i) {
				cur = t
				get(cur)
			}
			rxPending, txPending = false, false
			continue
		}
		switch {
		case strings.HasPrefix(t, "RX:"):
			rxPending = true
			continue
		case strings.HasPrefix(t, "TX:"):
			txPending = true
			continue
		}
		if (rxPending || txPending) && cur != "" {
			if f := strings.Fields(t); len(f) >= 2 {
				it := get(cur)
				if rxPending {
					it.RxBytes, it.RxPackets = parseCount(f[0]), parseCount(f[1])
				} else {
					it.TxBytes, it.TxPackets = parseCount(f[0]), parseCount(f[1])
				}
				rxPending, txPending = false, false
			}
		}
	}

	ifaces := make([]ifaceInfo, 0, len(order))
	for _, name := range order {
		ifaces = append(ifaces, *index[name])
	}
	return ifaces
}

// blockStartsWith reports whether the line after index i opens an interface
// block (a bare interface name followed by its description or counters).
func blockStartsWith(lines []string, i int) bool {
	for j := i + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" {
			continue
		}
		return strings.HasPrefix(t, "Description:") || strings.HasPrefix(t, "RX:") || strings.HasPrefix(t, "TX:")
	}
	return false
}

// ---------------------------------------------------------------------------
// VRRP (`show vrrp`)
// ---------------------------------------------------------------------------

type vrrpStatus struct {
	State     string
	Instances []map[string]string
}

func parseVRRP(text string) vrrpStatus {
	var st vrrpStatus
	for _, row := range parseTable(text).rows {
		state := cell(row, "state")
		st.Instances = append(st.Instances, row)
		if state != "" && st.State == "" {
			st.State = state
		}
	}
	return st
}

// ---------------------------------------------------------------------------
// Client view assembly
// ---------------------------------------------------------------------------

// buildClients joins the DHCP leases with the per-source conntrack aggregation:
// every lease becomes a client row (also idle ones), and LAN sources with
// traffic but without a lease are listed as well.
func buildClients(leases []dhcpLease, flows []conntrackFlow) []ClientView {
	traffic := aggregateConntrack(flows)

	byIP := map[string]*ClientView{}
	var order []string
	add := func(ip string) *ClientView {
		cv := byIP[ip]
		if cv == nil {
			cv = &ClientView{IP: ip}
			byIP[ip] = cv
			order = append(order, ip)
		}
		return cv
	}

	for _, l := range leases {
		cv := add(l.IP)
		cv.Hostname = l.Hostname
		cv.MAC = l.MAC
		cv.State = l.State
		cv.Remaining = l.Remaining
		cv.LeaseExpiry = l.LeaseExpiration
		cv.Pool = l.Pool
		cv.Leased = true
	}
	for _, ip := range sortedKeys(traffic) {
		t := traffic[ip]
		if _, leased := byIP[ip]; !leased && !isLanCandidate(ip) {
			continue
		}
		cv := add(t.IP)
		cv.Flows = t.Flows
		cv.OrigBytes = t.OrigBytes
		cv.OrigPackets = t.OrigPackets
		cv.ReplyBytes = t.ReplyBytes
		cv.ReplyPackets = t.ReplyPackets
		cv.Protocols = protoList(t.Protocols)
	}

	out := make([]ClientView, 0, len(order))
	for _, ip := range order {
		out = append(out, *byIP[ip])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].OrigBytes != out[j].OrigBytes {
			return out[i].OrigBytes > out[j].OrigBytes
		}
		if out[i].ReplyBytes != out[j].ReplyBytes {
			return out[i].ReplyBytes > out[j].ReplyBytes
		}
		if out[i].Flows != out[j].Flows {
			return out[i].Flows > out[j].Flows
		}
		return lessIP(out[i].IP, out[j].IP)
	})
	return out
}

// documentationNetworks are the address ranges reserved for documentation and
// examples (RFC 5737). They are never used by a real host, so a conntrack source
// in them is a local/test flow rather than a router-originated internet flow.
var documentationNetworks = []netip.Prefix{
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
}

// isLanCandidate filters the conntrack sources that are worth showing without a
// DHCP lease: the addresses of a local network, which are the private (RFC1918)
// ranges and the RFC 5737 documentation ranges. Router-originated flows carry
// the router's own (usually public) address and are dropped.
func isLanCandidate(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return false
	}
	if addr.IsPrivate() {
		return true
	}
	for _, n := range documentationNetworks {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

func lessIP(a, b string) bool {
	pa, pb := net.ParseIP(a), net.ParseIP(b)
	if pa == nil || pb == nil {
		return a < b
	}
	return bytes.Compare(pa.To16(), pb.To16()) < 0
}

func sortedKeys(m map[string]*clientTraffic) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// protoList renders the protocol breakdown as a stable, sorted slice.
func protoList(counts map[string]int) []ProtoCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]ProtoCount, 0, len(counts))
	for proto, n := range counts {
		out = append(out, ProtoCount{Protocol: proto, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Protocol < out[j].Protocol
	})
	return out
}

// ---------------------------------------------------------------------------
// Per-interface counters (`show interfaces ethernet|wireguard <dev>`)
//
// The output is one interface block: a "RX:  bytes packets ..." header line
// followed by the counter values, then a "TX:" header and its values. Only the
// byte and packet counters are needed, so the parser simply takes the first
// numeric line after each header.
// ---------------------------------------------------------------------------

// interfaceCounters holds the cumulative counters of one interface.
type interfaceCounters struct {
	RxBytes   int64
	RxPackets int64
	TxBytes   int64
	TxPackets int64
}

// parseInterfaceCounters extracts the cumulative RX/TX byte and packet counters
// from a `show interfaces <type> <dev>` block. ok is false when no counter line
// was found (e.g. the interface does not exist).
func parseInterfaceCounters(text string) (interfaceCounters, bool) {
	var c interfaceCounters
	var rxSeen, txSeen, ok bool
	lines := splitLines(text)
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		var into *int64
		var intoPkts *int64
		switch {
		case strings.HasPrefix(t, "RX:"):
			into, intoPkts = &c.RxBytes, &c.RxPackets
			rxSeen = true
		case strings.HasPrefix(t, "TX:"):
			into, intoPkts = &c.TxBytes, &c.TxPackets
			txSeen = true
		default:
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			f := strings.Fields(lines[j])
			if len(f) == 0 {
				continue
			}
			// The counter line is all numbers; stop at a non-numeric line.
			if _, err := strconv.ParseInt(strings.ReplaceAll(f[0], ",", ""), 10, 64); err != nil {
				break
			}
			*into = parseCount(f[0])
			if len(f) > 1 {
				*intoPkts = parseCount(f[1])
			}
			ok = true
			break
		}
	}
	if !rxSeen || !txSeen {
		return c, false
	}
	return c, ok
}

// ---------------------------------------------------------------------------
// WireGuard interfaces (`show interfaces wireguard`)
// ---------------------------------------------------------------------------

// wgInterface is one WireGuard interface from the summary table.
type wgInterface struct {
	Name        string
	Address     string
	State       string // "u/u", "d/d", ...
	Description string
	Up          bool
	Peers       int // configured peer count (`... <if> peers`)
}

// parseWireguardInterfaces parses the `show interfaces wireguard` table
// (Interface / IP Address / S/L / Description).
func parseWireguardInterfaces(text string) []wgInterface {
	var out []wgInterface
	for _, row := range parseTable(text).rows {
		name := cell(row, "interface", "ifname", "name")
		if name == "" {
			continue
		}
		sl := cell(row, "s/l", "state/link")
		admin, link, _ := strings.Cut(sl, "/")
		out = append(out, wgInterface{
			Name:        name,
			Address:     cell(row, "ip address", "address"),
			State:       sl,
			Description: cell(row, "description"),
			Up:          strings.EqualFold(admin, "u") && strings.EqualFold(link, "u"),
		})
	}
	return out
}

// countWireguardPeers counts the configured peer public keys printed by
// `show interfaces wireguard <if> peers` (one key per line). Only lines that
// look like a base64 WireGuard key are counted, so a stray header or banner is
// ignored.
func countWireguardPeers(text string) int {
	n := 0
	for _, line := range splitLines(text) {
		t := strings.TrimSpace(line)
		if len(t) >= 40 && strings.Contains(t, "=") {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// WireGuard peers (`show interfaces wireguard <if> summary`)
//
// The summary prints the interface block (description, public key, listening
// port) and then one indented block per configured peer:
//
//	interface: wg01
//	  description: VPN-to-wg01
//	  public key: <pub>
//	  private key: (hidden)
//	  listening port: 52891
//
//	  peer: site-b
//	    public key: <pub>
//	    latest handshake: 0:01:51
//	    status: active
//	    endpoint: 198.51.100.7:58832
//	    allowed ips: 192.0.2.0/23, 0.0.0.0/0
//	    transfer: 6 GB received, 200 GB sent
//
// The fields below `latest handshake`/`transfer` are only printed when they are
// known, so a peer that never connected carries neither. The interface-level
// fields before the first peer - and the private key, which the router prints
// as "(hidden)" anyway - are never surfaced.
// ---------------------------------------------------------------------------

// wgPeer is one runtime peer of a WireGuard interface.
type wgPeer struct {
	Name             string
	Endpoint         string
	AllowedIPs       string
	Status           string
	HandshakeSeconds int64
	HandshakeKnown   bool
	RxBytes          int64
	TxBytes          int64
	HasTransfer      bool
}

// wgHandshakeUp is the handshake age up to which a peer counts as up: while
// traffic flows WireGuard rekeys well within this window.
const wgHandshakeUp = 3 * time.Minute

// Up reports whether the peer is carrying traffic: it has handshaken recently
// enough. A peer without a handshake (never connected) is never up.
func (p wgPeer) Up() bool {
	return p.HandshakeKnown && time.Duration(p.HandshakeSeconds)*time.Second <= wgHandshakeUp
}

// parseWireguardSummary parses the per-peer blocks of `show interfaces
// wireguard <if> summary` (one block per peer, opened by a "peer: <name>"
// line).
func parseWireguardSummary(text string) []wgPeer {
	var peers []wgPeer
	cur := -1 // index of the peer the current line belongs to, -1 before the first
	for _, line := range splitLines(text) {
		t := strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(t, "peer:"); ok {
			name = strings.TrimSpace(name)
			if name == "" {
				cur = -1
				continue
			}
			peers = append(peers, wgPeer{Name: name})
			cur = len(peers) - 1
			continue
		}
		if cur < 0 {
			continue // interface-level field, before the first peer
		}
		key, val, isPair := strings.Cut(t, ":")
		if !isPair {
			continue
		}
		key, val = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(val)
		p := &peers[cur]
		switch key {
		case "endpoint":
			p.Endpoint = val
		case "allowed ips":
			// Multiple allowed-ips are printed comma-separated on one line;
			// keep appending when the router spreads them over several lines.
			p.AllowedIPs = joinList(p.AllowedIPs, val)
		case "status":
			p.Status = val
		case "latest handshake":
			if secs, ok := parseHandshakeDuration(val); ok {
				p.HandshakeSeconds, p.HandshakeKnown = secs, true
			}
		case "transfer":
			if rx, tx, ok := parseTransfer(val); ok {
				p.RxBytes, p.TxBytes, p.HasTransfer = rx, tx, true
			}
		}
	}
	return peers
}

// joinList appends b to the comma-separated list a.
func joinList(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + ", " + b
}

var (
	clockDurationRe = regexp.MustCompile(`^(\d+):([0-5]\d):([0-5]\d)$`)
	handshakePartRe = regexp.MustCompile(`^(\d+)\s*(weeks?|days?|hours?|minutes?|seconds?)$`)
	byteSizeRe      = regexp.MustCompile(`^([\d.]+)\s*([A-Za-z]+)$`)
)

// parseHandshakeDuration parses the "latest handshake" age, in seconds. VyOS
// prints it either as a clock ("0:01:51") or in words ("1 day, 2 hours"),
// optionally followed by "ago"; both are accepted (best effort).
func parseHandshakeDuration(s string) (int64, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSpace(strings.TrimSuffix(s, "ago"))
	if s == "" {
		return 0, false
	}
	if m := clockDurationRe.FindStringSubmatch(s); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		sec, _ := strconv.Atoi(m[3])
		return int64(h*3600 + mi*60 + sec), true
	}
	total := int64(0)
	found := false
	for _, part := range strings.Split(s, ",") {
		m := handshakePartRe.FindStringSubmatch(strings.TrimSpace(part))
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		var unit int64
		switch strings.TrimSuffix(m[2], "s") {
		case "week":
			unit = 7 * 86400
		case "day":
			unit = 86400
		case "hour":
			unit = 3600
		case "minute":
			unit = 60
		case "second":
			unit = 1
		default:
			continue
		}
		total += int64(n) * unit
		found = true
	}
	return total, found
}

// parseByteSize parses a "<number> <unit>" size. VyOS prints binary units as
// "KiB/MiB/GiB/TiB" and also as "KB/MB/GB/TB"; both are read as powers of 1024.
func parseByteSize(s string) (int64, bool) {
	m := byteSizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	mult, ok := byteUnitMultiplier(m[2])
	if !ok {
		return 0, false
	}
	return int64(v * float64(mult)), true
}

func byteUnitMultiplier(unit string) (int64, bool) {
	switch strings.ToUpper(strings.TrimSpace(unit)) {
	case "B":
		return 1, true
	case "KB", "KIB":
		return 1 << 10, true
	case "MB", "MIB":
		return 1 << 20, true
	case "GB", "GIB":
		return 1 << 30, true
	case "TB", "TIB":
		return 1 << 40, true
	case "PB", "PIB":
		return 1 << 50, true
	}
	return 0, false
}

// parseTransfer parses the per-peer counters "6 GB received, 200 GB sent" into
// received (rx) and sent (tx) bytes.
func parseTransfer(s string) (rx, tx int64, ok bool) {
	for _, part := range strings.Split(s, ",") {
		fields := strings.Fields(part)
		if len(fields) < 2 {
			continue
		}
		size := strings.Join(fields[:len(fields)-1], " ")
		n, valid := parseByteSize(size)
		switch strings.ToLower(fields[len(fields)-1]) {
		case "received":
			if valid {
				rx, ok = n, true
			}
		case "sent":
			if valid {
				tx, ok = n, true
			}
		}
	}
	return rx, tx, ok
}

// ---------------------------------------------------------------------------
// Ping (`/ping`)
// ---------------------------------------------------------------------------

var (
	pingRttRe  = regexp.MustCompile(`rtt min/avg/max/(?:mdev|stddev) = [\d.]+/([\d.]+)/`)
	pingLossRe = regexp.MustCompile(`([\d.]+)% packet loss`)
)

// parsePing extracts the average round-trip time (ms) and the packet loss (%)
// from the output of the VyOS `/ping` endpoint.
func parsePing(text string) (avgMs float64, lossPct float64, ok bool) {
	if m := pingRttRe.FindStringSubmatch(text); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			avgMs = v
			ok = true
		}
	}
	if m := pingLossRe.FindStringSubmatch(text); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			lossPct = v
			ok = true
		}
	}
	return avgMs, lossPct, ok
}
