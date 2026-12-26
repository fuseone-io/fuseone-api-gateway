// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `opentelemetry`, as FuseOne's patched APISIX plugin (`custom-plugins/`):
//! a server span per request, W3C trace context read from and passed to
//! the upstream (`traceparent`, `tracestate`), sent to the collector of the
//! plugin's metadata over OTLP/HTTP, with the `fuseone.*` times of
//! fuseone-timing.
//!
//! As APISIX: nothing is traced without the plugin's metadata; the sampler
//! is always_off unless configured; `trace_id_source: x-request-id` takes
//! a valid 32-hex X-Request-Id as the trace id; `set_ngx_var` fills the
//! `opentelemetry_*` variables for the loggers. The resource and scope name
//! fuseone-gw (APISIX: opentelemetry-lua), and spans leave in batches as
//! the loggers' do (after `inactive_timeout` without spans, or
//! `batch_timeout`). APISIX's internal spans (its `tracing` option) are not
//! made.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::otlp::{self, Attr, AttrValue};
use crate::plugins::{
    invalid, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo,
};
use log::{error, warn};
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::sync::{Arc, LazyLock, Mutex};
use std::time::Duration;

const NAME: &str = "opentelemetry";
const SCOPE: (&str, &str) = ("fuseone-gw", env!("CARGO_PKG_VERSION"));
/// Tracers kept, as APISIX's LRU (128).
const CACHE_SIZE: usize = 128;

static BACKLOG: Backlog = Backlog::new();
/// Tracers by metadata and sampler.
static TRACERS: LazyLock<Mutex<HashMap<String, Arc<Tracer>>>> = LazyLock::new(Default::default);
/// Span batchers by metadata: one per collector set-up.
static EXPORTERS: LazyLock<Mutex<HashMap<String, Arc<Batcher>>>> = LazyLock::new(Default::default);

/// A request's span, from the rewrite phase to the log phase.
#[derive(Debug)]
pub struct ActiveSpan {
    pub trace_id: String,
    pub span_id: String,
    pub flags: u8,
    /// The `opentelemetry_*` variables are set.
    pub set_ngx_var: bool,
    tracer: Arc<Tracer>,
    parent_span_id: String,
    trace_state: String,
    recording: bool,
    name: String,
    start_ns: u64,
    attributes: Vec<Attr>,
}

impl ActiveSpan {
    /// `traceparent` for this span.
    pub fn traceparent(&self) -> String {
        format!("00-{}-{}-{:02x}", self.trace_id, self.span_id, self.flags)
    }
}

#[derive(Debug)]
struct Tracer {
    sampler: Sampler,
    exporter: Arc<Batcher>,
    trace_id_from_request: bool,
    set_ngx_var: bool,
}

fn lua_space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\u{b}' | '\u{c}' | '\r')
}

fn lower_hex(s: &str, len: usize) -> bool {
    s.len() == len
        && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
        && s.bytes().any(|b| b != b'0')
}

/// A `traceparent` header's trace id, span id and flags, when valid.
fn parse_traceparent(v: &str) -> Option<(String, String, u8)> {
    let parts: Vec<&str> = v
        .trim_matches(lua_space)
        .split('-')
        .filter(|p| !p.is_empty())
        .collect();
    if parts.len() < 4 || parts[0].len() != 2 {
        return None;
    }
    let version = u8::from_str_radix(parts[0], 16).ok()?;
    if version > 254 || (version == 0 && parts.len() != 4) {
        return None;
    }
    if !lower_hex(parts[1], 32) || !lower_hex(parts[2], 16) || parts[3].len() != 2 {
        return None;
    }
    let flags = u8::from_str_radix(parts[3], 16).ok().filter(|f| *f <= 2)?;
    Some((parts[1].to_string(), parts[2].to_string(), flags))
}

fn key_chars(s: &str) -> bool {
    s.bytes()
        .all(|b| matches!(b, b'_' | b'0'..=b'9' | b'a'..=b'z' | b'-' | b'*' | b'/'))
}

/// A tracestate member's key, as opentelemetry-lua validates it.
fn member_key(raw: &str) -> Option<&str> {
    if raw.len() > 256 {
        return None;
    }
    let key = raw.trim_start_matches(lua_space);
    let simple = |k: &str| k.starts_with(|c: char| c.is_ascii_lowercase()) && key_chars(k);
    if simple(key) {
        return Some(key);
    }
    let (tenant, system) = key.split_once('@')?;
    let ok = tenant.starts_with(|c: char| c.is_ascii_lowercase() || c.is_ascii_digit())
        && key_chars(tenant)
        && simple(system)
        && tenant.len() <= 241
        && system.len() <= 14;
    ok.then_some(key)
}

