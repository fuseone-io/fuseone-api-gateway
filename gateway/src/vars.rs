// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! nginx/APISIX variables (`ctx.var`) and `$var` templates
//! (`core.utils.resolve_var`), for the plugins that take variable names or
//! templates in their configuration.

use crate::plugins::{PluginCtx, RequestInfo};
use std::borrow::Cow;

/// The value of variable `name` for this request, as APISIX's `ctx.var`.
/// Unknown variables have no value.
pub fn get<'a>(name: &str, req: &'a RequestInfo, ctx: &'a PluginCtx) -> Option<Cow<'a, str>> {
    let b = Cow::Borrowed;
    if let Some(h) = name.strip_prefix("http_") {
        return header(req, &h.replace('_', "-"));
    }
    if let Some(a) = name.strip_prefix("arg_") {
        return arg(req.query?, a).map(b);
    }
    if let Some(c) = name.strip_prefix("cookie_") {
        return cookie(req, c).map(b);
    }
    if let Some(v) = name.strip_prefix("ctx_") {
        return ctx
            .vars
            .iter()
            .find(|(k, _)| k == v)
            .map(|(_, v)| b(v.as_str()));
    }
    if let Some(g) = name.strip_prefix("geoip_") {
        return ctx.geo(req)?.var(g).map(Cow::Owned);
    }
    if let Some(p) = name.strip_prefix("uri_param_") {
        return ctx
            .uri_params
            .iter()
            .find(|(k, _)| k == p)
            .map(|(_, v)| b(v.as_str()));
    }
    if name.starts_with("ssl_") {
        return ctx.tls.as_ref()?.var(name).map(Cow::Owned);
    }
    match name {
        "remote_addr" => Some(b(ctx.client_ip(req))),
        // nginx's: the address the connection came from, before the client's
        // was taken from a trusted proxy's header
        "realip_remote_addr" => Some(b(ctx.peer_ip.as_deref().unwrap_or(req.client_ip))),
        "remote_port" => ctx.remote_port.map(|p| Cow::Owned(p.to_string())),
        "server_addr" => ctx.server_addr.map(|a| Cow::Owned(a.ip().to_string())),
        "server_port" => ctx.server_addr.map(|a| Cow::Owned(a.port().to_string())),
        "uri" => Some(b(req.path)),
        "request_uri" => Some(match req.query {
            Some(q) => Cow::Owned(format!("{}?{q}", req.path)),
            None => b(req.path),
        }),
        "args" | "query_string" => req.query.map(b),
        "is_args" => Some(b(if req.query.is_some() { "?" } else { "" })),
        "request_method" => Some(b(req.method)),
        "host" => Some(b(req.host)),
        "scheme" => Some(b(if req.https { "https" } else { "http" })),
        "route_id" => Some(b(req.route_id)),
        "service_id" => req.service_id.map(b),
        "consumer_name" => ctx.consumer_name().map(b),
        // when a plugin of the route read it (as nginx, only a body read)
        "request_body" => ctx
            .request_body
            .as_ref()
            .map(|r| String::from_utf8_lossy(&r.data)),
        "mqtt_client_id" => ctx.mqtt_client_id.as_deref().map(b),
        "graphql_operation" => ctx.graphql(req).map(|g| b(g.kind)),
        "graphql_name" => ctx.graphql(req).map(|g| b(g.name.as_str())),
        "remote_user" => remote_user(req).map(Cow::Owned),
        "consumer_group_id" => ctx.consumer.as_deref()?.group_id.as_deref().map(b),
        // declared by APISIX's nginx.conf, set by opentelemetry's set_ngx_var
        "opentelemetry_context_traceparent"
        | "opentelemetry_trace_id"
        | "opentelemetry_span_id" => {
            let span = ctx.span.as_deref().filter(|s| s.set_ngx_var);
            Some(Cow::Owned(span.map_or_else(String::new, |s| match name {
                "opentelemetry_trace_id" => s.trace_id.clone(),
                "opentelemetry_span_id" => s.span_id.clone(),
                _ => s.traceparent(),
            })))
        }
        _ => crate::plugins::ai::var(name, ctx).map(Cow::Owned),
    }
}

/// The value of list variable `name` (`graphql_root_fields`), which
/// [`get`] does not give.
pub fn list<'a>(name: &str, req: &RequestInfo, ctx: &'a PluginCtx) -> Option<&'a [String]> {
    match name {
        "graphql_root_fields" => ctx.graphql(req).map(|g| &g.root_fields[..]),
        _ => None,
    }
}

/// Whether the request meets `expr`, with the variables of the request
/// phase.
pub fn matches(expr: &crate::expr::Expr, req: &RequestInfo, ctx: &PluginCtx) -> bool {
    expr.eval_lists(&|name| get(name, req, ctx).map(Cow::into_owned), &|name| {
        list(name, req, ctx)
    })
}

