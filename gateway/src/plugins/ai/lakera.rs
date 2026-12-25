// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-lakera-guard`: Lakera Guard scans prompts (and, if asked, answers)
//! for prompt injection, jailbreaks, personal data and the like, with the
//! detectors of a Lakera project. A flagged message is refused with an
//! answer shaped as the client's protocol (status 200 by default, so SDKs
//! read it as the model's reply), or only logged in `alert` mode.

use super::guard::{self, GuardFuture, ResponseGuard, Shape, Verdict};
use super::Protocol;
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Value};
use std::sync::Arc;
use std::time::Duration;

pub const NAME: &str = "ai-lakera-guard";

fn endpoint() -> String {
    "https://api.lakera.ai/v2/guard".into()
}
fn input() -> String {
    "input".into()
}
fn block() -> String {
    "block".into()
}
fn skip() -> String {
    "skip".into()
}
fn timeout() -> u64 {
    5000
}
fn yes() -> bool {
    true
}
fn ok() -> i64 {
    200
}
fn request_message() -> String {
    "Request blocked by Lakera Guard".into()
}
fn response_message() -> String {
    "Response blocked by Lakera Guard".into()
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(required, length(min = 1))]
    api_key: Option<String>,
    #[serde(default = "endpoint")]
    lakera_endpoint: String,
    project_id: Option<String>,
    #[serde(default = "input")]
    #[schemars(extend("enum" = ["input", "output", "both"]))]
    direction: String,
    #[serde(default = "block")]
    #[schemars(extend("enum" = ["block", "alert"]))]
    action: String,
    #[serde(default)]
    fail_open: bool,
    #[serde(default = "skip")]
    #[schemars(extend("enum" = ["skip", "warn", "error"]))]
    fail_mode: String,
    #[serde(default = "timeout")]
    timeout: u64,
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[serde(default)]
    reveal_failure_categories: bool,
    #[serde(default = "ok")]
    #[schemars(range(min = 200, max = 599))]
    deny_code: i64,
    #[serde(default = "request_message")]
    request_failure_message: String,
    #[serde(default = "response_message")]
    response_failure_message: String,
}

/// `ai-lakera-guard`.
pub struct LakeraGuard {
    shared: Arc<Shared>,
}

struct Shared {
    client: reqwest::Client,
    api_key: String,
    endpoint: String,
    project_id: Option<String>,
    direction: String,
    alert: bool,
    fail_open: bool,
    fail_mode: String,
    reveal: bool,
    deny_code: u16,
    request_message: String,
    response_message: String,
}

/// Lakera's verdict.
struct Scan {
    flagged: bool,
    breakdown: Vec<Value>,
    request_uuid: String,
}

impl LakeraGuard {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        let api_key = match c.api_key {
            None => return Err(invalid(NAME, "property \"api_key\" is required")),
            Some(k) if k.is_empty() => return Err(invalid(NAME, "api_key: string too short")),
            Some(k) => k,
        };
        if !(c.lakera_endpoint.starts_with("http://") || c.lakera_endpoint.starts_with("https://"))
        {
            return Err(invalid(
                NAME,
                "lakera_endpoint must start with http:// or https://",
            ));
        }
        if !["input", "output", "both"].contains(&c.direction.as_str()) {
            return Err(invalid(NAME, format!("unknown direction {}", c.direction)));
        }
        if !["block", "alert"].contains(&c.action.as_str()) {
            return Err(invalid(NAME, format!("unknown action {}", c.action)));
        }
        if !guard::fail_mode(&c.fail_mode) {
            return Err(invalid(NAME, format!("unknown fail_mode {}", c.fail_mode)));
        }
        if !(200..=599).contains(&c.deny_code) {
            return Err(invalid(NAME, "deny_code must be from 200 to 599"));
        }
        if c.timeout == 0 {
            return Err(invalid(NAME, "timeout must be >= 1"));
        }
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(c.timeout))
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(LakeraGuard {
            shared: Arc::new(Shared {
                client,
                api_key,
                endpoint: c.lakera_endpoint,
                project_id: c.project_id,
                direction: c.direction,
                alert: c.action == "alert",
                fail_open: c.fail_open,
                fail_mode: c.fail_mode,
                reveal: c.reveal_failure_categories,
                deny_code: c.deny_code as u16,
                request_message: c.request_failure_message,
                response_message: c.response_failure_message,
            }),
        })
    }
}

