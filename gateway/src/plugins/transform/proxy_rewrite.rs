// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `proxy-rewrite`: rewrites the URI, host, method and headers of the request
//! sent upstream. Compatible with the APISIX plugin configuration (`uri`,
//! `regex_uri`, `host`, `method`, `headers` with `set`/`add`/`remove`, or the
//! legacy flat header map).

use crate::plugins::{BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo};
use crate::uri::escape_uri;
use regex::Regex;
use serde_json::Value;

#[derive(Debug)]
pub struct ProxyRewrite {
    uri: Option<String>,
    regex_uri: Option<(Regex, String)>,
    host: Option<String>,
    method: Option<String>,
    set_headers: Vec<(String, String)>,
    add_headers: Vec<(String, String)>,
    remove_headers: Vec<String>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    let pairs = serde_json::json!({
        "type": "object",
        "additionalProperties": {"type": ["string", "number"]}
    });
    serde_json::json!({
        "type": "object",
        "properties": {
            "uri": {"type": "string"},
            "regex_uri": {
                "type": "array",
                "items": {"type": "string"},
                "minItems": 2,
                "maxItems": 2
            },
            "host": {"type": "string"},
            "method": {"type": "string"},
            "headers": {
                "description": "set, add and remove, or a flat map of the headers to set",
                "type": "object",
                "properties": {
                    "set": pairs,
                    "add": pairs,
                    "remove": {"type": "array", "items": {"type": "string"}}
                },
                "additionalProperties": {"type": ["string", "number"]}
            }
        }
    })
}

impl ProxyRewrite {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let invalid = |m: String| BuildError::Invalid(format!("proxy-rewrite: {m}"));
        let obj = conf
            .as_object()
            .ok_or_else(|| invalid("configuration must be an object".into()))?;
        let string = |k: &str| -> Result<Option<String>, BuildError> {
            match obj.get(k) {
                None | Some(Value::Null) => Ok(None),
                Some(Value::String(s)) => Ok(Some(s.clone())),
                Some(_) => Err(invalid(format!("{k} must be a string"))),
            }
        };
        let regex_uri = match obj.get("regex_uri") {
            None | Some(Value::Null) => None,
            Some(Value::Array(a)) if a.len() == 2 => {
                let (Some(pat), Some(rep)) = (a[0].as_str(), a[1].as_str()) else {
                    return Err(invalid("regex_uri must be two strings".into()));
                };
                let re = Regex::new(pat).map_err(|e| invalid(format!("regex_uri: {e}")))?;
                Some((re, rep.to_string()))
            }
            Some(_) => return Err(invalid("regex_uri must be [pattern, replacement]".into())),
        };
        let pairs = |v: Option<&Value>| -> Result<Vec<(String, String)>, BuildError> {
            match v {
                None | Some(Value::Null) => Ok(vec![]),
                Some(Value::Object(m)) => m
                    .iter()
                    .map(|(k, v)| match v {
                        Value::String(s) => Ok((k.clone(), s.clone())),
                        Value::Number(n) => Ok((k.clone(), n.to_string())),
                        _ => Err(invalid(format!("header {k} must be a string"))),
                    })
                    .collect(),
                Some(_) => Err(invalid("headers must be an object".into())),
            }
        };
        let (mut set_headers, mut add_headers, mut remove_headers) = (vec![], vec![], vec![]);
        if let Some(Value::Object(h)) = obj.get("headers") {
            let structured = ["set", "add", "remove"].iter().any(|k| h.contains_key(*k));
            if structured {
                set_headers = pairs(h.get("set"))?;
                add_headers = pairs(h.get("add"))?;
                remove_headers = match h.get("remove") {
                    None | Some(Value::Null) => vec![],
                    Some(Value::Array(a)) => a
                        .iter()
                        .map(|v| {
                            v.as_str()
                                .map(str::to_string)
                                .ok_or_else(|| invalid("remove must list strings".into()))
                        })
                        .collect::<Result<_, _>>()?,
                    Some(_) => return Err(invalid("remove must be an array".into())),
                };
            } else {
                set_headers = pairs(obj.get("headers"))?;
            }
        }
        Ok(ProxyRewrite {
            uri: string("uri")?,
            regex_uri,
            host: string("host")?,
            method: string("method")?.map(|m| m.to_ascii_uppercase()),
            set_headers,
            add_headers,
            remove_headers,
        })
    }
}

