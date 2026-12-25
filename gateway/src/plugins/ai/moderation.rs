// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Content moderation by a cloud service: `ai-aws-content-moderation`
//! (Amazon Comprehend's toxicity detection) and
//! `ai-aliyun-content-moderation` (Alibaba Cloud's text moderation for
//! LLMs). Both check the prompt before the model is called and, if asked,
//! the answer: whole, or a streamed one as it comes (`realtime`) or once
//! it is complete (`final_packet`, which marks the events with the risk
//! level instead of cutting the stream).

use super::guard::{self, GuardFuture, ResponseGuard, Shape, Verdict};
use super::Protocol;
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::sync::Arc;
use std::time::{Duration, Instant};

pub const AWS: &str = "ai-aws-content-moderation";
pub const ALIYUN: &str = "ai-aliyun-content-moderation";

fn yes() -> bool {
    true
}
fn ok() -> i64 {
    200
}
fn skip() -> String {
    "skip".into()
}
fn final_packet() -> String {
    "final_packet".into()
}
fn cache_size() -> i64 {
    128
}
fn interval() -> f64 {
    3.0
}
fn ten_seconds() -> u64 {
    10000
}

/// What both plugins take.
#[derive(Deserialize, JsonSchema)]
struct CommonConf {
    #[serde(default = "yes")]
    check_request: bool,
    #[serde(default)]
    check_response: bool,
    request_check_roles: Option<Vec<String>>,
    #[schemars(extend("enum" = ["last", "all"]))]
    request_check_mode: Option<String>,
    request_check_length_limit: Option<i64>,
    response_check_length_limit: Option<i64>,
    #[serde(default = "final_packet")]
    #[schemars(extend("enum" = ["realtime", "final_packet"]))]
    stream_check_mode: String,
    #[serde(default = "cache_size")]
    stream_check_cache_size: i64,
    #[serde(default = "interval")]
    stream_check_interval: f64,
    #[serde(default = "ok")]
    #[schemars(range(min = 200, max = 599))]
    deny_code: i64,
    deny_message: Option<String>,
    #[serde(default = "ten_seconds")]
    timeout: u64,
    #[serde(default = "skip")]
    #[schemars(extend("enum" = ["skip", "warn", "error"]))]
    fail_mode: String,
    #[serde(default = "yes")]
    ssl_verify: bool,
}

/// The checks both plugins run, as configured.
struct Policy {
    name: &'static str,
    check_request: bool,
    check_response: bool,
    roles: Vec<String>,
    all: bool,
    request_limit: usize,
    response_limit: usize,
    realtime: bool,
    cache_size: usize,
    interval: f64,
    deny_code: u16,
    deny_message: Option<String>,
    fail_mode: String,
}

/// Plugin defaults that differ: roles, mode, length limits and their bounds.
struct Defaults {
    roles: &'static [&'static str],
    allowed_roles: &'static [&'static str],
    mode: &'static str,
    request_limit: i64,
    response_limit: i64,
    limits: (i64, i64),
}

impl Policy {
    fn from_conf(name: &'static str, c: &CommonConf, d: &Defaults) -> Result<Policy, BuildError> {
        let roles = c
            .request_check_roles
            .clone()
            .unwrap_or_else(|| d.roles.iter().map(|r| r.to_string()).collect());
        if roles.is_empty() {
            return Err(invalid(name, "request_check_roles: expect at least 1 item"));
        }
        for (i, r) in roles.iter().enumerate() {
            if !d.allowed_roles.contains(&r.as_str()) {
                return Err(invalid(
                    name,
                    format!("request_check_roles: unknown role {r}"),
                ));
            }
            if roles[..i].contains(r) {
                return Err(invalid(name, "request_check_roles: expected unique items"));
            }
        }
        let mode = c
            .request_check_mode
            .clone()
            .unwrap_or_else(|| d.mode.into());
        if mode != "last" && mode != "all" {
            return Err(invalid(name, format!("unknown request_check_mode {mode}")));
        }
        let limit = |v: Option<i64>, default: i64, what: &str| {
            let v = v.unwrap_or(default);
            if v < d.limits.0 || v > d.limits.1 {
                return Err(invalid(
                    name,
                    format!("{what} must be from {} to {}", d.limits.0, d.limits.1),
                ));
            }
            Ok(v as usize)
        };
        if c.stream_check_mode != "realtime" && c.stream_check_mode != "final_packet" {
            return Err(invalid(
                name,
                format!("unknown stream_check_mode {}", c.stream_check_mode),
            ));
        }
        if c.stream_check_cache_size < 1 {
            return Err(invalid(name, "stream_check_cache_size must be >= 1"));
        }
        if c.stream_check_interval < 0.1 {
            return Err(invalid(name, "stream_check_interval must be >= 0.1"));
        }
        if !(200..=599).contains(&c.deny_code) {
            return Err(invalid(name, "deny_code must be from 200 to 599"));
        }
        if c.timeout == 0 {
            return Err(invalid(name, "timeout must be >= 1"));
        }
        if !guard::fail_mode(&c.fail_mode) {
            return Err(invalid(name, format!("unknown fail_mode {}", c.fail_mode)));
        }
        Ok(Policy {
            name,
            check_request: c.check_request,
            check_response: c.check_response,
            roles,
            all: mode == "all",
            request_limit: limit(
                c.request_check_length_limit,
                d.request_limit,
                "request_check_length_limit",
            )?,
            response_limit: limit(
                c.response_check_length_limit,
                d.response_limit,
                "response_check_length_limit",
            )?,
            realtime: c.stream_check_mode == "realtime",
            cache_size: c.stream_check_cache_size as usize,
            interval: c.stream_check_interval,
            deny_code: c.deny_code as u16,
            deny_message: c.deny_message.clone(),
            fail_mode: c.fail_mode.clone(),
        })
    }

    fn unsupported(&self, reason: &str, status: u16, body: &str) -> Outcome {
        match guard::unsupported(&self.fail_mode, self.name, reason, status, body) {
            Some(r) => Outcome::Reply(r),
            None => Outcome::Continue,
        }
    }

