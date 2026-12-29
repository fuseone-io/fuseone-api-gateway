# FuseOne API Gateway

<p align="center">
  <img src="docs/assets/icon.svg" alt="FuseOne API Gateway" width="120" />
</p>

<p align="center">
  Enterprise API Gateway Platform — powered by fuseone-gw, our Rust gateway on Pingora
</p>

<p align="center">
  <a href="https://github.com/fuseone-io/fuseone-api-gateway/actions/workflows/build-images.yml">
    <img src="https://github.com/fuseone-io/fuseone-api-gateway/actions/workflows/build-images.yml/badge.svg" alt="Build" />
  </a>
  <a href="https://hub.docker.com/r/devopsfuseone/fuseone-api-gateway-backend">
    <img src="https://img.shields.io/docker/pulls/devopsfuseone/fuseone-api-gateway-backend?label=backend%20pulls" alt="Docker Pulls" />
  </a>
  <img src="https://img.shields.io/badge/Rust-Pingora-orange?logo=rust" alt="Rust on Pingora" />
  <img src="https://img.shields.io/badge/Go-1.24-00ADD8?logo=go" alt="Go 1.24" />
  <img src="https://img.shields.io/badge/Next.js-16-black?logo=next.js" alt="Next.js 16" />
</p>

---

## Overview

FuseOne API Gateway is a full-featured, enterprise-grade API management platform that provides a modern management console and its own gateway, fuseone-gw. It delivers policy enforcement, real-time observability, traffic control, and a developer portal — all from a single deployment.

### Key capabilities

| Feature | Details |
|---|---|
| **API Management** | CRUD for routes, upstreams, services, consumers |
| **Plugin Policies** | Nearly 80 plugins native to the Rust data plane, FuseOne's own included, plus sandboxed JavaScript (`script`) |
| **Authentication** | JWT, API Key, Basic Auth, OAuth2 / OIDC, HMAC, LDAP |
| **Rate Limiting** | Per-consumer, per-route, per-IP (limit-req, limit-count, limit-conn) |
| **Observability** | OpenTelemetry traces, Prometheus metrics, per-phase timing waterfall |
| **AI Gateway** | LLM proxy, prompt injection protection, semantic caching |
| **GraphQL** | Depth limit, complexity control, introspection guard, allowlist |
| **Event Gateway** | Expose Kafka topics and NATS subjects as managed REST/SSE/WebSocket/Webhook APIs |
| **Service Mesh** | mTLS, traffic policies, topology view |
| **Developer Portal** | Self-service API subscription, docs, API key management |
| **Multi-environment** | Promote configs across dev/staging/prod environments |
| **Audit & RBAC** | Full audit trail, fine-grained role-based access control |

---

## Architecture

<p align="center">
  <img src="docs/assets/architecture.svg" alt="FuseOne API Gateway architecture: clients, data plane, upstreams and control plane" width="100%" />
</p>

**Component roles:**

- **Backend (Go)** — REST API for the management console and the developer portal. Keeps each environment's gateway configuration and its own data in PostgreSQL, and receives traces and debug logs from the gateway. Handles auth, RBAC, audit and tracing aggregation.
- **Frontend (Next.js)** — Management dashboard. All API resources, monitoring, traces, alerts, settings.
- **Developer Portal (Next.js)** — Self-service portal for API consumers: subscription, API key generation, documentation.
- **Control plane (Go)** — the backend's `control-plane` command: streams each environment's configuration from PostgreSQL to its data planes over gRPC with mTLS, and reports what each one serves.
- **fuseone-gw (Rust)** — the data plane, on Cloudflare's Pingora: routing, plugins and TLS, fed by the control plane, with no database credentials and no etcd.
- **Event Gateway (Go)** — Multi-protocol event mediator supporting Kafka (TLS, mTLS, SASL PLAIN/SCRAM) and NATS (Core, JetStream, TLS, mTLS, NKey). Exposes topics/subjects as REST, SSE, WebSocket, and Webhook APIs, published through the API Gateway as Event APIs.
- **PostgreSQL** — Gateway configuration, auth, users, roles, audit log, dashboard settings.

