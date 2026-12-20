//! `http-logger`: POSTs log entries in batches to an HTTP(S) server, as
//! APISIX 3.21's http-logger does.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use serde::Deserialize;
use serde_json::Value;
use std::sync::Arc;
use std::time::Duration;

const NAME: &str = "http-logger";
static BACKLOG: Backlog = Backlog::new();

#[derive(Deserialize)]
struct Conf {
    uri: String,
    auth_header: Option<String>,
    timeout: Option<i64>,
    concat_method: Option<String>,
    #[serde(default)]
    ssl_verify: bool,
}

struct HttpSink {
    uri: reqwest::Url,
    auth_header: Option<String>,
    json: bool,
    client: reqwest::Client,
}

impl HttpSink {
    /// The request body: one object, a JSON array, or one object per line.
    fn encode(&self, entries: &[Value], batch_max_size: usize) -> String {
        if batch_max_size == 1 {
            return entries.first().map(Value::to_string).unwrap_or_default();
        }
        if self.json {
            Value::from(entries.to_vec()).to_string()
        } else {
            entries
                .iter()
                .map(Value::to_string)
                .collect::<Vec<_>>()
                .join("\n")
        }
    }
}

impl Sink for HttpSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            let host = self.uri.host_str().unwrap_or_default();
            let port = self.uri.port_or_known_default().unwrap_or(80);
            let mut req = self
                .client
                .post(self.uri.clone())
                .header(
                    "content-type",
                    if self.json {
                        "application/json"
                    } else {
                        "text/plain"
                    },
                )
                .body(self.encode(entries, batch_max_size));
            if let Some(a) = &self.auth_header {
                req = req.header("authorization", a);
            }
            let res = req
                .send()
                .await
                .map_err(|e| format!("error while sending data to [{host}] port[{port}] {e}"))?;
            let status = res.status().as_u16();
            if status >= 400 {
                let body = res.text().await.unwrap_or_default();
                return Err(format!(
                    "server returned status code[{status}] host[{host}] port[{port}] body[{body}]"
                ));
            }
            Ok(())
        })
    }
}

#[derive(Debug)]
pub struct HttpLogger {
    logger: Logger,
    batcher: Batcher,
}

impl HttpLogger {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let uri = reqwest::Url::parse(&c.uri)
            .ok()
            .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            .ok_or_else(|| invalid(NAME, format!("uri {:?} is not an http(s) URL", c.uri)))?;
        let timeout = c.timeout.unwrap_or(3);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let json = match c.concat_method.as_deref() {
            None | Some("json") => true,
            Some("new_line") => false,
            Some(m) => {
                return Err(invalid(
                    NAME,
                    format!("concat_method {m:?} is not json or new_line"),
                ))
            }
        };
        let client = reqwest::Client::builder()
            .timeout(Duration::from_secs(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        let sink = HttpSink {
            uri,
            auth_header: c.auth_header,
            json,
            client,
        };
        Ok(HttpLogger {
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, "http logger", conf)?,
                Arc::new(sink),
                &BACKLOG,
            ),
        })
    }
}

impl Plugin for HttpLogger {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        410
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{http_response, http_server};
    use serde_json::json;

    fn sink(json: bool, uri: &str, auth: Option<&str>) -> HttpSink {
        HttpSink {
            uri: reqwest::Url::parse(uri).unwrap(),
            auth_header: auth.map(str::to_string),
            json,
            client: reqwest::Client::new(),
        }
    }

    #[test]
    fn batches_are_encoded_by_concat_method() {
        let e = [json!({"a": 1}), json!({"b": 2})];
        let j = sink(true, "http://l/", None);
        assert_eq!(j.encode(&e[..1], 1), r#"{"a":1}"#);
        assert_eq!(j.encode(&e[..1], 10), r#"[{"a":1}]"#);
        assert_eq!(j.encode(&e, 10), r#"[{"a":1},{"b":2}]"#);
        let n = sink(false, "http://l/", None);
        assert_eq!(n.encode(&e, 10), "{\"a\":1}\n{\"b\":2}");
    }

    #[tokio::test]
    async fn posts_with_content_type_and_auth_header() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let s = sink(false, &format!("http://{addr}/logs?x=1"), Some("Bearer t"));
        s.send(&[json!({"a": 1}), json!({"b": 2})], 2)
            .await
            .unwrap();
        let raw = seen.lock().unwrap()[0].to_ascii_lowercase();
        assert!(raw.starts_with("post /logs?x=1 http/1.1\r\n"), "{raw}");
        assert!(raw.contains("\r\ncontent-type: text/plain\r\n"));
        assert!(raw.contains("\r\nauthorization: bearer t\r\n"));
        assert!(raw.ends_with("\r\n\r\n{\"a\":1}\n{\"b\":2}"));
    }

    #[tokio::test]
    async fn error_statuses_fail_the_batch() {
        let (addr, _) = http_server(|_| http_response(503, &[], "busy"));
        let s = sink(true, &format!("http://{addr}/"), None);
        let err = s.send(&[json!(1)], 1).await.unwrap_err();
        assert!(err.starts_with("server returned status code[503]"), "{err}");
        assert!(err.ends_with("body[busy]"), "{err}");
    }

    #[test]
    fn configuration() {
        assert!(HttpLogger::from_conf(&json!({"uri": "http://l/"})).is_ok());
        for bad in [
            json!({}),
            json!({"uri": "tcp://l/"}),
            json!({"uri": "http://l/", "timeout": 0}),
            json!({"uri": "http://l/", "concat_method": "csv"}),
            json!({"uri": "http://l/", "batch_max_size": 0}),
            json!({"uri": "http://l/", "log_format": 1}),
        ] {
            assert!(HttpLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
