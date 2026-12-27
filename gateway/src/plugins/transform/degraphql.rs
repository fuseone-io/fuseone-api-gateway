// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `degraphql`, as APISIX 3.21's: a REST request becomes the GraphQL query
//! of the configuration, sent to the upstream.
//!
//! A GET keeps its method: its arguments are replaced by `query`,
//! `operationName` and `variables` (the named arguments, as a JSON
//! object of strings; an argument given more than once is a list, one
//! without a value `true`). A POST's body is replaced by the JSON request
//! `{"query", "operationName", "variables"}`, the variables taken from the
//! JSON body it carried, with their types. Other methods answer 405.
//!
//! As in APISIX: a POST naming variables without a body, or whose body is
//! not a JSON object or array, answers 400, and one over
//! `max_req_body_size` 503. Unlike APISIX, a POST over the limit naming
//! no variables answers 503 too (the gateway sends the new body in place
//! of one it has read), and numbers keep their digits (cjson rounds them
//! to 14).

use crate::plugins::cache::graphql_parse;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};

const NAME: &str = "degraphql";

/// APISIX's default `max_req_body_size`: 64 MiB.
const DEFAULT_MAX_BODY: u64 = 64 << 20;

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    /// The GraphQL query sent upstream.
    #[schemars(length(min = 1, max = 1024))]
    query: String,
    /// Arguments (GET) or body fields (POST) passed as variables.
    #[schemars(length(min = 1))]
    variables: Option<Vec<String>>,
    /// The operation to run, required when the query has several
    /// definitions.
    #[schemars(length(min = 1, max = 1024))]
    operation_name: Option<String>,
    /// Largest request body read, in bytes.
    #[schemars(range(min = 1), extend("default" = 67108864))]
    max_req_body_size: Option<i64>,
}

pub struct Degraphql {
    query: String,
    variables: Option<Vec<String>>,
    operation_name: Option<String>,
    max_body: usize,
}

/// A string of `min`..=`max` characters, as the JSON Schema counts them.
fn length(field: &str, v: &str, max: usize) -> Result<(), BuildError> {
    let n = v.chars().count();
    if n == 0 || n > max {
        return Err(invalid(
            NAME,
            format!("{field} must have 1 to {max} characters"),
        ));
    }
    Ok(())
}

impl Degraphql {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let query = c.query;
        length("query", &query, 1024)?;
        if let Some(name) = &c.operation_name {
            length("operation_name", name, 1024)?;
        }
        if c.variables.as_ref().is_some_and(Vec::is_empty) {
            return Err(invalid(NAME, "variables must have at least 1 item"));
        }
        let max_body = match c.max_req_body_size {
            None => DEFAULT_MAX_BODY,
            Some(n) if n >= 1 => n as u64,
            Some(_) => return Err(invalid(NAME, "max_req_body_size must be at least 1")),
        };
        // the parser APISIX checks the query with
        let Some(defs) = graphql_parse::parse(&query) else {
            return Err(invalid(NAME, "failed to parse query"));
        };
        if defs.len() > 1 && c.operation_name.is_none() {
            return Err(invalid(
                NAME,
                "operation_name is required if multiple operations are present in the query",
            ));
        }
        Ok(Degraphql {
            query,
            variables: c.variables,
            operation_name: c.operation_name,
            max_body: usize::try_from(max_body).unwrap_or(usize::MAX),
        })
    }

    /// The variables of a POST, from its JSON body; else its status.
    fn post_variables(&self, names: &[String], ctx: &PluginCtx) -> Result<Map<String, Value>, u16> {
        let body = match ctx.body(self.max_body) {
            Ok(Some(b)) => b,
            Ok(None) => {
                log::error!("{NAME}: missing request body");
                return Err(400);
            }
            Err(e) => {
                log::error!("{NAME}: failed to get request body: {e}");
                return Err(503);
            }
        };
        let picked = |o: &Map<String, Value>| {
            names
                .iter()
                .filter_map(|n| o.get(n).map(|v| (n.clone(), v.clone())))
                .collect()
        };
        match serde_json::from_slice::<Value>(body) {
            Ok(Value::Object(o)) => Ok(picked(&o)),
            // a Lua table too, without these keys
            Ok(Value::Array(_)) => Ok(Map::new()),
            Ok(_) | Err(_) => {
                log::error!("{NAME}: invalid request body can't be decoded");
                Err(400)
            }
        }
    }
}

