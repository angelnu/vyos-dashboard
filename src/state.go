package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// maxHistory is how many switch events are kept (in memory and on disk).
const maxHistory = 200

// App holds the dashboard state: the running configuration, the router
// clients, the last status and the failover history.
type App struct {
	cfg     Config
	routers []*routerClient

	mu         sync.RWMutex
	latest     *StatusResponse
	ready      bool
	history    []SwitchEvent
	currentWan string

	// uplinks are the configured uplinks with their display label resolved
	// for the current poll (see resolveUplinks); it is replaced - never
	// mutated - by every poll, so readers may keep the slice they read.
	uplinks []Uplink

	// samples is the throughput history per series key, latency the ping
	// history per uplink label; lastPing throttles the latency polling.
	samples  map[string]*sampleSeries
	latency  map[string]*latencySeries
	lastPing time.Time
}

// NewApp builds the application from the configuration.
func NewApp(cfg Config) (*App, error) {
	a := &App{
		cfg:     cfg,
		samples: map[string]*sampleSeries{},
		latency: map[string]*latencySeries{},
	}
	for _, r := range cfg.Routers {
		a.routers = append(a.routers, newRouterClient(r.Name, r.URL, r.Key))
	}
	if len(a.routers) == 0 {
		return nil, errors.New("no router configured")
	}
	if file := cfg.DataFile(); file != "" {
		if err := a.loadHistory(file); err != nil {
			log.Printf("could not load failover history from %s: %v", file, err)
		}
	}
	if file := cfg.SampleFile(); file != "" {
		if err := a.loadSamples(file); err != nil {
			log.Printf("could not load samples from %s: %v", file, err)
		}
	}
	return a, nil
}

// Start polls once (so the first page has data) and then in the background
// until the context is cancelled.
func (a *App) Start(ctx context.Context) {
	a.pollOnce(ctx)
	log.Printf("initial poll done, refreshing every %s", a.cfg.PollInterval)

	go func() {
		ticker := time.NewTicker(a.cfg.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.pollOnce(ctx)
			}
		}
	}()
}

// pollOnce reads all routers (in parallel - they are independent HTTP APIs) and
// replaces the published status. It also samples the throughput counters and,
// at their own cadence, the uplink latency.
func (a *App) pollOnce(ctx context.Context) {
	snaps := make([]routerSnapshot, len(a.routers))
	var wg sync.WaitGroup
	for i, rc := range a.routers {
		wg.Add(1)
		go func(i int, rc *routerClient) {
			defer wg.Done()
			snaps[i] = rc.snapshot(ctx)
		}(i, rc)
	}
	wg.Wait()

	// The display name of an uplink comes from the router (the description of
	// the uplink's interface) unless the configuration overrides it, so the
	// effective uplinks are resolved once per poll - before anything reads
	// them.
	uplinks := a.resolveUplinks(snaps)
	a.mu.Lock()
	a.uplinks = uplinks
	a.mu.Unlock()

	now := time.Now().UTC()
	status := a.buildStatus(snaps, now)

	// Throughput and latency are read from the router that carries the traffic
	// (the VRRP MASTER), so the counters are coherent across polls.
	active := a.activeRouter(snaps, status)
	targets := a.counterTargets(status.Tunnels)
	rates := a.sampleThroughput(ctx, active, targets, now)
	for i := range status.Tunnels {
		if rate, ok := rates["tunnel:"+status.Tunnels[i].Name]; ok {
			status.Tunnels[i].RxBps = rate.RxBps
			status.Tunnels[i].TxBps = rate.TxBps
		}
	}
	status.Latency = a.sampleLatency(ctx, active, now)
	if len(targets) > 0 {
		a.saveSamples()
	}

	a.mu.Lock()
	a.latest = &status
	a.ready = true
	a.mu.Unlock()
}

