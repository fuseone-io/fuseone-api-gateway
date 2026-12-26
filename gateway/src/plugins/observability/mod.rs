// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Loggers: what a request did, sent out in batches (APISIX's log-util and
//! batch processor), and the variables of the log phase.

pub mod batch;
pub mod clickhouse_logger;
pub mod elasticsearch_logger;
pub mod file_logger;
pub mod fuseone_timing;
pub mod http_logger;
pub mod kafka_logger;
pub mod logger;
pub mod opentelemetry;
pub mod otlp;
pub mod rocketmq_logger;
pub mod skywalking_logger;
pub mod sls_logger;
pub mod syslog;
pub mod tcp_logger;
pub mod udp_logger;

use crate::plugins::{Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader};
use http::HeaderMap;
use serde_json::Value;
use std::borrow::Cow;

/// Turns an entry into what the batcher holds (elasticsearch-logger adds
/// the index each entry goes to).
pub type Envelope = Box<dyn Fn(Value, &RequestInfo, &PluginCtx) -> Value + Send + Sync>;

/// A logger that sends its entries in batches: http-, tcp-, udp-,
/// elasticsearch- and clickhouse-logger.
pub struct BatchedLogger {
    name: &'static str,
    priority: i32,
    logger: logger::Logger,
    batcher: batch::Batcher,
    /// Log the request as it came instead of the entry (kafka-logger's
    /// `meta_format: origin`).
    original: bool,
    envelope: Option<Envelope>,
}

impl std::fmt::Debug for BatchedLogger {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("BatchedLogger")
            .field("name", &self.name)
            .field("batcher", &self.batcher)
            .finish()
    }
}

impl Plugin for BatchedLogger {
    fn name(&self) -> &'static str {
        self.name
    }
    fn priority(&self) -> i32 {
        self.priority
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        self.logger.access(req, ctx);
        Outcome::Continue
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
        self.logger.header_filter(req, resp, ctx);
        None
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if self.original {
            if let Some(o) = self.logger.original(req, ctx) {
                self.batcher.push(Value::from(o));
            }
            return;
        }
        if let Some(entry) = self.logger.entry(req, ctx) {
            let entry = match &self.envelope {
                Some(wrap) => wrap(entry, req, ctx),
                None => entry,
            };
            self.batcher.push(entry);
        }
    }
}

/// A batch as one JSON object (single-entry batches) or a JSON array.
pub fn object_or_array(entries: &[Value], batch_max_size: usize) -> String {
    if batch_max_size == 1 {
        entries.first().map(Value::to_string).unwrap_or_default()
    } else {
        Value::from(entries.to_vec()).to_string()
    }
}

/// What the proxy knows of a request once it is served, for the loggers.
#[derive(Debug, Clone, Default)]
pub struct Served {
    pub status: u16,
    /// Response headers as sent to the client.
    pub response_headers: HeaderMap,
    /// Request headers as sent upstream (the client's, with the plugins'
    /// changes), without the proxy's X-Forwarded-For and X-Real-IP.
    pub request_headers: HeaderMap,
    /// Bytes sent to the client, headers included, and of the body alone.
    pub bytes_sent: u64,
    pub body_bytes_sent: u64,
    /// Bytes of the request: line, headers and body.
    pub request_length: u64,
    /// `ip:port` of the upstream node that served the request.
    pub upstream_addr: Option<String>,
    /// Seconds to connect to the upstream, to its response headers, and to
    /// the end of its response.
    pub upstream_connect_time: Option<f64>,
    pub upstream_header_time: Option<f64>,
    pub upstream_response_time: Option<f64>,
    /// Unix time the request started, in seconds.
    pub start: f64,
    /// Seconds from the start of the request to the end of the response.
    pub request_time: f64,
    /// "GET /path?query HTTP/1.1".
    pub request_line: String,
    pub protocol: String,
    pub server_addr: String,
    pub server_port: u16,
    pub remote_port: Option<u16>,
    /// Set for a stream connection or UDP session: its variables are
    /// nginx's stream module's, all text.
    pub stream: Option<StreamServed>,
}