    /// The request's text to check (`Ok(None)`: nothing to do), or how the
    /// access phase ends.
    fn request_text(&self, req: &RequestInfo, ctx: &PluginCtx) -> Result<Option<String>, Outcome> {
        if let Some(ct) = req.header("content-type").map(str::to_ascii_lowercase) {
            if !ct.starts_with("application/json") {
                return Err(self.unsupported(
                    &format!("unsupported content-type: {ct}"),
                    400,
                    &format!("unsupported content-type: {ct}, only application/json is supported"),
                ));
            }
        }
        let body = super::json_body(ctx, usize::MAX, 400)
            .map_err(|r| Outcome::Reply(super::text_reply(400, r.body.trim_end())))?
            .0;
        let Some(p) = ctx.ai.as_ref().and_then(|a| a.client_protocol) else {
            return Err(self.unsupported(
                "unsupported protocol: unknown",
                500,
                "unsupported protocol: unknown",
            ));
        };
        if guard::request_content(p, &body).is_none() {
            let why = format!("unsupported protocol: {}", p.name());
            return Err(self.unsupported(&why, 500, &why));
        }
        let system = self.roles.iter().any(|r| r == "system");
        let turn: Vec<String> = self
            .roles
            .iter()
            .filter(|r| *r != "system")
            .cloned()
            .collect();
        let system_texts = guard::system_content(p, &body);
        let turn_texts = guard::turn_content(p, &body, self.all, &turn);
        if (system && system_texts.is_none()) || (!turn.is_empty() && turn_texts.is_none()) {
            return Err(self.unsupported(
                "protocol cannot extract configured request_check_roles",
                500,
                &format!(
                    "protocol {} cannot moderate the configured request_check_roles",
                    p.name()
                ),
            ));
        }
        let mut contents = Vec::new();
        if system {
            contents.extend(system_texts.unwrap_or_default());
        }
        if !turn.is_empty() {
            contents.extend(turn_texts.unwrap_or_default());
        }
        Ok(Some(contents.join(" ")))
    }

    /// A refusal for the access phase, with the stream's content type.
    fn refuse(&self, shape: &Shape, status: u16, body: String) -> Outcome {
        let ct = if shape.stream {
            "text/event-stream"
        } else {
            "application/json"
        };
        Outcome::Reply(Reply {
            status,
            headers: vec![("content-type".into(), ct.into())],
            body,
        })
    }
}

fn client(name: &str, timeout: u64, verify: bool) -> Result<reqwest::Client, BuildError> {
    reqwest::Client::builder()
        .timeout(Duration::from_millis(timeout))
        .danger_accept_invalid_certs(!verify)
        .build()
        .map_err(|e| invalid(name, e))
}

fn picked(ctx: &PluginCtx) -> bool {
    ctx.ai.as_ref().is_some_and(|a| !a.instance.is_empty())
}

fn no_instance(policy: &Policy) -> Outcome {
    policy.unsupported(
        "no ai instance picked (request did not pass through ai-proxy/ai-proxy-multi)",
        500,
        &format!(
            "no ai instance picked, {} plugin must be used with ai-proxy or ai-proxy-multi plugin",
            policy.name
        ),
    )
}

fn risk(ctx: &mut PluginCtx) -> &mut Option<String> {
    &mut ctx.ai.get_or_insert_with(Default::default).risk_level
}

/// The answer's state a filter reads, copied out of the context.
struct Seen {
    stream: bool,
    done: bool,
    ready: bool,
    text: String,
    aborted: bool,
    failed: bool,
    usage: bool,
    seq: u64,
    chunk: String,
}

impl Seen {
    fn of(ctx: &PluginCtx) -> Seen {
        let a = ctx.ai.as_deref();
        Seen {
            stream: a.is_some_and(|a| a.stream),
            done: a.is_some_and(|a| a.done),
            ready: a.is_some_and(|a| a.text_ready),
            text: a.map(|a| a.response_text.clone()).unwrap_or_default(),
            aborted: a.is_some_and(|a| a.aborted),
            failed: a.is_some_and(|a| a.stream_failed),
            usage: a.is_some_and(|a| a.stream_usage),
            seq: a.map_or(0, |a| a.chunk_seq),
            chunk: a.map(|a| a.chunk_texts.concat()).unwrap_or_default(),
        }
    }
}

/// `realtime` mode's batching: the texts not checked yet, and whether to
/// check them now.
#[derive(Default)]
struct Batch {
    cache: String,
    seq: Option<u64>,
    last: Option<Instant>,
}

impl Batch {
    fn due(&mut self, seen: &Seen, size: usize, interval: f64) -> bool {
        if self.seq != Some(seen.seq) {
            self.seq = Some(seen.seq);
            self.cache.push_str(&seen.chunk);
        }
        let now = Instant::now();
        let last = *self.last.get_or_insert(now);
        if self.cache.len() < size
            && now.duration_since(last).as_secs_f64() < interval
            && !seen.done
        {
            return false;
        }
        self.last = Some(now);
        true
    }
}

// ---------------------------------------------------------------- AWS

#[derive(Deserialize, JsonSchema)]
struct Comprehend {
    #[schemars(required)]
    access_key_id: Option<String>,
    #[schemars(required)]
    secret_access_key: Option<String>,
    session_token: Option<String>,
    #[schemars(required)]
    region: Option<String>,
    endpoint: Option<String>,
    #[serde(default = "yes")]
    ssl_verify: bool,
}

#[derive(Deserialize, JsonSchema)]
struct AwsConf {
    #[schemars(required)]
    comprehend: Option<Comprehend>,
    moderation_categories: Option<Map<String, Value>>,
    #[serde(default = "half")]
    moderation_threshold: f64,
    #[serde(flatten)]
    common: CommonConf,
}

fn half() -> f64 {
    0.5
}

const CATEGORIES: [&str; 6] = [
    "PROFANITY",
    "HATE_SPEECH",
    "INSULT",
    "HARASSMENT_OR_ABUSE",
    "SEXUAL",
    "VIOLENCE_OR_THREAT",
];

/// The most bytes of one Comprehend text segment, segments in one call, and
/// bytes in one call.
const MAX_SEGMENTS: usize = 10;
const MAX_CALL_BYTES: usize = 10000;

/// `ai-aws-content-moderation`.
pub struct AwsModeration {
    shared: Arc<AwsShared>,
}

struct AwsShared {
    policy: Policy,
    client: reqwest::Client,
    /// `scheme://host[:port]`, and the host as sent and signed.
    endpoint: String,
    host: String,
    region: String,
    access_key: String,
    secret_key: String,
    token: Option<String>,
    categories: Vec<(String, f64)>,
    threshold: f64,
}

