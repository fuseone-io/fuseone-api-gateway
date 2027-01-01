// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Runs a request through the plugins in APISIX order:
//!
//! 1. global rules, rewrite phase
//! 2. `pre` platform flows that apply, rewrite phase
//! 3. route plugins (route > plugin config > service), rewrite phase
//! 4. once a consumer is identified: one bound to a service is refused on
//!    the routes of any other; its group's and its own plugins are merged
//!    over the route's, and the rewrite phase of the plugins it adds runs
//! 5. `post` platform flows that apply, rewrite phase
//! 6. global rules, `pre` flows, merged plugins, access phase
//! 7. the plan's independent request lists in published order
//! 8. `post` platform flows, access phase
//!
//! and then, on the response, the header, body and log phases of the same
//! plugins in the same order. Platform flows are not APISIX: they are the
//! platform's policies, which a route can neither override nor disable.

use crate::engine::{Compiled, CompiledFlow, CompiledRoute};
use crate::plugins::observability::fuseone_timing;
use crate::plugins::transform::data_masking;
use crate::plugins::transform::response_body::{self, Discard};
use crate::plugins::{
    Consumer, Consumers, Outcome, Phase, Plugin, PluginCtx, PluginRef, Reply, RequestInfo,
    ResponseHeader,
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

/// The plugins of `chain` that have a response phase.
fn responders<'a>(chain: impl Iterator<Item = &'a PluginRef>) -> Vec<PluginRef> {
    chain.filter(|p| p.on_response()).cloned().collect()
}

/// The response plugins: global rules, `pre` flows, `chain`, `post` flows.
fn respond<'a>(
    cfg: &'a Compiled,
    flows: &[&'a CompiledFlow],
    chain: impl Iterator<Item = &'a PluginRef>,
) -> Vec<PluginRef> {
    let staged = |post: bool| {
        flows
            .iter()
            .filter(move |f| f.post == post)
            .flat_map(|f| f.plugins.iter())
    };
    responders(
        cfg.global
            .iter()
            .chain(staged(false))
            .chain(chain)
            .chain(staged(true)),
    )
}

