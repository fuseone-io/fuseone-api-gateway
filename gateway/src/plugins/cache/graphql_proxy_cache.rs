// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! graphql-proxy-cache: caches GraphQL queries by their text, as APISIX's
//! plugin of the same name. The query comes from a GET's `query` argument
//! or a POST body (JSON `{"query": ...}` or `application/graphql`); it must
//! parse (APISIX's parser, see [`super::graphql_parse`]). Mutations are
//! never cached. The cache key is the md5 of the plugin's configuration,
//! the host, route, service, consumer and the request body or query
//! string, and is sent back in `APISIX-Cache-Key` so it can be purged with
//! `PURGE /apisix/plugin/graphql-proxy-cache/<strategy>/<route_id>/<key>`
//! through public-api. Storage is proxy-cache's, memory or disk.

use super::disk::md5_hex;
use super::graphql_parse::{parse, Definition};
use super::proxy_cache::{empty, purge_all_variants, ProxyCache};
use super::{zones, Zone};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
    ResponseHeader,
};
use crate::vars;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::any::Any;
use std::sync::Arc;

pub const NAME: &str = "graphql-proxy-cache";
/// APISIX's `graphql.max_size` default.
const MAX_SIZE: usize = 1 << 20;
const KEY_HEADER: &str = "APISIX-Cache-Key";
pub const PURGE_PREFIX: &str = "/apisix/plugin/graphql-proxy-cache/";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
#[serde(default)]
struct Conf {
    #[schemars(length(min = 1, max = 100))]
    cache_zone: String,
    #[schemars(extend("enum" = ["disk", "memory"]))]
    cache_strategy: String,
    cache_ttl: i64,
    consumer_isolation: bool,
    cache_set_cookie: bool,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            cache_zone: "disk_cache_one".into(),
            cache_strategy: "disk".into(),
            cache_ttl: 300,
            consumer_isolation: true,
            cache_set_cookie: false,
        }
    }
}

/// What the purge API needs to know of a route's plugin.
pub struct Target {
    pub strategy: &'static str,
    pub zone: Zone,
}

pub struct GraphqlProxyCache {
    inner: ProxyCache,
    target: Arc<Target>,
    consumer_isolation: bool,
    /// Stands for APISIX's `conf_version`: changes with the configuration.
    version: String,
}

fn bad(message: &str) -> Outcome {
    Outcome::Reply(Reply::message(400, message))
}

/// `ngx.decode_args`: the first value of `name` (an argument without `=` is
/// `true`, here `None` inside `Some`), percent and `+` decoded.
fn arg(query: &str, name: &str) -> Option<Option<String>> {
    query.split('&').take(100).find_map(|pair| {
        let (k, v) = match pair.split_once('=') {
            Some((k, v)) => (k, Some(v)),
            None => (pair, None),
        };
        (decode(k) == name).then(|| v.map(decode))
    })
}