/// A tracestate member's value, without trailing whitespace.
fn member_value(raw: &str) -> Option<&str> {
    if raw.len() > 256 {
        return None;
    }
    let value = raw.trim_end_matches(lua_space);
    let allowed = |b: u8| (0x20..=0x7e).contains(&b) && b != b',' && b != b'=';
    let ok = !value.is_empty() && !value.ends_with(' ') && value.bytes().all(allowed);
    ok.then_some(value)
}

/// `tracestate` headers as opentelemetry-lua keeps them: the valid members,
/// or none at all when one is not.
fn parse_tracestate(values: &[&str]) -> String {
    let mut members = Vec::new();
    for member in values
        .iter()
        .flat_map(|v| v.split(','))
        .filter(|m| !m.is_empty())
    {
        let parsed = member.split_once('=').and_then(|(k, v)| {
            if k.is_empty() {
                return None;
            }
            Some(format!("{}={}", member_key(k)?, member_value(v)?))
        });
        match parsed {
            Some(m) if members.len() < 32 => members.push(m),
            _ => {
                warn!("failed to parse tracestate");
                return String::new();
            }
        }
    }
    members.join(",")
}

#[derive(Debug, Clone, PartialEq)]
enum Sampler {
    AlwaysOn,
    AlwaysOff,
    /// Samples trace ids whose first 4 bytes are under the bound.
    Ratio(f64),
    ParentBased(Box<Sampler>),
}

impl Sampler {
    fn ratio(fraction: f64) -> Sampler {
        if fraction >= 1.0 {
            return Sampler::AlwaysOn;
        }
        Sampler::Ratio(fraction.max(0.0) * f64::from(u32::MAX))
    }

    /// `parent_flags`: those of a valid remote parent.
    fn sample(&self, parent_flags: Option<u8>, trace_id: &str) -> bool {
        match self {
            Sampler::AlwaysOn => true,
            Sampler::AlwaysOff => false,
            Sampler::Ratio(bound) => trace_id
                .get(..8)
                .and_then(|h| u32::from_str_radix(h, 16).ok())
                .is_some_and(|n| f64::from(n) < *bound),
            Sampler::ParentBased(root) => match parent_flags {
                Some(flags) => flags & 1 == 1,
                None => root.sample(None, trace_id),
            },
        }
    }
}

#[derive(Deserialize, Serialize, Default, JsonSchema)]
struct FractionConf {
    #[serde(default)]
    fraction: f64,
}

#[derive(Deserialize, Serialize, JsonSchema)]
struct RootConf {
    #[schemars(extend("enum" = ["always_on", "always_off", "trace_id_ratio"], "default" = "always_off"))]
    name: Option<String>,
    #[serde(default)]
    options: FractionConf,
}

#[derive(Deserialize, Serialize, Default, JsonSchema)]
struct OptionsConf {
    #[serde(default)]
    fraction: f64,
    root: Option<RootConf>,
}

#[derive(Deserialize, Serialize, Default, JsonSchema)]
struct SamplerConf {
    #[schemars(extend("enum" = ["always_on", "always_off", "trace_id_ratio", "parent_base"], "default" = "always_off"))]
    name: Option<String>,
    #[serde(default)]
    options: OptionsConf,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default)]
    sampler: SamplerConf,
    #[serde(default)]
    additional_attributes: Vec<String>,
    #[serde(default)]
    additional_header_prefix_attributes: Vec<String>,
}

fn simple_sampler(name: Option<&str>, fraction: f64) -> Result<Sampler, String> {
    match name.unwrap_or("always_off") {
        "always_on" => Ok(Sampler::AlwaysOn),
        "always_off" => Ok(Sampler::AlwaysOff),
        "trace_id_ratio" => Ok(Sampler::ratio(fraction)),
        other => Err(format!("sampler {other:?} is not supported")),
    }
}

fn three() -> u64 {
    3
}

fn default_address() -> String {
    "127.0.0.1:4318".into()
}

#[derive(Deserialize)]
struct CollectorConf {
    #[serde(default = "default_address")]
    address: String,
    #[serde(default = "three")]
    request_timeout: u64,
    #[serde(default)]
    request_headers: Map<String, Value>,
}