impl AwsModeration {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<AwsConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: AwsConf = crate::plugins::parse(AWS, conf)?;
        let Some(cp) = c.comprehend else {
            return Err(invalid(AWS, "property \"comprehend\" is required"));
        };
        let need = |v: Option<String>, what: &str| {
            v.ok_or_else(|| invalid(AWS, format!("comprehend: property \"{what}\" is required")))
        };
        let access_key = need(cp.access_key_id, "access_key_id")?;
        let secret_key = need(cp.secret_access_key, "secret_access_key")?;
        let region = need(cp.region, "region")?;
        let endpoint = cp
            .endpoint
            .unwrap_or_else(|| format!("https://comprehend.{region}.amazonaws.com"));
        let ep = super::provider::Endpoint::parse(&endpoint).ok_or_else(|| {
            invalid(
                AWS,
                "comprehend.endpoint must start with http:// or https://",
            )
        })?;
        let default_port = if ep.scheme == "https" { 443 } else { 80 };
        let host = if ep.port == default_port {
            ep.host.clone()
        } else {
            format!("{}:{}", ep.host, ep.port)
        };
        let mut categories = Vec::new();
        for (k, v) in c.moderation_categories.unwrap_or_default() {
            if !CATEGORIES.contains(&k.as_str()) {
                return Err(invalid(
                    AWS,
                    format!("moderation_categories: unknown category {k}"),
                ));
            }
            match v.as_f64() {
                Some(t) if (0.0..=1.0).contains(&t) => categories.push((k, t)),
                _ => {
                    return Err(invalid(
                        AWS,
                        format!("moderation_categories.{k} must be from 0 to 1"),
                    ))
                }
            }
        }
        if !(0.0..=1.0).contains(&c.moderation_threshold) {
            return Err(invalid(AWS, "moderation_threshold must be from 0 to 1"));
        }
        let policy = Policy::from_conf(
            AWS,
            &c.common,
            &Defaults {
                roles: &["user", "tool", "system", "assistant"],
                allowed_roles: &["user", "tool", "system", "assistant"],
                mode: "all",
                request_limit: 1000,
                response_limit: 1000,
                limits: (4, 1024),
            },
        )?;
        Ok(AwsModeration {
            shared: Arc::new(AwsShared {
                client: client(AWS, c.common.timeout, cp.ssl_verify)?,
                policy,
                endpoint: format!("{}://{}", ep.scheme, host),
                host,
                region,
                access_key,
                secret_key,
                token: cp.session_token,
                categories,
                threshold: c.moderation_threshold,
            }),
        })
    }
}

/// The end of the segment from `from`: `limit` bytes, moved back to a
/// character boundary when one is near (`segment_end`).
fn segment_end(c: &[u8], from: usize, limit: usize) -> usize {
    let last = from + limit;
    if last >= c.len() {
        return c.len();
    }
    let continuation = |b: u8| (0x80..0xC0).contains(&b);
    let mut cut = last;
    for _ in 0..3 {
        if !continuation(c[cut]) {
            break;
        }
        cut -= 1;
    }
    if cut <= from || continuation(c[cut]) {
        return last;
    }
    cut
}

/// The segments of the next call from `cursor`, and where the one after
/// starts.
fn next_batch(c: &[u8], mut cursor: usize, limit: usize) -> (Vec<String>, usize) {
    let mut segments = Vec::new();
    let mut bytes = 0;
    while cursor < c.len() && segments.len() < MAX_SEGMENTS {
        let stop = segment_end(c, cursor, limit);
        let piece = &c[cursor..stop];
        if !segments.is_empty() && bytes + piece.len() > MAX_CALL_BYTES {
            break;
        }
        segments.push(String::from_utf8_lossy(piece).into_owned());
        bytes += piece.len();
        cursor = stop;
    }
    (segments, cursor)
}

impl AwsShared {
    /// One DetectToxicContent call: why it is refused, if it is.
    async fn detect_batch(
        &self,
        segments: &[String],
        subject: &str,
    ) -> Result<Option<String>, String> {
        let texts: Vec<Value> = segments.iter().map(|t| json!({"Text": t})).collect();
        let body = serde_json::to_vec(&json!({"LanguageCode": "en", "TextSegments": texts}))
            .unwrap_or_default();
        let date = crate::cloud::amz_date(crate::cloud::now_secs());
        let target = "Comprehend_20171127.DetectToxicContent";
        let mut signed: Vec<(&str, &str)> = vec![
            ("content-type", "application/x-amz-json-1.1"),
            ("host", &self.host),
            ("x-amz-date", &date),
            ("x-amz-target", target),
        ];
        if let Some(t) = &self.token {
            signed.push(("x-amz-security-token", t));
        }
        let auth = crate::cloud::sigv4(
            "POST",
            "/",
            "",
            &signed,
            &body,
            (&self.access_key, &self.secret_key),
            (&self.region, "comprehend"),
        );
        let mut rb = self
            .client
            .post(format!("{}/", self.endpoint))
            .header("authorization", auth)
            .body(body);
        for (k, v) in &signed {
            if *k != "host" {
                rb = rb.header(*k, *v);
            }
        }
        let resp = rb
            .send()
            .await
            .map_err(|e| format!("failed to send request to {}: {e}", self.endpoint))?;
        let raw = resp
            .bytes()
            .await
            .map_err(|e| format!("failed to send request to {}: {e}", self.endpoint))?;
        let results = crate::lua::cjson_decode(&raw)
            .and_then(|v| v.get("ResultList").and_then(Value::as_array).cloned())
            .filter(|r| !r.is_empty())
            .ok_or("failed to get moderation results from response")?;
        for result in &results {
            for label in result
                .get("Labels")
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
            {
                let name = label
                    .get("Name")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                let score = label
                    .get("Score")
                    .and_then(Value::as_f64)
                    .unwrap_or_default();
                if let Some((_, t)) = self.categories.iter().find(|(c, _)| c == name) {
                    if score > *t {
                        return Ok(Some(format!("{subject} exceeds {name} threshold")));
                    }
                }
            }
            let toxicity = result
                .get("Toxicity")
                .and_then(Value::as_f64)
                .unwrap_or_default();
            if toxicity > self.threshold {
                return Ok(Some(format!("{subject} exceeds toxicity threshold")));
            }
        }
        Ok(None)
    }

    /// Checks `content` in batches; sets the risk level.
    async fn detect(
        &self,
        ctx: &mut PluginCtx,
        content: &str,
        subject: &str,
        limit: usize,
    ) -> Result<Option<String>, String> {
        let bytes = content.as_bytes();
        let mut cursor = 0;
        while cursor < bytes.len() {
            let (segments, next) = next_batch(bytes, cursor, limit);
            cursor = next;
            if let Some(reason) = self.detect_batch(&segments, subject).await? {
                *risk(ctx) = Some("high".into());
                return Ok(Some(reason));
            }
        }
        let r = risk(ctx);
        if r.as_deref() != Some("high") {
            *r = Some("none".into());
        }
        Ok(None)
    }
}

impl AwsModeration {
    async fn check_request(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let s = &self.shared;
        let policy = &s.policy;
        if !picked(ctx) {
            return no_instance(policy);
        }
        if policy.check_response {
            guard::add(
                ctx,
                Box::new(AwsResponse {
                    shared: s.clone(),
                    scored: false,
                    moderated: false,
                    batch: Batch::default(),
                }),
            );
        }
        if !policy.check_request {
            return Outcome::Continue;
        }
        let content = match policy.request_text(req, ctx) {
            Ok(Some(c)) if !c.is_empty() => c,
            Ok(_) => return Outcome::Continue,
            Err(o) => return o,
        };
        match s
            .detect(ctx, &content, "request body", policy.request_limit)
            .await
        {
            Err(e) => {
                log::error!("{AWS}: {e}");
                Outcome::Reply(super::text_reply(500, &e))
            }
            Ok(Some(reason)) => {
                let shape = Shape::of(ctx);
                let text = policy.deny_message.clone().unwrap_or(reason);
                policy.refuse(&shape, policy.deny_code, shape.deny(&text))
            }
            Ok(None) => Outcome::Continue,
        }
    }
}

