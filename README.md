# vyos-dashboard

A small, **strictly read-only** status dashboard for one or two VyOS routers. It
answers the questions you ask when a dual-WAN setup misbehaves:

- Which WAN (uplink) is currently active, since when, and which router carries it?
- When did the last failover happen, and what is the failover history?
- Which clients are connected (DHCP leases), how much traffic do they generate,
  and which protocols do they use?
- What is the VyOS version / hostname / VRRP role of each router, and how do the
  interfaces look?

Single Go binary, standard library HTTP server, no build step for the frontend
(vanilla HTML/CSS/JS embedded with `//go:embed`).

## Read-only by design

The dashboard only ever calls three endpoints of the VyOS HTTP API:

| Endpoint | Method | Used for |
| --- | --- | --- |
| `/info` | GET | version, hostname, banner (`Info.Get`) |
| `/retrieve` | POST | `showConfig`, `returnValues`, `exists` (`Config.ShowAny/ReturnValues/Exists`) |
| `/show` | POST | `show ip route`, `show vrrp`, `show dhcp server leases`, `show conntrack table ipv4`, `show interfaces` (`OpMode.Show`) |

Every write endpoint of the API (`/configure`, `/config-file`,
`/configure-section`, `/reboot`, `/poweroff`, `/image`, `/import-pki`, `/reset`,
`/renew`, `/reconnect`, `/generate`) is deliberately never touched. The wrapper in
`src/vyos.go` exposes only the three read entry points, and the unit tests
enforce the promise: the integration test drives the dashboard against a fake
VyOS API that fails the test if any other endpoint is called.

## Configuration (environment only, no flags)

| Variable | Default | Meaning |
| --- | --- | --- |
| `VYOS_PRIMARY_URL` | – | URL of the first router, e.g. `https://192.168.2.3` |
| `VYOS_PRIMARY_KEY` | – | API key of the first router |
| `VYOS_SECONDARY_URL` | – | URL of the second router, e.g. `https://192.168.2.4` |
| `VYOS_SECONDARY_KEY` | – | API key of the second router |
| `VYOS_PRIMARY_WAN_NEXTHOP` | `192.168.63.1` | Next-hop of the primary uplink (shown as `WAN1`) |
| `VYOS_SECONDARY_WAN_NEXTHOP` | `192.168.62.1` | Next-hop of the secondary uplink (shown as `WAN2`) |
| `POLL_INTERVAL` | `15s` | Poll interval (Go duration, minimum `1s`) |
| `LISTEN_ADDR` | `:8080` | Listen address |
| `DATA_DIR` | – | Optional: directory for `failover-history.json` |

At least one router (URL **and** key) must be configured; a URL without a key is
a configuration error. The two uplink next-hops map to the labels `WAN1` and
`WAN2`; a default route via any other address is reported as
`unknown <ip>` instead of being mislabelled.

**Naming note:** `primary`/`secondary` name the *routers*, `WAN1`/`WAN2` name the
*uplinks* (`WAN1` = primary uplink, `WAN2` = secondary uplink).

## How the active WAN is derived

`show ip route` is parsed for the FIB-selected default route (the row whose flags
contain `>`, e.g. `K>* 0.0.0.0/0 [0/11] via 192.168.63.1, eth1, 09:21:05`). A
`0.0.0.0/1` + `128.0.0.0/1` pair (used to shadow a fallback `0.0.0.0/0`) wins over
the `/0`, ties are broken by prefix order. From the selected row we take the
`via <ip>` next-hop, the interface, and the trailing route age (`HH:MM:SS` below
one day, `1d02h03m` style above it) = how long that route has been installed.

The network-wide **active WAN** is the uplink of the VRRP **MASTER** router
(`show vrrp`); when no router reports a VRRP state, the first router with a
default route is used. Every change of that value is recorded as a failover
event `{time, from, to}`; the first observation after start has an empty `from`.
The history is kept in memory (last 200 events) and, when `DATA_DIR` is set,
persisted to `<DATA_DIR>/failover-history.json`.

## Clients and traffic

- `show dhcp server leases` gives the client list (IP, MAC, state, lease times,
  remaining, pool, hostname, origin).
- `show conntrack table ipv4` is aggregated per original source address: flow
  count, original/reply packets and bytes, protocol breakdown. Both output
  formats are supported (the tabular one and the classic one line per flow).