pub(crate) fn decode(s: &str) -> String {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        match b[i] {
            b'+' => out.push(b' '),
            b'%' if i + 2 < b.len() => {
                let hex = |c: u8| (c as char).to_digit(16);
                match (hex(b[i + 1]), hex(b[i + 2])) {
                    (Some(h), Some(l)) => {
                        out.push((h * 16 + l) as u8);
                        i += 2;
                    }
                    _ => out.push(b'%'),
                }
            }
            c => out.push(c),
        }
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

impl GraphqlProxyCache {
    pub fn from_conf(v: &Value, version: &str) -> Result<Self, BuildError> {
        let conf: Conf = serde_json::from_value(v.clone()).map_err(|e| invalid(NAME, e))?;
        if conf.cache_ttl < 1 {
            return Err(invalid(NAME, "cache_ttl must be at least 1"));
        }
        if conf.cache_zone.is_empty() || conf.cache_zone.len() > 100 {
            return Err(invalid(NAME, "cache_zone must have 1 to 100 characters"));
        }
        let strategy = match conf.cache_strategy.as_str() {
            "disk" => "disk",
            "memory" => "memory",
            s => {
                return Err(invalid(
                    NAME,
                    format!("cache_strategy {s:?} is not disk or memory"),
                ))
            }
        };
        let zone = zones()
            .get(&conf.cache_zone)
            .cloned()
            .ok_or_else(|| invalid(NAME, format!("cache_zone {} not found", conf.cache_zone)))?;
        // APISIX accepts the mismatch and then never caches (memory) or fails
        if matches!(zone, Zone::Disk(_)) != (strategy == "disk") {
            return Err(invalid(
                NAME,
                format!("invalid or empty cache_zone for cache_strategy: {strategy}"),
            ));
        }
        Ok(GraphqlProxyCache {
            inner: ProxyCache::for_graphql(zone.clone(), conf.cache_ttl, conf.cache_set_cookie),
            target: Arc::new(Target { strategy, zone }),
            consumer_isolation: conf.consumer_isolation,
            version: md5_hex(version),
        })
    }

    /// The raw query text sent, or the answer refusing the request.
    fn body<'a>(req: &'a RequestInfo, ctx: &'a PluginCtx) -> Result<&'a [u8], Outcome> {
        const NO_BODY: &str = "Invalid graphql request: can't get graphql request body";
        if req.method == "GET" {
            let args = req.query.unwrap_or("");
            if args.is_empty() || args.len() > MAX_SIZE {
                return Err(bad(NO_BODY));
            }
            return Ok(args.as_bytes());
        }
        match ctx.body(MAX_SIZE) {
            Ok(Some(b)) => Ok(b),
            _ => Err(bad(NO_BODY)),
        }
    }

    /// The query in the request, `Ok(None)` when it is not text (it then
    /// fails to parse, as in APISIX).
    fn query(req: &RequestInfo, body: &[u8]) -> Result<Option<String>, Outcome> {
        if req.method == "GET" {
            let args = String::from_utf8_lossy(body);
            return match arg(&args, "query") {
                None => Err(bad("invalid graphql request, args[query] is nil")),
                Some(q) => Ok(q),
            };
        }
        let ct = req.header("content-type").unwrap_or("");
        if ct.starts_with("application/json") {
            let decoded: Value = match serde_json::from_slice(body) {
                Ok(v) => v,
                Err(_) => {
                    return Err(bad(&format!(
                        "invalid graphql request, {}",
                        crate::plugins::ai::json_error(body)
                    )))
                }
            };
            return match &decoded {
                // cjson's null decodes to nil: APISIX then fails (500)
                Value::Null | Value::Number(_) | Value::Bool(_) => {
                    Err(Outcome::Reply(Reply::status_page(500)))
                }
                Value::Object(o) => match o.get("query") {
                    None | Some(Value::Null) | Some(Value::Bool(false)) => {
                        Err(bad("invalid graphql request, json body[query] is nil"))
                    }
                    Some(Value::String(q)) => Ok(Some(q.clone())),
                    Some(_) => Ok(None),
                },
                _ => Err(bad("invalid graphql request, json body[query] is nil")),
            };
        }
        if ct.starts_with("application/graphql") {
            return Ok(Some(String::from_utf8_lossy(body).into_owned()));
        }
        Err(bad(&format!(
            "invalid graphql request, error content-type: {ct}"
        )))
    }

    async fn run(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        if req.method != "GET" && req.method != "POST" {
            return Outcome::Reply(Reply::status_page(405));
        }
        let body = match Self::body(req, ctx) {
            Ok(b) => b.to_vec(),
            Err(out) => return out,
        };
        let query = match Self::query(req, &body) {
            Ok(q) => q,
            Err(out) => return out,
        };
        let Some(defs) = query.as_deref().and_then(parse) else {
            log::error!("{NAME}: failed to parse graphql");
            return bad("Invalid graphql request: failed to parse graphql query");
        };
        if defs.is_empty() {
            return bad("Invalid graphql request: empty graphql query");
        }
        if defs.contains(&Definition::Mutation) {
            ctx.response_headers
                .push(("Apisix-Cache-Status".into(), "BYPASS".into()));
            return Outcome::Continue;
        }
        let identity = if self.consumer_isolation {
            ctx.consumer_name()
                .filter(|n| !n.is_empty())
                .map(str::to_string)
                .or_else(|| vars::get("remote_user", req, ctx).map(|c| c.into_owned()))
                .unwrap_or_default()
        } else {
            String::new()
        };
        let mut material = format!(
            "{}\u{1}{}\u{1}{}\u{1}{}\u{1}{identity}\u{1}",
            self.version,
            req.host,
            req.route_id,
            req.service_id.unwrap_or(""),
        )
        .into_bytes();
        material.extend_from_slice(&body);
        let key = md5_bytes(&material);
        ctx.response_headers.push((KEY_HEADER.into(), key.clone()));
        self.inner.access_keyed(key, req, ctx).await
    }
}

fn md5_bytes(b: &[u8]) -> String {
    let d = openssl::hash::hash(openssl::hash::MessageDigest::md5(), b)
        .map(|d| d.to_vec())
        .unwrap_or_default();
    d.iter().map(|b| format!("{b:02x}")).collect()
}

impl Plugin for GraphqlProxyCache {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1009
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(self.run(req, ctx))
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(MAX_SIZE)
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        self.inner.header_filter(req, resp, ctx)
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        self.inner.log(req, ctx)
    }
    fn state(&self) -> Option<Arc<dyn Any + Send + Sync>> {
        Some(self.target.clone())
    }
}

