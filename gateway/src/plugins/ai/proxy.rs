// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-proxy` and `ai-proxy-multi`: the route's upstream is an LLM
//! provider. The request is read and checked in the access phase; the
//! provider is called once every plugin has run (APISIX's `before_proxy`)
//! and its answer streamed back: whole for plain answers, event by event
//! for SSE streams, with the token usage read on the way.
//!
//! ai-proxy-multi picks one of several instances (by priority, then
//! weighted round robin or consistent hashing) and falls back to another
//! on 429, 5xx or the statuses configured, and around instances that
//! ai-rate-limiting has exhausted.
//!
//! Instances with `checks` leave the rotation while unhealthy (see
//! [`crate::health`]); the `semantic` balancer picks by the meaning of the
//! prompt (see [`super::semantic`]). Not supported yet: the `logging`
//! summaries for the loggers.

use super::convert::{self, AnthropicStream, Parsed};
use super::eventstream;
use super::guard;
use super::provider::{self, Converter, Instance, InstanceConf, Outgoing};
use super::sse::{self, Splitter, StreamState};
use super::{read_request, text_reply, AiCtx, Protocol, Request, Usage, DEFAULT_MAX_BODY};
use crate::lua::cjson_decode;
use crate::plugins::{
    invalid, BodySource, BuildError, Consumers, IoFuture, Origin, Outcome, PartFuture, Plugin,
    PluginCtx, Reply, RequestInfo, Streamed,
};
use bytes::Bytes;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

pub const NAME: &str = "ai-proxy";
pub const MULTI: &str = "ai-proxy-multi";

fn timeout_default() -> u64 {
    30_000
}
fn max_body() -> usize {
    DEFAULT_MAX_BODY
}
fn yes() -> bool {
    true
}
fn keepalive_timeout() -> u64 {
    60_000
}
fn keepalive_pool() -> usize {
    30
}

/// What both plugins configure about the call itself.
#[derive(Deserialize, JsonSchema)]
struct CallConf {
    #[serde(default = "timeout_default")]
    #[schemars(range(min = 1, max = 600000))]
    timeout: u64,
    #[serde(default = "max_body")]
    max_req_body_size: usize,
    max_stream_duration_ms: Option<u64>,
    max_response_bytes: Option<u64>,
    #[serde(default = "yes")]
    keepalive: bool,
    #[serde(default = "keepalive_timeout")]
    keepalive_timeout: u64,
    #[serde(default = "keepalive_pool")]
    keepalive_pool: usize,
    #[serde(default = "yes")]
    ssl_verify: bool,
    streaming_flush_interval_ms: Option<i64>,
}

/// How the provider is called, shared by the requests of a route.
pub struct Call {
    client: reqwest::Client,
    max_body: usize,
    max_stream: Option<Duration>,
    max_response_bytes: Option<u64>,
}

impl Call {
    fn from_conf(plugin: &str, c: &CallConf) -> Result<Call, BuildError> {
        if !(1..=600_000).contains(&c.timeout) {
            return Err(invalid(plugin, "timeout must be 1 to 600000"));
        }
        if c.max_req_body_size == 0 {
            return Err(invalid(plugin, "max_req_body_size must be >= 1"));
        }
        if c.max_stream_duration_ms == Some(0) || c.max_response_bytes == Some(0) {
            return Err(invalid(plugin, "limits must be >= 1"));
        }
        if c.keepalive_timeout < 1000 || c.keepalive_pool == 0 {
            return Err(invalid(
                plugin,
                "keepalive_timeout must be >= 1000 and keepalive_pool >= 1",
            ));
        }
        if c.streaming_flush_interval_ms.is_some_and(|f| f < 0) {
            return Err(invalid(plugin, "streaming_flush_interval_ms must be >= 0"));
        }
        let timeout = Duration::from_millis(c.timeout);
        let client = reqwest::Client::builder()
            .connect_timeout(timeout)
            .read_timeout(timeout)
            .redirect(reqwest::redirect::Policy::none())
            .danger_accept_invalid_certs(!c.ssl_verify)
            .pool_idle_timeout(Duration::from_millis(c.keepalive_timeout))
            .pool_max_idle_per_host(if c.keepalive { c.keepalive_pool } else { 0 })
            .build()
            .map_err(|e| invalid(plugin, format!("http client: {e}")))?;
        Ok(Call {
            client,
            max_body: c.max_req_body_size,
            max_stream: c.max_stream_duration_ms.map(Duration::from_millis),
            max_response_bytes: c.max_response_bytes,
        })
    }
}

/// An attempt that ended without answering the client.
struct Failure {
    status: u16,
    /// `None`: the status page.
    body: Option<Bytes>,
    content_type: Option<String>,
}

impl Failure {
    fn page(status: u16) -> Failure {
        Failure {
            status,
            body: None,
            content_type: None,
        }
    }

    fn text(status: u16, text: &str, content_type: Option<String>) -> Failure {
        Failure {
            status,
            body: Some(Bytes::copy_from_slice(text.as_bytes())),
            content_type: content_type.or_else(|| Some("text/plain; charset=utf-8".into())),
        }
    }

    fn from_reply(r: Reply) -> Failure {
        let content_type = r
            .headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case("content-type"))
            .map(|(_, v)| v.clone());
        Failure {
            status: r.status,
            body: Some(Bytes::from(r.body)),
            content_type,
        }
    }

    fn into_answer(self) -> Result<Streamed, Reply> {
        match self.body {
            None => Err(Reply::status_page(self.status)),
            Some(body) => Ok(Streamed {
                status: self.status,
                headers: self
                    .content_type
                    .map(|ct| ("content-type".to_string(), ct))
                    .into_iter()
                    .collect(),
                body: Box::new(Whole(Some(body))),
            }),
        }
    }
}

/// A body sent in one part.
struct Whole(Option<Bytes>);

impl BodySource for Whole {
    fn next<'a>(&'a mut self, _: &'a mut PluginCtx) -> PartFuture<'a> {
        let part = self.0.take().map(Ok);
        Box::pin(async move { part })
    }
}

fn ms(since: Instant) -> u64 {
    since.elapsed().as_millis() as u64
}

fn ai(ctx: &mut PluginCtx) -> &mut AiCtx {
    ctx.ai.get_or_insert_with(Default::default)
}

/// What the request tells about tools and the end user (`llm_tool_count`,
/// `llm_end_user_id`).
fn note_request(ctx: &mut PluginCtx, protocol: Protocol, body: &Value) {
    let a = ai(ctx);
    a.tool_count = body
        .get("tools")
        .and_then(Value::as_array)
        .map_or(0, Vec::len);
    let s = |v: Option<&Value>| v.and_then(Value::as_str).map(str::to_string);
    a.end_user_id = match protocol {
        Protocol::AnthropicMessages => s(body.get("metadata").and_then(|m| m.get("user_id"))),
        _ => s(body.get("safety_identifier")).or_else(|| s(body.get("user"))),
    }
    .unwrap_or_default();
}

