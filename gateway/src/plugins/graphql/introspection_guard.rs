// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `graphql-introspection-guard`: refuses queries that mention `__schema`
//! or `__type` (not `__typename`), unless their operation name is allowed.

use super::{action, query, Action};
use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::LazyLock;

const NAME: &str = "graphql-introspection-guard";

/// The schema's meta-fields as whole names: `__typename`, which every
/// client may ask for, is not one of them.
static INTROSPECTION: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"(?-u)\b(?:__schema|__type)\b").unwrap());
static OPERATION: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"(?-u)(?:query|mutation|subscription)\s+(\w+)").unwrap());

fn yes() -> bool {
    true
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "yes")]
    block_introspection: bool,
    #[serde(default)]
    allowed_operation_names: Vec<String>,
    #[schemars(extend("enum" = ["reject", "log"], "default" = "reject"))]
    action: Option<String>,
}

pub struct IntrospectionGuard {
    block: bool,
    allowed: Vec<String>,
    action: Action,
}

impl IntrospectionGuard {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        Ok(IntrospectionGuard {
            block: c.block_introspection,
            allowed: c.allowed_operation_names,
            action: action(NAME, c.action.as_deref())?,
        })
    }

    /// The operation name: the body's `operationName`, else the query's.
    /// A JSON null counts as a name (Lua's cjson.null is truthy) that
    /// matches nothing.
    fn allowed(&self, decoded: &Value, query: &str) -> bool {
        let name = match decoded.get("operationName") {
            None | Some(Value::Bool(false)) => None,
            Some(Value::String(s)) if s.is_empty() => None,
            Some(v) => Some(v.as_str().map(str::to_string)),
        };
        let name = match name {
            Some(given) => given,
            None => OPERATION
                .captures(query)
                .and_then(|c| c.get(1))
                .map(|m| m.as_str().to_string()),
        };
        name.is_some_and(|n| self.allowed.contains(&n))
    }
}

impl Plugin for IntrospectionGuard {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        503
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.block.then_some(super::BODY_LIMIT)
    }
    fn access(&self, _: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if !self.block {
            return Outcome::Continue;
        }
        let (decoded, q) = match query(NAME, ctx) {
            Ok(Some(found)) => found,
            Ok(None) => return Outcome::Continue,
            Err(out) => return out,
        };
        if !INTROSPECTION.is_match(&q) {
            return Outcome::Continue;
        }
        if !self.allowed.is_empty() && self.allowed(&decoded, &q) {
            return Outcome::Continue;
        }
        if self.action == Action::Log {
            log::warn!("{NAME}: GraphQL introspection detected (log-only mode)");
            return Outcome::Continue;
        }
        Outcome::Reply(Reply::message(403, "GraphQL introspection is not allowed"))
    }
}

#[cfg(test)]
mod tests {
    use super::super::testutil::{answer, post, q};
    use super::*;
    use serde_json::json;

    const BLOCKED: Option<(u16, &str)> = Some((
        403,
        "{\"message\":\"GraphQL introspection is not allowed\"}\n",
    ));

    fn check(p: &IntrospectionGuard, body: &str) -> Option<(u16, String)> {
        answer(post(p, body))
    }

    #[test]
    fn introspection_is_refused_unless_the_operation_is_allowed() {
        let p = IntrospectionGuard::from_conf(
            &json!({"allowed_operation_names": ["IntrospectionQuery"]}),
        )
        .unwrap();
        let blocked = BLOCKED.map(|(s, b)| (s, b.to_string()));
        assert_eq!(check(&p, &q("{ __schema { types { name } } }")), blocked);
        assert_eq!(check(&p, &q("{ __type(name: \"U\") { name } }")), blocked);
        assert_eq!(check(&p, &q("{ me { id } }")), None);
        assert_eq!(
            check(&p, &q("query IntrospectionQuery { __schema { a } }")),
            None
        );
        let named = |name: Value| {
            json!({"query": "query IntrospectionQuery { __schema { a } }", "operationName": name})
                .to_string()
        };
        assert_eq!(check(&p, &named(json!("IntrospectionQuery"))), None);
        assert_eq!(check(&p, &named(json!("Other"))), blocked);
        assert_eq!(check(&p, &named(Value::Null)), blocked);
        assert_eq!(check(&p, &named(json!(""))), None);
        let off = IntrospectionGuard::from_conf(&json!({"block_introspection": false})).unwrap();
        assert_eq!(check(&off, &q("{ __schema { a } }")), None);
        let log = IntrospectionGuard::from_conf(&json!({"action": "log"})).unwrap();
        assert_eq!(check(&log, &q("{ __schema { a } }")), None);
    }

    #[test]
    fn typename_is_not_introspection() {
        let p = IntrospectionGuard::from_conf(&json!({})).unwrap();
        assert!(check(&p, &q("{ me { __typename id } }")).is_none());
        assert!(check(&p, &q("{ a { __typename } b: __typename }")).is_none());
        // the schema fields still are, wherever they sit
        for query in [
            "{ __schema { types { name } } }",
            "{__type(name:\"U\"){name}}",
            "{ me { __typename } __schema { a } }",
            "{ __type (name: \"U\") { name } }",
        ] {
            assert!(check(&p, &q(query)).is_some(), "{query}");
        }
    }
}
