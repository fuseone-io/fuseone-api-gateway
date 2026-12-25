// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `graphql-complexity`: refuses queries whose estimated cost exceeds
//! `max_complexity`. Each field costs `default_field_cost` or its
//! `field_costs` entry, times a list size.
//!
//! As in the Lua plugin, fields are found by a pattern scan, and the list
//! size is the first `<list_size_argument>: N` anywhere in the query (when
//! the query has a `(`), applied to every field.

use super::{action, query, Action};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;

const NAME: &str = "graphql-complexity";

/// Words the scan finds that are not fields.
const KEYWORDS: [&str; 8] = [
    "query",
    "mutation",
    "subscription",
    "fragment",
    "on",
    "true",
    "false",
    "null",
];

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    max_complexity: Option<i64>,
    default_field_cost: Option<i64>,
    #[serde(default)]
    field_costs: HashMap<String, i64>,
    list_size_argument: Option<String>,
    #[schemars(extend("enum" = ["reject", "log"], "default" = "reject"))]
    action: Option<String>,
}

pub struct Complexity {
    max: i64,
    default_cost: f64,
    costs: HashMap<String, f64>,
    /// `<list_size_argument>\s*:\s*(\d+)`; `None` when it does not compile
    /// (the Lua plugin then uses no multiplier).
    list_size: Option<Regex>,
    action: Action,
}

impl Complexity {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let max = c.max_complexity.unwrap_or(1000);
        if max < 1 {
            return Err(invalid(NAME, "max_complexity must be at least 1"));
        }
        let default_cost = c.default_field_cost.unwrap_or(1);
        if default_cost < 0 || c.field_costs.values().any(|v| *v < 0) {
            return Err(invalid(NAME, "field costs must not be negative"));
        }
        let arg = c.list_size_argument.unwrap_or_else(|| "first".into());
        Ok(Complexity {
            max,
            default_cost: default_cost as f64,
            costs: c
                .field_costs
                .into_iter()
                .map(|(k, v)| (k, v as f64))
                .collect(),
            list_size: Regex::new(&format!(r"(?-u){arg}\s*:\s*(\d+)")).ok(),
            action: action(NAME, c.action.as_deref())?,
        })
    }

    /// The list size multiplier of the whole query.
    fn multiplier(&self, query: &str) -> f64 {
        if !query.contains('(') {
            return 1.0;
        }
        self.list_size
            .as_ref()
            .and_then(|re| re.captures(query))
            .and_then(|c| c.get(1))
            .and_then(|m| m.as_str().parse::<f64>().ok())
            .filter(|n| *n > 0.0)
            .unwrap_or(1.0)
    }

    pub(crate) fn complexity(&self, query: &str) -> f64 {
        let multiplier = self.multiplier(query);
        fields(query)
            .into_iter()
            .filter(|f| !KEYWORDS.contains(f))
            .map(|f| self.costs.get(f).copied().unwrap_or(self.default_cost) * multiplier)
            .sum()
    }
}

/// PCRE's `\s` (no Unicode): space, \t, \n, \v, \f, \r.
fn space(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | 0x0b | 0x0c | b'\r')
}

fn word(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

/// The words the Lua plugin's scan matches, in order:
/// `(?<=[{\s,\n])(\w+)\s*(?=[{(:])|(?<=[{\s,\n])(\w+)\s*(?=[\s,}\n])`,
/// matched repeatedly from the end of the previous match.
pub(crate) fn fields(query: &str) -> Vec<&str> {
    let b = query.as_bytes();
    let mut out = Vec::new();
    let mut i = 1;
    while i < b.len() {
        let before = b[i - 1];
        if !(word(b[i]) && (before == b'{' || before == b',' || space(before))) {
            i += 1;
            continue;
        }
        let end = i + b[i..].iter().take_while(|c| word(**c)).count();
        let after = end + b[end..].iter().take_while(|c| space(**c)).count();
        let next = b.get(after).copied();
        let matched_end = match next {
            Some(b'{' | b'(' | b':' | b',' | b'}') => Some(after),
            // backtracking gives back one whitespace for the lookahead
            _ if after > end => Some(after - 1),
            _ => None,
        };
        match matched_end {
            Some(m) => {
                out.push(&query[i..end]);
                i = m.max(i + 1);
            }
            None => i = end,
        }
    }
    out
}

impl Plugin for Complexity {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        504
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
        let complexity = self.complexity(&q);
        if complexity <= self.max as f64 {
            return Outcome::Continue;
        }
        let msg = format!(
            "GraphQL query complexity ({}) exceeds maximum of {}",
            crate::lua::lua_number(complexity),
            self.max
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
    fn the_scan_finds_the_words_the_lua_pattern_finds() {
        assert_eq!(fields("{ me { id name } }"), ["me", "id", "name"]);
        assert_eq!(fields("{a,b,c}"), ["a", "b", "c"]);
        assert_eq!(fields("query Q { free me }"), ["Q", "free", "me"]);
        // arguments after `(` are not preceded by `{`, `,` or whitespace
        assert_eq!(fields("{ users(limit: 10) { id } }"), ["users", "id"]);
        // the first word has no character before it; a trailing word needs
        // whitespace after it
        assert_eq!(fields("x { a }"), ["a"]);
        assert_eq!(fields("{ a b"), ["a"]);
        assert_eq!(fields("{ a b "), ["a", "b"]);
    }

    fn cx(conf: Value, query: &str) -> f64 {
        Complexity::from_conf(&conf).unwrap().complexity(query)
    }

    #[test]
    fn costs_and_the_query_wide_list_size() {
        let costs = json!({"field_costs": {"posts": 3, "free": 0}});
        assert_eq!(cx(costs.clone(), "{ me { id name posts { title } } }"), 7.0);
        assert_eq!(cx(costs, "query Q { free free me }"), 2.0);
        let list = json!({"list_size_argument": "limit"});
        assert_eq!(
            cx(list.clone(), "{ users(limit: 10) { id name } other }"),
            40.0
        );
        assert_eq!(
            cx(list.clone(), "{ a b c d e f g h i j k { x(limit: 9) } }"),
            108.0
        );
        // no parenthesis: no multiplier (and `limit` and `5` count as fields)
        assert_eq!(cx(list, "{ a b limit: 5 }"), 4.0);
    }

    #[test]
    fn costly_queries_are_refused() {
        let p =
            Complexity::from_conf(&json!({"max_complexity": 50, "list_size_argument": "limit"}))
                .unwrap();
        assert_eq!(answer(post(&p, &q("{ users(limit: 10) { id } }"))), None);
        assert_eq!(
            answer(post(&p, &q("{ u(limit: 99999999999999999999) { id } }"))),
            Some((
                400,
                "{\"message\":\"GraphQL query complexity (2e+20) exceeds maximum of 50\"}\n".into()
            ))
        );
        assert!(Complexity::from_conf(&json!({"max_complexity": 0})).is_err());
        assert!(Complexity::from_conf(&json!({"field_costs": {"a": -1}})).is_err());
    }
}