/// Runs the plugins of a request; `flows` are the platform flows that apply
/// to it ([`Compiled::flows_for`]).
pub async fn run(
    cfg: &Compiled,
    route: &CompiledRoute,
    flows: &[&CompiledFlow],
    req: &RequestInfo<'_>,
    ctx: &mut PluginCtx,
) -> Result<(), Reply> {
    if let Some(err) = cfg.global_error.as_ref().or(route.error.as_ref()) {
        warn!("route {} refused: {err}", route.id);
        return Err(unavailable());
    }
    if let Some(f) = flows.iter().find(|f| f.error.is_some()) {
        warn!(
            "route {} refused: platform flow {}: {}",
            route.id,
            f.id,
            f.error.as_deref().unwrap_or_default()
        );
        return Err(unavailable());
    }
    if route.plan.is_some()
        && (cfg.global.iter().any(|p| p.is_auth()) || flows.iter().any(|f| f.auth))
    {
        warn!(
            "route {} refused: competing platform authentication",
            route.id
        );
        return Err(unavailable());
    }
    let consumers = &cfg.consumers;
    ctx.plugin_metadata = cfg.plugin_metadata.clone();
    ctx.route_meta = Some(route.meta.clone());
    let flow_plugins = || flows.iter().flat_map(|f| f.plugins.iter());
    let timing = cfg
        .global
        .iter()
        .chain(flow_plugins())
        .chain(&route.plugins);
    if ctx.timing.is_none() && timing.into_iter().any(|p| p.name() == fuseone_timing::NAME) {
        ctx.timing = Some(Box::default());
    }
    let staged = |post: bool| {
        flows
            .iter()
            .filter(move |f| f.post == post)
            .flat_map(|f| f.plugins.iter())
    };
    let pre = || staged(false).map(|p| p.as_ref());
    let post = || staged(true).map(|p| p.as_ref());
    let global = || cfg.global.iter().map(|p| p.as_ref());
    let own = || route.plugins.iter().map(|p| p.as_ref());
    // The plan the call was admitted under (set only on bound routes).
    let plan = match ctx.plan.as_ref() {
        Some(s) => match cfg.access.compiled(&s.plan) {
            Some(p) => Some(p),
            None => {
                warn!(
                    "route {} refused: plan {} is not in the set",
                    route.id, s.plan
                );
                return Err(unavailable());
            }
        },
        None => None,
    };
    let plan_flows: Vec<_> =
        plan.map_or_else(Vec::new, |p| p.flows_for(req.method, req.path).collect());
    let plan_request = || {
        plan_flows
            .iter()
            .flat_map(|f| f.request.iter())
            .map(|p| p.as_ref())
    };
    // Keep each response list in order while unwinding the matching
    // flows. Save their plugins on this call, across snapshot changes.
    let plan_all = || {
        plan_flows
            .iter()
            .flat_map(|f| &f.request)
            .chain(plan_flows.iter().rev().flat_map(|f| &f.response))
    };
    ctx.responders = respond(cfg, flows, route.plugins.iter().chain(plan_all()));

    step(global(), Phase::Rewrite, req, ctx, consumers).await?;
    step(pre(), Phase::Rewrite, req, ctx, consumers).await?;
    step(own(), Phase::Rewrite, req, ctx, consumers).await?;

    let consumer = ctx.consumer.clone();
    bound(consumer.as_deref(), route)?;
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
            ctx.responders = respond(cfg, flows, merged.iter().copied().chain(plan_all()));
            step(added, Phase::Rewrite, req, ctx, consumers).await?;
            Some(merged)
        }
        _ => None,
    };
    step(post(), Phase::Rewrite, req, ctx, consumers).await?;
    bound(ctx.consumer.as_deref(), route)?;

    step(global(), Phase::Access, req, ctx, consumers).await?;
    step(pre(), Phase::Access, req, ctx, consumers).await?;
    match merged {
        Some(list) => {
            step(
                list.into_iter().map(|p| p.as_ref()),
                Phase::Access,
                req,
                ctx,
                consumers,
            )
            .await?
        }
        None => step(own(), Phase::Access, req, ctx, consumers).await?,
    }
    // A native plugin's phase must not move it ahead of a preceding
    // plan policy (including a refusal).
    for p in plan_request() {
        step(std::iter::once(p), p.phase(), req, ctx, consumers).await?;
    }
    step(post(), Phase::Access, req, ctx, consumers).await?;
    bound(ctx.consumer.as_deref(), route)
}

/// Refuses a consumer bound to a service on a route of another, or of none.
/// Checked wherever a consumer may have been identified: before its own
/// plugins run, and before the request is proxied.
fn bound(consumer: Option<&Consumer>, route: &CompiledRoute) -> Result<(), Reply> {
    match consumer {
        Some(c) if !c.serves(route.service_id.as_deref()) => Err(Reply::message(
            403,
            "The consumer is not allowed on this API",
        )),
        _ => Ok(()),
    }
}

/// A response body held for the filters, counted in
/// `fuseone_gw_response_body_buffered_bytes` until it is taken or dropped.
pub struct Held(Vec<u8>);

impl Held {
    /// Keeps what of `chunk` fits within `limit` bytes in all.
    pub fn push(&mut self, chunk: &[u8], limit: usize) {
        let room = limit.saturating_sub(self.0.len());
        let kept = &chunk[..chunk.len().min(room)];
        let (len, capacity) = (self.0.len(), self.0.capacity());
        if capacity - len < kept.len() {
            // doubling, but never past the limit
            let want = capacity.saturating_mul(2).max(len + kept.len()).min(limit);
            self.0.reserve_exact(want - len);
        }
        self.0.extend_from_slice(kept);
        crate::metrics::metrics()
            .response_body_buffered
            .add(kept.len() as i64);
    }