---

## fuseone-gw

> [!IMPORTANT]
> **fuseone-gw is still in development.** Its operations side is not production-hardened yet, and its image and Helm chart are not published.

[`gateway/`](gateway/) holds **fuseone-gw**, our own data plane written in Rust on Cloudflare's [Pingora](https://github.com/cloudflare/pingora). It replaces APISIX (nginx/OpenResty) with a memory-safe gateway, configured from PostgreSQL through the backend, without etcd.

What works today:

- APISIX-compatible routing (on the normalized path, as APISIX), upstreams, services, consumers, consumer groups, plugin configs, global rules and plugin metadata.
- The APISIX plugins FuseOne uses (authentication including OpenID Connect bearer tokens, rate limiting, transformations, security, all its loggers) and all FuseOne plugins: the GraphQL guards, `threat-protection`, `data-masking`, `http-callout`, `api-composition`, `opentelemetry` and `fuseone-timing`.
- **Its own control plane**: the configuration lives in PostgreSQL and the backend's `control-plane` streams it to the data planes over gRPC with mTLS, no etcd. The console lists the data planes of each environment and can revoke them.
- **Platform flows**: policies the platform runs before or after every API's own, which APIs cannot override.
- Secret references (`$env://`, `$secret://` with Vault, AWS Secrets Manager and GCP Secret Manager), the managers set up in the console.
- gRPC: proxying over HTTP/2 with or without TLS, gRPC-Web for browsers (server streams included), and JSON transcoding with protos managed in the console.
- Stream proxy (TCP and UDP): stream routes by gateway port, gateway address, client address and TLS server name, upstreams with retries, health checks and TLS, `ip-restriction`, `limit-conn`, `mqtt-proxy` (with consistent hashing, each MQTT client to its broker), `traffic-split` and `syslog` (a log line per connection). Ports open and close as routes come and go, within a range the operator allows, without a restart; TLS ports terminate TLS or pass it through by SNI.
- TLS with SNI certificates and post-quantum key exchange (X25519MLKEM768); client connection limits (header timeout, keep-alive limits).
- Conformance: a bench sends the same requests to APISIX and fuseone-gw and compares their answers; 1404 out of 1404 cases behave identically (see [`gateway/README.md`](gateway/README.md) for the plugin list and the deliberate differences).

What is missing:

- Production hardening of the operations side, and a published image or Helm chart.

To run it, start the platform with the `fuseone-gw` profile: the control plane streams the default environment's configuration from Postgres over mTLS, and fuseone-gw serves it on port **9081**. Prepare the certificates once, after the backend has applied its migrations (`make backend`); [`gateway/README.md`](gateway/README.md#control-plane) explains the control plane.

```bash
make infra-gw          # scripts/dev-control-plane.sh, then docker compose --profile fuseone-gw up -d --build
curl http://localhost:9081/your/route
```

The console writes Postgres alone and the control plane streams the changes to the data planes.

---

## Moving off APISIX

