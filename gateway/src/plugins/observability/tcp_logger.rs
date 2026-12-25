// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `tcp-logger`: sends log batches over TCP (or TLS), one connection per
//! batch, as APISIX 3.21's tcp-logger does.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::{object_or_array, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::io::Write;
use std::net::{TcpStream, ToSocketAddrs};
use std::sync::Arc;
use std::time::Duration;

const NAME: &str = "tcp-logger";
static BACKLOG: Backlog = Backlog::new();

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
    #[serde(default)]
    tls: bool,
    /// The server name sent in the TLS handshake.
    tls_options: Option<String>,
    timeout: Option<i64>,
}

struct TcpSink {
    host: String,
    port: u16,
    tls: bool,
    server_name: Option<String>,
    timeout: Duration,
}

impl TcpSink {
    /// Connects, sends and closes; blocking (runs on the blocking pool).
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
        if !self.tls {
            let mut stream = stream;
            return stream
                .write_all(data)
                .map_err(|e| fail("failed to send data to", &e));
        }
        // as APISIX: the certificate is not verified
        let mut builder = openssl::ssl::SslConnector::builder(openssl::ssl::SslMethod::tls())
            .map_err(|e| fail("failed to perform TLS handshake to", &e))?;
        builder.set_verify(openssl::ssl::SslVerifyMode::NONE);
        let mut config = builder
            .build()
            .configure()
            .map_err(|e| fail("failed to perform TLS handshake to", &e))?;
        config.set_use_server_name_indication(self.server_name.is_some());
        config.set_verify_hostname(false);
        let mut tls = config
            .connect(self.server_name.as_deref().unwrap_or(""), stream)
            .map_err(|e| fail("failed to perform TLS handshake to", &e))?;
        tls.write_all(data)
            .map_err(|e| fail("failed to send data to", &e))?;
        let _ = tls.shutdown();
        Ok(())
    }
}

impl Sink for Arc<TcpSink> {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        let data = object_or_array(entries, batch_max_size);
        let sink = self.clone();
        Box::pin(async move {
            tokio::task::spawn_blocking(move || sink.deliver(data.as_bytes()))
                .await
                .map_err(|e| e.to_string())?
        })
    }
}

pub struct TcpLogger;

impl TcpLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let port = u16::try_from(c.port).map_err(|_| invalid(NAME, "port must be 0 to 65535"))?;
        let timeout = c.timeout.unwrap_or(1000);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let sink = Arc::new(TcpSink {
            host: c.host,
            port,
            tls: c.tls,
            server_name: c.tls_options,
            timeout: Duration::from_millis(timeout as u64),
        });
        Ok(BatchedLogger {
            name: NAME,
            priority: 405,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, NAME, conf)?,
                Arc::new(sink),
                &BACKLOG,
            ),
            original: false,
            envelope: None,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::io::Read;
    use std::net::TcpListener;

    fn sink(port: u16, tls: bool) -> Arc<TcpSink> {
        Arc::new(TcpSink {
            host: "127.0.0.1".into(),
            port,
            tls,
            server_name: tls.then(|| "logs.test".into()),
            timeout: Duration::from_secs(2),
        })
    }

    #[tokio::test]
    async fn a_batch_is_one_connection_with_json() {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = l.local_addr().unwrap().port();
        let got = std::thread::spawn(move || {
            let (mut c, _) = l.accept().unwrap();
            let mut s = String::new();
            c.read_to_string(&mut s).unwrap();
            s
        });
        sink(port, false)
            .send(&[json!({"a": 1}), json!({"b": 2})], 10)
            .await
            .unwrap();
        assert_eq!(got.join().unwrap(), r#"[{"a":1},{"b":2}]"#);
    }

    #[tokio::test]
    async fn tls_sends_the_server_name_and_skips_verification() {
        use openssl::ssl::{SslAcceptor, SslMethod};
        let (cert, key) = crate::tls::testcert::self_signed(&["other.test"]);
        let mut acceptor = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
        let cert = openssl::x509::X509::from_pem(cert.as_bytes()).unwrap();
        let key = openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap();
        acceptor.set_certificate(&cert).unwrap();
        acceptor.set_private_key(&key).unwrap();
        let acceptor = acceptor.build();
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = l.local_addr().unwrap().port();
        let got = std::thread::spawn(move || {
            let (c, _) = l.accept().unwrap();
            let mut tls = acceptor.accept(c).unwrap();
            let sni = tls
                .ssl()
                .servername(openssl::ssl::NameType::HOST_NAME)
                .map(str::to_string);
            let mut s = String::new();
            let _ = tls.read_to_string(&mut s);
            (sni, s)
        });
        sink(port, true).send(&[json!({"a": 1})], 1).await.unwrap();
        assert_eq!(
            got.join().unwrap(),
            (Some("logs.test".into()), r#"{"a":1}"#.into())
        );
    }

    #[tokio::test]
    async fn a_closed_port_fails_the_batch() {
        let err = sink(1, false).send(&[json!(1)], 1).await.unwrap_err();
        assert!(
            err.starts_with("failed to connect to TCP server: host[127.0.0.1] port[1]"),
            "{err}"
        );
    }

    #[test]
    fn configuration() {
        assert!(TcpLogger::from_conf(&json!({"host": "l", "port": 5140})).is_ok());
        for bad in [
            json!({"host": "l"}),
            json!({"port": 1}),
            json!({"host": "l", "port": 70000}),
            json!({"host": "l", "port": 1, "timeout": 0}),
        ] {
            assert!(TcpLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
