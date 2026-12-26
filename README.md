# FuseOne API Gateway

<p align="center">
  <img src="docs/assets/icon.svg" alt="FuseOne API Gateway" width="120" />
</p>

<p align="center">
  Enterprise API Gateway Platform — powered by Apache APISIX 3.21
</p>

<p align="center">
  <a href="https://github.com/fuseone-io/fuseone-api-gateway/actions/workflows/build-images.yml">
    <img src="https://github.com/fuseone-io/fuseone-api-gateway/actions/workflows/build-images.yml/badge.svg" alt="Build" />
  </a>
  <a href="https://hub.docker.com/r/devopsfuseone/fuseone-api-gateway-backend">
    <img src="https://img.shields.io/docker/pulls/devopsfuseone/fuseone-api-gateway-backend?label=backend%20pulls" alt="Docker Pulls" />
  </a>
  <img src="https://img.shields.io/badge/APISIX-3.21-blue" alt="APISIX 3.21" />
  <img src="https://img.shields.io/badge/Go-1.24-00ADD8?logo=go" alt="Go 1.24" />
  <img src="https://img.shields.io/badge/Next.js-16-black?logo=next.js" alt="Next.js 16" />
</p>

---

## Overview

FuseOne API Gateway is a full-featured, enterprise-grade API management platform that provides a modern management console on top of Apache APISIX. It delivers policy enforcement, real-time observability, traffic control, and a developer portal — all from a single deployment.

### Key capabilities

| Feature | Details |
|---|---|
| **API Management** | CRUD for routes, upstreams, services, consumers |
| **Plugin Policies** | 60+ built-in APISIX plugins + custom FuseOne plugins |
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

- **Backend (Go)** — REST API for the management console and the developer portal. Configures the gateway through the APISIX Admin API, stores its own data in PostgreSQL, and receives traces and debug logs from the gateway. Handles auth, RBAC, audit and tracing aggregation.
- **Frontend (Next.js)** — Management dashboard. All API resources, monitoring, traces, alerts, settings.
- **Developer Portal (Next.js)** — Self-service portal for API consumers: subscription, API key generation, documentation.
- **Custom APISIX** — Apache APISIX 3.21 with FuseOne Lua plugins pre-baked in: `http-callout`, `data-masking`, `threat-protection`, `api-composition`, `fuseone-timing`, four GraphQL guards, and a patched `opentelemetry` plugin.
- **Event Gateway (Go)** — Multi-protocol event mediator supporting Kafka (PLAINTEXT, SASL_SSL, SCRAM) and NATS (Core, JetStream, TLS, NKey). Exposes topics/subjects as REST, SSE, WebSocket, and Webhook APIs, published through the API Gateway as Event APIs.
- **etcd** — State store for APISIX (routes, upstreams, plugins, consumers). Only the gateway nodes connect to it; the backend changes configuration through the Admin API.
- **PostgreSQL** — Auth, users, roles, audit log, dashboard settings.

---

## fuseone-gw (experimental)

> [!IMPORTANT]
> **fuseone-gw is in development and not ready for production.** APISIX remains the default and recommended gateway. fuseone-gw is opt-in, for evaluation.

[`gateway/`](gateway/) holds **fuseone-gw**, our own data plane written in Rust on Cloudflare's [Pingora](https://github.com/cloudflare/pingora). It is meant to replace APISIX (nginx/OpenResty) with a memory-safe gateway, configured from PostgreSQL through the backend, without etcd.

What works today:

- APISIX-compatible routing (on the normalized path, as APISIX), upstreams, services, consumers, consumer groups, plugin configs, global rules and plugin metadata.
- The APISIX plugins FuseOne uses (authentication including OpenID Connect bearer tokens, rate limiting, transformations, security, all its loggers) and all FuseOne plugins: the GraphQL guards, `threat-protection`, `data-masking`, `http-callout`, `api-composition`, `opentelemetry` and `fuseone-timing`.
- **Its own control plane**: the configuration lives in PostgreSQL and the backend's `control-plane` streams it to the data planes over gRPC with mTLS, no etcd. APISIX can still be the source while both run side by side. The console lists the data planes of each environment and can revoke them.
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
make infra-gw          # scripts/dev-control-plane.sh, then docker compose --profile fuseone-gw up -d
curl http://localhost:9081/your/route     # fuseone-gw
curl http://localhost:9080/your/route     # APISIX
```

Every environment is on fuseone-gw: the console writes Postgres alone and the control plane streams the changes to the data planes. APISIX on port 9080 is not written by the console.

### Moving off APISIX

This release has no APISIX engine. Its migrations refuse to run while an environment is still on `apisix`, and they name each one. Move them on the previous release first:

1. Pause edits and back up Postgres, etcd and the configuration, including `GATEWAY_CONFIG_KEY`.
2. For each environment still on `apisix`, check that the console's copy matches the live Admin API. If it does not, run the previous release's `control-plane import --env <slug>` with the same configuration key. The Admin API cannot return private keys, so check certificates separately.
3. Switch the environment to `fuseone-gw` in Settings > Environments, and verify the routes and the revision each data plane serves.
4. Upgrade. A fresh install starts on `fuseone-gw` with nothing to move.

[`deploy/demo/README.md`](deploy/demo/README.md#moving-an-existing-install-off-apisix) has the same steps for the demo kit.

---

## Docker Images

All images are published to Docker Hub under `devopsfuseone/`:

| Image | Description |
|---|---|
| `devopsfuseone/fuseone-api-gateway-backend` | Go backend API |
| `devopsfuseone/fuseone-api-gateway-frontend` | Next.js management console |
| `devopsfuseone/apisix` | Apache APISIX + FuseOne custom plugins |
| `devopsfuseone/fuseone-developer-portal` | Next.js developer portal |
| `devopsfuseone/fuseone-event-gateway` | Event gateway (Kafka + NATS) |

---

## Quick Start (Docker Compose)

### Prerequisites

- Docker 24+ and Docker Compose v2
- 4 GB RAM minimum

### 1. Clone and configure

```bash
git clone https://github.com/fuseone-io/fuseone-api-gateway.git
cd fuseone-api-gateway
cp .env.example .env
```

Edit `.env` and set at minimum:

```env
JWT_SECRET=your-secret-here
DB_PASSWORD=your-db-password
```

### 2. Start the platform

```bash
# Start APISIX + etcd + PostgreSQL
make infra

# Start backend (hot reload via air)
make backend

# Start frontend
make frontend
```

Access the dashboard at **http://localhost:3000** and log in with the default admin user (`admin` / `changeme`). Change this password right after the first login.

> [!WARNING]
> **Default credentials are for local development only.** Before exposing the platform to any network, change:
>
> - the default admin user password (`admin` / `changeme`)
> - the gateway Admin API key (`fuseone-gateway-admin-key` in `apisix-config.yaml` and `backend.secrets.apisixApiKey` + `apisix.apisix.admin.credentials.admin` in the Helm chart), and restrict `deployment.admin.allow_admin` (default `0.0.0.0/0`) to trusted networks
> - the database and ClickHouse passwords (`gateway` / `fuseone` in `docker-compose.yml`, `.env` and the Helm chart)
> - `JWT_SECRET` (use a random value of at least 32 characters, e.g. `openssl rand -hex 32`)

---

## Local Development

Requirements: Go 1.24+, Node.js 22, pnpm 12 and Docker.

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
├── gateway/              # fuseone-gw, Rust data plane (experimental)
├── custom-plugins/
│   └── apisix/
│       ├── Dockerfile    # Custom APISIX image
│       └── plugins/      # FuseOne Lua plugins
├── docs/                 # Guides and diagrams (docs/assets)
├── charts/               # Helm charts
│   ├── fuseone/          # Umbrella chart
│   ├── apisix/           # APISIX sub-chart
│   └── etcd/             # etcd sub-chart
└── apisix-config.yaml    # APISIX runtime config
```

---

## Kubernetes / Helm

### Install (full platform)

```bash
ADMIN_KEY=$(openssl rand -hex 16)
helm install fuseone charts/fuseone \
  --set backend.secrets.jwtSecret=$(openssl rand -hex 32) \
  --set backend.secrets.dbPassword=changeme \
  --set backend.secrets.apisixApiKey=$ADMIN_KEY \
  --set apisix.apisix.admin.credentials.admin=$ADMIN_KEY \
  --namespace fuseone --create-namespace
```

### Deployment modes

| Mode | Command |
|---|---|
| **Full Platform** (default) | `helm install fuseone charts/fuseone` |
| **Gateway Only** (no console) | `--set backend.enabled=false --set frontend.enabled=false --set postgresql.enabled=false` |
| **Console Only** (remote gateway) | `--set apisix.enabled=false --set etcd.enabled=false --set backend.config.apisixAdminURL=http://remote:9180` |

### Production values

```bash
helm install fuseone charts/fuseone \
  -f charts/fuseone/values-production.yaml \
  --set backend.secrets.jwtSecret=$(openssl rand -hex 32) \
  --set backend.secrets.dbPassword=<DB_PASS> \
  --namespace fuseone --create-namespace
```

