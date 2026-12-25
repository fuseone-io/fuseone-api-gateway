// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `mocking`: answers with a fixed or generated response instead of proxying.
//! `response_example` may reference variables (`$arg_id`); `response_schema`
//! generates random JSON (XML generation is not supported yet).

use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use rand::Rng;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::time::Duration;

const NAME: &str = "mocking";
const SUPPORTED: [&str; 5] = [
    "application/xml",
    "application/json",
    "text/plain",
    "text/html",
    "text/xml",
];

fn default_status() -> u16 {
    200
}
fn default_type() -> String {
    "application/json;charset=utf8".into()
}
fn default_true() -> bool {
    true
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    #[serde(default)]
    delay: u64,
    #[serde(default = "default_status")]
    response_status: u16,
    #[serde(default = "default_type")]
    content_type: String,
    response_example: Option<String>,
    response_schema: Option<Map<String, Value>>,
    #[serde(default = "default_true")]
    with_mock_header: bool,
    response_headers: Option<Map<String, Value>>,
}

#[derive(Debug)]
enum Body {
    Example(Template),
    Schema(Map<String, Value>),
}

#[derive(Debug)]
pub struct Mocking {
    status: u16,
    content_type: String,
    body: Body,
    mock_header: bool,
    headers: Vec<(String, Template)>,
    delay: Duration,
}

impl Mocking {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.response_status < 100 {
            return Err(crate::plugins::invalid(
                NAME,
                "response_status must be 100 or more",
            ));
        }
        let media = c.content_type.split(';').next().unwrap_or_default();
        if !SUPPORTED.contains(&media) {
            return Err(crate::plugins::invalid(NAME, "unsupported content type!"));
        }
        let body = match (c.response_example, c.response_schema) {
            (Some(e), _) => Body::Example(Template::parse(&e)),
            (None, Some(_)) if media.ends_with("xml") => {
                return Err(BuildError::Unsupported(
                    "mocking response_schema with XML".into(),
                ))
            }
            (None, Some(s)) => Body::Schema(s),
            (None, None) => {
                return Err(crate::plugins::invalid(
                    NAME,
                    "set response_example or response_schema",
                ))
            }
        };
        let mut headers = Vec::new();
        for (k, v) in c.response_headers.unwrap_or_default() {
            if k.contains(':') {
                return Err(crate::plugins::invalid(
                    NAME,
                    format!("invalid header name {k}"),
                ));
            }
            let v = match v {
                Value::String(s) => s,
                Value::Number(n) => n.to_string(),
                _ => {
                    return Err(crate::plugins::invalid(
                        NAME,
                        format!("header {k} must be a string or number"),
                    ))
                }
            };
            headers.push((k, Template::parse(&v)));
        }
        Ok(Mocking {
            status: c.response_status,
            content_type: c.content_type,
            body,
            mock_header: c.with_mock_header,
            headers,
            delay: Duration::from_secs(c.delay),
        })
    }
}

/// A random value for a JSON schema property, preferring its `example`.
fn generate(property: &Value) -> Value {
    let mut rng = rand::thread_rng();
    let example = &property["example"];
    let kind = property["type"]
        .as_str()
        .unwrap_or_default()
        .to_ascii_lowercase();
    match kind.as_str() {
        "array" => match property.get("items") {
            Some(items) => {
                Value::Array((0..rng.gen_range(1..=3)).map(|_| generate(items)).collect())
            }
            None => Value::Null,
        },
        "object" => object(property),
        "string" => match example {
            Value::String(_) => example.clone(),
            _ => Value::String(
                (0..rng.gen_range(1..=10))
                    .map(|_| rng.gen_range('a'..='z'))
                    .collect(),
            ),
        },
        "number" => match example {
            Value::Number(_) => example.clone(),
            _ => serde_json::json!(rng.gen::<f64>() * 10000.0),
        },
        "integer" => match example.as_f64() {
            Some(n) => serde_json::json!(n.floor() as i64),
            None => serde_json::json!(rng.gen_range(1..=10000)),
        },
        "boolean" => match example {
            Value::Bool(_) => example.clone(),
            _ => Value::Bool(rng.gen()),
        },
        _ => Value::Null,
    }
}

