// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `request-validation`: checks request headers and body against JSON
//! schemas, answering with the validator's message as APISIX does.

use crate::jsonschema::Validator;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use log::warn;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};

const NAME: &str = "request-validation";

fn default_max() -> i64 {
    64 << 20
}
fn default_code() -> u16 {
    400
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    header_schema: Option<Value>,
    body_schema: Option<Value>,
    #[serde(default = "default_max")]
    max_req_body_size: i64,
    #[serde(default = "default_code")]
    rejected_code: u16,
    rejected_msg: Option<String>,
}

#[derive(Debug)]
pub struct RequestValidation {
    headers: Option<Validator>,
    body: Option<Validator>,
    max_body: usize,
    code: u16,
    message: Option<String>,
}

fn validator(which: &str, schema: Option<Value>) -> Result<Option<Validator>, BuildError> {
    match schema {
        None => Ok(None),
        Some(s) if s.is_object() => Validator::compile(&s)
            .map(Some)
            .map_err(|e| invalid(NAME, format!("{which}: {e}"))),
        Some(_) => Err(invalid(NAME, format!("{which} must be an object"))),
    }
}

/// `ngx.decode_args`: `+` and `%XX` decoded, a name without `=` is `true`,
/// repeated names give an array.
pub(crate) fn decode_form(body: &[u8]) -> Value {
    fn unescape(s: &[u8]) -> String {
        let mut out = Vec::with_capacity(s.len());
        let mut i = 0;
        while i < s.len() {
            match s[i] {
                b'+' => out.push(b' '),
                b'%' if i + 2 < s.len() => {
                    let hex = |c: u8| (c as char).to_digit(16);
                    match (hex(s[i + 1]), hex(s[i + 2])) {
                        (Some(h), Some(l)) => {
                            out.push((h * 16 + l) as u8);
                            i += 2;
                        }
                        _ => out.push(b'%'),
                    }
                }
                c => out.push(c),
            }
            i += 1;
        }
        String::from_utf8_lossy(&out).into_owned()
    }
    let mut map = Map::new();
    for pair in body.split(|b| *b == b'&').filter(|p| !p.is_empty()) {
        let (k, v) = match pair.iter().position(|b| *b == b'=') {
            Some(i) => (
                unescape(&pair[..i]),
                Value::String(unescape(&pair[i + 1..])),
            ),
            None => (unescape(pair), Value::Bool(true)),
        };
        if k.is_empty() {
            continue;
        }
        match map.get_mut(&k) {
            Some(Value::Array(list)) => list.push(v),
            Some(prev) => {
                let first = prev.take();
                *prev = Value::Array(vec![first, v]);
            }
            None => {
                map.insert(k, v);
            }
        }
    }
    Value::Object(map)
}

/// Request headers as `ngx.req.get_headers()`: lowercase names, repeated
/// headers as arrays.
pub(crate) fn headers(req: &RequestInfo) -> Value {
    let mut map = Map::new();
    for name in req.headers.keys() {
        let values: Vec<Value> = req
            .headers
            .get_all(name)
            .iter()
            .map(|v| Value::String(String::from_utf8_lossy(v.as_bytes()).into_owned()))
            .collect();
        let v = if values.len() == 1 {
            values.into_iter().next().expect("one value")
        } else {
            Value::Array(values)
        };
        map.insert(name.as_str().to_string(), v);
    }
    Value::Object(map)
}

impl RequestValidation {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.header_schema.is_none() && c.body_schema.is_none() {
            return Err(invalid(NAME, "set header_schema or body_schema"));
        }
        if c.max_req_body_size < 1 {
            return Err(invalid(NAME, "max_req_body_size must be at least 1"));
        }
        if !(200..=599).contains(&c.rejected_code) {
            return Err(invalid(NAME, "rejected_code must be 200 to 599"));
        }
        if c.rejected_msg
            .as_ref()
            .is_some_and(|m| m.is_empty() || m.len() > 256)
        {
            return Err(invalid(NAME, "rejected_msg must be 1 to 256 characters"));
        }
        Ok(RequestValidation {
            headers: validator("header_schema", c.header_schema)?,
            body: validator("body_schema", c.body_schema)?,
            max_body: c.max_req_body_size as usize,
            code: c.rejected_code,
            message: c.rejected_msg,
        })
    }

    /// `return conf.rejected_code, conf.rejected_msg or err`.
    fn reject(&self, err: Option<String>) -> Outcome {
        Outcome::Reply(match self.message.clone().or(err) {
            Some(body) => Reply {
                status: self.code,
                headers: vec![("content-type".into(), "text/plain".into())],
                body,
            },
            None => Reply::status_page(self.code),
        })
    }
}