impl Shared {
    async fn scan(&self, messages: &[Value]) -> Result<Scan, String> {
        let mut body = json!({"messages": messages, "breakdown": true});
        if let Some(p) = &self.project_id {
            body["project_id"] = json!(p);
        }
        let resp = self
            .client
            .post(&self.endpoint)
            .header("content-type", "application/json")
            .header("authorization", format!("Bearer {}", self.api_key))
            .body(crate::lua::cjson_encode(&body))
            .send()
            .await
            .map_err(|e| format!("failed to request Lakera Guard: {e}"))?;
        let status = resp.status().as_u16();
        if status != 200 {
            return Err(format!("Lakera Guard returned status {status}"));
        }
        let raw = resp
            .bytes()
            .await
            .map_err(|e| format!("failed to request Lakera Guard: {e}"))?;
        let data = crate::lua::cjson_decode(&raw)
            .ok_or("failed to decode Lakera Guard response: invalid JSON")?;
        let Value::Object(data) = data else {
            return Err("unexpected Lakera Guard response: expected a JSON object".into());
        };
        Ok(Scan {
            flagged: data.get("flagged") == Some(&Value::Bool(true)),
            breakdown: data
                .get("breakdown")
                .and_then(Value::as_array)
                .cloned()
                .unwrap_or_default(),
            request_uuid: data
                .get("metadata")
                .and_then(|m| m.get("request_uuid"))
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
        })
    }

    /// The refusal text, with the detectors that fired when revealed.
    fn deny_text(&self, message: &str, breakdown: &[Value]) -> String {
        let parts: Vec<String> = breakdown
            .iter()
            .filter(|e| e.get("detected").and_then(Value::as_bool) == Some(true))
            .filter_map(|e| {
                let kind = e.get("detector_type")?.as_str()?;
                Some(match e.get("result").and_then(Value::as_str) {
                    Some(r) if !r.is_empty() => format!("{kind} ({r})"),
                    _ => kind.to_string(),
                })
            })
            .collect();
        if self.reveal && !parts.is_empty() {
            format!("{message}. Flagged categories: {}", parts.join(", "))
        } else {
            message.to_string()
        }
    }

    /// Scans a conversation: the status and body of a refusal, if any.
    async fn moderate(
        &self,
        shape: &Shape,
        messages: &[Value],
        label: &str,
        failure: &str,
    ) -> Option<(u16, String)> {
        if messages.is_empty() {
            return None;
        }
        let scan = match self.scan(messages).await {
            Ok(s) => s,
            Err(e) if self.fail_open => {
                log::warn!("{NAME}: {e}; fail_open=true, allowing {label}");
                return None;
            }
            Err(e) => {
                log::error!("{NAME}: {e}; fail_open=false, blocking {label}");
                return Some((self.deny_code, shape.deny(failure)));
            }
        };
        if !scan.flagged {
            return None;
        }
        log::warn!(
            "{NAME}: {label} flagged by Lakera Guard, breakdown: {}, request_uuid: {}",
            crate::lua::cjson_encode(&Value::Array(scan.breakdown.clone())),
            scan.request_uuid
        );
        if self.alert {
            return None;
        }
        Some((
            self.deny_code,
            shape.deny(&self.deny_text(failure, &scan.breakdown)),
        ))
    }

    async fn moderate_response(&self, shape: &Shape, text: &str) -> Option<(u16, String)> {
        let messages = [json!({"role": "assistant", "content": text})];
        self.moderate(shape, &messages, "response", &self.response_message)
            .await
    }
}