impl Default for CollectorConf {
    fn default() -> Self {
        CollectorConf {
            address: default_address(),
            request_timeout: 3,
            request_headers: Map::new(),
        }
    }
}

#[derive(Deserialize, Default)]
struct BatchSpanConf {
    batch_timeout: Option<f64>,
    inactive_timeout: Option<f64>,
    max_export_batch_size: Option<usize>,
}

#[derive(Deserialize, Default)]
#[serde(default)]
struct Metadata {
    trace_id_source: Option<String>,
    resource: Option<Map<String, Value>>,
    collector: CollectorConf,
    batch_span_processor: BatchSpanConf,
    set_ngx_var: bool,
}

/// Sends batches of spans to the collector.
struct OtlpSink {
    uri: String,
    headers: Vec<(String, String)>,
    resource: Vec<Attr>,
    client: reqwest::Client,
}

impl Sink for OtlpSink {
    fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            let body = otlp::encode(&self.resource, SCOPE, entries);
            let mut req = self.client.post(&self.uri).body(body);
            for (k, v) in &self.headers {
                req = req.header(k.as_str(), v.as_str());
            }
            let res = req
                .send()
                .await
                .map_err(|e| format!("request failed: {e}"))?;
            if res.status() != 200 {
                return Err(format!("request failed: {}", res.status().as_u16()));
            }
            Ok(())
        })
    }
}

fn plain(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

fn exporter(key: &str, m: &Metadata) -> Result<Arc<Batcher>, String> {
    let mut exporters = EXPORTERS.lock().unwrap();
    if let Some(e) = exporters.get(key) {
        return Ok(e.clone());
    }
    let c = &m.collector;
    let uri = if c.address.starts_with("http") {
        format!("{}/v1/traces", c.address)
    } else {
        format!("http://{}/v1/traces", c.address)
    };
    let mut headers: Vec<(String, String)> = c
        .request_headers
        .iter()
        .filter(|(k, _)| !k.eq_ignore_ascii_case("content-type"))
        .map(|(k, v)| (k.clone(), plain(v)))
        .collect();
    headers.push(("Content-Type".into(), "application/x-protobuf".into()));
    let mut resource: Vec<Attr> = vec![
        (
            "telemetry.sdk.language".into(),
            AttrValue::Str("rust".into()),
        ),
        ("telemetry.sdk.name".into(), AttrValue::Str(SCOPE.0.into())),
        (
            "telemetry.sdk.version".into(),
            AttrValue::Str(SCOPE.1.into()),
        ),
        ("hostname".into(), AttrValue::Str(super::hostname().into())),
    ];
    if let Some(res) = &m.resource {
        if !res.contains_key("service.name") {
            resource.push(("service.name".into(), AttrValue::Str(SCOPE.0.into())));
        }
        for (k, v) in res {
            let value = match v {
                Value::String(s) => AttrValue::Str(s.clone()),
                Value::Number(n) => AttrValue::Double(n.as_f64().unwrap_or_default()),
                Value::Bool(b) => AttrValue::Bool(*b),
                _ => continue,
            };
            resource.push((k.clone(), value));
        }
    }
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(c.request_timeout))
        .no_proxy()
        .build()
        .map_err(|e| e.to_string())?;
    let secs = |v: Option<f64>, default: f64| {
        Duration::from_secs_f64(v.filter(|s| *s > 0.0).unwrap_or(default))
    };
    let b = &m.batch_span_processor;
    let conf = BatchConf {
        name: NAME.into(),
        // three tries, as opentelemetry-lua's exporter
        max_retry_count: 2,
        retry_delay: Duration::from_secs(1),
        buffer_duration: secs(b.batch_timeout, 5.0),
        inactive_timeout: secs(b.inactive_timeout, 2.0),
        batch_max_size: b.max_export_batch_size.filter(|n| *n > 0).unwrap_or(256),
    };
    let sink = Arc::new(OtlpSink {
        uri,
        headers,
        resource,
        client,
    });
    let batcher = Arc::new(Batcher::new(conf, sink, &BACKLOG));
    if exporters.len() >= CACHE_SIZE {
        exporters.clear();
    }
    exporters.insert(key.to_string(), batcher.clone());
    Ok(batcher)
}