- Clients are the DHCP leases (also idle ones) plus LAN sources that have flows
  but no lease.
- When the router does not collect per-flow byte counters
  (`nf_conntrack_acct=0`), all byte values are zero: the dashboard detects this
  and blanks the byte columns, showing flows and the protocol breakdown instead.
- `show interfaces` provides the per-interface state (`u/u`, `u/D`, …) and the
  cumulative RX/TX counters.

## Endpoints

| Path | Purpose |
| --- | --- |
| `/` | The dashboard (dark, auto-refreshes every poll interval) |
| `/api/status` | JSON: `routers[]`, `activeWan`, `lastSwitch`, `history[]`, `clients[]` |
| `/healthz` | Liveness probe (always `200 ok` once the process serves) |
| `/readyz` | Readiness probe (`503` until the first poll completed) |

## Run locally

```bash
cd src
export VYOS_PRIMARY_URL=https://192.168.2.3
export VYOS_PRIMARY_KEY=<primary api key>
export VYOS_SECONDARY_URL=https://192.168.2.4
export VYOS_SECONDARY_KEY=<secondary api key>
# optional: export DATA_DIR=./data POLL_INTERVAL=15s LISTEN_ADDR=:8080
go run .
```

Then open <http://localhost:8080>.

The routers serve a self-signed certificate, so TLS verification is skipped
(`InsecureSkipVerify`, exactly as `terraform-provider-vyos` does).

## Build, test, container

```bash
make build     # go fmt + go vet + build into bin/dashboard
make test      # go test -v ./...
make docker-build IMG=vyos-dashboard:latest
make podman    IMG=vyos-dashboard:latest
```

Images are built and pushed by GitHub Actions
(`.github/workflows/ci.yaml`) to `ghcr.io/angelnu/vyos-dashboard`:
`v1.2.3`/`v1`/`latest` on a semver tag, `dev` on `main`, PRs build without pushing.
Multi-arch: `linux/amd64`, `linux/arm64`.

## Kubernetes note

The image is distroless and runs as `nonroot`, so mount `DATA_DIR` writable if
you want the failover history to survive a restart:

```yaml
containers:
  - name: dashboard
    image: ghcr.io/angelnu/vyos-dashboard:latest
    env:
      - name: VYOS_PRIMARY_URL
        value: https://192.168.2.3
      - name: VYOS_PRIMARY_KEY
        valueFrom: { secretKeyRef: { name: vyos-dashboard, key: primary-key } }
      - name: VYOS_SECONDARY_URL
        value: https://192.168.2.4
      - name: VYOS_SECONDARY_KEY
        valueFrom: { secretKeyRef: { name: vyos-dashboard, key: secondary-key } }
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

The API keys belong in a Secret, never in the manifest or in Git.

## Structure

```
Dockerfile                       multi-stage, distroless nonroot, EXPOSE 8080
Makefile                         build / test / fmt / vet / docker / podman
.github/workflows/ci.yaml        build + push to ghcr.io
src/go.mod                       module github.com/angelnu/vyos-dashboard
src/main.go                      wiring, signals, HTTP server
src/config.go                    environment configuration
src/vyos.go                      read-only VyOS API wrapper + per-router snapshot
src/parse.go                     parsers for the op-mode output (routes, leases, conntrack, interfaces, VRRP)
src/state.go                     polling, active-WAN/failover tracking, history persistence
src/types.go                     JSON contract of /api/status
src/web.go                       HTTP handlers + embedded frontend
src/web/                         index.html, static/style.css, static/app.js
src/*_test.go                    parser, config, state and end-to-end (fake API) tests
```

## Known assumptions

- The LAN is RFC1918 (`10/8`, `172.16/12`, `192.168/16`); only those conntrack
  sources are listed as clients without a DHCP lease (router-originated flows
  carry the router's own, usually public, address).
- `show vrrp` prints a `State` column; when VRRP is not used, the role is simply
  empty and the active WAN falls back to the first router with a default route.
- A default route behind neither configured next-hop is reported as
  `unknown <ip>` - set `VYOS_PRIMARY_WAN_NEXTHOP`/`VYOS_SECONDARY_WAN_NEXTHOP`
  to the addresses your routers use.
