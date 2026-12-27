// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `elasticsearch-logger`: indexes log entries in Elasticsearch through the
//! bulk API, as APISIX 3.21's elasticsearch-logger does. The index name may
//! hold a date (`{%Y.%m.%d}`) and variables (`$host`).

use super::batch::{Backlog, BatchConf, Batcher, ItemsFuture, SendError, Sink, SinkFuture};
use super::logger::Logger;
use super::{strftime, var_text, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError, PluginCtx, RequestInfo};
use crate::vars::Template;
use base64::Engine;
use log::error;
use rand::Rng;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::OnceCell;

const NAME: &str = "elasticsearch-logger";
static BACKLOG: Backlog = Backlog::new();

#[derive(Deserialize, JsonSchema)]
struct Field {
    index: String,
}

#[derive(Deserialize, JsonSchema)]
struct Auth {
    username: String,
    password: String,
}

/// The configuration's JSON Schema: its own fields, the logger's and
/// the batch's.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::merged([
        crate::plugins::schema::of::<Conf>(),
        super::logger::schema(),
        super::batch::schema(),
    ])
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    endpoint_addr: Option<String>,
    endpoint_addrs: Option<Vec<String>>,
    field: Field,
    auth: Option<Auth>,
    headers: Option<BTreeMap<String, String>>,
    timeout: Option<i64>,
    ssl_verify: Option<bool>,
}

/// Replaces `{strftime format}` (not `${var}`) with the current time.
fn with_time(index: &str, now: i64) -> String {
    let mut out = String::new();
    let mut rest = index;
    while let Some(open) = rest.find('{') {
        let escaped = rest[..open].ends_with('$');
        let Some(close) = rest[open..].find('}') else {
            break;
        };
        out.push_str(&rest[..open]);
        let inner = &rest[open + 1..open + close];
        if escaped {
            out.push_str(&rest[open..=open + close]);
        } else {
            out.push_str(&strftime(inner, now));
        }
        rest = &rest[open + close + 1..];
    }
    out.push_str(rest);
    out
}

/// The index of an entry: the date, then the variables.
fn index_name(index: &str, req: &RequestInfo, ctx: &PluginCtx) -> String {
    let now = crate::plugins::security::csrf::now() as i64;
    Template::parse(&with_time(index, now))
        .resolve(&|n| var_text(n, req, ctx))
        .0
}

struct EsSink {
    endpoints: Vec<String>,
    headers: reqwest::header::HeaderMap,
    client: reqwest::Client,
    /// The server's major version, asked once: None when it could not be told.
    version: OnceCell<Option<String>>,
}

impl EsSink {
    fn endpoint(&self) -> &str {
        let i = rand::thread_rng().gen_range(0..self.endpoints.len());
        &self.endpoints[i]
    }

    async fn major_version(&self) -> Option<String> {
        let res = self
            .client
            .get(self.endpoint())
            .headers(self.headers.clone())
            .send()
            .await;
        let fail = |e: String| {
            error!("failed to get Elasticsearch version: {e}");
            None
        };
        let res = match res {
            Ok(r) => r,
            Err(e) => return fail(e.to_string()),
        };
        let status = res.status().as_u16();
        let body = res.text().await.unwrap_or_default();
        if status != 200 {
            return fail(format!("server returned status: {status}, body: {body}"));
        }
        let number = serde_json::from_str::<Value>(&body)
            .ok()
            .and_then(|v| v["version"]["number"].as_str().map(str::to_string));
        match number.as_deref().and_then(|n| n.split_once('.')) {
            Some((major, _)) if major.chars().all(|c| c.is_ascii_digit()) && !major.is_empty() => {
                Some(major.to_string())
            }
            _ => fail("failed to get version from response body".into()),
        }
    }

    /// The bulk body: an action line and a document line per entry.
    fn bulk(entries: &[Value], version: Option<&str>) -> String {
        let mut out = String::new();
        for e in entries {
            let mut action = json!({"index": {"_index": e["index"]}});
            if matches!(version, Some("5" | "6")) {
                action["index"]["_type"] = json!("_doc");
            }
            out.push_str(&action.to_string());
            out.push('\n');
            out.push_str(&e["doc"].to_string());
            out.push('\n');
        }
        out
    }
}