// resolveUplinks returns a copy of the configured uplinks with the display
// label resolved: the explicit label when set, else the description of the
// uplink's interface as reported by the routers, else the next-hop. The
// descriptions come from `show interfaces` (snap.ifaces), which is read every
// poll anyway - no extra API call is needed. When several routers report the
// same interface, the first non-empty description in snapshot order wins.
func (a *App) resolveUplinks(snaps []routerSnapshot) []Uplink {
	descriptions := map[string]string{}
	for _, snap := range snaps {
		for _, it := range snap.ifaces {
			if it.Description == "" {
				continue
			}
			if _, ok := descriptions[it.Name]; !ok {
				descriptions[it.Name] = it.Description
			}
		}
	}
	return resolveUplinkLabels(a.cfg.Uplinks, descriptions)
}

// effectiveUplinks returns the uplinks of the current poll with their display
// labels resolved. Before the first poll - and whenever no interface
// description has been seen - this is the configured uplinks, so an empty label
// still reads as the next-hop address.
func (a *App) effectiveUplinks() []Uplink {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.uplinks == nil {
		return resolveUplinkLabels(a.cfg.Uplinks, nil)
	}
	return a.uplinks
}

// activeRouter returns the client of the router that carries the traffic: the
// MASTER router of the active WAN, else the first router that answered.
func (a *App) activeRouter(snaps []routerSnapshot, status StatusResponse) *routerClient {
	byName := func(name string) *routerClient {
		for _, rc := range a.routers {
			if rc.name == name {
				return rc
			}
		}
		return nil
	}
	if status.ActiveWan != nil {
		if rc := byName(status.ActiveWan.Router); rc != nil {
			return rc
		}
	}
	for _, snap := range snaps {
		if snap.ok {
			if rc := byName(snap.name); rc != nil {
				return rc
			}
		}
	}
	return nil
}

// Snapshot returns the last status (nil before the first poll completed).
func (a *App) Snapshot() (*StatusResponse, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.latest, a.ready
}

// buildStatus turns the router snapshots into the API response and records a
// failover event when the active WAN changed.
func (a *App) buildStatus(snaps []routerSnapshot, now time.Time) StatusResponse {
	uplinks := a.effectiveUplinks()
	status := StatusResponse{
		GeneratedAt:  now,
		PollInterval: a.cfg.PollInterval.String(),
		Ready:        true,
		Uplinks:      uplinks,
		Routers:      make([]RouterView, 0, len(snaps)),
	}

	var allClients []ClientView
	for _, snap := range snaps {
		view := a.routerView(snap, uplinks)
		status.Routers = append(status.Routers, view)
		for _, w := range snap.warnings {
			status.Errors = append(status.Errors, fmt.Sprintf("%s: %s", snap.name, w))
		}
		if !snap.ok {
			status.Errors = append(status.Errors, fmt.Sprintf("%s: %s", snap.name, snap.err))
			continue
		}
		allClients = append(allClients, view.Clients...)
	}

	status.Clients = mergeClients(allClients)
	for _, r := range status.Routers {
		if r.Flows > 0 && flowBytesSeen(r.Clients) {
			status.BytesAccounted = true
		}
	}

	status.ActiveWan = activeWan(status.Routers)
	if status.ActiveWan != nil {
		a.observeWan(status.ActiveWan, now)
	}
	status.Tunnels = a.tunnelViews(snaps, status.ActiveWan)
	status.Latency = []LatencyView{}
	status.History = a.historyCopy()
	// lastSwitch is the newest real failover - the initial observation of a
	// freshly started dashboard is not one.
	for i := range status.History {
		if status.History[i].From != "" {
			status.LastSwitch = &status.History[i]
			break
		}
	}
	if status.History == nil {
		status.History = []SwitchEvent{}
	}
	return status
}

// activeWan picks the default route of the network: the VRRP MASTER router
// carries the LAN traffic, so its uplink is the active one. When no router
// reports a VRRP state the first router with a default route wins (the routers
// are polled in the configured order).
func activeWan(routers []RouterView) *WanState {
	for _, r := range routers {
		if r.Wan != nil && isMaster(r.Vrrp) {
			return r.Wan
		}
	}
	for _, r := range routers {
		if r.Wan != nil {
			return r.Wan
		}
	}
	return nil
}

func isMaster(vrrp string) bool {
	return strings.EqualFold(strings.TrimSpace(vrrp), "master")
}

