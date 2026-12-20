package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"time"

	"github.com/foltik/vyos-client-go/client"
)

// requestTimeout bounds a single VyOS API call. A poll cycle is sequential per
// router, so a stuck router delays its own data, never the dashboard.
const requestTimeout = 15 * time.Second

// pingCount is how many ICMP probes one latency sample sends.
const pingCount = 3

// routerClient wraps the VyOS HTTP API client of one router.
//
// The dashboard is STRICTLY READ-ONLY. Only these endpoints are ever called:
//
//	GET /info                          - client.Info.Get
//	POST /retrieve (showConfig/…)      - client.Config.ShowAny / Show / ReturnValues / Exists
//	POST /show (op-mode show)          - client.OpMode.Show
//	POST /ping (diagnostic ping)       - client.Diagnostics.Ping
//
// The write endpoints of the VyOS API (/configure, /config-file,
// /configure-section, /reboot, /poweroff, /image, /import-pki, /reset, /renew,
// /reconnect, /generate) are deliberately never touched: the wrapper only
// exposes the four read entry points below, and the services that would use
// them (client.Config.Set/Delete, client.Sections, client.System,
// client.Images, client.ContainerImages, client.OpMode.Generate/Reset/… ) are
// never referenced. /ping sends ICMP probes only - it does not change the
// router configuration.
type routerClient struct {
	name string
	url  string
	c    *client.Client
}

func newRouterClient(name, url, key string) *routerClient {
	// VyOS ships a self-signed certificate out of the box, so the TLS
	// verification is skipped - exactly like the Terraform provider does
	// (terraform-provider-vyos/vyos/provider.go).
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 - self-signed router certificate
	return &routerClient{
		name: name,
		url:  url,
		c:    client.NewWithClient(&http.Client{Transport: tr, Timeout: requestTimeout}, url, key),
	}
}

// info reads the VyOS version, hostname and banner (public /info endpoint).
func (rc *routerClient) info(ctx context.Context) (*client.Info, error) {
	return rc.c.Info.Get(ctx)
}

// show runs a read-only op-mode command (`show <path...>`).
func (rc *routerClient) show(ctx context.Context, path ...string) (string, error) {
	return rc.c.OpMode.Show(ctx, path)
}

// ping runs an ICMP ping to host (read-only diagnostic, `/ping`) and returns
// the free-text output. count <= 0 lets the router use its default.
func (rc *routerClient) ping(ctx context.Context, host string, count int) (string, error) {
	return rc.c.Diagnostics.Ping(ctx, host, count, "")
}

// interfaceCounters reads the cumulative counters of one interface. WireGuard
// interfaces use `show interfaces wireguard <dev>`, everything else the
// ethernet command (`show interfaces ethernet <dev>`, which also serves VLAN
// sub-interfaces such as eth0.2).
func (rc *routerClient) interfaceCounters(ctx context.Context, dev string) (interfaceCounters, bool, error) {
	kind := "ethernet"
	if strings.HasPrefix(strings.ToLower(dev), "wg") {
		kind = "wireguard"
	}
	txt, err := rc.show(ctx, "interfaces", kind, dev)
	if err != nil {
		return interfaceCounters{}, false, err
	}
	c, ok := parseInterfaceCounters(txt)
	return c, ok, nil
}

// wireguardInterfaces lists the WireGuard interfaces (`show interfaces
// wireguard`).
func (rc *routerClient) wireguardInterfaces(ctx context.Context) ([]wgInterface, error) {
	txt, err := rc.show(ctx, "interfaces", "wireguard")
	if err != nil {
		return nil, err
	}
	return parseWireguardInterfaces(txt), nil
}

// wireguardPeers counts the configured peers of one WireGuard interface.
func (rc *routerClient) wireguardPeers(ctx context.Context, dev string) (int, error) {
	txt, err := rc.show(ctx, "interfaces", "wireguard", dev, "peers")
	if err != nil {
		return 0, err
	}
	return countWireguardPeers(txt), nil
}

