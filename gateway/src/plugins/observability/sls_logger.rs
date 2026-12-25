// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `sls-logger`: sends log entries to Alibaba Cloud Log Service as RFC 5424
//! syslog messages over TLS, as APISIX 3.21's sls-logger does. The project,
//! logstore and access key travel in each message's structured data.
//!
//! Differences: one connection per batch (APISIX keeps it alive in a pool);
//! the APP-NAME stays `apisix`, so existing SLS queries keep matching.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::{civil, var_text, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError, PluginCtx, RequestInfo};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::io::Write;
use std::net::{TcpStream, ToSocketAddrs};
use std::sync::Arc;
use std::time::Duration;

const NAME: &str = "sls-logger";
static BACKLOG: Backlog = Backlog::new();
/// Facility SYSLOG (5) and severity INFO (6).
const PRI: u32 = 5 * 8 + 6;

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
    host: String,
    port: i64,
    project: String,
    logstore: String,
    access_key_id: String,
    access_key_secret: String,
    timeout: Option<i64>,
    ssl_verify: Option<bool>,
}

/// log-util's get_rfc3339_zulu_timestamp: `2026-12-21T02:56:50.123Z`.
fn rfc3339_zulu(secs: f64) -> String {
    let whole = secs.floor();
    let (y, mo, d, h, mi, s) = civil(whole as i64);
    let ms = ((secs - whole) * 1000.0).floor() as i64;
    format!("{y:04}-{mo:02}-{d:02}T{h:02}:{mi:02}:{s:02}.{ms:03}Z")
}

/// One message, as APISIX's rfc5424.encode writes it (values not escaped).
fn encode(
    secs: f64,
    hostname: Option<&str>,
    pid: u32,
    structured: &[(&str, &str)],
    msg: &str,
) -> String {
    let mut sd = String::from("[logservice");
    for (name, value) in structured {
        sd.push_str(&format!(" {name}=\"{value}\""));
    }
    sd.push(']');
    format!(
        "<{PRI}>1 {} {} apisix {pid} - {sd} {msg}\n",
        rfc3339_zulu(secs),
        hostname.unwrap_or("-"),
    )
}

fn now() -> f64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs_f64())
        .unwrap_or_default()
}

struct SlsSink {
    host: String,
    port: u16,
    verify: bool,
    timeout: Duration,
}

impl SlsSink {
    /// Connects, handshakes, sends and closes; blocking (blocking pool).
    fn deliver(&self, data: &[u8]) -> Result<(), String> {
        let (host, port) = (&self.host, self.port);
        let fail = |what: &str, e: &dyn std::fmt::Display| {
            format!("{what} TCP server: host[{host}] port[{port}] err: {e}")
        };
        let addr = (host.as_str(), port)
            .to_socket_addrs()
            .map_err(|e| fail("failed to connect to", &e))?
            .next()
            .ok_or_else(|| fail("failed to connect to", &"no address"))?;
        let stream = TcpStream::connect_timeout(&addr, self.timeout)
            .map_err(|e| fail("failed to connect to", &e))?;
        let _ = stream.set_write_timeout(Some(self.timeout));
        let _ = stream.set_read_timeout(Some(self.timeout));
        let handshake = |e: &dyn std::fmt::Display| fail("failed to perform TLS handshake to", e);
        let mut builder = openssl::ssl::SslConnector::builder(openssl::ssl::SslMethod::tls())
            .map_err(|e| handshake(&e))?;
        if !self.verify {
            builder.set_verify(openssl::ssl::SslVerifyMode::NONE);
        }
        let mut config = builder.build().configure().map_err(|e| handshake(&e))?;
        config.set_verify_hostname(self.verify);
        let mut tls = config.connect(host, stream).map_err(|e| handshake(&e))?;
        tls.write_all(data)
            .map_err(|e| fail("failed to send data to", &e))?;
        let _ = tls.shutdown();
        Ok(())
    }
}

impl Sink for Arc<SlsSink> {
    fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
        // The envelope made each entry its syslog message.
        let data: String = entries.iter().filter_map(Value::as_str).collect();
        let sink = self.clone();
        Box::pin(async move {
            tokio::task::spawn_blocking(move || sink.deliver(data.as_bytes()))
                .await
                .map_err(|e| e.to_string())?
        })
    }
}

pub struct SlsLogger;

