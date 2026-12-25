// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-rag`, as APISIX 3.21's: before the model is called, the client's
//! `ai_rag.embeddings` go to Azure OpenAI for a vector, the vector goes to
//! Azure AI Search with `ai_rag.vector_search`, and what the search answers
//! is added to the conversation as a user message. `ai_rag` is taken out of
//! the body the model gets.

use super::prompt::{decorate, replace_body, Prompt};
use super::{detect, text_reply};
use crate::lua::{cjson_decode, cjson_encode};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};

pub const NAME: &str = "ai-rag";

#[derive(Deserialize, JsonSchema)]
struct Service {
    endpoint: Option<String>,
    api_key: Option<String>,
}

/// A provider map of one service, `name`.
fn provider_map(g: &mut schemars::SchemaGenerator, name: &str) -> schemars::Schema {
    let mut service = g.subschema_for::<Service>();
    service.insert("required".into(), json!(["endpoint", "api_key"]));
    schemars::json_schema!({
        "type": "object",
        "properties": {name: service},
        "required": [name],
        "additionalProperties": false
    })
}

/// `embeddings_provider`: Azure OpenAI.
fn embeddings_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
    provider_map(g, "azure_openai")
}

/// `vector_search_provider`: Azure AI Search.
fn search_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
    provider_map(g, "azure_ai_search")
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[schemars(schema_with = "embeddings_schema")]
    embeddings_provider: Option<Map<String, Value>>,
    #[schemars(schema_with = "search_schema")]
    vector_search_provider: Option<Map<String, Value>>,
}

fn yes() -> bool {
    true
}

/// `ai-rag`.
pub struct AiRag {
    embeddings: (String, String),
    search: (String, String),
    client: reqwest::Client,
}

/// The one service of a provider map (`{"azure_openai": {...}}`).
fn one(
    c: Option<Map<String, Value>>,
    field: &str,
    name: &str,
) -> Result<(String, String), BuildError> {
    let Some(map) = c else {
        return Err(invalid(NAME, format!("property \"{field}\" is required")));
    };
    if map.len() > 1 {
        return Err(invalid(
            NAME,
            format!("{field}: expect object to have at most 1 properties"),
        ));
    }
    let Some(conf) = map.get(name) else {
        return Err(invalid(
            NAME,
            format!("{field}: property \"{name}\" is required"),
        ));
    };
    let s: Service = serde_json::from_value(conf.clone())
        .map_err(|e| invalid(NAME, format!("{field}.{name}: {e}")))?;
    let endpoint = s.endpoint.ok_or_else(|| {
        invalid(
            NAME,
            format!("{field}.{name}: property \"endpoint\" is required"),
        )
    })?;
    let key = s.api_key.ok_or_else(|| {
        invalid(
            NAME,
            format!("{field}.{name}: property \"api_key\" is required"),
        )
    })?;
    Ok((endpoint, key))
}

impl AiRag {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        let embeddings = one(c.embeddings_provider, "embeddings_provider", "azure_openai")?;
        let search = one(
            c.vector_search_provider,
            "vector_search_provider",
            "azure_ai_search",
        )?;
        let client = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(60))
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(AiRag {
            embeddings,
            search,
            client,
        })
    }

    /// POSTs `body` with the service's key: the answer's text, or the
    /// status and text to answer the client with.
    async fn post(&self, (url, key): &(String, String), body: String) -> Result<String, Reply> {
        let failed = |e: String| {
            log::error!("{NAME}: {e}");
            text_reply(500, &e)
        };
        let resp = self
            .client
            .post(url)
            .header("content-type", "application/json")
            .header("api-key", key)
            .body(body)
            .send()
            .await
            .map_err(|e| failed(e.to_string()))?;
        let status = resp.status().as_u16();
        let text = resp.text().await.map_err(|e| failed(e.to_string()))?;
        if status != 200 {
            log::error!("{NAME}: {url} returned {status}: {text}");
            return Err(text_reply(status, &text));
        }
        Ok(text)
    }

    /// The vector of the client's `embeddings` object.
    async fn embed(&self, request: &Value) -> Result<Value, Reply> {
        let text = self.post(&self.embeddings, cjson_encode(request)).await?;
        let Some(answer) = cjson_decode(text.as_bytes()) else {
            return Err(text_reply(500, "Expected value but found invalid token"));
        };
        match answer.get("data") {
            Some(Value::Array(items)) if !items.is_empty() => {
                Ok(items[0].get("embedding").cloned().unwrap_or(Value::Null))
            }
            _ => Err(text_reply(500, &text)),
        }
    }
}

/// `ai_rag` holds an `embeddings` object with a string `input` and a
/// `vector_search` object with a string `fields`.
fn well_formed(rag: &Value) -> bool {
    let field = |o: &str, k: &str| {
        rag.get(o)
            .filter(|v| v.is_object())
            .and_then(|v| v.get(k))
            .is_some_and(Value::is_string)
    };
    rag.is_object() && field("embeddings", "input") && field("vector_search", "fields")
}

