//! Runs a request through the plugins in APISIX order:
//!
//! 1. global rules, rewrite phase
//! 2. route plugins (route > plugin config > service), rewrite phase
//! 3. once a consumer is identified: its group's and its own plugins are
//!    merged over the route's, and the rewrite phase of the plugins it adds runs
//! 4. global rules, access phase
//! 5. merged plugins, access phase
//!
//! and then, on the response, the header, body and log phases of global
//! rules and of the request's chain.

use crate::engine::{Compiled, CompiledRoute};
use crate::plugins::observability::fuseone_timing;
use crate::plugins::{
    Consumers, Outcome, Phase, Plugin, PluginCtx, PluginRef, Reply, RequestInfo, ResponseHeader,
};
use log::warn;
use std::time::Instant;

fn unavailable() -> Reply {
    Reply::status_page(503)
}

async fn step<'a>(
    plugins: impl Iterator<Item = &'a dyn Plugin> + Send,
    phase: Phase,
    req: &RequestInfo<'_>,
    ctx: &mut PluginCtx,
    consumers: &Consumers,
) -> Result<(), Reply> {
    for p in plugins {
        if phase == Phase::Access && p.name() == fuseone_timing::NAME {
            // fuseone-timing's access: the first of its chain's access phase
            if let Some(t) = ctx.timing.as_mut() {
                t.t1 = Some(Instant::now());
            }
        }
        if p.phase() != phase {
            continue;
        }
        let started = ctx.timing.is_some().then(Instant::now);
        // Only network-bound plugins pay for a boxed future.
        let out = if p.is_io() {
            p.access_io(req, ctx, consumers).await
        } else {
            p.access(req, ctx, consumers)
        };
        timed(ctx, p.name(), started);
        if let Outcome::Reply(r) = out {
            return Err(r);
        }
    }
    Ok(())
}

/// Records how long a plugin took, when fuseone-timing times the request.
fn timed(ctx: &mut PluginCtx, plugin: &'static str, started: Option<Instant>) {
    if let (Some(started), Some(t)) = (started, ctx.timing.as_mut()) {
        if plugin != fuseone_timing::NAME {
            t.record(plugin, started, Instant::now());
        }
    }
}

/// Route plugins overridden by name with the consumer's, by priority.
fn merge<'a>(route: &'a [PluginRef], consumer: &'a [PluginRef]) -> Vec<&'a PluginRef> {
    let mut out: Vec<&PluginRef> = route
        .iter()
        .filter(|r| !consumer.iter().any(|c| c.name() == r.name()))
        .chain(consumer.iter())
        .collect();
    out.sort_by_key(|p| std::cmp::Reverse(p.priority()));
    out
}

/// The plugins of `global` then `chain` that have a response phase.
fn responders<'a>(
    global: &'a [PluginRef],
    chain: impl Iterator<Item = &'a PluginRef>,
) -> Vec<PluginRef> {
    global
        .iter()
        .chain(chain)
        .filter(|p| p.on_response())
        .cloned()
        .collect()
}

