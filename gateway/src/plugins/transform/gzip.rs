// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `gzip`: turns on response compression for the content types listed, as
//! APISIX's gzip plugin does (the compression itself: [`crate::gzip`]).

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "gzip";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(schema_with = "types_schema")]
    types: Option<Value>,
    min_length: Option<i64>,
    #[schemars(range(min = 1, max = 9))]
    comp_level: Option<i64>,
    #[schemars(extend("enum" = [1.1, 1.0]))]
    http_version: Option<f64>,
    buffers: Option<Buffers>,
    vary: Option<bool>,
}

/// nginx's gzip_buffers: checked, not used (the encoder grows as needed).
/// `"*"` or a list of media types.
fn types_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    schemars::json_schema!({
        "anyOf": [
            {"type": "string", "enum": ["*"]},
            {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1}
        ],
        "default": ["text/html"]
    })
}

#[derive(Deserialize, JsonSchema)]
struct Buffers {
    number: Option<i64>,
    size: Option<i64>,
}

#[derive(Debug)]
pub struct Gzip {
    /// None: every type (`"*"`).
    types: Option<Vec<String>>,
    min_length: u64,
    level: u32,
    /// Only HTTP/1.1 and later requests are compressed.
    http11: bool,
    vary: bool,
}

impl Gzip {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let types = match c.types {
            None => Some(vec!["text/html".to_string()]),
            Some(Value::String(s)) if s == "*" => None,
            Some(Value::Array(list)) if !list.is_empty() => Some(
                list.iter()
                    .map(|t| match t.as_str() {
                        Some(s) if !s.is_empty() => Ok(s.to_string()),
                        _ => Err(invalid(NAME, "types must be non-empty strings")),
                    })
                    .collect::<Result<_, _>>()?,
            ),
            Some(_) => return Err(invalid(NAME, "types must be \"*\" or a list of types")),
        };
        let min_length = c.min_length.unwrap_or(20);
        if min_length < 1 {
            return Err(invalid(NAME, "min_length must be at least 1"));
        }
        let level = c.comp_level.unwrap_or(1);
        if !(1..=9).contains(&level) {
            return Err(invalid(NAME, "comp_level must be between 1 and 9"));
        }
        let http11 = match c.http_version {
            None => true,
            Some(1.1) => true,
            Some(1.0) => false,
            Some(_) => return Err(invalid(NAME, "http_version must be 1.1 or 1.0")),
        };
        if let Some(b) = c.buffers {
            if b.number.is_some_and(|n| n < 1) || b.size.is_some_and(|n| n < 1) {
                return Err(invalid(NAME, "buffers number and size must be at least 1"));
            }
        }
        Ok(Gzip {
            types,
            min_length: min_length as u64,
            level: level as u32,
            http11,
            vary: c.vary.unwrap_or(false),
        })
    }
}

impl Plugin for Gzip {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        995
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn request_phase(&self) -> bool {
        false
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        let header = |n: &str| resp.headers.get(n).and_then(|v| v.to_str().ok());
        // like nginx, no Content-Type: no compression
        let content_type = header("content-type")?;
        if let Some(types) = &self.types {
            let media = content_type.split(';').next().unwrap_or_default();
            if !types.iter().any(|t| t == media) {
                return None;
            }
        }
        // a missing Content-Length is not checked
        if let Some(len) = header("content-length").and_then(|v| v.trim().parse::<u64>().ok()) {
            if len < self.min_length {
                return None;
            }
        }
        if self.http11 && req.http10 {
            return None;
        }
        ctx.gzip = Some(self.level);
        if self.vary {
            let _ = resp.append_header("vary", "Accept-Encoding");
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    /// The level asked for, and the Vary headers after the filter.
    fn filter(conf: Value, req: Req, headers: &[(&'static str, &str)]) -> (Option<u32>, usize) {
        let p = Gzip::from_conf(&conf).unwrap();
        let mut resp = ResponseHeader::build(200, None).unwrap();
        for (k, v) in headers {
            resp.append_header(*k, *v).unwrap();
        }
        let mut ctx = PluginCtx::default();
        assert_eq!(p.header_filter(&req.info(), &mut resp, &mut ctx), None);
        (ctx.gzip, resp.headers.get_all("vary").iter().count())
    }

    #[test]
    fn compresses_the_listed_types_only() {
        let html = [("content-type", "text/html; charset=utf-8")];
        assert_eq!(filter(json!({}), Req::get("/"), &html), (Some(1), 0));
        let js = [("content-type", "application/json")];
        assert_eq!(filter(json!({}), Req::get("/"), &js).0, None);
        assert_eq!(filter(json!({"types": "*"}), Req::get("/"), &js).0, Some(1));
        let conf = json!({"types": ["text/plain", "application/json"], "comp_level": 6});
        assert_eq!(filter(conf, Req::get("/"), &js).0, Some(6));
        assert_eq!(filter(json!({"types": "*"}), Req::get("/"), &[]).0, None);
    }

    #[test]
    fn short_bodies_and_old_clients_are_left_alone() {
        let short = [("content-type", "text/html"), ("content-length", "19")];
        assert_eq!(filter(json!({}), Req::get("/"), &short).0, None);
        let enough = [("content-type", "text/html"), ("content-length", "20")];
        assert_eq!(filter(json!({}), Req::get("/"), &enough).0, Some(1));
        assert_eq!(
            filter(json!({"min_length": 1}), Req::get("/"), &short).0,
            Some(1)
        );

        let mut old = Req::get("/");
        old.http10 = true;
        assert_eq!(filter(json!({}), old, &enough).0, None);
        let mut old = Req::get("/");
        old.http10 = true;
        assert_eq!(
            filter(json!({"http_version": 1.0}), old, &enough).0,
            Some(1)
        );
    }

    #[test]
    fn vary_is_added_when_asked() {
        let html = [("content-type", "text/html"), ("vary", "Origin")];
        assert_eq!(
            filter(json!({"vary": true}), Req::get("/"), &html),
            (Some(1), 2)
        );
    }

    #[test]
    fn bad_configurations_are_refused() {
        for conf in [
            json!({"types": []}),
            json!({"types": "text/html"}),
            json!({"types": [""]}),
            json!({"min_length": 0}),
            json!({"comp_level": 10}),
            json!({"http_version": 2}),
            json!({"buffers": {"number": 0}}),
        ] {
            assert!(Gzip::from_conf(&conf).is_err(), "{conf}");
        }
    }
}