// tunnelViews reports the WireGuard tunnels. The interface list comes from
// VYOS_WIREGUARD when it is configured, and from the `show interfaces
// wireguard` table of the traffic-carrying router otherwise. State, peers and
// description come from the first router that lists the interface; the peer
// list comes from the first router that answered the summary command.
func (a *App) tunnelViews(snaps []routerSnapshot, active *WanState) []TunnelView {
	state := map[string]wgInterface{}
	peers := map[string][]wgPeer{}
	for _, snap := range snaps {
		for _, w := range snap.wg {
			if _, ok := state[w.Name]; !ok {
				state[w.Name] = w
			}
		}
		for name, p := range snap.wgPeers {
			if _, ok := peers[name]; !ok {
				peers[name] = p
			}
		}
	}

	names := a.cfg.Wireguard
	if len(names) == 0 {
		preferred := ""
		if active != nil {
			preferred = active.Router
		}
		names = detectedWireguard(snaps, preferred)
	}

	out := make([]TunnelView, 0, len(names))
	for _, name := range names {
		view := TunnelView{Name: name, Peers: []PeerView{}}
		if w, ok := state[name]; ok {
			view.Up = w.Up
			view.State = w.State
			view.Description = w.Description
			view.PeerCount = w.Peers
		}
		if ps, ok := peers[name]; ok {
			view.PeerCount = len(ps)
			for _, p := range ps {
				view.Peers = append(view.Peers, PeerView{
					Name:             p.Name,
					Endpoint:         p.Endpoint,
					AllowedIPs:       p.AllowedIPs,
					Status:           p.Status,
					Up:               p.Up(),
					HandshakeKnown:   p.HandshakeKnown,
					HandshakeSeconds: p.HandshakeSeconds,
					RxBytes:          p.RxBytes,
					TxBytes:          p.TxBytes,
				})
			}
		}
		out = append(out, view)
	}
	return out
}

// detectedWireguard lists the WireGuard interfaces reported by the preferred
// router (normally the MASTER), falling back to the first router that reports
// any.
func detectedWireguard(snaps []routerSnapshot, preferred string) []string {
	pick := func(snap routerSnapshot) []string {
		names := make([]string, 0, len(snap.wg))
		for _, w := range snap.wg {
			names = append(names, w.Name)
		}
		return names
	}
	for _, snap := range snaps {
		if snap.name == preferred && len(snap.wg) > 0 {
			return pick(snap)
		}
	}
	for _, snap := range snaps {
		if len(snap.wg) > 0 {
			return pick(snap)
		}
	}
	return nil
}

// routerView renders one router snapshot. uplinks are the effective uplinks of
// the poll, which name the router's default route.
func (a *App) routerView(snap routerSnapshot, uplinks []Uplink) RouterView {
	view := RouterView{
		Name:       snap.name,
		URL:        snap.url,
		OK:         snap.ok,
		Error:      snap.err,
		Warnings:   snap.warnings,
		Vrrp:       snap.vrrp.State,
		LastPoll:   snap.polledAt,
		Interfaces: []InterfaceView{},
		Clients:    []ClientView{},
	}
	if snap.info != nil {
		view.Version = snap.info.Version
		view.Hostname = snap.info.Hostname
		view.Banner = snap.info.Banner
	}
	view.VrrpInstances = snap.vrrp.Instances
	view.Wan = a.wanState(snap, uplinks)
	for _, it := range snap.ifaces {
		view.Interfaces = append(view.Interfaces, InterfaceView{
			Name:        it.Name,
			Address:     it.Address,
			State:       it.State,
			Description: it.Description,
			Up:          it.Up,
			RxBytes:     it.RxBytes,
			TxBytes:     it.TxBytes,
			RxPackets:   it.RxPackets,
			TxPackets:   it.TxPackets,
		})
	}
	view.Clients = buildClients(snap.leases, snap.flows)
	view.Flows = len(snap.flows)
	return view
}

func (a *App) wanState(snap routerSnapshot, uplinks []Uplink) *WanState {
	if snap.wan == nil {
		return nil
	}
	return &WanState{
		Name:            uplinkLabel(snap.wan.NextHop, uplinks),
		NextHop:         snap.wan.NextHop,
		Router:          snap.name,
		Prefix:          snap.wan.Prefix,
		Interface:       snap.wan.Interface,
		Protocol:        snap.wan.Protocol,
		RouteAgeSeconds: int64(snap.wan.Age / time.Second),
		AgeKnown:        snap.wan.HasAge,
	}
}

