# vyos-dashboard

A small, **strictly read-only** status dashboard for one or more VyOS routers.
It answers the questions you ask when a multi-WAN setup misbehaves:

- Which uplink is currently active, since when, and which router carries it?
- When did the last failover happen, and what is the failover history?
- How much traffic does each WAN uplink move, over the last hour, day and month?
- How is the latency of each uplink (round-trip time and packet loss)?
- Are the WireGuard tunnels up, which peers belong to them, which peer is
  currently connected and how much does each peer move?
- Which clients are connected (DHCP leases), how much traffic do they generate
  in total, and which protocols do they use?
- What is the VyOS version / hostname / VRRP role of each router, and how do the
  interfaces look?

Single Go binary, standard library HTTP server, no build step for the frontend
(vanilla HTML/CSS/JS embedded with `//go:embed`). Tested against the VyOS 2026.x
line (1.6-line op-mode output); the parsers read the `show` output, so any VyOS
version that prints those tables works.

## Read-only by design

The dashboard only ever calls four endpoints of the VyOS HTTP API:

| Endpoint | Method | Used for |
| --- | --- | --- |
| `/info` | GET | version, hostname, banner (`Info.Get`) |
| `/retrieve` | POST | `showConfig`, `returnValues`, `exists` (`Config.ShowAny/ReturnValues/Exists`) |
| `/show` | POST | `show ip route`, `show vrrp`, `show dhcp server leases`, `show conntrack table ipv4`, `show interfaces`, `show interfaces ethernet\|wireguard <dev>`, `show interfaces wireguard <dev> peers`, `show interfaces wireguard <dev> summary` (`OpMode.Show`) |
| `/ping` | POST | ICMP probes for the uplink latency (`Diagnostics.Ping`, op-mode `ping`) |

Every write endpoint of the API (`/configure`, `/config-file`,
`/configure-section`, `/reboot`, `/poweroff`, `/image`, `/import-pki`, `/reset`,
`/renew`, `/reconnect`, `/generate`) is deliberately never touched. `/ping` only
sends ICMP probes; it cannot change the router configuration. The wrapper in
`src/vyos.go` exposes only the four read entry points, and the unit tests
enforce the promise: the integration test drives the dashboard against a fake
VyOS API that fails the test if any other endpoint is called.

## Configuration (environment only, no flags)

The routers and their uplinks are JSON, the rest are plain values.

| Variable | Default | Meaning |
| --- | --- | --- |
| `VYOS_ROUTERS` | – (required) | JSON array of the routers to poll, in preference order |
| `VYOS_UPLINKS` | – | JSON array of the WAN uplinks (optional; the names come from the routers unless a `label` overrides them) |
| `VYOS_WIREGUARD` | – | JSON array of WireGuard interface names to report (optional; auto-detected when unset) |
| `POLL_INTERVAL` | `15s` | Poll interval (Go duration, minimum `1s`) |
| `LISTEN_ADDR` | `:8080` | Listen address |
| `DATA_DIR` | – | Optional: directory for `failover-history.json` and `samples.json` |

### `VYOS_ROUTERS` (required)

```json
[
  {"name": "edge1", "url": "https://edge1.example.com", "key": "<api key>"},
  {"name": "edge2", "url": "https://192.0.2.2", "key": "<api key>"}
]
```

- `name` – how the router is labelled in the dashboard; must be unique and
  defaults to `router1`, `router2`, … when it is omitted.
- `url` – base URL of the VyOS HTTP API of that router.
- `key` – API key of that router
  (`set service https api keys id <id> key <key>`).

Both `url` and `key` are required for every entry. The order of the array is the
order of preference: when no router reports a VRRP state, the first router with a
default route defines the active uplink. Unknown JSON fields are rejected, so a
typo in the configuration fails at startup instead of being ignored.

### `VYOS_UPLINKS` (optional)

```json
[
  {"nextHop": "198.51.100.1", "label": "primary", "interface": "eth1"},
  {"nextHop": "203.0.113.1", "label": "secondary", "interface": "eth0.2", "pingTarget": "203.0.113.1"}
]
```