/// Reads a plain (not streamed) answer for its usage and text.
fn note_answer(ctx: &mut PluginCtx, protocol: Protocol, body: &[u8]) {
    let Some(v) = cjson_decode(body) else {
        return;
    };
    let a = ai(ctx);
    let raw = v.get("usage").filter(|u| u.is_object());
    a.usage = raw.and_then(|u| Usage::of(protocol, u));
    a.raw_usage = raw.cloned();
    let text = super::guard::response_text(protocol, &v);
    a.text_ready = text.is_some();
    a.response_text = text.unwrap_or_default();
    a.has_tool_calls = match protocol {
        Protocol::OpenaiChat => v
            .get("choices")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .any(|c| {
                c.get("message")
                    .and_then(|m| m.get("tool_calls"))
                    .and_then(Value::as_array)
                    .is_some_and(|t| !t.is_empty())
            }),
        Protocol::AnthropicMessages => v
            .get("content")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .any(|b| b.get("type").and_then(Value::as_str) == Some("tool_use")),
        _ => false,
    };
}

fn note_stream(ctx: &mut PluginCtx, state: &StreamState) {
    let a = ai(ctx);
    a.usage = state.usage;
    a.raw_usage = state.raw_usage.clone();
    a.has_tool_calls = state.has_tool_calls;
    a.response_text = state.texts.concat();
    a.done = state.done;
    a.text_ready = state.usage.is_some() || state.done;
    a.stream_usage = state.usage.is_some();
    a.stream_failed = state.failed;
}

fn transport_failure(e: &reqwest::Error) -> Failure {
    let text = format!("{e:?}");
    log::error!("ai-proxy: failed to send request to LLM server: {e}");
    if e.is_timeout() || text.contains("timed out") || text.contains("Timeout") {
        Failure::page(504)
    } else {
        Failure::page(500)
    }
}

/// One call to one instance.
async fn attempt(
    call: &Call,
    inst: &Arc<Instance>,
    request: &Request,
    fallback_statuses: &[u16],
    req: &RequestInfo<'_>,
    ctx: &mut PluginCtx,
) -> Result<Streamed, Failure> {
    {
        let a = ai(ctx);
        a.instance = inst.name.clone();
        a.picked = Some(inst.clone());
        if let Some(model) = inst.model(&request.body) {
            a.model = model;
        }
    }
    let token = match &inst.gcp {
        Some(g) => Some(g.token().await.map_err(|e| {
            Failure::from_reply(Reply::error(
                500,
                &format!("failed to get gcp access token: {e}"),
            ))
        })?),
        None => None,
    };
    let out: Outgoing =
        provider::build(inst, request, req, ctx, token.as_deref()).map_err(Failure::from_reply)?;
    let started = Instant::now();
    let method =
        reqwest::Method::from_bytes(out.method.as_bytes()).unwrap_or(reqwest::Method::POST);
    let mut rb = call.client.request(method, &out.url).body(out.body.clone());
    for (k, v) in &out.headers {
        rb = rb.header(k.as_str(), v.as_str());
    }
    let mut resp = rb.send().await.map_err(|e| {
        let f = transport_failure(&e);
        ai(ctx).upstream_ms = ms(started);
        f
    })?;
    let status = resp.status().as_u16();
    ctx.upstream_status = Some(status);
    let content_type = resp
        .headers()
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .map(str::to_string);
    if status == 429 || (500..=599).contains(&status) || fallback_statuses.contains(&status) {
        let body = resp.bytes().await.ok();
        let a = ai(ctx);
        a.ttft_ms = ms(started);
        a.upstream_ms = a.ttft_ms;
        return Err(Failure {
            status,
            body,
            content_type,
        });
    }
    let headers: Vec<(String, String)> = content_type
        .iter()
        .map(|ct| ("content-type".to_string(), ct.clone()))
        .collect();
    let streaming = content_type.as_deref().is_some_and(|ct| {
        ct.contains("text/event-stream") || ct.contains("application/vnd.amazon.eventstream")
    });
    let protocol = request.protocol;
    if !streaming {
        let mut body = Vec::new();
        if let (Some(max), Some(len)) = (call.max_response_bytes, resp.content_length()) {
            if len > max {
                return Err(Failure::text(
                    502,
                    "max_response_bytes exceeded",
                    content_type,
                ));
            }
        }
        loop {
            match resp.chunk().await {
                Ok(Some(c)) => {
                    body.extend_from_slice(&c);
                    if call
                        .max_response_bytes
                        .is_some_and(|m| body.len() as u64 > m)
                    {
                        return Err(Failure::text(
                            502,
                            "max_response_bytes exceeded",
                            content_type,
                        ));
                    }
                }
                Ok(None) => break,
                Err(e) => return Err(Failure::text(500, &e.to_string(), content_type)),
            }
        }
        {
            let a = ai(ctx);
            a.ttft_ms = ms(started);
            a.upstream_ms = a.ttft_ms;
        }
        if let Some(c) = out.converter {
            // a body that is not JSON is relayed as it is
            if let Some(v) = cjson_decode(&body) {
                let v = strip_nulls(v);
                let converted = match c {
                    Converter::AnthropicToOpenai => {
                        let model = ai(ctx).model.clone();
                        convert::anthropic_response(&v, &model, &out.renamed)
                    }
                    Converter::EmbeddingsToVertex => {
                        let model = request
                            .body
                            .get("model")
                            .filter(|m| !matches!(m, Value::Null | Value::Bool(false)));
                        let model = model.map(|m| match m {
                            Value::String(s) => s.clone(),
                            other => crate::lua::cjson_encode(other),
                        });
                        convert::vertex_response(&v, model.as_deref())
                    }
                };
                body = match converted {
                    Ok(v) => crate::lua::cjson_encode(&v).into_bytes(),
                    Err(convert::Error::Msg(m)) => {
                        log::error!("ai-proxy: failed to convert response: {m}");
                        return Err(Failure::text(500, &m, content_type));
                    }
                    Err(convert::Error::Crash) => return Err(Failure::page(500)),
                };
            }
        }
        note_answer(ctx, protocol, &body);
        let mut status = status;
        if guard::active(ctx) {
            let f = guard::run(ctx, status, body).await;
            if let Some(Some(s)) = f.stop {
                status = s;
            }
            body = f.body;
        }
        return Ok(Streamed {
            status,
            headers,
            body: Box::new(Whole(Some(body.into()))),
        });
    }
    if out.target == Protocol::VertexPredict {
        log::error!("ai-proxy: no protocol module for streaming target: vertex-predict");
        return Err(Failure::page(500));
    }
    let converting = out.converter.is_some();
    let mut stream = SseStream {
        resp,
        framing: if inst.provider.aws {
            Framing::Events(eventstream::Splitter::default())
        } else {
            Framing::Sse(Splitter::default())
        },
        state: StreamState::default(),
        target: out.target,
        conv: converting.then(|| AnthropicStream::new(out.renamed.clone())),
        started,
        deadline: call.max_stream.map(|d| started + d),
        max_bytes: call.max_response_bytes,
        read: 0,
        pending: std::collections::VecDeque::new(),
        sent: false,
        ended: false,
    };
    // the status is not sent before there is something to send
    loop {
        match stream.read_complete(ctx).await {
            Read::Complete(parts) => {
                stream.pending.extend(parts);
                stream.sent = true;
                break;
            }
            Read::More => {}
            Read::Over(f) => return Err(f),
            Read::End => {
                let message = if converting {
                    "streaming response completed without producing any output; the upstream likely returned a different stream format than the converter expects"
                } else {
                    "upstream returned an empty stream"
                };
                log::error!("ai-proxy: {message}");
                return Err(Failure::text(502, message, content_type));
            }
            Read::Broken(e) => return Err(transport_failure(&e)),
        }
        if let Some(f) = stream.over_limits(content_type.clone()) {
            return Err(f);
        }
    }
    let body: Box<dyn BodySource> = if guard::active(ctx) {
        Box::new(guard::Guarded::new(Box::new(stream), status))
    } else {
        Box::new(stream)
    };
    Ok(Streamed {
        status,
        headers,
        body,
    })
}

