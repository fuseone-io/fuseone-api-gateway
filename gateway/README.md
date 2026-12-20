# fuseone-gw

Data plane of the FuseOne API Gateway, built on [Pingora](https://github.com/cloudflare/pingora).
It reads APISIX-compatible configuration (routes, services, upstreams, consumers,
consumer groups, plugin configs, global rules) from a JSON file or from the APISIX Admin
API, so both gateways can run side by side during the migration.

Status: proof of concept, wave 1 of the plugin work in progress.

```bash
fuseone-gw --admin-url http://apisix:9180 --admin-key "$KEY"   # or --config snapshot.json
```

`--help` lists every option; each has a `FUSEONE_GW_*` environment variable.

## Execution model

Same order as APISIX 3.21:

1. global rules, rewrite phase
2. route plugins (route > plugin config > service), rewrite phase
3. once an auth plugin identifies the consumer, its consumer group's and its own plugins
   override the route's by name, and the rewrite phase of the plugins they add runs
4. global rules, access phase
5. merged plugins, access phase

A route, global rule or consumer whose plugins cannot be built (unknown plugin, invalid
configuration, missing plugin config or consumer group) answers 503 instead of running
without them.

## Plugins

| Plugin | Status | Notes |
|---|---|---|
| key-auth | ✅ | header/query, hide_credentials, realm, anonymous_consumer |
| basic-auth | ✅ | hide_credentials, realm, anonymous_consumer |
| jwt-auth | ✅ | header/query/cookie; HS*, RS*, PS*, ES256/384, EdDSA; claims_to_verify, grace period |
| consumer-restriction | ✅ | consumer_name, consumer_group_id, route_id, service_id; allowed_by_methods |
| limit-count | ✅ | local policy; keys remote_addr and consumer_name |
| proxy-rewrite | ✅ | uri, regex_uri, host, method, headers |
| prometheus, opentelemetry, zipkin, http-logger, file-logger, fuseone-timing | ⏭️ | ignored: the gateway has its own metrics |
| everything else | ❌ | route answers 503 |

`bench/conformance.py` sends the same requests to APISIX and fuseone-gw and compares
status, error bodies and auth headers: 45/45 identical.

## Deliberate differences from APISIX

- `X-Consumer-Username`, `X-Consumer-Custom-ID` and `X-Credential-Identifier` sent by
  the client are always removed. APISIX removes them only on routes with an auth plugin.
- Default error pages carry no server signature ("openresty", "Powered by APISIX").
- Not yet: the consumer `credentials` resource (the dashboard stores credentials on the
  consumer), jwt-auth ES512, `store_in_ctx`, limit-count Redis policies.

## Development

```bash
cargo test            # unit tests and end-to-end tests against the real binary
cargo clippy --all-targets
```

`bench/README.md` has the side-by-side benchmark against APISIX.
