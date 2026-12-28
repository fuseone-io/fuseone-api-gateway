// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A plugin's `_meta.filter`, as APISIX's `meta_filter`: a `vars` expression
//! deciding whether the plugin runs for a request.
//!
//! As APISIX: the expression is evaluated once per request, in the first
//! phase the plugin has (the request phase, or for response-only plugins
//! the header filter), with that phase's variables; the decision then
//! holds for the plugin's later phases (APISIX caches it in `ctx`). An
//! invalid expression is refused when the configuration is compiled.

use crate::expr::Expr;
use crate::plugins::observability::var_text;
use crate::plugins::{
    Consumers, IoFuture, Outcome, Phase, Plugin, PluginCtx, PluginRef, RequestInfo, ResponseHeader,
};
use serde_json::Value;
use std::sync::Arc;

/// `plugin`, made to run only on the requests matching the `_meta.filter`
/// of `conf`; `plugin` itself when there is no filter.
pub fn wrap(plugin: PluginRef, conf: &Value) -> Result<PluginRef, String> {
    let Some(filter) = conf.get("_meta").and_then(|m| m.get("filter")) else {
        return Ok(plugin);
    };
    let filter = Expr::compile(filter)
        .map_err(|e| format!("failed to validate the 'vars' expression: {e}"))?;
    Ok(Arc::new(Filtered {
        inner: plugin,
        filter,
    }))
}

struct Filtered {
    inner: PluginRef,
    filter: Expr,
}

impl Filtered {
    /// This plugin's decision for the request, made on first use with
    /// `lookup` (the current phase's variables).
    fn matches(
        &self,
        req: &RequestInfo,
        ctx: &mut PluginCtx,
        lookup: impl Fn(&str, &PluginCtx) -> Option<String>,
    ) -> bool {
        let key = self as *const Self as usize;
        if let Some(&(_, decided)) = ctx.meta_filter.iter().find(|(k, _)| *k == key) {
            return decided;
        }
        let ctx_ref: &PluginCtx = ctx;
        let decided = self
            .filter
            .eval_lists(&|name| lookup(name, ctx_ref), &|name| {
                crate::vars::list(name, req, ctx_ref)
            });
        ctx.meta_filter.push((key, decided));
        decided
    }

    /// The decision, if one was made: the body filter has no request to
    /// evaluate against, and always follows the header filter.
    fn decided(&self, ctx: &PluginCtx) -> bool {
        let key = self as *const Self as usize;
        ctx.meta_filter.iter().any(|&(k, d)| k == key && d)
    }
}

