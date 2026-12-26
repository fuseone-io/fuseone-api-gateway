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