pub async fn run(
    cfg: &Compiled,
    route: &CompiledRoute,
    req: &RequestInfo<'_>,
    ctx: &mut PluginCtx,
) -> Result<(), Reply> {
    if let Some(err) = cfg.global_error.as_ref().or(route.error.as_ref()) {
        warn!("route {} refused: {err}", route.id);
        return Err(unavailable());
    }
    let consumers = &cfg.consumers;
    ctx.plugin_metadata = cfg.plugin_metadata.clone();
    ctx.route_meta = Some(route.meta.clone());
    let timing = cfg.global.iter().chain(&route.plugins);
    if ctx.timing.is_none() && timing.into_iter().any(|p| p.name() == fuseone_timing::NAME) {
        ctx.timing = Some(Box::default());
    }
    let global = || cfg.global.iter().map(|p| p.as_ref());
    let own = || route.plugins.iter().map(|p| p.as_ref());
    ctx.responders = responders(&cfg.global, route.plugins.iter());

    step(global(), Phase::Rewrite, req, ctx, consumers).await?;
    step(own(), Phase::Rewrite, req, ctx, consumers).await?;

    let consumer = ctx.consumer.clone();
    let merged = match consumer.as_deref() {
        Some(c) if c.error.is_some() => {
            warn!(
                "consumer {} refused: {}",
                c.username,
                c.error.as_deref().unwrap_or_default()
            );
            return Err(unavailable());
        }
        Some(c) if !c.plugins.is_empty() => {
            // Rewrite phase of the plugins the consumer adds to the route.
            let added =
                c.plugins.iter().map(|p| p.as_ref()).filter(|p| {
                    !p.is_auth() && !route.plugins.iter().any(|r| r.name() == p.name())
                });
            let merged = merge(&route.plugins, &c.plugins);
            ctx.responders = responders(&cfg.global, merged.iter().copied());
            step(added, Phase::Rewrite, req, ctx, consumers).await?;
            Some(merged)
        }
        _ => None,
    };

    step(global(), Phase::Access, req, ctx, consumers).await?;
    match merged {
        Some(list) => {
            step(
                list.into_iter().map(|p| p.as_ref()),
                Phase::Access,
                req,
                ctx,
                consumers,
            )
            .await
        }
        None => step(own(), Phase::Access, req, ctx, consumers).await,
    }
}

/// The body filters a response needs: (responder index, byte limit).
#[derive(Debug)]
pub struct BodyFilters(Vec<(usize, usize)>);

impl BodyFilters {
    /// How many body bytes to buffer for them.
    pub fn limit(&self) -> usize {
        self.0.iter().map(|(_, limit)| *limit).max().unwrap_or(0)
    }

    /// Runs the body filters over the whole (buffered) body.
    pub fn run(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        let plugins = std::mem::take(&mut ctx.responders);
        for &(i, limit) in &self.0 {
            body.truncate(limit);
            plugins[i].body_filter(body, ctx);
        }
        ctx.responders = plugins;
    }
}

/// Runs the header phase of the request's response plugins. Returns the body
/// filters to run, if any plugin wants the body.
pub fn header_filters(
    req: &RequestInfo,
    resp: &mut ResponseHeader,
    ctx: &mut PluginCtx,
) -> Option<BodyFilters> {
    let plugins = std::mem::take(&mut ctx.responders);
    let mut wanted = Vec::new();
    for (i, p) in plugins.iter().enumerate() {
        let started = ctx.timing.is_some().then(Instant::now);
        let limit = p.header_filter(req, resp, ctx);
        timed(ctx, p.name(), started);
        if let Some(limit) = limit {
            wanted.push((i, limit));
        }
    }
    ctx.responders = plugins;
    (!wanted.is_empty()).then_some(BodyFilters(wanted))
}