The production values file (`charts/fuseone/values-production.yaml`) enables:
- 3 replicas for backend, frontend, and APISIX
- Pod anti-affinity for all stateless components
- Hard anti-affinity for etcd (one pod per node)
- `pullPolicy: Always` for all images
- LoadBalancer service for APISIX

---

## Security

FuseOne is designed to run in separate network zones: the API Gateway and the Developer Portal are public, the Admin Console is reachable only by the platform team (VPN / SSO), and the gateway Admin API, etcd and databases have no ingress at all.

<p align="center">
  <img src="docs/assets/security-zones.svg" alt="Secure deployment model with public, restricted and private zones" width="100%" />
</p>

The [Secure Deployment Model](docs/SECURITY-ARCHITECTURE.md) guide covers the exposure matrix, how to split the portal and console hosts, network policies and a hardening checklist.

---

## Upgrading

### APISIX 3.15 → 3.21

The gateway image is built on Apache APISIX **3.21.0**. When you upgrade an existing deployment:

- **Back up etcd first.** Newly encrypted plugin fields use the `$ENC$v1$` format, and an older APISIX cannot read them after a rollback.
- **`cas-auth`** requires `cookie.secret` (minimum 32 characters). Existing routes without it stop loading.
- **`wolf-rbac`**: `header_prefix` moved from the Consumer to the Route / Service.
- **Stricter defaults** can turn requests that pass today into 401/403: `jwt-auth` claim and algorithm checks, `hmac-auth` signs `date`, TLS verification on by default for `openid-connect`, `oas-validator`, `sls-logger` and `https` upstreams with `tls.verify`, and `authz-keycloak` requires every requested permission.
- The gateway rejects HTTP header lines without a colon (400 from clients, 502 from upstreams).

See [pull request #1](https://github.com/fuseone-io/fuseone-api-gateway/pull/1) and the [APISIX changelog](https://github.com/apache/apisix/blob/master/CHANGELOG.md) for details.

---

## Custom Plugins

FuseOne extends APISIX with the following custom Lua plugins:

| Plugin | Phase | Description |
|---|---|---|
| `http-callout` | access | External HTTP callout during request processing |
| `data-masking` | body_filter | Redact PII / sensitive fields from responses |
| `threat-protection` | access | WAF-style payload inspection |
| `api-composition` | access | Fan-out multiple upstream calls and merge responses |
| `fuseone-timing` | all phases | Per-phase timing collection for trace waterfall |
| `opentelemetry` | rewrite / log | Upstream APISIX 3.21 plugin plus FuseOne phase and per-plugin timing attributes |
| `graphql-*` | access | GraphQL guards, see [GraphQL Gateway](#graphql-gateway) |

Custom plugins are baked into `devopsfuseone/apisix` — no ConfigMap mounts required.

---

## GraphQL Gateway

FuseOne ships four dedicated GraphQL guard plugins, applied at the route or global level:

| Plugin | Description |
|---|---|
| `graphql-depth-limit` | Reject queries that exceed a configured nesting depth — prevents exponential query attacks |
| `graphql-complexity` | Assign cost weights to fields and block queries above a complexity budget |
| `graphql-allowlist` | Whitelist specific operation hashes; block any query not on the list (persisted queries) |
| `graphql-introspection-guard` | Disable or restrict `__schema` / `__type` introspection in production |

In addition, `degraphql` allows exposing a GraphQL API as REST endpoints — clients send plain HTTP requests and the gateway translates them to GraphQL queries upstream.

---

## Event Gateway

FuseOne bridges event streaming platforms with HTTP APIs, enabling any client to produce and consume events without native Kafka or NATS libraries.

### Supported Backends

| Backend | Auth Methods | Delivery |
|---|---|---|
| **Apache Kafka** | PLAINTEXT, SASL_SSL (SCRAM-SHA-256/512) | Persistent (log-based) |
| **NATS Core** | Plain, TLS, NKey | Fire-and-forget (at-most-once) |
| **NATS JetStream** | Plain, TLS, NKey | Persistent (at-least-once) |

### Event APIs

Each Event API maps a topic or subject to one or more HTTP protocols:

| Protocol | Description |
|---|---|
| **REST Produce** | `POST /events/{api}/produce` — publish messages |
| **REST Consume** | `GET /events/{api}/consume` — poll messages |
| **SSE** | `GET /events/{api}/sse` — real-time streaming via Server-Sent Events |
| **WebSocket** | `WS /events/{api}/ws` — bidirectional messaging |
| **Webhook** | Push events to external URLs with retries and delivery tracking |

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

Prometheus metrics are exposed by APISIX at `:9091/apisix/prometheus/metrics`. Configure your Prometheus scrape config to collect them.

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
| `build-images.yml` | push to `main`, tags, PRs | Build & push 5 Docker images + Helm lint |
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
