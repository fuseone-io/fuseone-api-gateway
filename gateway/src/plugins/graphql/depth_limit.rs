// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `graphql-depth-limit`: refuses queries whose braces nest deeper than
//! `max_depth` (braces in double-quoted strings do not count).

use super::{action, query, Action};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "graphql-depth-limit";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(range(min = 1, max = 100), extend("default" = 10))]
    max_depth: Option<i64>,
    #[schemars(extend("enum" = ["reject", "log"], "default" = "reject"))]
    action: Option<String>,
}

pub struct DepthLimit {
    max_depth: i64,
    action: Action,
}

impl DepthLimit {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let max_depth = c.max_depth.unwrap_or(10);
        if !(1..=100).contains(&max_depth) {
            return Err(invalid(NAME, "max_depth must be between 1 and 100"));
        }
        Ok(DepthLimit {
            max_depth,
            action: action(NAME, c.action.as_deref())?,
        })
    }
}

/// The deepest brace nesting of `query`, skipping double-quoted strings.
pub(crate) fn depth(query: &str) -> i64 {
    let (mut depth, mut max, mut in_string) = (0i64, 0i64, false);
    let mut bytes = query.bytes();
    while let Some(b) = bytes.next() {
        if in_string {
            match b {
                b'\\' => {
                    bytes.next();
                }
                b'"' => in_string = false,
                _ => {}
            }
        } else {
            match b {
                b'"' => in_string = true,
                b'{' => {
                    depth += 1;
                    max = max.max(depth);
                }
                b'}' => depth -= 1,
                _ => {}
            }
        }
    }
    max
}

impl Plugin for DepthLimit {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        505
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(super::BODY_LIMIT)
    }
    fn access(&self, _: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let q = match query(NAME, ctx) {
            Ok(Some((_, q))) => q,
            Ok(None) => return Outcome::Continue,
            Err(out) => return out,
        };
        let depth = depth(&q);
        if depth <= self.max_depth {
            return Outcome::Continue;
        }
        let msg = format!(
            "GraphQL query depth ({depth}) exceeds maximum of {}",
            self.max_depth
        );
        if self.action == Action::Log {
            log::warn!("{NAME}: {msg} (log-only mode)");
            return Outcome::Continue;
        }
        Outcome::Reply(Reply::message(400, &msg))
    }
}

#[cfg(test)]
mod tests {
    use super::super::testutil::{answer, post, q};
    use super::*;
    use serde_json::json;

    #[test]
    fn counts_brace_nesting_outside_strings() {
        assert_eq!(depth("{ a { b { c } } }"), 3);
        assert_eq!(depth(r#"{ a(s: "{{{{\"{") { b } }"#), 2);
        // unbalanced closing braces go negative and never count
        assert_eq!(depth("}}} {"), 0);
    }

    #[test]
    fn deep_queries_are_refused_unless_logging_only() {
        let p = DepthLimit::from_conf(&json!({"max_depth": 3})).unwrap();
        assert_eq!(answer(post(&p, &q("{ a { b { c } } }"))), None);
        assert_eq!(
            answer(post(&p, &q("{ a { b { c { d } } } }"))),
            Some((
                400,
                "{\"message\":\"GraphQL query depth (4) exceeds maximum of 3\"}\n".into()
            ))
        );
        let log = DepthLimit::from_conf(&json!({"max_depth": 1, "action": "log"})).unwrap();
        assert_eq!(answer(post(&log, &q("{ a { b } }"))), None);
        assert!(DepthLimit::from_conf(&json!({"max_depth": 0})).is_err());
        assert!(DepthLimit::from_conf(&json!({"action": "drop"})).is_err());
    }
}
