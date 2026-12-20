//! Loggers: what a request did, sent out in batches (APISIX's log-util and
//! batch processor), and the variables of the log phase.

pub mod batch;
pub mod file_logger;
pub mod http_logger;
pub mod logger;
pub mod tcp_logger;
pub mod udp_logger;

use crate::plugins::{Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader};
use http::HeaderMap;
use serde_json::Value;
use std::borrow::Cow;

/// A logger that sends its entries in batches: http-, tcp- and udp-logger.
#[derive(Debug)]
pub struct BatchedLogger {
    name: &'static str,
    priority: i32,
    logger: logger::Logger,
    batcher: batch::Batcher,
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
        if let Some(entry) = self.logger.entry(req, ctx) {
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

/// A variable of the log phase, typed as APISIX logs it: `status`,
/// `request_time`, `bytes_sent`, `request_length` and the upstream times
/// are numbers, everything else a string. None: the variable has no value.
pub fn var(name: &str, req: &RequestInfo, ctx: &PluginCtx) -> Option<Value> {
    let Some(s) = ctx.served.as_deref() else {
        return crate::vars::get(name, req, ctx).map(|v| Value::from(v.into_owned()));
    };
    let text = |v: String| Some(Value::from(v));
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
        "request" => text(s.request_line.clone()),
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
}