impl Plugin for AiRag {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1060
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(super::DEFAULT_MAX_BODY)
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            let mut body = match super::json_body(ctx, super::DEFAULT_MAX_BODY, 400) {
                Ok((b, _)) => b,
                Err(r) => return Outcome::Reply(text_reply(r.status, &message_of(&r))),
            };
            let rag = match body.get("ai_rag") {
                None | Some(Value::Null | Value::Bool(false)) => {
                    log::error!("request body must have \"ai-rag\" field");
                    return Outcome::Reply(Reply::status_page(400));
                }
                Some(r) => r.clone(),
            };
            if !well_formed(&rag) {
                log::error!("{NAME}: request body fails schema check");
                return Outcome::Reply(Reply::status_page(400));
            }
            let vector = match self.embed(&rag["embeddings"]).await {
                Ok(v) => v,
                Err(r) => return Outcome::Reply(r),
            };
            let query = json!({"vectorQueries": [{
                "kind": "vector",
                "vector": vector,
                "fields": rag["vector_search"]["fields"],
            }]});
            let found = match self.post(&self.search, cjson_encode(&query)).await {
                Ok(t) => t,
                Err(r) => return Outcome::Reply(r),
            };
            if let Value::Object(o) = &mut body {
                o.remove("ai_rag");
            }
            let protocol = detect(req.path, &body);
            let add = [Prompt {
                role: "user".into(),
                content: found,
            }];
            decorate(&mut body, protocol, &[], &add);
            replace_body(ctx, cjson_encode(&body).into());
            Outcome::Continue
        })
    }
}

/// The text of a `{"message": ...}` reply.
fn message_of(r: &Reply) -> String {
    serde_json::from_str::<Value>(&r.body)
        .ok()
        .and_then(|v| v.get("message")?.as_str().map(str::to_string))
        .unwrap_or_else(|| r.body.clone())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};

    /// Azure OpenAI and Azure AI Search stand-ins: embeddings of 2
    /// dimensions; the search answers with the vector and fields it got.
    fn azure(embed_status: u16, search_status: u16) -> (String, crate::plugins::testutil::Seen) {
        http_server(move |raw| {
            let body = raw.split("\r\n\r\n").nth(1).unwrap_or_default();
            if raw.starts_with("POST /emb") {
                if embed_status != 200 {
                    return http_response(embed_status, &[], "no embeddings");
                }
                return http_response(
                    200,
                    &[("content-type", "application/json")],
                    r#"{"data":[{"embedding":[0.5,0.25]}]}"#,
                );
            }
            if search_status != 200 {
                return http_response(search_status, &[], "search failed");
            }
            let got: Value = serde_json::from_str(body).unwrap();
            let q = &got["vectorQueries"][0];
            http_response(
                200,
                &[],
                &format!("found {} {} {}", q["kind"], q["vector"], q["fields"]),
            )
        })
    }

    fn plugin(addr: &str) -> AiRag {
        AiRag::from_conf(&json!({
            "embeddings_provider": {"azure_openai": {"endpoint": format!("http://{addr}/emb"), "api_key": "ek"}},
            "vector_search_provider": {"azure_ai_search": {"endpoint": format!("http://{addr}/search"), "api_key": "sk"}}
        }))
        .unwrap()
    }

    fn run(p: &AiRag, body: &Value) -> (Outcome, PluginCtx) {
        let raw = body.to_string();
        let mut ctx = PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: bytes::Bytes::from(raw.clone()),
                complete: true,
                declared: Some(raw.len() as u64),
            }),
            ..Default::default()
        };
        let req = Req::get("/v1/chat/completions").method("POST");
        let out = block_on(async {
            p.access_io(&req.info(), &mut ctx, &Consumers::default())
                .await
        });
        (out, ctx)
    }

    fn rag_body() -> Value {
        json!({"model": "m", "messages": [{"role": "user", "content": "hi"}],
               "ai_rag": {"embeddings": {"input": "which plan?"}, "vector_search": {"fields": "vec"}}})
    }

    #[test]
    fn the_search_result_joins_the_conversation() {
        let (addr, seen) = azure(200, 200);
        let (out, ctx) = run(&plugin(&addr), &rag_body());
        assert_eq!(out, Outcome::Continue);
        let sent: Value = serde_json::from_slice(ctx.upstream_body.as_deref().unwrap()).unwrap();
        assert!(sent.get("ai_rag").is_none(), "{sent}");
        assert_eq!(
            sent["messages"][1],
            json!({"role": "user", "content": "found \"vector\" [0.5,0.25] \"vec\""})
        );
        let seen = seen.lock().unwrap();
        assert!(seen[0].contains("api-key: ek"), "{}", seen[0]);
        assert!(
            seen[0].ends_with(r#"{"input":"which plan?"}"#),
            "{}",
            seen[0]
        );
        assert!(seen[1].contains("api-key: sk"), "{}", seen[1]);
    }

    #[test]
    fn requests_without_ai_rag_or_with_a_bad_one_are_refused() {
        let (addr, _) = azure(200, 200);
        let p = plugin(&addr);
        let (out, _) = run(&p, &json!({"messages": []}));
        assert_eq!(out, Outcome::Reply(Reply::status_page(400)));
        let mut bad = rag_body();
        bad["ai_rag"]["vector_search"] = json!({});
        let (out, _) = run(&p, &bad);
        assert_eq!(out, Outcome::Reply(Reply::status_page(400)));
    }

    #[test]
    fn service_errors_are_relayed() {
        let (addr, _) = azure(401, 200);
        let (out, _) = run(&plugin(&addr), &rag_body());
        assert_eq!(out, Outcome::Reply(text_reply(401, "no embeddings")));
        let (addr, _) = azure(200, 503);
        let (out, _) = run(&plugin(&addr), &rag_body());
        assert_eq!(out, Outcome::Reply(text_reply(503, "search failed")));
    }
}