struct AwsResponse {
    shared: Arc<AwsShared>,
    scored: bool,
    moderated: bool,
    batch: Batch,
}

impl AwsResponse {
    /// The refusal for `content`, if it is refused.
    async fn moderate(
        &mut self,
        ctx: &mut PluginCtx,
        content: &str,
    ) -> Result<Option<(u16, String)>, String> {
        let s = self.shared.clone();
        if content.is_empty() {
            let r = risk(ctx);
            if r.as_deref() != Some("high") {
                *r = Some("none".into());
            }
            self.scored = true;
            return Ok(None);
        }
        let reason = s
            .detect(ctx, content, "response body", s.policy.response_limit)
            .await
            .inspect_err(|e| log::error!("{AWS}: {e}"))?;
        self.scored = true;
        Ok(reason.map(|r| {
            let text = s.policy.deny_message.clone().unwrap_or(r);
            (s.policy.deny_code, Shape::of(ctx).deny(&text))
        }))
    }

    /// The events of `body` with the risk level, and the last event when
    /// the stream ends without it.
    fn annotate(&self, ctx: &PluginCtx, body: &[u8]) -> Option<String> {
        let a = ctx.ai.as_deref()?;
        let p = a.client_protocol?;
        if !matches!(
            guard::helpers(p),
            Protocol::OpenaiChat | Protocol::AnthropicMessages | Protocol::OpenaiResponses
        ) {
            return None;
        }
        if !self.scored {
            log::warn!("{AWS}: response was not scored, streaming without a risk_level annotation");
        }
        let mut out = String::new();
        let mut done = false;
        for mut e in guard::sse_decode(body) {
            if self.scored && guard::is_data_event(p, &e) {
                match serde_json::from_str::<Value>(&e.data) {
                    Ok(Value::Object(mut o)) => {
                        if let Some(r) = &a.risk_level {
                            o.insert("risk_level".into(), Value::String(r.clone()));
                        }
                        e.data = crate::lua::cjson_encode(&Value::Object(o));
                    }
                    _ => log::warn!("{AWS}: failed to decode SSE data as object: {}", e.data),
                }
            }
            done |= guard::is_done_event(p, &e);
            out.push_str(&guard::sse_encode(&e));
        }
        if !done && a.done && !a.aborted {
            out.push_str(&guard::done_event(p).unwrap_or_default());
        }
        Some(out)
    }
}

impl ResponseGuard for AwsResponse {
    fn filter<'a>(
        &'a mut self,
        ctx: &'a mut PluginCtx,
        status: u16,
        body: &'a [u8],
    ) -> GuardFuture<'a> {
        Box::pin(async move {
            if status >= 400 {
                return Verdict::Pass;
            }
            let seen = Seen::of(ctx);
            let policy = &self.shared.clone().policy;
            if !seen.stream {
                return match self.moderate(ctx, &seen.text).await {
                    Err(e) => Verdict::Stop(Some(500), e.into_bytes()),
                    Ok(Some((code, body))) => Verdict::Stop(Some(code), body.into_bytes()),
                    Ok(None) => Verdict::Pass,
                };
            }
            if !policy.realtime {
                if !seen.ready {
                    return Verdict::Pass;
                }
                if !self.moderated {
                    self.moderated = true;
                    let _ = self.moderate(ctx, &seen.text).await;
                }
                return match self.annotate(ctx, body) {
                    Some(b) => Verdict::Replace(b.into_bytes()),
                    None => Verdict::Pass,
                };
            }
            if !self.batch.due(&seen, policy.cache_size, policy.interval) {
                return Verdict::Pass;
            }
            let cache = self.batch.cache.clone();
            if let Ok(Some((_, message))) = self.moderate(ctx, &cache).await {
                return Verdict::Stop(None, message.into_bytes());
            }
            self.batch.cache.clear();
            Verdict::Pass
        })
    }
}

// ---------------------------------------------------------------- Aliyun

#[derive(Deserialize, JsonSchema)]
struct AliyunConf {
    #[schemars(required, length(min = 1))]
    endpoint: Option<String>,
    #[schemars(required, length(min = 1))]
    region_id: Option<String>,
    #[schemars(required, length(min = 1))]
    access_key_id: Option<String>,
    #[schemars(required, length(min = 1))]
    access_key_secret: Option<String>,
    #[schemars(length(min = 1))]
    request_check_service: Option<String>,
    #[schemars(length(min = 1))]
    response_check_service: Option<String>,
    #[schemars(extend("enum" = ["none", "low", "medium", "high", "max"], "default" = "high"))]
    risk_level_bar: Option<String>,
    #[serde(flatten)]
    common: CommonConf,
}

fn risk_rank(level: &str) -> i32 {
    match level {
        "max" => 4,
        "high" => 3,
        "medium" => 2,
        "low" => 1,
        "none" => 0,
        _ => -1,
    }
}

/// `ai-aliyun-content-moderation`.
pub struct AliyunModeration {
    shared: Arc<AliyunShared>,
}

struct AliyunShared {
    policy: Policy,
    client: reqwest::Client,
    url: String,
    region: String,
    access_key: String,
    secret: String,
    request_service: String,
    response_service: String,
    bar: i32,
}

const DEFAULT_DENY: &str = "Your request violate our content policy.";

impl AliyunModeration {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<AliyunConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: AliyunConf = crate::plugins::parse(ALIYUN, conf)?;
        let need = |v: Option<String>, what: &str| match v {
            None => Err(invalid(ALIYUN, format!("property \"{what}\" is required"))),
            Some(s) if s.is_empty() => Err(invalid(ALIYUN, format!("{what}: string too short"))),
            Some(s) => Ok(s),
        };
        let endpoint = need(c.endpoint, "endpoint")?;
        let region = need(c.region_id, "region_id")?;
        let access_key = need(c.access_key_id, "access_key_id")?;
        let secret = need(c.access_key_secret, "access_key_secret")?;
        let ep = super::provider::Endpoint::parse(&endpoint)
            .ok_or_else(|| invalid(ALIYUN, format!("invalid endpoint {endpoint}")))?;
        let bar = c.risk_level_bar.unwrap_or_else(|| "high".into());
        if !["none", "low", "medium", "high", "max"].contains(&bar.as_str()) {
            return Err(invalid(ALIYUN, format!("unknown risk_level_bar {bar}")));
        }
        let service = |v: Option<String>, default: &str, what: &str| match v {
            Some(s) if s.is_empty() => Err(invalid(ALIYUN, format!("{what}: string too short"))),
            Some(s) => Ok(s),
            None => Ok(default.to_string()),
        };
        let policy = Policy::from_conf(
            ALIYUN,
            &c.common,
            &Defaults {
                roles: &["user"],
                allowed_roles: &["user", "tool", "system"],
                mode: "last",
                request_limit: 2000,
                response_limit: 5000,
                limits: (1, i64::MAX),
            },
        )?;
        Ok(AliyunModeration {
            shared: Arc::new(AliyunShared {
                client: client(ALIYUN, c.common.timeout, c.common.ssl_verify)?,
                policy,
                url: format!("{}://{}:{}/", ep.scheme, ep.host, ep.port),
                region,
                access_key,
                secret,
                request_service: service(
                    c.request_check_service,
                    "llm_query_moderation",
                    "request_check_service",
                )?,
                response_service: service(
                    c.response_check_service,
                    "llm_response_moderation",
                    "response_check_service",
                )?,
                bar: risk_rank(&bar),
            }),
        })
    }
}

