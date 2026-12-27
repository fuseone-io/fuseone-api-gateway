// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The log entry of a request, as APISIX's log-util builds it: the full
//! log (request, response, upstream, latencies, consumer) or a custom
//! `log_format` of variables, and the request and response bodies when
//! asked for.

use super::{logged_query, logged_request_line, logged_uri, number, var, var_text, Served};
use crate::expr::Expr;
use crate::plugins::security::request_validation::decode_form;
use crate::plugins::{invalid, BuildError, PluginCtx, RequestInfo, ResponseHeader};
use http::HeaderMap;
use serde_json::{Map, Value};

/// log-util's MAX_LOG_FORMAT_DEPTH: deeper objects log as `{}`.
const MAX_DEPTH: usize = 5;
const MAX_BODY: usize = 524288;

#[derive(Debug, Clone, PartialEq)]
enum Item {
    Var(String),
    Lit(Value),
    Nested(Vec<(String, Item)>),
}

fn format(v: &Value, depth: usize) -> Vec<(String, Item)> {
    let Value::Object(map) = v else {
        return Vec::new();
    };
    map.iter()
        .map(|(k, v)| {
            let item = match v {
                Value::Object(_) if depth >= MAX_DEPTH => Item::Nested(Vec::new()),
                Value::Object(_) => Item::Nested(format(v, depth + 1)),
                Value::String(s) if s.starts_with('$') => Item::Var(s[1..].to_string()),
                other => Item::Lit(other.clone()),
            };
            (k.clone(), item)
        })
        .collect()
}

fn references_body(items: &[(String, Item)]) -> bool {
    items.iter().any(|(_, i)| match i {
        Item::Var(v) => v == "request_body",
        Item::Nested(n) => references_body(n),
        Item::Lit(_) => false,
    })
}

/// The log settings every logger shares.
#[derive(Debug)]
pub struct Logger {
    format: Option<Vec<(String, Item)>>,
    extra: Option<Vec<(String, Item)>>,
    include_req_body: bool,
    req_expr: Option<Expr>,
    include_resp_body: bool,
    resp_expr: Option<Expr>,
    max_req_body_bytes: usize,
    max_resp_body_bytes: usize,
    /// `match`: log only requests one of these holds for.
    matches: Vec<Expr>,
}

fn object(
    plugin: &str,
    conf: &Value,
    key: &str,
) -> Result<Option<Vec<(String, Item)>>, BuildError> {
    match conf.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(v @ Value::Object(_)) => Ok(Some(format(v, 1))),
        Some(_) => Err(invalid(plugin, format!("{key} must be an object"))),
    }
}

fn flag(plugin: &str, conf: &Value, key: &str) -> Result<bool, BuildError> {
    match conf.get(key) {
        None | Some(Value::Null) => Ok(false),
        Some(Value::Bool(b)) => Ok(*b),
        Some(_) => Err(invalid(plugin, format!("{key} must be a boolean"))),
    }
}

fn size(plugin: &str, conf: &Value, key: &str) -> Result<usize, BuildError> {
    match conf.get(key) {
        None | Some(Value::Null) => Ok(MAX_BODY),
        Some(v) => match v.as_i64() {
            Some(n) if n >= 1 => Ok(n as usize),
            _ => Err(invalid(
                plugin,
                format!("{key} must be an integer of at least 1"),
            )),
        },
    }
}

fn expr(plugin: &str, conf: &Value, key: &str) -> Result<Option<Expr>, BuildError> {
    match conf.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Array(list)) if !list.is_empty() && list.iter().all(Value::is_array) => {
            Expr::compile(&Value::Array(list.clone()))
                .map(Some)
                .map_err(|e| {
                    invalid(
                        plugin,
                        format!("failed to validate the '{key}' expression: {e}"),
                    )
                })
        }
        Some(_) => Err(invalid(
            plugin,
            format!("{key} must be a non-empty list of expressions"),
        )),
    }
}

