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
}

// NewApp builds the application from the configuration.
func NewApp(cfg Config) (*App, error) {
	a := &App{cfg: cfg}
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
// replaces the published status.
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

	status := a.buildStatus(snaps, time.Now().UTC())

	a.mu.Lock()
	a.latest = &status
	a.ready = true
	a.mu.Unlock()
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
	status := StatusResponse{
		GeneratedAt:  now,
		PollInterval: a.cfg.PollInterval.String(),
		Ready:        true,
		Uplinks:      a.cfg.Uplinks,
		Routers:      make([]RouterView, 0, len(snaps)),
	}

	var allClients []ClientView
	for _, snap := range snaps {
		view := a.routerView(snap)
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

// routerView renders one router snapshot.
func (a *App) routerView(snap routerSnapshot) RouterView {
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
	view.Wan = a.wanState(snap)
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

func (a *App) wanState(snap routerSnapshot) *WanState {
	if snap.wan == nil {
		return nil
	}
	return &WanState{
		Name:            a.cfg.UplinkLabel(snap.wan.NextHop),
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