/// `HMAC-SHA1(secret&, POST&%2F&escaped canonical query)`, base64.
fn aliyun_sign(params: &[(String, String)], secret: &str) -> String {
    use super::provider::escape;
    let mut pairs: Vec<String> = params
        .iter()
        .map(|(k, v)| format!("{}={}", escape(k), escape(v)))
        .collect();
    pairs.sort();
    let to_sign = format!("POST&%2F&{}", escape(&pairs.join("&")));
    let sign = || -> Result<Vec<u8>, openssl::error::ErrorStack> {
        let key = openssl::pkey::PKey::hmac(format!("{secret}&").as_bytes())?;
        let mut signer = openssl::sign::Signer::new(openssl::hash::MessageDigest::sha1(), &key)?;
        signer.update(to_sign.as_bytes())?;
        signer.sign_to_vec()
    };
    use base64::Engine;
    base64::engine::general_purpose::STANDARD.encode(sign().unwrap_or_default())
}

fn utc_timestamp() -> String {
    let (y, mo, d, h, mi, s) = crate::plugins::observability::civil(crate::cloud::now_secs());
    format!("{y:04}-{mo:02}-{d:02}T{h:02}:{mi:02}:{s:02}Z")
}

impl AliyunShared {
    /// One TextModerationPlus call: `Some(advice)` when the text reaches the
    /// risk bar. Sets the risk level.
    async fn check_one(
        &self,
        ctx: &mut PluginCtx,
        session: &str,
        content: &str,
        service: &str,
    ) -> Result<Option<Option<String>>, String> {
        if content.trim().is_empty() {
            return Ok(None);
        }
        let mut params: Vec<(String, String)> = [
            ("AccessKeyId", self.access_key.clone()),
            ("Action", "TextModerationPlus".into()),
            ("Format", "JSON".into()),
            ("RegionId", self.region.clone()),
            ("Service", service.into()),
            (
                "ServiceParameters",
                crate::lua::cjson_encode(&json!({"sessionId": session, "content": content})),
            ),
            ("SignatureMethod", "HMAC-SHA1".into()),
            (
                "SignatureNonce",
                crate::plugins::transform::request_id::uuid_v4(),
            ),
            ("SignatureVersion", "1.0".into()),
            ("Timestamp", utc_timestamp()),
            ("Version", "2022-03-02".into()),
        ]
        .into_iter()
        .map(|(k, v)| (k.to_string(), v))
        .collect();
        let signature = aliyun_sign(&params, &self.secret);
        params.push(("Signature".into(), signature));
        let body = params
            .iter()
            .map(|(k, v)| {
                format!(
                    "{}={}",
                    super::provider::escape(k),
                    super::provider::escape(v)
                )
            })
            .collect::<Vec<_>>()
            .join("&");
        let resp = self
            .client
            .post(&self.url)
            .header("content-type", "application/x-www-form-urlencoded")
            .body(body)
            .send()
            .await
            .map_err(|e| format!("failed to request: {e}"))?;
        let status = resp.status().as_u16();
        let request_id = resp
            .headers()
            .get("x-acs-request-id")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
            .to_string();
        let raw = resp
            .bytes()
            .await
            .map_err(|e| format!("failed to read response body: {e}"))?;
        let raw_text = String::from_utf8_lossy(&raw);
        if status != 200 {
            return Err(format!("failed to request aliyun text moderation service, status: {status}, x-acs-request-id: {request_id}, body: {raw_text}"));
        }
        let v = crate::lua::cjson_decode(&raw).ok_or_else(|| {
            format!("failed to decode response, , x-acs-request-id: {request_id}, err invalid JSON, body: {raw_text}")
        })?;
        let Some(level) = v.pointer("/Data/RiskLevel").and_then(Value::as_str) else {
            return Err(format!("failed to get risk level: {raw_text}"));
        };
        *risk(ctx) = Some(level.to_string());
        if risk_rank(level) < self.bar {
            return Ok(None);
        }
        Ok(Some(
            v.pointer("/Data/Advice/0/Answer")
                .and_then(Value::as_str)
                .map(str::to_string),
        ))
    }

    /// Checks `content` in pieces of `limit` characters: the refusal's
    /// status, body and text, if refused.
    async fn moderate(
        &self,
        ctx: &mut PluginCtx,
        session: &str,
        content: &str,
        limit: usize,
        service: &str,
    ) -> Option<(u16, String, String)> {
        if content.is_empty() {
            return None;
        }
        let pieces: Vec<&str> = if content.len() <= limit {
            vec![content]
        } else {
            let mut out = Vec::new();
            let mut start = 0;
            for (n, (i, _)) in content.char_indices().enumerate() {
                if n > 0 && n % limit == 0 {
                    out.push(&content[start..i]);
                    start = i;
                }
            }
            out.push(&content[start..]);
            out
        };
        for piece in pieces {
            match self.check_one(ctx, session, piece, service).await {
                Ok(Some(advice)) => {
                    let text = self
                        .policy
                        .deny_message
                        .clone()
                        .or(advice)
                        .unwrap_or_else(|| DEFAULT_DENY.into());
                    let shape = Shape::of(ctx);
                    return Some((self.policy.deny_code, shape.deny(&text), text));
                }
                Ok(None) => {}
                Err(e) => log::error!("{ALIYUN}: failed to check content: {e}"),
            }
        }
        None
    }
}