fn tracer(metadata: &Value, sampler: &Sampler) -> Result<Arc<Tracer>, String> {
    let key = metadata.to_string();
    let tracer_key = format!("{key}#{sampler:?}");
    if let Some(t) = TRACERS.lock().unwrap().get(&tracer_key) {
        return Ok(t.clone());
    }
    let m: Metadata = serde_json::from_value(metadata.clone()).map_err(|e| e.to_string())?;
    let tracer = Arc::new(Tracer {
        sampler: sampler.clone(),
        exporter: exporter(&key, &m)?,
        trace_id_from_request: m.trace_id_source.as_deref() == Some("x-request-id"),
        set_ngx_var: m.set_ngx_var,
    });
    let mut tracers = TRACERS.lock().unwrap();
    if tracers.len() >= CACHE_SIZE {
        tracers.clear();
    }
    tracers.insert(tracer_key, tracer.clone());
    Ok(tracer)
}

fn random_hex(words: usize) -> String {
    (0..words)
        .map(|_| format!("{:08x}", rand::random::<u32>()))
        .collect()
}

/// The header's value when it has exactly one (several make a Lua table,
/// which opentelemetry-lua does not read).
fn single<'a>(req: &'a RequestInfo, name: &str) -> Option<&'a str> {
    let mut values = req.headers.get_all(name).iter();
    let first = values.next()?.to_str().ok()?;
    values.next().is_none().then_some(first)
}

fn now_ns() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos() as u64)
}

pub struct OpenTelemetry {
    sampler: Sampler,
    additional_attributes: Vec<String>,
    header_prefix_attributes: Vec<String>,
}

impl OpenTelemetry {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        let o = &c.sampler.options;
        let sampler = match c.sampler.name.as_deref() {
            Some("parent_base") => {
                let root = match &o.root {
                    Some(r) => simple_sampler(r.name.as_deref(), r.options.fraction),
                    None => Ok(Sampler::AlwaysOff),
                };
                Sampler::ParentBased(Box::new(root.map_err(|e| invalid(NAME, e))?))
            }
            name => simple_sampler(name, o.fraction).map_err(|e| invalid(NAME, e))?,
        };
        let lists = [
            &c.additional_attributes,
            &c.additional_header_prefix_attributes,
        ];
        if lists.iter().any(|l| l.iter().any(String::is_empty)) {
            return Err(invalid(NAME, "attribute names must not be empty"));
        }
        Ok(OpenTelemetry {
            sampler,
            additional_attributes: c.additional_attributes,
            header_prefix_attributes: c.additional_header_prefix_attributes,
        })
    }

    /// Trace and span ids of a new trace.
    fn new_ids(&self, tracer: &Tracer, req: &RequestInfo) -> (String, String) {
        if tracer.trace_id_from_request {
            if let Some(id) = single(req, "x-request-id").map(str::to_ascii_lowercase) {
                if lower_hex(&id, 32) {
                    return (id, random_hex(2));
                }
            }
        }
        (random_hex(4), random_hex(2))
    }

    /// The request headers asked for by name or prefix, but those an auth
    /// plugin hid from the upstream.
    fn header_attributes(&self, req: &RequestInfo, ctx: &PluginCtx, out: &mut Vec<Attr>) {
        if self.header_prefix_attributes.is_empty() {
            return;
        }
        let headers = super::logged_headers(req.headers, ctx);
        let joined = |name: &str| {
            let values: Vec<&str> = headers
                .get_all(name)
                .iter()
                .filter_map(|v| v.to_str().ok())
                .collect();
            (!values.is_empty()).then(|| values.join(", "))
        };
        for key in &self.header_prefix_attributes {
            match key.strip_suffix('*').filter(|_| key.len() >= 2) {
                Some(prefix) => {
                    for name in headers.keys() {
                        if name.as_str().starts_with(prefix) {
                            if let Some(v) = joined(name.as_str()) {
                                out.push((name.to_string(), AttrValue::Str(v)));
                            }
                        }
                    }
                }
                None => {
                    if let Some(v) = joined(&key.to_ascii_lowercase().replace('_', "-")) {
                        out.push((key.clone(), AttrValue::Str(v)));
                    }
                }
            }
        }
    }
}

fn text(v: Option<&str>) -> AttrValue {
    v.map_or(AttrValue::Empty, |s| AttrValue::Str(s.to_string()))
}