enum Read {
    /// Parts to send: the bytes of the complete events of a read, or each
    /// converted event (an empty part when the read that ends a converted
    /// stream converts to nothing: the guards hear of it, as in APISIX).
    Complete(Vec<Bytes>),
    More,
    End,
    Over(Failure),
    Broken(reqwest::Error),
}

/// How a stream is cut into events.
enum Framing {
    /// Server-sent events, forwarded event by event.
    Sse(Splitter),
    /// AWS event stream frames (Bedrock), forwarded as they arrive.
    Events(eventstream::Splitter),
}

/// What a converter makes of an OpenAI chat stream event (`null` fields
/// read as absent, as cjson's `null_as_nil`).
fn openai_event(e: &sse::Event) -> Option<Option<Value>> {
    if e.kind != "message" || e.data.trim().is_empty() {
        return None;
    }
    if e.data == "[DONE]" {
        return Some(None);
    }
    serde_json::from_str::<Value>(&e.data)
        .ok()
        .map(|v| Some(strip_nulls(v)))
}

/// `null` object fields removed, as cjson decodes with `null_as_nil`.
fn strip_nulls(v: Value) -> Value {
    match v {
        Value::Object(o) => Value::Object(
            o.into_iter()
                .filter(|(_, v)| !v.is_null())
                .map(|(k, v)| (k, strip_nulls(v)))
                .collect(),
        ),
        Value::Array(a) => Value::Array(a.into_iter().map(strip_nulls).collect()),
        other => other,
    }
}

/// A provider's stream, forwarded as it comes.
struct SseStream {
    resp: reqwest::Response,
    framing: Framing,
    state: StreamState,
    /// The protocol the provider streams in.
    target: Protocol,
    /// Converts an OpenAI chat stream for an Anthropic client.
    conv: Option<AnthropicStream>,
    started: Instant,
    deadline: Option<Instant>,
    max_bytes: Option<u64>,
    read: u64,
    /// Parts read and not sent yet (the first ones are read before the
    /// status is sent).
    pending: std::collections::VecDeque<Bytes>,
    /// Something was sent.
    sent: bool,
    ended: bool,
}

impl SseStream {
    async fn read_complete(&mut self, ctx: &mut PluginCtx) -> Read {
        let chunk = match self.deadline {
            Some(d) => match tokio::time::timeout_at(d.into(), self.resp.chunk()).await {
                Ok(c) => c,
                Err(_) => {
                    return Read::Over(Failure::text(
                        504,
                        "max_stream_duration_ms exceeded",
                        Some("text/event-stream".into()),
                    ))
                }
            },
            None => self.resp.chunk().await,
        };
        match chunk {
            Ok(Some(c)) => {
                if self.read == 0 {
                    ai(ctx).ttft_ms = ms(self.started);
                }
                let before = self.state.texts.len();
                self.read += c.len() as u64;
                let out: Vec<Bytes> = match &mut self.framing {
                    Framing::Events(frames) => {
                        for f in frames.push(&c) {
                            self.state.read_frame(&f);
                        }
                        vec![c]
                    }
                    Framing::Sse(splitter) => {
                        let complete = splitter.push(&c);
                        if complete.is_empty() {
                            return Read::More;
                        }
                        let mut converted = Vec::new();
                        for e in sse::parse(&complete) {
                            self.state.read(self.target, &e);
                            if let (Some(conv), Some(parsed)) = (&mut self.conv, openai_event(&e)) {
                                let events = conv.convert(match &parsed {
                                    Some(v) => Parsed::Data(v),
                                    None => Parsed::Done,
                                });
                                // one part per event: the guards see them one by one
                                converted.extend(
                                    events
                                        .split_inclusive("\n\n")
                                        .map(|e| Bytes::from(e.to_string())),
                                );
                            }
                        }
                        if self.conv.is_some() {
                            if converted.is_empty() && self.state.done && self.sent {
                                converted.push(Bytes::new());
                            }
                            converted
                        } else {
                            vec![complete.into()]
                        }
                    }
                };
                note_stream(ctx, &self.state);
                {
                    let a = ai(ctx);
                    a.chunk_seq += 1;
                    a.chunk_texts = self.state.texts[before..].to_vec();
                }
                if out.is_empty() || (out.len() == 1 && out[0].is_empty() && !self.sent) {
                    return Read::More;
                }
                Read::Complete(out)
            }
            Ok(None) => {
                let leftover = match &self.framing {
                    Framing::Sse(s) => s.leftover().len(),
                    Framing::Events(s) => s.leftover().len(),
                };
                if leftover > 0 {
                    log::warn!(
                        "ai-proxy: dropping an incomplete stream frame at the end, size: {leftover}"
                    );
                }
                ai(ctx).upstream_ms = ms(self.started);
                Read::End
            }
            Err(e) => Read::Broken(e),
        }
    }

    fn over_limits(&self, content_type: Option<String>) -> Option<Failure> {
        if self.deadline.is_some_and(|d| Instant::now() >= d) {
            return Some(Failure::text(
                504,
                "max_stream_duration_ms exceeded",
                content_type,
            ));
        }
        if self.max_bytes.is_some_and(|m| self.read > m) {
            return Some(Failure::text(
                502,
                "max_response_bytes exceeded",
                content_type,
            ));
        }
        None
    }
}