This release has no APISIX engine. Its migrations refuse to run while an environment is still on `apisix`, and they name each one. Move them first using a build that still supports both engines, such as [8d3f1ac](https://github.com/fuseone-io/fuseone-api-gateway/commit/8d3f1ac). Complete the switch before you upgrade the Helm chart. The database check cannot stop Helm from removing the APISIX and etcd workloads.

1. Pause edits and back up Postgres, etcd and the configuration, including `GATEWAY_CONFIG_KEY`.
2. For each environment still on `apisix`, check that the console's copy matches the live Admin API. If it does not, use that dual-engine build to run `control-plane import --env <slug>` with the same configuration key. The Admin API cannot return private keys, so check certificates separately.
3. Switch the environment to `fuseone-gw` in Settings > Environments, and verify the routes and the revision each data plane serves.
4. Follow the [migration 000054 upgrade procedure](#upgrading-across-migration-000054). A fresh install starts on `fuseone-gw` with nothing to move.

[`deploy/demo/README.md`](deploy/demo/README.md#moving-an-existing-install-off-apisix) has the same steps for the demo kit.

### Upgrading across migration 000054

This is a one-time maintenance window for the management API. The first new `gateway-api` process migrates Postgres at startup. Older replicas may keep returning HTTP 200 from `/health/ready` while their queries fail. An old replica can even produce an empty backup.

1. Finish the engine switch above if necessary. Pause configuration changes and backup jobs. Back up Postgres and retain the current `GATEWAY_CONFIG_KEY`.
2. Stop **all** older `gateway-api` replicas sharing this database before starting a new one. With Helm, scale the backend Deployment to zero, wait for the old pods to terminate and prevent any autoscaler from restarting them. Skip the usual rolling update for this transition.
3. Upgrade the backend and console together, using matching image versions. Restore the desired backend replica count. Verify that `GET /api/environments` returns the expected slugs and that deployed routes still have their IDs. Check the environment list in a new backup before resuming scheduled jobs.
4. To roll back, stop the new backend replicas and restore the pre-upgrade database before starting the old version. A Helm rollback alone leaves the new schema in place. The down SQL reverses the ID and plugin renames but cannot recover the deleted connection values or the old `apisix` setting.

Update clients to read `service_id`, `route_ids` and `plugins` in place of `apisix_service_id`, `apisix_route_ids` and `apisix_plugins`. For this release only, Event API creation and updates accept `apisix_plugins` as an input alias. Sending both spellings returns HTTP 400. Use `gateway` in readiness responses. Remove `admin_url`, `api_key` and `control_url` from environment payloads. Writes to `/api/settings/apisix` return HTTP 410.

---

## Docker Images

The following images are published to Docker Hub under `devopsfuseone/`:

| Image | Description | Runtime base |
|---|---|---|
| `devopsfuseone/fuseone-api-gateway-backend` | Go backend API | `gcr.io/distroless/static-debian12:nonroot` |
| `devopsfuseone/fuseone-api-gateway-frontend` | Next.js management console | `gcr.io/distroless/nodejs22-debian12:nonroot` |
| `devopsfuseone/fuseone-developer-portal` | Next.js developer portal | `gcr.io/distroless/nodejs22-debian12:nonroot` |
| `devopsfuseone/fuseone-event-gateway` | Event gateway (Kafka + NATS) | `gcr.io/distroless/static-debian12:nonroot` |

The images run as uid 65532 and have no shell or package manager. The runtime bases, the
control plane's and fuseone-gw's included, are pinned by digest; Dependabot proposes new
digests weekly.

- **Health checks** are HTTP: the chart's probes use `httpGet`, and the event gateway's
  container healthcheck is `event-gateway healthcheck`.
- **Writable paths:** the backend clones backups into `/tmp`, and Next.js keeps its cache in
  `/app/.next/cache`. The chart mounts an `emptyDir` on each and keeps the root
  filesystem read-only.
- **Debugging:** attach an ephemeral container with the tools you need, for example
  `kubectl debug -it <pod> --image=busybox --target=<container>`, or in Docker
  `docker run --rm -it --pid=container:<name> --network=container:<name> busybox`. For a
  shell in the image itself, rebuild it on the base's `:debug-nonroot` tag, which adds
  busybox.

---

## Quick Start (Docker Compose)

### Prerequisites

- Docker 24+ with Compose v2 and enough RAM for the Rust build
- Go 1.24.1 or later, Node.js 22, pnpm and OpenSSL
- Optional Air for Go hot reload

### 1. Clone and configure

```bash
git clone https://github.com/fuseone-io/fuseone-api-gateway.git
cd fuseone-api-gateway
cp .env.example .env
(cd frontend && pnpm install --frozen-lockfile)
(cd developer-portal && pnpm install --frozen-lockfile)
```

Set different random values for `JWT_SECRET` and `GATEWAY_CONFIG_KEY` in your local `.env`. Use `openssl rand -hex 32` for each. Set `DB_PASSWORD` before the first start of PostgreSQL, using a URL-safe value such as another random hex string. For an existing volume, keep the database's current password. Keep the configuration key across restarts.

### 2. Start the platform

In terminal 1, from the repository root, export the settings from the local file you just created and reviewed. The backend runs on the host and reads the process environment. Only source a file you trust.

```bash
set -a
. ./.env
set +a
make dev
```

Once the backend has migrated the database, open terminal 2 in the repository root and export the same settings before issuing the certificate. The first build can take several minutes.

```bash
set -a
. ./.env
set +a
make infra-gw
curl --retry 10 --retry-connrefused -fsS http://localhost:9095/metrics
```

The gateway serves HTTP on port 9081. To add external Prometheus, run `docker compose --profile fuseone-gw --profile prometheus up -d` after preparing the gateway.

Access the dashboard at **http://localhost:3000** and log in with the default admin user (`admin` / `changeme`). Change this password right after the first login.

> [!WARNING]
> **Default credentials are for local development only.** Before exposing the platform to any network, change:
>
> - the default admin user password (`admin` / `changeme`)
> - `GATEWAY_CONFIG_KEY`, which seals certificate keys and secret credentials in Postgres (`openssl rand -hex 32`), and keep the control plane's CA key offline
> - the database and ClickHouse passwords (`gateway` / `fuseone` in `docker-compose.yml`, `.env` and the Helm chart)
> - `JWT_SECRET` (use a random value of at least 32 characters, e.g. `openssl rand -hex 32`)

---

## Local Development

Follow the [quick start](#quick-start-docker-compose) to prepare your local `.env` and export its settings before starting the backend or control plane.

```bash
# Backend only (requires infra running)
make backend          # go run via air — hot reload on :8080

# Frontend only
make frontend         # pnpm dev — hot reload on :3000

# Developer portal
cd developer-portal && pnpm dev   # :3001

# Run all tests
cd backend && go test ./...
cd frontend && pnpm test
```

**Directory layout:**

```
fuseone-api-gateway/
├── backend/              # Go API server (Gin + pgx + Viper)
│   ├── cmd/              # Entry points
│   ├── internal/
│   │   ├── handler/      # HTTP handlers
│   │   ├── service/      # Business logic
│   │   ├── repository/   # PostgreSQL queries
│   │   └── middleware/   # Auth, audit, CORS
│   └── migrations/       # Embedded SQL migrations
├── frontend/             # Next.js management console
│   └── src/
│       ├── app/          # App Router pages
│       ├── components/   # Shared UI components
│       ├── lib/          # API client, utilities
│       ├── stores/       # Zustand state stores
│       └── types/        # TypeScript types
├── developer-portal/     # Next.js developer portal
├── event-gateway/        # Go event gateway (Kafka + NATS)
├── gateway/              # fuseone-gw, the Rust data plane
├── custom-plugins/
│   └── apisix/plugins/   # FuseOne Lua plugins, the conformance bench's reference
├── docs/                 # Guides and diagrams (docs/assets)
└── charts/fuseone/       # Helm chart
```

---

## Kubernetes / Helm

### Install (console)

```bash
helm install fuseone charts/fuseone \
  --set backend.secrets.jwtSecret=$(openssl rand -hex 32) \
  --set backend.secrets.dbPassword=changeme \
  --set backend.secrets.gatewayConfigKey=$(openssl rand -hex 32) \
  --namespace fuseone --create-namespace
```

### Deployment modes

| Mode | Command |
|---|---|
| **Console** (default) | `helm install fuseone charts/fuseone` |
| **fuseone-gw** (console, control plane and data planes) | `-f charts/fuseone/values-fuseone-gw.yaml --set controlPlane.pki.existingSecret=<secret> --set gateway.certificate.existingSecret=<secret>` |
| **Gateway Only** (data planes of a control plane elsewhere) | `-f charts/fuseone/values-gateway-only.yaml --set gateway.certificate.existingSecret=<secret> --set gateway.controlPlane.address=<host:port>` |

The data plane needs a certificate for an existing environment. Start with `gateway.enabled=false`, issue the certificate, then upgrade with the gateway enabled. See [values-fuseone-gw.yaml](charts/fuseone/values-fuseone-gw.yaml).

### Production values

Set `DB_HOST` and `DB_PASS` for the `gateway` user of the `fuseone_gateway` database. Set `FUSEONE_EVENT_GATEWAY_KEY` to a value generated once with `openssl rand -hex 32`. Store it and use the same value in every data plane release. The production profile requires TLS for PostgreSQL. Supply an existing TLS-enabled database with the schema privileges required by the application. The bundled PostgreSQL image starts without TLS by default.

```bash
helm install fuseone charts/fuseone \
  -f charts/fuseone/values-production.yaml \
  --set-string eventGateway.secrets.gatewayKey="$FUSEONE_EVENT_GATEWAY_KEY" \
  --set eventGateway.config.dbSSLMode=require \
  --set postgresql.enabled=false \
  --set postgresql.external.host="$DB_HOST" \
  --set backend.secrets.jwtSecret=$(openssl rand -hex 32) \
  --set-string backend.secrets.dbPassword="$DB_PASS" \
  --namespace fuseone --create-namespace
```

The production values file (`charts/fuseone/values-production.yaml`) enables:
- 3 replicas for backend and frontend
- Pod anti-affinity for all stateless components
- `pullPolicy: Always` for all images

---

## Security

FuseOne is designed to run in separate network zones: the API Gateway and the Developer Portal are public, the Admin Console is reachable only by the platform team (VPN / SSO), and the control plane and databases have no ingress at all.

<p align="center">
  <img src="docs/assets/security-zones.svg" alt="Secure deployment model with public, restricted and private zones" width="100%" />
</p>

The [Secure Deployment Model](docs/SECURITY-ARCHITECTURE.md) guide covers the exposure matrix, how to split the portal and console hosts, network policies and a hardening checklist.

---

## Upgrading

**Existing Event APIs.** Schedule a maintenance window for the first upgrade that requires the gateway key. Set the same `FUSEONE_EVENT_GATEWAY_KEY` on the Event Gateway and every data plane. Upgrade the backend, restart both services with the key, then **redeploy each published Event API** in its original environment. The backend writes the key reference when it builds the routes. Old routes return 401 until replaced. Check a request through fuseone-gw with a permitted consumer.

Upgrading from a release that still ran APISIX environments: see [Moving off APISIX](#moving-off-apisix).

**Kafka and NATS connections.** Back up PostgreSQL and check the broker listeners before upgrading. Upgrade the backend first so migration 000056 creates the TLS columns before the new Event Gateway reads them. The migration maps connections that used SASL under `PLAINTEXT` or `SSL` to `SASL_PLAINTEXT` or `SASL_SSL` and clears unused SASL settings.

- `SSL`, `SASL_SSL` and NATS TLS (the switch or a `tls://` URL) now verify the server over TLS 1.2 or later. Set the **CA certificate** for private roots and supply a client certificate and key if required. SASL connections now fail if the mechanism, username or password is missing. Complete all three before resuming traffic.
- Restart every Event Gateway replica after editing a connection, then check an Event API through the gateway. The console's Kafka topic browser uses a separate client.
- Before rolling back, check that the old clients can still reach the brokers. Older Kafka clients ignore the TLS setting. The 000056 down script drops the CA, client certificate and private key and leaves the SASL changes in place. Keep a protected backup before reverting the schema.

**Event Gateway internal token.** The Event Gateway requires `FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN`, shared with the backend for consumer groups. Helm generates the token for both. For offline rendering, set `eventGateway.secrets.internalToken` or `internalTokenSecret`. With Compose, generate a separate value with `openssl rand -hex 32` and put it in `.env`. Set `FUSEONE_EVENT_GATEWAY_INTERNAL_URL=http://127.0.0.1:8090` for the backend on the host. Reload the environment and restart the backend. Routes on the data plane keep using `event-gateway:8090`. Use `/health/live` for liveness and `/health` for readiness.

**WebSocket publishing and origins.** Upgrade the backend first: migration 000057 adds the **WebSocket publishing** switch and the allowed origins, which the new Event Gateway reads. It turns publishing on for Event APIs with both WebSocket and REST produce on; the others stop accepting publishes. Browsers on another origin than the gateway's are refused until their origins are listed on the Event API. Rolling back drops both columns, and older Event Gateways let every session publish from any origin again.

**Sealed broker credentials and webhook secrets.** With `GATEWAY_CONFIG_KEY` set, the backend seals existing credentials and signing secrets at startup. The API no longer returns these values. Give every Event Gateway replica the same key. Compose and Helm pass the backend's key.

- If the database already has the columns the new Event Gateway needs, upgrade all Event Gateway replicas before starting the new backend. Older replicas cannot read sealed values.
- If the same upgrade adds required columns, stop the old Event Gateway replicas, upgrade the backend, then start the new replicas. Check a broker connection and a signed webhook before resuming traffic.
- Without the right key, connections with sealed credentials are unavailable. When the broker is reachable but a webhook signing secret cannot be opened, matching deliveries stay pending until a sender can open it.

---

## Custom Plugins

fuseone-gw implements these FuseOne plugins, besides the APISIX-compatible set:

| Plugin | Phase | Description |
|---|---|---|
| `http-callout` | access | External HTTP callout during request processing |
| `data-masking` | body_filter | Redact PII / sensitive fields from responses |
| `threat-protection` | access | WAF-style payload inspection |
| `api-composition` | access | Fan-out multiple upstream calls and merge responses |
| `fuseone-timing` | all phases | Per-phase timing collection for trace waterfall |
| `opentelemetry` | rewrite / log | OpenTelemetry traces plus FuseOne phase and per-plugin timing attributes |
| `graphql-*` | access | GraphQL guards, see [GraphQL Gateway](#graphql-gateway) |

Their first versions were Lua plugins for APISIX. They stay in [`custom-plugins/apisix/plugins`](custom-plugins/apisix/plugins) as the reference the conformance bench ([`gateway/bench`](gateway/bench)) compares fuseone-gw with.

---

## GraphQL Gateway

FuseOne ships four dedicated GraphQL guard plugins, applied at the route or global level:

| Plugin | Description |
|---|---|
| `graphql-depth-limit` | Reject queries that exceed a configured nesting depth — prevents exponential query attacks |
| `graphql-complexity` | Assign cost weights to fields and block queries above a complexity budget |
| `graphql-allowlist` | Whitelist specific operation hashes; block any query not on the list (persisted queries) |
| `graphql-introspection-guard` | Disable or restrict `__schema` / `__type` introspection in production |

`graphql-proxy-cache` caches query answers. Mutations bypass the cache. `degraphql` exposes a GraphQL operation as a REST endpoint: a GET's arguments or a POST's JSON body become the variables of a query the route holds.

---

## Event Gateway

FuseOne bridges event streaming platforms with HTTP APIs, enabling any client to produce and consume events without native Kafka or NATS libraries.

### Supported Backends

| Backend | Security | Delivery |
|---|---|---|
| **Apache Kafka** | PLAINTEXT, SSL, SASL_PLAINTEXT, SASL_SSL; SASL PLAIN, SCRAM-SHA-256/512; TLS with a custom CA and client certificates (mTLS) | Persistent (log-based) |
| **NATS Core** | Token, NKey seed or a pasted `.creds` file; TLS with a custom CA and client certificates (mTLS) | Fire-and-forget (at-most-once) |
| **NATS JetStream** | Token, NKey seed or a pasted `.creds` file; TLS with a custom CA and client certificates (mTLS) | Persistent (at-least-once) |

### Event APIs

Each Event API maps a topic or subject to one or more HTTP protocols:

| Protocol | Description |
|---|---|
| **REST Produce** | `POST {context_path}/{slug}/produce` — publish messages |
| **REST Consume** | `POST {context_path}/{slug}/consume` — poll messages |
| **SSE** | `GET {context_path}/{slug}/stream` — real-time streaming via Server-Sent Events |
| **WebSocket** | `GET {context_path}/{slug}/ws` — streaming, and publishing when **WebSocket publishing** is on |
| **Webhook** | Push events to external URLs with delivery tracking |

Deploying an Event API publishes these routes on fuseone-gw (context path `/events` by default). The Event Gateway serves them on port 8090. Compose publishes this port on `127.0.0.1` only, for the local backend. Keep it private in production.

### Access

- **Gateway key.** fuseone-gw adds `FUSEONE_EVENT_GATEWAY_KEY` to every Event API request. The Event Gateway refuses requests without it, so set the same value on both (`.env.example`, or `eventGateway.secrets.gatewayKey` in the Helm chart).
- **Internal token.** The backend sends `FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN` to the Event Gateway's operational endpoints (`/internal/*`: consumer groups, reload), which refuse requests without it. Set the same value on both with Compose (`.env.example`); it must differ from the gateway key. The Helm chart generates it and keeps it across upgrades (`eventGateway.secrets.internalToken` or `internalTokenSecret` to set it, for example with GitOps tools that render without the cluster).
- **Health checks.** `/health/live` answers while the process serves HTTP. `/health` is readiness: 503 while PostgreSQL does not answer, the access rules are not loaded, or no connection in use reaches its brokers. One connection down out of several leaves it ready; the answer counts the reachable connections.
- **Observability.** Each replica serves Prometheus metrics on `:9464/metrics` (`METRICS_PORT`, `0` turns it off), without authentication: keep the port private. It also writes each minute's counts to PostgreSQL, and the console adds up all the replicas. The samples stay 30 days (`METRICS_RETENTION_DAYS`). A log line per request carries the request id, the route, the status, the duration and the trace (`LOG_ACCESS=false` turns it off). Traces continue the gateway's `traceparent` and are sent over OTLP/HTTP when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
- **Authentication.** Add an authentication plugin, such as `key-auth` with `hide_credentials: true`, to the Event API's plugins. fuseone-gw then sends the consumer it authenticated.
- **Access rules.** An Event API without rules is open to every request fuseone-gw lets through. With rules, only the consumers listed get in, each only for the actions its rule allows. **Can Produce** covers REST produce and WebSocket publishing, **Can Consume** covers REST consume, and **Can Stream** covers SSE and WebSocket reading. A request without an authenticated consumer is refused. A rule change applies to the next request, and it ends an open stream that loses its right.
- **Secrets.** Connection credentials (SASL password, NATS token, NKey seed, credentials, TLS client key) and webhook signing secrets are write-only: the API answers `*_set` (`has_tls_client_key` for the key) instead, and an update without the field keeps the stored value (`""` clears it). With `GATEWAY_CONFIG_KEY`, the backend stores them sealed and seals rows stored in clear at start; set the same key on the Event Gateway to open them.
- **WebSocket.** A session streams the topic and, with **WebSocket publishing** on, publishes to it. `?mode=publish` opens a session that only publishes: it needs **Can Produce** instead of **Can Stream** and opens no consumer. Each publish follows the REST produce rules at the time it arrives: the switch, **Can Produce**, a non-empty value and the active schema. Browsers may connect from the gateway's own origin (scheme, host and effective port) and from the Event API's **allowed origins** (`websocket_allowed_origins`, `scheme://host[:port]`); the origin check also accepts requests without `Origin`. The gateway's origin comes from the `X-Forwarded-Proto` and `X-Forwarded-Host` fuseone-gw sets: when TLS terminates in front of it, list that proxy in `FUSEONE_GW_TRUSTED_ADDRESSES`. An incoming message over `WEBSOCKET_MAX_MESSAGE_BYTES` (default 1 MiB, from 1 KiB to 64 MiB) closes the session with 1009.
- **Rate limits.** Add a `limit-count` plugin to the Event API's plugins, with `key: consumer_name` for a limit per consumer on each route. Use a `group` unique to the Event API to share that counter across its routes.

### Use Cases

- **Fintech audit** — fire-and-forget logging with Kafka persistence for regulatory compliance
- **IoT telemetry** — devices publish sensor data via REST, backends consume via SSE
- **E-commerce notifications** — order events trigger webhooks to shipping/payment services
- **Cache invalidation** — NATS pub/sub for real-time cache purge across microservices

---

## Observability

### Distributed Tracing

FuseOne uses OpenTelemetry with a custom per-phase timing overlay. Each trace provides a waterfall breakdown:

- **Auth & Rewrite** — jwt-auth, key-auth, proxy-rewrite time
- **Rate Limiting** — limit-req, limit-count, WAF access phase
- **Upstream Connect / TTFB / Transfer** — upstream timing breakdown
- **Response Processing** — CORS, response-rewrite header_filter phase

### Metrics

fuseone-gw serves Prometheus metrics at `:9091/metrics` (the `--metrics-listen` address), in the `fuseone_gw_*` families. Set `METRICS_SCRAPE_URL` on the backend to the comma-separated endpoints to scrape. List the same URLs in the corresponding environment's `metrics_url` to attribute the results. Unassigned samples appear in the default environment. External Prometheus can scrape the same endpoints.

---

## Documentation

| Guide | Description |
|---|---|
| [Secure Deployment Model](docs/SECURITY-ARCHITECTURE.md) | Network zones, exposure matrix and hardening checklist |
| [Custom Plugins](docs/CUSTOM-PLUGINS.md) | Plugin strategy, development and packaging |
| [Troubleshooting Architecture](docs/TROUBLESHOOTING-ARCHITECTURE.md) | Design of debug capture and request tracing |
| [Sharding and Multi-tenancy](docs/SHARDING-AND-MULTI-TENANCY.md) | Design study: regional deployments and multi-tenant isolation |
| [Roadmap](docs/ROADMAP.md) | Planned features |

---

## CI/CD

GitHub Actions workflows:

| Workflow | Trigger | Action |
|---|---|---|
| `build-images.yml` | push to `main`, tags, PRs | Build & push 4 Docker images + Helm lint |
| `gateway.yml` | changes under `gateway/` | fuseone-gw: format, clippy, tests and image build (not pushed) |
| `helm-release.yml` | version tags (`v*`) | Package and upload Helm charts to GitHub Release |

The frontend and developer-portal images pin pnpm (`12.30.1`) and declare dependency build scripts in `pnpm-workspace.yaml`, so new pnpm releases cannot break the build unannounced.

Required GitHub secrets:

| Secret | Description |
|---|---|
| `DOCKERHUB_USERNAME` | Docker Hub username |
| `DOCKERHUB_TOKEN` | Docker Hub access token |

---

## Contributing

1. Fork the repository
2. Create a feature branch: `git checkout -b feat/your-feature`
3. Write tests first (TDD): backend Go tests, frontend Vitest
4. Implement the feature
5. Submit a pull request

---

## License

This project is licensed under the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for attributions and [gateway/THIRD-PARTY-NOTICES.txt](gateway/THIRD-PARTY-NOTICES.txt) for third-party code ported into fuseone-gw.

Each source file opens with `Copyright 2026 FuseOne` and `SPDX-License-Identifier: Apache-2.0`, in its comment style. Generated, third-party and adapted files are listed in [.spdx-exceptions](.spdx-exceptions) with the credit they keep. CI checks both (`python3 scripts/check_spdx.py`).

Copyright © 2026 FuseOne. FuseOne API Gateway is an independent project, not affiliated with The Apache Software Foundation.