impl SlsLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let port = u16::try_from(c.port).map_err(|_| invalid(NAME, "port must be 0 to 65535"))?;
        let timeout = c.timeout.unwrap_or(5000);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let structured = [
            ("project", c.project),
            ("logstore", c.logstore),
            ("access-key-id", c.access_key_id),
            ("access-key-secret", c.access_key_secret),
        ];
        let envelope: super::Envelope =
            Box::new(move |entry: Value, req: &RequestInfo, ctx: &PluginCtx| {
                let sd: Vec<(&str, &str)> =
                    structured.iter().map(|(k, v)| (*k, v.as_str())).collect();
                let host = var_text("host", req, ctx);
                Value::from(encode(
                    now(),
                    host.as_deref(),
                    std::process::id(),
                    &sd,
                    &entry.to_string(),
                ))
            });
        Ok(BatchedLogger {
            name: NAME,
            priority: 406,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, NAME, conf)?,
                Arc::new(Arc::new(SlsSink {
                    host: c.host,
                    port,
                    verify: c.ssl_verify.unwrap_or(true),
                    timeout: Duration::from_millis(timeout as u64),
                })),
                &BACKLOG,
            ),
            original: false,
            envelope: Some(envelope),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::tls::testcert::self_signed;
    use openssl::ssl::{SslAcceptor, SslMethod};
    use serde_json::json;
    use std::io::Read;
    use std::net::TcpListener;

    #[test]
    fn messages_are_rfc5424_as_apisix_writes_them() {
        // 2026-12-20 19:55:15.25 UTC (exact in binary: ms are floored, as in Lua)
        let line = encode(
            1797796515.25,
            Some("api.test"),
            42,
            &[
                ("project", "p"),
                ("logstore", "l"),
                ("access-key-id", "i"),
                ("access-key-secret", "s"),
            ],
            r#"{"a":1}"#,
        );
        assert_eq!(
            line,
            "<46>1 2026-12-20T19:55:15.250Z api.test apisix 42 - [logservice project=\"p\" \
             logstore=\"l\" access-key-id=\"i\" access-key-secret=\"s\"] {\"a\":1}\n"
        );
        assert!(encode(0.0, None, 1, &[], "m")
            .starts_with("<46>1 1970-01-01T00:00:00.000Z - apisix 1 - [logservice] m"));
    }

    fn tls_server() -> (u16, std::sync::mpsc::Receiver<String>) {
        let (cert, key) = self_signed(&["sls.test"]);
        let mut acc = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
        acc.set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
            .unwrap();
        acc.set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
            .unwrap();
        let acc = acc.build();
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(mut tls) = acc.accept(stream.unwrap()) else {
                    continue;
                };
                let mut got = String::new();
                let _ = tls.read_to_string(&mut got);
                tx.send(got).unwrap();
            }
        });
        (port, rx)
    }

    #[tokio::test]
    async fn a_batch_is_one_tls_connection() {
        let (port, rx) = tls_server();
        let sink = Arc::new(SlsSink {
            host: "127.0.0.1".into(),
            port,
            verify: false,
            timeout: Duration::from_secs(2),
        });
        sink.send(&[json!("one\n"), json!("two\n")], 2)
            .await
            .unwrap();
        assert_eq!(
            rx.recv_timeout(Duration::from_secs(2)).unwrap(),
            "one\ntwo\n"
        );

        // a certificate it cannot verify fails the batch
        let strict = Arc::new(SlsSink {
            host: "127.0.0.1".into(),
            port,
            verify: true,
            timeout: Duration::from_secs(2),
        });
        let err = strict.send(&[json!("x\n")], 1).await.unwrap_err();
        assert!(
            err.starts_with("failed to perform TLS handshake to TCP server"),
            "{err}"
        );
    }

    #[test]
    fn configuration() {
        let ok = json!({"host": "h", "port": 10009, "project": "p", "logstore": "l",
            "access_key_id": "i", "access_key_secret": "s"});
        assert!(SlsLogger::from_conf(&ok).is_ok());
        for (k, v) in [
            ("port", json!(70000)),
            ("timeout", json!(0)),
            ("project", json!(null)),
        ] {
            let mut bad = ok.clone();
            if v.is_null() {
                bad.as_object_mut().unwrap().remove(k);
            } else {
                bad[k] = v;
            }
            assert!(SlsLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