/// `ngx.req.get_uri_args`: each argument's decoded values, in order; one
/// without `=` is `true`.
fn uri_args(query: &str) -> Vec<(String, Value)> {
    use crate::plugins::cache::graphql_proxy_cache::decode;
    let mut args: Vec<(String, Vec<Value>)> = Vec::new();
    for pair in query.split('&').filter(|p| !p.is_empty()) {
        let (k, v) = match pair.split_once('=') {
            Some((k, v)) => (decode(k), Value::String(decode(v))),
            None => (decode(pair), Value::Bool(true)),
        };
        if k.is_empty() {
            continue;
        }
        match args.iter_mut().find(|(name, _)| *name == k) {
            Some((_, values)) => values.push(v),
            None => args.push((k, vec![v])),
        }
    }
    args.into_iter()
        .map(|(k, mut values)| {
            let v = if values.len() == 1 {
                values.pop().expect("one value")
            } else {
                Value::Array(values)
            };
            (k, v)
        })
        .collect()
}

/// `ngx.encode_args` for one argument: everything but the unreserved
/// characters percent-encoded.
fn encode_arg(out: &mut String, key: &str, value: &str) {
    fn put(out: &mut String, s: &str) {
        use std::fmt::Write;
        for b in s.bytes() {
            if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_' | b'~') {
                out.push(b as char);
            } else {
                let _ = write!(out, "%{b:02X}");
            }
        }
    }
    put(out, key);
    out.push('=');
    put(out, value);
}

