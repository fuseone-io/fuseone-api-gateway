// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-request-rewrite`: an LLM rewrites the request body before it goes on
//! (to mask personal data, translate, reshape...). The model gets the
//! configured `prompt` as its system prompt and the body as the user's
//! message; its answer becomes the body.

use super::provider::{self, Instance, InstanceConf};
use super::{guard, Protocol};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::time::Duration;

pub const NAME: &str = "ai-request-rewrite";

fn max_body() -> usize {
    super::DEFAULT_MAX_BODY
}
fn timeout() -> u64 {
    30000
}
fn yes() -> bool {
    true
}

/// `auth`: the headers and query arguments sent to the provider.
fn auth_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    let strings = serde_json::json!({"type": "object", "additionalProperties": {"type": "string"}});
    schemars::json_schema!({
        "type": "object",
        "properties": {"header": strings, "query": strings},
        "additionalProperties": false
    })
}

/// `override`: only its endpoint is read.
fn override_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    schemars::json_schema!({"type": "object", "properties": {"endpoint": {"type": "string"}}})
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    prompt: String,
    #[schemars(extend("enum" = [
        "openai", "openai-compatible", "deepseek", "openrouter", "aimlapi",
        "azure-openai", "anthropic", "gemini", "vertex-ai", "bedrock"
    ]))]
    provider: String,
    #[schemars(schema_with = "auth_schema")]
    auth: Map<String, Value>,
    options: Option<Map<String, Value>>,
    #[serde(rename = "override")]
    // default: absent, as for any Option; it keeps the field optional in the schema
    #[serde(default)]
    #[schemars(schema_with = "override_schema")]
    over: Option<Map<String, Value>>,
    #[serde(default = "max_body")]
    max_req_body_size: usize,
    #[serde(default = "timeout")]
    #[schemars(range(min = 1, max = 60000))]
    timeout: u64,
    #[serde(default = "yes")]
    ssl_verify: bool,
}

/// `ai-request-rewrite`.
pub struct RequestRewrite {
    max: usize,
    prompt: String,
    options: Map<String, Value>,
    inst: Instance,
    protocol: Protocol,
    client: reqwest::Client,
}

impl RequestRewrite {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        if c.provider == "openai-compatible"
            && c.over.as_ref().and_then(|o| o.get("endpoint")).is_none()
        {
            return Err(invalid(
                NAME,
                "override.endpoint is required for openai-compatible provider",
            ));
        }
        if c.max_req_body_size == 0 {
            return Err(invalid(NAME, "max_req_body_size must be >= 1"));
        }
        if !(1..=60000).contains(&c.timeout) {
            return Err(invalid(NAME, "timeout must be from 1 to 60000"));
        }
        if let Some(k) = c.auth.keys().find(|k| *k != "header" && *k != "query") {
            return Err(invalid(
                NAME,
                format!("auth: additional property {k} not allowed"),
            ));
        }
        let mut inst = Map::new();
        inst.insert("provider".into(), Value::String(c.provider.clone()));
        inst.insert("auth".into(), Value::Object(c.auth));
        if let Some(o) = &c.options {
            inst.insert("options".into(), Value::Object(o.clone()));
        }
        if let Some(endpoint) = c.over.as_ref().and_then(|o| o.get("endpoint")) {
            inst.insert("override".into(), serde_json::json!({"endpoint": endpoint}));
        }
        let ic: InstanceConf = crate::plugins::parse(NAME, &Value::Object(inst))?;
        let inst = Instance::from_conf(NAME, ic, format!("{NAME}-{}", c.provider))?;
        let protocol = provider::sidecar_protocol(inst.provider)
            .ok_or_else(|| invalid(NAME, format!("provider {} has no capabilities", c.provider)))?;
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(c.timeout))
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(RequestRewrite {
            max: c.max_req_body_size,
            prompt: c.prompt,
            options: c.options.unwrap_or_default(),
            inst,
            protocol,
            client,
        })
    }

    /// The model's rewrite of `body`, or the status to answer with.
    async fn rewrite(&self, body: &[u8]) -> Result<String, u16> {
        let user = String::from_utf8_lossy(body);
        let request =
            guard::simple_request(self.protocol, Some(&self.prompt), &user, &self.options);
        let out = provider::sidecar(&self.inst, self.protocol, request).map_err(|r| {
            log::error!("{NAME}: failed to request LLM: {}", r.body);
            500u16
        })?;
        let mut rb = self.client.post(&out.url).body(out.body.clone());
        for (k, v) in &out.headers {
            rb = rb.header(k.as_str(), v.as_str());
        }
        let resp = rb.send().await.map_err(|e| {
            log::error!("{NAME}: failed to request LLM: {e}");
            500u16
        })?;
        let status = resp.status().as_u16();
        if status != 200 {
            log::error!("{NAME}: LLM service returned error status: {status}");
            return Err(500);
        }
        let raw = resp.bytes().await.map_err(|e| {
            log::error!("{NAME}: failed to request LLM: {e}");
            500u16
        })?;
        let Some(v) = crate::lua::cjson_decode(&raw) else {
            log::error!("{NAME}: failed to decode LLM response");
            return Err(500);
        };
        guard::response_text(self.protocol, &v).ok_or_else(|| {
            log::error!("{NAME}: failed to extract text from LLM response");
            500u16
        })
    }
}