/// Like [`get`], plus the variables of the response phases: `status`,
/// `sent_http_<name>`, and `upstream_status` and `upstream_http_<name>` when
/// the response came from the upstream.
pub fn get_response(
    name: &str,
    req: &RequestInfo,
    ctx: &PluginCtx,
    resp: &crate::plugins::ResponseHeader,
) -> Option<String> {
    let resp_header = |h: &str| {
        resp.headers
            .get(h.replace('_', "-"))
            .and_then(|v| v.to_str().ok())
            .map(str::to_string)
    };
    if let Some(h) = name.strip_prefix("sent_http_") {
        return resp_header(h);
    }
    if let Some(h) = name.strip_prefix("upstream_http_") {
        return ctx.upstream_status.and_then(|_| resp_header(h));
    }
    match name {
        "status" => Some(resp.status.as_u16().to_string()),
        "upstream_status" => ctx.upstream_status.map(|s| s.to_string()),
        _ => get(name, req, ctx).map(Cow::into_owned),
    }
}

/// `$http_<name>`: the first value, except Cookie and X-Forwarded-For whose
/// values nginx joins.
fn header<'a>(req: &'a RequestInfo, name: &str) -> Option<Cow<'a, str>> {
    let sep = match name.to_ascii_lowercase().as_str() {
        "cookie" => "; ",
        "x-forwarded-for" => ", ",
        _ => return req.header(name).map(Cow::Borrowed),
    };
    let values: Vec<&str> = req
        .headers
        .get_all(name)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .collect();
    match values.len() {
        0 => None,
        1 => Some(Cow::Borrowed(values[0])),
        _ => Some(Cow::Owned(values.join(sep))),
    }
}

/// `$arg_<name>`: raw value of the first argument with that name, ignoring case.
pub(crate) fn arg<'a>(query: &'a str, name: &str) -> Option<&'a str> {
    query.split('&').find_map(|pair| {
        let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
        k.eq_ignore_ascii_case(name).then_some(v)
    })
}

/// `$remote_user`: the user of a Basic Authorization header.
fn remote_user(req: &RequestInfo) -> Option<String> {
    use base64::Engine;
    let v = req.header("authorization")?;
    let (scheme, cred) = v.trim_start().split_once(' ')?;
    if !scheme.eq_ignore_ascii_case("basic") {
        return None;
    }
    let raw = base64::engine::general_purpose::STANDARD
        .decode(cred.trim())
        .ok()?;
    let raw = String::from_utf8(raw).ok()?;
    // nginx wants "user:password", with a user
    let (user, _) = raw.split_once(':')?;
    (!user.is_empty()).then(|| user.to_string())
}

fn cookie<'a>(req: &'a RequestInfo, name: &str) -> Option<&'a str> {
    req.headers
        .get_all("cookie")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(';'))
        .find_map(|pair| {
            let (k, v) = pair.trim().split_once('=')?;
            k.eq_ignore_ascii_case(name).then_some(v)
        })
}

/// `name`, `name ?? default` or `name ??` (no default, as APISIX).
fn var_seg(spec: &str) -> Seg {
    match spec.split_once("??") {
        Some((name, default)) => {
            let default = default.trim();
            Seg::Var {
                name: name.trim().to_string(),
                default: (!default.is_empty()).then(|| default.to_string()),
            }
        }
        None => Seg::Var {
            name: spec.to_string(),
            default: None,
        },
    }
}

#[derive(Debug, Clone, PartialEq)]
enum Seg {
    Lit(String),
    Var {
        name: String,
        default: Option<String>,
    },
}

/// A string with `$name`, `${name}` or `${name ?? default}` references.
/// `\$` keeps a dollar sign (and the backslash, as APISIX does).
#[derive(Debug, Clone, PartialEq)]
pub struct Template {
    segs: Vec<Seg>,
}

impl Template {
    pub fn parse(tpl: &str) -> Template {
        let mut segs = Vec::new();
        let mut lit = String::new();
        let mut rest = tpl;
        while let Some(i) = rest.find('$') {
            let escaped = rest[..i].ends_with('\\');
            lit.push_str(&rest[..i]);
            let after = &rest[i + 1..];
            let var = if escaped {
                None
            } else if let Some(braced) = after.strip_prefix('{') {
                braced
                    .find('}')
                    .filter(|&end| !braced[..end].trim().is_empty())
                    .map(|end| (braced[..end].trim(), end + 2))
            } else {
                let end = after
                    .find(|c: char| !(c.is_ascii_alphanumeric() || c == '_' || c == '.'))
                    .unwrap_or(after.len());
                (end > 0).then(|| (&after[..end], end))
            };
            match var {
                Some((name, used)) => {
                    if !lit.is_empty() {
                        segs.push(Seg::Lit(std::mem::take(&mut lit)));
                    }
                    segs.push(var_seg(name));
                    rest = &after[used..];
                }
                None => {
                    lit.push('$');
                    rest = after;
                }
            }
        }
        lit.push_str(rest);
        if !lit.is_empty() {
            segs.push(Seg::Lit(lit));
        }
        Template { segs }
    }