/// Header map as ngx.req.get_headers gives it: lowercase names, repeated
/// headers as arrays.
fn headers(map: &HeaderMap) -> Value {
    let mut out = Map::new();
    for name in map.keys() {
        let values: Vec<Value> = map
            .get_all(name)
            .iter()
            .map(|v| Value::from(String::from_utf8_lossy(v.as_bytes()).into_owned()))
            .collect();
        let v = if values.len() == 1 {
            values.into_iter().next().unwrap_or_default()
        } else {
            Value::Array(values)
        };
        out.insert(name.as_str().to_string(), v);
    }
    Value::Object(out)
}

fn text(body: &[u8], max: usize) -> Option<Value> {
    (!body.is_empty())
        .then(|| Value::from(String::from_utf8_lossy(&body[..body.len().min(max)]).into_owned()))
}

/// The fields every logger reads: what it logs, and when.
pub(crate) fn schema() -> Value {
    let exprs = serde_json::json!({"type": "array", "items": {"type": "array"}, "minItems": 1});
    serde_json::json!({
        "type": "object",
        "properties": {
            "log_format": {"type": "object"},
            "log_format_extra": {"type": "object"},
            "include_req_body": {"type": "boolean", "default": false},
            "include_req_body_expr": exprs,
            "include_resp_body": {"type": "boolean", "default": false},
            "include_resp_body_expr": exprs,
            "max_req_body_bytes": {"type": "integer", "minimum": 1, "default": MAX_BODY},
            "max_resp_body_bytes": {"type": "integer", "minimum": 1, "default": MAX_BODY},
            "match": {"type": "array", "items": {"type": "array"}}
        }
    })
}

impl Logger {
    pub fn from_conf(plugin: &str, conf: &Value) -> Result<Self, BuildError> {
        let matches = match conf.get("match") {
            None | Some(Value::Null) => Vec::new(),
            Some(Value::Array(list)) => list
                .iter()
                .map(|m| Expr::compile(m).map_err(|e| invalid(plugin, format!("match: {e}"))))
                .collect::<Result<_, _>>()?,
            Some(_) => return Err(invalid(plugin, "match must be a list of expressions")),
        };
        Ok(Logger {
            format: object(plugin, conf, "log_format")?,
            extra: object(plugin, conf, "log_format_extra")?,
            include_req_body: flag(plugin, conf, "include_req_body")?,
            req_expr: expr(plugin, conf, "include_req_body_expr")?,
            include_resp_body: flag(plugin, conf, "include_resp_body")?,
            resp_expr: expr(plugin, conf, "include_resp_body_expr")?,
            max_req_body_bytes: size(plugin, conf, "max_req_body_bytes")?,
            max_resp_body_bytes: size(plugin, conf, "max_resp_body_bytes")?,
            matches,
        })
    }

    fn logs_request_body(&self, req: &RequestInfo, ctx: &PluginCtx) -> bool {
        self.include_req_body
            && self.req_expr.as_ref().is_none_or(|e| {
                e.eval_lists(&|n| var_text(n, req, ctx), &|n| {
                    crate::vars::list(n, req, ctx)
                })
            })
    }