/// What a stream connection or UDP session moved (`start` and
/// `request_time` of [`Served`] are its start and `session_time`,
/// `bytes_sent` the bytes sent to the client).
#[derive(Debug, Clone, Default)]
pub struct StreamServed {
    /// "TCP" or "UDP".
    pub protocol: &'static str,
    pub bytes_received: u64,
    pub upstream_bytes_sent: u64,
    pub upstream_bytes_received: u64,
}

/// A variable of a stream session, as nginx's stream module and APISIX's
/// stream context give it: text, `None` for the HTTP ones.
fn stream_var(
    name: &str,
    req: &RequestInfo,
    ctx: &PluginCtx,
    s: &Served,
    st: &StreamServed,
) -> Option<Value> {
    let text = |v: String| Some(Value::from(v));
    let upstream = s.upstream_addr.is_some();
    match name {
        // nginx pads it: a refused session's 1 is "001"
        "status" => text(format!("{:03}", s.status)),
        "bytes_sent" => text(s.bytes_sent.to_string()),
        "bytes_received" => text(st.bytes_received.to_string()),
        "session_time" => text(format!("{:.3}", s.request_time)),
        "protocol" => text(st.protocol.to_string()),
        "upstream_addr" => s.upstream_addr.clone().map(Value::from),
        "upstream_bytes_sent" if upstream => text(st.upstream_bytes_sent.to_string()),
        "upstream_bytes_received" if upstream => text(st.upstream_bytes_received.to_string()),
        "upstream_connect_time" => s
            .upstream_connect_time
            .map(|t| Value::from(format!("{t:.3}"))),
        "msec" => text(format!("{:.3}", s.start + s.request_time)),
        "time_iso8601" => text(time_iso8601(s.start + s.request_time)),
        "time_local" => text(time_local(s.start + s.request_time)),
        "server_addr" => text(s.server_addr.clone()),
        "server_port" => text(s.server_port.to_string()),
        "remote_port" => s.remote_port.map(|p| Value::from(p.to_string())),
        "hostname" => text(hostname().to_string()),
        "pid" => text(std::process::id().to_string()),
        "remote_addr" | "binary_remote_addr" | "route_id" | "route_name" | "service_id"
        | "service_name" | "mqtt_client_id" | "ssl_server_name" => {
            crate::vars::get(name, req, ctx).map(|v| Value::from(v.into_owned()))
        }
        _ => None,
    }
}

/// A JSON number, integral when it has no fraction (as cjson prints it).
pub fn number(n: f64) -> Value {
    if n.fract() == 0.0 && n.abs() < 1e15 {
        Value::from(n as i64)
    } else {
        Value::from(n)
    }
}

/// Seconds with millisecond precision, as nginx reports times.
fn millis(secs: f64) -> f64 {
    (secs * 1000.0).round() / 1000.0
}

/// Year, month, day, hour, minute, second of a Unix time (UTC).
pub fn civil(secs: i64) -> (i64, i64, i64, i64, i64, i64) {
    let days = secs.div_euclid(86400);
    let rem = secs.rem_euclid(86400);
    // civil-from-days (Howard Hinnant)
    let z = days + 719468;
    let era = z.div_euclid(146097);
    let doe = z - era * 146097;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = yoe + era * 400 + i64::from(month <= 2);
    (year, month, day, rem / 3600, rem % 3600 / 60, rem % 60)
}

/// nginx's `$time_iso8601` (UTC).
pub fn time_iso8601(secs: f64) -> String {
    let (y, mo, d, h, mi, s) = civil(secs.floor() as i64);
    format!("{y:04}-{mo:02}-{d:02}T{h:02}:{mi:02}:{s:02}+00:00")
}