impl BodySource for SseStream {
    fn next<'a>(&'a mut self, ctx: &'a mut PluginCtx) -> PartFuture<'a> {
        Box::pin(async move {
            if let Some(part) = self.pending.pop_front() {
                return Some(Ok(part));
            }
            loop {
                // limits are checked after each forwarded part: the client
                // sees the stream end early
                if self.ended {
                    return None;
                }
                if self.over_limits(None).is_some() {
                    ai(ctx).aborted = true;
                    return None;
                }
                match self.read_complete(ctx).await {
                    Read::Complete(parts) => {
                        self.sent = true;
                        self.pending.extend(parts);
                        if let Some(part) = self.pending.pop_front() {
                            return Some(Ok(part));
                        }
                    }
                    Read::More => {}
                    Read::End => {
                        self.ended = true;
                        return None;
                    }
                    Read::Over(_) => {
                        self.ended = true;
                        ai(ctx).aborted = true;
                        return None;
                    }
                    Read::Broken(e) => {
                        self.ended = true;
                        ai(ctx).aborted = true;
                        log::error!("ai-proxy: stream broken: {e}");
                        return None;
                    }
                }
            }
        })
    }
}

/// The request in flight: answers once the plugins have run.
struct Flight {
    call: Arc<Call>,
    request: Request,
    route: Route,
}

enum Route {
    One(Arc<Instance>),
    Many {
        multi: Arc<Multi>,
        picked: usize,
        tried: Vec<usize>,
    },
}

impl Origin for Flight {
    fn respond<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
    ) -> Pin<Box<dyn Future<Output = Result<Streamed, Reply>> + Send + 'a>> {
        Box::pin(async move {
            note_request(ctx, self.request.protocol, &self.request.body);
            let (multi, mut picked, mut tried) = match &self.route {
                Route::One(inst) => {
                    return attempt(&self.call, inst, &self.request, &[], req, ctx)
                        .await
                        .or_else(Failure::into_answer)
                }
                Route::Many {
                    multi,
                    picked,
                    tried,
                } => (multi, *picked, tried.clone()),
            };
            let mut retries = 0u64;
            loop {
                let started = Instant::now();
                let inst = &multi.instances[picked];
                let failure =
                    match attempt(&self.call, inst, &self.request, &multi.statuses, req, ctx).await
                    {
                        Ok(s) => return Ok(s),
                        Err(f) => f,
                    };
                // the semantic balancer has no fallback on errors, as in APISIX
                if multi.instances.len() == 1 || matches!(multi.balancer, Balancer::Semantic(_)) {
                    return failure.into_answer();
                }
                tried.push(picked);
                let s = failure.status;
                let retry = (s == 429 && multi.fallback.http_429)
                    || ((500..=599).contains(&s) && multi.fallback.http_5xx)
                    || multi.statuses.contains(&s);
                if !retry
                    || multi.retry_within.is_some_and(|w| started.elapsed() > w)
                    || multi.max_retries.is_some_and(|m| {
                        retries += 1;
                        retries > m
                    })
                {
                    return failure.into_answer();
                }
                match multi.pick(&tried, req, ctx).await {
                    Ok(next) => picked = next,
                    Err(_) => {
                        return Failure {
                            status: 502,
                            ..failure
                        }
                        .into_answer()
                    }
                }
            }
        })
    }
}

/// `ai-proxy`: one provider.
pub struct AiProxy {
    call: Arc<Call>,
    inst: Arc<Instance>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<ProxyConf>()
}

#[derive(Deserialize, JsonSchema)]
struct ProxyConf {
    #[serde(flatten)]
    call: CallConf,
    #[serde(flatten)]
    inst: InstanceConf,
}

impl AiProxy {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: ProxyConf = crate::plugins::parse(NAME, conf)?;
        if c.inst.auth.is_none() {
            return Err(invalid(NAME, "property \"auth\" is required"));
        }
        let name = format!("ai-proxy-{}", c.inst.provider);
        let call = Call::from_conf(NAME, &c.call)?;
        Ok(AiProxy {
            call: Arc::new(call),
            inst: Arc::new(Instance::from_conf(NAME, c.inst, name)?),
        })
    }
}

impl Plugin for AiProxy {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1040
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.call.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let request = match read_request(req, ctx, self.call.max_body) {
            Ok(r) => r,
            Err(reply) => return Outcome::Reply(reply),
        };
        ai(ctx).instance = self.inst.name.clone();
        ai(ctx).picked = Some(self.inst.clone());
        ctx.origin = Some(Arc::new(Flight {
            call: self.call.clone(),
            request,
            route: Route::One(self.inst.clone()),
        }));
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        record_metrics(req, ctx);
    }
}

/// Counts the request's tokens in the gateway's metrics.
fn record_metrics(req: &RequestInfo, ctx: &PluginCtx) {
    let Some(a) = ctx.ai.as_deref() else { return };
    if a.client_protocol.is_none() {
        return;
    }
    let m = crate::metrics::metrics();
    let model: String = a.model.chars().take(128).collect();
    let provider = a.picked.as_ref().map_or("", |i| i.provider.name);
    let labels = [req.route_id, a.instance.as_str(), provider, model.as_str()];
    let usage = a.usage.unwrap_or_default();
    m.llm_prompt_tokens
        .with_label_values(&labels)
        .inc_by(usage.prompt);
    m.llm_completion_tokens
        .with_label_values(&labels)
        .inc_by(usage.completion);
    if a.ttft_ms > 0 && ctx.upstream_status.is_some_and(|s| s < 400) {
        m.llm_latency
            .with_label_values(&[req.route_id, a.instance.as_str(), "total"])
            .observe(a.upstream_ms as f64 / 1000.0);
        if a.stream {
            m.llm_latency
                .with_label_values(&[req.route_id, a.instance.as_str(), "ttft"])
                .observe(a.ttft_ms as f64 / 1000.0);
        }
    }
}

#[derive(Debug, Clone, Copy, Default)]
struct Fallback {
    rate_limiting: bool,
    http_429: bool,
    http_5xx: bool,
}

enum Balancer {
    RoundRobin,
    Chash {
        hash_on: String,
        key: Option<String>,
    },
    /// By the meaning of the prompt (see [`super::semantic`]).
    Semantic(Box<super::semantic::Semantic>),
}

/// ai-proxy-multi's instances and how it picks them.
pub struct Multi {
    instances: Vec<Arc<Instance>>,
    /// Instance indexes by priority, highest first, each in weighted
    /// round-robin order.
    groups: Vec<Vec<usize>>,
    cursors: Vec<AtomicUsize>,
    /// Consistent-hash points: (hash, instance), sorted.
    ring: Vec<(u32, usize)>,
    balancer: Balancer,
    fallback: Fallback,
    statuses: Vec<u16>,
    max_retries: Option<u64>,
    retry_within: Option<Duration>,
}

fn gcd(a: u64, b: u64) -> u64 {
    if b == 0 {
        a
    } else {
        gcd(b, a % b)
    }
}

