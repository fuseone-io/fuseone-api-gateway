// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! ai-proxy-multi's `semantic` balancer, as APISIX's: each instance lists
//! `examples` of the prompts it should get. Their embeddings are fetched
//! once (in one batch, kept for an hour); every request embeds the last user
//! message and goes to the instance whose best example is the most similar
//! (cosine), if that clears the instance's `threshold` (else the global
//! one). Otherwise, and whenever the embeddings cannot be had, it goes to
//! `semantic_opts.fallback`, or the first instance. Health checks, budgets
//! and fallback on errors do not apply to it, as in APISIX.

use super::provider::Endpoint;
use super::Protocol;
use serde_json::Value;
use std::sync::Arc;
use std::time::{Duration, Instant};

/// The prompt is cut to this many bytes before it is embedded.
const MAX_PROMPT_BYTES: usize = 16384;
/// Reference vectors are fetched again after this.
const REFS_TTL: Duration = Duration::from_secs(3600);

/// The sidecar call that turns texts into vectors.
#[derive(Debug)]
struct Embeddings {
    url: String,
    query: Vec<(String, String)>,
    headers: Vec<(String, String)>,
    model: String,
    client: reqwest::Client,
}

type Refs = Arc<Vec<Vec<Vec<f64>>>>;

/// The semantic balancer of one ai-proxy-multi.
#[derive(Debug)]
pub struct Semantic {
    emb: Embeddings,
    threshold: f64,
    /// Instance used when nothing matches.
    fallback: usize,
    debugging: bool,
    names: Vec<String>,
    examples: Vec<Vec<String>>,
    thresholds: Vec<Option<f64>>,
    refs: tokio::sync::Mutex<Option<(Instant, Refs)>>,
}

/// The instance picked, and the debugging headers for the answer.
#[derive(Debug, PartialEq)]
pub struct Choice {
    pub index: usize,
    pub headers: Vec<(String, String)>,
}

fn string_map(v: Option<&Value>, what: &str) -> Result<Vec<(String, String)>, String> {
    match v {
        None => Ok(Vec::new()),
        Some(Value::Object(o)) => o
            .iter()
            .map(|(k, v)| {
                v.as_str()
                    .map(|s| (k.clone(), s.to_string()))
                    .ok_or_else(|| {
                        format!("semantic_opts.embeddings.auth.{what}.{k} must be a string")
                    })
            })
            .collect(),
        Some(_) => Err(format!(
            "semantic_opts.embeddings.auth.{what} must be an object"
        )),
    }
}

fn number(v: Option<&Value>, what: &str) -> Result<Option<f64>, String> {
    match v {
        None => Ok(None),
        Some(v) => match v.as_f64() {
            Some(n) if (-1.0..=1.0).contains(&n) => Ok(Some(n)),
            _ => Err(format!("{what} must be a number from -1 to 1")),
        },
    }
}

/// What `semantic_opts` takes (ai-proxy-multi's semantic balancer).
pub(crate) fn schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    let strings = serde_json::json!({"type": "object", "additionalProperties": {"type": "string"}});
    schemars::json_schema!({
        "type": "object",
        "properties": {
            "embeddings": {
                "type": "object",
                "properties": {
                    "provider": {"type": "string", "enum": ["openai", "azure-openai"]},
                    "model": {"type": "string", "minLength": 1},
                    "auth": {
                        "type": "object",
                        "properties": {"header": strings, "query": strings},
                        "additionalProperties": false
                    },
                    "timeout": {"type": "integer", "minimum": 1, "default": 3000},
                    "ssl_verify": {"type": "boolean", "default": true},
                    "endpoint": {"type": "string"}
                },
                "required": ["provider", "model", "auth"]
            },
            "threshold": {"type": "number", "minimum": -1, "maximum": 1, "default": 0},
            "debugging": {"type": "boolean", "default": false},
            "fallback": {"type": "string", "minLength": 1}
        }
    })
}