// observeWan records a switch event when the active WAN changed. It returns the
// event that was recorded (also for the very first observation, with an empty
// From) or nil when nothing changed.
func (a *App) observeWan(wan *WanState, now time.Time) *SwitchEvent {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.currentWan == wan.Name {
		return nil
	}
	event := SwitchEvent{
		Time:    now,
		From:    a.currentWan,
		To:      wan.Name,
		Router:  wan.Router,
		NextHop: wan.NextHop,
	}
	a.currentWan = wan.Name
	a.history = append(a.history, event)
	if len(a.history) > maxHistory {
		a.history = a.history[len(a.history)-maxHistory:]
	}
	a.saveHistory()
	return &event
}

// historyCopy returns the history, newest first.
func (a *App) historyCopy() []SwitchEvent {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]SwitchEvent, len(a.history))
	for i, e := range a.history {
		out[len(a.history)-1-i] = e
	}
	return out
}

// saveHistory persists the history (best effort - the dashboard keeps working
// when DATA_DIR is not writable).
func (a *App) saveHistory() {
	file := a.cfg.DataFile()
	if file == "" {
		return
	}
	payload := historyFile{
		UpdatedAt:  time.Now().UTC(),
		CurrentWan: a.currentWan,
		History:    a.history,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		log.Printf("could not marshal failover history: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		log.Printf("could not create data dir: %v", err)
		return
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("could not write failover history: %v", err)
		return
	}
	if err := os.Rename(tmp, file); err != nil {
		log.Printf("could not replace failover history: %v", err)
	}
}

func (a *App) loadHistory(file string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var payload historyFile
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	a.history = payload.History
	a.currentWan = payload.CurrentWan
	if len(a.history) > 0 {
		log.Printf("loaded %d failover events from %s", len(a.history), file)
	}
	return nil
}

// mergeClients merges the per-router client lists by IP: the traffic of a
// client is summed (normally only the VRRP MASTER router sees the LAN flows,
// the BACKUP contributes nothing) and the lease data of any router is kept.
func mergeClients(clients []ClientView) []ClientView {
	merged := map[string]*ClientView{}
	var order []string
	for _, c := range clients {
		m := merged[c.IP]
		if m == nil {
			cp := c
			merged[c.IP] = &cp
			order = append(order, c.IP)
			continue
		}
		m.Flows += c.Flows
		m.OrigBytes += c.OrigBytes
		m.ReplyBytes += c.ReplyBytes
		m.OrigPackets += c.OrigPackets
		m.ReplyPackets += c.ReplyPackets
		m.Leased = m.Leased || c.Leased
		if m.Hostname == "" {
			m.Hostname = c.Hostname
		}
		if m.MAC == "" {
			m.MAC = c.MAC
		}
		if m.State == "" {
			m.State = c.State
		}
		if m.Remaining == "" {
			m.Remaining = c.Remaining
		}
		if m.LeaseExpiry == "" {
			m.LeaseExpiry = c.LeaseExpiry
		}
		if m.Pool == "" {
			m.Pool = c.Pool
		}
		m.Protocols = mergeProtocols(m.Protocols, c.Protocols)
	}

	out := make([]ClientView, 0, len(order))
	for _, ip := range order {
		out = append(out, *merged[ip])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].OrigBytes != out[j].OrigBytes {
			return out[i].OrigBytes > out[j].OrigBytes
		}
		if out[i].Flows != out[j].Flows {
			return out[i].Flows > out[j].Flows
		}
		return lessIP(out[i].IP, out[j].IP)
	})
	return out
}

func mergeProtocols(a, b []ProtoCount) []ProtoCount {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	counts := map[string]int{}
	for _, p := range append(append([]ProtoCount{}, a...), b...) {
		counts[p.Protocol] += p.Count
	}
	return protoList(counts)
}

func flowBytesSeen(clients []ClientView) bool {
	for _, c := range clients {
		if c.OrigBytes > 0 || c.ReplyBytes > 0 {
			return true
		}
	}
	return false
}