fn object(schema: &Value) -> Value {
    let props = schema["properties"].as_object();
    Value::Object(
        props
            .into_iter()
            .flatten()
            .map(|(k, v)| (k.clone(), generate(v)))
            .collect(),
    )
}

impl Plugin for Mocking {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        10900
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let body = match &self.body {
            Body::Example(t) => t.resolve_req(req, ctx).0,
            Body::Schema(s) => object(&Value::Object(s.clone())).to_string(),
        };
        let mut headers = vec![("Content-Type".to_string(), self.content_type.clone())];
        if self.mock_header {
            headers.push((
                "x-mock-by".into(),
                format!("fuseone-gw/{}", env!("CARGO_PKG_VERSION")),
            ));
        }
        for (k, v) in &self.headers {
            headers.push((k.clone(), v.resolve_req(req, ctx).0));
        }
        ctx.delay += self.delay;
        Outcome::Reply(Reply {
            status: self.status,
            headers,
            body,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(conf: Value, req: Req) -> (Reply, PluginCtx) {
        let p = Mocking::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        match p.access(&req.info(), &mut ctx, &Consumers::default()) {
            Outcome::Reply(r) => (r, ctx),
            Outcome::Continue => panic!("mocking must answer"),
        }
    }

    fn header<'a>(r: &'a Reply, name: &str) -> Option<&'a str> {
        r.headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.as_str())
    }

    #[test]
    fn answers_the_example_with_variables() {
        let (r, ctx) = run(
            json!({"response_example": "{\"id\":\"$arg_id\"}", "response_status": 201,
                "response_headers": {"x-a": "1", "x-host": "$host", "x-n": 2}}),
            Req::get("/?id=7"),
        );
        assert_eq!(r.status, 201);
        assert_eq!(r.body, "{\"id\":\"7\"}");
        assert_eq!(
            header(&r, "content-type"),
            Some("application/json;charset=utf8")
        );
        assert!(header(&r, "x-mock-by").unwrap().starts_with("fuseone-gw/"));
        assert_eq!(header(&r, "x-a"), Some("1"));
        assert_eq!(header(&r, "x-host"), Some("api.example.com"));
        assert_eq!(header(&r, "x-n"), Some("2"));
        assert_eq!(ctx.delay, Duration::ZERO);
    }

    #[test]
    fn delay_and_no_mock_header() {
        let (r, ctx) = run(
            json!({"response_example": "ok", "content_type": "text/plain", "delay": 2, "with_mock_header": false}),
            Req::get("/"),
        );
        assert_eq!(header(&r, "x-mock-by"), None);
        assert_eq!(header(&r, "content-type"), Some("text/plain"));
        assert_eq!(ctx.delay, Duration::from_secs(2));
    }

    #[test]
    fn generates_json_from_a_schema() {
        let schema = json!({"type": "object", "properties": {
            "name": {"type": "string", "example": "jo"},
            "age": {"type": "integer"},
            "score": {"type": "number", "example": 1.5},
            "ok": {"type": "boolean", "example": true},
            "tags": {"type": "array", "items": {"type": "string"}},
            "nested": {"type": "object", "properties": {"x": {"type": "integer", "example": 3.7}}}
        }});
        let (r, _) = run(json!({"response_schema": schema}), Req::get("/"));
        let body: Value = serde_json::from_str(&r.body).unwrap();
        assert_eq!(body["name"], "jo");
        assert!(body["age"].is_i64());
        assert_eq!(body["score"], 1.5);
        assert_eq!(body["ok"], true);
        let tags = body["tags"].as_array().unwrap();
        assert!((1..=3).contains(&tags.len()) && tags.iter().all(Value::is_string));
        assert_eq!(body["nested"]["x"], 3);
    }

    #[test]
    fn validation() {
        for bad in [
            json!({}),
            json!({"response_example": "x", "content_type": "image/png"}),
            json!({"response_example": "x", "response_status": 99}),
            json!({"response_example": "x", "response_headers": {"a:b": "c"}}),
        ] {
            assert!(Mocking::from_conf(&bad).is_err(), "{bad}");
        }
        assert!(matches!(
            Mocking::from_conf(&json!({"response_schema": {}, "content_type": "application/xml"})),
            Err(BuildError::Unsupported(_))
        ));
    }
}