/// The outcome of a bulk answer with `"errors": true`: which entries to
/// send again (429 and 5xx), and a summary without the documents.
fn bulk_failures(answer: &Value, sent: usize) -> SendError {
    let Some(items) = answer["items"].as_array() else {
        // nothing tells which documents went in: resending could double them
        return SendError::Some {
            message: format!("bulk answer reports errors without items for {sent} documents"),
            retry: Vec::new(),
        };
    };
    let mut retry = Vec::new();
    let mut failed = 0;
    let mut kinds: Vec<String> = Vec::new();
    for (i, item) in items.iter().enumerate().take(sent) {
        // {"index": {...}}, {"create": {...}}: one action per item
        let Some(result) = item.as_object().and_then(|o| o.values().next()) else {
            continue;
        };
        let status = result["status"].as_u64().unwrap_or(0);
        if (200..300).contains(&status) {
            continue;
        }
        failed += 1;
        if status == 429 || status >= 500 {
            retry.push(i);
        }
        let kind = result["error"]["type"].as_str().unwrap_or("unknown");
        let label = format!("{status} {kind}");
        if !kinds.contains(&label) {
            kinds.push(label);
        }
    }
    SendError::Some {
        message: format!(
            "elasticsearch refused {failed} of {sent} documents ({}), {} to retry",
            kinds.join(", "),
            retry.len()
        ),
        retry,
    }
}

impl Sink for EsSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            self.send_items(entries, batch_max_size)
                .await
                .map_err(|e| match e {
                    SendError::All(m) | SendError::Some { message: m, .. } => m,
                })
        })
    }

    fn send_items<'a>(&'a self, entries: &'a [Value], _: usize) -> ItemsFuture<'a> {
        Box::pin(async move {
            let version = self.version.get_or_init(|| self.major_version()).await;
            let res = self
                .client
                .post(format!("{}/_bulk", self.endpoint()))
                .header("content-type", "application/x-ndjson")
                .header("accept", "application/vnd.elasticsearch+json")
                .headers(self.headers.clone())
                .body(Self::bulk(entries, version.as_deref()))
                .send()
                .await
                .map_err(|e| SendError::All(e.to_string()))?;
            let status = res.status().as_u16();
            let body = res.text().await.unwrap_or_default();
            if status != 200 {
                return Err(SendError::All(format!(
                    "elasticsearch server returned status: {status}, body: {body}"
                )));
            }
            // 200 also answers a bulk whose documents were refused one by one
            match serde_json::from_str::<Value>(&body) {
                Ok(answer) if answer["errors"] == Value::Bool(true) => {
                    Err(bulk_failures(&answer, entries.len()))
                }
                _ => Ok(()),
            }
        })
    }
}

pub struct ElasticsearchLogger;

