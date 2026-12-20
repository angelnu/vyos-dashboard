package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Defaults of the dashboard configuration.
const (
	defaultPollInterval = 15 * time.Second
	defaultListenAddr   = ":8080"

	// unknownLabel is used when a default route points at a next-hop that
	// matches none of the configured uplinks. An explicit "unknown <ip>" is
	// better than a wrong label.
	unknownLabel = "unknown"
)

// RouterConfig describes one VyOS router the dashboard polls.
type RouterConfig struct {
	// Name identifies the router in the dashboard. It must be unique and
	// defaults to "router1", "router2", ... when it is omitted.
	Name string `json:"name"`
	// URL is the base URL of the VyOS HTTP API, e.g. "https://router.example.com".
	URL string `json:"url"`
	// Key is the API key of this router (VyOS `set service https api keys`).
	Key string `json:"key"`
}

// Uplink describes one WAN uplink of the network: the next-hop address of its
// default route and the label the dashboard shows for it.
type Uplink struct {
	// NextHop is the `via <ip>` address of the uplink's default route.
	NextHop string `json:"nextHop"`
	// Label is the name the dashboard shows for this uplink. It is an
	// explicit override: when it is empty the dashboard uses the description
	// of the uplink's Interface as reported by `show interfaces` of the
	// routers, and the next-hop address when that interface has no
	// description either. See resolveUplinks.
	Label string `json:"label"`
	// Interface is the local device whose rx/tx counters are sampled for the
	// throughput graph (e.g. "eth1" or "eth0.2"). Optional: without it the
	// uplink still shows its state, but no throughput series is recorded.
	Interface string `json:"interface"`
	// PingTarget is the host pinged for the latency series. It defaults to
	// NextHop (the next-hop always answers and adds no internet dependency).
	PingTarget string `json:"pingTarget"`
}

// Config is the complete runtime configuration of the dashboard. Everything is
// configured through the environment (no flags), see the README.
type Config struct {
	// Routers are polled in the configured order, which is also the order of
	// preference when no router reports a VRRP state.
	Routers []RouterConfig

	// Uplinks are optional. Without them every uplink is labelled by its
	// next-hop address. With them the label is resolved per poll (see
	// resolveUplinks): the configured label, else the interface description
	// reported by the routers, else the next-hop address.
	Uplinks []Uplink

	// Wireguard is optional. It lists the WireGuard interfaces to report in
	// the tunnels panel. When it is empty the interfaces are auto-detected
	// from `show interfaces wireguard`.
	Wireguard []string

	PollInterval time.Duration
	ListenAddr   string

	// DataDir is optional. When set, the failover history is persisted to
	// <DataDir>/failover-history.json and the throughput/latency samples to
	// <DataDir>/samples.json, both reloaded on start.
	DataDir string
}

// UplinkLabel maps the next-hop of a default route to the label shown in the
// dashboard: the label of the matching configured uplink, the next-hop address
// itself when no uplinks are configured at all, and "unknown <ip>" for a
// next-hop that matches none of the configured uplinks. It is the
// configuration-level answer and knows nothing about the routers; the labels
// the dashboard actually shows come from resolveUplinks, which fills an empty
// uplink label from the interface description first.
func (c Config) UplinkLabel(nextHop string) string {
	return uplinkLabel(nextHop, c.Uplinks)
}

// uplinkLabel maps the next-hop of a default route to the label of the matching
// uplink in the given list. It is the shared implementation of
// Config.UplinkLabel and of the per-poll uplink resolution.
func uplinkLabel(nextHop string, uplinks []Uplink) string {
	if nextHop == "" {
		return unknownLabel
	}
	for _, u := range uplinks {
		if u.NextHop == nextHop {
			if u.Label != "" {
				return u.Label
			}
			return u.NextHop
		}
	}
	if len(uplinks) == 0 {
		return nextHop
	}
	return unknownLabel + " " + nextHop
}

// resolveUplinkLabels returns a copy of uplinks with the display label resolved
// for every entry (the configured uplinks are never modified): the explicit
// label when set, else the description of the uplink's interface from the
// descriptions map, else the next-hop address. An uplink without an interface
// (or with one the routers did not describe) therefore keeps its next-hop.
func resolveUplinkLabels(uplinks []Uplink, descriptions map[string]string) []Uplink {
	out := make([]Uplink, len(uplinks))
	copy(out, uplinks)
	for i := range out {
		u := &out[i]
		if u.Label != "" {
			continue
		}
		if u.Interface != "" {
			if desc := descriptions[u.Interface]; desc != "" {
				u.Label = desc
				continue
			}
		}
		u.Label = u.NextHop
	}
	return out
}

// UplinkPingTarget returns the host to ping for the latency series of an
// uplink: the explicit pingTarget when set, the next-hop otherwise.
func (u Uplink) UplinkPingTarget() string {
	if u.PingTarget != "" {
		return u.PingTarget
	}
	return u.NextHop
}

