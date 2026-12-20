package main

import (
	"fmt"
	"strings"
	"time"
)

// Defaults of the dashboard configuration.
const (
	defaultPrimaryWanNextHop   = "192.168.63.1"
	defaultSecondaryWanNextHop = "192.168.62.1"
	defaultPollInterval        = 15 * time.Second
	defaultListenAddr          = ":8080"

	// wan1Name/wan2Name are the labels shown for the two uplinks. WAN1 is the
	// primary uplink (VYOS_PRIMARY_WAN_NEXTHOP), WAN2 the secondary uplink
	// (VYOS_SECONDARY_WAN_NEXTHOP). The names are distinct from the router
	// names (primary/secondary) on purpose - both are "primary" in the human's
	// vocabulary but they are different things.
	wan1Name = "WAN1"
	wan2Name = "WAN2"

	// unknownWanName is used when a default route points at a next-hop that
	// matches neither configured uplink. Better an explicit "unknown" than a
	// wrong label.
	unknownWanName = "unknown"
)

// RouterConfig describes one VyOS router the dashboard polls.
type RouterConfig struct {
	Name string
	URL  string
	Key  string
}

// Config is the complete runtime configuration of the dashboard. Everything is
// configured through the environment (no flags), see the README.
type Config struct {
	Primary   RouterConfig
	Secondary RouterConfig

	// PrimaryWanNextHop is the next-hop of the primary uplink (label WAN1),
	// SecondaryWanNextHop the one of the secondary uplink (label WAN2).
	PrimaryWanNextHop   string
	SecondaryWanNextHop string

	PollInterval time.Duration
	ListenAddr   string

	// DataDir is optional. When set, the failover history is persisted to
	// <DataDir>/failover-history.json and reloaded on start.
	DataDir string
}

// Routers returns the configured routers in display order.
func (c Config) Routers() []RouterConfig {
	var out []RouterConfig
	for _, r := range []RouterConfig{c.Primary, c.Secondary} {
		if r.URL != "" {
			out = append(out, r)
		}
	}
	return out
}

// WanName maps a default-route next-hop to the WAN label. Next-hops that match
// neither configured uplink keep their address visible (unknown <ip>).
func (c Config) WanName(nextHop string) string {
	switch nextHop {
	case "":
		return unknownWanName
	case c.PrimaryWanNextHop:
		return wan1Name
	case c.SecondaryWanNextHop:
		return wan2Name
	default:
		return "unknown " + nextHop
	}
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
	cfg := Config{
		Primary: RouterConfig{
			Name: "primary",
			URL:  strings.TrimSpace(getenv("VYOS_PRIMARY_URL")),
			Key:  strings.TrimSpace(getenv("VYOS_PRIMARY_KEY")),
		},
		Secondary: RouterConfig{
			Name: "secondary",
			URL:  strings.TrimSpace(getenv("VYOS_SECONDARY_URL")),
			Key:  strings.TrimSpace(getenv("VYOS_SECONDARY_KEY")),
		},
		PrimaryWanNextHop:   envOrDefault(getenv, "VYOS_PRIMARY_WAN_NEXTHOP", defaultPrimaryWanNextHop),
		SecondaryWanNextHop: envOrDefault(getenv, "VYOS_SECONDARY_WAN_NEXTHOP", defaultSecondaryWanNextHop),
		ListenAddr:          envOrDefault(getenv, "LISTEN_ADDR", defaultListenAddr),
		DataDir:             strings.TrimRight(strings.TrimSpace(getenv("DATA_DIR")), "/"),
	}

	interval := envOrDefault(getenv, "POLL_INTERVAL", defaultPollInterval.String())
	d, err := time.ParseDuration(interval)
	if err != nil {
		return Config{}, fmt.Errorf("POLL_INTERVAL %q is not a duration: %w", interval, err)
	}
	if d < time.Second {
		return Config{}, fmt.Errorf("POLL_INTERVAL %q is too small, use at least 1s", interval)
	}
	cfg.PollInterval = d

	for _, r := range []RouterConfig{cfg.Primary, cfg.Secondary} {
		if r.URL != "" && r.Key == "" {
			return Config{}, fmt.Errorf("%s: a URL is configured but the API key is missing", envPrefix(r.Name)+"_KEY")
		}
		if r.URL == "" && r.Key != "" {
			return Config{}, fmt.Errorf("%s: an API key is configured but the URL is missing", envPrefix(r.Name)+"_URL")
		}
	}
	if len(cfg.Routers()) == 0 {
		return Config{}, fmt.Errorf("no router configured: set VYOS_PRIMARY_URL/VYOS_PRIMARY_KEY and/or VYOS_SECONDARY_URL/VYOS_SECONDARY_KEY")
	}
	if cfg.PrimaryWanNextHop == cfg.SecondaryWanNextHop {
		return Config{}, fmt.Errorf("VYOS_PRIMARY_WAN_NEXTHOP and VYOS_SECONDARY_WAN_NEXTHOP must differ")
	}

	return cfg, nil
}

func envPrefix(name string) string {
	return "VYOS_" + strings.ToUpper(name)
}

func envOrDefault(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}