/// C's strftime for the usual conversions (UTC), as Lua's os.date formats
/// Elasticsearch index names. Unknown conversions are kept as written.
pub fn strftime(fmt: &str, secs: i64) -> String {
    const DAYS: [&str; 7] = [
        "Thursday",
        "Friday",
        "Saturday",
        "Sunday",
        "Monday",
        "Tuesday",
        "Wednesday",
    ];
    const MONTHS: [&str; 12] = [
        "January",
        "February",
        "March",
        "April",
        "May",
        "June",
        "July",
        "August",
        "September",
        "October",
        "November",
        "December",
    ];
    let (y, mo, d, h, mi, s) = civil(secs);
    let weekday = DAYS[secs.div_euclid(86400).rem_euclid(7) as usize];
    let month = MONTHS[(mo - 1) as usize];
    let yday = {
        let jan1 = secs.div_euclid(86400)
            - (0..mo - 1).map(|m| month_days(y, m + 1)).sum::<i64>()
            - (d - 1);
        secs.div_euclid(86400) - jan1 + 1
    };
    let mut out = String::new();
    let mut chars = fmt.chars();
    while let Some(c) = chars.next() {
        if c != '%' {
            out.push(c);
            continue;
        }
        match chars.next() {
            Some('Y') => out.push_str(&format!("{y:04}")),
            Some('y') => out.push_str(&format!("{:02}", y % 100)),
            Some('m') => out.push_str(&format!("{mo:02}")),
            Some('d') => out.push_str(&format!("{d:02}")),
            Some('e') => out.push_str(&format!("{d:2}")),
            Some('H') => out.push_str(&format!("{h:02}")),
            Some('M') => out.push_str(&format!("{mi:02}")),
            Some('S') => out.push_str(&format!("{s:02}")),
            Some('j') => out.push_str(&format!("{yday:03}")),
            Some('F') => out.push_str(&format!("{y:04}-{mo:02}-{d:02}")),
            Some('T') => out.push_str(&format!("{h:02}:{mi:02}:{s:02}")),
            Some('D') => out.push_str(&format!("{mo:02}/{d:02}/{:02}", y % 100)),
            Some('b') | Some('h') => out.push_str(&month[..3]),
            Some('B') => out.push_str(month),
            Some('a') => out.push_str(&weekday[..3]),
            Some('A') => out.push_str(weekday),
            Some('s') => out.push_str(&secs.to_string()),
            Some('%') => out.push('%'),
            Some(other) => {
                out.push('%');
                out.push(other);
            }
            None => out.push('%'),
        }
    }
    out
}

fn month_days(y: i64, m: i64) -> i64 {
    match m {
        2 if (y % 4 == 0 && y % 100 != 0) || y % 400 == 0 => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    }
}

/// nginx's `$time_local` (UTC).
pub fn time_local(secs: f64) -> String {
    const MONTHS: [&str; 12] = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ];
    let (y, mo, d, h, mi, s) = civil(secs.floor() as i64);
    format!(
        "{d:02}/{}/{y:04}:{h:02}:{mi:02}:{s:02} +0000",
        MONTHS[(mo - 1) as usize]
    )
}

pub fn hostname() -> &'static str {
    static NAME: std::sync::LazyLock<String> = std::sync::LazyLock::new(|| {
        std::fs::read_to_string("/proc/sys/kernel/hostname")
            .map(|s| s.trim().to_string())
            .or_else(|_| std::env::var("HOSTNAME"))
            .unwrap_or_else(|_| "localhost".into())
    });
    &NAME
}

/// A header's value as nginx shows it in a variable: the first one.
fn header(map: &HeaderMap, name: &str) -> Option<String> {
    map.get(name.replace('_', "-"))
        .and_then(|v| v.to_str().ok())
        .map(str::to_string)
}

pub(crate) fn hidden_header(ctx: &PluginCtx, name: &str) -> bool {
    (ctx.redact_authorization && name.eq_ignore_ascii_case("authorization"))
        || ctx
            .remove_headers
            .iter()
            .any(|h| h.eq_ignore_ascii_case(name))
}