impl Semantic {
    /// From `semantic_opts` and the raw instances (their `examples` and
    /// `threshold`), with APISIX's checks and messages.
    pub fn from_conf(opts: Option<&Value>, instances: &[Value]) -> Result<Semantic, String> {
        let missing = || {
            "must configure `semantic_opts.embeddings` when balancer algorithm is semantic"
                .to_string()
        };
        let opts = opts.ok_or_else(missing)?;
        let e = opts.get("embeddings").ok_or_else(missing)?;
        let e = e
            .as_object()
            .ok_or("semantic_opts.embeddings must be an object")?;
        let provider = match e.get("provider").and_then(Value::as_str) {
            Some(p @ ("openai" | "azure-openai")) => p,
            _ => {
                return Err(
                    "semantic_opts.embeddings.provider must be openai or azure-openai".into(),
                )
            }
        };
        let model = e
            .get("model")
            .and_then(Value::as_str)
            .filter(|m| !m.is_empty())
            .ok_or("semantic_opts.embeddings.model is required")?
            .to_string();
        let auth = e
            .get("auth")
            .and_then(Value::as_object)
            .ok_or("semantic_opts.embeddings.auth is required")?;
        if let Some(k) = auth.keys().find(|k| *k != "header" && *k != "query") {
            return Err(format!(
                "semantic_opts.embeddings.auth: additional properties forbidden, found {k}"
            ));
        }
        let headers = string_map(auth.get("header"), "header")?;
        let mut query = string_map(auth.get("query"), "query")?;
        let timeout = match e.get("timeout") {
            None => 3000,
            Some(v) => v
                .as_u64()
                .filter(|t| *t >= 1)
                .ok_or("semantic_opts.embeddings.timeout must be an integer >= 1")?,
        };
        let verify = match e.get("ssl_verify") {
            None => true,
            Some(Value::Bool(b)) => *b,
            Some(_) => return Err("semantic_opts.embeddings.ssl_verify must be a boolean".into()),
        };
        let endpoint = match e.get("endpoint") {
            None => None,
            Some(v) => Some(
                v.as_str()
                    .and_then(Endpoint::parse)
                    .ok_or("invalid `semantic_opts.embeddings.endpoint`")?,
            ),
        };
        if provider == "azure-openai" {
            let Some(ep) = &endpoint else {
                return Err("must configure `semantic_opts.embeddings.endpoint` when embeddings provider is azure-openai".into());
            };
            if ep.path.as_deref().is_none_or(|p| p.is_empty() || p == "/") {
                return Err("`semantic_opts.embeddings.endpoint` for azure-openai must include the full deployment path, e.g. https://{resource}.openai.azure.com/openai/deployments/{deployment}/embeddings?api-version=...".into());
            }
        }
        let url = match &endpoint {
            Some(ep) => {
                for (k, v) in &ep.query {
                    // the endpoint's query wins over auth.query
                    query.retain(|(q, _)| q != k);
                    query.push((k.clone(), v.clone().unwrap_or_default()));
                }
                format!(
                    "{}://{}:{}{}",
                    ep.scheme,
                    ep.host,
                    ep.port,
                    ep.path.as_deref().unwrap_or("/v1/embeddings")
                )
            }
            None => "https://api.openai.com:443/v1/embeddings".into(),
        };
        let threshold = number(opts.get("threshold"), "semantic_opts.threshold")?.unwrap_or(0.0);
        let debugging = opts
            .get("debugging")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let mut names = Vec::new();
        let mut examples = Vec::new();
        let mut thresholds = Vec::new();
        for (i, inst) in instances.iter().enumerate() {
            let name = inst
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("?")
                .to_string();
            let list: Vec<String> = match inst.get("examples") {
                None => Vec::new(),
                Some(Value::Array(items)) if (1..=64).contains(&items.len()) => items
                    .iter()
                    .map(|x| {
                        x.as_str()
                            .filter(|s| !s.is_empty())
                            .map(str::to_string)
                            .ok_or_else(|| {
                                format!(
                                    "instances[{}].examples: items must be non-empty strings",
                                    i + 1
                                )
                            })
                    })
                    .collect::<Result<_, _>>()?,
                Some(_) => {
                    return Err(format!(
                        "instances[{}].examples must have 1 to 64 items",
                        i + 1
                    ))
                }
            };
            if list.is_empty() {
                return Err(format!(
                    "instance '{name}': must configure non-empty `examples` for the semantic algorithm"
                ));
            }
            thresholds.push(number(
                inst.get("threshold"),
                &format!("instances[{}].threshold", i + 1),
            )?);
            names.push(name);
            examples.push(list);
        }
        let fallback = match opts.get("fallback") {
            None => 0,
            Some(f) => {
                let f = f
                    .as_str()
                    .filter(|f| !f.is_empty())
                    .ok_or("semantic_opts.fallback must be a non-empty string")?;
                names.iter().position(|n| n == f).ok_or_else(|| {
                    format!("`semantic_opts.fallback` names unknown instance '{f}'")
                })?
            }
        };
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(timeout))
            .danger_accept_invalid_certs(!verify)
            .build()
            .map_err(|e| e.to_string())?;
        Ok(Semantic {
            emb: Embeddings {
                url,
                query,
                headers,
                model,
                client,
            },
            threshold,
            fallback,
            debugging,
            names,
            examples,
            thresholds,
            refs: tokio::sync::Mutex::new(None),
        })
    }

    /// The vectors of every instance's examples, fetched once an hour.
    async fn refs(&self) -> Result<Refs, String> {
        let mut cached = self.refs.lock().await;
        if let Some((at, refs)) = cached.as_ref() {
            if at.elapsed() < REFS_TTL {
                return Ok(refs.clone());
            }
        }
        let texts: Vec<String> = self.examples.iter().flatten().cloned().collect();
        let vecs = self.emb.fetch(&texts).await?;
        let mut vecs = vecs.into_iter().map(|v| normalize(&v));
        let refs: Refs = Arc::new(
            self.examples
                .iter()
                .map(|list| list.iter().filter_map(|_| vecs.next()).collect())
                .collect(),
        );
        *cached = Some((Instant::now(), refs.clone()));
        Ok(refs)
    }

    fn fallback(&self, why: &str) -> Choice {
        log::warn!("semantic routing: {why}, falling back");
        Choice {
            index: self.fallback,
            headers: Vec::new(),
        }
    }

    /// The instance for a request of `protocol` with `body`.
    pub async fn pick(&self, protocol: Protocol, body: &Value) -> Choice {
        let refs = match self.refs().await {
            Ok(r) => r,
            Err(e) => return self.fallback(&format!("failed to fetch reference embeddings: {e}")),
        };
        let Some(mut prompt) = last_user_message(protocol, body) else {
            return self.fallback("no user message found");
        };
        if prompt.len() > MAX_PROMPT_BYTES {
            let mut end = MAX_PROMPT_BYTES;
            while !prompt.is_char_boundary(end) {
                end -= 1;
            }
            prompt.truncate(end);
        }
        let q = match self.emb.fetch(&[prompt]).await {
            Ok(mut v) if !v.is_empty() => normalize(&v.remove(0)),
            Ok(_) => return self.fallback("query embedding failed"),
            Err(e) => return self.fallback(&format!("query embedding failed: {e}")),
        };
        let mut ranked: Vec<(usize, f64)> = Vec::new();
        for (i, list) in refs.iter().enumerate() {
            let mut best: Option<f64> = None;
            for r in list {
                if r.len() != q.len() {
                    return self.fallback("embedding dimension mismatch");
                }
                let s = dot(&q, r);
                best = Some(best.map_or(s, |b| if s > b { s } else { b }));
            }
            if let Some(b) = best {
                ranked.push((i, b));
            }
        }
        ranked.sort_by(|a, b| b.1.partial_cmp(&a.1).unwrap_or(std::cmp::Ordering::Equal));
        let mut headers = Vec::new();
        if self.debugging {
            let scores: Vec<String> = ranked
                .iter()
                .map(|(i, s)| format!("{}:{s:.4}", self.names[*i]))
                .collect();
            headers.push(("X-AI-Semantic-Scores".to_string(), scores.join(",")));
        }
        for (i, score) in &ranked {
            let thr = self.thresholds[*i].unwrap_or(self.threshold);
            if *score >= thr {
                if self.debugging {
                    headers.push((
                        "X-AI-Semantic-Picked-Instance".into(),
                        self.names[*i].clone(),
                    ));
                }
                return Choice { index: *i, headers };
            }
        }
        if self.debugging {
            headers.push(("X-AI-Semantic-Picked-Instance".into(), "fallback".into()));
        }
        log::warn!("semantic routing: no instance cleared threshold, falling back");
        Choice {
            index: self.fallback,
            headers,
        }
    }
}