/// The request's messages as Lakera takes them.
fn request_messages(protocol: Protocol, body: &Value) -> Vec<Value> {
    let mut out: Vec<Value> = super::prompt::messages(protocol, body)
        .into_iter()
        .filter(|m| m.role.is_some() && !m.content.is_empty())
        .map(|m| json!({"role": m.role, "content": m.content}))
        .collect();
    if out.is_empty() {
        let text = guard::request_content(protocol, body)
            .unwrap_or_default()
            .join(" ");
        if !text.is_empty() {
            out.push(json!({"role": "user", "content": text}));
        }
    }
    out
}

/// The answer's side, for one request.
struct Response {
    shared: Arc<Shared>,
    buffer: Vec<u8>,
    /// `Some(true)` once blocked, `Some(false)` once released.
    decided: Option<bool>,
}

impl ResponseGuard for Response {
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
            let shape = Shape::of(ctx);
            let Some(a) = ctx.ai.as_deref() else {
                return Verdict::Pass;
            };
            let (done, ready, text) = (a.done, a.text_ready, a.response_text.clone());
            let shared = self.shared.clone();
            if !shape.stream {
                if !ready || text.is_empty() {
                    return Verdict::Pass;
                }
                return match shared.moderate_response(&shape, &text).await {
                    Some((code, body)) => Verdict::Stop(Some(code), body.into_bytes()),
                    None => Verdict::Pass,
                };
            }
            if shared.alert && shared.fail_open {
                if done && self.decided.is_none() {
                    self.decided = Some(false);
                    if ready && !text.is_empty() {
                        shared.moderate_response(&shape, &text).await;
                    } else {
                        log::info!("{NAME}: alert mode could not scan the streamed response (no assembled completion)");
                    }
                }
                return Verdict::Pass;
            }
            match self.decided {
                Some(true) => return Verdict::Replace(b":\n\n".to_vec()),
                Some(false) => return Verdict::Pass,
                None => {}
            }
            self.buffer.extend_from_slice(body);
            if !done {
                return Verdict::Replace(b":\n\n".to_vec());
            }
            if ready && text.is_empty() {
                self.decided = Some(false);
                return Verdict::Replace(std::mem::take(&mut self.buffer));
            }
            if !ready {
                if shared.fail_open {
                    log::warn!("{NAME}: streamed response ended without an assembled completion; fail_open=true, releasing unscanned");
                    self.decided = Some(false);
                    return Verdict::Replace(std::mem::take(&mut self.buffer));
                }
                log::error!("{NAME}: streamed response ended without an assembled completion; fail_open=false, blocking response");
                self.decided = Some(true);
                return Verdict::Stop(None, shape.deny(&shared.response_message).into_bytes());
            }
            match shared.moderate_response(&shape, &text).await {
                Some((_, body)) => {
                    self.decided = Some(true);
                    Verdict::Stop(None, body.into_bytes())
                }
                None => {
                    self.decided = Some(false);
                    Verdict::Replace(std::mem::take(&mut self.buffer))
                }
            }
        })
    }
}