/// Filter only the input of the log sink. Never copy arbitrary upstream
/// replacements into variables that used to describe the client request.
pub(crate) fn logged_headers<'a>(headers: &'a HeaderMap, ctx: &PluginCtx) -> Cow<'a, HeaderMap> {
    let mut out = Cow::Borrowed(headers);
    if ctx.redact_authorization && headers.contains_key("authorization") {
        out.to_mut().remove("authorization");
    }
    for name in &ctx.remove_headers {
        if headers.contains_key(name.as_str()) {
            out.to_mut().remove(name.as_str());
        }
    }
    if !ctx.redact_cookies.is_empty() && out.contains_key("cookie") {
        let clean = out.to_mut();
        clean.remove("cookie");
        for value in headers.get_all("cookie") {
            let Ok(value) = value.to_str() else { continue };
            let kept = value
                .split(';')
                .map(str::trim)
                .filter(|pair| {
                    let name = pair.split_once('=').map_or(*pair, |(key, _)| key.trim());
                    !pair.is_empty() && !ctx.redact_cookies.iter().any(|k| k == name)
                })
                .collect::<Vec<_>>()
                .join("; ");
            if !kept.is_empty() {
                if let Ok(v) = http::HeaderValue::from_str(&kept) {
                    clean.append("cookie", v);
                }
            }
        }
    }
    out
}

/// A variable of the log phase, typed as APISIX logs it: `status`,
/// `request_time`, `bytes_sent`, `request_length` and the upstream times
/// are numbers, everything else a string. None: the variable has no value.
pub fn var(name: &str, req: &RequestInfo, ctx: &PluginCtx) -> Option<Value> {
    if let Some(s) = ctx.served.as_deref() {
        if let Some(st) = &s.stream {
            return stream_var(name, req, ctx, s, st);
        }
    }
    let text = |v: String| Some(Value::from(v));
    if let Some(h) = name.strip_prefix("http_") {
        if hidden_header(ctx, &h.replace('_', "-")) {
            return None;
        }
    }
    if name.starts_with("cookie_") || name.eq_ignore_ascii_case("http_cookie") {
        let headers = logged_headers(req.headers, ctx);
        let filtered = RequestInfo {
            headers: &headers,
            ..*req
        };
        return crate::vars::get(name, &filtered, ctx).map(|v| Value::from(v.into_owned()));
    }
    if let Some(a) = name.strip_prefix("arg_") {
        return crate::vars::arg(logged_query(req, ctx)?.as_ref(), a)
            .map(|v| Value::from(v.to_string()));
    }
    match name {
        "host" if hidden_header(ctx, "host") => return None,
        "request_uri" => return text(logged_uri(req, ctx).into_owned()),
        "args" | "query_string" => {
            return logged_query(req, ctx).map(|q| Value::from(q.into_owned()))
        }
        "is_args" => {
            return Some(Value::from(if logged_query(req, ctx).is_some() {
                "?"
            } else {
                ""
            }))
        }
        _ => {}
    }
    let Some(s) = ctx.served.as_deref() else {
        return crate::vars::get(name, req, ctx).map(|v| Value::from(v.into_owned()));
    };
    if let Some(h) = name.strip_prefix("sent_http_") {
        return header(&s.response_headers, h).map(Value::from);
    }
    if let Some(h) = name.strip_prefix("upstream_http_") {
        return ctx
            .upstream_status
            .and_then(|_| header(&s.response_headers, h))
            .map(Value::from);
    }
    match name {
        "status" => Some(Value::from(s.status)),
        "request_time" => Some(number(millis(s.request_time))),
        "bytes_sent" => Some(Value::from(s.bytes_sent)),
        "request_length" => Some(Value::from(s.request_length)),
        "upstream_connect_time" => s.upstream_connect_time.map(|t| number(millis(t))),
        "upstream_header_time" => s.upstream_header_time.map(|t| number(millis(t))),
        "upstream_response_time" => s.upstream_response_time.map(|t| number(millis(t))),
        "upstream_status" => ctx.upstream_status.map(|c| Value::from(c.to_string())),
        "upstream_addr" => s.upstream_addr.clone().map(Value::from),
        "body_bytes_sent" => text(s.body_bytes_sent.to_string()),
        "msec" => text(format!("{:.3}", s.start + s.request_time)),
        "time_iso8601" => text(time_iso8601(s.start + s.request_time)),
        "time_local" => text(time_local(s.start + s.request_time)),
        "request" => text(logged_request_line(&s.request_line, ctx)),
        "server_protocol" => text(s.protocol.clone()),
        "server_addr" => text(s.server_addr.clone()),
        "server_port" => text(s.server_port.to_string()),
        "remote_port" => s.remote_port.map(|p| Value::from(p.to_string())),
        "hostname" => text(hostname().to_string()),
        "pid" => text(std::process::id().to_string()),
        "https" => text(if req.https { "on" } else { "" }.to_string()),
        _ => crate::vars::get(name, req, ctx).map(|v| Value::from(Cow::into_owned(v))),
    }
}

