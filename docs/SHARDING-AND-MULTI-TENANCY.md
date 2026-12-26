# Sharding Tags & Multi-Tenancy Study

> Study inspired by Gravitee's sharding tags and tenant concepts.
> Goal: evaluate if/how FuseOne should support regional deployments and multi-tenant isolation
> managed from a single control plane.

---

## 1. What Gravitee Does

Gravitee has two complementary concepts for distributed gateway management:

### Sharding Tags — Control which APIs are deployed where

- Each **gateway instance** is configured with tags: `tags: europe,internal`
- Each **API** is marked with tags in the management console
- During sync, gateways **only load APIs whose tags match**
- Supports exclusion with `!` prefix: `tags: europe,!premium`

**Evaluation logic:**
1. No tags configured → gateway deploys everything
2. Only exclusions (`!internal`) → deploys all except excluded
3. Only inclusions (`europe`) → deploys only matching
4. Mixed (`europe,!premium`) → must match inclusion AND not match exclusion

### Tenants — Control which backend is used per gateway

- Each gateway gets one tenant: `tenant: europe`
- Each API endpoint can be associated with a tenant
- Gateway with `tenant: europe` routes to `api-eu.example.com`
- Same API, different backends per region

| Aspect | Sharding Tags | Tenants |
|--------|--------------|---------|
| Scope | Which APIs a gateway loads | Which backend to route to |
| Granularity | API-level | Endpoint-level |
| Cardinality | Multiple per gateway | One per gateway |
| Primary use | Deployment topology | Backend routing |

---

## 2. What FuseOne Already Has

**FuseOne's Environment system already provides multi-cluster management.** Here's what exists today:

### Backend Infrastructure