/// Control characters %-escaped, the rest kept: the query the configuration
/// wrote keeps its `?`, `=` and `&` (APISIX's escape_uri_control_chars).
fn escape_controls(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        if c.is_ascii_control() {
            out.push_str(&format!("%{:02X}", c as u8));
        } else {
            out.push(c);
        }
    }
    out
}

impl Plugin for ProxyRewrite {
    fn name(&self) -> &'static str {
        "proxy-rewrite"
    }

    fn priority(&self) -> i32 {
        1008
    }

    fn phase(&self) -> Phase {
        Phase::Rewrite
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _consumers: &Consumers) -> Outcome {
        // As APISIX: the rewrite works on the decoded path, then the result is
        // escaped again. A `?` separates a query only when the configuration
        // wrote it, not when the client's path brought one (`%3F`).
        let new_path = match (&self.uri, &self.regex_uri) {
            (Some(uri), _) => Some((uri.clone(), true)),
            (None, Some((re, rep))) => crate::plugins::ngx_sub(re, req.path, rep)
                .map(|path| (path, !req.path.contains('?'))),
            _ => None,
        };
        if let Some((path, own_query)) = new_path {
            let (path, query) = match path.split_once('?').filter(|_| own_query) {
                Some((p, q)) => (p, Some(escape_controls(q))),
                None => (path.as_str(), None),
            };
            let mut uri = escape_uri(path);
            match (query, req.query) {
                (Some(own), Some(args)) => uri = format!("{uri}?{own}&{args}"),
                (Some(own), None) => uri = format!("{uri}?{own}"),
                (None, Some(args)) => uri = format!("{uri}?{args}"),
                (None, None) => {}
            }
            ctx.upstream_uri = Some(uri);
        }
        if let Some(h) = &self.host {
            ctx.upstream_host = Some(h.clone());
        }
        if let Some(m) = &self.method {
            ctx.upstream_method = Some(m.clone());
        }
        if ctx.plan.is_some() {
            // Header removals and replacements in a later plan policy
            // also cancel edits queued by earlier policies.
            for name in &self.remove_headers {
                ctx.set_request_header(name, &[]);
            }
            for (name, value) in &self.set_headers {
                ctx.set_request_header(name, std::slice::from_ref(value));
            }
        } else {
            ctx.set_headers.extend(self.set_headers.iter().cloned());
            ctx.remove_headers
                .extend(self.remove_headers.iter().cloned());
        }
        ctx.add_headers.extend(self.add_headers.iter().cloned());
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(conf: Value, path: &str) -> PluginCtx {
        let p = ProxyRewrite::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            p.access(&Req::get(path).info(), &mut ctx, &Consumers::default()),
            Outcome::Continue
        );
        ctx
    }

    #[test]
    fn fixed_uri_keeps_the_query_string() {
        let ctx = run(json!({"uri": "/anything"}), "/old?a=1");
        assert_eq!(ctx.upstream_uri.as_deref(), Some("/anything?a=1"));
    }

    #[test]
    fn regex_uri_rewrites_with_captures() {
        let ctx = run(
            json!({"regex_uri": ["^/api/v1/(.*)", "/v1/$1"]}),
            "/api/v1/users/7",
        );
        assert_eq!(ctx.upstream_uri.as_deref(), Some("/v1/users/7"));
        let untouched = run(json!({"regex_uri": ["^/api/v1/(.*)", "/v1/$1"]}), "/other");
        assert_eq!(untouched.upstream_uri, None);
        // nginx semantics: $1 followed by text
        let ctx = run(json!({"regex_uri": ["^/old/(.*)", "/new/$1x"]}), "/old/a");
        assert_eq!(ctx.upstream_uri.as_deref(), Some("/new/ax"));
    }

    /// The upstream URI for a decoded `path` and a raw `query`.
    fn rewritten(conf: Value, path: &str, query: Option<&str>) -> Option<String> {
        let p = ProxyRewrite::from_conf(&conf).unwrap();
        let mut req = Req::get("/");
        req.path = path.to_string();
        req.query = query.map(str::to_string);
        let mut ctx = PluginCtx::default();
        p.access(&req.info(), &mut ctx, &Consumers::default());
        ctx.upstream_uri
    }

    #[test]
    fn decoded_characters_are_escaped_again_as_apisix_does() {
        // the context-path rewrite the console adds to an API
        let strip = json!({"regex_uri": ["^/orders(?:/(.*))?$", "/$1"]});
        let cases = [
            ("/orders/a", "/a?x=1"),
            // %3F, %23, %20, %25 and UTF-8 decoded in the path: not separators
            ("/orders/a?b", "/a%3Fb?x=1"),
            ("/orders/a#b", "/a%23b?x=1"),
            ("/orders/a b", "/a%20b?x=1"),
            ("/orders/a%b", "/a%25b?x=1"),
            ("/orders/\u{fc}", "/%C3%BC?x=1"),
        ];
        for (path, want) in cases {
            assert_eq!(
                rewritten(strip.clone(), path, Some("x=1")).as_deref(),
                Some(want),
                "{path}"
            );
        }
        assert_eq!(
            rewritten(strip, "/orders/a b", None).as_deref(),
            Some("/a%20b")
        );
    }

    #[test]
    fn a_query_the_configuration_writes_is_kept() {
        let conf = json!({"regex_uri": ["^/old/(.*)", "/new?id=$1"]});
        assert_eq!(
            rewritten(conf.clone(), "/old/7", Some("a=1")).as_deref(),
            Some("/new?id=7&a=1")
        );
        assert_eq!(
            rewritten(conf, "/old/7", None).as_deref(),
            Some("/new?id=7")
        );
        // but not one the client's decoded path brings
        let conf = json!({"regex_uri": ["^/old/(.*)", "/new/$1"]});
        assert_eq!(
            rewritten(conf, "/old/a?b", Some("a=1")).as_deref(),
            Some("/new/a%3Fb?a=1")
        );
        let fixed = json!({"uri": "/x?k=v"});
        assert_eq!(
            rewritten(fixed, "/old", Some("a=1")).as_deref(),
            Some("/x?k=v&a=1")
        );
    }

    #[test]
    fn host_method_and_headers() {
        let ctx = run(
            json!({"host": "internal.svc", "method": "post",
                   "headers": {"set": {"X-Env": "demo"}, "add": {"X-Tag": "a"}, "remove": ["X-Debug"]}}),
            "/",
        );
        assert_eq!(ctx.upstream_host.as_deref(), Some("internal.svc"));
        assert_eq!(ctx.upstream_method.as_deref(), Some("POST"));
        assert_eq!(
            ctx.set_headers,
            vec![("X-Env".to_string(), "demo".to_string())]
        );
        assert_eq!(
            ctx.add_headers,
            vec![("X-Tag".to_string(), "a".to_string())]
        );
        assert_eq!(ctx.remove_headers, vec!["X-Debug".to_string()]);
    }

    #[test]
    fn legacy_flat_header_map_sets_headers() {
        let ctx = run(json!({"headers": {"X-Api-Version": "2"}}), "/");
        assert_eq!(
            ctx.set_headers,
            vec![("X-Api-Version".to_string(), "2".to_string())]
        );
    }

    #[test]
    fn invalid_regex_is_rejected() {
        assert!(matches!(
            ProxyRewrite::from_conf(&json!({"regex_uri": ["(", "/x"]})),
            Err(BuildError::Invalid(_))
        ));
    }
}