impl Plugin for LakeraGuard {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1028
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn access_io<'a>(
        &'a self,
        _: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            let s = &self.shared;
            let unsupported = |reason: &str, status: u16, body: &str| match guard::unsupported(
                &s.fail_mode,
                NAME,
                reason,
                status,
                body,
            ) {
                Some(r) => Outcome::Reply(r),
                None => Outcome::Continue,
            };
            if ctx.ai.as_ref().is_none_or(|a| a.instance.is_empty()) {
                return unsupported(
                    "no ai instance picked (request did not pass through ai-proxy/ai-proxy-multi)",
                    500,
                    "no ai instance picked, ai-lakera-guard plugin must be used with ai-proxy or ai-proxy-multi plugin",
                );
            }
            if s.direction != "input" {
                guard::add(
                    ctx,
                    Box::new(Response {
                        shared: s.clone(),
                        buffer: Vec::new(),
                        decided: None,
                    }),
                );
            }
            if s.direction == "output" {
                return Outcome::Continue;
            }
            let body = match ctx.body(usize::MAX) {
                Ok(Some(b)) => crate::lua::cjson_decode(b),
                _ => None,
            };
            let Some(body) = body else {
                let why = "failed to read request body: invalid JSON";
                return unsupported(why, 500, why);
            };
            let shape = Shape::of(&*ctx);
            let Some(protocol) = shape.protocol else {
                return unsupported(
                    "unsupported protocol: unknown",
                    500,
                    "unsupported protocol: unknown",
                );
            };
            let messages = request_messages(protocol, &body);
            match s
                .moderate(&shape, &messages, "request", &s.request_message)
                .await
            {
                Some((code, message)) => {
                    let ct = if shape.stream {
                        "text/event-stream"
                    } else {
                        "application/json"
                    };
                    Outcome::Reply(Reply {
                        status: code,
                        headers: vec![("content-type".into(), ct.into())],
                        body: message,
                    })
                }
                None => Outcome::Continue,
            }
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};

    /// A stand-in Lakera: flags messages that say "attack", fails on "outage".
    fn lakera() -> (String, crate::plugins::testutil::Seen) {
        http_server(|raw| {
            let body = raw.split("\r\n\r\n").nth(1).unwrap_or_default();
            if body.contains("outage") {
                return http_response(503, &[], "busy");
            }
            let flagged = body.contains("attack");
            http_response(200, &[("content-type", "application/json")], &json!({
                "flagged": flagged,
                "breakdown": [
                    {"detector_type": "prompt_attack", "detected": flagged, "result": "l1_confident"},
                    {"detector_type": "pii/email", "detected": false},
                ],
                "metadata": {"request_uuid": "u-1"},
            }).to_string())
        })
    }

    fn plugin(addr: &str, extra: Value) -> LakeraGuard {
        let mut conf =
            json!({"api_key": "lk", "lakera_endpoint": format!("http://{addr}/v2/guard")});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        LakeraGuard::from_conf(&conf).unwrap()
    }

    /// A context as ai-proxy leaves it for a chat request.
    fn chat(text: &str, stream: bool) -> PluginCtx {
        let body = json!({"model": "m", "stream": stream, "messages": [{"role": "user", "content": text}]}).to_string();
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

    fn access(p: &LakeraGuard, ctx: &mut PluginCtx) -> Outcome {
        let req = Req::get("/chat").method("POST");
        block_on(async { p.access_io(&req.info(), ctx, &Consumers::default()).await })
    }

    #[test]
    fn flagged_prompts_get_a_refusal_in_the_client_s_protocol() {
        let (addr, seen) = lakera();
        let p = plugin(
            &addr,
            json!({"project_id": "proj", "reveal_failure_categories": true}),
        );
        assert_eq!(access(&p, &mut chat("hello", false)), Outcome::Continue);
        let Outcome::Reply(r) = access(&p, &mut chat("an attack", false)) else {
            panic!()
        };
        assert_eq!(r.status, 200);
        assert!(r
            .headers
            .contains(&("content-type".into(), "application/json".into())));
        let v: Value = serde_json::from_str(&r.body).unwrap();
        assert_eq!(
            v["choices"][0]["message"]["content"],
            "Request blocked by Lakera Guard. Flagged categories: prompt_attack (l1_confident)"
        );
        assert_eq!(v["model"], "m");
        let sent = seen.lock().unwrap()[1].clone();
        assert!(sent
            .to_ascii_lowercase()
            .contains("authorization: bearer lk"));
        let body: Value = serde_json::from_str(sent.split("\r\n\r\n").nth(1).unwrap()).unwrap();
        assert_eq!(
            body,
            json!({"messages": [{"role": "user", "content": "an attack"}], "breakdown": true, "project_id": "proj"})
        );
        let Outcome::Reply(r) = access(&p, &mut chat("an attack", true)) else {
            panic!()
        };
        assert!(r
            .headers
            .contains(&("content-type".into(), "text/event-stream".into())));
        assert!(r.body.ends_with("data: [DONE]"));
    }

    #[test]
    fn alert_mode_and_failures() {
        let (addr, _) = lakera();
        let alert = plugin(&addr, json!({"action": "alert", "deny_code": 403}));
        assert_eq!(
            access(&alert, &mut chat("an attack", false)),
            Outcome::Continue
        );
        let closed = plugin(&addr, json!({"deny_code": 403}));
        let Outcome::Reply(r) = access(&closed, &mut chat("outage", false)) else {
            panic!()
        };
        assert_eq!(r.status, 403);
        assert!(r.body.contains("Request blocked by Lakera Guard"));
        let open = plugin(&addr, json!({"fail_open": true}));
        assert_eq!(access(&open, &mut chat("outage", false)), Outcome::Continue);
        let mut bare = PluginCtx::default();
        assert_eq!(access(&closed, &mut bare), Outcome::Continue);
        let strict = plugin(&addr, json!({"fail_mode": "error"}));
        let Outcome::Reply(r) = access(&strict, &mut bare) else {
            panic!()
        };
        assert_eq!(r.status, 500);
    }

    #[test]
    fn answers_are_scanned_when_asked() {
        let (addr, _) = lakera();
        let p = plugin(&addr, json!({"direction": "output"}));
        let mut ctx = chat("an attack", false);
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        ctx.ai.as_mut().unwrap().response_text = "an attack back".into();
        ctx.ai.as_mut().unwrap().text_ready = true;
        let f = block_on(guard::run(&mut ctx, 200, b"{}".to_vec()));
        assert_eq!(f.stop, Some(Some(200)));
        assert!(String::from_utf8(f.body)
            .unwrap()
            .contains("Response blocked by Lakera Guard"));
        let f = block_on(guard::run(&mut ctx, 500, b"{}".to_vec()));
        assert_eq!((f.stop, f.body), (None, b"{}".to_vec()));
    }

    #[test]
    fn streams_are_held_until_scanned() {
        let (addr, _) = lakera();
        let p = plugin(&addr, json!({"direction": "both"}));
        let mut ctx = chat("fine", true);
        assert_eq!(access(&p, &mut ctx), Outcome::Continue);
        let f = block_on(guard::run(&mut ctx, 200, b"data: {\"a\":1}\n\n".to_vec()));
        assert_eq!((f.stop, f.body.as_slice()), (None, &b":\n\n"[..]));
        {
            let a = ctx.ai.as_mut().unwrap();
            a.done = true;
            a.text_ready = true;
            a.response_text = "all good".into();
        }
        let f = block_on(guard::run(&mut ctx, 200, b"data: [DONE]\n\n".to_vec()));
        assert_eq!(f.body, b"data: {\"a\":1}\n\ndata: [DONE]\n\n".to_vec());
        let mut ctx = chat("fine", true);
        access(&p, &mut ctx);
        {
            let a = ctx.ai.as_mut().unwrap();
            a.done = true;
            a.text_ready = true;
            a.response_text = "an attack".into();
        }
        let f = block_on(guard::run(&mut ctx, 200, b"data: x\n\n".to_vec()));
        assert_eq!(f.stop, Some(None));
        assert!(String::from_utf8(f.body)
            .unwrap()
            .contains("Response blocked by Lakera Guard"));
    }

    #[test]
    fn configuration_is_checked() {
        let bad = |c: Value| matches!(LakeraGuard::from_conf(&c), Err(BuildError::Invalid(_)));
        assert!(bad(json!({})));
        assert!(bad(json!({"api_key": ""})));
        assert!(bad(json!({"api_key": "k", "lakera_endpoint": "ftp://x"})));
        assert!(bad(json!({"api_key": "k", "direction": "sideways"})));
        assert!(bad(json!({"api_key": "k", "action": "shout"})));
        assert!(bad(json!({"api_key": "k", "deny_code": 600})));
        assert!(bad(json!({"api_key": "k", "fail_mode": "maybe"})));
        assert!(!bad(json!({"api_key": "k"})));
    }
}