/// APISIX's purge API: `PURGE <prefix><strategy>/<route_id>/<key>`.
pub async fn purge(uri: &str, cfg: &crate::engine::Compiled) -> Reply {
    let segs: Vec<&str> = uri.split('/').collect();
    let seg = |i: usize| segs.get(i).copied().unwrap_or("");
    let (strategy, route_id, key) = (seg(4), seg(5), seg(6));
    if strategy != "disk" && strategy != "memory" {
        log::error!("invalid strategy in purge request: {strategy}");
        return Reply::status_page(400);
    }
    if route_id.is_empty() || key.is_empty() {
        log::error!("missing route_id or cache_key in purge request");
        return Reply::status_page(400);
    }
    let target = cfg
        .routes
        .iter()
        .find(|r| r.id == route_id)
        .and_then(|r| r.plugins.iter().find(|p| p.name() == NAME))
        .and_then(|p| p.state())
        .and_then(|s| s.downcast::<Target>().ok());
    let Some(target) = target else {
        log::error!("failed to find graphql-proxy-cache conf, route_id: {route_id}");
        return Reply::status_page(404);
    };
    if target.strategy != strategy {
        log::error!(
            "strategy mismatch: request strategy is {strategy} but route is configured with {}",
            target.strategy
        );
        return Reply::status_page(400);
    }
    match &target.zone {
        Zone::Disk(d) => {
            if !d.remove(key).await {
                log::error!("failed to purge graphql cache, file not exists");
                return Reply::status_page(404);
            }
        }
        Zone::Memory(m) => purge_all_variants(m, key),
    }
    empty(200)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn plugin(conf: Value) -> GraphqlProxyCache {
        let mut p = GraphqlProxyCache::from_conf(&conf, "route:r1|graphql-proxy-cache|{}").unwrap();
        // each test its own zone
        if matches!(p.target.zone, Zone::Memory(_)) {
            let z = Zone::Memory(Arc::new(super::super::memory::Store::new(1 << 20)));
            p.inner = ProxyCache::for_graphql(z.clone(), 300, false);
            p.target = Arc::new(Target {
                strategy: "memory",
                zone: z,
            });
        }
        p
    }

    fn post(body: &str, ct: &str) -> (Req, PluginCtx) {
        let mut r = Req::get("/graphql").header("content-type", ct);
        r.method = "POST".into();
        let ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::copy_from_slice(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        };
        (r, ctx)
    }

    fn run(p: &GraphqlProxyCache, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        block_on(p.access_io(&req.info(), ctx, &Consumers::default()))
    }

    fn reply(out: Outcome) -> (u16, String) {
        match out {
            Outcome::Reply(r) => (r.status, r.body),
            Outcome::Continue => (0, String::new()),
        }
    }

    fn header<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
        ctx.response_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    }

    #[test]
    fn requests_are_checked_as_apisix_checks_them() {
        let p = plugin(json!({"cache_strategy": "memory", "cache_zone": "memory_cache"}));
        let mut put = Req::get("/g");
        put.method = "PUT".into();
        assert_eq!(reply(run(&p, &put, &mut PluginCtx::default())).0, 405);
        let msg = |out| reply(out).1;
        assert!(msg(run(&p, &Req::get("/g"), &mut PluginCtx::default()))
            .contains("can't get graphql request body"));
        assert!(msg(run(&p, &Req::get("/g?x=1"), &mut PluginCtx::default()))
            .contains("args[query] is nil"));
        let (r, mut c) = post("{\"q\":1}", "application/json");
        assert!(msg(run(&p, &r, &mut c)).contains("json body[query] is nil"));
        let (r, mut c) = post("{}", "text/plain");
        assert!(msg(run(&p, &r, &mut c)).contains("error content-type: text/plain"));
        let (r, mut c) = post("{\"query\":\"subscription { a }\"}", "application/json");
        assert!(msg(run(&p, &r, &mut c)).contains("failed to parse graphql query"));
        let (r, mut c) = post("# nothing", "application/graphql");
        assert!(msg(run(&p, &r, &mut c)).contains("empty graphql query"));
        let (r, mut c) = post("null", "application/json");
        assert_eq!(reply(run(&p, &r, &mut c)).0, 500);
    }

    #[test]
    fn mutations_bypass_and_queries_get_a_key() {
        let p = plugin(json!({"cache_strategy": "memory", "cache_zone": "memory_cache"}));
        let (r, mut c) = post("{\"query\":\"mutation { a }\"}", "application/json");
        assert_eq!(reply(run(&p, &r, &mut c)).0, 0);
        assert_eq!(header(&c, "Apisix-Cache-Status"), Some("BYPASS"));
        assert!(header(&c, KEY_HEADER).is_none());
        let get = Req::get("/g?query=%7B+a+%7D");
        let mut c1 = PluginCtx::default();
        run(&p, &get, &mut c1);
        assert_eq!(header(&c1, "Apisix-Cache-Status"), Some("MISS"));
        let key = header(&c1, KEY_HEADER).unwrap().to_string();
        assert_eq!(key.len(), 32);
        // the same request, the same key; another consumer, another
        let mut c2 = PluginCtx::default();
        run(&p, &get, &mut c2);
        assert_eq!(header(&c2, KEY_HEADER), Some(key.as_str()));
        let mut c3 = PluginCtx {
            consumer: Some(Arc::new(crate::plugins::Consumer::new("jack"))),
            ..Default::default()
        };
        run(&p, &get, &mut c3);
        assert_ne!(header(&c3, KEY_HEADER), Some(key.as_str()));
    }

    #[test]
    fn query_arguments_decode_as_nginx_decodes_them() {
        assert_eq!(
            arg("a=1&query=%7B+a+%7D", "query"),
            Some(Some("{ a }".into()))
        );
        assert_eq!(arg("query&x=1", "query"), Some(None));
        assert_eq!(arg("query=1&query=2", "query"), Some(Some("1".into())));
        assert_eq!(arg("x=1", "query"), None);
        assert_eq!(decode("%zz%41"), "%zzA");
    }

    #[test]
    fn the_purge_api_finds_the_route_and_removes_the_entry() {
        use crate::config::Snapshot;
        use crate::engine::compile;
        let snap = json!({
            "routes": [
                {"id": "gm", "uri": "/gm", "upstream": {"nodes": {"127.0.0.1:1": 1}},
                 "plugins": {"graphql-proxy-cache": {"cache_strategy": "memory", "cache_zone": "memory_cache"}}},
                {"id": "plain", "uri": "/plain", "upstream": {"nodes": {"127.0.0.1:1": 1}}}
            ]
        });
        let cfg = compile(&Snapshot::from_json(&snap.to_string()).unwrap(), 1);
        let route = cfg.routes.iter().find(|r| r.id == "gm").unwrap();
        let p = route
            .plugins
            .iter()
            .find(|p| p.name() == NAME)
            .unwrap()
            .clone();
        let Zone::Memory(m) = &p
            .state()
            .unwrap()
            .downcast::<Target>()
            .unwrap()
            .zone
            .clone()
        else {
            unreachable!()
        };
        let key = md5_hex(&format!("purge-test-{}", rand::random::<u32>()));
        let entry = super::super::memory::Item::Entry(super::super::Entry {
            status: 200,
            headers: vec![],
            body: bytes::Bytes::from_static(b"x"),
            ttl: 60.0,
            timestamp: super::super::now(),
        });
        m.set(&format!("{}:{key}", key.len()), entry, 60.0).unwrap();
        let status = |uri: &str| block_on(purge(uri, &cfg)).status;
        assert_eq!(status(&format!("{PURGE_PREFIX}memory/gm/{key}")), 200);
        assert!(m.get_stale(&format!("{}:{key}", key.len())).is_none());
        assert_eq!(
            status(&format!("{PURGE_PREFIX}disk/gm/{key}")),
            400,
            "strategy mismatch"
        );
        assert_eq!(status(&format!("{PURGE_PREFIX}other/gm/{key}")), 400);
        assert_eq!(status(&format!("{PURGE_PREFIX}memory/gm/")), 400);
        assert_eq!(status(&format!("{PURGE_PREFIX}memory/plain/{key}")), 404);
        assert_eq!(status(&format!("{PURGE_PREFIX}memory/none/{key}")), 404);
    }

    #[test]
    fn mismatched_zones_are_refused() {
        assert!(GraphqlProxyCache::from_conf(&json!({"cache_strategy": "memory"}), "v").is_err());
        assert!(GraphqlProxyCache::from_conf(&json!({"cache_zone": "nope"}), "v").is_err());
        assert!(GraphqlProxyCache::from_conf(&json!({}), "v").is_ok());
    }
}