    /// Whether the template references any variable.
    pub fn has_vars(&self) -> bool {
        self.segs.iter().any(|s| matches!(s, Seg::Var { .. }))
    }

    /// The resolved string and how many variables had a value (or default).
    /// Variables without a value resolve to an empty string.
    pub fn resolve(&self, lookup: &dyn Fn(&str) -> Option<String>) -> (String, usize) {
        let mut out = String::new();
        let mut resolved = 0;
        for seg in &self.segs {
            match seg {
                Seg::Lit(s) => out.push_str(s),
                Seg::Var { name, default } => {
                    if let Some(v) = lookup(name).or_else(|| default.clone()) {
                        out.push_str(&v);
                        resolved += 1;
                    }
                }
            }
        }
        (out, resolved)
    }

    pub fn resolve_req(&self, req: &RequestInfo, ctx: &PluginCtx) -> (String, usize) {
        self.resolve(&|name| get(name, req, ctx).map(Cow::into_owned))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::Consumer;
    use std::sync::Arc;

    fn var(name: &str, req: &Req, ctx: &PluginCtx) -> Option<String> {
        get(name, &req.info(), ctx).map(Cow::into_owned)
    }

    #[test]
    fn remote_user_is_the_basic_auth_user() {
        let ctx = PluginCtx::default();
        // "jack:pw", ":pw" and "jack" in base64
        for (auth, user) in [
            ("Basic amFjazpwdw==", Some("jack")),
            ("basic amFjazpwdw==", Some("jack")),
            ("Basic OnB3", None),
            ("Basic amFjaw==", None),
            ("Bearer amFjazpwdw==", None),
        ] {
            let req = Req::get("/").header("authorization", auth);
            assert_eq!(var("remote_user", &req, &ctx).as_deref(), user, "{auth}");
        }
        assert_eq!(var("remote_user", &Req::get("/"), &ctx), None);
    }

    #[test]
    fn connection_addresses() {
        let req = Req::get("/");
        let mut ctx = PluginCtx::default();
        assert_eq!(var("server_addr", &req, &ctx), None);
        ctx.server_addr = Some("10.1.2.3:9100".parse().unwrap());
        ctx.remote_port = Some(51000);
        assert_eq!(var("server_addr", &req, &ctx).as_deref(), Some("10.1.2.3"));
        assert_eq!(var("server_port", &req, &ctx).as_deref(), Some("9100"));
        assert_eq!(var("remote_port", &req, &ctx).as_deref(), Some("51000"));
    }

    #[test]
    fn request_variables() {
        let req = Req::get("/a/b?x=1&Name=jo&e=")
            .header("user-agent", "curl/8")
            .header("x-forwarded-for", "1.1.1.1")
            .header("x-forwarded-for", "2.2.2.2")
            .header("x-multi", "first")
            .header("x-multi", "second")
            .header("cookie", "sid=abc; Theme=dark")
            .with_ip("10.0.0.9");
        let ctx = PluginCtx::default();
        let v = |n: &str| var(n, &req, &ctx);
        assert_eq!(v("remote_addr").as_deref(), Some("10.0.0.9"));
        assert_eq!(v("uri").as_deref(), Some("/a/b"));
        assert_eq!(v("request_uri").as_deref(), Some("/a/b?x=1&Name=jo&e="));
        assert_eq!(v("args").as_deref(), Some("x=1&Name=jo&e="));
        assert_eq!(v("query_string").as_deref(), Some("x=1&Name=jo&e="));
        assert_eq!(v("is_args").as_deref(), Some("?"));
        assert_eq!(v("request_method").as_deref(), Some("GET"));
        assert_eq!(v("host").as_deref(), Some("api.example.com"));
        assert_eq!(v("scheme").as_deref(), Some("http"));
        assert_eq!(v("route_id").as_deref(), Some("r1"));
        assert_eq!(v("service_id"), None);
        assert_eq!(v("http_user_agent").as_deref(), Some("curl/8"));
        // nginx joins repeated X-Forwarded-For and Cookie, takes the first otherwise
        assert_eq!(
            v("http_x_forwarded_for").as_deref(),
            Some("1.1.1.1, 2.2.2.2")
        );
        assert_eq!(v("http_x_multi").as_deref(), Some("first"));
        assert_eq!(v("http_missing"), None);
        // argument and cookie names are case-insensitive, values raw
        assert_eq!(v("arg_name").as_deref(), Some("jo"));
        assert_eq!(v("arg_e").as_deref(), Some(""));
        assert_eq!(v("arg_zz"), None);
        assert_eq!(v("cookie_theme").as_deref(), Some("dark"));
        assert_eq!(v("cookie_sid").as_deref(), Some("abc"));
        assert_eq!(v("consumer_name"), None);
        assert_eq!(v("no_such_var"), None);
    }

    #[test]
    fn no_query_means_empty_is_args() {
        let req = Req::get("/a");
        let ctx = PluginCtx::default();
        assert_eq!(var("is_args", &req, &ctx).as_deref(), Some(""));
        assert_eq!(var("args", &req, &ctx), None);
        assert_eq!(var("request_uri", &req, &ctx).as_deref(), Some("/a"));
    }

    #[test]
    fn uri_parameters() {
        let req = Req::get("/users/7");
        let ctx = PluginCtx {
            uri_params: vec![("id".into(), "7".into())],
            ..Default::default()
        };
        assert_eq!(var("uri_param_id", &req, &ctx).as_deref(), Some("7"));
        assert_eq!(var("uri_param_other", &req, &ctx), None);
    }

    #[test]
    fn context_variables() {
        let req = Req::get("/");
        let mut consumer = Consumer::new("jack");
        consumer.group_id = Some("gold".into());
        let ctx = PluginCtx {
            consumer: Some(Arc::new(consumer)),
            client_ip: Some("203.0.113.5".into()),
            ..Default::default()
        };
        assert_eq!(var("consumer_name", &req, &ctx).as_deref(), Some("jack"));
        assert_eq!(
            var("consumer_group_id", &req, &ctx).as_deref(),
            Some("gold")
        );
        // real-ip replaced the client address
        assert_eq!(
            var("remote_addr", &req, &ctx).as_deref(),
            Some("203.0.113.5")
        );
        // the connection's address: the request's, or the one the listener
        // replaced with a trusted proxy's client
        assert_eq!(
            var("realip_remote_addr", &req, &ctx).as_deref(),
            Some(req.client_ip.as_str())
        );
        let ctx = PluginCtx {
            peer_ip: Some("10.0.0.2".into()),
            ..Default::default()
        };
        assert_eq!(
            var("realip_remote_addr", &req, &ctx).as_deref(),
            Some("10.0.0.2")
        );
    }

    fn resolve(tpl: &str) -> (String, usize) {
        Template::parse(tpl).resolve(&|n| match n {
            "host" => Some("example.com".into()),
            "arg_id" => Some("7".into()),
            "a.b" => Some("dotted".into()),
            _ => None,
        })
    }

    #[test]
    fn templates() {
        assert_eq!(resolve("plain"), ("plain".into(), 0));
        assert_eq!(
            resolve("https://$host/x"),
            ("https://example.com/x".into(), 1)
        );
        assert_eq!(resolve("${host}:${ arg_id }"), ("example.com:7".into(), 2));
        assert_eq!(resolve("$host$arg_id"), ("example.com7".into(), 2));
        assert_eq!(resolve("$a.b"), ("dotted".into(), 1));
        assert_eq!(resolve("[$missing]"), ("[]".into(), 0));
        assert_eq!(resolve("${missing ?? none}"), ("none".into(), 1));
        assert_eq!(resolve("${host??none}"), ("example.com".into(), 1));
        assert_eq!(resolve("${missing??}"), ("".into(), 0));
        assert_eq!(resolve("cost: \\$host"), ("cost: \\$host".into(), 0));
        assert_eq!(resolve("100$"), ("100$".into(), 0));
        assert_eq!(resolve("$ {x}"), ("$ {x}".into(), 0));
        assert!(Template::parse("a$host").has_vars());
        assert!(!Template::parse("a\\$host").has_vars());
    }

    #[test]
    fn response_variables() {
        let req = Req::get("/a").header("x-in", "req");
        let mut ctx = PluginCtx::default();
        let mut resp = crate::plugins::ResponseHeader::build(201, None).unwrap();
        resp.insert_header("X-Out", "resp").unwrap();
        let v = |name: &str, ctx: &PluginCtx| get_response(name, &req.info(), ctx, &resp);
        assert_eq!(v("status", &ctx).as_deref(), Some("201"));
        assert_eq!(v("sent_http_x_out", &ctx).as_deref(), Some("resp"));
        assert_eq!(v("http_x_in", &ctx).as_deref(), Some("req"));
        // upstream variables exist only when the response came from the upstream
        assert_eq!(v("upstream_status", &ctx), None);
        assert_eq!(v("upstream_http_x_out", &ctx), None);
        ctx.upstream_status = Some(201);
        assert_eq!(v("upstream_status", &ctx).as_deref(), Some("201"));
        assert_eq!(v("upstream_http_x_out", &ctx).as_deref(), Some("resp"));
    }
}