impl AliyunModeration {
    async fn check_request(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let s = &self.shared;
        let policy = &s.policy;
        if !picked(ctx) {
            return no_instance(policy);
        }
        let session = crate::plugins::transform::request_id::uuid_v4();
        if policy.check_response {
            guard::add(
                ctx,
                Box::new(AliyunResponse {
                    shared: s.clone(),
                    session: session.clone(),
                    moderated: false,
                    deny_text: String::new(),
                    done_sent: false,
                    delta: None,
                    batch: Batch::default(),
                }),
            );
        }
        if !policy.check_request {
            return Outcome::Continue;
        }
        let content = match policy.request_text(req, ctx) {
            Ok(c) => c.unwrap_or_default(),
            Err(o) => return o,
        };
        match s
            .moderate(
                ctx,
                &session,
                &content,
                policy.request_limit,
                &s.request_service,
            )
            .await
        {
            Some((code, body, _)) => policy.refuse(&Shape::of(ctx), code, body),
            None => Outcome::Continue,
        }
    }
}

struct AliyunResponse {
    shared: Arc<AliyunShared>,
    session: String,
    moderated: bool,
    deny_text: String,
    done_sent: bool,
    delta: Option<Value>,
    batch: Batch,
}

impl AliyunResponse {
    /// `final_packet`: the events of `body` with the risk level, and a last
    /// event carrying it when the provider sent no usage.
    fn annotate(&mut self, ctx: &PluginCtx, seen: &Seen, body: &[u8]) -> Option<String> {
        let a = ctx.ai.as_deref()?;
        let p = a.client_protocol?;
        let level = a.risk_level.clone()?;
        let mut events = guard::sse_decode(body);
        for e in events.iter_mut() {
            if !guard::is_data_event(p, e) {
                continue;
            }
            let Ok(Value::Object(mut o)) = serde_json::from_str::<Value>(&e.data) else {
                log::warn!("{ALIYUN}: failed to decode SSE data");
                continue;
            };
            o.insert("risk_level".into(), Value::String(level.clone()));
            o.insert("deny_message".into(), Value::String(self.deny_text.clone()));
            if !seen.usage && e.kind == "message_delta" {
                if let Some(d) = o.get("delta").filter(|d| d.is_object() || d.is_array()) {
                    self.delta = Some(d.clone());
                }
            }
            e.data = crate::lua::cjson_encode(&Value::Object(o));
        }
        let mut raw: Vec<String> = Vec::new();
        let mut done_index = None;
        for e in &events {
            if guard::is_done_event(p, e) {
                done_index = Some(raw.len());
            }
            raw.push(guard::sse_encode(e));
        }
        let eof = seen.done && body.is_empty();
        let marker = guard::moderation_event(
            p,
            &level,
            &self.deny_text,
            Shape::of(ctx).model.as_deref(),
            self.delta.as_ref().unwrap_or(&json!({})),
        );
        if let Some(m) = &marker {
            if !seen.usage && (done_index.is_some() || eof) {
                raw.insert(done_index.unwrap_or(raw.len()), guard::sse_encode(m));
            }
            if done_index.is_none() && eof {
                raw.push(guard::done_event(p).unwrap_or_default() + "\n\n");
            }
        }
        self.done_sent = done_index.is_some() || eof;
        Some(raw.concat())
    }
}

impl ResponseGuard for AliyunResponse {
    fn filter<'a>(
        &'a mut self,
        ctx: &'a mut PluginCtx,
        status: u16,
        body: &'a [u8],
    ) -> GuardFuture<'a> {
        Box::pin(async move {
            if status >= 400 {
                return Verdict::Pass;
            }
            let s = self.shared.clone();
            let policy = &s.policy;
            let seen = Seen::of(ctx);
            if !seen.stream {
                return match s
                    .moderate(
                        ctx,
                        &self.session,
                        &seen.text,
                        policy.response_limit,
                        &s.response_service,
                    )
                    .await
                {
                    Some((code, body, _)) => Verdict::Stop(Some(code), body.into_bytes()),
                    None => Verdict::Pass,
                };
            }
            if !policy.realtime {
                if !seen.ready
                    || seen.text.is_empty()
                    || seen.aborted
                    || seen.failed
                    || self.done_sent
                {
                    return Verdict::Pass;
                }
                if !self.moderated {
                    *risk(ctx) = None;
                    let refused = s
                        .moderate(
                            ctx,
                            &self.session,
                            &seen.text,
                            policy.response_limit,
                            &s.response_service,
                        )
                        .await;
                    self.deny_text = refused.map(|(_, _, t)| t).unwrap_or_default();
                    self.moderated = true;
                }
                return match self.annotate(ctx, &seen, body) {
                    Some(b) => Verdict::Replace(b.into_bytes()),
                    None => Verdict::Pass,
                };
            }
            if !self.batch.due(&seen, policy.cache_size, policy.interval) {
                return Verdict::Pass;
            }
            let cache = self.batch.cache.clone();
            if let Some((_, message, _)) = s
                .moderate(
                    ctx,
                    &self.session,
                    &cache,
                    policy.response_limit,
                    &s.response_service,
                )
                .await
            {
                return Verdict::Stop(None, message.into_bytes());
            }
            self.batch.cache.clear();
            Verdict::Pass
        })
    }
}

macro_rules! io_plugin {
    ($t:ty, $name:expr, $priority:expr) => {
        impl Plugin for $t {
            fn name(&self) -> &'static str {
                $name
            }
            fn priority(&self) -> i32 {
                $priority
            }
            fn is_io(&self) -> bool {
                true
            }
            fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
                Outcome::Continue
            }
            fn access_io<'a>(
                &'a self,
                req: &'a RequestInfo<'a>,
                ctx: &'a mut PluginCtx,
                _: &'a Consumers,
            ) -> IoFuture<'a> {
                Box::pin(self.check_request(req, ctx))
            }
        }
    };
}

