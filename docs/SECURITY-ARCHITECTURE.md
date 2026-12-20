# Secure Deployment Model

This guide describes a reference production setup for FuseOne API Gateway. It splits the platform into network zones, so that API traffic and the developer portal are public, the admin console can only be reached by the platform team, and the gateway's control plane is not exposed to anyone.

<p align="center">
  <img src="assets/security-zones.svg" alt="FuseOne secure deployment model: public, restricted and private zones" width="100%" />
</p>

> The default configuration in this repository (`docker-compose.yml`, `apisix-config.yaml`, `.env.example`) is for local development. Every item in the [hardening checklist](#hardening-checklist) applies before you expose a deployment to any network.

---

## Zones

| Zone | Who can reach it | Components |
|---|---|---|
| **Public** | Internet, through the edge (WAF, TLS termination, DDoS protection) | API Gateway data plane, Developer Portal, the portal routes of the Backend |
| **Restricted** | Platform team only, through VPN or zero-trust access, with SSO and MFA | Admin Console, the admin API of the Backend |
| **Private** | Other components only. No ingress | Gateway Admin API, Control API, metrics, etcd, PostgreSQL, Event Gateway, brokers, observability backends, upstream services |

The rule of thumb: **only the gateway's proxy port and the portal are on the internet**. Everything that can change configuration stays in the restricted or private zone.

---

## Exposure matrix

| Component | Port / path | Zone | Reachable from |
|---|---|---|---|
| API Gateway proxy | `:9080`, `:9443` | Public | Edge load balancer |
| Developer Portal | `:3001` (container `:3000`) | Public | Edge load balancer |
| Backend, portal routes | `/api/portal/*`, `/api/auth/login`, `/api/auth/refresh`, `/api/auth/logout`, `/api/auth/oauth/*` | Public | Portal host only |
| Admin Console | `:3000` | Restricted | VPN / ZTNA |
| Backend, admin API | `/api/*` | Restricted | Console host only |
| Backend, internal endpoints | `/internal/*`, `/v1/traces` | Private | Gateway nodes only. **These endpoints have no authentication** |
| Backend, probes | `/health/live`, `/health/ready` | Private | Kubelet / orchestrator |
| Gateway Admin API | `:9180` | Private | Backend only |
| Gateway Control API | `:9090` | Private | Backend only (upstream health) |
| Gateway metrics | `:9091` | Private | Prometheus only |
| etcd | `:2379` | Private | Gateway nodes only (the backend does not use etcd) |
| PostgreSQL | `:5432` | Private | Backend, Event Gateway, migrations job |
| Event Gateway | `:8090` | Private | Gateway (Event APIs are published as gateway routes), Backend (metrics) |
| Kafka / NATS | broker ports | Private | Event Gateway |
| ClickHouse / Elasticsearch / Prometheus | service ports | Private | Backend |

---

## Separating the Developer Portal from the Admin Console

The Developer Portal and the Admin Console are served by **the same Backend**, with the same JWT signing secret. Users who register through the portal get the `developer` role (`portal:read`, `portal:subscribe`), and RBAC denies them every admin endpoint. Splitting the hosts adds a second layer on top of RBAC: even with a valid developer token, admin endpoints cannot be reached from the internet.

Publish the Backend under two hosts, each with its own allowlist of paths:

| Host | Zone | Routes to the Backend |
|---|---|---|
| `developers.example.com` | Public | `/api/portal/*`, `/api/auth/login`, `/api/auth/refresh`, `/api/auth/logout`, `/api/auth/oauth/*` |
| `console.internal.example.com` | Restricted (internal load balancer, VPN or ZTNA) | `/api/*` |

Example with two Kubernetes `Ingress` objects. Use an internal ingress class or load balancer for the console, so that it never gets a public IP:

```yaml
# Public: developer portal + portal routes only
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: fuseone-portal
spec:
  ingressClassName: public
  tls:
    - hosts: [developers.example.com]
      secretName: portal-tls
  rules:
    - host: developers.example.com
      http:
        paths:
          - { path: /api/portal/, pathType: Prefix, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /api/auth/login, pathType: Exact, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /api/auth/refresh, pathType: Exact, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /api/auth/logout, pathType: Exact, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /api/auth/oauth/, pathType: Prefix, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /, pathType: Prefix, backend: { service: { name: fuseone-developer-portal, port: { name: http } } } }
---
# Restricted: admin console + admin API, internal load balancer only
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: fuseone-console
spec:
  ingressClassName: internal
  tls:
    - hosts: [console.internal.example.com]
      secretName: console-tls
  rules:
    - host: console.internal.example.com
      http:
        paths:
          - { path: /api/, pathType: Prefix, backend: { service: { name: fuseone-backend, port: { name: http } } } }
          - { path: /, pathType: Prefix, backend: { service: { name: fuseone-frontend, port: { name: http } } } }
```

With this layout the portal and the console call the Backend on their own host:

- Build the portal image with `--build-arg NEXT_PUBLIC_API_URL=https://developers.example.com` and the console image with `--build-arg NEXT_PUBLIC_API_URL=https://console.internal.example.com`. `NEXT_PUBLIC_*` values are compiled into the browser bundle at build time.
- Set `SERVER_CORS_ORIGINS` to exactly those two origins.
- Neither ingress routes `/internal/*`, `/v1/traces` or `/health/*`: they stay reachable only inside the cluster.

---

## Network policies

Allow only the flows in the [exposure matrix](#exposure-matrix) and deny everything else. In Kubernetes, start from a default-deny `NetworkPolicy` per namespace and add:

- **Gateway pods** → upstream services, Event Gateway, etcd, Backend (`/internal/*`, `/v1/traces`), OTLP collector.
- **Backend pods** → Gateway Admin API `:9180` and Control API `:9090`, PostgreSQL, Event Gateway `:8090`, ClickHouse / Elasticsearch / Prometheus, OAuth providers and secret managers.
- **Event Gateway pods** → PostgreSQL, Kafka / NATS.
- **Prometheus** → Gateway metrics `:9091`.
- **etcd** ← Gateway pods only.

---

## Hardening checklist

### Gateway (APISIX)

- [ ] Replace the Admin API key (`deployment.admin.admin_key`) with a random value of at least 32 characters, and give every key an explicit `role` (required since APISIX 3.21).
- [ ] Restrict `deployment.admin.allow_admin` to the Backend's network (the default `0.0.0.0/0` is for local development).
- [ ] Bind the Admin API, Control API (`apisix.control.ip`) and Prometheus exporter (`plugin_attr.prometheus.export_addr`) to internal interfaces only.
- [ ] Set `enable_admin_cors: false`: browsers never call the Admin API directly; the Backend does.
- [ ] Set your own `apisix.data_encryption.keyring`, so that secrets stored in plugin configuration are not encrypted with the public default key. Back up etcd before changing it.
- [ ] Terminate TLS with modern ciphers only; enable mTLS to upstreams where possible (`upstream.tls.verify` is enforced since 3.19).
- [ ] Enable etcd authentication and TLS, and allow connections from gateway nodes only.

### Backend and consoles

- [ ] Generate `JWT_SECRET` with `openssl rand -hex 32`, and store it in a secret manager or Kubernetes `Secret`.
- [ ] Change the seeded `admin` / `changeme` password on first login, and enable TOTP MFA for every admin account.
- [ ] Prefer SSO (OAuth providers) for the console, and keep local accounts for break-glass access only.
- [ ] Rate-limit `/api/auth/login` and `/api/portal/register` at the edge: the Backend does not throttle login attempts itself.
- [ ] Set `DEBUG_ENABLED=false` in production. Debug capture stores request and response data.
- [ ] Reference credentials through secret managers instead of storing them inline in plugin configuration.
- [ ] Review the audit log regularly, and ship it to your SIEM.

### Data stores

- [ ] Use a dedicated, least-privilege PostgreSQL user, `DB_SSLMODE=require` (or `verify-full`), and encrypted backups.
- [ ] Replace the default `gateway` and `fuseone` database passwords.
- [ ] Keep Kafka, NATS, ClickHouse and Elasticsearch on private networks with authentication enabled (SASL / NKey / TLS).

---

## Known gaps

These items are not yet covered by the Helm chart (`charts/fuseone`) and have to be handled by your platform configuration until they are:

- The Backend ingress publishes the whole Backend (`/`) on a single host, including the unauthenticated `/internal/*` and `/v1/traces` endpoints. Use the two ingresses above instead of `backend.ingress`.
- The Developer Portal has no templates in the chart yet.
- The published `frontend` and `developer-portal` images are built with the default `NEXT_PUBLIC_API_URL` (`http://localhost:8080`). Build your own images with the public URLs of your hosts.
- The vendored APISIX chart is based on upstream chart 2.13. Upstream chart 3.x generates Admin API keys and adds an etcd `NetworkPolicy`.
