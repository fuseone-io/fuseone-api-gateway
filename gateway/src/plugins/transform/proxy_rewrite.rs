//! `proxy-rewrite`: rewrites the URI, host, method and headers of the request
//! sent upstream. Compatible with the APISIX plugin configuration (`uri`,
//! `regex_uri`, `host`, `method`, `headers` with `set`/`add`/`remove`, or the
//! legacy flat header map).

use crate::plugins::{BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo};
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
        let new_path = match (&self.uri, &self.regex_uri) {
            (Some(uri), _) => Some(uri.clone()),
            (None, Some((re, rep))) => crate::plugins::ngx_sub(re, req.path, rep),
            _ => None,
        };
        if let Some(path) = new_path {
            ctx.upstream_uri = Some(match req.query {
                Some(q) if !q.is_empty() && !path.contains('?') => format!("{path}?{q}"),
                _ => path,
            });
        }
        if let Some(h) = &self.host {
            ctx.upstream_host = Some(h.clone());
        }
        if let Some(m) = &self.method {
            ctx.upstream_method = Some(m.clone());
        }
        ctx.set_headers.extend(self.set_headers.iter().cloned());
        ctx.add_headers.extend(self.add_headers.iter().cloned());
        ctx.remove_headers
            .extend(self.remove_headers.iter().cloned());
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