- `nextHop` – the `via <ip>` address of the uplink's default route (unique).
- `label` – the name the dashboard shows for that uplink. It is an explicit
  override: when it is omitted, the dashboard uses the `description` of the
  uplink's `interface` as reported by the router, and the next-hop address when
  that interface has no description either.
- `interface` – the local device whose RX/TX counters are sampled for the
  throughput graph (`eth1`, `eth0.2`, …). Optional: without it the uplink still
  shows its state and latency, but no throughput series is recorded.
- `pingTarget` – the host pinged for the latency series; defaults to `nextHop`
  (the next-hop always answers, so it needs no internet access).

An uplink's name is read from the router itself: `show interfaces` (already
polled every cycle, over the HTTP API, no SSH) carries a `Description` column,
and that description of the uplink's `interface` becomes the name shown for the
Active WAN, the latency rows, the throughput legend and the failover history.
`label` overrides it. The precedence is therefore:

1. `label` from `VYOS_UPLINKS`, when it is set.
2. the `description` of the uplink's `interface`, as reported by the routers.
3. the uplink's `nextHop` address.

Without `VYOS_UPLINKS` (or with an empty array) every uplink is named by its
next-hop address. When uplinks are configured, a default route via an address
that matches no entry is reported as `unknown <ip>` instead of being
mislabelled.

### `VYOS_WIREGUARD` (optional)

```json
["wg0", "wg1"]
```

The WireGuard interfaces to report in the tunnels panel. When the variable is
unset the interfaces are auto-detected from `show interfaces wireguard` of the
traffic-carrying router. A configured interface that the router does not report
is shown as down. The runtime peers of every reported interface are read from
`show interfaces wireguard <if> summary`.

## How the active uplink is derived

`show ip route` is parsed for the FIB-selected default route (the row whose flags
contain `>`, e.g. `K>* 0.0.0.0/0 [0/11] via 198.51.100.1, eth1, 09:21:05`). A
`0.0.0.0/1` + `128.0.0.0/1` pair (used to shadow a fallback `0.0.0.0/0`) wins over
the `/0`, ties are broken by prefix order. From the selected row we take the
`via <ip>` next-hop, the interface, and the trailing route age (`HH:MM:SS` below
one day, `1d02h03m` style above it) = how long that route has been installed.

The network-wide **active uplink** is the one of the VRRP **MASTER** router
(`show vrrp`); when no router reports a VRRP state, the first configured router
with a default route is used. Every change of that value is recorded as a
failover event `{time, from, to}`; the first observation after start has an empty
`from`. The history is kept in memory (last 200 events) and, when `DATA_DIR` is
set, persisted to `<DATA_DIR>/failover-history.json`.

The name shown for an uplink is the `label` of its `VYOS_UPLINKS` entry when that
is set, otherwise the `description` of the uplink's `interface` as reported by
`show interfaces` (read over the API, no SSH), otherwise its next-hop address.

## Clients and traffic

- `show dhcp server leases` gives the client list (IP, MAC, state, lease times,
  remaining, pool, hostname, origin).
- `show conntrack table ipv4` is aggregated per original source address: flow
  count, original/reply packets and bytes, protocol breakdown. Both output
  formats are supported (the tabular one and the classic one line per flow).
- Clients are the DHCP leases (also idle ones) plus local-network sources that
  have flows but no lease. "Local" means the private (`10/8`, `172.16/12`,
  `192.168/16`) and the RFC 5737 documentation ranges; router-originated flows
  carry the router's own, usually public, address and are not listed.
- When the router does not collect per-flow byte counters
  (`nf_conntrack_acct=0`), all byte values are zero: the dashboard detects this
  and blanks the byte columns, showing flows and the protocol breakdown instead.
- `show interfaces` provides the per-interface state (`u/u`, `u/D`, …) and its
  `Description` column, which names the WAN uplinks.
- The connected-clients table is sortable: click the IP address, hostname, MAC
  or lease headers (numeric sort as an address / by expiry), or a byte column to
  order by traffic; click again to reverse. The **Total** column is
  `origBytes + replyBytes` (everything the client sent plus received) and is
  sortable like the other byte columns.

