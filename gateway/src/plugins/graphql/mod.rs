// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! FuseOne's GraphQL plugins (wave 2), ported from `custom-plugins/`:
//! lightweight scans of the `query` of a JSON GraphQL request body, run in
//! the access phase. They behave as their Lua versions do, heuristics
//! included, so a route answers the same on APISIX and fuseone-gw.

pub mod allowlist;
pub mod complexity;
pub mod depth_limit;
pub mod introspection_guard;

use crate::plugins::{invalid, BuildError, Outcome, PluginCtx, Reply};
use serde_json::Value;

/// Request body read for the plugins (the Lua versions read it whole).
pub(crate) const BODY_LIMIT: usize = 64 << 20;

/// What the plugins do when a check fails.
#[derive(Debug, Clone, Copy, PartialEq)]
pub(crate) enum Action {
    Reject,
    Log,
}

pub(crate) fn action(plugin: &str, v: Option<&str>) -> Result<Action, BuildError> {
    match v {
        None | Some("reject") => Ok(Action::Reject),
        Some("log") => Ok(Action::Log),
        Some(other) => Err(invalid(
            plugin,
            format!("action {other:?} is not reject or log"),
        )),
    }
}

/// The JSON body and its non-empty string `query`, as the Lua plugins
/// read them: `Ok(None)` lets the request through unchecked. Bodies that
/// decode to a number, boolean or null make the Lua code fail (500).
pub(crate) fn query(plugin: &str, ctx: &PluginCtx) -> Result<Option<(Value, String)>, Outcome> {
    let body = match ctx.body(BODY_LIMIT) {
        Ok(Some(b)) => b,
        Ok(None) => return Ok(None),
        Err(e) => {
            log::error!("{plugin}: failed to read request body: {e}");
            return Err(Outcome::Reply(Reply::status_page(413)));
        }
    };
    let decoded: Value = match serde_json::from_slice(body) {
        Ok(v) => v,
        Err(e) => {
            log::warn!("{plugin}: failed to decode JSON body: {e}");
            return Ok(None);
        }
    };
    match &decoded {
        Value::Object(o) => match o.get("query") {
            Some(Value::String(q)) if !q.is_empty() => {
                let q = q.clone();
                Ok(Some((decoded, q)))
            }
            _ => Ok(None),
        },
        Value::Array(_) | Value::String(_) => Ok(None),
        _ => {
            log::error!("{plugin}: the request body is not a JSON object");
            Err(Outcome::Reply(Reply::status_page(500)))
        }
    }
}

#[cfg(test)]
pub(crate) mod testutil {
    use crate::plugins::testutil::Req;
    use crate::plugins::{Consumers, Outcome, Plugin, PluginCtx, RequestBody};

    /// Runs `p` on a POST with `body`.
    pub fn post(p: &dyn Plugin, body: &str) -> Outcome {
        let mut ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::copy_from_slice(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        };
        p.access(
            &Req::get("/").method("POST").info(),
            &mut ctx,
            &Consumers::default(),
        )
    }

    pub fn q(query: &str) -> String {
        serde_json::json!({ "query": query }).to_string()
    }

    /// Status and body of a reply.
    pub fn answer(out: Outcome) -> Option<(u16, String)> {
        match out {
            Outcome::Reply(r) => Some((r.status, r.body)),
            Outcome::Continue => None,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::testutil::{answer, post};
    use super::*;

    #[test]
    fn bodies_without_a_query_are_let_through_and_scalars_fail_as_in_lua() {
        let p = depth_limit::DepthLimit::from_conf(&serde_json::json!({"max_depth": 1})).unwrap();
        for body in [
            "",
            "not json",
            r#"{"variables":{}}"#,
            r#"{"query":5}"#,
            r#"{"query":""}"#,
            r#""x""#,
            "[1]",
        ] {
            assert_eq!(answer(post(&p, body)), None, "{body}");
        }
        for body in ["5", "true", "null"] {
            assert_eq!(answer(post(&p, body)).map(|a| a.0), Some(500), "{body}");
        }
    }
}
