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
	// Label is shown in the dashboard. It defaults to the next-hop address.
	Label string `json:"label"`
}

// Config is the complete runtime configuration of the dashboard. Everything is
// configured through the environment (no flags), see the README.
type Config struct {
	// Routers are polled in the configured order, which is also the order of
	// preference when no router reports a VRRP state.
	Routers []RouterConfig

	// Uplinks are optional. Without them every uplink is labelled by its
	// next-hop address.
	Uplinks []Uplink

	PollInterval time.Duration
	ListenAddr   string

	// DataDir is optional. When set, the failover history is persisted to
	// <DataDir>/failover-history.json and reloaded on start.
	DataDir string
}

// UplinkLabel maps the next-hop of a default route to the label shown in the
// dashboard: the label of the matching configured uplink, the next-hop address
// itself when no uplinks are configured at all, and "unknown <ip>" for a
// next-hop that matches none of the configured uplinks.
func (c Config) UplinkLabel(nextHop string) string {
	if nextHop == "" {
		return unknownLabel
	}
	for _, u := range c.Uplinks {
		if u.NextHop == nextHop {
			if u.Label != "" {
				return u.Label
			}
			return u.NextHop
		}
	}
	if len(c.Uplinks) == 0 {
		return nextHop
	}
	return unknownLabel + " " + nextHop
}

// DataFile returns the path of the persisted failover history, or "" when no
// DATA_DIR is configured.
func (c Config) DataFile() string {
	if c.DataDir == "" {
		return ""
	}
	return strings.TrimRight(c.DataDir, "/") + "/failover-history.json"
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
		if u.NextHop == "" {
			return Config{}, fmt.Errorf("VYOS_UPLINKS[%d]: \"nextHop\" is required", i)
		}
		if u.Label == "" {
			u.Label = u.NextHop
		}
		if seenUplink[u.NextHop] {
			return Config{}, fmt.Errorf("VYOS_UPLINKS: next-hop %s is listed twice", u.NextHop)
		}
		seenUplink[u.NextHop] = true
	}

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