impl Plugin for Degraphql {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        509
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let post = match req.method {
            "POST" => true,
            "GET" => false,
            _ => return Outcome::Reply(Reply::status_page(405)),
        };
        let variables = match &self.variables {
            None => None,
            Some(names) if post => match self.post_variables(names, ctx) {
                Ok(v) => Some(v),
                Err(status) => return Outcome::Reply(Reply::status_page(status)),
            },
            Some(names) => {
                let args = uri_args(req.query.unwrap_or(""));
                Some(
                    names
                        .iter()
                        .filter_map(|n| {
                            let v = args.iter().find(|(k, _)| k == n)?;
                            Some((n.clone(), v.1.clone()))
                        })
                        .collect(),
                )
            }
        };
        if post {
            // the body is replaced: it must have been read whole
            if variables.is_none() {
                if let Err(e) = ctx.body(self.max_body) {
                    log::error!("{NAME}: failed to get request body: {e}");
                    return Outcome::Reply(Reply::status_page(503));
                }
            }
            let mut body = Map::new();
            body.insert("query".into(), Value::String(self.query.clone()));
            if let Some(name) = &self.operation_name {
                body.insert("operationName".into(), Value::String(name.clone()));
            }
            if let Some(v) = variables {
                body.insert("variables".into(), Value::Object(v));
            }
            ctx.set_request_header("Content-Type", &["application/json".to_string()]);
            ctx.upstream_body = Some(Value::Object(body).to_string().into());
        } else {
            let mut args = String::new();
            encode_arg(&mut args, "query", &self.query);
            if let Some(name) = &self.operation_name {
                args.push('&');
                encode_arg(&mut args, "operationName", name);
            }
            if let Some(v) = variables {
                args.push('&');
                encode_arg(&mut args, "variables", &Value::Object(v).to_string());
            }
            ctx.upstream_args = Some(args);
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn build(conf: Value) -> Degraphql {
        Degraphql::from_conf(&conf).unwrap()
    }

    fn refused(conf: Value) -> String {
        match Degraphql::from_conf(&conf) {
            Err(BuildError::Invalid(why)) => why,
            Err(_) => panic!("{conf}: not invalid"),
            Ok(_) => panic!("{conf}: accepted"),
        }
    }

    fn run(p: &Degraphql, req: &Req, body: Option<&str>) -> (Option<u16>, PluginCtx) {
        let mut ctx = PluginCtx {
            request_body: body.map(|b| RequestBody {
                data: bytes::Bytes::copy_from_slice(b.as_bytes()),
                complete: true,
                declared: Some(b.len() as u64),
            }),
            ..Default::default()
        };
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        let status = match out {
            Outcome::Reply(r) => Some(r.status),
            Outcome::Continue => None,
        };
        (status, ctx)
    }

    fn sent(ctx: &PluginCtx) -> Value {
        serde_json::from_slice(ctx.upstream_body.as_deref().unwrap()).unwrap()
    }

    #[test]
    fn the_configuration_is_checked_as_apisix_checks_it() {
        assert!(refused(json!({})).contains("query"));
        assert!(refused(json!({"query": ""})).contains("query"));
        assert!(refused(json!({"query": format!("{{ {} }}", "a".repeat(1100))})).contains("query"));
        assert!(refused(json!({"query": "{ a"})).contains("failed to parse query"));
        assert!(refused(json!({"query": "query A { a } query B { b }"})).contains("operation_name"));
        assert!(refused(json!({"query": "{ a }", "variables": []})).contains("variables"));
        assert!(refused(json!({"query": "{ a }", "max_req_body_size": 0}))
            .contains("max_req_body_size"));
        assert!(refused(json!({"query": "{ a }", "operation_name": ""})).contains("operation_name"));
        // several definitions with a name; unknown fields are kept out of the way
        build(json!({"query": "query A { a } query B { b }", "operation_name": "B"}));
        build(json!({"query": "{ a }", "_variable_mappings": []}));
        assert_eq!(
            build(json!({"query": "{ a }"})).request_body_limit(),
            Some(64 << 20)
        );
    }

    #[test]
    fn a_get_has_its_arguments_replaced() {
        let p = build(
            json!({"query": "query($id: ID!, $tag: [String]) { user(id: $id) { name } }",
                             "variables": ["id", "tag", "flag", "missing"],
                             "operation_name": "U"}),
        );
        let req = Req::get("/users?id=7%2B1&tag=a&tag=b+c&flag&other=x");
        let (status, ctx) = run(&p, &req, None);
        assert_eq!(status, None);
        let args = ctx.upstream_args.unwrap();
        let decoded = uri_args(&args);
        assert_eq!(
            decoded,
            vec![
                (
                    "query".to_string(),
                    json!("query($id: ID!, $tag: [String]) { user(id: $id) { name } }")
                ),
                ("operationName".to_string(), json!("U")),
                (
                    "variables".to_string(),
                    json!(r#"{"flag":true,"id":"7+1","tag":["a","b c"]}"#)
                ),
            ]
        );
        assert!(!args.contains(' ') && !args.contains('{'), "{args}");
        assert!(ctx.upstream_body.is_none());
        // without variables: the query alone
        let p = build(json!({"query": "{ me }"}));
        let (_, ctx) = run(&p, &Req::get("/me?x=1"), None);
        assert_eq!(ctx.upstream_args.as_deref(), Some("query=%7B%20me%20%7D"));
        // named variables none of which are given: an empty object
        let p = build(json!({"query": "{ me }", "variables": ["id"]}));
        let (_, ctx) = run(&p, &Req::get("/me"), None);
        assert_eq!(
            ctx.upstream_args.as_deref(),
            Some("query=%7B%20me%20%7D&variables=%7B%7D")
        );
    }

    #[test]
    fn a_post_has_its_body_replaced() {
        let p = build(
            json!({"query": "mutation($input: In!) { add(input: $input) { id } }",
                             "variables": ["input", "n", "none", "missing"]}),
        );
        let post = Req::get("/add")
            .method("POST")
            .header("content-type", "text/plain");
        let body =
            r#"{"input":{"name":"a","tags":[1,2]},"n":12345678901234567,"none":null,"other":1}"#;
        let (status, ctx) = run(&p, &post, Some(body));
        assert_eq!(status, None);
        // the 17 digits kept (cjson would send 1.2345678901235e+16)
        assert!(
            String::from_utf8_lossy(ctx.upstream_body.as_deref().unwrap())
                .contains("12345678901234567")
        );
        assert_eq!(
            sent(&ctx),
            json!({"query": "mutation($input: In!) { add(input: $input) { id } }",
                   "variables": {"input": {"name": "a", "tags": [1, 2]}, "n": 12345678901234567u64, "none": null}})
        );
        assert_eq!(
            ctx.set_headers,
            vec![("Content-Type".to_string(), "application/json".to_string())]
        );
        assert!(ctx.upstream_args.is_none());
        // a JSON array has none of the names
        let (_, ctx) = run(&p, &post, Some("[1,2]"));
        assert_eq!(sent(&ctx)["variables"], json!({}));
        // no variables named: the body need not be JSON
        let p = build(json!({"query": "{ me }", "operation_name": "Me"}));
        let (_, ctx) = run(&p, &post, Some("not json"));
        assert_eq!(
            sent(&ctx),
            json!({"query": "{ me }", "operationName": "Me"})
        );
    }

    #[test]
    fn what_cannot_be_converted_is_refused_as_in_apisix() {
        let p = build(json!({"query": "{ me }", "variables": ["id"], "max_req_body_size": 10}));
        let post = Req::get("/x").method("POST");
        for (body, status) in [
            (None, 400),
            (Some(""), 400),
            (Some("7"), 400),
            (Some("\"s\""), 400),
            (Some("{"), 400),
            (Some(r#"{"id":"0123456789"}"#), 503),
        ] {
            assert_eq!(run(&p, &post, body).0, Some(status), "{body:?}");
        }
        for m in ["PUT", "DELETE", "PATCH", "HEAD"] {
            assert_eq!(run(&p, &Req::get("/x").method(m), None).0, Some(405), "{m}");
        }
        // over the limit with no variables: the body could not be replaced
        let p = build(json!({"query": "{ me }", "max_req_body_size": 2}));
        assert_eq!(run(&p, &post, Some("abc")).0, Some(503));
        assert_eq!(run(&p, &post, None).0, None);
    }
}