/// A weighted round-robin cycle, interleaved (smooth: `a a b` becomes
/// `a b a`).
fn cycle(instances: &[Arc<Instance>], members: &[usize]) -> Vec<usize> {
    let g = members
        .iter()
        .map(|&i| instances[i].weight)
        .filter(|w| *w > 0)
        .fold(0, gcd);
    if g == 0 {
        return Vec::new();
    }
    let weights: Vec<i64> = members
        .iter()
        .map(|&i| (instances[i].weight / g) as i64)
        .collect();
    let total: i64 = weights.iter().sum();
    let mut current = vec![0i64; members.len()];
    let mut out = Vec::with_capacity(total as usize);
    for _ in 0..total {
        for (c, w) in current.iter_mut().zip(&weights) {
            *c += w;
        }
        let best = (0..members.len())
            .max_by_key(|&j| (current[j], -(j as i64)))
            .unwrap_or(0);
        current[best] -= total;
        out.push(members[best]);
    }
    out
}

impl Multi {
    /// The next instance to try: the highest priority group with an
    /// instance not tried yet and not exhausted by ai-rate-limiting.
    async fn pick(
        &self,
        tried: &[usize],
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Result<usize, String> {
        if self.instances.len() == 1 {
            return Ok(0);
        }
        let mut skipped: Vec<usize> = tried.to_vec();
        // unhealthy instances are left out, unless none is healthy
        let unhealthy: Vec<usize> = (0..self.instances.len())
            .filter(|&i| !self.instances[i].healthy())
            .collect();
        if unhealthy.len() < self.instances.len() {
            skipped.extend(unhealthy);
        }
        for _ in 0..self.instances.len() {
            let Some(i) = self.next(&skipped, req, ctx) else {
                return Err("all upstream servers tried".into());
            };
            if self.fallback.rate_limiting
                && !super::rate_limiting::instance_available(req, ctx, &self.instances[i].name)
                    .await
            {
                skipped.push(i);
                continue;
            }
            return Ok(i);
        }
        Err("all servers tried".into())
    }

    fn next(&self, skipped: &[usize], req: &RequestInfo, ctx: &PluginCtx) -> Option<usize> {
        match &self.balancer {
            // only for the first pick (see `access_io`); never retried
            Balancer::RoundRobin | Balancer::Semantic(_) => {
                for (g, members) in self.groups.iter().enumerate() {
                    if members.is_empty() {
                        continue;
                    }
                    let start = self.cursors[g].fetch_add(1, Ordering::Relaxed);
                    for k in 0..members.len() {
                        let i = members[(start + k) % members.len()];
                        if !skipped.contains(&i) {
                            return Some(i);
                        }
                    }
                }
                None
            }
            Balancer::Chash { hash_on, key } => {
                if self.ring.is_empty() {
                    return None;
                }
                let key = self.hash_key(hash_on, key.as_deref(), req, ctx);
                let h = crc32fast::hash(key.as_bytes());
                let at = self.ring.partition_point(|(p, _)| *p < h);
                (0..self.ring.len())
                    .map(|k| self.ring[(at + k) % self.ring.len()].1)
                    .find(|i| !skipped.contains(i))
            }
        }
    }

    fn hash_key(
        &self,
        hash_on: &str,
        key: Option<&str>,
        req: &RequestInfo,
        ctx: &PluginCtx,
    ) -> String {
        let key = key.unwrap_or("");
        let v = match hash_on {
            "header" => req.header(key).map(str::to_string),
            "cookie" => req.cookie(key).map(str::to_string),
            "consumer" => ctx.consumer_name().map(str::to_string),
            "vars_combinations" => {
                let (s, n) = crate::vars::Template::parse(key).resolve_req(req, ctx);
                (n > 0).then_some(s)
            }
            _ => crate::vars::get(key, req, ctx).map(|v| v.into_owned()),
        };
        v.unwrap_or_else(|| ctx.client_ip(req).to_string())
    }
}

#[derive(Deserialize, JsonSchema)]
struct BalancerConf {
    #[schemars(extend("enum" = ["roundrobin", "chash", "semantic"]))]
    algorithm: Option<String>,
    #[serde(default = "vars")]
    #[schemars(extend("enum" = ["vars", "header", "cookie", "consumer", "vars_combinations"]))]
    hash_on: String,
    key: Option<String>,
}

fn vars() -> String {
    "vars".into()
}

/// Instances, with what the semantic balancer reads of each.
fn instances_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
    let mut inst = g.subschema_for::<InstanceConf>();
    if let Some(Value::Object(p)) = inst.ensure_object().get_mut("properties") {
        p.insert(
            "examples".into(),
            serde_json::json!({
                "type": "array",
                "items": {"type": "string", "minLength": 1},
                "minItems": 1,
                "maxItems": 64
            }),
        );
        p.insert(
            "threshold".into(),
            serde_json::json!({"type": "number", "minimum": -1, "maximum": 1}),
        );
    }
    // ai-proxy-multi refuses an instance without them
    if let Some(Value::Array(r)) = inst.ensure_object().get_mut("required") {
        r.extend([Value::from("name"), Value::from("weight")]);
    }
    schemars::json_schema!({"type": "array", "items": inst, "minItems": 1})
}

/// One strategy's name, or a list of them.
fn fallback_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    schemars::json_schema!({
        "anyOf": [
            {"type": "string", "enum": ["instance_health_and_rate_limiting", "http_429", "http_5xx"]},
            {"type": "array", "items": {"type": "string", "enum": ["rate_limiting", "http_429", "http_5xx"]}}
        ]
    })
}

/// The configuration's JSON Schema.
pub(crate) fn multi_schema() -> Value {
    crate::plugins::schema::of::<MultiConf>()
}

#[derive(Deserialize, JsonSchema)]
struct MultiConf {
    #[serde(flatten)]
    call: CallConf,
    #[schemars(schema_with = "instances_schema")]
    instances: Vec<Value>,
    balancer: Option<BalancerConf>,
    // default: absent, as for any Option; it keeps the field optional in the schema
    #[serde(default)]
    #[schemars(schema_with = "fallback_schema")]
    fallback_strategy: Option<Value>,
    #[schemars(inner(range(min = 400, max = 599)))]
    fallback_http_statuses: Option<Vec<u16>>,
    #[serde(default)]
    #[schemars(schema_with = "super::semantic::schema")]
    semantic_opts: Option<Value>,
    max_retries: Option<u64>,
    retry_on_failure_within_ms: Option<u64>,
}

/// `ai-proxy-multi`: several instances, with fallback.
pub struct AiProxyMulti {
    call: Arc<Call>,
    multi: Arc<Multi>,
}