// wireguardPeerSummary reads the runtime peers of one WireGuard interface
// (`show interfaces wireguard <dev> summary`): per-peer endpoint, allowed IPs,
// last handshake and transfer. It is the only op-mode command that carries
// them, and it is a read (`OpMode.Show`) - no SSH is involved.
func (rc *routerClient) wireguardPeerSummary(ctx context.Context, dev string) ([]wgPeer, error) {
	txt, err := rc.show(ctx, "interfaces", "wireguard", dev, "summary")
	if err != nil {
		return nil, err
	}
	return parseWireguardSummary(txt), nil
}

// routerSnapshot is one complete read of a router.
type routerSnapshot struct {
	name     string
	url      string
	polledAt time.Time
	ok       bool
	err      string
	warnings []string

	info   *client.Info
	vrrp   vrrpStatus
	wan    *route
	ifaces []ifaceInfo
	leases []dhcpLease
	flows  []conntrackFlow
	wg     []wgInterface
	// wgPeers holds the runtime peers per WireGuard interface, from `show
	// interfaces wireguard <if> summary`. An interface is present only when
	// that command answered (a missing entry means "unknown", not "no peers").
	wgPeers map[string][]wgPeer
}

// snapshot reads everything the dashboard shows from one router. A failing
// op-mode command is recorded as a warning instead of dropping the whole
// router: a dashboard that shows the version but no clients is more useful than
// an error card.
func (rc *routerClient) snapshot(ctx context.Context) routerSnapshot {
	snap := routerSnapshot{name: rc.name, url: rc.url, polledAt: time.Now().UTC()}

	info, err := rc.info(ctx)
	if err != nil {
		snap.err = err.Error()
		return snap
	}
	snap.info = info
	snap.ok = true

	if txt, err := rc.show(ctx, "ip", "route"); err != nil {
		snap.warnings = append(snap.warnings, "show ip route: "+err.Error())
	} else {
		snap.wan = selectDefaultRoute(parseRoutes(txt))
	}

	if txt, err := rc.show(ctx, "vrrp"); err != nil {
		snap.warnings = append(snap.warnings, "show vrrp: "+err.Error())
	} else {
		snap.vrrp = parseVRRP(txt)
	}

	if txt, err := rc.show(ctx, "dhcp", "server", "leases"); err != nil {
		snap.warnings = append(snap.warnings, "show dhcp server leases: "+err.Error())
	} else {
		snap.leases = parseDHCPLeases(txt)
	}

	if txt, err := rc.show(ctx, "conntrack", "table", "ipv4"); err != nil {
		snap.warnings = append(snap.warnings, "show conntrack table ipv4: "+err.Error())
	} else {
		flows := parseConntrackTable(txt)
		if len(flows) == 0 {
			// Older output format: one line per flow (`conntrack -L`).
			flows = parseConntrackLines(txt)
		}
		snap.flows = flows
	}

	if txt, err := rc.show(ctx, "interfaces"); err != nil {
		snap.warnings = append(snap.warnings, "show interfaces: "+err.Error())
	} else {
		snap.ifaces = parseInterfaces(txt)
	}

	if txt, err := rc.show(ctx, "interfaces", "wireguard"); err != nil {
		snap.warnings = append(snap.warnings, "show interfaces wireguard: "+err.Error())
	} else {
		snap.wg = parseWireguardInterfaces(txt)
		snap.wgPeers = map[string][]wgPeer{}
		for i := range snap.wg {
			dev := snap.wg[i].Name
			if n, err := rc.wireguardPeers(ctx, dev); err != nil {
				snap.warnings = append(snap.warnings, "show interfaces wireguard "+dev+" peers: "+err.Error())
			} else {
				snap.wg[i].Peers = n
			}
			if peers, err := rc.wireguardPeerSummary(ctx, dev); err != nil {
				snap.warnings = append(snap.warnings, "show interfaces wireguard "+dev+" summary: "+err.Error())
			} else {
				// The published peer count is the length of the published
				// list, so the two can never disagree.
				snap.wgPeers[dev] = peers
				snap.wg[i].Peers = len(peers)
			}
		}
	}

	return snap
}
