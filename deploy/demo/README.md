# Demo: APISIX and fuseone-gw side by side

The public demo of FuseOne API Gateway, and the field test of fuseone-gw.
APISIX serves the demo traffic and mirrors every request to fuseone-gw. Both
log each request to `logsink`, which pairs the two logs by `X-Correlation-Id` and
counts the requests where the two gateways answered differently.

```
Cloudflare ──► :2087 Caddy ─┬─ gateway-console.fuseone.io    ► frontend, backend /api   (Cloudflare Access)
 (only CF IPs)              ├─ gateway-developers.fuseone.io ► developer-portal, backend portal API
                            ├─ gateway-demo.fuseone.io       ► APISIX ──mirror──► fuseone-gw
                            └─ gateway-next.fuseone.io       ► fuseone-gw
                                   APISIX, fuseone-gw ──http-logger──► logsink
```

| Service | Role |
|---|---|
| `apisix`, `etcd` | The current gateway and its config store. |
| `fuseone-gw` | The Rust gateway, reading APISIX's config, with `proxy-mirror` dropped (`FUSEONE_GW_SKIP_PLUGINS`). |
| `backend`, `postgres`, `frontend`, `developer-portal` | Console, portal and their API. |
| `caddy` | TLS (Cloudflare Origin CA) and the only published port, 2087. |
| `upstream` | Deterministic sample API (orders, customers, payments). |
| `logsink` | Pairs the gateways' logs; `/summary`, `/mismatches`. |
| `loadgen` | Steady traffic, `LOADGEN_RPS` requests a second (default 5). |
| `bootstrap` | One-shot: admin password, environment, sample APIs, comparison rule. |

## Isolation

The host runs other demos; this one keeps to itself:

- Everything lives in `/opt/fuseone-api-gateway`, compose project `fuseone-gw-demo`.
- Networks: `br-fogw` (172.30.70.0/24) and the internal `br-fogwdb`
  (172.30.71.0/24, Postgres and etcd only).
- `firewall/apply.sh` writes its own nftables table, `inet fuseone_gw_demo`,
  restored at boot by `fuseone-gw-demo-firewall.service`:
  - port 2087 accepts Cloudflare's ranges only;
  - the demo's containers cannot reach the host, and cannot open connections
    outside their own bridge at all (none of them needs the internet).
- APISIX's Admin API answers the compose network only; no serverless plugins.
- The console requires the `Cf-Access-Jwt-Assertion` header (Cloudflare Access).
  The portal host forwards only the portal API and login to the backend.
- `/internal/*`, `/v1/traces` and `/health/*` are never routed from outside.

## Deploy

From a workstation, at the repo root:

```sh
SSH="ssh -i ~/.ssh/id_ed25519 root@<demo host>" deploy/demo/ship.sh   # tag = git short sha
```

It builds the five images, loads them on the host over ssh (`docker save | docker load`,
no registry) and copies this directory to `/opt/fuseone-api-gateway`, leaving
`.env`, `certs/` and `generated/` alone. Then, on the host:

```sh
/opt/fuseone-api-gateway/install.sh <tag>    # first time, and to change the tag
```

The first run generates `.env` (mode 600: database, Admin API key, keyring,
JWT and encryption secrets, admin password), copies the origin certificate
from `CERT_SOURCE` (default `/opt/artex/certs`), applies the firewall, starts
the stack and runs `bootstrap`. Credentials end up in `credentials.txt` (mode 600).

Cloudflare side: proxied DNS records for the four hosts, an Origin Rule sending
them to port 2087, and an Access application on `gateway-console.fuseone.io`.

## Comparing the gateways

```sh
cd /opt/fuseone-api-gateway
docker compose exec logsink wget -qO- 127.0.0.1:8080/summary
docker compose exec logsink wget -qO- 127.0.0.1:8080/mismatches
```

`agree`/`disagree` count requests both gateways answered, compared by status
code and the route that served them (`compared`); `paired_share` is the share
of logged requests that were paired. The URI sent upstream, route parameters
and bodies are not compared here: the conformance suite in `gateway/bench`
checks them case by case.
`apisix_only` is a request the mirror did not deliver (or fuseone-gw did not
log) within 120 s; `fuseone_gw_only` includes traffic sent straight to
`gateway-next`. Every disagreement is also appended to `mismatches.jsonl` in
the `logsink_data` volume.

The sample APIs run threat-protection, limit-count, limit-req, cors and
data-masking. Rate limits are counted by each gateway on its own, so a pair
can legitimately disagree at the edge of a limit.