impl Plugin for OpenTelemetry {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        12009
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let Some(metadata) = ctx.plugin_metadata.get(NAME) else {
            warn!("plugin_metadata is required for opentelemetry plugin to working properly");
            return Outcome::Continue;
        };
        let tracer = match tracer(metadata, &self.sampler) {
            Ok(t) => t,
            Err(e) => {
                error!("failed to fetch tracer object: {e}");
                return Outcome::Continue;
            }
        };
        let parent = single(req, "traceparent").and_then(parse_traceparent);
        let (trace_id, span_id, trace_state) = match &parent {
            Some((tid, _, _)) => {
                let states: Vec<&str> = req
                    .headers
                    .get_all("tracestate")
                    .iter()
                    .filter_map(|v| v.to_str().ok())
                    .collect();
                (tid.clone(), random_hex(2), parse_tracestate(&states))
            }
            None => {
                let (tid, sid) = self.new_ids(&tracer, req);
                (tid, sid, String::new())
            }
        };
        let parent_flags = parent.as_ref().map(|p| p.2);
        let recording = tracer.sampler.sample(parent_flags, &trace_id);
        let flags = if recording {
            parent_flags.unwrap_or(0) | 1
        } else {
            0
        };
        let var = |n: &str| crate::vars::get(n, req, ctx).map(|v| v.into_owned());
        let user_agent = var("http_user_agent");
        let request_uri = var("request_uri");
        let scheme = if req.https { "https" } else { "http" };
        let mut name = req.method.to_string();
        let mut attributes: Vec<Attr> = vec![
            ("net.host.name".into(), text(Some(req.host))),
            ("http.method".into(), text(Some(req.method))),
            ("http.scheme".into(), text(Some(scheme))),
            ("http.target".into(), text(request_uri.as_deref())),
            ("http.user_agent".into(), text(user_agent.as_deref())),
            ("http.request.method".into(), text(Some(req.method))),
            ("url.scheme".into(), text(Some(scheme))),
            ("url.path".into(), text(Some(req.path))),
            ("user_agent.original".into(), text(user_agent.as_deref())),
        ];
        if let Some(meta) = ctx.route_meta.as_deref() {
            // the route's URI, not the request's: /users/:id, not /users/7
            let path = ctx.route_uri.as_deref().unwrap_or(req.path);
            attributes.push(("apisix.route_id".into(), text(Some(req.route_id))));
            attributes.push(("apisix.route_name".into(), text(meta.name.as_deref())));
            attributes.push(("http.route".into(), text(Some(path))));
            name = format!("{name} {path}");
            if let Some(sid) = req.service_id {
                attributes.push(("apisix.service_id".into(), text(Some(sid))));
                attributes.push((
                    "apisix.service_name".into(),
                    text(meta.service_name.as_deref()),
                ));
            }
        }
        let span = ActiveSpan {
            trace_id,
            span_id,
            flags,
            set_ngx_var: tracer.set_ngx_var,
            tracer,
            parent_span_id: parent.map(|p| p.1).unwrap_or_default(),
            trace_state,
            recording,
            name,
            start_ns: now_ns(),
            attributes,
        };
        ctx.set_request_header("traceparent", &[span.traceparent()]);
        // an empty tracestate is not sent (nginx drops an empty header)
        let states: Vec<String> = Some(span.trace_state.clone())
            .filter(|s| !s.is_empty())
            .into_iter()
            .collect();
        ctx.set_request_header("tracestate", &states);
        ctx.span = Some(Box::new(span));
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        let Some(span) = ctx.span.as_deref().filter(|s| s.recording) else {
            return;
        };
        let served = ctx.served.as_deref();
        let status = served.map_or(0, |s| s.status);
        let source = match served {
            Some(s) if s.upstream_header_time.is_some() => "upstream",
            Some(s) if s.upstream_addr.is_some() => "nginx",
            _ => "apisix",
        };
        let mut attributes = span.attributes.clone();
        if super::hidden_header(ctx, "user-agent") {
            attributes
                .retain(|(k, _)| !matches!(k.as_str(), "http.user_agent" | "user_agent.original"));
        }
        if super::hidden_header(ctx, "host") {
            attributes.retain(|(k, _)| k != "net.host.name");
        }
        // the span started before the auth plugins hid their credentials
        if !ctx.remove_query_args.is_empty() {
            let target = super::logged_uri(req, ctx).into_owned();
            for (k, v) in attributes.iter_mut() {
                if k == "http.target" {
                    *v = AttrValue::Str(target.clone());
                }
            }
        }
        attributes.push(("apisix.response_source".into(), text(Some(source))));
        let status_json = (status >= 500)
            .then(|| json!({"code": 2, "message": format!("{source} error: {status}")}));
        for key in ["http.status_code", "http.response.status_code"] {
            attributes.push((key.into(), AttrValue::Int(i64::from(status))));
        }
        for key in &self.additional_attributes {
            if let Some(v) = super::var_text(key, req, ctx) {
                attributes.push((key.clone(), AttrValue::Str(v)));
            }
        }
        self.header_attributes(req, ctx, &mut attributes);
        if let Some(t) = ctx.timing.as_deref().and_then(|t| t.times()) {
            let n = |v: u64| AttrValue::Str(v.to_string());
            attributes.push(("fuseone.rewrite_ms".into(), n(t.rewrite_ms)));
            attributes.push((
                "fuseone.access_plus_upstream_ms".into(),
                n(t.access_plus_upstream_ms),
            ));
            attributes.push(("fuseone.header_filter_ms".into(), n(t.header_filter_ms)));
            if let Some(json) = t.plugin_timing {
                attributes.push(("fuseone.plugin_timing".into(), AttrValue::Str(json)));
            }
        }
        let entry = json!({
            "trace_id": span.trace_id,
            "span_id": span.span_id,
            "parent_span_id": span.parent_span_id,
            "trace_state": span.trace_state,
            "name": span.name,
            "kind": 2,
            "start": span.start_ns,
            "end": now_ns(),
            "attributes": attributes.iter().map(|(k, v)| otlp::attr_json(k, v)).collect::<Vec<_>>(),
            "status": status_json,
        });
        span.tracer.exporter.push(entry);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use serde_json::json;
    use std::sync::Arc;