    /// Access phase: asks the proxy to keep a copy of the request body
    /// when it is logged.
    pub fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        let in_format = [&self.format, &self.extra]
            .into_iter()
            .flatten()
            .any(|f| references_body(f));
        if in_format || self.logs_request_body(req, ctx) {
            ctx.capture_request_body = ctx.capture_request_body.max(self.max_req_body_bytes);
        }
    }

    /// Header phase: asks the proxy to keep a copy of the response body
    /// when it is logged.
    pub fn header_filter(&self, req: &RequestInfo, resp: &ResponseHeader, ctx: &mut PluginCtx) {
        if !self.include_resp_body {
            return;
        }
        let wanted = self.resp_expr.as_ref().is_none_or(|e| {
            e.eval_lists(&|n| crate::vars::get_response(n, req, ctx, resp), &|n| {
                crate::vars::list(n, req, ctx)
            })
        });
        if wanted {
            ctx.capture_response_body = ctx.capture_response_body.max(self.max_resp_body_bytes);
        }
    }

    /// The request body kept for the log, up to `max` bytes.
    fn request_body(&self, ctx: &PluginCtx, max: usize) -> Option<Value> {
        match &ctx.request_body {
            Some(b) => text(&b.data, max),
            None => text(&ctx.captured_request_body, max),
        }
    }

    /// The response body kept for the log, decoded when the upstream sent
    /// it gzip-compressed.
    fn response_body(&self, ctx: &PluginCtx) -> Option<Value> {
        captured_response(ctx).map(Value::from)
    }

    fn custom(
        &self,
        items: &[(String, Item)],
        req: &RequestInfo,
        ctx: &PluginCtx,
    ) -> Map<String, Value> {
        let mut out = Map::new();
        for (k, item) in items {
            let v = match item {
                Item::Var(name) if name == "request_body" => {
                    self.request_body(ctx, self.max_req_body_bytes)
                }
                Item::Var(name) => var(name, req, ctx),
                Item::Lit(v) => Some(v.clone()),
                Item::Nested(n) => Some(Value::Object(self.custom(n, req, ctx))),
            };
            if let Some(v) = v {
                out.insert(k.clone(), v);
            }
        }
        out
    }

    fn full(&self, req: &RequestInfo, ctx: &PluginCtx, s: &Served) -> Map<String, Value> {
        let request_uri = logged_uri(req, ctx);
        let host = if super::hidden_header(ctx, "host") {
            "-"
        } else {
            req.host
        };
        let mut request = Map::new();
        request.insert(
            "url".into(),
            Value::from(format!(
                "{}://{}:{}{request_uri}",
                if req.https { "https" } else { "http" },
                host,
                s.server_port
            )),
        );
        request.insert("uri".into(), Value::from(request_uri.into_owned()));
        request.insert("method".into(), Value::from(req.method));
        request.insert(
            "headers".into(),
            headers(&super::logged_headers(&s.request_headers, ctx)),
        );
        request.insert(
            "querystring".into(),
            decode_form(logged_query(req, ctx).unwrap_or_default().as_bytes()),
        );
        request.insert("size".into(), Value::from(s.request_length));
        if self.logs_request_body(req, ctx) {
            if let Some(b) = self.request_body(ctx, self.max_req_body_bytes) {
                request.insert("body".into(), b);
            }
        }

        let mut response = Map::new();
        response.insert("status".into(), Value::from(s.status));
        response.insert("headers".into(), headers(&s.response_headers));
        response.insert("size".into(), Value::from(s.bytes_sent));
        if self.include_resp_body {
            if let Some(b) = self.response_body(ctx) {
                response.insert("body".into(), b);
            }
        }

        let latency = s.request_time * 1000.0;
        let upstream_latency = s.upstream_response_time.map(|t| t * 1000.0);
        let apisix_latency = (latency - upstream_latency.unwrap_or(0.0)).max(0.0);

        let mut log = Map::new();
        log.insert("request".into(), Value::Object(request));
        log.insert("response".into(), Value::Object(response));
        log.insert(
            "server".into(),
            serde_json::json!({"hostname": super::hostname(), "version": env!("CARGO_PKG_VERSION")}),
        );
        if let Some(a) = &s.upstream_addr {
            log.insert("upstream".into(), Value::from(a.clone()));
        }
        if req.route_id.is_empty() {
            log.insert("service_id".into(), Value::from(host));
        } else {
            log.insert(
                "service_id".into(),
                Value::from(req.service_id.unwrap_or_default()),
            );
            log.insert("route_id".into(), Value::from(req.route_id));
        }
        if let Some(c) = &ctx.consumer {
            log.insert(
                "consumer".into(),
                serde_json::json!({"username": c.username}),
            );
        }
        log.insert("client_ip".into(), Value::from(ctx.client_ip(req)));
        log.insert("start_time".into(), number((s.start * 1000.0).round()));
        log.insert("latency".into(), number(latency));
        if let Some(u) = upstream_latency {
            log.insert("upstream_latency".into(), number(u));
        }
        log.insert("apisix_latency".into(), number(apisix_latency));
        log
    }

    /// The request as it came, for kafka-logger's `meta_format: origin`
    /// (log-util's get_req_original): the request line, the request headers
    /// (as the plugins left them) and, with include_req_body, the body.
    /// The request line is logged without the query arguments an auth
    /// plugin hid; None when `match` leaves the request out.
    pub fn original(&self, req: &RequestInfo, ctx: &PluginCtx) -> Option<String> {
        if !self.wanted(req, ctx) {
            return None;
        }
        let default = Served::default();
        let served = ctx.served.as_deref().unwrap_or(&default);
        let headers = if ctx.served.is_some() {
            &served.request_headers
        } else {
            req.headers
        };
        let mut out = format!("{}\r\n", logged_request_line(&served.request_line, ctx));
        for (k, v) in super::logged_headers(headers, ctx).iter() {
            out.push_str(&format!(
                "{}: {}\r\n",
                k.as_str(),
                String::from_utf8_lossy(v.as_bytes())
            ));
        }
        out.push_str("\r\n");
        if self.include_req_body {
            if let Some(Value::String(body)) = self.request_body(ctx, self.max_req_body_bytes) {
                out.push_str(&body);
            }
        }
        Some(out)
    }

    /// Whether `match` keeps the request in the log.
    fn wanted(&self, req: &RequestInfo, ctx: &PluginCtx) -> bool {
        self.matches.is_empty()
            || self.matches.iter().any(|m| {
                m.eval_lists(&|n| var_text(n, req, ctx), &|n| {
                    crate::vars::list(n, req, ctx)
                })
            })
    }

    /// The entry for a served request, None when `match` leaves it out.
    pub fn entry(&self, req: &RequestInfo, ctx: &PluginCtx) -> Option<Value> {
        if !self.wanted(req, ctx) {
            return None;
        }
        let default = Served::default();
        let served = ctx.served.as_deref().unwrap_or(&default);
        let mut entry = match &self.format {
            Some(f) => {
                let mut e = self.custom(f, req, ctx);
                if !req.route_id.is_empty() {
                    e.insert("route_id".into(), Value::from(req.route_id));
                    if let Some(s) = req.service_id {
                        e.insert("service_id".into(), Value::from(s));
                    }
                }
                e
            }
            None => {
                let mut e = self.full(req, ctx, served);
                if let Some(extra) = &self.extra {
                    for (k, v) in self.custom(extra, req, ctx) {
                        e.entry(k).or_insert(v);
                    }
                }
                e
            }
        };
        if !entry.contains_key("route_id") {
            entry.insert("route_id".into(), Value::from("no-matched"));
        }
        Some(Value::Object(entry))
    }
}