/// Runs the log phase of the request's response plugins.
pub fn log(req: &RequestInfo, ctx: &mut PluginCtx) {
    let plugins = std::mem::take(&mut ctx.responders);
    for p in &plugins {
        p.log(req, ctx);
    }
    ctx.responders = plugins;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::Snapshot;
    use crate::engine::compile;
    use crate::plugins::testutil::{order, Req};
    use crate::plugins::ResponseHeader;
    use serde_json::{json, Value};

    fn rec(tag: &str, priority: i32, phase: &str) -> Value {
        json!({"tag": tag, "priority": priority, "phase": phase})
    }

    /// Compiles `snapshot` (an upstream is added to every route) and runs a
    /// request for `path` through it.
    fn exec(mut snapshot: Value, req: Req) -> (Result<(), Reply>, PluginCtx) {
        for r in snapshot["routes"].as_array_mut().unwrap() {
            r["upstream"] = json!({"nodes": {"up:80": 1}});
        }
        let cfg = compile(&Snapshot::from_json(&snapshot.to_string()).unwrap(), 1);
        let idx = cfg.router.find("h", &req.path, &req.method).expect("route");
        let route = &cfg.routes[idx];
        let mut req = req;
        req.route_id = route.id.clone();
        let mut ctx = PluginCtx::default();
        let out = crate::plugins::testutil::block_on(run(&cfg, route, &req.info(), &mut ctx));
        (out, ctx)
    }

    #[test]
    fn io_plugins_are_awaited_in_chain_order() {
        let mut io = rec("io", 2002, "access");
        io["io"] = json!(true);
        let (out, ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("after", 1000, "access"),
                "test-recorder-b": io,
                "test-recorder-c": rec("before", 3000, "access"),
            }}]}),
            Req::get("/x"),
        );
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["before", "io", "after"]);
        let io: Vec<_> = ctx
            .add_headers
            .iter()
            .filter(|(k, _)| k == "x-io")
            .collect();
        assert_eq!(io.len(), 1);
    }

    #[test]
    fn fuseone_timing_times_the_other_plugins() {
        let (out, ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route-rewrite", 9000, "rewrite"),
                "test-recorder-b": rec("route-access", 100, "access"),
            }}],
            "global_rules": [{"id": "g", "plugins": {"fuseone-timing": {}}}]}),
            Req::get("/x"),
        );
        assert!(out.is_ok());
        let t = ctx.timing.as_deref().expect("timed");
        assert!(t.t0.is_some() && t.t1.is_some() && t.t1 >= t.t0);
        assert_eq!(t.timed_plugins(), ["test-recorder", "test-recorder-b"]);
        // no fuseone-timing: nothing is timed
        let (_, ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("a", 1, "access")}}]}),
            Req::get("/x"),
        );
        assert!(ctx.timing.is_none());
    }

    #[test]
    fn rewrite_phase_runs_before_access_phase_whatever_the_priority() {
        let (out, ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route-access-high", 9000, "access")
            }}],
            "global_rules": [{"id": "g", "plugins": {
                "test-recorder": rec("global-rewrite-low", 1, "rewrite")
            }}]}),
            Req::get("/x"),
        );
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["global-rewrite-low", "route-access-high"]);
    }

    #[test]
    fn global_rules_wrap_route_plugins_per_phase() {
        // global rewrite, route rewrite, global access, route access
        let mut snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route-rewrite", 5, "rewrite")}}],
            "global_rules": [
                {"id": "g1", "plugins": {"test-recorder": rec("global-rewrite", 1, "rewrite")}},
                {"id": "g2", "plugins": {"test-recorder": rec("global-access", 1, "access")}}
            ]
        });
        snap["services"] = json!([]);
        let (_, ctx) = exec(snap, Req::get("/x"));
        assert_eq!(
            order(&ctx),
            ["global-rewrite", "route-rewrite", "global-access"]
        );
    }

    #[test]
    fn meta_filter_skips_a_plugin_on_the_other_requests() {
        let mut filtered = rec("filtered", 10, "access");
        filtered["_meta"] = json!({"filter": [["arg_v", "==", "2"]]});
        let snap = json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
            "test-recorder": filtered, "test-recorder-b": rec("always", 1, "access")}}]});
        let mut v2 = Req::get("/x");
        v2.query = Some("v=2".into());
        let (out, ctx) = exec(snap.clone(), v2);
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["filtered", "always"]);
        let (_, ctx) = exec(snap, Req::get("/x"));
        assert_eq!(order(&ctx), ["always"]);
    }

    #[test]
    fn an_invalid_meta_filter_is_a_route_error() {
        let mut bad = rec("bad", 10, "access");
        bad["_meta"] = json!({"filter": "not a list"});
        let snap = json!({"routes": [{"id": "r", "uri": "/x", "upstream": {"nodes": {"up:80": 1}},
            "plugins": {"test-recorder": bad}}]});
        let cfg = compile(&Snapshot::from_json(&snap.to_string()).unwrap(), 1);
        assert!(
            cfg.warnings
                .iter()
                .any(|w| w.contains("failed to validate the 'vars' expression")),
            "{:?}",
            cfg.warnings
        );
    }

    #[test]
    fn a_rejecting_plugin_stops_the_chain() {
        let mut stop = rec("stop", 10, "rewrite");
        stop["reject"] = json!(true);
        let (out, ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {"test-recorder": stop}}],
                   "global_rules": [{"id": "g", "plugins": {"test-recorder": rec("after", 1, "access")}}]}),
            Req::get("/x"),
        );
        assert_eq!(out.unwrap_err().status, 418);
        assert_eq!(order(&ctx), ["stop"]);
    }

    #[test]
    fn plugin_config_fills_in_but_route_wins() {
        let (out, _) = exec(
            json!({
                "routes": [
                    {"id": "r1", "uri": "/pc", "plugin_config_id": "pc"},
                    {"id": "r2", "uri": "/own", "plugin_config_id": "pc",
                     "plugins": {"key-auth": {"header": "x-own"}}}
                ],
                "plugin_configs": [{"id": "pc", "plugins": {"key-auth": {}}}],
                "consumers": [{"username": "ann", "plugins": {"key-auth": {"key": "k1"}}}]
            }),
            Req::get("/pc"),
        );
        assert_eq!(out.unwrap_err().status, 401, "plugin config applies");

        let snap = json!({
            "routes": [{"id": "r2", "uri": "/own", "plugin_config_id": "pc",
                        "plugins": {"key-auth": {"header": "x-own"}}}],
            "plugin_configs": [{"id": "pc", "plugins": {"key-auth": {}}}],
            "consumers": [{"username": "ann", "plugins": {"key-auth": {"key": "k1"}}}]
        });
        let (out, ctx) = exec(snap.clone(), Req::get("/own").header("x-own", "k1"));
        assert!(out.is_ok(), "route's key-auth (x-own) wins");
        assert_eq!(ctx.consumer_name(), Some("ann"));
        let (out, _) = exec(snap, Req::get("/own").header("apikey", "k1"));
        assert_eq!(out.unwrap_err().status, 401);
    }

    #[test]
    fn missing_plugin_config_fails_closed() {
        let (out, _) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugin_config_id": "nope"}]}),
            Req::get("/x"),
        );
        assert_eq!(out.unwrap_err().status, 503);
    }

    #[test]
    fn unsupported_plugin_in_a_global_rule_fails_every_route() {
        let (out, _) = exec(
            json!({"routes": [{"id": "r", "uri": "/x"}],
                   "global_rules": [{"id": "g", "plugins": {"authz-keycloak": {}}}]}),
            Req::get("/x"),
        );
        assert_eq!(out.unwrap_err().status, 503);
    }

    fn consumer_snapshot() -> Value {
        json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "key-auth": {},
                "test-recorder": rec("route", 1, "access")
            }}],
            "consumer_groups": [{"id": "gold", "plugins": {
                "test-recorder-b": rec("group", 7, "rewrite"),
                "limit-count": {"count": 100, "time_window": 60, "rejected_code": 429}
            }}],
            "consumers": [
                {"username": "ann", "group_id": "gold", "labels": {"custom_id": "c-9"},
                 "plugins": {
                    "key-auth": {"key": "ann-key"},
                    "limit-count": {"count": 1, "time_window": 60, "rejected_code": 429,
                                    "key": "consumer_name"}
                 }},
                {"username": "bob", "plugins": {"key-auth": {"key": "bob-key"}}},
                {"username": "eve", "group_id": "missing", "plugins": {"key-auth": {"key": "eve-key"}}},
                {"username": "mal", "plugins": {"key-auth": {"key": "mal-key"}, "authz-casbin": {}}}
            ]
        })
    }

    #[test]
    fn consumer_and_group_plugins_merge_over_the_route() {
        let snap = consumer_snapshot();
        let mut s = snap.clone();
        for r in s["routes"].as_array_mut().unwrap() {
            r["upstream"] = json!({"nodes": {"up:80": 1}});
        }
        let cfg = compile(&Snapshot::from_json(&s.to_string()).unwrap(), 1);
        let route = &cfg.routes[0];
        let call = |key: &str| {
            let req = Req::get("/x").header("apikey", key);
            let mut ctx = PluginCtx::default();
            let out = crate::plugins::testutil::block_on(run(&cfg, route, &req.info(), &mut ctx));
            (out, ctx)
        };

        // ann: group recorder (rewrite, from the consumer side) then route recorder
        let (out, ctx) = call("ann-key");
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["group", "route"]);
        assert_eq!(
            ctx.consumer.as_ref().unwrap().custom_id.as_deref(),
            Some("c-9")
        );
        // ann's own limit-count (1/min) overrides the group's (100/min)
        let (out, _) = call("ann-key");
        assert_eq!(out.unwrap_err().status, 429);

        // bob has no plugins: unaffected by ann's quota
        let (out, ctx) = call("bob-key");
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["route"]);
    }

    #[test]
    fn consumers_with_broken_plugins_fail_closed() {
        let snap = consumer_snapshot();
        let (out, _) = exec(snap.clone(), Req::get("/x").header("apikey", "eve-key"));
        assert_eq!(out.unwrap_err().status, 503, "unknown consumer group");
        let (out, _) = exec(snap, Req::get("/x").header("apikey", "mal-key"));
        assert_eq!(out.unwrap_err().status, 503, "unsupported consumer plugin");
    }

    fn responder(tag: &str, priority: i32, body: Option<usize>) -> Value {
        let mut r = rec(tag, priority, "access");
        r["response"] = json!(true);
        if let Some(limit) = body {
            r["body"] = json!(limit);
        }
        r
    }

    fn resp_order(resp: &ResponseHeader) -> Vec<&str> {
        resp.headers
            .get_all("x-resp")
            .iter()
            .map(|v| v.to_str().unwrap())
            .collect()
    }

    #[test]
    fn response_phases_run_global_rules_then_the_effective_chain() {
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "key-auth": {},
                "test-recorder": responder("route", 1, None),
                "test-recorder-b": rec("not-a-responder", 2, "access")
            }}],
            "global_rules": [{"id": "g", "plugins": {
                "test-recorder-b": responder("global", 0, None)}}],
            "consumers": [{"username": "ann", "plugins": {
                "key-auth": {"key": "k"},
                "test-recorder": responder("consumer", 1, None)}}]
        });
        let filter = |ctx: &mut PluginCtx| {
            let mut resp = ResponseHeader::build(200, None).unwrap();
            let req = Req::get("/x");
            assert!(header_filters(&req.info(), &mut resp, ctx).is_none());
            resp_order(&resp)
                .iter()
                .map(|s| s.to_string())
                .collect::<Vec<_>>()
        };

        // rejected by key-auth before the consumer is known: the route's chain
        let (out, mut ctx) = exec(snap.clone(), Req::get("/x"));
        assert_eq!(out.unwrap_err().status, 401);
        assert_eq!(filter(&mut ctx), ["global", "route"]);

        // the consumer's plugin overrides the route's by name
        let (out, mut ctx) = exec(snap, Req::get("/x").header("apikey", "k"));
        assert!(out.is_ok());
        assert_eq!(filter(&mut ctx), ["global", "consumer"]);
        log(&Req::get("/x").info(), &mut ctx);
        let logged: Vec<_> = ctx
            .add_headers
            .iter()
            .filter(|(k, _)| k == "x-log")
            .map(|(_, v)| v.as_str())
            .collect();
        assert_eq!(logged, ["global", "consumer"]);
    }

    #[test]
    fn body_filters_get_the_body_in_order_each_truncated_to_its_limit() {
        let (_, mut ctx) = exec(
            json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": responder("a", 2, Some(4)),
                "test-recorder-b": responder("b", 1, Some(100))
            }}]}),
            Req::get("/x"),
        );
        let mut resp = ResponseHeader::build(200, None).unwrap();
        let wanted = header_filters(&Req::get("/x").info(), &mut resp, &mut ctx).unwrap();
        assert_eq!(wanted.limit(), 100);
        let mut body = b"hello world".to_vec();
        wanted.run(&mut body, &mut ctx);
        // a keeps its first 4 bytes and appends its tag; b appends after
        assert_eq!(body, b"hell[a][b]");
    }
}
