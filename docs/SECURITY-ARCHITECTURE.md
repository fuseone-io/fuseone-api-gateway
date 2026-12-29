# Secure Deployment Model

This guide describes a reference production setup for FuseOne API Gateway. It splits the platform into network zones, so that API traffic and the developer portal are public, the admin console can only be reached by the platform team, and the gateway's control plane is reachable only by its data planes, over mutual TLS.

<p align="center">
  <img src="assets/security-zones.svg" alt="FuseOne secure deployment model: public, restricted and private zones" width="100%" />
</p>

> The default configuration in this repository (`docker-compose.yml`, `.env.example`) is for local development. Every item in the [hardening checklist](#hardening-checklist) applies before you expose a deployment to any network.

---

## Zones

| Zone | Who can reach it | Components |
|---|---|---|
| **Public** | Internet, through the edge (WAF, TLS termination, DDoS protection) | API Gateway data plane, Developer Portal, the portal routes of the Backend |
| **Restricted** | Platform team only, through VPN or zero-trust access, with SSO and MFA | Admin Console, the admin API of the Backend |
| **Private** | Other components only. No ingress | Control plane, gateway metrics, log store, PostgreSQL, Event Gateway, brokers, observability backends, upstream services |

The rule of thumb: **only the gateway's proxy port and the portal are on the internet**. Everything that can change configuration stays in the restricted or private zone.

---

## Exposure matrix

| Component | Port / path | Zone | Reachable from |
|---|---|---|---|
| API Gateway proxy (fuseone-gw) | `:9080` (HTTP), `:9443` (HTTPS, when `FUSEONE_GW_LISTEN_TLS` / `gateway.tls.enabled` is set), plus any stream ports you configure. The chart's Service exposes `80` / `443` | Public | Edge load balancer |
| Developer Portal | `:3001` (container `:3000`) | Public | Edge load balancer |
| Backend, portal routes | `/api/portal/*`, `/api/auth/login`, `/api/auth/refresh`, `/api/auth/logout`, `/api/auth/oauth/*` | Public | Portal host only |
| Admin Console | `:3000` | Restricted | VPN / ZTNA |
| Backend, admin API | `/api/*` | Restricted | Console host only |
| Backend, internal endpoints | `/internal/*`, `/v1/traces` | Private | Gateway nodes only. **These endpoints have no authentication** |
| Backend, probes | `/health/live`, `/health/ready` | Private | Kubelet / orchestrator |
| Control plane (gRPC) | `:9443` (`CONTROL_PLANE_LISTEN`) | Private | Data planes only. TLS 1.3 with a client certificate issued by the control plane's CA |
| Gateway metrics | `:9091` (`FUSEONE_GW_METRICS_LISTEN`, `127.0.0.1` unless set) | Private | Prometheus and the Backend's metrics scraper |
| Log store | `:9095` | Private | Gateway nodes (ingest token), Backend (query token) |
| PostgreSQL | `:5432` | Private | Backend, control plane, Event Gateway and authorized database administration or certificate provisioning tools |
| Event Gateway | `:8090` | Private | Gateway (Event APIs are published as gateway routes), Backend (consumer groups, reload) |
| Event Gateway metrics | `:9464` (`METRICS_PORT`, `0` turns it off) | Private | Prometheus. No authentication |
| Kafka / NATS | broker ports | Private | Event Gateway |
| ClickHouse / Elasticsearch / Prometheus | service ports | Private | Backend |

The data planes open no port to the control plane: they dial it, receive their environment's configuration as a stream of revisions, and report their status and upstream health on the same connection. They hold no database credentials. The Backend applies migrations on startup and writes the gateway configuration to PostgreSQL. The control plane reads it and records data plane status. The Helm migration Job is off by default. The `control-plane dp issue` command requires database access to register a certificate. Keep issuance credentials and the CA signing key away from the data planes.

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

- **Pods that resolve names** → cluster DNS on the ports and protocols configured for the cluster.
- **Gateway pods** → control plane `:9443`, upstream services, Event Gateway, Backend (`/internal/*`, `/v1/traces`), log store `:9095`, OTLP collector.
- **Control plane pods** → PostgreSQL, and the GeoIP download source (`controlPlane.geoipDownloadURL`, MaxMind by default) when GeoIP is used.
- **Backend pods** → PostgreSQL, Gateway metrics `:9091`, log store `:9095`, Event Gateway `:8090`, ClickHouse / Elasticsearch / Prometheus, OAuth providers and secret managers.
- **Event Gateway pods** → PostgreSQL, Kafka / NATS, OTLP collector.
- **Prometheus** → Gateway metrics `:9091`, Event Gateway metrics `:9464`.
- **Control plane** ← Gateway pods only.

---

## Hardening checklist

### Control plane and gateway (fuseone-gw)

- [ ] Create the control plane's CA with `control-plane ca init` outside the cluster, and keep `ca.key` offline. Only `ca.crt`, `server.crt` and `server.key` go into the cluster's Secret.
- [ ] Issue the server certificate (`control-plane server-cert --hosts ...`) for exactly the names and addresses the data planes dial.
- [ ] Issue one data plane certificate per environment, or per group of nodes you want to tell apart, with `control-plane dp issue --env <slug> --name <name>`. The certificate decides which environment's configuration a data plane receives. Revoke it with `control-plane dp revoke` when a node is retired or its key leaks; its streams end.
- [ ] Set `GATEWAY_CONFIG_KEY` (32 bytes) to a random value, give the Backend and the control plane the same one, and keep it in a secret manager. It seals certificate keys and secret credentials in PostgreSQL. Back it up with the database: without it they cannot be opened.
- [ ] Keep the gateway metrics listener (`:9091`) off the public Service. The chart binds it to `0.0.0.0` for Prometheus. With a `LoadBalancer` or `NodePort` gateway Service, it puts metrics on a separate `ClusterIP` Service.
- [ ] Set `FUSEONE_GW_TRUSTED_ADDRESSES` to the edge load balancer's addresses only, before you use `FUSEONE_GW_REAL_IP_HEADER`. By default no forwarded header is trusted.
- [ ] Keep upstream certificate verification on (`tls.verify` defaults to `true`), and use mTLS to upstreams where possible.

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
- The chart ships no `NetworkPolicy`. Write the [network policies](#network-policies) above yourself.
- The control plane and fuseone-gw images are not published yet: build them from the backend Dockerfile's `control-plane` target and `gateway/Dockerfile`.