impl Embeddings {
    /// One vector per text, as APISIX's `embedding.fetch` checks them.
    async fn fetch(&self, texts: &[String]) -> Result<Vec<Vec<f64>>, String> {
        if texts.is_empty() {
            return Ok(Vec::new());
        }
        let mut req = self
            .client
            .post(&self.url)
            .header("content-type", "application/json")
            .json(&serde_json::json!({"input": texts, "model": self.model}));
        if !self.query.is_empty() {
            req = req.query(&self.query);
        }
        for (k, v) in &self.headers {
            req = req.header(k.to_ascii_lowercase(), v);
        }
        let res = req
            .send()
            .await
            .map_err(|e| format!("embedding request failed: {e}"))?;
        let status = res.status().as_u16();
        if status != 200 {
            return Err(format!("embedding endpoint returned status {status}"));
        }
        let body = res
            .bytes()
            .await
            .map_err(|e| format!("embedding request failed: {e}"))?;
        parse_vectors(&body, texts.len())
    }
}

/// The vectors of an embeddings answer, index-aligned with `n` inputs.
fn parse_vectors(body: &[u8], n: usize) -> Result<Vec<Vec<f64>>, String> {
    let doc: Value =
        serde_json::from_slice(body).map_err(|e| format!("invalid embedding response: {e}"))?;
    let data = match doc.get("data") {
        Some(Value::Array(a)) => a.as_slice(),
        Some(Value::Object(_)) => &[],
        _ => return Err("invalid embedding response: unexpected shape".into()),
    };
    let mut out: Vec<Option<Vec<f64>>> = vec![None; n];
    for (i, item) in data.iter().enumerate() {
        if !item.is_object() {
            return Err(format!("invalid embedding entry at index {i}"));
        }
        let idx = match item.get("index") {
            Some(Value::Number(x)) => {
                let f = x.as_f64().unwrap_or(f64::NAN);
                if f.is_nan() || f < 0.0 || f >= n as f64 || f.fract() != 0.0 {
                    return Err(format!("invalid embedding index at entry {i}"));
                }
                f as usize
            }
            _ => i,
        };
        let emb = match item.get("embedding") {
            Some(Value::Array(a)) if !a.is_empty() => a,
            _ => return Err(format!("invalid embedding vector at index {idx}")),
        };
        let mut v = Vec::with_capacity(emb.len());
        for x in emb {
            match x.as_f64() {
                Some(f) if f.is_finite() => v.push(f),
                _ => return Err(format!("non-numeric embedding component at index {idx}")),
            }
        }
        if idx < n {
            out[idx] = Some(v);
        }
    }
    out.into_iter()
        .enumerate()
        .map(|(i, v)| v.ok_or_else(|| format!("missing embedding for input index {i}")))
        .collect()
}