/// The request's path and query as logged: without the query arguments an
/// auth plugin hid from the upstream (`hide_credentials`).
pub(crate) fn logged_uri<'a>(req: &'a RequestInfo, ctx: &PluginCtx) -> Cow<'a, str> {
    match req.query {
        None => Cow::Borrowed(req.path),
        Some(q) if ctx.remove_query_args.is_empty() => Cow::Owned(format!("{}?{q}", req.path)),
        Some(q) => Cow::Owned(crate::proxy::without_query_args(
            &format!("{}?{q}", req.path),
            &ctx.remove_query_args,
        )),
    }
}

/// The query as logged (see [`logged_uri`]); None when nothing is left.
pub(crate) fn logged_query<'a>(req: &'a RequestInfo, ctx: &PluginCtx) -> Option<Cow<'a, str>> {
    let q = req.query?;
    if ctx.remove_query_args.is_empty() {
        return Some(Cow::Borrowed(q));
    }
    match logged_uri(req, ctx) {
        Cow::Owned(u) => u.split_once('?').map(|(_, q)| Cow::Owned(q.to_string())),
        Cow::Borrowed(_) => None,
    }
}

/// "GET /path?query HTTP/1.1" without the hidden query arguments.
pub(crate) fn logged_request_line(line: &str, ctx: &PluginCtx) -> String {
    if ctx.remove_query_args.is_empty() {
        return line.to_string();
    }
    let mut parts = line.splitn(3, ' ');
    match (parts.next(), parts.next(), parts.next()) {
        (Some(method), Some(uri), rest) => {
            let uri = crate::proxy::without_query_args(uri, &ctx.remove_query_args);
            match rest {
                Some(version) => format!("{method} {uri} {version}"),
                None => format!("{method} {uri}"),
            }
        }
        _ => line.to_string(),
    }
}