io_plugin!(AwsModeration, AWS, 1031);
io_plugin!(AliyunModeration, ALIYUN, 1029);

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req, Seen};

    fn body_of(raw: &str) -> &str {
        raw.split("\r\n\r\n").nth(1).unwrap_or_default()
    }

    /// A stand-in Comprehend: toxic when a segment says "toxic", an
    /// insult when it says "insult".
    fn comprehend() -> (String, Seen) {
        http_server(|raw| {
            let req: Value = serde_json::from_str(body_of(raw)).unwrap_or_default();
            let results: Vec<Value> = req["TextSegments"].as_array().cloned().unwrap_or_default()
                .iter()
                .map(|s| {
                    let t = s["Text"].as_str().unwrap_or_default();
                    json!({
                        "Toxicity": if t.contains("toxic") { 0.9 } else { 0.1 },
                        "Labels": [{"Name": "INSULT", "Score": if t.contains("insult") { 0.8 } else { 0.05 }}],
                    })
                })
                .collect();
            http_response(
                200,
                &[("content-type", "application/x-amz-json-1.1")],
                &json!({"ResultList": results}).to_string(),
            )
        })
    }

    fn chat_ctx(messages: Value, stream: bool) -> PluginCtx {
        let body = json!({"model": "m", "stream": stream, "messages": messages}).to_string();
        let mut ctx = PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: bytes::Bytes::from(body.clone()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        };
        let a = ctx.ai.get_or_insert_with(Default::default);
        a.instance = "ai-proxy-openai".into();
        a.client_protocol = Some(Protocol::OpenaiChat);
        a.stream = stream;
        a.request_model = "m".into();
        ctx
    }

    fn user(text: &str) -> Value {
        json!([{"role": "user", "content": text}])
    }

    fn access(p: &dyn Plugin, ctx: &mut PluginCtx) -> Outcome {
        let req = Req::get("/chat")
            .method("POST")
            .header("content-type", "application/json");
        block_on(async { p.access_io(&req.info(), ctx, &Consumers::default()).await })
    }

    fn aws(addr: &str, extra: Value) -> AwsModeration {
        let mut conf = json!({"comprehend": {"access_key_id": "AK", "secret_access_key": "SK",
            "region": "us-east-1", "endpoint": format!("http://{addr}")}});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        AwsModeration::from_conf(&conf).unwrap()
    }

    fn content(ctx: &PluginCtx) -> String {
        ctx.ai
            .as_ref()
            .unwrap()
            .risk_level
            .clone()
            .unwrap_or_default()
    }

    #[test]
    fn comprehend_refuses_toxic_prompts() {
        let (addr, seen) = comprehend();
        let p = aws(&addr, json!({}));
        let mut ctx = chat_ctx(user("hello"), false);
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        assert_eq!(content(&ctx), "none");
        let mut ctx = chat_ctx(user("you toxic thing"), false);
        let Outcome::Reply(r) = access(&p, &mut ctx) else {
            panic!()
        };
        assert_eq!(r.status, 200);
        let v: Value = serde_json::from_str(&r.body).unwrap();
        assert_eq!(
            v["choices"][0]["message"]["content"],
            "request body exceeds toxicity threshold"
        );
        assert_eq!(content(&ctx), "high");
        let sent = seen.lock().unwrap()[1].to_ascii_lowercase();
        assert!(
            sent.contains("x-amz-target: comprehend_20171127.detecttoxiccontent"),
            "{sent}"
        );
        assert!(
            sent.contains("authorization: aws4-hmac-sha256 credential=ak/"),
            "{sent}"
        );
        assert!(
            sent.contains("/us-east-1/comprehend/aws4_request"),
            "{sent}"
        );
        let sent: Value = serde_json::from_str(body_of(&seen.lock().unwrap()[1])).unwrap();
        assert_eq!(
            sent,
            json!({"LanguageCode": "en", "TextSegments": [{"Text": "you toxic thing"}]})
        );
    }

    #[test]
    fn comprehend_categories_roles_and_segments() {
        let (addr, seen) = comprehend();
        let p = aws(
            &addr,
            json!({"moderation_categories": {"INSULT": 0.5}, "deny_message": "no",
            "deny_code": 403, "request_check_roles": ["user"], "request_check_mode": "last"}),
        );
        let msgs = json!([{"role": "system", "content": "toxic system"}, {"role": "user", "content": "an insult"}]);
        let Outcome::Reply(r) = access(&p, &mut chat_ctx(msgs.clone(), false)) else {
            panic!()
        };
        assert_eq!(r.status, 403);
        assert!(r.body.contains("\"no\""));
        let sent: Value = serde_json::from_str(body_of(&seen.lock().unwrap()[0])).unwrap();
        assert_eq!(sent["TextSegments"], json!([{"Text": "an insult"}]));
        let p = aws(
            &addr,
            json!({"request_check_roles": ["user"], "request_check_length_limit": 4}),
        );
        assert_eq!(access(&p, &mut chat_ctx(msgs, false)), Outcome::Continue);
        let sent: Value = serde_json::from_str(body_of(&seen.lock().unwrap()[1])).unwrap();
        let texts: Vec<&str> = sent["TextSegments"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| s["Text"].as_str().unwrap())
            .collect();
        assert_eq!(texts, ["an i", "nsul", "t"]);
    }

    #[test]
    fn comprehend_checks_answers_whole_and_streamed() {
        let (addr, _) = comprehend();
        let p = aws(
            &addr,
            json!({"check_request": false, "check_response": true}),
        );
        let mut ctx = chat_ctx(user("x"), false);
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        let a = ctx.ai.as_mut().unwrap();
        a.response_text = "toxic answer".into();
        a.text_ready = true;
        let f = block_on(guard::run(&mut ctx, 200, b"{}".to_vec()));
        assert_eq!(f.stop, Some(Some(200)));
        assert!(String::from_utf8(f.body)
            .unwrap()
            .contains("response body exceeds toxicity threshold"));

        // final_packet: the events after the text is known carry the risk level
        let mut ctx = chat_ctx(user("x"), true);
        access(&p, &mut ctx);
        let f = block_on(guard::run(&mut ctx, 200, b"data: {\"a\":1}\n\n".to_vec()));
        assert_eq!(f.body, b"data: {\"a\":1}\n\n".to_vec());
        let a = ctx.ai.as_mut().unwrap();
        a.response_text = "fine".into();
        a.text_ready = true;
        a.done = true;
        let f = block_on(guard::run(&mut ctx, 200, b"data: {\"b\":2}\n\n".to_vec()));
        assert_eq!(
            String::from_utf8(f.body).unwrap(),
            "data: {\"b\":2,\"risk_level\":\"none\"}\n\ndata: [DONE]"
        );

        // realtime: a toxic batch ends the stream with a refusal
        let p = aws(
            &addr,
            json!({"check_request": false, "check_response": true,
            "stream_check_mode": "realtime", "stream_check_cache_size": 5}),
        );
        let mut ctx = chat_ctx(user("x"), true);
        access(&p, &mut ctx);
        let a = ctx.ai.as_mut().unwrap();
        a.chunk_seq = 1;
        a.chunk_texts = vec!["so toxic".into()];
        let f = block_on(guard::run(&mut ctx, 200, b"data: {}\n\n".to_vec()));
        assert_eq!(f.stop, Some(None));
        assert!(String::from_utf8(f.body).unwrap().ends_with("data: [DONE]"));
    }

    #[test]
    fn comprehend_failures_and_unsupported_requests() {
        let p = aws("127.0.0.1:9", json!({}));
        let Outcome::Reply(r) = access(&p, &mut chat_ctx(user("hello"), false)) else {
            panic!()
        };
        assert_eq!(r.status, 500);
        assert!(
            r.body
                .starts_with("failed to send request to http://127.0.0.1"),
            "{}",
            r.body
        );
        let strict = aws("127.0.0.1:9", json!({"fail_mode": "error"}));
        let mut ctx = chat_ctx(user("x"), false);
        ctx.ai.as_mut().unwrap().client_protocol = Some(Protocol::Passthrough);
        let Outcome::Reply(r) = access(&strict, &mut ctx) else {
            panic!()
        };
        assert_eq!(
            (r.status, r.body.as_str()),
            (
                500,
                "protocol passthrough cannot moderate the configured request_check_roles"
            )
        );
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        assert!(matches!(
            AwsModeration::from_conf(&json!({"comprehend": {"region": "x"}})),
            Err(BuildError::Invalid(_))
        ));
        assert!(matches!(
            AwsModeration::from_conf(
                &json!({"comprehend": {"access_key_id": "a", "secret_access_key": "s", "region": "r"},
            "moderation_categories": {"NOPE": 0.5}})
            ),
            Err(BuildError::Invalid(_))
        ));
    }

    /// The signature an Aliyun request should carry.
    fn aliyun_signature(params: &[(String, String)], secret: &str) -> String {
        let enc = |s: &str| crate::plugins::ai::provider::escape(s);
        let mut pairs: Vec<String> = params
            .iter()
            .filter(|(k, _)| k != "Signature")
            .map(|(k, v)| format!("{}={}", enc(k), enc(v)))
            .collect();
        pairs.sort();
        let to_sign = format!("POST&%2F&{}", enc(&pairs.join("&")));
        let key = openssl::pkey::PKey::hmac(format!("{secret}&").as_bytes()).unwrap();
        let mut signer =
            openssl::sign::Signer::new(openssl::hash::MessageDigest::sha1(), &key).unwrap();
        signer.update(to_sign.as_bytes()).unwrap();
        base64::Engine::encode(
            &base64::engine::general_purpose::STANDARD,
            signer.sign_to_vec().unwrap(),
        )
    }

    fn form(body: &str) -> Vec<(String, String)> {
        crate::plugins::ai::provider::decode_args(body)
            .into_iter()
            .map(|(k, v)| (k, v.unwrap_or_default()))
            .collect()
    }

    /// A stand-in Aliyun: checks the signature; "bad" is high risk, "meh"
    /// low.
    fn aliyun_server() -> (String, Seen) {
        http_server(|raw| {
            let params = form(body_of(raw));
            let get = |k: &str| {
                params
                    .iter()
                    .find(|(p, _)| p == k)
                    .map(|(_, v)| v.clone())
                    .unwrap_or_default()
            };
            if get("Signature") != aliyun_signature(&params, "SEC") {
                return http_response(
                    400,
                    &[("x-acs-request-id", "r1")],
                    "{\"Code\":\"SignatureDoesNotMatch\"}",
                );
            }
            let sp: Value = serde_json::from_str(&get("ServiceParameters")).unwrap();
            let text = sp["content"].as_str().unwrap_or_default();
            let level = if text.contains("bad") {
                "high"
            } else if text.contains("meh") {
                "low"
            } else {
                "none"
            };
            http_response(200, &[("content-type", "application/json")], &json!({
                "Code": 200,
                "Data": {"RiskLevel": level, "Advice": [{"Answer": format!("advice for {}", get("Service"))}]},
            }).to_string())
        })
    }

    fn aliyun(addr: &str, extra: Value) -> AliyunModeration {
        let mut conf = json!({"endpoint": format!("http://{addr}"), "region_id": "cn-shanghai",
            "access_key_id": "AK", "access_key_secret": "SEC"});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        AliyunModeration::from_conf(&conf).unwrap()
    }

    #[test]
    fn aliyun_refuses_with_its_advice() {
        let (addr, seen) = aliyun_server();
        let p = aliyun(&addr, json!({}));
        let mut ctx = chat_ctx(user("meh"), false);
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        assert_eq!(content(&ctx), "low");
        let Outcome::Reply(r) = access(&p, &mut chat_ctx(user("so bad"), false)) else {
            panic!()
        };
        let v: Value = serde_json::from_str(&r.body).unwrap();
        assert_eq!(
            v["choices"][0]["message"]["content"],
            "advice for llm_query_moderation"
        );
        let params = form(body_of(&seen.lock().unwrap()[1]));
        let get = |k: &str| {
            params
                .iter()
                .find(|(p, _)| p == k)
                .map(|(_, v)| v.clone())
                .unwrap()
        };
        assert_eq!(get("Action"), "TextModerationPlus");
        assert_eq!(get("RegionId"), "cn-shanghai");
        let strict = aliyun(
            &addr,
            json!({"risk_level_bar": "low", "deny_message": "nope"}),
        );
        let Outcome::Reply(r) = access(&strict, &mut chat_ctx(user("meh"), false)) else {
            panic!()
        };
        assert!(r.body.contains("\"nope\""));
        // the last block of user messages only, by default
        let msgs = json!([{"role": "user", "content": "bad"}, {"role": "assistant", "content": "a"}, {"role": "user", "content": "fine"}]);
        assert_eq!(access(&p, &mut chat_ctx(msgs, false)), Outcome::Continue);
    }

    #[test]
    fn aliyun_marks_streams_at_the_end() {
        let (addr, _) = aliyun_server();
        let p = aliyun(
            &addr,
            json!({"check_request": false, "check_response": true}),
        );
        let mut ctx = chat_ctx(user("x"), true);
        access(&p, &mut ctx);
        let a = ctx.ai.as_mut().unwrap();
        a.response_text = "bad".into();
        a.text_ready = true;
        a.done = true;
        let f = block_on(guard::run(
            &mut ctx,
            200,
            b"data: {\"c\":1}\n\ndata: [DONE]\n\n".to_vec(),
        ));
        let out = String::from_utf8(f.body).unwrap();
        let events = guard::sse_decode(out.as_bytes());
        assert_eq!(events.len(), 3, "{out}");
        let first: Value = serde_json::from_str(&events[0].data).unwrap();
        assert_eq!(
            (first["risk_level"].as_str(), first["deny_message"].as_str()),
            (Some("high"), Some("advice for llm_response_moderation"))
        );
        let marker: Value = serde_json::from_str(&events[1].data).unwrap();
        assert_eq!(marker["risk_level"], "high");
        assert_eq!(events[2].data, "[DONE]");
        let f = block_on(guard::run(&mut ctx, 200, Vec::new()));
        assert!(f.body.is_empty());
    }

    #[test]
    fn aliyun_splits_long_text_by_characters() {
        let (addr, seen) = aliyun_server();
        let p = aliyun(&addr, json!({"request_check_length_limit": 2}));
        assert_eq!(
            access(&p, &mut chat_ctx(user("çãõ"), false)),
            Outcome::Continue
        );
        let contents: Vec<String> = seen
            .lock()
            .unwrap()
            .iter()
            .map(|raw| {
                let params = form(body_of(raw));
                let sp = &params
                    .iter()
                    .find(|(k, _)| k == "ServiceParameters")
                    .unwrap()
                    .1;
                serde_json::from_str::<Value>(sp).unwrap()["content"]
                    .as_str()
                    .unwrap()
                    .to_string()
            })
            .collect();
        assert_eq!(contents, ["çã", "õ"]);
    }
}