    /// The body, no longer counted.
    pub fn take(mut self) -> Vec<u8> {
        let body = std::mem::take(&mut self.0);
        crate::metrics::metrics()
            .response_body_buffered
            .sub(body.len() as i64);
        body
    }
}

impl Drop for Held {
    fn drop(&mut self) {
        crate::metrics::metrics()
            .response_body_buffered
            .sub(self.0.len() as i64);
    }
}

/// The body filters a response needs: (responder index, byte limit).
#[derive(Debug)]
pub struct BodyFilters {
    steps: Vec<(usize, usize)>,
    buffer_limit: usize,
    /// Bytes the upstream declared, within the buffer: held in one
    /// allocation rather than grown by doubling.
    expected: usize,
}

impl BodyFilters {
    /// How many body bytes to buffer for them.
    pub fn limit(&self) -> usize {
        self.buffer_limit
    }

    /// An empty body to hold, sized for what the upstream declared.
    pub fn hold(&self) -> Held {
        Held(Vec::with_capacity(self.expected))
    }

    /// Runs the body filters over the whole (buffered) body.
    pub fn run(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        // as buffered: at most the limit and one byte
        crate::metrics::metrics()
            .response_body_size
            .with_label_values(&["received"])
            .observe(body.len() as f64);
        // A masking filter needs the whole document, whichever step reads
        // it first; the buffer holds a byte more to tell.
        if self.buffer_limit != 0 && ctx.response_mask_limit.is_some_and(|m| body.len() > m) {
            response_body::discard(ctx, Discard::TooLarge);
        }
        let plugins = std::mem::take(&mut ctx.responders);
        for &(i, limit) in &self.steps {
            // Zero is a deliberate replacement. Other filters cannot mask
            // a partial document or decode a truncated compressed stream.
            if limit != 0
                && body.len() > limit
                && (ctx.response_mask_limit.is_some() || ctx.response_encoding.is_some())
            {
                response_body::discard(ctx, Discard::TooLarge);
            }
            if ctx.response_body_discarded.is_some() {
                body.clear();
                break;
            }
            body.truncate(limit);
            plugins[i].body_filter(body, ctx);
            if ctx.response_body_discarded.is_some() {
                body.clear();
                break;
            }
        }
        ctx.responders = plugins;
    }
}