impl AiProxyMulti {
    /// `owner` names who configured it: instance health is kept under it.
    pub fn from_conf(conf: &Value, owner: &str) -> Result<Self, BuildError> {
        let c: MultiConf = crate::plugins::parse(MULTI, conf)?;
        if c.instances.is_empty() {
            return Err(invalid(
                MULTI,
                "instances: expect array to have at least 1 items",
            ));
        }
        let mut instances: Vec<Arc<Instance>> = Vec::new();
        for (i, raw) in c.instances.iter().enumerate() {
            let ic: InstanceConf = serde_json::from_value(raw.clone())
                .map_err(|e| invalid(MULTI, format!("instances[{}]: {e}", i + 1)))?;
            let name = ic
                .name
                .clone()
                .filter(|n| (1..=100).contains(&n.len()))
                .ok_or_else(|| {
                    invalid(
                        MULTI,
                        format!(
                            "instances[{}]: name is required (1 to 100 characters)",
                            i + 1
                        ),
                    )
                })?;
            if ic.auth.is_none() || ic.weight.is_none() {
                return Err(invalid(
                    MULTI,
                    format!("instances[{}]: auth and weight are required", i + 1),
                ));
            }
            if let Some(j) = instances.iter().position(|x| x.name == name) {
                return Err(invalid(
                    MULTI,
                    format!(
                        "duplicate instance name '{name}' at instances[{}] and instances[{}]",
                        j + 1,
                        i + 1
                    ),
                ));
            }
            let checks = ic.checks.clone();
            let mut inst = Instance::from_conf(MULTI, ic, name.clone()).map_err(|e| match e {
                BuildError::Invalid(m) => BuildError::Invalid(format!("{m} (instance '{name}')")),
                other => other,
            })?;
            if let Some(checks) = checks {
                inst.health = Some(
                    inst.checker(&format!("{owner}|{MULTI}|{name}"), &checks)
                        .map_err(|e| invalid(MULTI, format!("instances[{}]: {e}", i + 1)))?,
                );
            }
            instances.push(Arc::new(inst));
        }
        let balancer = match &c.balancer {
            None => Balancer::RoundRobin,
            Some(b) => match b.algorithm.as_deref() {
                Some("roundrobin") => Balancer::RoundRobin,
                Some("chash") => {
                    let valid = ["vars", "header", "cookie", "consumer", "vars_combinations"];
                    if !valid.contains(&b.hash_on.as_str()) {
                        return Err(invalid(MULTI, format!("invalid hash_on {}", b.hash_on)));
                    }
                    if b.hash_on != "consumer" && b.key.is_none() {
                        return Err(invalid(
                            MULTI,
                            "must configure `hash_key` when balancer `hash_on` is not set to cookie",
                        ));
                    }
                    Balancer::Chash {
                        hash_on: b.hash_on.clone(),
                        key: b.key.clone(),
                    }
                }
                Some("semantic") => Balancer::Semantic(Box::new(
                    super::semantic::Semantic::from_conf(c.semantic_opts.as_ref(), &c.instances)
                        .map_err(|e| invalid(MULTI, e))?,
                )),
                Some(other) => {
                    return Err(invalid(
                        MULTI,
                        format!("unknown balancer algorithm {other}"),
                    ))
                }
                None => return Err(invalid(MULTI, "balancer.algorithm is required")),
            },
        };
        let fallback = match &c.fallback_strategy {
            None => Fallback::default(),
            Some(Value::String(s)) => match s.as_str() {
                "instance_health_and_rate_limiting" => Fallback {
                    rate_limiting: true,
                    ..Fallback::default()
                },
                "http_429" => Fallback {
                    http_429: true,
                    ..Fallback::default()
                },
                "http_5xx" => Fallback {
                    http_5xx: true,
                    ..Fallback::default()
                },
                other => return Err(invalid(MULTI, format!("unknown fallback_strategy {other}"))),
            },
            Some(Value::Array(items)) => {
                let mut f = Fallback::default();
                for item in items {
                    match item.as_str() {
                        Some("rate_limiting") => f.rate_limiting = true,
                        Some("http_429") => f.http_429 = true,
                        Some("http_5xx") => f.http_5xx = true,
                        _ => {
                            return Err(invalid(MULTI, format!("unknown fallback_strategy {item}")))
                        }
                    }
                }
                f
            }
            Some(_) => {
                return Err(invalid(
                    MULTI,
                    "fallback_strategy must be a string or an array",
                ))
            }
        };
        let statuses = c.fallback_http_statuses.unwrap_or_default();
        if statuses.iter().any(|s| !(400..=599).contains(s)) {
            return Err(invalid(MULTI, "fallback_http_statuses must be 400 to 599"));
        }
        if c.retry_on_failure_within_ms == Some(0) {
            return Err(invalid(MULTI, "retry_on_failure_within_ms must be >= 1"));
        }
        let mut priorities: Vec<i64> = instances.iter().map(|i| i.priority).collect();
        priorities.sort_unstable_by(|a, b| b.cmp(a));
        priorities.dedup();
        let groups: Vec<Vec<usize>> = priorities
            .iter()
            .map(|p| {
                let members: Vec<usize> = (0..instances.len())
                    .filter(|&i| instances[i].priority == *p)
                    .collect();
                cycle(&instances, &members)
            })
            .collect();
        let cursors = groups
            .iter()
            .map(|g| {
                AtomicUsize::new(if g.is_empty() {
                    0
                } else {
                    rand::random::<usize>() % g.len()
                })
            })
            .collect();
        let mut ring = Vec::new();
        for (i, inst) in instances.iter().enumerate() {
            for p in 0..(160 * inst.weight) {
                ring.push((crc32fast::hash(format!("{}#{p}", inst.name).as_bytes()), i));
            }
        }
        ring.sort_unstable();
        Ok(AiProxyMulti {
            call: Arc::new(Call::from_conf(MULTI, &c.call)?),
            multi: Arc::new(Multi {
                instances,
                groups,
                cursors,
                ring,
                balancer,
                fallback,
                statuses,
                max_retries: c.max_retries,
                retry_within: c.retry_on_failure_within_ms.map(Duration::from_millis),
            }),
        })
    }
}