/// The response body the proxy kept, decoded when the upstream sent it
/// gzip-compressed; `None` when no plugin asked for it.
pub(crate) fn captured_response(ctx: &PluginCtx) -> Option<String> {
    let body = &ctx.captured_response_body;
    if ctx.capture_response_body == 0 {
        return None;
    }
    if ctx.captured_response_encoding.as_deref() == Some("gzip") {
        use std::io::Read;
        let mut out = Vec::new();
        if flate2::read::MultiGzDecoder::new(&body[..])
            .read_to_end(&mut out)
            .is_ok()
        {
            return Some(String::from_utf8_lossy(&out).into_owned());
        }
    }
    Some(String::from_utf8_lossy(body).into_owned())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::{Consumer, RequestBody};
    use serde_json::json;
    use std::sync::Arc;

    fn served() -> Served {
        let mut req_h = HeaderMap::new();
        req_h.append("x-multi", "1".parse().unwrap());
        req_h.append("x-multi", "2".parse().unwrap());
        req_h.append("host", "api.example.com".parse().unwrap());
        let mut resp_h = HeaderMap::new();
        resp_h.append("content-type", "application/json".parse().unwrap());
        Served {
            status: 200,
            request_headers: req_h,
            response_headers: resp_h,
            bytes_sent: 166,
            body_bytes_sent: 11,
            request_length: 234,
            upstream_addr: Some("10.0.0.2:80".into()),
            upstream_response_time: Some(0.002),
            start: 1797796486.083,
            request_time: 0.005,
            server_port: 9080,
            ..Default::default()
        }
    }

    fn ctx() -> PluginCtx {
        PluginCtx {
            served: Some(Box::new(served())),
            upstream_status: Some(200),
            consumer: Some(Arc::new(Consumer::new("ann"))),
            ..Default::default()
        }
    }

    #[test]
    fn the_full_log_describes_request_response_and_timings() {
        let l = Logger::from_conf("t", &json!({})).unwrap();
        let req = Req::get("/a?a=1&a=2&b&c=");
        let e = l.entry(&req.info(), &ctx()).unwrap();
        assert_eq!(
            e["request"]["url"],
            "http://api.example.com:9080/a?a=1&a=2&b&c="
        );
        assert_eq!(e["request"]["uri"], "/a?a=1&a=2&b&c=");
        assert_eq!(e["request"]["method"], "GET");
        assert_eq!(e["request"]["headers"]["x-multi"], json!(["1", "2"]));
        assert_eq!(
            e["request"]["querystring"],
            json!({"a": ["1", "2"], "b": true, "c": ""})
        );
        assert_eq!(e["request"]["size"], 234);
        assert!(e["request"].get("body").is_none());
        assert_eq!(e["response"]["status"], 200);
        assert_eq!(e["response"]["headers"]["content-type"], "application/json");
        assert_eq!(e["response"]["size"], 166);
        assert_eq!(e["upstream"], "10.0.0.2:80");
        assert_eq!(e["route_id"], "r1");
        assert_eq!(e["service_id"], "");
        assert_eq!(e["consumer"], json!({"username": "ann"}));
        assert_eq!(e["client_ip"], "10.0.0.1");
        assert_eq!(e["start_time"], 1797796486083i64);
        assert_eq!(e["latency"].as_f64().unwrap().round(), 5.0);
        assert_eq!(e["upstream_latency"].as_f64().unwrap().round(), 2.0);
        assert_eq!(e["apisix_latency"].as_f64().unwrap().round(), 3.0);
        assert_eq!(e["server"]["version"], env!("CARGO_PKG_VERSION"));
    }

    #[test]
    fn bodies_are_logged_when_asked_and_expressions_allow() {
        let l = Logger::from_conf(
            "t",
            &json!({"include_req_body": true, "include_resp_body": true,
                "include_req_body_expr": [["arg_log", "==", "yes"]],
                "max_req_body_bytes": 5}),
        )
        .unwrap();
        let mut c = ctx();
        let req = Req::get("/a?log=yes");
        l.access(&req.info(), &mut c);
        assert_eq!(c.capture_request_body, 5);
        let resp = ResponseHeader::build(200, None).unwrap();
        l.header_filter(&req.info(), &resp, &mut c);
        assert_eq!(c.capture_response_body, MAX_BODY);
        c.captured_request_body = b"hello body".to_vec();
        c.captured_response_body = b"{\"ok\":true}".to_vec();
        let e = l.entry(&req.info(), &c).unwrap();
        assert_eq!(e["request"]["body"], "hello");
        assert_eq!(e["response"]["body"], "{\"ok\":true}");

        // the expression does not hold: no request body
        let mut c = ctx();
        let req = Req::get("/a");
        l.access(&req.info(), &mut c);
        assert_eq!(c.capture_request_body, 0);
        assert!(l.entry(&req.info(), &c).unwrap()["request"]
            .get("body")
            .is_none());

        // a body read before the plugins ran is used as is
        let mut c = ctx();
        c.request_body = Some(RequestBody {
            data: "read".into(),
            complete: true,
            declared: None,
        });
        assert_eq!(
            l.entry(&Req::get("/a?log=yes").info(), &c).unwrap()["request"]["body"],
            "read"
        );
    }

    #[test]
    fn gzip_response_bodies_are_decoded() {
        let l = Logger::from_conf("t", &json!({"include_resp_body": true})).unwrap();
        let mut c = ctx();
        c.capture_response_body = MAX_BODY;
        c.captured_response_body = crate::gzip::compress(b"plain", 1);
        c.captured_response_encoding = Some("gzip".into());
        assert_eq!(
            l.entry(&Req::get("/").info(), &c).unwrap()["response"]["body"],
            "plain"
        );
    }

    #[test]
    fn log_format_picks_variables_literals_and_nested_objects() {
        let l = Logger::from_conf(
            "t",
            &json!({"log_format": {"host": "$host", "st": "$status", "lit": "x", "n": 5,
                "nested": {"m": "$request_method"}, "miss": "$nope", "rb": "$request_body",
                "deep": {"a": {"b": {"c": {"d": {"e": "$host"}}}}}}}),
        )
        .unwrap();
        let mut c = ctx();
        let req = Req::get("/a");
        l.access(&req.info(), &mut c);
        assert_eq!(
            c.capture_request_body, MAX_BODY,
            "$request_body needs the body"
        );
        c.captured_request_body = b"xx".to_vec();
        let e = l.entry(&req.info(), &c).unwrap();
        assert_eq!(
            e,
            json!({"host": "api.example.com", "st": 200, "lit": "x", "n": 5,
                "nested": {"m": "GET"}, "rb": "xx", "route_id": "r1",
                "deep": {"a": {"b": {"c": {"d": {}}}}}})
        );
    }

    #[test]
    fn log_format_extra_adds_to_the_full_log_without_replacing() {
        let l = Logger::from_conf(
            "t",
            &json!({"log_format_extra": {"route_id": "$host", "tenant": "$http_x_tenant"}}),
        )
        .unwrap();
        let req = Req::get("/a").header("x-tenant", "acme");
        let e = l.entry(&req.info(), &ctx()).unwrap();
        assert_eq!(e["tenant"], "acme");
        assert_eq!(e["route_id"], "r1");
    }

    #[test]
    fn match_leaves_requests_out() {
        let l = Logger::from_conf("t", &json!({"match": [[["status", ">=", 500]]]})).unwrap();
        assert!(l.entry(&Req::get("/").info(), &ctx()).is_none());
        let mut c = ctx();
        c.served.as_mut().unwrap().status = 502;
        assert!(l.entry(&Req::get("/").info(), &c).is_some());
    }

    #[test]
    fn requests_without_a_route_are_no_matched() {
        let l = Logger::from_conf("t", &json!({"log_format": {"u": "$uri"}})).unwrap();
        let mut req = Req::get("/x");
        req.route_id = String::new();
        let e = l.entry(&req.info(), &ctx()).unwrap();
        assert_eq!(e, json!({"u": "/x", "route_id": "no-matched"}));
    }

    /// A request whose `apikey` argument and `x-api-key` header an auth
    /// plugin hid from the upstream.
    fn hidden(line: &str) -> PluginCtx {
        let mut c = ctx();
        c.remove_query_args.push("apikey".to_string());
        c.remove_headers.push("X-Api-Key".to_string());
        c.served.as_mut().unwrap().request_line = line.to_string();
        c
    }

    #[test]
    fn hidden_query_arguments_stay_out_of_the_full_log() {
        let l = Logger::from_conf("t", &json!({})).unwrap();
        let req = Req::get("/items?color=blue&apikey=fixture-only&size=2");
        let c = hidden("GET /items?color=blue&apikey=fixture-only&size=2 HTTP/1.1");
        let e = l.entry(&req.info(), &c).unwrap();
        assert!(!e.to_string().contains("fixture-only"), "{e}");
        assert_eq!(e["request"]["uri"], "/items?color=blue&size=2");
        assert_eq!(
            e["request"]["url"],
            "http://api.example.com:9080/items?color=blue&size=2"
        );
        assert_eq!(
            e["request"]["querystring"],
            json!({"color": "blue", "size": "2"})
        );
    }

    #[test]
    fn a_query_left_with_nothing_logs_the_bare_path() {
        let l = Logger::from_conf("t", &json!({})).unwrap();
        let req = Req::get("/items?apikey=fixture-only");
        let c = hidden("GET /items?apikey=fixture-only HTTP/1.1");
        let e = l.entry(&req.info(), &c).unwrap();
        assert_eq!(e["request"]["uri"], "/items");
        assert_eq!(e["request"]["querystring"], json!({}));
    }

    #[test]
    fn log_format_variables_see_the_request_as_sent_upstream() {
        let l = Logger::from_conf(
            "t",
            &json!({"log_format": {"ru": "$request_uri", "args": "$args", "qs": "$query_string",
                "key": "$arg_apikey", "key_upper": "$arg_APIKEY", "color": "$arg_color",
                "line": "$request", "hdr": "$http_x_api_key", "tenant": "$http_x_tenant"}}),
        )
        .unwrap();
        let req = Req::get("/items?color=blue&apikey=fixture-only")
            .header("x-api-key", "fixture-header")
            .header("x-tenant", "acme");
        let c = hidden("GET /items?color=blue&apikey=fixture-only HTTP/1.1");
        let e = l.entry(&req.info(), &c).unwrap();
        assert!(!e.to_string().contains("fixture-"), "{e}");
        assert_eq!(e["ru"], "/items?color=blue");
        assert_eq!(e["args"], "color=blue");
        assert_eq!(e["qs"], "color=blue");
        assert_eq!(e["color"], "blue");
        assert_eq!(e["line"], "GET /items?color=blue HTTP/1.1");
        assert_eq!(e["tenant"], "acme");
    }

    #[test]
    fn the_original_request_hides_credentials_and_follows_match() {
        let l = Logger::from_conf("t", &json!({"match": [[["status", ">=", 500]]]})).unwrap();
        let req =
            Req::get("/items?color=blue&apikey=fixture-only").header("x-api-key", "fixture-header");
        let mut c = hidden("GET /items?color=blue&apikey=fixture-only HTTP/1.1");
        assert!(l.original(&req.info(), &c).is_none(), "match leaves it out");
        c.served.as_mut().unwrap().status = 502;
        let o = l.original(&req.info(), &c).unwrap();
        assert!(o.starts_with("GET /items?color=blue HTTP/1.1\r\n"), "{o}");
        assert!(!o.contains("fixture-"), "{o}");
    }

    #[test]
    fn privacy_jwt_cookie_keeps_the_other_cookies_in_log_variables() {
        use crate::plugins::{auth::jwt_auth::JwtAuth, Consumers, Plugin};
        let req = Req::get("/").header("cookie", "theme=dark; session=fixture-cookie; lang=pt");
        let info = req.info();
        let mut ctx = ctx();
        let p = JwtAuth::from_conf(&json!({"cookie":"session","hide_credentials":true})).unwrap();
        p.access(&info, &mut ctx, &Consumers::default());
        let log = Logger::from_conf(
            "t",
            &json!({"log_format":{
            "all":"$http_cookie","one":"$cookie_session","other":"$cookie_theme"}}),
        )
        .unwrap();
        let entry = log.entry(&info, &ctx).unwrap();
        assert_eq!(entry["other"], "dark");
        assert_eq!(entry["all"], "theme=dark; lang=pt");
        assert!(entry.get("one").is_none());
    }

    #[test]
    fn privacy_unhidden_fields_keep_their_values() {
        let req = Req::get("/?apikey=visible").header("cookie", "session=visible");
        let log = Logger::from_conf(
            "t",
            &json!({"log_format":{
            "all":"$http_cookie","one":"$cookie_session","q":"$arg_apikey"}}),
        )
        .unwrap();
        let e = log.entry(&req.info(), &ctx()).unwrap();
        assert_eq!(e["q"], "visible");
        assert_eq!(e["one"], "visible");
        assert_eq!(e["all"], "session=visible");
    }

    #[test]
    fn bad_configurations_are_refused() {
        for conf in [
            json!({"log_format": "x"}),
            json!({"include_req_body": "yes"}),
            json!({"include_req_body_expr": []}),
            json!({"include_req_body_expr": [["a", "bogus-op", 1]]}),
            json!({"max_req_body_bytes": 0}),
            json!({"match": "x"}),
        ] {
            assert!(Logger::from_conf("t", &conf).is_err(), "{conf}");
        }
    }
}