impl Plugin for RequestValidation {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2800
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.body.as_ref().map(|_| self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if let Some(v) = &self.headers {
            if let Err(e) = v.validate(&mut headers(req)) {
                return self.reject(Some(e));
            }
        }
        let Some(v) = &self.body else {
            return Outcome::Continue;
        };
        let body = match ctx.body(self.max_body) {
            Ok(Some(b)) => b,
            Ok(None) => return self.reject(None),
            Err(e) => {
                warn!("{NAME}: failed to get body: {e}");
                return self.reject(None);
            }
        };
        let types: Vec<_> = req.headers.get_all("content-type").iter().collect();
        if types.len() > 1 {
            // the gateway and the upstream might read the body differently
            return self.reject(None);
        }
        let form = types.first().is_some_and(|t| {
            t.to_str()
                .unwrap_or_default()
                .to_ascii_lowercase()
                .starts_with("application/x-www-form-urlencoded")
        });
        let mut data = if form {
            decode_form(body)
        } else {
            match serde_json::from_slice::<Value>(body) {
                Ok(d) => d,
                Err(e) => return self.reject(Some(e.to_string())),
            }
        };
        if let Err(e) = v.validate(&mut data) {
            return self.reject(Some(e));
        }
        if !form {
            // send the JSON that was checked, not the client's bytes
            ctx.upstream_body = Some(serde_json::to_vec(&data).unwrap_or_default().into());
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::{Phase, RequestBody};
    use serde_json::json;

    fn plugin(conf: Value) -> RequestValidation {
        RequestValidation::from_conf(&conf).unwrap()
    }

    fn with_body(body: &'static str) -> PluginCtx {
        PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::from_static(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        }
    }

    /// (status, body) of a rejection.
    fn run(p: &RequestValidation, req: Req, ctx: &mut PluginCtx) -> Result<(), (u16, String)> {
        match p.access(&req.info(), ctx, &Consumers::default()) {
            Outcome::Continue => Ok(()),
            Outcome::Reply(r) => Err((r.status, r.body)),
        }
    }

    fn body_schema() -> Value {
        json!({"body_schema": {"type": "object", "required": ["name"], "properties": {
            "name": {"type": "string"}, "page": {"type": "integer", "default": 1}}}})
    }

    #[test]
    fn runs_in_rewrite_and_reads_the_body_only_for_a_body_schema() {
        let p = plugin(body_schema());
        assert_eq!(p.phase(), Phase::Rewrite);
        assert_eq!(p.request_body_limit(), Some(64 << 20));
        let p = plugin(json!({"header_schema": {"type": "object"}, "max_req_body_size": 10}));
        assert_eq!(p.request_body_limit(), None);
    }

    #[test]
    fn headers() {
        let p = plugin(
            json!({"header_schema": {"type": "object", "required": ["x-token"],
            "properties": {"x-token": {"type": "string", "minLength": 3}}}}),
        );
        assert_eq!(
            run(&p, Req::get("/"), &mut PluginCtx::default()),
            Err((400, "property \"x-token\" is required".into()))
        );
        assert_eq!(
            run(&p, Req::get("/").header("X-Token", "ab"), &mut PluginCtx::default()),
            Err((400, "property \"x-token\" validation failed: string too short, expected at least 3, got 2".into()))
        );
        assert_eq!(
            run(
                &p,
                Req::get("/").header("x-token", "abc"),
                &mut PluginCtx::default()
            ),
            Ok(())
        );
        // repeated headers are an array
        let p = plugin(json!({"header_schema": {"properties": {"x-a": {"type": "array"}}}}));
        let req = Req::get("/").header("x-a", "1").header("x-a", "2");
        assert_eq!(run(&p, req, &mut PluginCtx::default()), Ok(()));
    }

    #[test]
    fn json_bodies_are_validated_and_sent_as_validated() {
        let p = plugin(body_schema());
        let mut ctx = with_body(r#"{"name": "ann", "name": "bob"}"#);
        assert_eq!(run(&p, Req::get("/").method("POST"), &mut ctx), Ok(()));
        // duplicates resolved and defaults filled in, as the upstream will see it
        let sent: Value = serde_json::from_slice(ctx.upstream_body.as_ref().unwrap()).unwrap();
        assert_eq!(sent, json!({"name": "bob", "page": 1}));

        let mut ctx = with_body(r#"{"page": 2}"#);
        assert_eq!(
            run(&p, Req::get("/").method("POST"), &mut ctx),
            Err((400, "property \"name\" is required".into()))
        );
    }

    #[test]
    fn form_bodies_are_validated_but_sent_unchanged() {
        let p = plugin(json!({"body_schema": {"properties": {
            "a": {"type": "array"}, "b": {"type": "boolean"}, "c": {"type": "string", "const": "x y%zz%2"}}}}));
        let req = Req::get("/")
            .method("POST")
            .header("content-type", "application/x-www-form-urlencoded");
        let mut ctx = with_body("a=1&a=2&b&c=x+y%zz%2");
        assert_eq!(run(&p, req, &mut ctx), Ok(()));
        assert_eq!(ctx.upstream_body, None);
    }

    #[test]
    fn missing_oversized_or_ambiguous_bodies() {
        let p = plugin(
            json!({"body_schema": {"type": "object"}, "max_req_body_size": 5,
            "rejected_code": 422}),
        );
        let post = || Req::get("/").method("POST");
        // no message configured: the status page
        let (status, page) = run(&p, post(), &mut PluginCtx::default()).unwrap_err();
        assert_eq!(status, 422);
        assert!(page.contains("<title>422"));
        assert_eq!(
            run(&p, post(), &mut with_body("{\"a\":1}")).unwrap_err().0,
            422
        );
        let twice = post()
            .header("content-type", "application/json")
            .header("content-type", "text/plain");
        assert_eq!(run(&p, twice, &mut with_body("{}")).unwrap_err().0, 422);

        let p = plugin(json!({"body_schema": {"type": "object"}, "rejected_msg": "bad request"}));
        assert_eq!(
            run(&p, post(), &mut PluginCtx::default()),
            Err((400, "bad request".into()))
        );
        assert_eq!(
            run(&p, post(), &mut with_body("[1")),
            Err((400, "bad request".into()))
        );
    }

    #[test]
    fn invalid_configurations() {
        for conf in [
            json!({}),
            json!({"body_schema": {"type": "nope"}}),
            json!({"header_schema": "x"}),
            json!({"body_schema": {}, "rejected_code": 199}),
            json!({"body_schema": {}, "rejected_msg": ""}),
            json!({"body_schema": {}, "max_req_body_size": 0}),
        ] {
            assert!(RequestValidation::from_conf(&conf).is_err(), "{conf}");
        }
    }
}
