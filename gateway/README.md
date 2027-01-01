# fuseone-gw

Data plane of the FuseOne API Gateway, built on [Pingora](https://github.com/cloudflare/pingora).
It reads APISIX-compatible configuration (routes, services, upstreams, consumers,
consumer groups, plugin configs, global rules, plugin metadata, plus its own platform flows) from the FuseOne
control plane. A JSON file and the APISIX Admin API remain as sources for tests, the conformance bench
(`bench/`) and migrating off APISIX.

> [!IMPORTANT]
> fuseone-gw is the platform's gateway (`make infra-gw`, fed by the control plane, see the
> [main README](../README.md#fuseone-gw)). Its operations side is not production-hardened yet,
> and its image and Helm chart are not published.

Status: waves 1 (APISIX's plugins) and 2 (FuseOne's own) of the plugin work done;
the control plane works, end to end.

```bash
fuseone-gw --control-plane cp.example.com:9443 \
  --control-plane-ca ca.crt --control-plane-cert edge-1.crt --control-plane-key edge-1.key \
  --control-plane-cache /var/lib/fuseone-gw/config.json
fuseone-gw --admin-url http://apisix:9180 --admin-key "$KEY"   # or --config snapshot.json
fuseone-gw ... --listen-tls 0.0.0.0:9443 --tls-cert-dir /etc/fuseone/certs
```

`--help` lists every option; each has a `FUSEONE_GW_*` environment variable.

## Control plane

The configuration lives in Postgres, next to the console's data. The backend's
`control-plane` binary streams it to the data planes over gRPC
([contract](proto/fuseone/controlplane/v1/config.proto)): no etcd, and data planes open
no port to it and hold no database credentials.

```
console ──► gateway-api ──► APISIX Admin API (environments on apisix)
                 │ write-through, or the only write (environments on fuseone-gw)
                 ▼
             Postgres ──NOTIFY──► control-plane ══gRPC, mTLS══► fuseone-gw × N
```

- **Store.** The console writes each environment's configuration to Postgres alone; no
  APISIX is needed (an install with environments still on APISIX moves them first, see
  *Moving off APISIX* in the root README). The gateway-api answers the console's
  Admin API requests itself, as APISIX does: ids for new
  resources, `create_time`/`update_time`, PATCH as a merge, references that must exist
  (`upstream_id`, `service_id`, `plugin_config_id`, `group_id`) and resources that cannot be
  deleted while used, certificate keys sealed and never read back. Plugins only fuseone-gw
  has (`script`, `client-cert`, `hmac-signature`, `client-ip-allowlist`,
  `geoip-restriction`, `oidc-jwt`...) are saved there. Plugin settings are checked by the
  data planes as they build each revision, and reported (see *Changes*).

- **Identity.** Each data plane has its own client certificate from the control plane's CA
  (`control-plane dp issue --env prod --name edge-1`). The certificate's serial says
  which environment it gets; `control-plane dp revoke` ends its stream at once. The
  console's **Data Planes** page lists them (connected or not, revision, version,
  certificate expiry) and revokes them; issuing stays on the CLI, since it needs the CA
  key. A live stream is recorded every minute, so "connected" is at most a few minutes old.
- **Upstream health.** Each data plane reports the health of the nodes it checks
  (`ReportHealth`): when a node's health changes, and every 30 s. The console's Upstream
  Health tab shows an environment's nodes in the shape of APISIX's Control API
  (`/v1/healthcheck`), combined over the data planes that reported in the last 90 s: a
  node they all agree on has that health, otherwise it is mostly healthy when at least half
  send it traffic, and each data plane's view is listed.
- **TLS.** 1.3 only, X25519MLKEM768 preferred, on both sides. fuseone-gw uses its own
  OpenSSL here too and trusts only the control plane's CA, not the system's.
- **Changes.** Each environment has a revision that grows with every change; a change
  reaches the data planes in milliseconds (Postgres `NOTIFY`), with a periodic resync behind it.
  A slow data plane gets only the latest revision. After each snapshot it tells the control
  plane what it serves (`Report`). A revision it cannot read at all is refused, and why,
  while it goes on serving the previous one. A revision it reads is served even when some
  of it cannot be built (an invalid plugin setting, a missing GeoIP database): those
  resources answer 503 or are left out, the others are served, and the report names each
  of them with why (the first 50), so one bad route does not hold back the others. The
  console shows the revision applied, not the one sent, and what of it is not built
  (Monitoring > Gateway, Data Planes); `fuseone_gw_control_plane_revision` says the
  revision in the metrics.
- **Outages.** Data planes keep serving their last revision while the control plane is
  away, and reconnect by themselves. With `--control-plane-cache`, a data plane restarted
  during an outage serves the cached revision (after `--control-plane-startup-timeout-secs`).
- **Certificates.** Certificates managed in the console reach the data planes with their
  keys. The APISIX Admin API never returns a private key, so the gateway-api records the
  key it was sent, sealed (AES-256-GCM) with `GATEWAY_CONFIG_KEY`. The control plane,
  given the same value, opens it just before streaming the snapshot over mTLS; Postgres
  and backups only ever hold sealed keys. Without the key, or if it cannot open one, the
  certificate is streamed without its key and data planes skip it (with a warning).
  The optional `--control-plane-cache` file keeps TLS private keys so the gateway
  can serve HTTPS after an offline restart. It is written with mode 0600.
  Restrict access to the directory and protect the volume and its backups.
  The gateway omits inline secret manager credentials (see Secrets).
  `--tls-cert-dir` still adds certificates of its own.

Setting it up, with the gateway-api's database:

```bash
control-plane ca init                            # pki/ca.crt, pki/ca.key (keep it offline)
control-plane server-cert --hosts cp.example.com
# Supply the same GATEWAY_CONFIG_KEY as the gateway-api to serve.
control-plane dp issue --env prod --name edge-1  # edge-1.crt, edge-1.key, ca.crt
control-plane serve                              # :9443
```

## Metrics

Prometheus metrics are served on `--metrics-listen` (default
`127.0.0.1:9091`, path `/metrics`). The HTTP families follow APISIX's
prometheus plugin, for every request (no plugin needed):

| Family | APISIX | Labels |
|---|---|---|
| `fuseone_gw_http_status_total` | `apisix_http_status` | `code`, `route`, `service`, `consumer`, `node` |
| `fuseone_gw_bandwidth_bytes_total` | `apisix_bandwidth` | `type` (`ingress`: the request as read; `egress`: the response as sent), `route`, `service`, `consumer`, `node` |
| `fuseone_gw_http_latency_seconds` | `apisix_http_latency` | `type` (`request`, `upstream`, `gateway`: APISIX's `apisix`), `route`, `service`, `consumer`, `node` |

Unlike APISIX, `route` and `service` are the objects' IDs (APISIX names
them by `name` when they have one), and latency is in seconds (APISIX's is
in milliseconds) with APISIX's default buckets, 1 ms to 60 s. `node` is the
upstream address the request went to. `consumer` is the authenticated
consumer; with many consumers, `--metrics-consumer-label false`
(`FUSEONE_GW_METRICS_CONSUMER_LABEL`) leaves it empty.

`fuseone_gw_requests_total` (`route`, `status`) and
`fuseone_gw_request_duration_seconds` (`route`) stay as before.

Plugins that read the whole response body (data-masking, response-rewrite
filters, script's `body` phase, xml-json) report it too:

| Family | Labels |
|---|---|
| `fuseone_gw_response_body_discarded_total` | `reason`: `too_large` (as received), `decoded_too_large`, `unsupported_encoding`, `undecodable` |
| `fuseone_gw_response_body_size_bytes` | `stage`: `received` (as buffered, at most the limit and a byte) and `decoded`; buckets 1 KiB to 64 MiB |
| `fuseone_gw_response_body_buffered_bytes` | none: response bytes held by the gateway now |

A discarded body is logged as a warning with its reason, never its content.

## Request paths

As APISIX (nginx with `merge_slashes on`), routes are matched on the
normalized path: `%XX` decoded, `.` and `..` segments resolved, repeated
slashes merged; matching is case-sensitive (`/HEALTH` is not `/health`). The
upstream gets the path as the client sent it, unless a dot segment was
resolved: then it gets the resolved path. A path that cannot be normalized
(bad `%` escape, `%00`, `..` above the root) is answered 400. So
`/public/../admin` is routed, authorized and proxied as `/admin`, never
through the `/public/*` route.

Route URIs are exact (`/health`), prefixes (`/api/*`) or patterns:
`*name` (or a `*` inside the URI) matches anything. With `--uri-params`
(APISIX's router `radixtree_uri_with_parameter`), `:name` matches one segment:
`/users/:id` matches `/users/7` but neither `/users/7/x` nor `/users/`.
Without it, `:` is a plain character, as with APISIX's default router.
Captures are the variables `uri_param_<name>`. Exact URIs win; then the
longest literal start, then priority. A route per operation, with methods,
proxies only what is mapped: anything else is a 404 that never reaches the
upstream.

## Client connections

Limits as nginx's defaults in APISIX, checked against it in `bench/` (raw
requests and slow clients):

| Limit | Default | Flag |
|---|---|---|
| Request headers sent within | 60s, from the connection or the request's first byte (`client_header_timeout`; a byte now and then does not keep a connection) | `--client-header-timeout-secs` |
| Idle kept-alive connection | 60s, HTTP/2 included (`keepalive_timeout`) | `--keepalive-timeout-secs` |
| Wait on SIGTERM before exiting | 300s, Pingora's default: no new connections from the start, requests under way finish meanwhile. Pingora waits the whole period, so set it under your orchestrator's kill timeout (Kubernetes: `terminationGracePeriodSeconds`, 30s by default), leaving 10s after it with `--log-store`: the records waiting are sent once the requests are over | `--shutdown-grace-secs` |
| Upstream connect, send and between two reads, when the upstream sets no `timeout` | 60s each, then 504 (`proxy_connect_timeout`, `proxy_send_timeout`, `proxy_read_timeout`); gRPC streams too | `--upstream-timeout-secs` |
| Requests per HTTP/1.1 connection | 1000 (`keepalive_requests`); HTTP/2 connections are limited by idle time only | `--keepalive-requests` |
| Request line, a header line, all headers | 8 KiB / 8 KiB / 32 KiB: 414 or 400 | |

A `Transfer-Encoding` other than `chunked` is answered 501 and the connection
closed, so no body is read two ways. With both `Transfer-Encoding` and
`Content-Length`, the body is read as chunked, `Content-Length` dropped and
the connection closed (RFC 9112); nginx answers 400. Requests nginx accepts
and fuseone-gw refuses (400): header names with characters outside the
token set (nginx drops those headers), the absolute form
(`GET http://host/path`), HTTP/0.9.

### The client's address behind proxies

Behind an ingress, a load balancer or a CDN, the connection comes from the last proxy.
With `--real-ip-header` the gateway takes the client from the header those proxies set,
as nginx's `set_real_ip_from` / `real_ip_header` or Envoy's trusted hops, but only on
connections from `--trusted-addresses`:

```sh
fuseone-gw --trusted-addresses 10.0.0.0/8 --real-ip-header X-Forwarded-For       # ingress
fuseone-gw --trusted-addresses 173.245.48.0/20,... --real-ip-header CF-Connecting-IP  # Cloudflare
```

(`FUSEONE_GW_TRUSTED_ADDRESSES`, `FUSEONE_GW_REAL_IP_HEADER`.) It is a setting of the
deployment, not of an API: the address is taken as the request comes in, before the route
is chosen, so routes' `remote_addrs` and `vars`, platform flows, the WAF (`REMOTE_ADDR`),
every plugin (`remote_addr`), the logs and the upstream's `X-Real-IP` see the client.

- `X-Forwarded-For`, all its headers in order, is read right to left: the first address
  that is not a trusted proxy is the client, so what a client writes on the left is not
  believed. An address that cannot be read ends the search (the request keeps the
  connection's address); when every address is trusted, the leftmost.
- Another header (`X-Real-IP`, `CF-Connecting-IP`, `True-Client-IP`...) is one address,
  sent once: sent twice, or not an address, the connection's address stays.
- The upstream's `X-Forwarded-For` is what was sent (every line, in order) and then the
  proxy the request came through; `$realip_remote_addr` is that proxy's address.
- The `real-ip` plugin still works (APISIX's) and runs later, in the rewrite phase: route
  matching, flows and the WAF do not see what it sets. Prefer the flags.
- Stream routes (TCP, UDP) keep the connection's address.

## Secrets

Plugin settings and certificates can name a secret instead of holding it, as in
APISIX: `$env://NAME` (`$env://NAME/field` for a field of a JSON value) or
`$secret://<manager>/<id>/<key>`, the manager's settings being the `secrets`
resource `<manager>/<id>`:

| Manager | Settings | Key |
|---|---|---|
| `vault` | `uri`, `prefix`, `token`, `namespace` | `<path>/<field>` of the KV engine under `prefix` |
| `aws` | `access_key_id`, `secret_access_key`, `session_token`, `region`, `endpoint_url` | `<secret>` or `<secret>/<field>` (Secrets Manager, SigV4) |
| `gcp` | `auth_config` (service account) or `auth_file`, `ssl_verify` | `<secret>` or `<secret>/<field>` (Secret Manager, latest version) |

fuseone-gw also resolves a reference after literal text, to the end of the value:
`"Authorization": "Bearer $secret://vault/1/openai/key"`. APISIX resolves whole values
only, so such a value reaches the provider as written there.

A manager's credentials can themselves be `$env://` references, so that
neither etcd nor Postgres holds them. With the control plane, Postgres keeps
the references and each data plane resolves them.

Set `GATEWAY_CONFIG_KEY` on the gateway-api and `control-plane serve`.
With this key, the gateway-api seals the Vault `token`, AWS
`secret_access_key` and `session_token`, and GCP `auth_config.private_key`
before writing them to Postgres. The API masks these values on reads. The
gateway-api also migrates existing plaintext credentials on startup. Without
the key, it warns and stores new credentials as received. Earlier backups may
still hold plaintext values.

The control plane opens the credentials before streaming a snapshot over
mTLS. If any credential cannot be opened, it reports the affected field
and omits that manager from the snapshot.

The data plane keeps inline credentials in memory. It omits them and fetched
values from the optional cache and records which managers must wait for a
live snapshot. Managers using only `$env://` references can still work offline.
The first offline start after an upgrade also migrates legacy caches. If
the file cannot be replaced, the data plane logs a warning and uses the
sanitized configuration in memory. Check the cache directory permissions
and replace the legacy file after restoring write access.

### Workload identity

With `"auth_method": "workload_identity"` (a fuseone-gw extension) a manager
carries no credentials at all: each data plane uses the identity of the
workload it runs as, and holds what it obtains in memory only, asking again
before it expires. Nothing is sealed, streamed or cached, so such a manager
also works from the cache while the control plane is away.

| Manager | Settings | Identity |
|---|---|---|
| `vault` | `uri`, `prefix`, `role`, `auth_mount` (`kubernetes`), `namespace` | Vault's Kubernetes auth method, with the pod's service account token (`/var/run/secrets/kubernetes.io/serviceaccount/token`, or `FUSEONE_GW_K8S_TOKEN_FILE` for a projected token with Vault's audience). A token Vault refuses is dropped and the next fetch logs in again. |
| `aws` | `region`, `role_arn`, `endpoint_url` | In order: IRSA (`AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN`, exchanged with STS), the ECS or EKS Pod Identity container credentials (`AWS_CONTAINER_CREDENTIALS_*`), the EC2 instance role (IMDSv2; `AWS_EC2_METADATA_DISABLED=true` turns it off). With `role_arn`, that role is then assumed. `AWS_ENDPOINT_URL_STS` and `AWS_EC2_METADATA_SERVICE_ENDPOINT` are honoured. |
| `gcp` | `project_id`, `service_account` (`default`), `ssl_verify` | The metadata server (`GCE_METADATA_HOST`): GKE workload identity or the VM's service account. Without `project_id`, the workload's project. |

The data planes, not the control plane, need the identity: on Kubernetes,
give the data plane's service account the role (IRSA annotation, GKE
workload identity binding, Vault Kubernetes role).

References are resolved when a configuration is composed, so plugins only see
values. Values are kept 300 seconds, a missing one 60 (APISIX's defaults). A
value whose refresh fails is kept until the manager answers again. A reference
that cannot be resolved is left as it is, as in APISIX. The exception is a
consumer's credential: that consumer loses it, so the reference itself never
authenticates anyone.

## TLS and post-quantum cryptography

- HTTPS listener (`--listen-tls`) with TLS 1.2/1.3 and HTTP/2 via ALPN.
- Certificates are chosen per handshake by SNI, with APISIX's rules: exact name, then
  `*.parent` (one label), then `*`. They come from `--tls-cert-dir` (`<name>.crt` +
  `<name>.key`, SNIs from the certificate's DNS names; works with cert-manager secrets
  and certbot), from `ssls` in a snapshot, or from the control plane (see above). Changes
  apply without a restart. The APISIX Admin API never returns private keys, so it cannot
  be the certificate source.
- Key exchange prefers the hybrid post-quantum group **X25519MLKEM768** (ML-KEM-768 +
  X25519, as Chrome, Firefox and Cloudflare use), downstream and to HTTPS upstreams.
  `--tls-groups` defaults to `X25519MLKEM768/X25519:P-256:P-384` (OpenSSL 3.5 tuples): a
  client that supports ML-KEM gets it even when it leads with a classical key share.
- `fuseone_gw_tls_handshakes_total{version,group}` shows the share of post-quantum
  handshakes; `fuseone_gw_tls_sni_misses_total` counts refused SNIs.
- OpenSSL is compiled in statically (pingora-openssl enables `vendored`): today 4.1.0,
  pinned by `openssl-src` in `Cargo.lock`. OpenSSL security fixes therefore ship with a
  `cargo update -p openssl-src` and a new binary, not with a base image rebuild. ML-KEM
  needs OpenSSL 3.5+.
- The image runs on `gcr.io/distroless/cc-debian13:nonroot` (no shell, no package manager,
  uid 65532).
- APISIX 3.21 also negotiates X25519MLKEM768 (its runtime bundles OpenSSL 3.5).
- Certificates themselves are still classical (ECDSA/RSA): browsers do not accept
  ML-DSA certificates yet. Key exchange is what protects today's traffic against
  "harvest now, decrypt later".

### Client certificates (mTLS)

An `ssls` entry with APISIX's `client` asks clients for a certificate and checks it:

```json
{"id": "partners", "snis": ["api.partner.example"], "cert": "...", "key": "...",
 "client": {"ca": "-----BEGIN CERTIFICATE-----...", "depth": 1,
            "skip_mtls_uri_regex": ["^/health$"]}}
```

- `ca`: the authorities client certificates must chain to (PEM, several allowed).
  `depth` (1): the most intermediates between the client certificate and them.
- Without `skip_mtls_uri_regex`, the handshake fails without a valid certificate. With
  it, the handshake asks for one without requiring it; then a request to a path the
  patterns do not match, without a valid certificate, is answered 400. On the stream
  proxy the check is always in the handshake, as in APISIX.
- A request whose `Host` names an entry with `client` must come on a connection made for
  that server name: otherwise 421, so a connection to another name (without the check,
  or with another CA) cannot reach it. A session resumed from another server name does
  not carry its check over.
- nginx's variables, for the plugins and `log_format`: `$ssl_server_name`,
  `$ssl_client_verify` (`SUCCESS`, `FAILED:<reason>`, `NONE`), `$ssl_client_s_dn` and
  `$ssl_client_i_dn` (RFC 2253), `$ssl_client_serial`, `$ssl_client_fingerprint` (SHA-1),
  `$ssl_client_raw_cert`, `$ssl_client_cert`, `$ssl_client_escaped_cert`,
  `$ssl_client_v_start`, `$ssl_client_v_end` and `$ssl_client_v_remain`.

Per-route checks (revocation, subjects, tokens bound to the certificate, a certificate
sent by a proxy in front) are the [client-cert](#client-cert) plugin's.

## Execution model

Same order as APISIX 3.21:

1. global rules, rewrite phase
2. route plugins (route > plugin config > service), rewrite phase
3. once an auth plugin identifies the consumer, its consumer group's and its own plugins
   override the route's by name, and the rewrite phase of the plugins they add runs
4. global rules, access phase
5. merged plugins, access phase

On the response, global rules then the request's chain (merged with the consumer's once
known) run their header, body and log phases, on proxied responses and on replies from
plugins alike. A plugin that rewrites the body gets it whole: it is buffered (up to the
plugin's limit) and sent chunked.

A route, global rule or consumer whose plugins cannot be built (unknown plugin, invalid
configuration, missing plugin config or consumer group) answers 503 instead of running
without them. Within a phase, plugins run by APISIX priority.

A plugin's `_meta.disable` drops it; its `_meta.filter` (lua-resty-expr) runs it only on
the requests that match. As APISIX, the filter is evaluated once per request, in the
first phase the plugin has (the request phase, or the header phase for response-only
plugins such as response-rewrite, where `status` is known), and the decision holds for
its later phases. An invalid filter is a configuration error (503).

Routes are chosen like APISIX: among the routes that match host, path and method, the
first whose `vars` (lua-resty-expr) and `remote_addrs` accept the request wins; the
others fall through. A route with an invalid condition, or with `filter_func` (Lua),
answers 503 rather than serving everyone.

Platform flows (below) add two steps: `pre` flows run right after global rules, and
`post` flows right after the route's (and consumer's) plugins, in each phase.

Rate-limit state (limit-count, limit-req, limit-conn) is keyed by the plugin's owner and
configuration: it survives unrelated configuration changes, a service's limit is shared
by all its routes, and expired windows and buckets are forgotten. limit-count's Redis
counters are named by the owner and a hash of the configuration (or by the group), the
same on every gateway that serves it; they go through FuseOne's own Redis client
(`src/redis.rs`: RESP2 with pooled connections, TLS, cluster slot routing with MOVED/ASK,
and Sentinel discovery).

## Platform flows

Policies the platform runs on every API, which an API can neither override nor turn off:
a deny list, a security header, a platform-wide rate limit, authentication for a whole
domain. A fuseone-gw resource, not APISIX's: global rules come close, but they cannot
be scoped to some APIs nor run after an API's own plugins. The console edits them under **Platform Flows**; the control plane
stores and streams them as `platform_flows`; a snapshot file can carry them too. The
APISIX Admin API source has none.

```json
{"platform_flows": [
  {"id": "deny-internal", "name": "Internal paths stay internal",
   "stage": "pre", "priority": 100, "uris": ["/internal/*", "/admin/*"],
   "plugins": {"ip-restriction": {"whitelist": ["10.0.0.0/8"]}}},
  {"id": "hsts", "stage": "post",
   "plugins": {"response-rewrite": {"headers": {"set": {"Strict-Transport-Security": "max-age=31536000"}}}}}
]}
```

| Field | Meaning |
|---|---|
| `stage` | `pre` (default): before the route's plugins. `post`: after them. |
| `priority` | Higher runs first within its stage; ties by `id`. |
| `uris`, `hosts`, `methods` | As on routes (`*` suffix, `:param` with `--uri-params`); empty means any. |
| `vars` | lua-resty-expr conditions, as on routes. |
| `status` | `0` turns the flow off. |
| `plugins` | Any plugin, configured as on a route (`_meta.filter` included). |

On an environment served by fuseone-gw, global policies are platform flows: a `pre`
flow with no condition runs exactly where a global rule does (before the route's
plugins, phase by phase, on every route). The console converts an environment's
global rules when it moves to fuseone-gw (and when the gateway-api starts), in one
revision so no data plane runs a rule and its flow together: rule `<id>` becomes the
flow `global-<id>` at priority 2^53-2, after the platform's own flow `fuseone_platform`
(request id, metrics, tracing; priority 2^53-1, read-only, set from the tracing
settings) and before every other flow. A global rule written to such an environment
afterwards (a restore, a promotion, a script) is stored as its flow. fuseone-gw still
runs any `global_rules` a snapshot carries.

- **Order**, in each phase: global rules → `pre` flows → route (merged with the
  consumer's plugins once known) → `post` flows. The response phases (header, body, log)
  run in the same order.
- **Enforced.** A flow's plugins are their own instances, with their own state (a flow's
  `limit-count` counts across every route it covers). A route that configures, or
  disables, a plugin of the same name changes only its own copy.
- **Only matched traffic.** Flows run on requests that matched a route; a request that
  matches none still gets 404 and nothing else.
- **Authentication** in a `pre` flow identifies the consumer for every route it covers;
  the consumer's plugins then merge over the route's as usual.
- **Fail closed.** A flow that cannot be built (unknown plugin, invalid settings,
  condition or stage) makes every request it applies to answer 503.
- `$secret://` and `$env://` references resolve in flows as anywhere else.

## Lists

Named sets of values that many policies share: office networks, partner ranges, blocked
countries, unwanted user agents. Edit a list once and every policy naming it follows. A
fuseone-gw resource: the console edits them under **Lists**; the control plane stores
and streams them as `lists`; a snapshot file can carry them too.

```json
{"lists": [
  {"id": "offices", "name": "Office networks", "kind": "ip",
   "items": [{"value": "10.1.0.0/16", "comment": "Recife"}, {"value": "2001:db8::/32"}]},
  {"id": "latam", "kind": "country", "items": [{"value": "BR"}, {"value": "AR"}]}
],
 "routes": [{"id": "admin", "uri": "/admin/*", "plugins": {
   "ip-restriction": {"whitelist": ["$list://offices", "192.0.2.7"]},
   "geoip-restriction": {"allow": ["$list://latam", {"continent": "EU"}]}}}]}
```

| `kind` | Entries |
|---|---|
| `ip` | An IPv4 or IPv6 address or CIDR range (`10.0.0.0/8`, `::ffff:10.0.0.1`); no leading zeros, no zone. |
| `country` | An ISO 3166-1 alpha-2 code, uppercase (`BR`). |
| `string` | Any text, 1 to 512 bytes, trimmed (user agents, hosts, header values). |

- **Where.** An array item that is exactly `"$list://<id>"`, in the plugins of routes,
  services, consumers, consumer groups, plugin configs, global rules, platform flows and
  stream routes, is replaced by the list's values, in order, before the plugin is built.
  Any plugin taking a list of strings can use one: `ip-restriction`, `ua-restriction`,
  `referer-restriction`, `client-ip-allowlist`, `geoip-restriction` (a bare country
  code is a country rule) and so on. Elsewhere (inside a longer string, as an object
  value) the text is left as it is.
- **Fail closed.** A plugin naming a list that is missing, or that has an entry its kind
  refuses, is not built: its route answers 503 rather than let traffic through with a
  shorter list. The control plane refuses such writes and refuses to delete a list a
  resource still names.
- **Large lists are cheap.** IP lists, and `ip-restriction` with them, keep sorted,
  merged ranges: a lookup is a binary search, whatever the size (up to 100 000 entries a
  list).

## Upstreams

Upstreams balance by weighted round robin or by consistent hashing (`type: chash`;
`least_conn` and `ewma` are refused), with APISIX's health checks and retries.

`chash` hashes a key from `hash_on`: `vars` (a variable named by `key`), `header`,
`cookie`, `consumer` or `vars_combinations` (a `$var` template); a key without a value
hashes the client's address, as APISIX. The ring is resty.chash's, point for point (160
points per unit of weight, CRC32 chains from `host\0port`; checked against vectors
taken from APISIX), so a key reaches the same node on both gateways when nodes are
addresses. APISIX hashes the address a host name resolves to, fuseone-gw the name as
written, so with host names the two place keys differently (and a DNS change moves no
key here). Unhealthy nodes leave the ring, which is rebuilt over the healthy ones as
APISIX's; retries walk on along the ring to the next node not tried. Stream routes hash
too, with the variables of a connection (`remote_addr`, `server_port`...,
`mqtt_client_id`).


- `checks.active` probes every node over http, https or tcp (`http_path`, `host`, `port`,
  `req_headers`, `https_verify_certificate`, `timeout`, `concurrency`) at the
  `healthy.interval` and `unhealthy.interval`, with APISIX's statuses and counters
  (`successes`, `http_failures`, `tcp_failures`, `timeouts`). An interval left out is
  never probed, as in APISIX.
- `checks.passive` (it needs `active`) counts the statuses the clients got.
- A node marked unhealthy gets no traffic while another one is healthy; when all are
  unhealthy, all are used (fail open, as in APISIX).
- `retries` (default: one fewer than the nodes) and `retry_timeout`: a request whose
  connection fails (refused, timed out, TLS) goes to a node not tried yet, and the failure
  counts against the node in the checker.
- ai-proxy-multi instances take the same `checks`, probed at the provider with the
  instance's auth headers and query.

One checker runs per upstream (by id, or per route or service for inline upstreams), and
keeps its counts while the configuration changes elsewhere.

### WebSocket

A route with `enable_websocket: true` (or a route without the field whose service has
it) passes an HTTP/1.1 upgrade on: after the upstream's `101`, the connection is a tunnel
both ways until either side closes it, whatever the frames. Elsewhere, as in APISIX, the
upstream gets the request without `Upgrade` (and without a `Connection` naming it), so a
WebSocket server answers it as a plain request, usually `426` or `400`.

```json
{"id": "chat", "uri": "/chat/ws", "enable_websocket": true, "upstream_id": "chat"}
```

### gRPC

`scheme: grpc` proxies over HTTP/2 without TLS (h2c) and `scheme: grpcs` over HTTP/2 with
TLS, as APISIX's `@grpc_pass`:

- Clients reach the gateway over HTTP/2: by ALPN on `--listen-tls`, or without TLS on
  `--listen`, which takes HTTP/2 (prior knowledge) next to HTTP/1.1 as APISIX's
  `http2 on` (`--http2 false` turns it off).
- Unary calls and streams in both directions are relayed as they come, trailers
  (`grpc-status`, `grpc-message`) included.
- The upstream gets `:authority` from `pass_host`, `content-type: application/grpc` and
  `te: trailers`. The client's headers go on as sent: no `X-Real-IP`, and no
  `X-Forwarded-For` added, as APISIX's grpc location.
- Plugins run as on any route. A plugin's rejection is an HTTP status (401, 403...), which
  gRPC clients map to their codes (Unauthenticated, PermissionDenied...), as with APISIX.
- `tls.verify`, timeouts and retries apply as on HTTP upstreams. Active health checks
  probe over http, https or tcp as configured, as APISIX's (tcp suits gRPC nodes).
- Upstream trailers reach HTTP/2 clients. HTTP/1.1 clients get the body without them
  (Pingora writes no HTTP/1.1 trailers); APISIX sends them as chunked trailers.

### gRPC-Web

`grpc-web` lets browsers call gRPC services. A POST of `application/grpc-web[+proto]`
(binary) or `application/grpc-web-text[+proto]` (base64) goes upstream as a gRPC call to
the path the route's `/*` segment matched (`/grpc/*` and `/grpc/pkg.Svc/Method` call
`/pkg.Svc/Method`). Messages come back in the request's content type as they arrive, so
server streams stream; the upstream's trailers end the body as a gRPC-Web trailer frame
(`grpc-status`, `grpc-message`), or stay in the headers of a trailers-only answer. The
plugin answers preflights (204) and allows any origin unless `cors` on the route allowed
the request's. Text answers are base64 chunk by chunk, as APISIX writes them (gRPC-Web
clients decode each padded piece).

### gRPC transcoding

`grpc-transcode` lets HTTP clients call unary gRPC methods: the request's JSON body,
form or query arguments become the method's input message, and its answer comes back as
JSON. The messages come from a `protos` resource (as APISIX's `/apisix/admin/protos`): a
`.proto` file (imports of protobuf's well-known types resolve) or a base64
`FileDescriptorSet` (`protoc --include_imports --descriptor_set_out`). Protos compile when
the configuration loads, through a pure Rust compiler (no `protoc`). The console manages them
under Configuration > gRPC Protos, and the control plane sends them to the data planes.

Requests and answers go through a port of what APISIX does with lua-protobuf and cjson,
measured field by field against APISIX: `map_message`'s choice of the request table (JSON
for POST, PUT and PATCH, any POST body read as a form, else the query), Lua's coercions
(numbers in strings, hexadecimal, `#` prefixes, `inf` and `nan`, Lua truthiness for bools,
int32 through `tonumber`), the `pb_option` set (`enum_as_name`/`value`, `int64_as_number`/
`string`/`hexstring`, the four default-value modes), cjson's number format (`%.14g`),
string escapes and table rules (empty tables as `{}`, tables of positive integer keys as
arrays). gRPC statuses map to HTTP ones; `show_status_in_body` decodes
`grpc-status-details-bin`, its details with `status_detail_type`. A `GET` carries no body:
the gateway sends the message all the same.

## Stream proxy

Stream routes (APISIX's `stream_routes`) proxy TCP connections and UDP datagrams:
databases, message brokers, SMTP, DNS, syslog, anything that is not HTTP. A connection goes to the first route, in
configuration order, whose `server_port` (the gateway port it arrived on), `server_addr`
(the gateway address, IP or CIDR) and `remote_addr` (the client's) it meets, as APISIX's
router. Configuration order is the routes' id order when the configuration comes from the
Admin API or the control plane, and the file's order with `--config`. APISIX goes by the
order it loaded the routes in: id order when it starts, with routes created later added at
the end, so two routes that take the same connection can be chosen differently until
APISIX restarts. The route's upstream comes from `upstream`, `upstream_id` or its service; its
plugins, merged over the service's, run once when the connection is accepted. Then the
gateway connects to a node, trying the next one when connecting fails (`retries`,
`retry_timeout`, `timeout.connect`, 60 s by default), and copies bytes both ways until a
side closes or nothing moves for the idle timeout (the larger of `timeout.send` and
`timeout.read`, 10 minutes by default, as nginx's `proxy_timeout`). `scheme: tls` speaks
TLS to the nodes (verified unless `tls.verify: false`). Health checks work as on HTTP
upstreams; passive ones count connection failures and timeouts. A connection that no
route takes, that a plugin refuses, or whose route cannot be served is closed.

Listeners follow the configuration, with no restart and no daemon per port:

```sh
fuseone-gw --control-plane ... --stream-ports 9100-9199,5432 [--stream-bind 0.0.0.0] \
  [--stream-listen 0.0.0.0:9000]
```

`--stream-ports` is the set of ports stream routes may open for TCP, `--stream-udp-ports`
for UDP (a port may be in both). The gateway listens on a port
of that set while some route names it in `server_port`, and stops listening when the last
such route goes (connections already open carry on). A route that names a port outside the
set is kept, and warned of in the log; data planes report their set to the control plane,
and the console shows it on the data planes page and warns when a stream route's port is
outside it. `--stream-listen` (TCP) and `--stream-udp-listen` (UDP) listeners are always
open and also take the routes that name no port.

UDP, as nginx's `listen ... udp` in a stream server: the datagrams from one client address
make a session. The first finds the route (the same routes as TCP: by port and addresses)
and runs its plugins; the gateway then opens a socket to a node, which carries that
client's datagrams one way and every answer the other, until nothing moves for the idle
timeout or the node's address refuses datagrams. The upstream's `scheme` does not matter
(`udp`, `tcp` or none): the listener's protocol is the node's, as in APISIX; a `tls`
upstream cannot be reached over UDP, and its datagrams are dropped. A listener on a
wildcard address answers from the address the client sent to, and matches `server_addr`
against it. A port keeps at most 16384 sessions.

TLS on stream ports, as APISIX's `stream_proxy` listeners (`tls`, `tls_passthrough`):

- `--stream-tls-ports`: the gateway terminates TLS with the configuration's certificate for
  the server name asked for (as on the HTTPS listener, post-quantum key exchange included),
  and the upstream gets the decrypted bytes (or TLS again with `scheme: tls`).
- `--stream-passthrough-ports`: the gateway reads the server name from the ClientHello
  (nginx's `ssl_preread`) and passes the encrypted bytes on; the node holds the certificate.
- A port in both: a route with `tls_passthrough: true` gets the encrypted bytes, the
  others are terminated.

On these ports routes with `sni` or `snis` are tried first: the exact name, then `*.`
wildcards, longest first (`*.example.com` takes `a.b.example.com`, as APISIX's stream
router), then the routes without a name. A connection without a server name is routed by
`--tls-fallback-sni`, as APISIX's `fallback_sni`. Routes with a name on a plain port never
match, and are warned of.

Stream routes may use `ip-restriction`, `limit-conn` (the key may be `remote_addr`,
`server_addr`, `server_port` or `remote_port`, or a combination) and `mqtt-proxy`: at its
priority, after the other two, it reads the client's first packet, closes the connection
unless it is an MQTT CONNECT of the route's `protocol_name` (default `MQTT`) and
`protocol_level` (4 for 3.1.1, 5), MQTT 5 properties skipped, and sets the variable
`mqtt_client_id`; with a `chash` upstream on that key, each client reaches the same
broker (an empty client id hashes the address). The packet goes on to the broker
untouched; on UDP the first datagram is read.

`traffic-split` (after `mqtt-proxy`, so a rule may match `mqtt_client_id`) sends a
connection, or a UDP session, to another upstream: the first rule whose `vars` match
(`remote_addr`, `server_port`...), then by weight, the route's upstream when a weight names
none; its upstreams are stream upstreams, as the route's (`tls` for TLS). `syslog` logs each
connection when it ends, as RFC 5424 lines (see the syslog plugin below), with the entry of
its `log_format` only (a connection has no default entry): nginx's stream variables, all
text, `status` 200, 502 when no node could be reached, and `001` for a connection a plugin
refused (APISIX closes those with `ngx.exit(1)`), plus `bytes_sent` and `bytes_received`
(the client's), `upstream_bytes_sent` and `upstream_bytes_received`, `session_time`,
`protocol` (TCP, UDP), `upstream_addr` (the addresses tried) and `upstream_connect_time`.
A UDP session is logged when it ends, after the idle timeout.

A route with another plugin or an xRPC `protocol` is refused with a warning, and its
connections are closed. Metrics: `fuseone_gw_stream_connections_total`
(by route and result; a UDP session counts as a connection), `fuseone_gw_stream_active_connections`,
`fuseone_gw_stream_route_ports`.

## Log store

The gateway's own log engine. Every request and every stream connection (or UDP session) is
kept as a row of a Parquet file in a bucket: no database, no other log engine. It is a
service of its own, `fuseone-gw logs serve`, apart from the data planes:

```text
data planes (stateless) --POST /v1/ingest--> fuseone-gw logs serve --Parquet--> bucket
   --log-store http://logs:9095               (WAL on its own volume)     ^
                                               answers GET /v1/logs ------'
```

The data planes keep nothing on disk and hold no bucket credentials: they send batches and
forget them once the log store has answered.

```sh
fuseone-gw ... --log-store http://logs:9095 --log-store-token "$INGEST_TOKEN" \
  [--log-store-environment prod]
```

| Flag (data plane) | Default | |
|---|---|---|
| `--log-store` | | the log store's address, `http(s)://host:port` |
| `--log-store-token` | | bearer token the log store expects (its `--ingest-token`) |
| `--log-store-environment` | `default` | the environment the records are filed under |
| `--log-store-batch-ms` | 1000 | longest a record waits before its batch is sent |
| `--log-store-max-pending-mb` | 64 | megabytes held in memory while the log store cannot be reached; past it new records are dropped |

Each one has an environment variable too (`FUSEONE_GW_LOG_STORE`, `FUSEONE_GW_LOG_STORE_TOKEN`...).

How a data plane sends: the proxy hands each record to a queue and never waits on it. A
thread of its own gathers records into batches (5000 records or 4 MB of NDJSON at most, or
`--log-store-batch-ms`), gzips them and sends them to `POST /v1/ingest?environment=...`.
A batch that fails waits and goes again, in order (0.5 s, doubling up to 30 s); one the log
store refuses as malformed (400) is dropped. On shutdown (SIGTERM) what is waiting is sent,
for up to 10 s. If the log store answered but the answer was lost, a batch can be kept twice:
queries and compaction drop the copies by id.

How the log store keeps them: a batch is answered once its records are synced to a
write-ahead log (adapted from fusescope-engine's fs-wal: segments with checksummed records,
synced in groups), one per environment under `--wal-dir`. Once the flush interval or size is
reached, one Parquet file per UTC hour is written and uploaded, on a thread of its own so that
batches keep being answered while the bucket is slow or down, to
`{prefix}/logs/{environment}/{yyyy}/{mm}/{dd}/{hh}/{instance}-{first}-{end}.parquet`.
Only after every file of a flush is uploaded does the log's checkpoint move past its records.
A failed upload keeps them and is retried (1 s, doubling up to 60 s); a crash loses nothing
that was answered, and the next start uploads it. File names are the log's instance id and the
log positions the upload covers (`{segment}-{offset}` of its first record and of its end): an
upload repeated with the same records keeps its name, one repeated with more gets a new name
(the copies are dropped by id when read and compacted), so the compactor, which deletes the
files it replaced by name, never deletes records it did not merge. While the bucket cannot be
reached, the log fills up to `--max-pending-mb` per environment; past it batches are refused
(503) and the data planes keep them a while; a single batch larger than that is refused with 413. On shutdown (SIGTERM) what is pending is uploaded.

| Flag (`logs serve`) | Default | |
|---|---|---|
| `--store` | required | `s3://bucket/prefix` (S3, MinIO, RustFS, R2...: `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, `AWS_ENDPOINT`, `AWS_ALLOW_HTTP=true` for a plain-HTTP endpoint, or the instance's role), `gs://bucket/prefix` (`GOOGLE_SERVICE_ACCOUNT` or the workload identity), `az://container/prefix` (`AZURE_STORAGE_ACCOUNT_NAME`, `AZURE_STORAGE_ACCOUNT_KEY`...), or a local directory |
| `--wal-dir` | | the write-ahead logs; with it the process takes batches. Keep it on a persistent volume |
| `--ingest-token` | | bearer token the data planes send |
| `--token` | | bearer token the console's backend sends to query |
| `--instance` | host name | kept in each file's metadata |
| `--flush-secs` | 60 | longest a record waits for upload (and before queries see it) |
| `--flush-mb` | 64 | pending megabytes that trigger an upload earlier |
| `--max-pending-mb` | 1024 | per environment; past it batches are refused |

The files: rows sorted by time, zstd, statistics per page, bloom filters on `trace_id`,
`route_id`, `consumer` and `client_ip`, and the schema version, environment, writer and
log range in their metadata. Columns: `timestamp` (ns, UTC), `id` (a ULID), `kind` (`http`
or `stream`), `route_id`, `service_id`, `consumer`, `method`, `host`, `uri` (path and query
as sent), `status` (for a stream connection nginx's: 200, 502, or 1 when a plugin refused
it), `client_ip`, `protocol`, `upstream_addr`, `upstream_status`, `latency_ms`,
`upstream_latency_ms`, `request_bytes`, `response_bytes`, `user_agent`, `trace_id` and
`span_id` (from the opentelemetry plugin's span, or the request's `traceparent`), and, on a
route a WAF profile covers, `waf_profile`, `waf_verdict` (`pass`, `detected` or `blocked`)
and `waf_rules` (the matched rules as JSON, `[{"id":942100,"msg":"..."}]`; schema version
2, files of version 1 read with these empty), and `callouts` (what the request's
http-callout calls did, as JSON; schema version 3, older files read with it empty), and, on a
route of an API under plans, `plan` (the decision as JSON: `decision`, the internal `reason`,
`api_id`, `plan_id`, `plan_revision`, `subscription_id`, `application_id` and
`access_revision`, never the key; schema version 4, older files read with it empty). The
decisions are counted in `fuseone_gw_plan_decisions_total{environment,api,plan,decision}`,
with no application or subscription label; a call admitted under a plan has no consumer
label in the HTTP families.
Bodies are not kept, but for the first 256 characters of an answer that made http-callout
refuse the request.

Metrics of a data plane: `fuseone_gw_logstore_records_total` (by result: accepted, dropped,
error), `fuseone_gw_logstore_batches_total` (ok, error, refused),
`fuseone_gw_logstore_pending_records`. Of the log store:
`fuseone_gw_logstore_ingested_records_total` (accepted, refused),
`fuseone_gw_logstore_uploads_total` (ok, error), `fuseone_gw_logstore_upload_bytes_total`,
`fuseone_gw_logstore_pending_records`.

On Kubernetes or OpenShift the Helm chart runs it as a StatefulSet (`logstore.enabled`), one
volume per pod for its write-ahead logs; see `charts/fuseone/values.yaml`. Measurements
(cost per request, records a second per pod, query times, failures) are in
[bench/logstore](bench/logstore/README.md).

### Reading and compacting: `fuseone-gw logs`

The same process answers queries from the bucket and compacts it; `logs compact` only
compacts.

```sh
fuseone-gw logs serve --store s3://my-logs/gw --wal-dir /data/wal --ingest-token "$INGEST_TOKEN" \
  --token "$LOGS_TOKEN" [--listen 0.0.0.0:9095] [--environment prod] [--no-compact]
fuseone-gw logs compact --store s3://my-logs/gw
```

`serve` answers `GET /v1/logs` (and `/v1/environments`, `/healthz`) with JSON, newest first:

| Parameter | |
|---|---|
| `environment` | default `--environment` |
| `from`, `to` | RFC 3339, a date, or Unix milliseconds; default the last hour; at most `--max-range-hours` (168) wide |
| `route_id`, `service_id`, `consumer`, `client_ip`, `trace_id`, `method`, `host`, `kind` | exact values |
| `status` | `503`, `5xx` or `500-599` |
| `min_latency_ms` | |
| `waf` | `events` (detected or blocked), `pass`, `detected` or `blocked` |
| `waf_profile`, `waf_rule` | the profile's id; a rule id among the matched ones |
| `callout` | an http-callout outcome some call of the request had (`ok`, `rejected`, `failed`, `failed_ignored`, `dispatched`), or `events` (any of `rejected`, `failed` and `failed_ignored`) |
| `q` | case-insensitive text in the URI, host, user agent, upstream, route, consumer or client |
| `limit`, `cursor` | page size (100, at most 1000) and the previous page's `next_cursor` |

Only the hours of the range are listed. In each file, row groups are skipped by their time
and status statistics, by the bloom filters of `route_id`, `consumer`, `client_ip` and
`trace_id`, and, for a `waf` query, by the null count of `waf_verdict` (files and row groups
without WAF events are not read; likewise `callouts` for a `callout` query); the answer's `scanned` says how much was read. With `--token`, callers send
`Authorization: Bearer`.

The console's Logs page uses it: set its URL and token per environment in Settings →
Environments (log engine), and grant `logs:read`.

Compaction (in `serve` unless `--no-compact`, or alone with `compact`): every 5 minutes, the
hours of the last 48 that ended more than an hour ago have their small files merged into
`c-*.parquet` files of up to 128 MB, sorted by time, duplicates dropped. Then a
`_compacted.json` manifest names the outputs and the files they replace (readers switch at
that moment), and 10 minutes later the replaced files are deleted. Late records (a log
store that was cut off from the bucket) are merged by a later pass. Several compactors share the hours
through a lease per hour kept in the bucket (`_lease.json`, written only if absent,
taken over by a conditional update once expired): no database, no coordinator. The manifest
is also written conditionally, over the version the compactor read, so one that ran past its
lease cannot replace its successor's. A local directory has no conditional updates: run one
compactor there. Flags:
`--compact-interval-secs`, `--compact-lookback-hours`, `--compact-settle-mins`,
`--compact-target-mb`, `--compact-delete-after-mins`, `--compact-environments`. Metrics:
`fuseone_gw_logstore_compactions_total`, `fuseone_gw_logstore_compacted_files_total`,
`fuseone_gw_logstore_deleted_files_total`.

## Web application firewall (experimental)

A web application firewall runs SecLang rules, such as the
[OWASP Core Rule Set](https://coreruleset.org/), with the Rust Coraza engine
([coraza-rs](https://github.com/networking-incubator/coraza-rs)), on the
requests bound to a **WAF profile**. Requests bound to none are not
inspected and cost nothing more. It is a first cut: profiles come from the
configuration (a snapshot file or the control plane); there is no console
screen yet.

The gateway has one rule set, `--waf-rules <file>`; a profile tunes it.

```sh
# crs.conf: the rule set. The profiles set the engine mode, the paranoia
# level and the body limits: leave them out of it.
Include /etc/fuseone/waf/coraza.conf-recommended
Include /etc/fuseone/waf/crs/crs-setup.conf
Include /etc/fuseone/waf/crs/rules/*.conf

fuseone-gw --config config.json --waf-rules crs.conf
```

```json
{
  "waf_profiles": [
    {"id": "public", "mode": "block", "paranoia_level": 1, "exclude": [933, 944],
     "directives": "SecRuleUpdateTargetById 942100 \"!ARGS:query\"",
     "routes": ["checkout"], "services": ["shop"]},
    {"id": "watch", "routes": ["orders"]}
  ],
  "platform_flows": [
    {"id": "edge", "hosts": ["admin.example.com"], "plugins": {"waf": {"profile": "public"}}}
  ]
}
```

| Profile field | Default | |
|---|---|---|
| `mode` | `detect` | `detect` logs the rules a request matched and lets it through; `block` answers with the interrupting rule's status (403 when it sets none) |
| `paranoia_level` | 1 | Core Rule Set paranoia level, 1 to 4 |
| `exclude` | — | Core Rule Set groups left out, by number: 933 (PHP), 944 (Java), 954 (IIS)... Only attack groups, not those that score and report |
| `remove_rules` | — | Rules left out, by id or range: `"942100"`, `"942100-942199"` |
| `directives` | — | SecLang run after the rule set: exceptions, custom rules. `Include` is refused |
| `response` | `false` | Inspect responses too (status, headers and body), for detection only; off, no response rule runs |
| `body_limit` | 1 MiB | Most request body bytes inspected, up to 64 MiB |
| `routes` | — | Routes inspected, by id |
| `services` | — | Services whose routes are inspected, by id |

**Binding.** A profile names the routes and services it inspects: a route
named by a profile uses it, the other routes of a service use the service's.
The bindings live in the profiles, a resource only fuseone-gw has, so routes
and services stay as the Admin API writes them; the console's WAF page edits
both, and refuses a route or service two profiles name (the gateway does not
serve such a route: 503). A platform flow binds a profile with a `waf` entry
among its plugins, `{"profile": "<id>"}`: it wins over the routes' own and
cannot be turned off, so platform teams use it to cover a whole host. A flow
naming a profile that does not exist or does not compile is not served
(503), so a typo never leaves its routes unprotected; the console refuses to
delete a profile a flow binds. Reloads reuse a live engine when only
labels or bindings change. Unbound profiles are checked when their definitions
change. If no live engine remains, binding a profile builds one again.
A failure to load the rule file is retried on the next snapshot build.

**Order.** The WAF runs once the route is found, before any plugin
(authentication included), on the request as the client sent it (the
client's `X-Forwarded-*`, not the gateway's); the body is read once for the
WAF and the plugins. Requests that match no route answer 404 without
inspection. `fuseone_gw_waf_requests_total{profile,verdict}` counts `pass`,
`detected` and `blocked`; each match is logged at `warn` with the route,
profile and rule ids, and the access log record keeps the profile, the
verdict and the matched rules (see Log store), which the console's WAF →
Events tab lists: counts, the rules matched most, and each event. `--waf-error-log <file>` writes Coraza's error log, one
line per logged match after each request's `X-CRS-Test` marker, for the CRS
test runner.

**Measured** (CRS v4.31.0, go-ftw, the coraza-rs test configuration, every
request through one profile): 5269 of 5328 tests pass; Coraza's own server,
the reference, passes 5312. The differences:

- 29 tests send `"`, `<` or `>` unescaped in the URI and 2 send `HTTP/1.2`:
  the gateway's HTTP parser answers 400 before any filter, so the request is
  refused, not logged as an attack.
- 13 response tests read a `text/html` body that the test configuration does
  not inspect (Coraza's harness labels every response `text/plain`); with
  `text/html` inspected all 111 response tests pass.
- Header names reach the rules lowercased (1 test matches on `Referer`), an
  absolute URI gains a trailing `/` (1), and `CONNECT` is not proxied (1).
- 4 tests the reference fails pass here.

**Detection** ([GoTestWAF](https://github.com/wallarm/gotestwaf), 667
attacks with evasions and 141 legitimate texts, `block` mode):

| Profile | Attacks blocked | Legitimate texts let through |
|---|---|---|
| Paranoia level 1 | 49% | 91% |
| Paranoia level 1, without the PHP, Java and IIS groups (933, 944, 952-954) | 49% | 91% |
| Paranoia level 2 | 58% | 38% |
| Paranoia level 3 | 60% | 28% |
| Paranoia level 4 | 65% | 0% |

Coraza's own server, with the same rules at level 1, blocks the same attacks
(330 of 668 against 329 of 667 here): the gateway loses nothing to the
engine. Above level 1 the Core Rule Set needs exceptions for the
application's own traffic (`directives`, `remove_rules`) before it can
block. Leaving out the generic groups (930, 931, 934) does cost detection:
file inclusion attacks went from 100% to 25% blocked.

**Cost**, on the bench (2 threads, one physical core, 64 connections, clean
traffic, `block` mode):

| Route | GET, requests/s | 1.3 KiB JSON POST, requests/s |
|---|---|---|
| No profile | 33k | 27k |
| Paranoia level 1 | 3.0k | 445 |
| Same, without the PHP, Java and IIS groups | 3.4k | 500 |

One request at a time, the full profile adds 0.34 ms to a GET and 2.7 ms to
the JSON POST (p50). That is the engine's CRS cost (coraza-rs records
0.86 ms for CRS phases 1 and 2 with ten arguments), not the gateway's: bind
profiles where the risk is, and leave out the groups that do not apply.
The allocator does not change it: jemalloc measured as mimalloc (the
default), the system allocator 10% slower.

Known limits: a chunked request body over 64 KiB that the WAF reads cannot be
sent on (413, as with plugins that read the body); a body declared over the
profile's `body_limit` is not inspected; compressed responses are inspected
compressed; the paranoia level is the profile's only if the rule set does
not set it.

## Plugins

**Upgrading HTTPS integrations.** Before rolling out the gateway, check every
HTTPS step in `api-composition`, especially services using private CAs or
self-signed certificates. This plugin now checks the certificate chain against
its built-in public roots and verifies the server name by default. A failed
check follows the step's `on_error` setting. The default, `skip`, can return
a successful response with data missing. `fallback` supplies a replacement
value and `abort` returns 502. Check the response body as well as the status.

Use a certificate valid for the service name and trusted by the client.
An explicit `ssl_verify: false` disables verification for **all HTTPS steps**
in that composition. Changing the container's `SSL_CERT_FILE` does not
configure this plugin, `tcp-logger` or `rocketmq-logger`.

For verified delivery of logs, enable `tls` on `tcp-logger` or `use_tls` on
`rocketmq-logger` and set `ssl_verify: true`. Both loggers keep verification
off by default. Check the nameserver addresses and the broker addresses
advertised by RocketMQ.

**What loggers record.** Treat logs as a view of the request. The logged
path and method can differ from the upstream request after rewrites. When
an authentication plugin applies `hide_credentials`, the loggers omit the
hidden query arguments from `url`, `uri`, `querystring`, the request line
and the corresponding variables. The access record in the log store,
the proxy's request summary and OpenTelemetry's `http.target` also omit
these arguments. Header and cookie variables and span attributes omit
the hidden values. A refused request can still produce a log entry.

With `meta_format: origin`, kafka-logger and rocketmq-logger send the
filtered request line, headers and, when enabled, the captured request
body. The `match` filter applies. The format ignores `log_format` and
`log_format_extra`. Keep body capture off unless needed. Other fields,
including headers added by plugins, can still contain sensitive data.

Each plugin's JSON Schema is derived from the type its configuration is
parsed into (`src/plugins/schema.rs`), so it lists the fields this gateway
reads, with their types and defaults; fields it refuses are left out. The
artifact `schemas/plugins.json` (`format` 1) holds them all. A test fails
when it is stale (`UPDATE_PLUGIN_SCHEMAS=1 cargo test --lib plugins::schema`
rewrites it). The backend embeds a copy (`make plugin-schemas`) and answers
the console's plugin forms and JSON editor from it, with every data plane
offline.

**Upgrading OPA policies.** Before updating data planes, check policies that use
`with_consumer`. Move policy attributes from `input.consumer.plugins` to non-sensitive
consumer labels or `group_id` and deploy the updated policies first. Test both allow
and deny cases when an attribute is missing. The consumer object contains only
`username`, `consumer_name` and, when present, `desc`, `group_id`, `labels`,
`create_time` and `update_time`. Review request headers and query parameters separately.

| Plugin | Status | Notes |
|---|---|---|
| key-auth | ✅ | header/query, hide_credentials, realm, anonymous_consumer (preserves an earlier verified identity) |
| basic-auth | ✅ | hide_credentials, realm, anonymous_consumer |
| jwt-auth | ✅ | header/query/cookie; HS*, RS*, PS*, ES256/384, EdDSA; claims_to_verify, grace period |
| consumer-restriction | ✅ | consumer_name, consumer_group_id, route_id, service_id; allowed_by_methods |
| limit-count | ✅ | local, redis, redis-cluster and redis-sentinel policies; fixed and sliding windows; `var`, `var_combination` and `constant` keys, rules, counts from the request, groups; `sync_interval` accepted but every request is counted in Redis at once |
| limit-req | ✅ | local policy; leaky bucket, delay or reject, `var` and `var_combination` keys |
| limit-conn | ✅ | local policy; single form and rules, delay or reject, allow_degradation |
| proxy-rewrite | ✅ | uri, regex_uri, host, method, headers |
| real-ip | ✅ | source var or header, trusted_addresses, recursive; feeds every later plugin (behind proxies, prefer `--real-ip-header`) |
| request-id | ✅ | uuid, uuidv7, nanoid, ksuid, range_id; header to upstream and client |
| cors | ✅ | `*`, lists and regexes, credentials, preflight; not `allow_origins_by_metadata` |
| ip-restriction, ua-restriction, referer-restriction | ✅ | whitelist/blacklist (ua: allowlist/denylist), CIDR, IPv6, `message`; ip-restriction also `response_code` (403 or 404) |
| geoip-restriction | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's GeoIP filtering: allow and deny rules by country, continent or distance from a point, from a MaxMind database (`--geoip-database`); unknown clients refused or let through; `geoip_*` variables for every plugin (see below) |
| uri-blocker | ✅ | block_rules (Rust regex; at least one, none empty: an empty rule would block every URI), case_insensitive, rejected_code/msg |
| redirect | ✅ | uri with `$var`, regex_uri, http_to_https, ret_code, append_query_string, encode_uri |
| mocking | ✅ | response_example, response_schema (JSON), with_mock_header, headers, delay |
| fault-injection | ✅ | abort and delay, percentage, vars |
| response-rewrite | ✅ | status, headers (`$var`), body or base64 body, filters (gzip, deflate and brotli bodies decoded), response `vars` |
| api-breaker | ✅ | per host and URI, exponential break, healthy reset, break response body and headers |
| csrf | ✅ | signed double-submit cookie; tokens interchangeable with APISIX's |
| traffic-split | ✅ | rules with `vars` matches, weighted `upstream_id` or inline upstreams, route upstream by default |
| request-validation | ✅ | header and body JSON Schemas (JSON or form bodies), APISIX's validator messages, defaults filled in |
| client-control | ✅ | max_body_size from Content-Length and while streaming |
| hmac-auth | ✅ | hmac-sha1/256/512, clock skew, signed headers, `@request-target`, body digest, anonymous_consumer |
| proxy-mirror | ✅ | host, path (replace or prefix), sample_ratio; copies method, upstream headers and body in the background; gRPC routes copied over HTTP/2 to `grpc://` and `grpcs://` hosts |
| gzip | ✅ | types or `*`, min_length, comp_level, http_version, vary; compresses as nginx does (200/403/404, Accept-Encoding, no `Via`), streamed, plugin replies too |
| forward-auth | ✅ | GET or POST (with body), extra headers (`$var`), request/upstream/client headers, timeout, keepalive pool, allow_degradation, status_on_error |
| openid-connect | ✅ | `bearer_only`: JWTs checked with `public_key` or the provider's JWKS (cached, refetched for an unknown `kid`), or by token introspection (basic or posted credentials, add-on headers, cached until `exp`); issuer, audience, required_scopes, claim_schema; X-Access-Token or Authorization, X-Userinfo and `upstream_headers` to the upstream. The browser login is on the roadmap |
| opa | ✅ | Open Policy Agent decisions: APISIX's input (request with its current headers, var, route/service/consumer; the consumer's metadata only, not its plugins or credentials), status_code, reason and headers of a refusal, send_headers_upstream |
| ldap-auth | ✅ | HTTP Basic checked with an LDAP simple bind (own client, kept connections, ldaps with use_tls/tls_verify), consumer by `user_dn`, hide_credentials |
| authz-keycloak | ✅ | UMA ticket with `response_mode=permissions` and the granted scopes checked; static permissions or lazy_load_paths (service account token kept and refreshed), discovery, http_method_as_scope, PERMISSIVE, access_denied_redirect_uri, password grant URI |
| oidc-jwt | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's JWT plan: access tokens of Keycloak, Okta, Auth0, Entra ID or any OIDC provider verified with the provider's JWKS; iss, aud, exp/nbf, Keycloak's typ; the client claim names the consumer (`{"client_id": ...}` credential); required roles, Keycloak client roles and scopes (403); Entra `{tenantid}` issuers and allowed_tenants; claims_to_headers; the token's client in `$ctx_oauth_client_id` |
| http-logger | ✅ | full log or `log_format`/`log_format_extra` (`$var`, nested), request/response bodies with expressions, `match`, json or new_line batches, auth_header; APISIX's batch processor (size, inactive_timeout, buffer_duration, retries, 8192 pending) |
| tcp-logger, udp-logger | ✅ | same entries and batching as http-logger; tcp with TLS (`tls_options` is the server name); `ssl_verify` (off by default, as APISIX) checks the chain to a public root and the name (`tls_options`, else `host`) |
| syslog | ✅ | RFC 5424 lines (`<46>1 time host apisix pid - - json`), TCP (one connection kept) or UDP; the entries buffered until `flush_limit` bytes (4096: set 1 to send each batch), `drop_limit`, retries as lua-resty-logger-socket; on stream routes too |
| elasticsearch-logger | ✅ | bulk API (each document's result checked: 429 and 5xx documents are retried alone, others are logged by status and error type and dropped), index with `{%Y.%m.%d}` dates and `$var`s, version probe (`_type` for 5/6), basic auth, headers, several endpoints |
| clickhouse-logger | ✅ | `INSERT ... FORMAT JSONEachRow` over HTTP into `logtable` (required: `table` or `database.table`, plain identifiers or names enclosed in backticks or double quotes), credentials in `X-ClickHouse-*` headers, several endpoints |
| skywalking-logger | ✅ | SkyWalking OAP `/v3/logs`: the log as a JSON string, service and instance names (`$hostname`), the URI as endpoint, trace context from `sw8` |
| kafka-logger | ✅ | brokers or broker_list, key and lua-resty-kafka's partitioner (CRC32 of the key, else in turn), SASL PLAIN and SCRAM-SHA-256/512, TLS (`tls.verify`), `meta_format` default or origin (`match` applies to both); Kafka 3 and 4 |
| rocketmq-logger | ✅ | RocketMQ's remoting protocol: route from the nameservers, write queues in turn, `SEND_MESSAGE_V2` with key and tag, ACL signatures (access_key/secret_key), TLS (`use_tls`; `ssl_verify`, off by default as APISIX, checks the certificate chain and address of each nameserver and broker against public roots and certificate names), `meta_format` default or origin (`match` applies to both) |
| sls-logger | ✅ | Alibaba Cloud Log Service: RFC 5424 over TLS (`ssl_verify`), project, logstore and access key as structured data |
| file-logger | ✅ | one JSON line per request, written off the request path (at most 8192 lines queued per file: when the disk falls behind, new lines are dropped and the count reported in the error log once a second), reopened after log rotation |
| graphql-depth-limit, graphql-complexity, graphql-introspection-guard, graphql-allowlist | ✅ | FuseOne's own (wave 2), ported from `custom-plugins/` with their heuristics: brace depth, cost scan with a query-wide list size, `__schema`/`__type` as whole names (not `__typename`) with allowed operation names, MD5 of the whitespace-collapsed query; reject or log |
| degraphql | ✅ | as APISIX 3.21: the route holds a query (`operation_name` required with multiple definitions, including fragments); a GET's arguments are replaced by `query`, `operationName` and `variables` (the named arguments: text, `true` without a value, an array when repeated), a POST's JSON body by the GraphQL body (`variables` picked from it); other methods get 405. At least one operation is required. Selected JSON numbers keep their digits. A POST over `max_req_body_size` gets 503 even without `variables` |
| threat-protection | ✅ | FuseOne's own (wave 2): body size, SQL injection and XSS patterns in query arguments, headers (opt-in) and body, JSON depth, array length, object entries and string length; reject or log |
| client-cert | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's certificate policies: the client's certificate from the handshake, a proxy's header or the body, chained to `ca`, valid, allowed and blocked CNs, the CN matched with a variable or a body field, revocation by CRL or OCSP (cached), tokens bound to it (RFC 8705 `cnf.x5t#S256`); see below |
| data-masking | ✅ | FuseOne's own (wave 2): JSON response fields by `$.a.b` / `$.list[*].c` paths, `$[*]` / `$[*].c` for a top-level array; full, partial, hash, email and phone strategies; content_types, debug bypass header; gzip, deflate and brotli bodies decoded and masked, other encodings refused with 502, a body that fails to decode not sent; `max_body_size` (64 MiB, the most) |
| hmac-signature | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's HMAC signature policy: webhook bodies signed with a shared secret; `plain` (header, prefix, SHA-1/256/384/512, hex/base64/base64url) or the `github`, `stripe`, `slack` and `shopify` schemes; timestamps of Stripe and Slack checked against replays; several secrets while one is rotated; see below |
| http-callout | ✅ | FuseOne's own (wave 2): calls a service (`$var` in uri, headers and body), copies JSON fields of the answer into request headers (`extract`) or context variables (`variables`); ignore errors, exit_on_error (with an `error_condition`, and `ignore_timeouts`) or exit_on_status; fire_and_forget; cache_ttl; the Lua plugin's private-IPv4 SSRF check; an event per call (see below) |
| rest-to-soap, xml-json | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's REST to SOAP and XML to JSON policies: a SOAP envelope rendered from the JSON body and the gateway's variables (XML-escaped), SOAP 1.1 or 1.2 headers; XML answers as JSON (attributes `@name`, repeats as lists, values as text), the envelope's Body only, faults with their own status, no entity expansion; see below |
| script | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's Groovy/JavaScript policies: JavaScript (QuickJS) run on the request, the answer's headers, its body and after it; reads the gateway's variables, sets headers, path, status and `$ctx_` variables, or answers; time, memory and stack limits, no I/O; fails closed (see below) |
| client-ip-allowlist | ✅ | FuseOne's own (fuseone-gw only), after Gravitee's client IP allowlist: the source IPs and networks each OAuth2 client may call from; the client from oidc-jwt's token, the consumer, a variable, or the token request itself on an authorization server's `/token` route (Basic, form `client_id` and `client_assertion` must agree; ambiguous requests refused); unknown clients denied or allowed (see below) |
| api-composition | ✅ | FuseOne's own (wave 2): answers from calls to other services, in sequence (`$ctx.<key>` reads what earlier steps stored) or in parallel; extract, on_error skip/abort/fallback, response_template re-encoded as APISIX's cjson writes JSON; services' certificates checked (public roots and name) unless `ssl_verify: false` (the Lua plugin never checked them); the Lua plugin's private-IPv4 SSRF check |
| opentelemetry | ✅ | FuseOne's patched plugin: server span, W3C trace context in and upstream, the four samplers, `trace_id_source`, `set_ngx_var`, additional and header attributes, OTLP/HTTP export with the collector of the plugin's metadata; `fuseone.*` times |
| fuseone-timing | ✅ | FuseOne's own (wave 2): phase and per-plugin times for opentelemetry's span (the backend's trace view) |
| ai-proxy, ai-proxy-multi | ✅ | OpenAI, OpenAI-compatible (vLLM, Ollama...), DeepSeek, OpenRouter, AI/ML API, Azure OpenAI, Anthropic, Gemini, Vertex AI (`provider_conf`, service-account tokens from `auth.gcp` or `GCP_SERVICE_ACCOUNT`, cached) and Bedrock (Converse and ConverseStream, SigV4 from `auth.aws`, AWS event streams relayed as they come), for OpenAI chat, embeddings, Anthropic messages and passthrough clients; Anthropic clients on OpenAI-chat providers and OpenAI embeddings on Vertex AI converted both ways, streams included; options, `override` (endpoint, `llm_options.max_tokens`, `request_body`), auth headers and query; plain answers relayed whole, SSE streams event by event; 429/5xx relayed; token usage, `llm_*` variables and token metrics; multi: priorities, weighted round robin or consistent hashing, fallback on 429, 5xx, listed statuses or spent token budgets, max_retries, retry_on_failure_within_ms, instance health `checks` (unhealthy instances skipped), and the semantic balancer (each prompt to the instance whose `examples` it resembles most, by OpenAI or Azure OpenAI embeddings: thresholds, fallback, debugging headers). Routes with them need no upstream |
| ai-rate-limiting | ✅ | token budgets checked before the call and charged after it: route-wide `limit`, per `instances` or per `rules` keys; total, prompt or completion tokens or a `cost_expr` over the provider's usage; local, redis, redis-cluster and redis-sentinel counters (limit-count's) |
| ai-prompt-guard, ai-prompt-decorator, ai-prompt-template | ✅ | allow and deny patterns on the last user message or the whole history (fail_mode for other requests); messages added before and after; templates with lua-resty-template's value tags (`{{ }}` escaped, `{* *}` raw, `_escape_json`, `_escape_xml`) |
| ai-request-rewrite | ✅ | the request body sent to a model with `prompt` as its instructions, and the model's answer sent on as the new body (any ai-proxy provider, `override.endpoint`, auth headers and query, `options`, timeout) |
| ai-cache | ✅ | answers from Redis without calling the model: the exact layer (prompt, parameters, instance; scoped by route, consumer and variables) and the semantic layer (OpenAI or Azure OpenAI embeddings, Redis 8 / Redis Stack vector search, threshold, `match` window, context partitions, copied back to the exact layer); plain and complete SSE answers kept, the size limit, `bypass_on`, `X-AI-Cache-Status`/`-Age`/`-Similarity`; Redis and embedding failures count as misses |
| ai-rag | ✅ | the client's `ai_rag` turned into Azure OpenAI embeddings and an Azure AI Search query, whose answer joins the conversation as a user message; service errors relayed |
| ai-lakera-guard | ✅ | Lakera Guard scans of the prompt, the answer or both (`project_id`, breakdown), block or alert, `fail_open`, `fail_mode`; refusals shaped as the client's protocol (OpenAI chat or Responses, Anthropic, plain or streamed); streamed answers held and scanned at their end |
| ai-aws-content-moderation | ✅ | Amazon Comprehend DetectToxicContent (SigV4 from `comprehend` credentials or the endpoint), per-category and overall thresholds on the request (roles, last or all messages) and the answer, `final_packet` or `realtime` checks of streams, `risk_level` in the stream |
| ai-aliyun-content-moderation | ✅ | Aliyun TextModerationPlus (signed RPC calls), `risk_level_bar`, request and answer checks, the provider's advice or `deny_message` as the refusal, `final_packet` or `realtime` checks of streams |
| proxy-cache | ✅ | both strategies, in the zones of `--proxy-cache` (APISIX's `proxy_cache` block; its defaults `disk_cache_one` and `memory_cache`). memory: APISIX's Lua cache (an LRU zone bounded by `memory_size`), `cache_control` (no-cache, no-store, max-age, max-stale, min-fresh, only-if-cached), Vary variants, PURGE of every variant, `Age`, Set-Cookie and private answers refused, `max_resp_body_size`. disk: nginx's `proxy_cache` (files under `disk_path` with its `levels`, `disk_size` and a day's inactivity honored, kept across restarts), freshness from X-Accel-Expires, Cache-Control, Expires or `cache_ttl`, HEAD fetched as GET, bypassed answers stored, PURGE. Both: `cache_key`, `cache_bypass`, `no_cache` (`$var`s), `consumer_isolation`, `hide_cache_headers`, `Apisix-Cache-Status` |
| graphql-proxy-cache | ✅ | GraphQL queries from GET `query` or POST (`application/json`, `application/graphql`) parsed by a port of the grammar APISIX uses (graphql-lua's), with its limits; mutations bypass the cache; keyed by route, consumer or client address and the whole body; both strategies and zones of proxy-cache, `cache_ttl`, `consumer_isolation`, `cache_set_cookie`; `Apisix-Cache-Status` and `Apisix-Cache-Key`; the purge API through public-api |
| grpc-transcode | ✅ | JSON, form or query requests to unary gRPC methods and JSON answers; `protos` as `.proto` source or base64 descriptor sets, compiled in Rust; lua-protobuf's coercions and `pb_option`, cjson's output, `deadline` (`grpc-timeout`), gRPC statuses as HTTP ones, `show_status_in_body` with `status_detail_type`, `max_resp_body_size`, grpc-web answers (`X-Grpc-Web`) not unframed. See [gRPC transcoding](#grpc-transcoding) |
| grpc-web | ✅ | binary and text (base64) requests to grpc/grpcs upstreams, the route's `/*` segment as the gRPC path; unary calls and server streams relayed as they come, trailers as the last frame (or in the headers of trailers-only answers); preflight, CORS headers (left to `cors` when it allowed the origin), `cors_allow_headers`, `max_req_body_size`. See [gRPC-Web](#grpc-web) |
| public-api | ✅ | serves graphql-proxy-cache's purge API (`PURGE /apisix/plugin/graphql-proxy-cache/<strategy>/<route_id>/<key>`), at the request's path or `uri`; anything else answers 404 |
| prometheus, zipkin | ⏭️ | ignored: the gateway has its own metrics |
| everything else | ❌ | route answers 503 |

**Upgrading clickhouse-logger.** Check every enabled instance before upgrading.
A missing, empty or invalid `logtable` makes the affected route return HTTP 503.
Supply one table name, optionally qualified by a database. For example, use
`access_logs`, `stats.access_logs` or `"stats"."access logs"`. Quote each part
separately if it contains spaces or dots. Escapes and control characters are
unsupported. The console's example is a placeholder. Set the actual table in
the saved configuration.

`bench/conformance.py` sends the same requests to APISIX and fuseone-gw and compares
status, bodies and the headers that matter (auth, location, CORS, content type,
request id, cookies) and, for plugins that rewrite them, the bodies of proxied responses:
1404/1404 identical (TCP and UDP through both stream proxies against a line echo: a held connection, a server that speaks first, ip-restriction both ways, limit-conn, a retry past a dead node, a service's upstream and plugins, a client no route takes; TLS on stream ports: terminated by SNI, an unknown SNI, none (the fallback), plain clients, passthrough to a TLS node, and a port doing both by route; UDP datagrams, a session per client, many answers to one datagram, ip-restriction, an upstream without a scheme; mqtt-proxy with a chash upstream on `mqtt_client_id`: 16 clients by id on MQTT 3.1.1 and 5, a client kept, an empty client id, another level, another protocol name, not MQTT; traffic-split on stream routes: connections shared by weight with another upstream, a rule matched by `server_port`; syslog to a server that records each line: a custom format over UDP, the full entry over TCP on a kept connection, short lines held in the buffer, a stream connection proxied and one refused; chash on HTTP routes over three nodes by address: by header, cookie, argument, `vars_combinations`, `uri`, and a missing key (the client's address); proxy-mirror on gRPC routes: gRPC copies of grpc-web and grpc-transcode calls received by an HTTP/2 sink and compared (path, headers, body), and the mixes nginx cannot send; grpc-web over grpcbin: unary calls and server streams, binary and text, statuses in trailers and in headers, preflights, CORS with and without the cors plugin, refusals, an auth plugin's and a dead upstream's answers; grpc-transcode over grpcbin: queries, forms, JSON bodies through every method, 15 fields given 24 kinds of values each, the `pb_option` sets, maps, a proto2 descriptor set, statuses mapped and shown in the body, a missing method or proto; gRPC through both gateways with grpcurl: reflection, unary calls, streams from the server, from the client and both ways, statuses, metadata, a 300 KB message, key-auth, ip-restriction and proxy-rewrite on gRPC routes, grpcs upstreams, a node down, a retry past a dead node, pass_host node and rewrite, the TLS listener, and a gRPC route called over HTTP/1.1; graphql-proxy-cache in memory and on disk: GET and POST queries, variables, fragments, mutations, statuses, cookies, the request errors and nesting limits, and the purge API with each gateway's own keys; proxy-cache in memory and on disk: hits, statuses, methods, HEAD, Vary variants, Cache-Control both ways, Expires, X-Accel-Expires, cookies, bypass and no_cache, size limit, consumers, PURGE and expiry; health checks and retries against nginx nodes that pass or fail their probe and their traffic, active, tcp, passive, all down and an unprobed interval, ai-proxy-multi instance checks with auth on the probe, and the semantic balancer against stand-in embeddings; request bodies from 64 KiB to 3 MiB read by the plugins and sent on, checked by length and digest; the AI plugins against a stand-in provider (`bench/fakellm.py`: OpenAI, Azure, Anthropic, Gemini, Vertex AI (token endpoint and `:predict`) and Bedrock (checking the SigV4 signatures, plain and event-stream answers) APIs, plain and streamed, with an echo of the request each gateway sent; the Anthropic and Vertex converters both ways), fallbacks, token budgets, prompt plugins, ai-request-rewrite and the guards (stand-in Lakera, Comprehend with SigV4 checked and Aliyun with its signature checked, plain and streamed answers, converted streams too), ai-cache against Redis 8 (misses, hits, streams, bypass, size limit, Redis down, semantic hits through fakellm's embeddings) and ai-rag against stand-in Azure services included; request paths with traversal and encoding variations, route parameters, proxy-rewrite of decoded paths; http, tcp, udp, syslog, file, Elasticsearch, ClickHouse, SkyWalking, SLS, Kafka and RocketMQ log entries included; secret references in Vault, AWS Secrets Manager (a stand-in that checks the SigV4 signatures), GCP Secret Manager (a stand-in) and the environment; openid-connect against a stand-in provider in `bench/logsink.py`, with the introspection requests it gets compared too; opa against OPA, ldap-auth against OpenLDAP (ldap and ldaps) and authz-keycloak against Keycloak 26 with an imported realm (`bench/keycloak/`); limit-count against Redis, a one-node Redis Cluster and Redis Sentinel; oidc-jwt, which APISIX lacks, checked against Keycloak's own tokens on fuseone-gw alone (a no-op stub in `bench/stubs/` lets APISIX's Admin API store its routes); FuseOne's GraphQL plugins, loaded into the bench APISIX from `custom-plugins/`, with 200 random queries scanned alike), plus csrf tokens issued by each gateway accepted by the other.

Plugins that read the request body (request-validation with a `body_schema`, hmac-auth with
`validate_request_body`, forward-auth with `request_method: POST`) get it before any plugin runs,
up to the plugin's own limit (a body declared larger is not read: the plugin decides, and
what it lets through is proxied as it arrives). Upstream failures answer nginx's
error pages (502, 504) and run the response phases, as in APISIX.

### geoip-restriction

Who may call by where they are (ported from Gravitee's GeoIP filtering). The gateway
reads a MaxMind database (GeoLite2 or GeoIP2, City or Country) from one of two places.
None ships with the gateway: it is downloaded under MaxMind's licence.

- **From the control plane** (default with `--control-plane`). Under **Settings → GeoIP
  database**, the console stores a MaxMind account ID and license key (sealed with
  `GATEWAY_CONFIG_KEY`), an edition and how often to check. The control plane checks
  MaxMind on that schedule (one replica per interval). It downloads the archive only when
  MaxMind has a new release, verifies MaxMind's SHA-256, and keeps the `.mmdb` in
  Postgres. Data planes get it over a `WatchGeoip` stream, in 1 MiB chunks, and only when
  they lack it. Each data plane checks the size, the SHA-256 and that the file opens,
  installs it, and keeps it beside the config cache (`cache.json` → `cache.geoip.mmdb`)
  so a restart without the control plane still has it. A database that fails any check
  is refused; the one in use stays. Data planes report the database they use (type,
  build time, SHA-256), and the console's data planes page shows which ones are behind.
  Routes with `geoip-restriction` are built again when the first database arrives. The
  control plane's `serve` takes `--geoip-download-url` (`GEOIP_DOWNLOAD_URL`, for a
  mirror) and `--geoip-check-every` (10m).
- **A file of its own**: `--geoip-database` (`FUSEONE_GW_GEOIP_DATABASE`), which wins
  over the control plane's (`geoipupdate` keeps it current). The file is held in memory
  and read again when it changes (its modification time, size, inode or change time),
  checked every minute. A file that cannot be read keeps the one in use and is tried
  again each minute until a good one replaces it.

Reloads, from either place, are counted in `fuseone_gw_geoip_reload_total{outcome}`.

```json
{"geoip-restriction": {
  "allow": [{"country": "BR"}, {"continent": "EU"},
            {"latitude": -23.55, "longitude": -46.63, "distance": 50000}],
  "deny": [{"country": "PT"}],
  "fail_on_unknown": true
}}
```

- A rule is a `country` (ISO 3166 alpha-2), a `continent` (`AF`, `AN`, `AS`, `EU`,
  `NA`, `OC`, `SA`) or a circle: `latitude`, `longitude` and `distance` in meters
  (haversine). Records without a location (Country databases) are in no circle.
- A client in a `deny` rule is refused; with `allow` rules, so is a client in none of
  them. At least one list is needed.
- Clients the database does not know, private addresses among them, are refused
  (`GEOIP_FILTERING_UNKNOWN`) unless `fail_on_unknown` is false.
- Refusals answer `rejected_code` (403) with `{"message": rejected_msg, "error_key":
  "GEOIP_FILTERING_INVALID" | "GEOIP_FILTERING_UNKNOWN"}`, are logged (target
  `fuseone_gw::geoip_restriction`) and counted in `fuseone_gw_geoip_restriction_total`.
- The address is the client's as the gateway sees it, `remote_addr` after real-ip
  (behind a load balancer or CDN, put real-ip on the route). IPv4-mapped addresses are
  looked up as IPv4.
- A route with the plugin on a gateway without a database is not served (503).

With a database, every plugin that takes variables can read `$geoip_country_code`,
`$geoip_country_name`, `$geoip_continent_code`, `$geoip_continent_name`,
`$geoip_region_code`, `$geoip_region_name`, `$geoip_city_name`, `$geoip_postal_code`,
`$geoip_time_zone`, `$geoip_latitude` and `$geoip_longitude` (names in English), looked up
once per request: in headers (response-rewrite), log formats, limit-count keys or
traffic-split matches.

### http-callout

Beyond the Lua plugin's settings (ported from FuseOne's Gravitee callout policy):

| Setting | |
|---|---|
| `error_condition` | with `exit_on_error`: a `vars` expression on the answer, true to refuse the request (else any status ≥ 400 refuses it). It reads `callout_status`, `callout_body`, `callout_http_<header>`, a JSONPath of the JSON answer (`$.decision`), and the request's variables. Not with `exit_on_status` |
| `ignore_timeouts` | with `exit_on_error`: a connect or read timeout lets the request through; other failures still refuse it |
| `variables` | `[{"name": "risk", "source": "$.score"}]`: fields of the JSON answer kept for the plugins after it, as `$ctx_risk` (response-rewrite's headers, for one) |
| `phase` | `request` (the default): before proxying. `response`: once the upstream (or a plugin) answered, before the answer goes out; the templates and the condition read the answer's `$status`, `$upstream_http_<h>` and `$sent_http_<h>`, a refusal replaces the answer (its status, `error_message` as the body), and `extract` sets response headers. `log`: after the answer was sent, in the background, with the log phase's variables and `$response_body`; it cannot refuse nor set anything (`exit_on_*`, `error_condition`, `extract` and `variables` are refused) |
| `max_body_size` | 65536: bytes of the bodies a template sends. `$request_body` in the request phase reads the body before the plugins run (up to this size); in the log phase it and `$response_body` are copies the proxy keeps as they stream (a gzip answer decoded) |

```json
"http-callout": {
  "uri": "https://risk.internal/check?client=$consumer_name",
  "exit_on_error": true, "ignore_timeouts": true,
  "error_status": 403, "error_message": "denied",
  "error_condition": ["OR", ["$.decision", "==", "deny"], ["callout_status", ">=", 500]],
  "variables": [{"name": "risk_code", "source": "$.code"}]
}
```

The response body goes out as it streams, after the answer's headers: a callout cannot
read it and still refuse the answer (FuseOne's Gravitee policy could, holding the whole
answer back), so the body is sent in the `log` phase, after the answer.

Each call leaves an event, so a request let through by a failed call, or refused by an
answer, can be explained later:

- `ok`: an answer the rules let through (its `status`, `cached` when from the cache);
- `rejected`: the request was answered `rejected_with`, and `body` keeps the first 256
  characters of the answer, its spaces collapsed (why the client was denied);
- `failed`: no answer (`error`, `timeout`), and the request was answered;
- `failed_ignored`: no answer, and `swallowed_by` (`exit_on_error`, `exit_on_status`,
  `ignore_timeouts`, `fire_and_forget`) let the request through as if approved;
- `dispatched`: sent in the background by `fire_and_forget`.

Every event carries `url` (the configured one, without its query, fragment and
credentials, which may hold secrets) and `duration_ms`. They go to the request's log store
record (`callouts`, and the `callout` query), to one JSON line each on the
`fuseone_gw::callout` log target (with the route, service, method, path and consumer;
`ok` and `dispatched` at debug, `rejected` at info, failures at warn: set
`RUST_LOG=info,fuseone_gw::callout=debug` to see every call), and to
`fuseone_gw_callout_total{route,outcome}` and
`fuseone_gw_callout_duration_seconds{route}`. A call in the background is counted and
logged when it ends.

### client-ip-allowlist

The source addresses each OAuth2 client may call from (ported from FuseOne's
Gravitee policy). The address is the client's as the gateway sees it, `remote_addr`
after real-ip: put real-ip on the route to read a load balancer's header, never the
header itself. An IPv4-mapped address (`::ffff:10.0.0.1`) matches IPv4 rules.

```json
{"client-ip-allowlist": {
  "client_id_source": "oauth",
  "rules": [
    {"client_id": "app-a", "ips": "10.0.0.1, 200.10.0.0/24, 2001:db8::/32"},
    {"client_id": "app-b", "ips": ["172.16.0.0/12"]}
  ],
  "unknown_client_action": "deny"
}}
```

| Setting | Default | |
| --- | --- | --- |
| `client_id_source` | `oauth` | `oauth`: the client id oidc-jwt read from the token it validated (`$ctx_oauth_client_id`: the id that named the consumer, else the claim's only value); `consumer`: the consumer's username; `var`: the variable `client_id_var`; `token_request`: see below |
| `client_id_var` | | for `var`, e.g. `http_x_client_id` or `ctx_tenant` |
| `rules[]` | | `client_id` and `ips`: a list, or one string separated by commas, semicolons or spaces |
| `unknown_client_action` | `deny` | `deny`: only registered clients pass; `allow`: the rules bind only the registered ones |
| `rejected_code` | `403` | for forbidden, unknown and mismatched clients |
| `max_body_size` | `16384` | `token_request` only: larger bodies answer 413 |

Rows of the same client add up. A client with no address is denied everything; an entry
that is not an address or network refuses the configuration (Gravitee ignored it and
logged). Registered ids are trimmed; request ids never are, and case matters.

With `token_request` the plugin goes on the route of the authorization server's token
endpoint (Keycloak's `/realms/<realm>/protocol/openid-connect/token`), and only there:
every request without a supported grant answers 400, so a route that also covers
introspection, revocation or logout would break them. The client id is read from
`Authorization: Basic`, the form's `client_id` and the `iss` and `sub` of a
`client_assertion` (its signature is the server's to check), and the request passes only
when the server cannot read it as another client:

- grants: `client_credentials`, `authorization_code`, `refresh_token`, `password`,
  token-exchange, device_code and CIBA. Others, or none, answer 400 (Keycloak's
  `uma-ticket` names the client by the Bearer, and would ignore the form's `client_id`);
- Basic, form and assertion naming different clients: `CLIENT_ID_MISMATCH`;
- a Basic client id with `%` or `+` (Keycloak versions differ on decoding it), a Basic
  without `:` or not base64, more than one Authorization header, a repeated
  `client_id`, `client_assertion` or `grant_type`, a bad `%` escape, an unreadable
  assertion, or a client parameter (`client_id`, `client_secret`, `client_assertion*`,
  `grant_type`) in the query string: 400. Field names are decoded (`client%5Fid` is
  `client_id`);
- `OPTIONS` (the CORS preflight) goes on.

Refusals answer `{"message": ..., "error_key": ...}`:

| `error_key` | Status | When |
| --- | --- | --- |
| `CLIENT_IP_ALLOWLIST_FORBIDDEN` | `rejected_code` | a registered client from an address not in its rule |
| `CLIENT_IP_ALLOWLIST_UNKNOWN_CLIENT` | `rejected_code` | an unregistered client, with `deny` |
| `CLIENT_IP_ALLOWLIST_CLIENT_ID_MISMATCH` | `rejected_code` | a token request naming two clients |
| `CLIENT_IP_ALLOWLIST_NO_CLIENT_ID` | 401 | no client id (with `oauth`: the plugin without oidc-jwt before it) |
| `CLIENT_IP_ALLOWLIST_UNSUPPORTED_GRANT` | 400 | a token request without a supported grant |
| `CLIENT_IP_ALLOWLIST_INVALID_REQUEST` | 400 | an ambiguous token request |
| `CLIENT_IP_ALLOWLIST_BODY_TOO_LARGE` | 413 | a token request over `max_body_size` |

The client is left in `$ctx_client_ip_allowlist_client_id` and its address in
`$ctx_client_ip_allowlist_client_ip`; each refusal is logged (target
`fuseone_gw::client_ip_allowlist`) and counted in `fuseone_gw_client_ip_allowlist_total`
by route and outcome. The rules are compiled once per configuration: a request costs a
map lookup and a few comparisons, and nothing is ever resolved by DNS.
### hmac-signature

Checks a webhook's signature: the HMAC its sender computed over the body with a secret
both share. Ported from FuseOne's Gravitee policy, with the common senders' schemes:

| `scheme` | Header (default) | Signed | Signature |
|---|---|---|---|
| `plain` | `x-signature` | the body | `prefix` + `encoding` of the `algorithm` HMAC |
| `github` | `x-hub-signature-256` | the body | `sha256=<hex>`, SHA-256 |
| `stripe` | `stripe-signature` | `<t>.<body>` | `t=<unix>,v1=<hex>` (several `v1` while Stripe rolls a secret), SHA-256 |
| `slack` | `x-slack-signature` | `v0:<timestamp>:<body>` | `v0=<hex>`, SHA-256; the timestamp in `x-slack-request-timestamp` |
| `shopify` | `x-shopify-hmac-sha256` | the body | base64, SHA-256 |

| Setting | |
|---|---|
| `secret`, `secrets` | the shared secret, or several (a new and an old one while it is rotated): any of them signs. `$secret://` and `$env://` references work as elsewhere; one that could not be resolved makes the route fail to load (never a key) |
| `header` | the scheme's |
| `algorithm` | `plain` only: `sha1`, `sha256` (default), `sha384`, `sha512` |
| `encoding` | `plain` only: `hex` (default, any case), `base64`, `base64url` |
| `prefix` | `plain` only: text before the signature (`sha1=`) |
| `tolerance` | 300: seconds a Stripe or Slack timestamp may be from now (0: not checked) |
| `max_body_size` | 1 MiB: a larger body is answered 413, not signed in part |
| `rejected_code`, `rejected_msg` | 401, `Invalid signature` |

Gravitee's defaults were `X-Front-Signature`, SHA-1 and base64:
`{"secret": "...", "header": "X-Front-Signature", "algorithm": "sha1", "encoding": "base64"}`.
Signatures are compared in constant time, every secret against every signature given.
Priority 2540, with the auth plugins. Refusals log a JSON line at warn on
`fuseone_gw::hmac_signature`; `fuseone_gw_hmac_signature_total{route,outcome}` counts
`ok`, `missing`, `malformed`, `invalid`, `stale` and `too_large`.

### client-cert

Checks the client's certificate per route, ported from FuseOne's Gravitee policies
(certificate authority, revocation, thumbprint) and joined into one plugin:

```json
"client-cert": {
  "ca": "-----BEGIN CERTIFICATE-----...",
  "allowed_cn": ["acme", "globex"],
  "revocation": {"mode": "ocsp", "allowed_hosts": ["pki.example.com"]},
  "token_binding": {}
}
```

| Setting | |
|---|---|
| `source` | `tls` (the default): the handshake's certificate, which the `ssls` entry's `client` asked for. `header`: one a proxy in front sends (Cloudflare, a load balancer ending TLS). `body`: a string field of the JSON body |
| `header` | `ssl-client-cert`, as ingress-nginx sends it (`auth-tls-pass-certificate-to-upstream`): URL-encoded PEM (nginx's `$ssl_client_escaped_cert`), PEM, base64 DER (Cloudflare's `cf-client-cert-der-base64`), or Envoy's `x-forwarded-client-cert` (the `Chain`, else `Cert`, of its last element); a PEM chain brings its intermediates |
| `trusted_addresses` | with `header`: the peers (CIDRs) whose header is believed (the ingress pods, Cloudflare's ranges); others are refused. The direct peer, never an address real-ip took from a header. Set it: anyone reaching the gateway past the proxy could send the header |
| `body_field` | with `body`: `certificate` |
| `ca` | the authorities to chain to (PEM bundle). Required with `header` and `body`; with `tls`, left out, the handshake's check (and its CAs) is relied on |
| `required` | true: no certificate is refused; false: requests without one go on, those with one are checked |
| `check_validity` | true: expired and not yet valid certificates are refused |
| `allowed_cn`, `blocked_cn` | CNs let through and refused |
| `cn_first_label` | false: compare only the CN's first label (`acme` of `acme.devices.example`) |
| `cn_match` | `{"var": "consumer_name"}` (any variable) or `{"body_field": "username"}`: the CN must equal it |
| `revocation` | `mode` `crl` (default) or `ocsp`; `endpoints` tried first, then (`use_certificate_endpoints`, true) the certificate's CRL distribution points or OCSP responders; `allowed_hosts` (exact or parent domains) bounds what may be called; `connect_timeout_ms` 2000, `timeout_ms` 5000, `max_bytes` 16 MiB, `tls_verify` true; `cache_ttl` 3600 s (0: no cache); `on_unavailable` `fail` (default) or `pass` |
| `token_binding` | `{"header": "authorization"}`: the access token (`Bearer` JWT) must carry the certificate's `cnf.x5t#S256` (RFC 8705), or a top-level `x5t#S256` |
| `rejected_code`, `rejected_msg` | 401, `Client certificate refused` |
| `max_body_size` | 65536: bytes of the body read for `body` and `cn_match.body_field`; a larger body answers 413 |

- The CRL must be the issuer's, signed by it and before its `nextUpdate`; an OCSP answer
  must be signed by the CA (or a responder it certified), name the certificate and be
  current. Endpoints written in a certificate are only called once the certificate
  chained to `ca`. Either is kept until the earlier of `cache_ttl` and its `nextUpdate`, in
  a cache of the process (64 MiB; CRLs over 8 MiB are fetched each time), and concurrent
  misses share one fetch. An OCSP answer without `nextUpdate` is not kept.
- The token itself is not verified here: the route's auth plugin (jwt-auth, oidc-jwt,
  openid-connect) does, so put one on the route with `token_binding`.
- Accepted certificates leave `$ctx_client_cert_cn`, `$ctx_client_cert_dn`,
  `$ctx_client_cert_serial` and `$ctx_client_cert_x5t_s256` for the plugins after it.
- Priority 2620 in the access phase, after rewrite-phase authentication.
  Refusals log one JSON line at warn on
  `fuseone_gw::client_cert` (route, outcome, CN, client address);
  `fuseone_gw_client_cert_total{route,outcome}` counts `ok`, `missing`, `invalid`,
  `untrusted_source`, `untrusted`, `expired`, `blocked`, `mismatch`, `revoked`,
  `revocation_unavailable` and `unbound`, and
  `fuseone_gw_revocation_fetch_total{mode,source}` the CRL and OCSP answers `fetched`,
  `cached` or `failed`.

Changes from the Gravitee policies: the whole chain is checked (they checked the
signature of the bundle's first certificate only); the CRL signature is always checked;
the token's thumbprint is read as base64url; blocked CNs are refused whether or not the
body names a user.

### script

JavaScript for the logic a setting cannot express, run by QuickJS (QuickJS-ng through
rquickjs) inside the gateway. The script declares the phases it wants as functions:

```js
function request(r) {
  if (r.header("x-tenant") === undefined) return r.respond(400, { error: "tenant" });
  r.setHeader("x-route", r.routeId);
  r.setVar("tier", r.consumer === "acme" ? "gold" : "free");   // $ctx_tier
}
function response(r) { if (r.status >= 500) r.setHeader("retry-after", "5"); }
function body(r, text) { const o = JSON.parse(text); delete o.internal; return JSON.stringify(o); }
function log(r) { if (r.status >= 400) r.log("refused", r.path, r.status); }
```

| Phase | Runs | Can |
|---|---|---|
| `request` | before proxying | read the request (and its body with `read_request_body`), `setHeader`/`removeHeader` (request headers), `setPath` (the query kept unless the new path has one), `setVar`, `respond` |
| `response` | once the upstream (or a plugin) answered, before the answer goes out | read `status` and `responseHeader`, set and remove response headers, `setStatus`, `respond` (replaces the answer) |
| `body` | on the whole answer body (a gzip answer decoded and sent plain), up to `max_body_size` | return the new body (nothing returned keeps it); the status and headers were sent already |
| `log` | after the answer was sent | read everything, `log` |

`r` reads `method`, `path`, `query`, `host`, `clientIp`, `routeId`, `serviceId`,
`consumer`, `status`, `body`, and `var(name)`, `arg(name)`, `cookie(name)`,
`header(name)`, `responseHeader(name)`: any gateway variable (`$ctx_<name>` of an
http-callout's `variables` included). `respond(status, body, headers)` sends a string as
it is and anything else as JSON. A script that answers in `request` skips its own
`response` and `body`.

| Setting | |
|---|---|
| `source` | the script (required) |
| `timeout_ms` | 10 (1–1000): time of one call; past it the call is stopped |
| `memory_limit_mb` | 16 (1–256): the engine's heap (plus a 512 KiB stack) |
| `max_body_size` | 1048576 (up to 10 MiB): bytes of the answer the `body` phase holds; past it the body is cut |
| `read_request_body` | false: `r.body` in `request` (up to `max_body_size`) |
| `on_error` | `fail` (the default): a thrown error, a timeout or the memory limit answers 500 `script failed` (in `body`, the body becomes that message: the status was sent). `continue`: the request goes on as if the script had not run |

Each worker thread compiles the script once and keeps its engine (globals set in one
call can be seen by the next calls on that thread, never by other threads: do not keep
state there). An engine stopped by the time or memory limit is dropped and compiled again.
Scripts get no network, file or timer APIs, and their changes are applied after they
return. Priority 400: after the auth plugins, proxy-rewrite and http-callout (405), so its
`variables` are there.

Errors log on the `fuseone_gw::script` target; `fuseone_gw_script_total{route,phase,outcome}`
(`ok`, `responded`, `error`, `timeout`, `memory`) and
`fuseone_gw_script_duration_seconds{route,phase}` count them. In release builds
(`examples/script_bench.rs`), a call costs about 2 µs empty, 6.5 µs reading three
variables and setting a header, 7.5 µs answering JSON, and 63 µs rewriting a 1.2 KB JSON
body (most of it QuickJS's JSON parse and stringify).

### rest-to-soap and xml-json

A SOAP service published as a JSON API, after Gravitee's REST to SOAP and XML to JSON
policies: `rest-to-soap` sends the upstream a SOAP call in place of the request, and
`xml-json` turns the XML answer into JSON.

```json
"rest-to-soap": {
  "envelope": "<soap:Envelope xmlns:soap='http://schemas.xmlsoap.org/soap/envelope/'><soap:Body><GetUser xmlns='urn:users'><id>${$.id}</id><tenant>$http_x_tenant</tenant></GetUser></soap:Body></soap:Envelope>",
  "soap_action": "urn:users/GetUser"
},
"xml-json": {"unwrap_envelope": true}
```

The envelope (and `soap_action`) is a template:

- `${$.a.b}`, `${$.items[0].sku}` and `${$['a b']}` read the JSON request body;
- `$name`, `${name}` and `${name ?? default}` read the gateway's variables (`$arg_id`,
  `$http_x_tenant`, `$ctx_<name>` of http-callout or script);
- `$$` writes a dollar sign;
- Gravitee's `{#jsonPath(#request.content, '$.a')}` is read as `${$.a}`. Its other
  expressions are refused when the configuration loads.

Values are XML-escaped, tabs and line ends as character references, so they survive in
attributes too. A value with a character XML cannot carry answers 400. Strings are
written as they are, numbers with their digits, `null` and missing fields as nothing (or
the default), objects and lists as JSON. Defaults are written as the template has them.

The upstream receives:

- a POST with the envelope as its body;
- SOAP 1.1: `text/xml; charset=...` and `SOAPAction: "..."`;
- SOAP 1.2: `application/soap+xml; charset=...; action="..."`.

The client's `SOAPAction` and `Content-Encoding` are not sent. Its query string is not
sent either, unless `preserve_query` is on.

The body is read whole: over `max_body_size` it answers 413. It is decoded as JSON only
when the template reads it; a missing body, or one that is not JSON, then answers 400.
An action that is not printable ASCII, or holds `"` or `\`, answers 400.

The body read is the one earlier plugins left: request-validation's validated JSON, or a
script's. Priority 395: after http-callout (405) and script (400).

| rest-to-soap | |
|---|---|
| `envelope` | the envelope template (required) |
| `soap_version` | `1.1` (the default) or `1.2` |
| `soap_action` | the action template; none sent without it |
| `charset` | Only `utf-8` (case-insensitive). Use UTF-8 in the XML declaration too. |
| `preserve_query` | false: send the request's query string |
| `escape` | true: XML-escape values. Off, a client can add elements to the envelope |
| `max_body_size` | 1048576 (up to 64 MiB) |

`xml-json` converts answers whose Content-Type is `text/xml`, `application/xml` or a
`+xml` type, and sends them as `application/json`:

- The document becomes `{"<root>": ...}`.
- An element with neither attributes nor child elements is its text, trimmed.
- Any other element is an object: attributes as `@name`, child elements by name (a list
  when a name repeats), text as `#text` (a list when child elements split it).
- Values stay strings: `0042` stays `"0042"`.
- `strip_namespaces` (on by default) drops prefixes and the `xmlns` attributes.
- `unwrap_envelope` answers with the content of the envelope's `Body`. A document that
  is not an envelope is converted whole.

Only UTF-8 documents are read, and only XML's predefined entities and character
references: a document type's own entities are refused, never expanded. Text and
attribute values hold only the characters XML 1.0 allows, whether written as they are or
as references (`&#1;` is refused). Elements nest 128 deep at most. A compressed
answer is decoded first (gzip, deflate, br).

The converter checks only some XML rules. For example, it converts `<1bad/>` even
though an element name cannot start with a digit.

The status is chosen with the headers, before the body is read:

- An XML answer with status 500 (a SOAP fault) gets `fault_status`: 502 by default,
  200 to 599.
- If conversion fails, the response keeps the status chosen above, with
  `{"error_msg": "the upstream's answer is not valid XML: ..."}` as its body, and a
  warning in the log.
- An answer over `max_body_size` (8 MiB by default, up to 64 MiB, counted after
  decompression) reaches the client with an empty body.
- HEAD requests and 204 and 304 answers are not touched.

Priority 450: script's `body` phase (400) and data-masking (110) see the JSON.

## Deliberate differences from APISIX

- `X-Consumer-Username`, `X-Consumer-Custom-ID` and `X-Credential-Identifier` sent by
  the client are always removed. APISIX removes them only on routes with an auth plugin.
- Default error pages carry no server signature ("openresty", "Powered by APISIX").
- Stream routes: the host names of a service's inline upstream resolve; APISIX's stream
  proxy refuses them ("no host allowed") and closes the connection. Ports open as routes
  name them, within `--stream-ports`; APISIX listens on the ports of its `stream_proxy`
  setting and needs a restart to change them.
- Stream routes with a server name match TLS ports only. On a plain port APISIX takes its
  `fallback_sni` as the connection's server name, so a route named after it matches plain
  connections there.
- Upstream TLS certificates are verified unless the upstream sets `tls.verify: false`.
  APISIX does not verify by default, so HTTPS upstreams with self-signed or internal-CA
  certificates need `tls.verify: false` (or a trusted CA) here.
  A node given as an IP address is checked against the certificate's IP SANs, a node
  given by name against its DNS names; a DNS name or common name spelling the address
  does not match it.
- TLS: `ssl_protocols` per certificate is ignored (TLS 1.2 and 1.3 are allowed).
  `skip_mtls_uri_regex` patterns are Rust regexes, matched against the decoded path and
  the path as sent; APISIX checks the second form only for encoded slashes.
- Plugin answers in JSON (`{"message": ...}`, `{"error_msg": ...}`) are labeled
  `application/json`; APISIX labels them `text/plain`. nginx also appends
  `; charset=utf-8` to text types, including the upstream's; fuseone-gw passes the
  upstream's content type unchanged.
- mocking sends `x-mock-by: fuseone-gw/<version>` instead of `APISIX/<version>`.
- Regexes (proxy-rewrite, redirect, uri-blocker, cors, `vars` `~~`/`~*`) use Rust's
  `regex` engine: linear time, no lookaround or backreferences. A pattern it cannot
  compile makes the route answer 503.
- api-breaker forgets a host and URI after an hour without failures; APISIX's shared
  dict keeps it until it needs the room.
- response-rewrite decodes gzip bodies for `filters`; other encodings are passed through
  unfiltered (APISIX also decodes Brotli when its library is installed).
- On routes whose plugins read the request body, a body without a declared length
  (HTTP/1.1 chunked, HTTP/2 without `content-length`) over 64 KiB answers 413: Pingora
  sends a body read before proxying from its 64 KiB retry buffer. With `Content-Length`,
  bodies of any size up to the plugins' limit are sent whole (the buffer keeps the last
  64 KiB, which stand for the whole body); APISIX reads either kind.
- request-validation sends the validated JSON upstream re-encoded by serde (APISIX:
  by cjson), so key order and number formatting may differ; the values do not. Malformed
  JSON is rejected with serde's message instead of cjson's. When several properties fail,
  the one reported may differ (Lua walks them in hash order). Values like `$env://...`
  are validated (APISIX skips them as secret references).
- client-control: a chunked body that goes over `max_body_size` is cut after the
  upstream got the request headers; APISIX buffers the body and never contacts the
  upstream. Bodies with a Content-Length are refused before proxying, as in APISIX.
- proxy-mirror: copies are sent in the background and never hold the client's
  connection (nginx keeps it until the mirror answers). Bodies over 1 MiB are not
  copied, and at most 1024 copies are in flight. The copy carries the headers sent
  upstream, `X-Forwarded-*` included. HTTPS mirrors verify the certificate (nginx's
  `proxy_ssl_verify` is off). Copies carry `Accept: */*` when the request had no
  Accept header (the HTTP client's default). On gRPC routes, copies go to `grpc://` and
  `grpcs://` hosts over HTTP/2, as APISIX's: same path and query, the request's
  headers, the mirror's address as `:authority`.
- grpc-transcode: APISIX applies a route's `pb_option` to the proto's shared protobuf
  state and never resets it, so options another route set stay in effect where this
  route's list says nothing; here each route's options apply over the defaults alone. A
  map field APISIX maps right after another message or map field of the same request
  receives that field's entries too (its `map_message` keeps the table across fields,
  in lua-protobuf's hash order); here each field is mapped on its own. A request APISIX
  fails with a Lua error (a message field given a number, a string or null) answers 500
  here as there, without APISIX's side effect: its worker keeps the proto's protobuf
  state, and the opentelemetry exporter then fails on that worker until a restart.
  Answers of more than `max_resp_body_size` bytes are cut there; APISIX sends the rest
  of the body, untranscoded, after the transcoded part.
- Loggers: `server.version` is fuseone-gw's version; `request.headers` are the headers
  sent upstream (as in APISIX) without the proxy's `X-Forwarded-For` and `X-Real-IP`;
  `bytes_sent` and `request_length` are computed from the headers and body sizes.
  The loggers' plugin metadata (`log_format` or file-logger's `path` set for every
  route) is not supported yet. file-logger's relative paths are relative to the gateway's working
  directory (APISIX: its prefix); a moved file is noticed within a second. Requests
  that match no route are not logged (APISIX runs global rules on them).
  skywalking-logger uses TLS for an `https` endpoint_addr and the scheme's default
  port when it has none (APISIX speaks plain HTTP and fails without a port).
  kafka-logger uses the current Produce API (APISIX's lua-resty-kafka speaks v0-v2,
  which Kafka 4 removed), so `api_version` and the `producer_*` settings are accepted
  and unused; writes wait for all in-sync replicas whatever `required_acks` says; the
  topic must exist. Its TLS is rustls with classical key exchange (no X25519MLKEM768).
  rocketmq-logger opens one connection per request and reads the topic's route again
  every 30 seconds and after a failed send (APISIX keeps a pool and its first route).
  sls-logger opens one connection per batch (APISIX keeps it alive); its APP-NAME
  stays `apisix`, so existing queries keep matching.
  syslog keeps one buffer per configuration, where APISIX keeps one per nginx worker:
  with several workers, APISIX's entries wait longer before `flush_limit` is reached.
  Its `tls` is honored (TLS to the server, certificate verified against the server's
  name); APISIX passes it to lua-resty-logger-socket, which reads `ssl`, so APISIX
  always sends in the clear. A send that fails is logged (APISIX drops it silently).
  Text that reached `flush_limit` while a send was under way is sent after it (APISIX
  leaves it in the buffer until the next entry).
  The line's APP-NAME stays `apisix` and its PROCID is the gateway's process id.
- Secrets: references are resolved with each configuration, not with each
  request, and a manager that fails keeps the last value it gave. Vault's KV
  version 2 answers (`data.data`) are read too (APISIX reads version 1 only).
  `$secret://` references in plugin metadata are not resolved, as in APISIX.
- gzip: `buffers` is checked but unused (the encoder grows as needed). Compressed
  bytes differ from zlib's (same content once decoded).
- forward-auth: `uri` must be an absolute `http(s)://` URL. The auth service is called
  with Rust's HTTP client, which sends no `User-Agent` (lua-resty-http sends its own).
  `ssl_verify` defaults to true, as in APISIX.
- opa: `with_route` sends the route as written; APISIX sends its internal copy
  (schema defaults filled in, the service's fields merged, the consumer's plugins with
  their credentials). Policies should read the route's own fields.
- authz-keycloak: with `password_grant_token_generation_incoming_uri` the route's request
  bodies are read before the plugins run (see the request bodies above). The service
  account token is kept per token endpoint and client, as APISIX's `access-tokens` cache.
  A non-JSON answer's 503 text says `JSON decoding failed: invalid JSON` (APISIX gives
  cjson's message).
- openid-connect: only `bearer_only: true` is supported. The browser login
  (authorization code flow, session cookie, logout, PKCE, PAR, DPoP) is on the
  roadmap; routes that ask for it answer 503, as do `proxy_opts` and introspection
  with `private_key_jwt` or `client_secret_jwt`. JWTs signed with ES or PS algorithms
  are refused, as lua-resty-openidc refuses them. Caches (discovery, JWKS,
  introspection) are per gateway process; APISIX's are per nginx worker. The provider
  is called with Rust's HTTP client (no `User-Agent`, an `Accept: */*`).
- GraphQL plugins and threat-protection: a request body without a declared length over
  64 KiB answers 413 (see the request bodies above); the Lua plugins read any. threat-protection reports
  a chunked body over `max_body_size` as one byte over it (the rest is not read);
  when several arguments, headers or JSON members are threats, the one reported may
  differ (Lua walks them in hash order).
- data-masking re-encodes the masked JSON with serde: numbers stay exact (the Lua
  plugin's cjson keeps 14 significant digits and turns integers past 2^63 into
  9.2233720368548e+18), keys come out sorted (Lua: hash order). Gzip, deflate and
  brotli responses are decoded and masked; the Lua plugin drops their
  Content-Encoding and masks nothing. A response in another encoding is answered
  with 502, and a body that fails to decode is not sent, since its headers are
  already gone. `$[*]` reaches the elements of a top-level array (the Lua plugin
  masks nothing there). Use `$.[*]` for a literal key named `[*]`.
  `max_body_size` (64 MiB, the most) bounds the document masked, as received
  and once decoded, plain responses too; the smallest limit of the route's
  masking plugins applies, whichever plugin reads the body first. A longer
  Content-Length is answered with 502 before the headers go; a longer body
  found later (chunked, or once decoded) reaches the client empty, with the
  status already sent. No prefix is ever sent unmasked. Malformed JSON still
  passes through with a warning. Check the upstream content type and JSON
  format.
  Masking parses the whole document into a tree: measured on the release
  build (mimalloc), a 60 MiB answer of small objects peaked at about 590 MiB
  over idle (10 times its size), one of a single long string at 240 MiB (4
  times), gzip or plain alike, and concurrent answers add up. Budget about 10
  times `max_body_size` for each answer masked at once, and set it near the
  largest document the route returns. A refused Content-Length costs nothing;
  a chunked body past the limit is held up to the limit, then dropped.
- response-rewrite filters, script body hooks and data-masking share one
  decoder for gzip, x-gzip, Brotli and deflate (zlib or raw). Identity
  passes through. Both the encoded input and the decoded body must fit the
  first decoder's configured limit. With masking active, unknown or stacked
  encodings return 502 before headers go out. A decoding error or overflow
  during decoding leaves the body empty and keeps the status already sent,
  even when only script or response-rewrite runs.
- opentelemetry: the resource and scope name fuseone-gw (APISIX: opentelemetry-lua),
  and the default `service.name`, used when the metadata has a `resource` without one,
  is fuseone-gw (APISIX: APISIX). Spans leave in batches as the loggers' entries do:
  after `inactive_timeout` without spans or `batch_timeout`, sooner than APISIX's
  timer. APISIX's internal spans (its `tracing` option, off by default) are not made.
- fuseone-timing: plugins are timed by the pipeline around each plugin's phase;
  `header_filter_ms` is 0 (the Lua plugin measures up to the first body chunk, under a
  millisecond).
- api-composition: a URL built from `$ctx` values is sent percent-encoded where it
  must be (lua-resty-http puts a raw space in the request line, which breaks it).
  Network errors are reported in lua-resty-http's and APISIX's words for timeouts,
  refused connections and unknown names; other errors in the Rust client's words.
- http-callout: answers are cached per gateway process (Lua: per nginx worker, 512 per
  worker). The key covers the route, method, URL, effective headers, body, cache TTL and
  TLS verification setting. Keep caching off when the result must always be fresh.
  `send_timeout` bounds the whole call with the other two (Rust's client has
  no per-send timeout). The service is called without a `User-Agent`. Extracted
  objects and arrays are sent as `table` (Lua: `table: 0x...`, an address).
- Forwarding headers, as APISIX 3.21 with `apisix.trusted_addresses`
  (`--trusted-addresses`): the gateway sets `X-Forwarded-Proto`, `-Host` and `-Port` and
  drops `Forwarded`; a trusted proxy's own values (those it sent) are kept, for the plugins
  and the upstream. The WAF sees the original headers, including repeated fields.
  Another peer's `X-Forwarded-For` is dropped (without
  `--trusted-addresses` it is kept and the connection's address added). Behind a
  TLS-terminating load balancer, list it there or redirect `http_to_https` loops.
- Not supported: route `filter_func`, cors `allow_origins_by_metadata`, mocking XML
  schemas, Redis policies of limit-req and limit-conn (all fail closed with 503).
- AI plugins: the request to the provider carries `Host` without the default port
  (APISIX: `api.openai.com:443`), no hop-by-hop headers (`Connection`, `TE`,
  `Upgrade`...), and `Accept: */*` when the client sent no `Accept`. Bodies that are
  not JSON are refused with the same status, in other words than cjson's.
  `override.endpoint` is checked when configured (APISIX: when ai-proxy-multi is).
  `logging` is accepted but its summaries do not reach the loggers yet.
  Anthropic `POST .../v1/messages/count_tokens` goes to the provider's token-counting
  endpoint (400 on providers without one); APISIX takes it for a messages request. Token metrics are
  the gateway's own (`fuseone_gw_llm_prompt_tokens_total` and
  `fuseone_gw_llm_completion_tokens_total` by `route`, `node` (the instance), `provider` and
  `model`; `fuseone_gw_llm_latency_seconds`).
- Health checks: checkers start with the configuration (APISIX: at the first request,
  one per nginx worker); one checker per upstream instead of one per worker. A node named
  by a domain is resolved at each probe (APISIX expands it into one node per address).
  Changing `checks` starts from fresh counts. Retries follow connection failures only
  (refused, timed out, TLS); nginx also retries read errors and timeouts on idempotent
  requests. No control API (`/v1/healthcheck`): each change of health is logged as a warning,
  and a data plane following a control plane reports its nodes' health there (on a change,
  and every 30 s), which the console shows in the Control API's shape.
- Guards on answers (ai-lakera-guard, ai-aws-content-moderation,
  ai-aliyun-content-moderation) read the text of OpenAI chat and Anthropic streams;
  Responses and Bedrock streams reach them without text (APISIX reads none either for
  Bedrock). A plain Responses answer has its `output_text` read (APISIX: nothing).
  `realtime` checks and stream annotations follow the provider's reads, as in APISIX,
  so their chunks may fall at other points. An error status from Comprehend is reported
  as "failed to get moderation results from response".
- proxy-cache on disk stores files of its own format (nginx's cache files are not read) and
  keeps the answer in memory while it arrives, up to `max_resp_body_size` (nginx: no limit,
  through temporary files). A PURGE takes effect at once: APISIX's `open_file_cache` can
  serve a purged file for up to 60 s to a worker that served it before. A cached answer
  to a conditional request (If-None-Match, If-Modified-Since) is sent whole (nginx may
  answer 304). The memory strategy keeps its expired entries until they are replaced or
  evicted, and stores the answer after every plugin's body filter (APISIX: after those
  of higher priority than proxy-cache).
- graphql-proxy-cache parses with a port of graphql-lua's grammar and accepts the same
  queries, nesting limits included: LPeg gives up when its 400-entry backtrack stack
  fills, and the port charges nesting against the same budget (about 65 levels of
  selections or objects, 96 of lists), fitted to what APISIX accepts. graphql-lua matches
  a variable's list type twice per level, so `[[[...Int]]]` takes APISIX exponential time
  (0.7 s at 20 levels); the port is linear. The key holds a digest of the plugin's
  configuration where APISIX puts the route's version, so editing another part of the
  route keeps the entries (APISIX starts over) and the keys differ between the gateways.
  A zone of the other strategy is refused when the route is loaded (APISIX accepts it).
  Invalid JSON bodies are reported in serde's words, not cjson's.
- public-api serves the one plugin API this gateway has, graphql-proxy-cache's purge;
  APISIX's other plugin APIs (batch-requests and the like) answer 404.
- ai-cache keys hash the same request fields as APISIX's but are not byte-identical to
  them, so the two gateways do not share exact-layer entries (they do share vector index
  names). Stored entries have the same shape.
- The semantic balancer cuts a prompt longer than 16 KiB at a character boundary
  (APISIX: at the byte).
- Secret references are also resolved after literal text, to the end of the value
  (`"Bearer $secret://vault/1/openai/key"`). APISIX resolves whole values only.
- ai-prompt-template renders values only: Lua blocks (`{% %}`) and includes are refused
  when configured, and tables print as JSON (APISIX: `table: 0x...`). ai-prompt-guard
  patterns are Rust regexes (no look-around).
- limit-count accepts `sync_interval` but counts every request in Redis at once
  (stricter than APISIX's delayed sync).
- Not yet: the consumer `credentials` resource (the dashboard stores credentials on the
  consumer), jwt-auth ES512, `store_in_ctx`.
- A client that closes its connection is logged at info (nginx: "client prematurely
  closed connection"). nginx's `mirror`, behind APISIX's proxy-mirror, does this to
  every mirrored request: it reads the response headers only.
- Under load, Pingora 0.9.1's upstream pool logs `failed to acquire reusable stream`
  (error level, in pingora-core): a race with the pool's idle watcher
  ([cloudflare/pingora#998](https://github.com/cloudflare/pingora/issues/998)) makes it
  drop a healthy pooled connection, and the request opens a new one. Harmless; fixed on
  Pingora's main branch, not yet released.

## Development

```bash
cargo test            # unit tests and end-to-end tests against the real binary
cargo clippy --all-targets
```

`bench/README.md` has the side-by-side benchmark against APISIX.