/// The last user message with text, as APISIX reads it for routing.
pub fn last_user_message(protocol: Protocol, body: &Value) -> Option<String> {
    super::prompt::messages(protocol, body)
        .into_iter()
        .rev()
        .find(|m| m.role.as_deref() == Some("user") && !m.content.is_empty())
        .map(|m| m.content)
}

/// The unit vector of `v`; zeros stay zeros.
pub fn normalize(v: &[f64]) -> Vec<f64> {
    let norm = v.iter().map(|x| x * x).sum::<f64>().sqrt();
    if norm == 0.0 {
        return vec![0.0; v.len()];
    }
    v.iter().map(|x| x / norm).collect()
}

pub fn dot(a: &[f64], b: &[f64]) -> f64 {
    a.iter().zip(b).map(|(x, y)| x * y).sum()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server};
    use serde_json::json;

    /// A toy embedding: how often each topic word appears.
    fn embed(text: &str) -> Vec<f64> {
        ["code", "poem", "weather"]
            .iter()
            .map(|w| text.matches(w).count() as f64 + 0.01)
            .collect()
    }

    fn server() -> String {
        let (addr, _) = http_server(|req| {
            let body = req.split("\r\n\r\n").nth(1).unwrap_or("");
            let doc: Value = serde_json::from_str(body).unwrap_or(Value::Null);
            if !req
                .to_ascii_lowercase()
                .contains("authorization: bearer emb")
            {
                return http_response(401, &[], "{}");
            }
            let data: Vec<Value> = doc["input"]
                .as_array()
                .unwrap()
                .iter()
                .enumerate()
                .map(|(i, t)| json!({"index": i, "embedding": embed(t.as_str().unwrap())}))
                .collect();
            http_response(
                200,
                &[("content-type", "application/json")],
                &json!({"data": data}).to_string(),
            )
        });
        addr
    }

    fn semantic(addr: &str, extra: Value) -> Semantic {
        let mut opts = json!({"embeddings": {"provider": "openai", "model": "m",
            "endpoint": format!("http://{addr}/v1/embeddings"),
            "auth": {"header": {"Authorization": "Bearer emb"}}}, "debugging": true});
        for (k, v) in extra.as_object().unwrap() {
            opts[k] = v.clone();
        }
        Semantic::from_conf(
            Some(&opts),
            &[
                json!({"name": "coder", "examples": ["write code", "fix my code"]}),
                json!({"name": "poet", "examples": ["a poem please"], "threshold": 0.9}),
            ],
        )
        .unwrap()
    }

    fn chat(text: &str) -> Value {
        json!({"messages": [{"role": "user", "content": "ignored poem"},
            {"role": "assistant", "content": "x"}, {"role": "user", "content": text}]})
    }

    #[test]
    fn picks_the_most_similar_instance() {
        let addr = server();
        let s = semantic(&addr, json!({}));
        let c = block_on(s.pick(Protocol::OpenaiChat, &chat("my code fails")));
        assert_eq!(c.index, 0);
        assert_eq!(
            c.headers[1],
            ("X-AI-Semantic-Picked-Instance".into(), "coder".into())
        );
        assert_eq!(c.headers[0].1, "coder:1.0000,poet:0.0199");
        let c = block_on(s.pick(Protocol::OpenaiChat, &chat("a poem about the poem")));
        assert_eq!(c.index, 1);
    }

    #[test]
    fn falls_back_below_thresholds_and_on_errors() {
        let addr = server();
        // nothing about code or poems: the scores stay under 0.95
        let s = semantic(&addr, json!({"threshold": 0.95, "fallback": "poet"}));
        let c = block_on(s.pick(Protocol::OpenaiChat, &chat("the weather today")));
        assert_eq!(c.index, 1);
        assert_eq!(c.headers[1].1, "fallback");
        // no user message
        let c = block_on(s.pick(
            Protocol::OpenaiChat,
            &json!({"messages": [{"role": "system", "content": "x"}]}),
        ));
        assert_eq!((c.index, c.headers.len()), (1, 0));
        // the embeddings refuse the credentials: the first instance, no headers
        let bad = Semantic::from_conf(
            Some(&json!({"embeddings": {"provider": "openai", "model": "m",
                "endpoint": format!("http://{addr}/v1/embeddings"), "auth": {}}})),
            &[
                json!({"name": "a", "examples": ["x"]}),
                json!({"name": "b", "examples": ["y"]}),
            ],
        )
        .unwrap();
        assert_eq!(
            block_on(bad.pick(Protocol::OpenaiChat, &chat("code"))),
            Choice {
                index: 0,
                headers: vec![]
            }
        );
    }

    #[test]
    fn configuration_errors_match_apisix() {
        let base = json!({"embeddings": {"provider": "openai", "model": "m", "auth": {}}});
        let insts = [json!({"name": "a", "examples": ["x"]})];
        let err = |opts: Option<Value>, insts: &[Value]| {
            Semantic::from_conf(opts.as_ref(), insts).unwrap_err()
        };
        assert_eq!(
            err(None, &insts),
            "must configure `semantic_opts.embeddings` when balancer algorithm is semantic"
        );
        assert_eq!(
            err(Some(base.clone()), &[json!({"name": "a"})]),
            "instance 'a': must configure non-empty `examples` for the semantic algorithm"
        );
        let mut f = base.clone();
        f["fallback"] = json!("zz");
        assert_eq!(
            err(Some(f), &insts),
            "`semantic_opts.fallback` names unknown instance 'zz'"
        );
        let mut az = base.clone();
        az["embeddings"]["provider"] = json!("azure-openai");
        assert!(err(Some(az.clone()), &insts)
            .starts_with("must configure `semantic_opts.embeddings.endpoint`"));
        az["embeddings"]["endpoint"] = json!("https://r.openai.azure.com/");
        assert!(err(Some(az), &insts).contains("must include the full deployment path"));
        let mut ep = base.clone();
        ep["embeddings"]["endpoint"] = json!("host/path");
        assert_eq!(
            err(Some(ep), &insts),
            "invalid `semantic_opts.embeddings.endpoint`"
        );
        let mut gcp = base;
        gcp["embeddings"]["auth"] = json!({"gcp": {}});
        assert!(err(Some(gcp), &insts).contains("additional properties"));
    }

    #[test]
    fn embedding_answers_are_checked() {
        let ok = br#"{"data": [{"index": 1, "embedding": [3, 4]}, {"embedding": [1, 0]}]}"#;
        // the second item has no index: its position (1) is taken, 0 is missing
        assert!(parse_vectors(ok, 2).is_err());
        let ok =
            br#"{"data": [{"index": 1, "embedding": [3, 4]}, {"index": 0, "embedding": [1, 0]}]}"#;
        assert_eq!(
            parse_vectors(ok, 2).unwrap(),
            vec![vec![1.0, 0.0], vec![3.0, 4.0]]
        );
        for bad in [
            &br#"[]"#[..],
            br#"{"data": 5}"#,
            br#"{"data": [5]}"#,
            br#"{"data": [{"index": 2, "embedding": [1]}]}"#,
            br#"{"data": [{"index": 0.5, "embedding": [1]}]}"#,
            br#"{"data": [{"embedding": []}]}"#,
            br#"{"data": [{"embedding": ["x"]}]}"#,
            br#"{"data": {}}"#,
        ] {
            assert!(
                parse_vectors(bad, 1).is_err(),
                "{}",
                String::from_utf8_lossy(bad)
            );
        }
        assert_eq!(normalize(&[3.0, 4.0]), vec![0.6, 0.8]);
        assert_eq!(normalize(&[0.0, 0.0]), vec![0.0, 0.0]);
    }

    #[test]
    fn the_prompt_is_the_last_user_text() {
        let body = json!({"messages": [{"role": "user", "content": "first"},
            {"role": "user", "content": [{"type": "text", "text": "a"}, {"type": "image_url"}, {"type": "text", "text": "b"}]},
            {"role": "user", "content": ""}]});
        assert_eq!(
            last_user_message(Protocol::OpenaiChat, &body).as_deref(),
            Some("a b")
        );
        let converse = json!({"messages": [{"role": "user", "content": [{"text": "hola"}]}]});
        assert_eq!(
            last_user_message(Protocol::BedrockConverse, &converse).as_deref(),
            Some("hola")
        );
        assert_eq!(
            last_user_message(Protocol::OpenaiResponses, &json!({"input": "hi"})).as_deref(),
            Some("hi")
        );
    }
}