impl Plugin for RequestRewrite {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1073
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max)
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
            let body = match ctx.body(self.max) {
                Ok(Some(b)) => b.to_vec(),
                Ok(None) => {
                    log::warn!("{NAME}: missing request body");
                    return Outcome::Reply(Reply::status_page(400));
                }
                Err(e) => {
                    log::warn!("{NAME}: failed to get request body: {e}");
                    return Outcome::Reply(Reply::status_page(400));
                }
            };
            match self.rewrite(&body).await {
                Ok(text) => {
                    super::prompt::replace_body(ctx, text.into());
                    Outcome::Continue
                }
                Err(status) => Outcome::Reply(Reply::status_page(status)),
            }
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use serde_json::json;

    fn ctx(body: &str) -> PluginCtx {
        PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: bytes::Bytes::copy_from_slice(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        }
    }

    fn run(p: &RequestRewrite, ctx: &mut PluginCtx) -> Outcome {
        let req = Req::get("/chat")
            .method("POST")
            .header("content-type", "application/json");
        block_on(async { p.access_io(&req.info(), ctx, &Consumers::default()).await })
    }

    #[test]
    fn the_model_s_answer_becomes_the_body() {
        let (addr, seen) = http_server(|_| {
            http_response(
                200,
                &[("content-type", "application/json")],
                r#"{"choices":[{"message":{"content":"{\"masked\":true}"}}]}"#,
            )
        });
        let p = RequestRewrite::from_conf(&json!({
            "prompt": "mask it", "provider": "openai-compatible",
            "auth": {"header": {"Authorization": "Bearer k"}, "query": {"key": "q"}},
            "options": {"model": "m", "temperature": 0},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}
        }))
        .unwrap();
        let mut c = ctx(r#"{"card":"4111"}"#);
        assert_eq!(run(&p, &mut c), Outcome::Continue);
        assert_eq!(c.body(1 << 20).unwrap().unwrap(), br#"{"masked":true}"#);
        let sent = seen.lock().unwrap()[0].clone();
        assert!(
            sent.starts_with("POST /v1/chat/completions?key=q "),
            "{sent}"
        );
        assert!(sent
            .to_ascii_lowercase()
            .contains("authorization: bearer k"));
        let body: Value = serde_json::from_str(sent.split("\r\n\r\n").nth(1).unwrap()).unwrap();
        assert_eq!(
            body,
            json!({"messages": [
            {"role": "system", "content": "mask it"},
            {"role": "user", "content": "{\"card\":\"4111\"}"}],
            "stream": false, "model": "m", "temperature": 0})
        );
    }

    #[test]
    fn failures_are_server_errors() {
        let (addr, _) = http_server(|_| http_response(429, &[], "slow down"));
        let conf = json!({"prompt": "p", "provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}});
        let p = RequestRewrite::from_conf(&conf).unwrap();
        let Outcome::Reply(r) = run(&p, &mut ctx("{}")) else {
            panic!()
        };
        assert_eq!(r.status, 500);
        let Outcome::Reply(r) = run(&p, &mut PluginCtx::default()) else {
            panic!()
        };
        assert_eq!(r.status, 400);
        let (addr, _) = http_server(|_| http_response(200, &[], r#"{"no":"choices"}"#));
        let conf = json!({"prompt": "p", "provider": "openai-compatible", "auth": {},
            "override": {"endpoint": format!("http://{addr}/v1/chat/completions")}});
        let p = RequestRewrite::from_conf(&conf).unwrap();
        let Outcome::Reply(r) = run(&p, &mut ctx("{}")) else {
            panic!()
        };
        assert_eq!(r.status, 500);
    }

    #[test]
    fn configuration_is_checked() {
        let err = |c: Value| match RequestRewrite::from_conf(&c) {
            Err(BuildError::Invalid(m)) => m,
            _ => String::new(),
        };
        assert!(
            err(json!({"prompt": "p", "provider": "openai-compatible", "auth": {}}))
                .contains("override.endpoint is required for openai-compatible provider")
        );
        assert!(err(json!({"provider": "openai", "auth": {}})).contains("prompt"));
        assert!(err(json!({"prompt": "p", "provider": "nope", "auth": {}})).contains("provider"));
        assert!(err(json!({"prompt": "p", "provider": "openai"})).contains("auth"));
        assert!(RequestRewrite::from_conf(
            &json!({"prompt": "p", "provider": "openai", "auth": {}})
        )
        .is_ok());
    }
}