| Component | File | What It Does |
|-----------|------|-------------|
| **Environment model** | `internal/model/environment.go` | name, slug, description, color, sort order, default flag, metrics_url and engine (always `fuseone-gw`) per environment |
| **Environment repo** | `internal/repository/environment_repo.go` | CRUD + SetDefault in PostgreSQL |
| **Gateway config store** | `internal/repository/gateway_config_repo.go` | Each environment's gateway resources (routes, services, upstreams, consumers, certificates...) in PostgreSQL, with revisions |
| **Client registry** | `internal/service/apisix_client_registry.go` | Lazy-creates and caches a client per environment over the gateway config store. GetClient(ctx, envID) returns the right one (the type keeps its older name) |
| **Control plane** | `cmd/control-plane/`, `internal/controlplane/` | Streams each environment's configuration to its fuseone-gw data planes over gRPC with mutual TLS. A data plane's certificate names its environment |
| **EnvironmentContext middleware** | `internal/middleware/environment.go` | Extracts `X-Environment-ID` header, places envID in Gin context |
| **Promotion service** | `internal/service/promotion_service.go` | Promote API definitions between environments with snapshot, diff, and approval workflow |
| **API deployment tracking** | `internal/repository/api_deployment_repo.go` | Tracks which APIs are deployed to which environment |
| **Environment handler** | `internal/handler/environment.go` | Full CRUD, TestConnection (checks that the environment exists) and GatewayHealth (reads the environment's `metrics_url` list) |

### Frontend

| Component | What It Does |
|-----------|-------------|
| Settings > Environments page | Full CRUD for environments with color coding |
| Connection test button | Checks that the environment exists in PostgreSQL. Check data plane status separately |
| Data planes page | Each environment's data planes: certificate, last contact, revision applied, revocation |
| Default environment selector | Sets which environment is used by default |
| Environment store (Zustand) | Client-side state for environment switching |

### Current Architecture

```
┌──────────────────────────────────────────────┐
│            FuseOne Go Backend                 │
│         (Centralized Control Plane)           │
│                                               │
│  X-Environment-ID → client registry           │
│          │                                    │
│  ┌───────▼─────────────────────────────────┐  │
│  │  PostgreSQL: gateway config store       │  │
│  │  (per environment, with revisions)      │  │
│  └───────┬─────────────────────────────────┘  │
│          │                                    │
│  ┌───────▼─────────────────────────────────┐  │
│  │  Control plane (gRPC, mTLS, :9443)      │  │
│  └──────────┬──────────────┬───────────────┘  │
└─────────────┼──────────────┼──────────────────┘
              │ staging      │ production
              │ certificate  │ certificate
      ┌───────▼──────┐ ┌─────▼─────────┐
      │ fuseone-gw   │ │ fuseone-gw    │
      │ Staging DPs  │ │ Production DPs│
      └──────────────┘ └───────────────┘
```

**This is already a centralized CP + distributed DP pattern** — the same architecture Kong, Tyk, and Azure APIM use. The data planes dial the control plane, receive their environment's configuration as a stream of revisions, and report back what they applied and the health of their upstreams. During a disconnect, a running data plane continues serving its last applied configuration. A restart needs a reachable control plane or a valid local cache at `FUSEONE_GW_CONTROL_PLANE_CACHE`. The Helm chart uses an `emptyDir` for this cache. It survives container restarts within the same Pod but disappears when Kubernetes replaces the Pod.

---

## 3. What Gravitee Has That We Don't (Yet)

### 3.1 Sharding Tags — Selective API Deployment

**What it means:** Today, when an API is deployed to an environment, the admin explicitly chooses the target environment. There is no concept of "this API should automatically be on all Europe gateways."

**When this matters:**
- Managing 10+ environments where manually deploying to each is tedious
- Auto-deployment rules (e.g., "all APIs tagged `public` go to all DMZ gateways")
- Excluding specific APIs from specific clusters

**Possible implementation:**
```
Environment table: add `tags text[]` column (e.g., ['europe', 'dmz'])
API definition: add `sharding_tags text[]` to definition metadata
Deploy logic: auto-deploy to environments whose tags match
```

### 3.2 Tenants — Per-Gateway Backend Routing

**What it means:** A single API definition deployed to multiple regions, but each region routes to its own backend. The editable API definition is shared. Each environment has its own gateway resources and deployment record.

**Review and execution.** The promotion captures the source deployment for review, falling back to the current definition if the source has no snapshot. Execution deploys that snapshot (`DeploySnapshot`), not the definition as it is now. Edits made after the approval stay in the editable definition, still to be deployed, and only the target's deployment record holds the snapshot. Verify the target upstream before execution: the snapshot carries the source's endpoints.

**Gap:** Promotion does not select a region-specific upstream. Gravitee's tenant model automates this — the API definition includes multiple endpoints tagged by tenant, and the gateway picks the right one automatically.

### 3.3 Gateway-Side Tag Filtering

**What it means:** In Gravitee, the gateway itself filters which APIs it loads based on its tags. In fuseone-gw, every data plane of an environment loads that environment's whole configuration.

**Current approach:** The control plane streams to each data plane only the environment its certificate was issued for (`control-plane dp issue --env <slug>`), so this filtering happens naturally, and a data plane cannot ask for another environment's configuration. This is actually cleaner than Gravitee's approach.

---

## 4. Industry Comparison

| Feature | Kong | Tyk | Azure APIM | Gravitee | **FuseOne** |
|---------|------|-----|------------|----------|-------------|
| CP/DP split | Hybrid Mode | MDCB | Native (Premium) | Native | **Environments + Registry** |
| Multi-cluster | DP per region | Worker DCs | Multi-region auto | Sharding tags | **Environment per cluster** |
| Config sync | WebSocket/wRPC | RPC via MDCB | Automatic | Event/poll | **gRPC stream from the control plane (mTLS)** |
| Promotion workflow | N/A | N/A | N/A | Basic | **Snapshot + diff + approval** |
| DP independence | Cached config | Local Redis | Cached | Cached | **Cached config (last revision kept on the data plane)** |
| Multi-tenancy | Workspaces | Organizations | Workspaces | Tenants | **Environments (≈ workspaces)** |
| Connection test | N/A | N/A | N/A | N/A | **Built-in per environment** |

**Key insight:** FuseOne's promotion workflow (with diff and approval) is more advanced than what most competitors offer for cross-environment management.

---

## 5. Evolution Roadmap

### Stage 1: Current State (Done)
- [x] Environment CRUD, each environment's gateway configuration in PostgreSQL
- [x] Client registry with lazy caching
- [x] Control plane streaming each environment's configuration to its data planes (gRPC, mTLS, per-environment certificates, revocation)
- [x] X-Environment-ID middleware for request routing
- [x] API promotion between environments (snapshot + diff + approval)
- [x] Environment lookup and separate data plane status per environment
- [x] Frontend for environment management
- [x] Gateway health monitoring (requests, server errors, control plane revision, reload errors, stream connections, log store backlog) from fuseone-gw's metrics
- [x] Upstream health reported by each data plane through the control plane

### Stage 1.5: Enhanced Gateway Observability (Future — low effort, high value)

Deeper runtime visibility without requiring external monitoring stacks:

- [ ] Docker API integration for container-level CPU/memory when runtime=docker
- [ ] Kubernetes Metrics API integration for pod-level CPU/memory when runtime=k8s
- [ ] Add `runtime_type` field to environments (docker/kubernetes/bare-metal) to auto-select metrics source
- [ ] Auto-refresh health on interval (polling every 30s) in connection page
- [ ] Health history sparklines (store snapshots in PostgreSQL, show trends)
- [ ] Alerting thresholds: notify when a data plane falls behind the control plane's revision, stops reporting, or connections spike

**Context:** fuseone-gw's own metric families (`fuseone_gw_*`) carry no CPU or memory figures, unlike Java-based gateways (Gravitee) where the JVM provides them. We can add them to the gateway's `/metrics`, or leverage container runtime APIs depending on the deployment mode.

### Stage 2: Sharding Tags (Future — when managing 5+ environments)

Add tag-based auto-deployment rules to reduce manual work:

- [ ] Add `tags text[]` column to `environments` table
- [ ] Add `sharding_tags text[]` to API definitions metadata
- [ ] Tag management UI (global tag registry in Settings)
- [ ] Auto-deploy: when an API is saved, deploy to all environments with matching tags
- [ ] Exclusion syntax (`!tag`) for tag matching logic
- [ ] Bulk operations: deploy/undeploy an API across all tagged environments

### Stage 3: Regional Backend Routing (Future — for multi-region)

Tenant-like per-region upstream selection:

- [ ] Add `region` or `tenant` identifier to environments
- [ ] API upstream profiles: define different upstreams per region in a single API definition
- [ ] On promotion/deploy, auto-select the upstream matching the target environment's region
- [ ] Health-aware routing: if region-A backend is down, optionally failover to region-B

### Stage 4: Config Sync to Remote Data Planes (Done)

Data planes initiate the control connection. Health checks and metrics collection separately require the backend to reach the data planes' metrics endpoints.

- [x] Each data plane streams its environment's configuration from the control plane (`FUSEONE_GW_CONTROL_PLANE`)
- [x] Reports the revision it applied, its apply errors and its upstream health back to the control plane
- [x] Can use a valid local cache at startup if configured and still available
- [x] Gateway-only installs of the Helm chart (`values-gateway-only.yaml`) for data planes fed by a control plane installed elsewhere

### Stage 5: Kubernetes-Native Host Management (Future — for K8s deployments)

Automate external traffic routing when running on Kubernetes:

- [ ] Detect K8s runtime (in-cluster service account or kubeconfig)
- [ ] When a new host is added to an API, optionally create/update Kubernetes resources to route external traffic to the gateway
- [ ] Support both Ingress and Gateway API (K8s sig-network) resource types
- [ ] Integrate with cert-manager for automatic TLS certificate provisioning per host
- [ ] UI toggle per environment: "Auto-manage Ingress" on/off
- [ ] Show Ingress/Gateway status in the API detail page (pending, synced, error)

**Deployment patterns and when this matters:**

| Gateway Deployment | New Host Behavior | Ingress Needed? |
|-------------------|-------------------|-----------------|
| Gateway behind **LoadBalancer Service** + wildcard DNS (`*.api.company.com`) | Any subdomain already routes to the gateway | No |
| Gateway behind **another Ingress Controller** (nginx-ingress, traefik) | External traffic doesn't reach the gateway for the new host | **Yes** |
| Custom domains outside wildcard (e.g., `api.otherdomain.com`) | DNS + TLS certificate needed | **Yes** |

**Recommended default approach:** Wildcard DNS (`*.gateway.company.com`) pointing to the gateway's LoadBalancer Service. This covers most cases with zero config for new hosts. The Ingress auto-creation is needed only for custom domains outside the wildcard.

**TLS automation flow:**
```
User adds host "api.cliente.com" to API
  → FuseOne creates the route; the control plane streams it to the data planes (already works today)
  → FuseOne creates Ingress resource with cert-manager annotation
  → cert-manager provisions Let's Encrypt certificate
  → Ingress Controller routes external traffic to the gateway Service
  → fuseone-gw handles the request per its route config
```

### Stage 6: Workspace Isolation (Future — for platform/SaaS use)

Multi-tenant isolation within the control plane:

- [ ] Workspace entity (groups of users + environments + APIs)
- [ ] RBAC scoped to workspaces
- [ ] Per-workspace API quotas and rate limits
- [ ] Isolated views: each team sees only their workspace's resources
- [ ] Cross-workspace API sharing (publish to marketplace)

---

## 6. Technical Considerations

### Configuration Store and Multi-Region

The configuration has a single home, PostgreSQL, next to the console and the control plane:
- Data planes need no consensus store: they only follow a stream, so cross-region latency delays a change but never blocks the data path
- A data plane that loses the control plane keeps serving the last revision it received
- For remote regions, run the data planes there with a gateway-only install and point them at the control plane's address

### Data Sovereignty

When going multi-region, logging/tracing must be region-aware:
- Request traces must stay in-region (GDPR, LGPD)
- Our analytics factory pattern (`analytics_factory.go`) and trace collector already support pluggable backends
- Future: configure different analytics backends per environment

---

## 7. When to Invest

| Signal | Threshold | Action |
|--------|-----------|--------|
| Number of environments | > 5 | Add sharding tags (Stage 2) |
| Geographic distribution | 2+ continents | Add regional routing (Stage 3) |
| Network isolation | Data planes cannot reach the control plane | Expose the control plane on a LoadBalancer reachable from them (Stage 4 is done) |
| Running on Kubernetes | Custom domains outside wildcard | K8s host management (Stage 5) |
| Multiple teams | > 3 teams sharing gateway | Add workspaces (Stage 6) |
| Regulatory requirements | GDPR/LGPD compliance | Region-aware logging + Stage 3 |

**Bottom line:** The foundation is solid. Environments + the control plane + Promotions already give us multi-cluster capabilities that most competitors charge enterprise prices for. The sharding/tenant features are natural extensions to add when scale demands it.