// DataFile returns the path of the persisted failover history, or "" when no
// DATA_DIR is configured.
func (c Config) DataFile() string {
	if c.DataDir == "" {
		return ""
	}
	return strings.TrimRight(c.DataDir, "/") + "/failover-history.json"
}

// SampleFile returns the path of the persisted throughput/latency samples, or
// "" when no DATA_DIR is configured.
func (c Config) SampleFile() string {
	if c.DataDir == "" {
		return ""
	}
	return strings.TrimRight(c.DataDir, "/") + "/samples.json"
}

// LoadConfig builds the configuration from an environment lookup function
// (os.Getenv in production, a map lookup in tests).
func LoadConfig(getenv func(string) string) (Config, error) {
	var cfg Config

	set, err := jsonEnv(getenv, "VYOS_ROUTERS", &cfg.Routers)
	if err != nil {
		return Config{}, err
	}
	if !set || len(cfg.Routers) == 0 {
		return Config{}, fmt.Errorf(`no router configured: set VYOS_ROUTERS to a JSON array of {"name", "url", "key"} objects`)
	}
	seenRouter := map[string]bool{}
	for i := range cfg.Routers {
		r := &cfg.Routers[i]
		r.Name = strings.TrimSpace(r.Name)
		r.URL = strings.TrimSpace(r.URL)
		r.Key = strings.TrimSpace(r.Key)
		if r.Name == "" {
			r.Name = fmt.Sprintf("router%d", i+1)
		}
		if r.URL == "" || r.Key == "" {
			return Config{}, fmt.Errorf("VYOS_ROUTERS[%d] (%s): both \"url\" and \"key\" are required", i, r.Name)
		}
		if seenRouter[r.Name] {
			return Config{}, fmt.Errorf("VYOS_ROUTERS: router name %q is used twice", r.Name)
		}
		seenRouter[r.Name] = true
	}

	if _, err := jsonEnv(getenv, "VYOS_UPLINKS", &cfg.Uplinks); err != nil {
		return Config{}, err
	}
	if cfg.Uplinks == nil {
		cfg.Uplinks = []Uplink{}
	}
	seenUplink := map[string]bool{}
	for i := range cfg.Uplinks {
		u := &cfg.Uplinks[i]
		u.NextHop = strings.TrimSpace(u.NextHop)
		u.Label = strings.TrimSpace(u.Label)
		u.Interface = strings.TrimSpace(u.Interface)
		u.PingTarget = strings.TrimSpace(u.PingTarget)
		if u.NextHop == "" {
			return Config{}, fmt.Errorf("VYOS_UPLINKS[%d]: \"nextHop\" is required", i)
		}
		// An empty label is kept empty: the display name is resolved per poll
		// from the interface description the routers report (see
		// resolveUplinks), and only falls back to the next-hop.
		if u.PingTarget == "" {
			u.PingTarget = u.NextHop
		}
		if seenUplink[u.NextHop] {
			return Config{}, fmt.Errorf("VYOS_UPLINKS: next-hop %s is listed twice", u.NextHop)
		}
		seenUplink[u.NextHop] = true
	}

	if _, err := jsonEnv(getenv, "VYOS_WIREGUARD", &cfg.Wireguard); err != nil {
		return Config{}, err
	}
	if cfg.Wireguard == nil {
		cfg.Wireguard = []string{}
	}
	seenWg := map[string]bool{}
	wg := cfg.Wireguard[:0]
	for i, name := range cfg.Wireguard {
		name = strings.TrimSpace(name)
		if name == "" {
			return Config{}, fmt.Errorf("VYOS_WIREGUARD[%d]: interface name must not be empty", i)
		}
		if seenWg[name] {
			return Config{}, fmt.Errorf("VYOS_WIREGUARD: interface %s is listed twice", name)
		}
		seenWg[name] = true
		wg = append(wg, name)
	}
	cfg.Wireguard = wg

	cfg.ListenAddr = envOrDefault(getenv, "LISTEN_ADDR", defaultListenAddr)
	cfg.DataDir = strings.TrimRight(strings.TrimSpace(getenv("DATA_DIR")), "/")

	interval := envOrDefault(getenv, "POLL_INTERVAL", defaultPollInterval.String())
	d, err := time.ParseDuration(interval)
	if err != nil {
		return Config{}, fmt.Errorf("POLL_INTERVAL %q is not a duration: %w", interval, err)
	}
	if d < time.Second {
		return Config{}, fmt.Errorf("POLL_INTERVAL %q is too small, use at least 1s", interval)
	}
	cfg.PollInterval = d

	return cfg, nil
}

// jsonEnv decodes a JSON-valued environment variable into target and reports
// whether the variable was set at all. Unknown fields are rejected so that a
// typo in the configuration fails loudly instead of being ignored.
func jsonEnv(getenv func(string) string, key string, target any) (bool, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return false, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return false, fmt.Errorf("%s is not the expected JSON: %w", key, err)
	}
	return true, nil
}

func envOrDefault(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}