    #[test]
    fn traceparent_as_opentelemetry_lua_reads_it() {
        let tid = "0af7651916cd43dd8448eb211c80319c";
        let sid = "b7ad6b7169203331";
        let ok = |v: &str, flags: u8| {
            assert_eq!(
                parse_traceparent(v),
                Some((tid.to_string(), sid.to_string(), flags)),
                "{v}"
            )
        };
        ok(&format!("00-{tid}-{sid}-01"), 1);
        ok(&format!("  00-{tid}-{sid}-00 "), 0);
        ok(&format!("00-{tid}-{sid}-02"), 2);
        ok(&format!("01-{tid}-{sid}-01-extra"), 1);
        for bad in [
            format!("00-{tid}-{sid}-03"),
            format!("00-{tid}-{sid}-01-extra"),
            format!("ff-{tid}-{sid}-01"),
            format!("0-{tid}-{sid}-01"),
            format!("00-{}-{sid}-01", tid.to_uppercase()),
            format!("00-{}-{sid}-01", "0".repeat(32)),
            format!("00-{tid}-{}-01", "0".repeat(16)),
            format!("00-{tid}-{sid}-1"),
            format!("00-{tid}-{sid}"),
            String::new(),
        ] {
            assert_eq!(parse_traceparent(&bad), None, "{bad}");
        }
    }

    #[test]
    fn tracestate_as_opentelemetry_lua_keeps_it() {
        assert_eq!(parse_tracestate(&[]), "");
        assert_eq!(parse_tracestate(&["a=1, b=2 ", "t@s=x"]), "a=1,b=2,t@s=x");
        assert_eq!(parse_tracestate(&["a=1,,b=2"]), "a=1,b=2");
        // one bad member drops them all
        assert_eq!(parse_tracestate(&["a=1,B=2"]), "");
        assert_eq!(parse_tracestate(&["a=1,b"]), "");
        assert_eq!(parse_tracestate(&["a=x=y"]), "");
        let many: Vec<String> = (0..33).map(|i| format!("k{i}=v")).collect();
        assert_eq!(parse_tracestate(&[many.join(",").as_str()]), "");
    }

    #[test]
    fn samplers() {
        let low = "00000001ffffffffffffffffffffffff";
        let high = "fffffff0000000000000000000000000";
        assert!(Sampler::ratio(0.5).sample(None, low));
        assert!(!Sampler::ratio(0.5).sample(None, high));
        assert_eq!(Sampler::ratio(1.0), Sampler::AlwaysOn);
        assert!(!Sampler::ratio(-1.0).sample(None, low));
        let parent = Sampler::ParentBased(Box::new(Sampler::AlwaysOff));
        assert!(parent.sample(Some(1), high));
        assert!(!parent.sample(Some(0), high));
        assert!(!parent.sample(None, low));
        assert!(Sampler::AlwaysOn.sample(Some(0), low));
    }

    fn metadata(collector: &str) -> Arc<std::collections::HashMap<String, Value>> {
        Arc::new(
            [(
                NAME.to_string(),
                json!({"collector": {"address": collector, "request_headers": {"x-k": 7}},
                    "resource": {"service.name": "shop", "env": "test"},
                    "batch_span_processor": {"inactive_timeout": 0.05, "batch_timeout": 0.1},
                    "trace_id_source": "x-request-id", "set_ngx_var": true}),
            )]
            .into_iter()
            .collect(),
        )
    }