impl ElasticsearchLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let endpoints = match (c.endpoint_addr, c.endpoint_addrs) {
            (Some(a), None) => vec![a],
            (None, Some(list)) if !list.is_empty() => list,
            _ => return Err(invalid(NAME, "set endpoint_addr or endpoint_addrs")),
        };
        for e in &endpoints {
            let ok = reqwest::Url::parse(e)
                .is_ok_and(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some());
            if !ok || e.ends_with('/') {
                return Err(invalid(
                    NAME,
                    format!("endpoint {e:?} is not an http(s) URL without a trailing /"),
                ));
            }
        }
        let mut headers = reqwest::header::HeaderMap::new();
        if let Some(a) = &c.auth {
            if a.username.is_empty() || a.password.is_empty() {
                return Err(invalid(NAME, "auth needs a username and a password"));
            }
            let token = base64::engine::general_purpose::STANDARD
                .encode(format!("{}:{}", a.username, a.password));
            headers.insert(
                "authorization",
                format!("Basic {token}")
                    .parse()
                    .map_err(|e| invalid(NAME, e))?,
            );
        }
        if let Some(h) = &c.headers {
            if h.is_empty() {
                return Err(invalid(NAME, "headers must not be empty"));
            }
            for (k, v) in h {
                if k.contains(':') || v.is_empty() {
                    return Err(invalid(NAME, format!("bad header {k:?}")));
                }
                let name = reqwest::header::HeaderName::from_bytes(k.as_bytes())
                    .map_err(|_| invalid(NAME, format!("bad header {k:?}")))?;
                headers.insert(
                    name,
                    v.parse()
                        .map_err(|_| invalid(NAME, format!("bad header {k:?}")))?,
                );
            }
        }
        let timeout = c.timeout.unwrap_or(10);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let client = reqwest::Client::builder()
            .timeout(Duration::from_secs(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify.unwrap_or(true))
            .build()
            .map_err(|e| invalid(NAME, e))?;
        let sink = EsSink {
            endpoints,
            headers,
            client,
            version: OnceCell::new(),
        };
        let index = c.field.index;
        Ok(BatchedLogger {
            name: NAME,
            priority: 413,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, NAME, conf)?,
                Arc::new(sink),
                &BACKLOG,
            ),
            original: false,
            envelope: Some(Box::new(
                move |doc, req, ctx| json!({"index": index_name(&index, req, ctx), "doc": doc}),
            )),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{http_response, http_server, Req};

    #[test]
    fn index_names_take_the_date_and_variables() {
        // 2026-12-20
        assert_eq!(with_time("logs-{%Y.%m.%d}", 1797796515), "logs-2026.12.20");
        assert_eq!(with_time("a-${host}-{%Y}", 1797796515), "a-${host}-2026");
        let ctx = PluginCtx::default();
        let name = index_name("svc-$host-${route_id}", &Req::get("/").info(), &ctx);
        assert_eq!(name, "svc-api.example.com-r1");
    }

    #[test]
    fn bulk_lines_carry_the_type_for_old_servers() {
        let e = [json!({"index": "i", "doc": {"a": 1}})];
        assert_eq!(
            EsSink::bulk(&e, Some("8")),
            "{\"index\":{\"_index\":\"i\"}}\n{\"a\":1}\n"
        );
        assert_eq!(
            EsSink::bulk(&e, Some("6")),
            "{\"index\":{\"_index\":\"i\",\"_type\":\"_doc\"}}\n{\"a\":1}\n"
        );
    }

    #[tokio::test]
    async fn asks_the_version_once_then_posts_bulks_with_auth() {
        let (addr, seen) = http_server(|raw| {
            if raw.starts_with("GET") {
                http_response(200, &[], r#"{"version":{"number":"6.8.0"}}"#)
            } else {
                http_response(200, &[], "{}")
            }
        });
        let conf = json!({"endpoint_addr": format!("http://{addr}"), "field": {"index": "x"},
            "auth": {"username": "u", "password": "p"}, "headers": {"X-Tenant": "t"}});
        assert!(ElasticsearchLogger::from_conf(&conf).is_ok());
        let mut headers = reqwest::header::HeaderMap::new();
        headers.insert("authorization", "Basic dTpw".parse().unwrap());
        headers.insert("x-tenant", "t".parse().unwrap());
        let sink = EsSink {
            endpoints: vec![format!("http://{addr}")],
            headers,
            client: reqwest::Client::new(),
            version: OnceCell::new(),
        };
        let e = [json!({"index": "i", "doc": {"a": 1}})];
        sink.send(&e, 1).await.unwrap();
        sink.send(&e, 1).await.unwrap();
        let seen = seen.lock().unwrap();
        assert_eq!(seen.len(), 3, "one version request, two bulks");
        let bulk = seen[1].to_ascii_lowercase();
        assert!(bulk.starts_with("post /_bulk http/1.1\r\n"), "{bulk}");
        assert!(bulk.contains("\r\ncontent-type: application/x-ndjson\r\n"));
        assert!(bulk.contains("\r\nauthorization: basic dtpw\r\n"));
        assert!(bulk.contains("\r\nx-tenant: t\r\n"));
        assert!(seen[1].contains("\"_type\":\"_doc\""));
    }

    #[tokio::test]
    async fn non_200_fails_the_batch() {
        let (addr, _) = http_server(|raw| {
            if raw.starts_with("GET") {
                http_response(500, &[], "")
            } else {
                http_response(400, &[], "bad")
            }
        });
        let sink = EsSink {
            endpoints: vec![format!("http://{addr}")],
            headers: Default::default(),
            client: reqwest::Client::new(),
            version: OnceCell::new(),
        };
        let err = sink
            .send(&[json!({"index": "i", "doc": {}})], 1)
            .await
            .unwrap_err();
        assert_eq!(err, "elasticsearch server returned status: 400, body: bad");
    }

    fn bulk_sink(answer: &'static str) -> (EsSink, std::sync::Arc<std::sync::Mutex<Vec<String>>>) {
        let (addr, seen) = http_server(move |raw| {
            if raw.starts_with("GET") {
                http_response(200, &[], r#"{"version":{"number":"8.0.0"}}"#)
            } else {
                http_response(200, &[], answer)
            }
        });
        let sink = EsSink {
            endpoints: vec![format!("http://{addr}")],
            headers: Default::default(),
            client: reqwest::Client::new(),
            version: OnceCell::new(),
        };
        (sink, seen)
    }

    #[tokio::test]
    async fn refused_documents_fail_the_batch() {
        let (sink, _) = bulk_sink(
            r#"{"errors":true,"items":[{"index":{"status":400,"error":{"type":"mapper_parsing_exception","reason":"secret-in-reason"}}}]}"#,
        );
        let err = sink
            .send_items(&[json!({"index": "i", "doc": {"a": 1}})], 1)
            .await
            .unwrap_err();
        let SendError::Some { message, retry } = err else {
            panic!("{err:?}")
        };
        assert!(retry.is_empty(), "a mapping error does not get better");
        assert!(message.contains("1 of 1"), "{message}");
        assert!(message.contains("mapper_parsing_exception"), "{message}");
        assert!(!message.contains("secret-in-reason"), "{message}");
        // send, as the batcher's plain callers see it
        assert!(sink
            .send(&[json!({"index": "i", "doc": {}})], 1)
            .await
            .is_err());
    }

    #[tokio::test]
    async fn only_documents_that_may_succeed_later_are_retried() {
        let (sink, _) = bulk_sink(
            r#"{"errors":true,"items":[
                {"index":{"status":201}},
                {"index":{"status":429,"error":{"type":"es_rejected_execution_exception"}}},
                {"create":{"status":400,"error":{"type":"mapper_parsing_exception"}}},
                {"index":{"status":503,"error":{"type":"unavailable_shards_exception"}}}]}"#,
        );
        let e: Vec<Value> = (0..4)
            .map(|i| json!({"index": "i", "doc": {"n": i}}))
            .collect();
        let err = sink.send_items(&e, 4).await.unwrap_err();
        let SendError::Some { message, retry } = err else {
            panic!("{err:?}")
        };
        assert_eq!(retry, [1, 3]);
        assert!(message.contains("3 of 4"), "{message}");
    }

    #[tokio::test]
    async fn an_answer_without_errors_is_delivery() {
        let (sink, _) = bulk_sink(r#"{"errors":false,"items":[{"index":{"status":201}}]}"#);
        sink.send_items(&[json!({"index": "i", "doc": {}})], 1)
            .await
            .unwrap();
    }

    #[test]
    fn configuration() {
        let ok = json!({"endpoint_addr": "http://es:9200", "field": {"index": "i"}});
        assert!(ElasticsearchLogger::from_conf(&ok).is_ok());
        for bad in [
            json!({"field": {"index": "i"}}),
            json!({"endpoint_addr": "http://es:9200"}),
            json!({"endpoint_addr": "http://es:9200/", "field": {"index": "i"}}),
            json!({"endpoint_addr": "http://a", "endpoint_addrs": ["http://b"], "field": {"index": "i"}}),
            json!({"endpoint_addrs": [], "field": {"index": "i"}}),
            json!({"endpoint_addr": "http://a", "field": {"index": "i"}, "auth": {"username": "u"}}),
            json!({"endpoint_addr": "http://a", "field": {"index": "i"}, "headers": {}}),
            json!({"endpoint_addr": "http://a", "field": {"index": "i"}, "headers": {"a:b": "c"}}),
            json!({"endpoint_addr": "http://a", "field": {"index": "i"}, "timeout": 0}),
        ] {
            assert!(ElasticsearchLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