impl Plugin for AiProxyMulti {
    fn name(&self) -> &'static str {
        MULTI
    }
    fn priority(&self) -> i32 {
        1041
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.call.max_body)
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // runs through access_io
        Outcome::Continue
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            let request = match read_request(req, ctx, self.call.max_body) {
                Ok(r) => r,
                Err(reply) => return Outcome::Reply(reply),
            };
            let picked = match &self.multi.balancer {
                Balancer::Semantic(s) => {
                    let choice = s.pick(request.protocol, &request.body).await;
                    ctx.response_headers.extend(choice.headers);
                    choice.index
                }
                _ => match self.multi.pick(&[], req, ctx).await {
                    Ok(i) => i,
                    Err(e) => return Outcome::Reply(text_reply(503, &e)),
                },
            };
            ai(ctx).instance = self.multi.instances[picked].name.clone();
            ai(ctx).picked = Some(self.multi.instances[picked].clone());
            ctx.origin = Some(Arc::new(Flight {
                call: self.call.clone(),
                request,
                route: Route::Many {
                    multi: self.multi.clone(),
                    picked,
                    tried: Vec::new(),
                },
            }));
            Outcome::Continue
        })
    }
    fn on_response(&self) -> bool {
        true
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        record_metrics(req, ctx);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use serde_json::json;

    fn post(path: &str, body: &str) -> (Req, PluginCtx) {
        let req = Req::get(path)
            .method("POST")
            .header("content-type", "application/json");
        let ctx = PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: Bytes::copy_from_slice(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        };
        (req, ctx)
    }

    /// Runs a plugin and its origin; the status, content type and body.
    fn serve(p: &dyn Plugin, req: &Req, ctx: &mut PluginCtx) -> (u16, String, String) {
        block_on(async {
            let info = req.info();
            if let Outcome::Reply(r) = p.access_io(&info, ctx, &Consumers::default()).await {
                let ct = r
                    .headers
                    .iter()
                    .find(|(k, _)| k == "content-type")
                    .map(|(_, v)| v.clone());
                return (r.status, ct.unwrap_or_default(), r.body);
            }
            let origin = ctx.origin.take().expect("an origin");
            match origin.respond(&info, ctx).await {
                Err(r) => (r.status, String::new(), r.body),
                Ok(mut s) => {
                    let ct = s
                        .headers
                        .iter()
                        .find(|(k, _)| k == "content-type")
                        .map(|(_, v)| v.clone());
                    let mut body = Vec::new();
                    while let Some(part) = s.body.next(ctx).await {
                        body.extend_from_slice(&part.unwrap());
                    }
                    (
                        s.status,
                        ct.unwrap_or_default(),
                        String::from_utf8(body).unwrap(),
                    )
                }
            }
        })
    }

    fn chat_answer() -> String {
        http_response(
            200,
            &[("content-type", "application/json"), ("x-up", "1")],
            r#"{"choices":[{"message":{"content":"hello there"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}"#,
        )
    }

    #[test]
    fn proxies_a_chat_and_reads_its_usage() {
        let (addr, seen) = http_server(|_| chat_answer());
        let p = AiProxy::from_conf(&json!({"provider": "openai-compatible",
            "auth": {"header": {"Authorization": "Bearer k"}},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}}))
        .unwrap();
        let (req, mut ctx) = post(
            "/chat",
            r#"{"model":"m","messages":[{"role":"user","content":"hi"}]}"#,
        );
        let (status, ct, body) = serve(&p, &req, &mut ctx);
        assert_eq!((status, ct.as_str()), (200, "application/json"));
        assert!(body.contains("hello there"));
        let a = ctx.ai.as_deref().unwrap();
        assert_eq!(a.instance, "ai-proxy-openai-compatible");
        assert_eq!(a.usage.unwrap().total, 5);
        assert_eq!(a.response_text, "hello there");
        assert_eq!(a.model, "m");
        let sent = &seen.lock().unwrap()[0];
        assert!(sent.starts_with("POST /v1/chat/completions HTTP/1.1"));
        assert!(sent
            .to_ascii_lowercase()
            .contains("authorization: bearer k"));
        assert!(sent.ends_with(r#"{"model":"m","messages":[{"role":"user","content":"hi"}]}"#));
    }

    #[test]
    fn rejects_what_is_not_an_ai_request() {
        let p = AiProxy::from_conf(&json!({"provider": "openai", "auth": {}})).unwrap();
        let (req, mut ctx) = post("/chat", "{}");
        assert_eq!(
            serve(&p, &req, &mut ctx).2,
            "no matching AI protocol for the request"
        );
        let (req, mut ctx) = post("/chat", "{nope");
        assert_eq!(serve(&p, &req, &mut ctx).0, 400);
        let (_, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        let req = Req::get("/chat")
            .method("POST")
            .header("content-type", "text/plain");
        let (status, _, body) = serve(&p, &req, &mut ctx);
        assert_eq!(status, 400);
        assert_eq!(
            body,
            "unsupported content-type: text/plain, only application/json is supported"
        );
        let (req, mut ctx) = post("/chat", "");
        let (status, _, body) = serve(&p, &req, &mut ctx);
        assert_eq!(status, 400);
        assert!(body.contains("request body is empty"));
        let small =
            AiProxy::from_conf(&json!({"provider": "openai", "auth": {}, "max_req_body_size": 5}))
                .unwrap();
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(serve(&small, &req, &mut ctx).0, 413);
    }

    #[test]
    fn relays_provider_errors_and_transport_failures() {
        let (addr, _) = http_server(|_| {
            http_response(
                429,
                &[("content-type", "application/json"), ("retry-after", "1")],
                r#"{"error":"slow down"}"#,
            )
        });
        let p = AiProxy::from_conf(&json!({"provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}}))
        .unwrap();
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(
            serve(&p, &req, &mut ctx),
            (
                429,
                "application/json".into(),
                r#"{"error":"slow down"}"#.into()
            )
        );
        let down = AiProxy::from_conf(&json!({"provider": "openai-compatible", "auth": {},
            "override": {"endpoint": "http://127.0.0.1:1/v1"}}))
        .unwrap();
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(serve(&down, &req, &mut ctx).0, 500);
    }

    fn sse(events: &str) -> String {
        format!(
            "HTTP/1.1 200 OK\r\ncontent-type: text/event-stream\r\nconnection: close\r\n\r\n{events}"
        )
    }

    #[test]
    fn streams_complete_events_and_counts_tokens() {
        let (addr, seen) = http_server(|_| {
            sse(concat!(
                "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
                ": keep-alive\n\n",
                "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n\n",
                "data: [DONE]\n\n",
                "data: {\"trailing\":1}"
            ))
        });
        let p = AiProxy::from_conf(&json!({"provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}}))
        .unwrap();
        let (req, mut ctx) = post("/chat", r#"{"stream":true,"messages":[]}"#);
        let (status, ct, body) = serve(&p, &req, &mut ctx);
        assert_eq!((status, ct.as_str()), (200, "text/event-stream"));
        assert!(body.ends_with("data: [DONE]\n\n"), "{body}");
        assert!(body.contains(": keep-alive\n\n"));
        let a = ctx.ai.as_deref().unwrap();
        assert!(a.stream);
        assert_eq!(a.usage.unwrap().total, 5);
        assert_eq!(a.response_text, "a");
        let sent = &seen.lock().unwrap()[0];
        assert!(sent
            .ends_with(r#"{"messages":[],"stream":true,"stream_options":{"include_usage":true}}"#));
    }

    /// Records the parts it is given.
    struct Spy(std::sync::Arc<std::sync::Mutex<Vec<String>>>);

    impl guard::ResponseGuard for Spy {
        fn filter<'a>(
            &'a mut self,
            _: &'a mut PluginCtx,
            _: u16,
            body: &'a [u8],
        ) -> guard::GuardFuture<'a> {
            self.0
                .lock()
                .unwrap()
                .push(String::from_utf8_lossy(body).into_owned());
            Box::pin(async { guard::Verdict::Pass })
        }
    }

    #[test]
    fn converted_streams_reach_the_guards_event_by_event() {
        let (addr, _) = http_server(|_| {
            sse(concat!(
                "data: {\"choices\":[{\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n",
                "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n\n",
                "data: [DONE]\n\n",
            ))
        });
        let p = AiProxy::from_conf(&json!({"provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}}))
        .unwrap();
        let (req, mut ctx) = post(
            "/v1/messages",
            r#"{"model":"m","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}"#,
        );
        let parts = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
        block_on(async {
            let info = req.info();
            assert_eq!(
                p.access(&info, &mut ctx, &Consumers::default()),
                Outcome::Continue
            );
            guard::add(&mut ctx, Box::new(Spy(parts.clone())));
            let origin = ctx.origin.take().unwrap();
            let mut s = origin.respond(&info, &mut ctx).await.ok().unwrap();
            while s.body.next(&mut ctx).await.is_some() {}
        });
        let parts = parts.lock().unwrap();
        assert!(parts.len() > 3, "{parts:?}");
        assert!(
            parts.iter().all(|p| p.matches("event: ").count() == 1),
            "{parts:?}"
        );
    }

    #[test]
    fn an_empty_stream_is_a_bad_gateway() {
        let (addr, _) = http_server(|_| sse("data: {\"unterminated\":1}"));
        let p = AiProxy::from_conf(&json!({"provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}}))
        .unwrap();
        let (req, mut ctx) = post("/chat", r#"{"stream":true,"messages":[]}"#);
        assert_eq!(
            serve(&p, &req, &mut ctx),
            (
                502,
                "text/event-stream".into(),
                "upstream returned an empty stream".into()
            )
        );
    }

    fn multi(conf: Value) -> AiProxyMulti {
        AiProxyMulti::from_conf(&conf, "test").unwrap()
    }

    fn instance(name: &str, addr: &str, priority: i64) -> Value {
        json!({"name": name, "provider": "openai-compatible", "weight": 1, "priority": priority,
               "auth": {"header": {"x-instance": name}},
               "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}})
    }

    #[test]
    fn multi_falls_back_on_429_by_priority() {
        let (busy, _) = http_server(|_| {
            http_response(429, &[("content-type", "application/json")], r#"{"e":1}"#)
        });
        let (ok, _) = http_server(|_| chat_answer());
        let p = multi(json!({"fallback_strategy": ["http_429"],
            "instances": [instance("a", &busy, 10), instance("b", &ok, 0)]}));
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(serve(&p, &req, &mut ctx).0, 200);
        assert_eq!(ctx.ai.as_deref().unwrap().instance, "b");
        let only_busy = multi(json!({"fallback_strategy": "http_429",
            "instances": [instance("a", &busy, 0), instance("b", &busy, 0)]}));
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(
            serve(&only_busy, &req, &mut ctx),
            (502, "application/json".into(), r#"{"e":1}"#.into())
        );
        let no_fallback =
            multi(json!({"instances": [instance("a", &busy, 10), instance("b", &ok, 0)]}));
        let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
        assert_eq!(serve(&no_fallback, &req, &mut ctx).0, 429);
    }

    #[test]
    fn multi_round_robin_follows_weights() {
        let (addr, _) = http_server(|_| chat_answer());
        let mut a = instance("a", &addr, 0);
        a["weight"] = json!(2);
        let p = multi(
            json!({"instances": [a, instance("b", &addr, 0), {"name": "c", "provider": "openai", "weight": 0, "auth": {}}]}),
        );
        let mut picks = Vec::new();
        for _ in 0..30 {
            let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
            serve(&p, &req, &mut ctx);
            picks.push(ctx.ai.unwrap().instance);
        }
        let count = |n: &str| picks.iter().filter(|p| *p == n).count();
        assert_eq!((count("a"), count("b"), count("c")), (20, 10, 0));
    }

    #[test]
    fn multi_skips_unhealthy_instances() {
        use crate::health::Outcome;
        let (addr, _) = http_server(|_| chat_answer());
        let checks = json!({"active": {"http_path": "/hc", "unhealthy": {"http_failures": 1}}});
        let mut a = instance("a", &addr, 0);
        a["checks"] = checks.clone();
        a["auth"]["query"] = json!({"key": "k 1"});
        let mut b = instance("b", &addr, 0);
        b["checks"] = checks;
        let p =
            AiProxyMulti::from_conf(&json!({"instances": [a, b]}), "test/multi-health").unwrap();
        // the probes carry the instance's credentials
        let ha = p.multi.instances[0].health.clone().unwrap();
        assert!(ha
            .checker
            .checks()
            .active
            .req_headers
            .contains(&"x-instance: a".to_string()));
        assert_eq!(ha.checker.checks().active.path, "/hc?key=k%201");
        assert_eq!(
            ha.port,
            addr.rsplit(':').next().unwrap().parse::<u16>().unwrap()
        );
        let picks = |p: &AiProxyMulti| -> Vec<String> {
            (0..4)
                .map(|_| {
                    let (req, mut ctx) = post("/chat", r#"{"messages":[]}"#);
                    serve(p, &req, &mut ctx);
                    ctx.ai.unwrap().instance
                })
                .collect()
        };
        ha.checker
            .report(&ha.host, ha.port, Outcome::Status(Some(500)), true);
        assert_eq!(picks(&p), vec!["b", "b", "b", "b"]);
        // every instance unhealthy: all of them again
        let hb = p.multi.instances[1].health.clone().unwrap();
        hb.checker
            .report(&hb.host, hb.port, Outcome::Status(Some(500)), true);
        let mut all = picks(&p);
        all.sort();
        assert_eq!(all, vec!["a", "a", "b", "b"]);
    }

    #[test]
    fn multi_configuration_errors() {
        let dup = AiProxyMulti::from_conf(
            &json!({"instances": [
            {"name": "a", "provider": "openai", "weight": 1, "auth": {}},
            {"name": "a", "provider": "openai", "weight": 1, "auth": {}}]}),
            "test",
        );
        assert!(
            matches!(dup, Err(BuildError::Invalid(m)) if m.contains("duplicate instance name 'a' at instances[1] and instances[2]"))
        );
        let chash = AiProxyMulti::from_conf(
            &json!({"balancer": {"algorithm": "chash", "hash_on": "header"},
            "instances": [{"name": "a", "provider": "openai", "weight": 1, "auth": {}}]}),
            "test",
        );
        assert!(chash.is_err());
        let bad_endpoint = AiProxyMulti::from_conf(
            &json!({"instances": [
            {"name": "a", "provider": "openai", "weight": 1, "auth": {}, "override": {"endpoint": "llm:80"}}]}),
            "test",
        );
        assert!(bad_endpoint.is_err());
        assert!(AiProxyMulti::from_conf(&json!({"instances": []}), "test").is_err());
    }
}