    fn ctx_with(meta: Arc<std::collections::HashMap<String, Value>>) -> PluginCtx {
        PluginCtx {
            plugin_metadata: meta,
            route_meta: Some(Arc::new(crate::engine::RouteMeta {
                name: Some("orders".into()),
                service_name: None,
                uris: vec!["/o/*".into()],
                ..Default::default()
            })),
            route_uri: Some("/o/*".into()),
            ..PluginCtx::default()
        }
    }

    fn header(ctx: &PluginCtx, name: &str) -> Option<String> {
        ctx.set_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.clone())
    }

    #[test]
    fn without_metadata_nothing_is_traced() {
        let p = OpenTelemetry::from_conf(&json!({"sampler": {"name": "always_on"}})).unwrap();
        let mut ctx = ctx_with(Arc::default());
        let req = Req::get("/o/1");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &Consumers::default()),
            Outcome::Continue
        );
        assert!(ctx.span.is_none());
        assert_eq!(header(&ctx, "traceparent"), None);
    }

    #[test]
    fn the_trace_context_goes_upstream() {
        let tid = "0af7651916cd43dd8448eb211c80319c";
        let p = OpenTelemetry::from_conf(&json!({"sampler": {"name": "always_off"}})).unwrap();
        let mut ctx = ctx_with(metadata("127.0.0.1:1"));
        let req = Req::get("/o/1")
            .header("traceparent", &format!("00-{tid}-b7ad6b7169203331-01"))
            .header("tracestate", "a=1");
        p.access(&req.info(), &mut ctx, &Consumers::default());
        let span = ctx.span.as_deref().unwrap();
        assert_eq!(span.trace_id, tid);
        assert_ne!(span.span_id, "b7ad6b7169203331");
        // not sampled: flags 00, still sent
        assert_eq!(header(&ctx, "traceparent"), Some(span.traceparent()));
        assert!(span.traceparent().ends_with("-00"));
        assert_eq!(header(&ctx, "tracestate").as_deref(), Some("a=1"));
        let v = |n: &str| crate::vars::get(n, &req.info(), &ctx).map(|v| v.into_owned());
        assert_eq!(v("opentelemetry_trace_id").as_deref(), Some(tid));
        assert_eq!(
            v("opentelemetry_context_traceparent"),
            Some(span.traceparent())
        );

        // X-Request-Id as the trace id, for a new trace
        let p = OpenTelemetry::from_conf(&json!({"sampler": {"name": "always_on"}})).unwrap();
        let mut ctx = ctx_with(metadata("127.0.0.1:1"));
        let req = Req::get("/o/1").header("x-request-id", &tid.to_uppercase());
        p.access(&req.info(), &mut ctx, &Consumers::default());
        assert_eq!(ctx.span.as_deref().unwrap().trace_id, tid);
        assert!(header(&ctx, "traceparent").unwrap().ends_with("-01"));
        // none to pass on: removed
        assert!(ctx.set_headers.iter().all(|(k, _)| k != "tracestate"));
        let req = Req::get("/o/1").header("x-request-id", "not-hex");
        let mut ctx = ctx_with(metadata("127.0.0.1:1"));
        p.access(&req.info(), &mut ctx, &Consumers::default());
        assert_ne!(ctx.span.as_deref().unwrap().trace_id, tid);
    }

    #[test]
    fn sampled_spans_reach_the_collector() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let p = OpenTelemetry::from_conf(&json!({"sampler": {"name": "always_on"},
            "additional_attributes": ["route_id", "nope"],
            "additional_header_prefix_attributes": ["x-t*"]}))
        .unwrap();
        let mut ctx = ctx_with(metadata(&addr));
        // a trace id of printable bytes: the test server keeps text
        let trace_id = "41424344454647484950515253545556";
        let req = Req::get("/o/1")
            .header("x-tenant", "acme")
            .header("user-agent", "ua")
            .header("x-request-id", trace_id);
        block_on(async {
            p.access(&req.info(), &mut ctx, &Consumers::default());
            assert_eq!(ctx.span.as_deref().unwrap().trace_id, trace_id);
            ctx.served = Some(Box::new(crate::plugins::observability::Served {
                status: 503,
                ..Default::default()
            }));
            p.log(&req.info(), &mut ctx);
            for _ in 0..100 {
                if !seen.lock().unwrap().is_empty() {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
            let raw = seen.lock().unwrap()[0].clone();
            let lower = raw.to_ascii_lowercase();
            assert!(lower.starts_with("post /v1/traces "), "{raw}");
            assert!(
                lower.contains("content-type: application/x-protobuf"),
                "{raw}"
            );
            assert!(lower.contains("x-k: 7"), "{raw}");
            let body = raw.as_bytes();
            let has = |needle: &[u8]| body.windows(needle.len()).any(|w| w == needle);
            assert!(has(b"ABCDEFGHIPQRSTUV"), "trace id in the body");
            for s in [
                "GET /o/*",
                "http.route",
                "/o/*",
                "apisix.route_name",
                "orders",
                "x-tenant",
                "acme",
                "service.name",
                "shop",
                "env",
                "apisix error: 503",
                "http.status_code",
            ] {
                assert!(has(s.as_bytes()), "{s} in the body");
            }
            assert!(!has(b"nope"));
        });
    }

    #[test]
    fn privacy_span_filters_cookie_variables_and_early_user_agent_attributes() {
        use crate::plugins::auth::jwt_auth::JwtAuth;
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let p = OpenTelemetry::from_conf(&json!({"sampler":{"name":"always_on"},
            "additional_attributes":["http_cookie","cookie_session","cookie_theme"],
            "additional_header_prefix_attributes":["coo*","user-agent"]}))
        .unwrap();
        let mut ctx = ctx_with(metadata(&addr));
        let req = Req::get("/")
            .header("cookie", "theme=keep-me; session=fixture-cookie")
            .header("user-agent", "fixture-agent");
        let info = req.info();
        block_on(async {
            let consumers = Consumers::default();
            p.access(&info, &mut ctx, &consumers);
            ctx.remove_headers.push("User-Agent".into());
            let auth =
                JwtAuth::from_conf(&json!({"cookie":"session","hide_credentials":true})).unwrap();
            auth.access(&info, &mut ctx, &consumers);
            ctx.served = Some(Box::new(crate::plugins::observability::Served {
                status: 401,
                ..Default::default()
            }));
            p.log(&info, &mut ctx);
            for _ in 0..100 {
                if !seen.lock().unwrap().is_empty() {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
            let raw = seen.lock().unwrap()[0].clone();
            assert!(raw.contains("keep-me"));
            assert!(!raw.contains("fixture-cookie"));
            assert!(!raw.contains("fixture-agent"));
        });
    }

    #[test]
    fn spans_leave_out_what_auth_plugins_hid() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let p = OpenTelemetry::from_conf(&json!({"sampler": {"name": "always_on"},
            "additional_header_prefix_attributes": ["x-t*"]}))
        .unwrap();
        let mut ctx = ctx_with(metadata(&addr));
        let req = Req::get("/o/1?apikey=fixture-query&x=1")
            .header("x-tenant", "acme")
            .header("x-token", "fixture-header");
        block_on(async {
            p.access(&req.info(), &mut ctx, &Consumers::default());
            // an auth plugin, after this one, hid its credentials
            ctx.remove_query_args.push("apikey".into());
            ctx.remove_headers.push("X-Token".into());
            ctx.served = Some(Box::new(crate::plugins::observability::Served {
                status: 200,
                ..Default::default()
            }));
            p.log(&req.info(), &mut ctx);
            for _ in 0..100 {
                if !seen.lock().unwrap().is_empty() {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
            let raw = seen.lock().unwrap()[0].clone();
            let body = raw.as_bytes();
            let has = |needle: &[u8]| body.windows(needle.len()).any(|w| w == needle);
            assert!(!has(b"fixture-"), "{raw}");
            assert!(has(b"/o/1?x=1"), "http.target keeps the other arguments");
            assert!(has(b"acme"), "other headers are kept");
        });
    }

    #[test]
    fn configurations_are_checked() {
        let bad = |c: Value| OpenTelemetry::from_conf(&c).is_err();
        assert!(!bad(json!({})));
        assert!(!bad(json!({"sampler": {"name": "parent_base",
            "options": {"root": {"name": "trace_id_ratio", "options": {"fraction": 0.1}}}}})));
        assert!(bad(json!({"sampler": {"name": "sometimes"}})));
        assert!(bad(json!({"sampler": {"name": "parent_base",
            "options": {"root": {"name": "parent_base"}}}})));
        assert!(bad(json!({"additional_attributes": [""]})));
    }
}
