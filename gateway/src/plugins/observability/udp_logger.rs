// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `udp-logger`: sends each log batch as one UDP datagram, as APISIX 3.21's
//! udp-logger does.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::{object_or_array, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::Arc;
use std::time::Duration;
use tokio::net::UdpSocket;

const NAME: &str = "udp-logger";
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
    timeout: Option<i64>,
}

struct UdpSink {
    host: String,
    port: u16,
    timeout: Duration,
}

impl UdpSink {
    async fn deliver(&self, data: &[u8]) -> Result<(), String> {
        let (host, port) = (&self.host, self.port);
        let fail = |what: &str, e: &dyn std::fmt::Display| {
            format!("{what} UDP server: host[{host}] port[{port}] err: {e}")
        };
        let addr = tokio::net::lookup_host((host.as_str(), port))
            .await
            .map_err(|e| fail("failed to connect to", &e))?
            .next()
            .ok_or_else(|| fail("failed to connect to", &"no address"))?;
        let local = if addr.is_ipv4() {
            "0.0.0.0:0"
        } else {
            "[::]:0"
        };
        let sock = UdpSocket::bind(local)
            .await
            .map_err(|e| fail("failed to connect to", &e))?;
        sock.connect(addr)
            .await
            .map_err(|e| fail("failed to connect to", &e))?;
        match tokio::time::timeout(self.timeout, sock.send(data)).await {
            Ok(Ok(_)) => Ok(()),
            Ok(Err(e)) => Err(fail("failed to send data to", &e)),
            Err(e) => Err(fail("failed to send data to", &e)),
        }
    }
}

impl Sink for UdpSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            let data = object_or_array(entries, batch_max_size);
            self.deliver(data.as_bytes()).await
        })
    }
}

pub struct UdpLogger;

impl UdpLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let port = u16::try_from(c.port).map_err(|_| invalid(NAME, "port must be 0 to 65535"))?;
        let timeout = c.timeout.unwrap_or(3);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let sink = UdpSink {
            host: c.host,
            port,
            timeout: Duration::from_secs(timeout as u64),
        };
        Ok(BatchedLogger {
            name: NAME,
            priority: 400,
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

    #[tokio::test]
    async fn a_batch_is_one_datagram() {
        let server = std::net::UdpSocket::bind("127.0.0.1:0").unwrap();
        server
            .set_read_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let sink = UdpSink {
            host: "127.0.0.1".into(),
            port: server.local_addr().unwrap().port(),
            timeout: Duration::from_secs(1),
        };
        sink.send(&[json!({"a": 1})], 1).await.unwrap();
        sink.send(&[json!(1), json!(2)], 5).await.unwrap();
        let mut buf = [0u8; 1024];
        let n = server.recv(&mut buf).unwrap();
        assert_eq!(&buf[..n], br#"{"a":1}"#);
        let n = server.recv(&mut buf).unwrap();
        assert_eq!(&buf[..n], b"[1,2]");
    }

    #[test]
    fn configuration() {
        assert!(UdpLogger::from_conf(&json!({"host": "l", "port": 514})).is_ok());
        for bad in [
            json!({"host": "l"}),
            json!({"host": "l", "port": -1}),
            json!({"host": "l", "port": 1, "timeout": 0}),
        ] {
            assert!(UdpLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
