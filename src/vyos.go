package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"time"

	"github.com/foltik/vyos-client-go/client"
)

// requestTimeout bounds a single VyOS API call. A poll cycle is sequential per
// router, so a stuck router delays its own data, never the dashboard.
const requestTimeout = 15 * time.Second

// routerClient wraps the VyOS HTTP API client of one router.
//
// The dashboard is STRICTLY READ-ONLY. Only these endpoints are ever called:
//
//	GET /info                          - client.Info.Get
//	POST /retrieve (showConfig/…)      - client.Config.ShowAny / Show / ReturnValues / Exists
//	POST /show (op-mode show)          - client.OpMode.Show
//
// The write endpoints of the VyOS API (/configure, /config-file,
// /configure-section, /reboot, /poweroff, /image, /import-pki, /reset, /renew,
// /reconnect, /generate) are deliberately never touched: the wrapper only
// exposes the three read entry points below, and the services that would use
// them (client.Config.Set/Delete, client.Sections, client.System,
// client.Images, client.ContainerImages, client.OpMode.Generate/Reset/… ) are
// never referenced.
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

	return snap
}