## Throughput, latency and tunnels

### Uplink throughput

Each poll reads the cumulative RX/TX byte counters of every configured uplink
`interface` (`show interfaces ethernet <dev>`) from the traffic-carrying
(VRRP MASTER) router and turns the delta between two polls into a rate in
**bytes per second**. The history is kept in three resolutions:

- one sample per poll for the **last hour**,
- one-minute averages for **24 hours**,
- one-hour averages for **30 days**.

It is persisted to `<DATA_DIR>/samples.json` and reloaded on start (the counter
baseline is deliberately not persisted, so a restart skips one delta instead of
reporting a bogus spike). `GET /api/throughput?range=1h|24h|30d` serves the
series; the dashboard draws them as a hand-rolled SVG chart (no external
library, no CDN) with download (RX) and upload (TX) per uplink.

### Uplink latency

Every 60 seconds each uplink is pinged (`/ping`, 3 probes) at its `pingTarget`
(default: its next-hop) and the average round-trip time and packet loss are
recorded. The current values and a small sparkline history are part of
`/api/status` (`latency[]`).

### Tunnels (WireGuard)

The tunnels panel reads, for every reported interface:

- `show interfaces wireguard` – the interface state (the `S/L` column) and
  description,
- `show interfaces wireguard <if>` – the RX/TX counters, feeding the same
  throughput series as the uplinks,
- `show interfaces wireguard <if> peers` – the configured peer count (fallback
  when the summary below is unavailable), and
- `show interfaces wireguard <if> summary` – the **runtime peers**: for each
  peer the endpoint, allowed IPs, last handshake and transfer (received/sent).

All of it goes through the HTTP API - there is no SSH. Every WireGuard interface
is listed with a small peer table underneath: name, endpoint, allowed IPs,
handshake and RX/TX. A peer counts as **up** while its last handshake is at most
three minutes old (`up 1m`); a stale handshake is shown as `<age> ago` and a peer
that has not connected yet as `never` (it carries no handshake and no transfer).
The interface-level fields before the first peer - including the private key,
which the router prints as `(hidden)` anyway - are never parsed or shown.

## Endpoints

| Path | Purpose |
| --- | --- |
| `/` | The dashboard (dark, auto-refreshes every poll interval) |
| `/api/status` | JSON: `uplinks[]`, `routers[]`, `activeWan`, `lastSwitch`, `history[]`, `clients[]`, `latency[]`, `tunnels[]` (each tunnel carries `up`, `state`, `peerCount`, `peers[]` and `rxBps`/`txBps`) |
| `/api/throughput?range=1h\|24h\|30d` | JSON: throughput series per uplink/tunnel (`series[].points[] = {t, rxBps, txBps}`, bytes per second) |
| `/healthz` | Liveness probe (always `200 ok` once the process serves) |
| `/readyz` | Readiness probe (`503` until the first poll completed) |

## Run locally

```bash
cd src
export VYOS_ROUTERS='[{"name":"edge1","url":"https://192.0.2.1","key":"<api key>"}]'
export VYOS_UPLINKS='[{"nextHop":"198.51.100.1","label":"primary","interface":"eth1"},{"nextHop":"203.0.113.1","label":"secondary","interface":"eth0.2"}]'
# optional: export VYOS_WIREGUARD='["wg0"]'
# optional: export DATA_DIR=./data POLL_INTERVAL=15s LISTEN_ADDR=:8080
go run .
```

Then open <http://localhost:8080>.

The VyOS API serves a self-signed certificate out of the box, so TLS verification
is skipped (`InsecureSkipVerify`, exactly as `terraform-provider-vyos` does).

## Build, test, container

```bash
make build     # go fmt + go vet + build into bin/dashboard
make test      # go test -v ./...
make docker-build IMG=vyos-dashboard:latest
make podman    IMG=vyos-dashboard:latest
```

