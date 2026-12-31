# Demo: fuseone-gw

The public demo of FuseOne API Gateway. fuseone-gw serves the traffic,
follows the control plane, runs the WAF (OWASP Core Rule Set) on the
profiles the console binds, and sends a record of each request to its log
store, which the console reads (Logs, and the WAF page's Events).

```
Cloudflare ──► :2087 Caddy ─┬─ gateway-console.fuseone.io    ► frontend, backend /api   (Cloudflare Access)
 (only CF IPs)              ├─ gateway-developers.fuseone.io ► developer-portal, backend portal API
                            └─ gateway-demo.fuseone.io       ► fuseone-gw   (gateway-next.fuseone.io too)
     backend ──writes──► Postgres ──► control-plane ──mTLS──► fuseone-gw ──records──► logstore
```

| Service | Role |
|---|---|
| `fuseone-gw` | The gateway. Configuration from `control-plane`; WAF rules in `waf/`. |
| `control-plane` | Streams the configuration in Postgres to the data plane (gRPC, mTLS). |
| `logstore` | `fuseone-gw logs serve`: write-ahead log and Parquet files in `logs/` (a local directory in place of a bucket). |
| `backend`, `postgres`, `frontend`, `developer-portal` | Console, portal and their API. |
| `caddy` | TLS (Cloudflare Origin CA) and the only published port, 2087. |
| `upstream` | Deterministic sample API (orders, customers, payments). |
| `loadgen` | Steady traffic, `LOADGEN_RPS` requests a second (default 5), some of it attack-shaped. |
| `bootstrap` | One-shot: admin password, environment (engine `fuseone-gw`), sample APIs, log engine, WAF profile `demo`. |

## Isolation

The host runs other demos; this one keeps to itself:

- Everything lives in `/opt/fuseone-api-gateway`, compose project `fuseone-gw-demo`.
- Networks: `br-fogw` (172.30.70.0/24) and the internal `br-fogwdb`
  (172.30.71.0/24, Postgres only).
- `firewall/apply.sh` writes its own nftables table, `inet fuseone_gw_demo`,
  restored at boot by `fuseone-gw-demo-firewall.service`:
  - port 2087 accepts Cloudflare's ranges only;
  - the demo's containers cannot reach the host, and cannot open connections
    outside their own bridge at all (none of them needs the internet).
- The console requires the `Cf-Access-Jwt-Assertion` header (Cloudflare Access).
  The portal host forwards only the portal API and login to the backend.
- `/internal/*`, `/v1/traces` and `/health/*` are never routed from outside.

## Deploy

For an existing APISIX installation, complete [the migration](#moving-an-existing-install-off-apisix) before shipping.

From a workstation, at the repo root:

```sh
SSH="ssh -i ~/.ssh/id_ed25519 root@<demo host>" deploy/demo/ship.sh   # tag = git short sha
```

It builds the five images (backend, frontend, developer portal, fuseone-gw, control plane), loads them on the host over ssh (`docker save | docker load`,
no registry) and copies this directory to `/opt/fuseone-api-gateway`, leaving
`.env`, `certs/` and `generated/` alone. Then, on the host:

```sh
/opt/fuseone-api-gateway/install.sh <tag>    # first time, and to change the tag
```

The first run generates `.env` (mode 600: database,
JWT and encryption secrets, admin password), copies the origin certificate
from `CERT_SOURCE` (default `/opt/artex/certs`), applies the firewall, starts
the stack and runs `bootstrap`. Credentials end up in `credentials.txt` (mode 600).

Cloudflare side: proxied DNS records for the four hosts, an Origin Rule sending
them to port 2087, and an Access application on `gateway-console.fuseone.io`.

## Starts and the configuration cache

fuseone-gw keeps the last configuration it received in `cache/config.json`,
with the GeoIP database beside it (`cache/config.geoip.mmdb`). Here it runs
with `--control-plane-cache-start=refuse`: no start serves the cache, Docker's
restarts and a host reboot included. Each start waits for a snapshot from the
control plane and applies it before it takes traffic. Without one by the
startup timeout (30 s), it exits, and Docker starts it again. The cache is
still written, and migrated to the running version's form, so that the file
an earlier version could read holds no subscription key outside its binding.

`install.sh` runs `precheck.sh` before it changes anything (`.env`, the
firewall, the certificates or a container), then again right before
`docker compose up`. Both checks only read:

- the images of the tag given, or of the installed tag, must declare what
  this kit relies on: `io.fuseone.gw.capabilities` with
  `consumer-service-binding` and `cache-start-refuse`, and
  `io.fuseone.cp.capabilities` with `consumer-service-binding-filter`.
  A tag names whatever was loaded last under it (`NO_BUILD=1 ship.sh`
  ships images built elsewhere), so the images themselves are checked.
  Services using either image keep `pull_policy: never` to use the local
  images even for the `latest` tag. Avoid retagging them during installation.
- the resolved Compose services must use these images with the kit's
  entrypoints and commands, including `--control-plane-cache-start=refuse`
  on `fuseone-gw`. Its control plane address and cache mount must match the
  ones checked here. The log store shares the gateway image. Checking the
  image names alone would miss a change to the gateway service in a local
  override. The installer clears an exported `TAG` before both checks.
- `cache/` must be a directory and `cache/config.json` a regular file, or
  absent. Links and special files are refused.

The first check renders the intended tag even on a fresh install. A refusal
there leaves the installation untouched. The second check uses the actual
environment and stops before the first `compose up`. It does not undo earlier
setup work. Neither check prints the resolved configuration or cache.

## Moving to an earlier version

`ship.sh` replaces this kit, and the installer that checks it, before
`install.sh` runs. A release from before the service binding, or images
without the labels above, cannot be verified by this kit. Older control
planes may send every consumer to every data plane. Older gateways may
start from a stale cache. Before shipping an earlier version:

1. Stop the gateway (`docker compose stop fuseone-gw`) and keep it out of
   traffic.
2. Move `cache/config.json` out of `cache/` yourself, keep it with the
   rollback backup, and check that it is gone. Leave the GeoIP database.
3. Start the earlier gateway only once a control plane that filters each
   stream by what its data plane enforces is serving the environment.

A complete earlier kit with its own control plane stays outside this safe
path, and no check on the gateway's start keeps a control plane from being
replaced later.

## WAF

`waf/rules.conf` is the rule set: Coraza's recommended configuration
(`waf/coraza.conf-recommended`), then the Core Rule Set release pinned in
`waf/crs.pin`, which `install.sh` fetches on the host and checks against its
SHA-256 (`waf/fetch-crs.sh`, into `waf/crs/`). The bootstrap makes one
profile, `demo`, in detect mode over the sample APIs' services, once: change
its mode, paranoia level or bindings in the console (WAF), and the gateway
follows. Its events are on the WAF page, and in the
`fuseone_gw_waf_requests_total{profile,verdict}` metric.

```sh
cd /opt/fuseone-api-gateway
docker compose exec control-plane /control-plane dp list --env default
docker compose logs --tail 50 fuseone-gw logstore
```

The sample APIs run threat-protection, limit-count, limit-req, cors and
data-masking, besides the WAF.

## Moving an existing install off APISIX

Complete these steps on the previous release **before running `ship.sh`**.
The new installer removes the APISIX and etcd containers. The console's
Postgres copy can be incomplete after an interrupted write or an edit made
directly in the Admin API.

1. Pause edits and take restorable backups of Postgres, etcd and the
   deployment configuration, including the existing `GATEWAY_CONFIG_KEY`.
   Keep the previous kit and images for rollback.
2. For each environment still on APISIX, compare the live Admin API with
   the recorded configuration. If a resync is needed, use the previous
   release's `control-plane import --env <slug>` with its database and the
   same configuration key while the Admin API is reachable. This replaces
   the recorded APISIX resources. Check private keys separately. The Admin
   API cannot return missing private keys.
3. Verify routes, upstreams, credentials, TLS and the revision served by
   each data plane. Switch the verified environment to `fuseone-gw` in the
   console. Check the converted platform flows and test traffic again.
4. Leave Postgres running for the installer check. Ship the new kit and
   run the installer. Confirm the sample APIs, any custom routes and the
   logs before resuming edits. Retain the etcd volume and rollback backup
   until verification is complete. Once the transition is complete,
   retire the obsolete APISIX variables from the active `.env`.