/// [`var`] as text, for `vars` expressions.
pub fn var_text(name: &str, req: &RequestInfo, ctx: &PluginCtx) -> Option<String> {
    var(name, req, ctx).map(|v| match v {
        Value::String(s) => s,
        other => other.to_string(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;

    #[test]
    fn nginx_time_formats() {
        // 2026-12-20 19:55:15.932 UTC
        let t = 1797796515.932;
        assert_eq!(time_iso8601(t), "2026-12-20T19:55:15+00:00");
        assert_eq!(time_local(t), "20/Dec/2026:19:55:15 +0000");
        assert_eq!(civil(0), (1970, 1, 1, 0, 0, 0));
        assert_eq!(
            strftime(
                "%Y.%m.%d %H:%M:%S %y %j %b %B %a %A %F %T %% %Q",
                1797796515
            ),
            "2026.12.20 19:55:15 26 354 Dec December Sun Sunday 2026-12-20 19:55:15 % %Q"
        );
        assert_eq!(strftime("%j", 1772323200), "060"); // 2026-03-01
    }

    #[test]
    fn log_variables_are_typed_like_apisix() {
        let req = Req::get("/a?q=1");
        let mut resp = HeaderMap::new();
        resp.insert("content-length", "11".parse().unwrap());
        let ctx = PluginCtx {
            upstream_status: Some(200),
            served: Some(Box::new(Served {
                status: 200,
                response_headers: resp,
                bytes_sent: 166,
                body_bytes_sent: 11,
                request_length: 184,
                upstream_addr: Some("10.0.0.2:80".into()),
                upstream_response_time: Some(0.0012),
                upstream_connect_time: Some(0.0),
                start: 1797796515.0,
                request_time: 0.0014,
                server_port: 9080,
                ..Default::default()
            })),
            ..Default::default()
        };
        let v = |n: &str| var(n, &req.info(), &ctx);
        assert_eq!(v("status"), Some(Value::from(200)));
        assert_eq!(v("request_time").unwrap().to_string(), "0.001");
        assert_eq!(v("upstream_response_time").unwrap().to_string(), "0.001");
        assert_eq!(v("upstream_connect_time").unwrap().to_string(), "0");
        assert_eq!(v("bytes_sent"), Some(Value::from(166)));
        assert_eq!(v("request_length"), Some(Value::from(184)));
        assert_eq!(v("body_bytes_sent"), Some(Value::from("11")));
        assert_eq!(v("upstream_status"), Some(Value::from("200")));
        assert_eq!(v("msec"), Some(Value::from("1797796515.001")));
        assert_eq!(v("server_port"), Some(Value::from("9080")));
        assert_eq!(v("sent_http_content_length"), Some(Value::from("11")));
        assert_eq!(v("upstream_http_content_length"), Some(Value::from("11")));
        assert_eq!(v("arg_q"), Some(Value::from("1")));
        assert_eq!(v("nope"), None);
        assert_eq!(
            var_text("status", &req.info(), &ctx).as_deref(),
            Some("200")
        );
    }

    #[test]
    fn stream_variables_are_text_as_nginx_gives_them() {
        let mut req = Req::get("/");
        req.host = String::new();
        req.route_id = "st1".into();
        let served = |upstream: bool| Served {
            status: 200,
            bytes_sent: 11,
            upstream_addr: upstream.then(|| "10.0.0.2:9000".into()),
            upstream_connect_time: upstream.then_some(0.0012),
            start: 1797796515.0,
            request_time: 0.3031,
            server_addr: "10.0.0.1".into(),
            server_port: 9116,
            remote_port: Some(49798),
            stream: Some(StreamServed {
                protocol: "TCP",
                bytes_received: 6,
                upstream_bytes_sent: 6,
                upstream_bytes_received: 11,
            }),
            ..Default::default()
        };
        let ctx = PluginCtx {
            served: Some(Box::new(served(true))),
            ..Default::default()
        };
        let v = |n: &str| var(n, &req.info(), &ctx);
        assert_eq!(v("status"), Some(Value::from("200")));
        assert_eq!(v("bytes_sent"), Some(Value::from("11")));
        assert_eq!(v("bytes_received"), Some(Value::from("6")));
        assert_eq!(v("session_time"), Some(Value::from("0.303")));
        assert_eq!(v("protocol"), Some(Value::from("TCP")));
        assert_eq!(v("upstream_addr"), Some(Value::from("10.0.0.2:9000")));
        assert_eq!(v("upstream_bytes_received"), Some(Value::from("11")));
        assert_eq!(v("upstream_connect_time"), Some(Value::from("0.001")));
        assert_eq!(v("msec"), Some(Value::from("1797796515.303")));
        assert_eq!(v("server_port"), Some(Value::from("9116")));
        assert_eq!(v("remote_port"), Some(Value::from("49798")));
        assert_eq!(v("route_id"), Some(Value::from("st1")));
        assert_eq!(v("remote_addr"), Some(Value::from("10.0.0.1")));
        // HTTP's variables are not there
        for n in ["host", "request_time", "uri", "http_user_agent", "nope"] {
            assert_eq!(v(n), None, "{n}");
        }
        // nor the upstream's, without one
        let ctx = PluginCtx {
            served: Some(Box::new(served(false))),
            ..Default::default()
        };
        assert_eq!(var("upstream_bytes_sent", &req.info(), &ctx), None);
        assert_eq!(var("upstream_connect_time", &req.info(), &ctx), None);
        let mut refused = served(false);
        refused.status = 1;
        let ctx = PluginCtx {
            served: Some(Box::new(refused)),
            ..Default::default()
        };
        assert_eq!(var("status", &req.info(), &ctx), Some(Value::from("001")));
    }
}
