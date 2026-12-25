// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `graphql-allowlist`: lets through only queries whose MD5, after
//! whitespace is collapsed, is listed (`hash_algorithm` is accepted but MD5
//! is always used, as in the Lua plugin).

use super::query;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashSet;

const NAME: &str = "graphql-allowlist";

#[derive(Deserialize, JsonSchema)]
struct Entry {
    #[allow(dead_code)]
    name: Option<String>,
    hash: Option<String>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default)]
    enforce: bool,
    #[serde(default)]
    allowed_queries: Vec<Entry>,
    // accepted, but the hash is always MD5: not offered
    #[schemars(skip)]
    hash_algorithm: Option<String>,
}

pub struct Allowlist {
    enforce: bool,
    hashes: HashSet<String>,
}

impl Allowlist {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if let Some(a) = c
            .hash_algorithm
            .as_deref()
            .filter(|a| !matches!(*a, "sha256" | "md5"))
        {
            return Err(invalid(
                NAME,
                format!("hash_algorithm {a:?} is not sha256 or md5"),
            ));
        }
        Ok(Allowlist {
            enforce: c.enforce,
            hashes: c
                .allowed_queries
                .into_iter()
                .filter_map(|e| e.hash.filter(|h| !h.is_empty()))
                .collect(),
        })
    }
}

/// Lua's `%s`: space, \t, \n, \v, \f, \r.
fn lua_space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\x0b' | '\x0c' | '\r')
}

/// The query trimmed, with whitespace runs collapsed to one space.
pub(crate) fn normalize(query: &str) -> String {
    let mut out = String::with_capacity(query.len());
    for word in query.split(lua_space).filter(|w| !w.is_empty()) {
        if !out.is_empty() {
            out.push(' ');
        }
        out.push_str(word);
    }
    out
}

fn md5_hex(s: &str) -> String {
    let digest = openssl::hash::hash(openssl::hash::MessageDigest::md5(), s.as_bytes())
        .expect("md5 is available");
    digest.iter().map(|b| format!("{b:02x}")).collect()
}

impl Plugin for Allowlist {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        506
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
        let hash = md5_hex(&normalize(&q));
        if self.hashes.contains(&hash) {
            return Outcome::Continue;
        }
        if !self.enforce {
            log::warn!(
                "{NAME}: query not in allowlist (hash: {hash}), enforce=false, allowing request"
            );
            return Outcome::Continue;
        }
        let mut reply = Reply::message(403, "GraphQL query not in allowlist");
        reply.body = format!(
            "{}\n",
            serde_json::json!({"message": "GraphQL query not in allowlist", "hash": hash})
        );
        Outcome::Reply(reply)
    }
}

#[cfg(test)]
mod tests {
    use super::super::testutil::{answer, post, q};
    use super::*;
    use serde_json::json;

    #[test]
    fn normalizes_whitespace_like_the_lua_patterns() {
        assert_eq!(normalize("  {  me\n {\tid }   }  "), "{ me { id } }");
        assert_eq!(normalize("\x0b{a}\x0c"), "{a}");
    }

    #[test]
    fn only_listed_queries_pass_when_enforcing() {
        let me = md5_hex("{ me { id } }");
        let p = Allowlist::from_conf(&json!({"enforce": true,
            "allowed_queries": [{"name": "me", "hash": me}, {"name": "empty", "hash": ""}]}))
        .unwrap();
        assert_eq!(answer(post(&p, &q(" { me\n{ id } } "))), None);
        let (status, body) = answer(post(&p, &q("{ me { id name } }"))).unwrap();
        assert_eq!(status, 403);
        let body: Value = serde_json::from_str(&body).unwrap();
        assert_eq!(
            body,
            json!({"message": "GraphQL query not in allowlist",
            "hash": md5_hex("{ me { id name } }")})
        );
        let open = Allowlist::from_conf(&json!({})).unwrap();
        assert_eq!(answer(post(&open, &q("{ anything }"))), None);
        assert!(Allowlist::from_conf(&json!({"hash_algorithm": "sha1"})).is_err());
    }
}