Images are built and pushed by GitHub Actions (`.github/workflows/ci.yaml`) to
the repository's own GHCR namespace, `ghcr.io/<owner>/vyos-dashboard`:
`v1.2.3`/`v1`/`latest` on a semver tag, `dev` on `main`, PRs build without
pushing. Multi-arch: `linux/amd64`, `linux/arm64`.

## Kubernetes note

The image is distroless and runs as `nonroot`, so mount `DATA_DIR` writable if
you want the failover history and the throughput/latency samples to survive a
restart:

```yaml
containers:
  - name: dashboard
    image: ghcr.io/<owner>/vyos-dashboard:latest
    env:
      - name: VYOS_ROUTERS
        valueFrom: { secretKeyRef: { name: vyos-dashboard, key: routers } }
      - name: VYOS_UPLINKS
        value: '[{"nextHop":"198.51.100.1","label":"primary","interface":"eth1"},{"nextHop":"203.0.113.1","label":"secondary","interface":"eth0.2"}]'
      - name: VYOS_WIREGUARD
        value: '["wg0"]'
      - name: DATA_DIR
        value: /data
    ports:
      - containerPort: 8080
    livenessProbe:  { httpGet: { path: /healthz, port: 8080 } }
    readinessProbe: { httpGet: { path: /readyz,  port: 8080 } }
    volumeMounts:
      - { name: data, mountPath: /data }
volumes:
  - name: data
    emptyDir: {}
```

The router URLs and their API keys belong in a Secret, never in the manifest or
in Git.

## Structure

```
Dockerfile                       multi-stage, distroless nonroot, EXPOSE 8080
Makefile                         build / test / fmt / vet / docker / podman
.github/workflows/ci.yaml        build + push to ghcr.io
src/go.mod                       module definition and dependencies
src/main.go                      wiring, signals, HTTP server
src/config.go                    environment configuration (routers, uplinks, wireguard)
src/vyos.go                      read-only VyOS API wrapper + per-router snapshot
src/parse.go                     parsers for the op-mode output (routes, leases, conntrack, interfaces, counters, wireguard, ping, VRRP)
src/state.go                     polling, active-uplink/failover tracking, history persistence
src/throughput.go                throughput sampling, three-resolution history, /api/throughput
src/latency.go                   uplink ping sampling
src/types.go                     JSON contract of /api/status and /api/throughput
src/web.go                       HTTP handlers + embedded frontend
src/web/                         index.html, static/style.css, static/app.js (chart, panels, sorting)
src/*_test.go                    parser, config, state, metrics and end-to-end (fake API) tests
```

## Known assumptions

- The router API is read-only by construction; the dashboard never sends a
  configuration, reboot or image command.
- A default route via a next-hop that matches no `VYOS_UPLINKS` entry is reported
  as `unknown <ip>`. Configure `VYOS_UPLINKS` to get meaningful labels; the
  labels of the configured uplinks themselves come from the routers (the
  `description` of the uplink interface, see above), so a `label` is only needed
  to override that.
- `show vrrp` prints a `State` column; when VRRP is not used, the role is simply
  empty and the active uplink falls back to the first router in `VYOS_ROUTERS`
  with a default route.
- Throughput counters are read per interface (`show interfaces ethernet <dev>`,
  the full `show interfaces` table carries no counters) from the VRRP MASTER
  router; when the active router changes the rate series restarts at that
  router's counters. `rxBps`/`txBps` are **bytes** per second. The latency is
  sampled every 60 seconds, independently of `POLL_INTERVAL`.
- A poll cycle must finish within `POLL_INTERVAL`: when the routers answer
  slowly, raise `POLL_INTERVAL` so the sampling cadence stays predictable.
- WireGuard peers come from `show interfaces wireguard <if> summary` (no SSH).
  `peerCount` always equals the length of the published `peers` list; on a VyOS
  that does not answer the `summary` subcommand the count falls back to
  `show interfaces wireguard <if> peers` and `peers` stays empty. A peer without
  a handshake is reported as never connected, one whose last handshake is older
  than three minutes as stale.
- Conntrack byte counters depend on `nf_conntrack_acct`; without it the dashboard
  shows flows instead of traffic volumes.