/// Runs the header phase of the request's response plugins. Returns the body
/// filters to run, if any plugin wants the body.
pub async fn header_filters(
    req: &RequestInfo<'_>,
    resp: &mut ResponseHeader,
    ctx: &mut PluginCtx,
) -> Option<BodyFilters> {
    // The upstream's length, as sent: a plugin may drop the header.
    let bodiless = req.method == "HEAD" || matches!(resp.status.as_u16(), 204 | 304);
    let declared = resp
        .headers
        .get("content-length")
        .filter(|_| !bodiless)
        .and_then(|v| v.to_str().ok()?.trim().parse::<u64>().ok());
    let plugins = std::mem::take(&mut ctx.responders);
    let mut wanted = Vec::new();
    for (i, p) in plugins.iter().enumerate() {
        let started = ctx.timing.is_some().then(Instant::now);
        let limit = if p.is_response_io() {
            p.header_filter_io(req, resp, ctx).await
        } else {
            p.header_filter(req, resp, ctx)
        };
        timed(ctx, p.name(), started);
        if let Some(limit) = limit {
            wanted.push((i, limit));
        }
    }
    ctx.responders = plugins;
    let first = wanted.first()?.1;
    // Only active data-masking filters reject a declared length before
    // headers. xml-json shares the whole-body buffer limit but keeps its
    // chosen status on overflow. A literal replacement reads no input.
    if let Some(n) = declared.filter(|_| first != 0 && ctx.response_body_discarded.is_none()) {
        if wanted
            .iter()
            .any(|&(i, limit)| n > limit as u64 && ctx.responders[i].name() == data_masking::NAME)
        {
            response_body::discard(ctx, Discard::TooLarge);
        }
    }
    // A single spare byte distinguishes an exact fit from a longer body.
    let buffer_limit = if ctx.response_body_discarded.is_some() {
        let _ = resp.set_status(502);
        0
    } else if first == 0 {
        0
    } else if let Some(limit) = ctx.response_mask_limit {
        first.min(limit).saturating_add(1)
    } else if ctx.response_encoding.is_some() {
        first.saturating_add(1)
    } else {
        wanted.iter().map(|(_, limit)| *limit).max()?
    };
    let expected = declared.map_or(0, |n| n.min(buffer_limit as u64) as usize);
    Some(BodyFilters {
        steps: wanted,
        buffer_limit,
        expected,
    })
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
        let flows = cfg.flows_for(&req.info(), &ctx);
        let out =
            crate::plugins::testutil::block_on(run(&cfg, route, &flows, &req.info(), &mut ctx));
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
            let flows = cfg.flows_for(&req.info(), &ctx);
            let out =
                crate::plugins::testutil::block_on(run(&cfg, route, &flows, &req.info(), &mut ctx));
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
            assert!(crate::plugins::testutil::block_on(header_filters(
                &req.info(),
                &mut resp,
                ctx
            ))
            .is_none());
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
        let wanted = crate::plugins::testutil::block_on(header_filters(
            &Req::get("/x").info(),
            &mut resp,
            &mut ctx,
        ))
        .unwrap();
        assert_eq!(wanted.limit(), 100);
        let mut body = b"hello world".to_vec();
        wanted.run(&mut body, &mut ctx);
        // a keeps its first 4 bytes and appends its tag; b appends after
        assert_eq!(body, b"hell[a][b]");
    }

    fn flow(id: &str, stage: &str, plugins: Value) -> Value {
        json!({"id": id, "stage": stage, "plugins": plugins})
    }

    #[test]
    fn platform_flows_wrap_the_route_per_phase() {
        // global, pre flows, route (+consumer), post flows; rewrite then access
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route-rewrite", 5, "rewrite"),
                "test-recorder-b": rec("route-access", 5, "access")}}],
            "global_rules": [{"id": "g", "plugins": {
                "test-recorder": rec("global-access", 1, "access")}}],
            "platform_flows": [
                flow("post", "post", json!({
                    "test-recorder": rec("post-rewrite", 1, "rewrite"),
                    "test-recorder-b": rec("post-access", 1, "access")})),
                flow("pre", "pre", json!({
                    "test-recorder": rec("pre-rewrite", 1, "rewrite"),
                    "test-recorder-b": rec("pre-access", 1, "access")}))
            ]
        });
        let (out, ctx) = exec(snap, Req::get("/x"));
        assert!(out.is_ok());
        assert_eq!(
            order(&ctx),
            [
                "pre-rewrite",
                "route-rewrite",
                "post-rewrite",
                "global-access",
                "pre-access",
                "route-access",
                "post-access"
            ]
        );
    }

    #[test]
    fn platform_flows_run_by_priority_then_id() {
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x"}],
            "platform_flows": [
                {"id": "b", "plugins": {"test-recorder": rec("b", 1, "access")}},
                {"id": "a", "plugins": {"test-recorder": rec("a", 1, "access")}},
                {"id": "z", "priority": 10, "plugins": {"test-recorder": rec("z", 1, "access")}},
                {"id": "off", "status": 0, "priority": 99,
                 "plugins": {"test-recorder": rec("off", 1, "access")}}
            ]
        });
        let (_, ctx) = exec(snap, Req::get("/x"));
        assert_eq!(order(&ctx), ["z", "a", "b"]);
    }

    #[test]
    fn platform_flows_apply_where_their_conditions_match() {
        let snap = json!({
            "routes": [{"id": "r", "uris": ["/x", "/admin/*"]}],
            "platform_flows": [
                {"id": "admin", "uris": ["/admin/*"],
                 "plugins": {"test-recorder": rec("admin", 3, "access")}},
                {"id": "posts", "methods": ["POST"],
                 "plugins": {"test-recorder": rec("posts", 2, "access")}},
                {"id": "flagged", "vars": [["arg_flag", "==", "1"]],
                 "plugins": {"test-recorder": rec("flagged", 1, "access")}},
                {"id": "other-host", "hosts": ["other.example.com"],
                 "plugins": {"test-recorder": rec("other-host", 0, "access")}}
            ]
        });
        let (_, ctx) = exec(snap.clone(), Req::get("/x"));
        assert!(order(&ctx).is_empty());
        let (_, ctx) = exec(snap.clone(), Req::get("/admin/users?flag=1"));
        assert_eq!(order(&ctx), ["admin", "flagged"]);
        let mut post = Req::get("/x");
        post.method = "POST".into();
        let (_, ctx) = exec(snap, post);
        assert_eq!(order(&ctx), ["posts"]);
    }

    #[test]
    fn a_route_cannot_override_a_platform_flow_plugin() {
        // the flow's plugin runs as its own instance, even when the route
        // configures (or disables) a plugin of the same name
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": {"tag": "route", "priority": 1, "phase": "access",
                                  "_meta": {"disable": true}}}}],
            "platform_flows": [flow("f", "pre", json!({
                "test-recorder": rec("flow", 1, "access")}))]
        });
        let (_, ctx) = exec(snap, Req::get("/x"));
        assert_eq!(order(&ctx), ["flow"]);
    }

    #[test]
    fn a_platform_flow_rejection_stops_the_request() {
        let mut deny = rec("deny", 1, "access");
        deny["reject"] = json!(true);
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route", 1, "access")}}],
            "platform_flows": [flow("f", "pre", json!({"test-recorder": deny}))]
        });
        let (out, ctx) = exec(snap, Req::get("/x"));
        assert!(out.is_err());
        assert_eq!(order(&ctx), ["deny"]);
    }

    #[test]
    fn a_broken_platform_flow_fails_closed_where_it_applies() {
        let snap = json!({
            "routes": [{"id": "r", "uris": ["/x", "/y"], "plugins": {
                "test-recorder": rec("route", 1, "access")}}],
            "platform_flows": [{"id": "f", "uris": ["/y"],
                                "plugins": {"no-such-plugin": {}}}]
        });
        let (out, ctx) = exec(snap.clone(), Req::get("/x"));
        assert!(out.is_ok());
        assert_eq!(order(&ctx), ["route"]);
        let (out, _) = exec(snap, Req::get("/y"));
        assert_eq!(out.unwrap_err().status, 503);
    }

    #[test]
    fn response_phases_include_platform_flows_in_request_order() {
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": responder("route", 1, None)}}],
            "global_rules": [{"id": "g", "plugins": {
                "test-recorder": responder("global", 1, None)}}],
            "platform_flows": [
                flow("post", "post", json!({"test-recorder": responder("post", 1, None)})),
                flow("pre", "pre", json!({"test-recorder": responder("pre", 1, None)}))
            ]
        });
        let (_, mut ctx) = exec(snap, Req::get("/x"));
        let mut resp = ResponseHeader::build(200, None).unwrap();
        assert!(crate::plugins::testutil::block_on(header_filters(
            &Req::get("/x").info(),
            &mut resp,
            &mut ctx
        ))
        .is_none());
        assert_eq!(resp_order(&resp), ["global", "pre", "route", "post"]);
    }

    #[test]
    fn a_declared_length_past_the_mask_limit_is_refused_before_the_headers() {
        // response-rewrite runs first and drops the upstream Content-Length
        let snap = json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
            "data-masking": {"rules": [{"path": "$.a"}], "max_body_size": 10},
            "response-rewrite": {"filters": [{"regex": "x", "replace": "y"}]}}}]});
        let respond = |method: &str, status: u16, headers: &[(&str, &str)]| {
            let req = || {
                let mut req = Req::get("/x");
                req.method = method.into();
                req
            };
            let (_, mut ctx) = exec(snap.clone(), req());
            let mut resp = ResponseHeader::build(status, None).unwrap();
            resp.insert_header("content-type", "application/json")
                .unwrap();
            for (k, v) in headers {
                resp.insert_header(k.to_string(), v.to_string()).unwrap();
            }
            let filters = crate::plugins::testutil::block_on(header_filters(
                &req().info(),
                &mut resp,
                &mut ctx,
            ));
            (
                resp.status.as_u16(),
                filters.map(|f| f.buffer_limit),
                ctx.response_body_discarded,
            )
        };
        assert_eq!(
            respond("GET", 200, &[("content-length", "10")]),
            (200, Some(11), None)
        );
        assert_eq!(respond("GET", 200, &[]), (200, Some(11), None));
        // compressed or not, more bytes than the limit will come
        for encoding in ["identity", "gzip"] {
            let headers = [("content-length", "11"), ("content-encoding", encoding)];
            assert_eq!(
                respond("GET", 200, &headers),
                (502, Some(0), Some(Discard::TooLarge)),
                "{encoding}"
            );
        }
        // no body comes: the length is the document's
        for (method, status) in [("HEAD", 200), ("GET", 204), ("GET", 304)] {
            let got = respond(method, status, &[("content-length", "11")]);
            assert_eq!((got.0, got.2), (status, None), "{method} {status}");
        }
    }

    #[test]
    fn xml_json_keeps_its_status_unless_masking_refuses_the_declared_length() {
        let check = |status: u16, mask: Option<usize>| {
            let mut plugins = json!({"xml-json": {"max_body_size": 10, "fault_status": 422}});
            if let Some(limit) = mask {
                plugins["data-masking"] =
                    json!({"max_body_size": limit, "rules": [{"path": "$.a"}]});
            }
            let snap = json!({"routes": [{"id": "r", "uri": "/x", "plugins": plugins}]});
            let (_, mut ctx) = exec(snap, Req::get("/x"));
            let mut resp = ResponseHeader::build(status, None).unwrap();
            resp.insert_header("content-type", "application/xml")
                .unwrap();
            resp.insert_header("content-length", "11").unwrap();
            let filters = crate::plugins::testutil::block_on(header_filters(
                &Req::get("/x").info(),
                &mut resp,
                &mut ctx,
            ))
            .unwrap();
            let mut body = b"<a>xxxx</a>".to_vec();
            body.truncate(filters.limit());
            filters.run(&mut body, &mut ctx);
            assert!(body.is_empty());
            assert_eq!(ctx.response_body_discarded, Some(Discard::TooLarge));
            resp.status.as_u16()
        };
        assert_eq!(check(200, None), 200);
        assert_eq!(check(500, None), 422);
        assert_eq!(check(500, Some(11)), 422);
        assert_eq!(check(500, Some(10)), 502);
    }

    #[test]
    fn the_mask_limit_bounds_the_received_body_for_every_step() {
        let filtered = json!({"filters": [{"regex": "x", "replace": "y"}]});
        let replaced = json!({"body": r#"{"a":"x"}"#});
        let run = |rewrite: &Value, body: &[u8], length: Option<usize>| {
            let snap = json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
                "data-masking": {"rules": [{"path": "$.a"}], "max_body_size": 10},
                "response-rewrite": rewrite}}]});
            let (_, mut ctx) = exec(snap, Req::get("/x"));
            let mut resp = ResponseHeader::build(200, None).unwrap();
            resp.insert_header("content-type", "application/json")
                .unwrap();
            if let Some(n) = length {
                resp.insert_header("content-length", n.to_string()).unwrap();
            }
            let req = Req::get("/x");
            let filters = crate::plugins::testutil::block_on(header_filters(
                &req.info(),
                &mut resp,
                &mut ctx,
            ))
            .unwrap();
            let mut body = body[..body.len().min(filters.limit())].to_vec();
            filters.run(&mut body, &mut ctx);
            (resp.status.as_u16(), body, ctx.response_body_discarded)
        };
        let fits = br#"{"a":"xx"}"#; // 10 bytes
        let over = br#"{"a":"xxx"}"#;
        assert_eq!(
            run(&filtered, fits, None),
            (200, br#"{"a":"***"}"#.to_vec(), None)
        );
        // the rewrite, run first, has a longer limit of its own
        assert_eq!(
            run(&filtered, over, None),
            (200, vec![], Some(Discard::TooLarge))
        );
        // a body replaced before any step reads it is not the upstream's
        for length in [None, Some(over.len())] {
            let (status, body, discarded) = run(&replaced, over, length);
            assert_eq!((status, discarded), (200, None), "{length:?}");
            assert_eq!(body, br#"{"a":"***"}"#, "{length:?}");
        }
    }

    #[test]
    fn the_held_body_is_sized_from_the_declared_length_within_the_limit() {
        let snap = json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
            "data-masking": {"rules": [{"path": "$.a"}], "max_body_size": 1000}}}]});
        let rewrite = json!({"routes": [{"id": "r", "uri": "/x", "plugins": {
            "response-rewrite": {"filters": [{"regex": "x", "replace": "y"}],
                                 "max_resp_body_size": 1000}}}]});
        let hold_for = |snap: &Value, length: Option<&str>| {
            let (_, mut ctx) = exec(snap.clone(), Req::get("/x"));
            let mut resp = ResponseHeader::build(200, None).unwrap();
            resp.insert_header("content-type", "application/json")
                .unwrap();
            if let Some(n) = length {
                resp.insert_header("content-length", n).unwrap();
            }
            crate::plugins::testutil::block_on(header_filters(
                &Req::get("/x").info(),
                &mut resp,
                &mut ctx,
            ))
            .unwrap()
            .hold()
        };
        let hold = |length| hold_for(&snap, length);
        let mut held = hold(Some("600"));
        assert_eq!(held.0.capacity(), 600);
        for _ in 0..6 {
            held.push(&[b'x'; 100], 1001);
        }
        assert_eq!(
            (held.0.len(), held.0.capacity()),
            (600, 600),
            "no reallocation"
        );
        assert_eq!(hold(Some("1000")).0.capacity(), 1000);
        // never past the buffer, whatever the upstream claims
        assert_eq!(hold_for(&rewrite, Some("1000000000000")).0.capacity(), 1000);
        assert!(hold(None).0.capacity() == 0 && hold(Some("x")).0.capacity() == 0);
        // grown, but never past the limit
        let mut held = hold(None);
        for _ in 0..20 {
            held.push(&[b'x'; 70], 1001);
            assert!(held.0.capacity() <= 1001, "{}", held.0.capacity());
        }
        assert_eq!(held.0.len(), 1001);
    }

    #[test]
    fn a_platform_flow_can_authenticate_for_every_route() {
        let snap = json!({
            "routes": [{"id": "r", "uri": "/x", "plugins": {
                "test-recorder": rec("route", 1, "access")}}],
            "platform_flows": [flow("auth", "pre", json!({"key-auth": {}}))],
            "consumers": [{"username": "ann", "plugins": {
                "key-auth": {"key": "k"},
                "test-recorder-b": rec("consumer", 0, "access")}}]
        });
        let (out, _) = exec(snap.clone(), Req::get("/x"));
        assert_eq!(out.unwrap_err().status, 401);
        let (out, ctx) = exec(snap, Req::get("/x").header("apikey", "k"));
        assert!(out.is_ok());
        assert_eq!(ctx.consumer.as_ref().unwrap().username, "ann");
        assert_eq!(order(&ctx), ["route", "consumer"]);
    }
}
