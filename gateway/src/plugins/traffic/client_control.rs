// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `client-control`: caps the request body size (nginx's
//! client_max_body_size, per route).

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "client-control";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    max_body_size: Option<i64>,
}

#[derive(Debug)]
pub struct ClientControl {
    /// 0: no limit.
    max_body_size: Option<u64>,
}

impl ClientControl {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let max_body_size = match c.max_body_size {
            Some(n) if n < 0 => return Err(invalid(NAME, "max_body_size must be at least 0")),
            n => n.map(|n| n as u64),
        };
        Ok(ClientControl { max_body_size })
    }
}

impl Plugin for ClientControl {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        22000
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let Some(max) = self.max_body_size else {
            return Outcome::Continue;
        };
        if max > 0 {
            let declared = req
                .header("content-length")
                .and_then(|v| v.trim().parse::<u64>().ok());
            let read = ctx.request_body.as_ref().map(|b| b.data.len() as u64);
            if declared.or(read).is_some_and(|n| n > max) {
                return Outcome::Reply(Reply::status_page(413));
            }
        }
        // checked again as the body streams upstream
        ctx.client_max_body_size = Some(max);
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn run(conf: Value, req: Req, ctx: &mut PluginCtx) -> Option<u16> {
        let p = ClientControl::from_conf(&conf).unwrap();
        match p.access(&req.info(), ctx, &Consumers::default()) {
            Outcome::Reply(r) => Some(r.status),
            Outcome::Continue => None,
        }
    }

    #[test]
    fn declared_bodies_over_the_limit_are_refused() {
        let mut ctx = PluginCtx::default();
        let big = Req::get("/").method("POST").header("content-length", "11");
        assert_eq!(run(json!({"max_body_size": 10}), big, &mut ctx), Some(413));
        let ok = Req::get("/").method("POST").header("content-length", "10");
        assert_eq!(run(json!({"max_body_size": 10}), ok, &mut ctx), None);
        assert_eq!(
            ctx.client_max_body_size,
            Some(10),
            "streamed bodies are checked too"
        );
    }

    #[test]
    fn bodies_read_for_other_plugins_are_checked_here() {
        let mut ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::from_static(b"0123456789x"),
                complete: true,
                declared: None,
            }),
            ..Default::default()
        };
        assert_eq!(
            run(json!({"max_body_size": 10}), Req::get("/"), &mut ctx),
            Some(413)
        );
    }

    #[test]
    fn zero_or_absent_means_no_limit() {
        let mut ctx = PluginCtx::default();
        let big = Req::get("/").header("content-length", "999999");
        assert_eq!(run(json!({"max_body_size": 0}), big, &mut ctx), None);
        assert_eq!(ctx.client_max_body_size, Some(0));
        let mut ctx = PluginCtx::default();
        assert_eq!(run(json!({}), Req::get("/"), &mut ctx), None);
        assert_eq!(ctx.client_max_body_size, None);
        assert!(ClientControl::from_conf(&json!({"max_body_size": -1})).is_err());
    }
}