impl Plugin for Filtered {
    fn name(&self) -> &'static str {
        self.inner.name()
    }
    fn priority(&self) -> i32 {
        self.inner.priority()
    }
    fn phase(&self) -> Phase {
        self.inner.phase()
    }
    fn is_auth(&self) -> bool {
        self.inner.is_auth()
    }
    fn request_phase(&self) -> bool {
        self.inner.request_phase()
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        if self.inner.request_phase()
            && self.matches(req, ctx, |n, c| {
                crate::vars::get(n, req, c).map(|v| v.into_owned())
            })
        {
            self.inner.access(req, ctx, consumers)
        } else {
            Outcome::Continue
        }
    }
    fn is_io(&self) -> bool {
        self.inner.is_io()
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        if self.inner.request_phase()
            && self.matches(req, ctx, |n, c| {
                crate::vars::get(n, req, c).map(|v| v.into_owned())
            })
        {
            self.inner.access_io(req, ctx, consumers)
        } else {
            Box::pin(async { Outcome::Continue })
        }
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.inner.request_body_limit()
    }
    fn on_response(&self) -> bool {
        self.inner.on_response()
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        let matched = {
            let resp: &ResponseHeader = resp;
            self.matches(req, ctx, |n, c| crate::vars::get_response(n, req, c, resp))
        };
        if matched {
            self.inner.header_filter(req, resp, ctx)
        } else {
            None
        }
    }
    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        if self.decided(ctx) {
            self.inner.body_filter(body, ctx);
        }
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if self.matches(req, ctx, |n, c| var_text(n, req, c)) {
            self.inner.log(req, ctx);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{Recorder, Req};
    use crate::plugins::{Consumers, Outcome, PluginCtx, PluginRef, ResponseHeader};
    use serde_json::{json, Value};
    use std::sync::Arc;

    fn recorder(tag: &str) -> PluginRef {
        Arc::new(Recorder::from_conf(
            "test-recorder",
            &json!({"tag": tag, "response": true, "body": 10}),
        ))
    }

    fn filtered(tag: &str, filter: Value) -> PluginRef {
        wrap(recorder(tag), &json!({"_meta": {"filter": filter}})).unwrap()
    }

    /// Runs every phase of `plugins` for `query`; returns the context, the
    /// response header and the body.
    fn run(plugins: &[&PluginRef], query: Option<&str>) -> (PluginCtx, ResponseHeader, Vec<u8>) {
        let mut req = Req::get("/x");
        req.query = query.map(str::to_string);
        let info = req.info();
        let mut ctx = PluginCtx::default();
        let mut resp = ResponseHeader::build(200, None).unwrap();
        let mut body = Vec::new();
        for p in plugins {
            assert!(matches!(
                p.access(&info, &mut ctx, &Consumers::default()),
                Outcome::Continue
            ));
        }
        for p in plugins {
            if p.header_filter(&info, &mut resp, &mut ctx).is_some() {
                p.body_filter(&mut body, &mut ctx);
            }
        }
        for p in plugins {
            p.log(&info, &mut ctx);
        }
        (ctx, resp, body)
    }

    fn tags(ctx: &PluginCtx) -> Vec<String> {
        ctx.add_headers
            .iter()
            .map(|(k, v)| format!("{k}={v}"))
            .collect()
    }

    #[test]
    fn the_plugin_runs_in_every_phase_only_when_the_filter_matches() {
        let p = filtered("r", json!([["arg_v", "==", "2"]]));
        let (ctx, resp, body) = run(&[&p], Some("v=2"));
        assert_eq!(tags(&ctx), ["x-order=r", "x-log=r"]);
        assert!(resp.headers.contains_key("x-resp"));
        assert_eq!(body, b"[r]");
        for query in [Some("v=1"), None] {
            let (ctx, resp, body) = run(&[&p], query);
            assert!(tags(&ctx).is_empty(), "{query:?}");
            assert!(!resp.headers.contains_key("x-resp"));
            assert!(body.is_empty());
        }
    }

    #[test]
    fn the_first_decision_holds_for_the_whole_request() {
        // APISIX keeps the result in the request's ctx: `status` has no value
        // in the access phase, so a filter on it is false there, and stays
        // false in the response phases where the status is known.
        let p = filtered("r", json!([["status", "==", "200"]]));
        let (ctx, resp, _) = run(&[&p], None);
        assert!(tags(&ctx).is_empty());
        assert!(!resp.headers.contains_key("x-resp"));
    }

    #[test]
    fn a_response_only_plugin_decides_in_its_first_response_phase() {
        // As APISIX: response-rewrite has no rewrite or access function, so
        // its filter is first evaluated in header_filter, status known.
        let p = wrap(
            Arc::new(Recorder::from_conf(
                "test-recorder",
                &json!({"tag": "r", "response": true, "response_only": true}),
            )),
            &json!({"_meta": {"filter": [["status", "==", "200"]]}}),
        )
        .unwrap();
        let (ctx, resp, _) = run(&[&p], None);
        assert!(resp.headers.contains_key("x-resp"));
        assert_eq!(tags(&ctx), ["x-log=r"]);
    }

    #[test]
    fn each_plugin_keeps_its_own_decision() {
        let a = filtered("a", json!([["arg_v", "==", "2"]]));
        let b = filtered("b", json!([["arg_v", "==", "1"]]));
        let (ctx, _, _) = run(&[&a, &b], Some("v=2"));
        assert_eq!(tags(&ctx), ["x-order=a", "x-log=a"]);
    }

    #[test]
    fn without_a_filter_the_plugin_is_left_alone() {
        let p = recorder("r");
        for conf in [
            json!({}),
            json!({"_meta": {"disable": false}}),
            json!({"_meta": {}}),
        ] {
            assert!(Arc::ptr_eq(&wrap(p.clone(), &conf).unwrap(), &p), "{conf}");
        }
    }

    #[test]
    fn an_invalid_filter_is_rejected_as_apisix_does() {
        for bad in [json!("x"), json!([["arg_v", "bogus", "1"]]), json!([1])] {
            let err = wrap(recorder("r"), &json!({"_meta": {"filter": bad}}))
                .err()
                .unwrap();
            assert!(
                err.starts_with("failed to validate the 'vars' expression: "),
                "{err}"
            );
        }
    }
}
