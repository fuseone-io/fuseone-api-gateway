// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `syslog`: sends log entries to a syslog server as RFC 5424 lines, over
//! TCP or UDP, as APISIX 3.21's syslog plugins (HTTP and stream) do.
//!
//! An entry becomes `<46>1 <time> <host> apisix <pid> - - <json>\n` when
//! the request is logged; the batch processor gathers the lines, and each
//! batch goes to a socket logger (lua-resty-logger-socket's): its text is
//! kept in a buffer until the buffer would reach `flush_limit` bytes, and
//! then the buffer is sent whole. Over TCP the connection is kept open and
//! used again; over UDP each send is one datagram. A text that would take
//! the buffer past `drop_limit` is dropped (the buffer is sent). Sending is
//! tried four times, 100 ms apart; a buffer that could not be sent is
//! dropped, and the error is reported with the next batch.
//!
//! With the default `flush_limit` (4096), entries wait in the buffer until
//! about 4 KB of them have gathered: set `flush_limit: 1` to send each
//! batch as it comes.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::{civil, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError, PluginCtx, RequestInfo};
use log::error;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::io::{AsyncWrite, AsyncWriteExt};
use tokio::net::{TcpStream, UdpSocket};

const NAME: &str = "syslog";
static BACKLOG: Backlog = Backlog::new();
static STREAM_BACKLOG: Backlog = Backlog::new();

/// lua-resty-logger-socket's retries: connecting and sending are each
/// tried this many more times, this long apart.
const MAX_RETRY: u32 = 3;
const RETRY_INTERVAL: Duration = Duration::from_millis(100);

fn default_flush_limit() -> i64 {
    4096
}
fn default_drop_limit() -> i64 {
    1048576
}
fn default_timeout() -> i64 {
    3000
}
fn default_sock_type() -> String {
    "tcp".into()
}
fn default_pool_size() -> i64 {
    5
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
    host: String,
    port: i64,
    #[serde(default = "default_flush_limit")]
    flush_limit: i64,
    #[serde(default = "default_drop_limit")]
    drop_limit: i64,
    #[serde(default = "default_timeout")]
    timeout: i64,
    #[serde(default = "default_sock_type")]
    #[schemars(extend("enum" = ["tcp", "udp"]))]
    sock_type: String,
    #[serde(default = "default_pool_size")]
    pool_size: i64,
    #[serde(default)]
    tls: bool,
}

/// Where the lines go.
struct Target {
    host: String,
    port: u16,
    udp: bool,
    tls: bool,
    timeout: Duration,
}

trait Conn: AsyncWrite + Unpin + Send {}
impl<T: AsyncWrite + Unpin + Send> Conn for T {}

#[derive(Default)]
struct Pending {
    /// Text waiting to be sent.
    data: Vec<u8>,
    /// Bytes taken by the flush under way (still counted against the
    /// limits, as the Lua logger counts them until they are sent).
    in_flight: usize,
    /// The error of the last flush, reported with the next text logged.
    last_error: Option<String>,
}

/// lua-resty-logger-socket's logger: a buffer, flushed past `flush_limit`.
pub(crate) struct SocketLogger {
    target: Target,
    flush_limit: usize,
    drop_limit: usize,
    pending: Mutex<Pending>,
    flushing: AtomicBool,
    /// The TCP connection kept open between flushes.
    conn: tokio::sync::Mutex<Option<Box<dyn Conn>>>,
}

impl SocketLogger {
    fn new(target: Target, flush_limit: usize, drop_limit: usize) -> Self {
        SocketLogger {
            target,
            flush_limit,
            drop_limit,
            pending: Mutex::new(Pending::default()),
            flushing: AtomicBool::new(false),
            conn: tokio::sync::Mutex::new(None),
        }
    }

    fn pending(&self) -> std::sync::MutexGuard<'_, Pending> {
        self.pending.lock().unwrap_or_else(|p| p.into_inner())
    }

    /// Buffers `msg`, starting a flush when the buffer reaches
    /// `flush_limit`; the error of the previous flush, if any.
    fn log(self: &Arc<Self>, msg: &[u8]) -> Result<(), String> {
        let mut p = self.pending();
        let size = msg.len() + p.data.len() + p.in_flight;
        let flush = if size < self.flush_limit {
            p.data.extend_from_slice(msg);
            false
        } else if size <= self.drop_limit {
            p.data.extend_from_slice(msg);
            true
        } else {
            // the buffer is full: this text is dropped
            true
        };
        if flush {
            tokio::spawn(self.clone().flush());
        }
        match p.last_error.take() {
            Some(e) => Err(e),
            None => Ok(()),
        }
    }

    /// Sends the buffer; a flush already under way leaves it for the next.
    /// Text that reached `flush_limit` while a flush was under way is sent
    /// after it (the Lua logger leaves it for the next text logged).
    async fn flush(self: Arc<Self>) {
        loop {
            if self.flushing.swap(true, Ordering::AcqRel) {
                return;
            }
            self.flush_once().await;
            self.flushing.store(false, Ordering::Release);
            if self.pending().data.len() < self.flush_limit {
                return;
            }
        }
    }

    async fn flush_once(&self) {
        let mut packet = Vec::new();
        let mut result = Ok(());
        for attempt in 0..=MAX_RETRY {
            {
                let mut p = self.pending();
                if !p.data.is_empty() {
                    p.in_flight += p.data.len();
                    let data = std::mem::take(&mut p.data);
                    packet.extend_from_slice(&data);
                }
            }
            if packet.is_empty() {
                break;
            }
            result = self.send(&packet).await;
            if result.is_ok() {
                break;
            }
            if attempt < MAX_RETRY {
                tokio::time::sleep(RETRY_INTERVAL).await;
            }
        }
        let mut p = self.pending();
        p.in_flight -= packet.len();
        if let Err(e) = result {
            p.last_error = Some(format!(
                "try to send log messages to the log server failed after {MAX_RETRY} \
                 retries: {e}"
            ));
        }
    }

    async fn send(&self, packet: &[u8]) -> Result<(), String> {
        let t = &self.target;
        if t.udp {
            let sock = self.connect_udp().await?;
            return match tokio::time::timeout(t.timeout, sock.send(packet)).await {
                Ok(Ok(_)) => Ok(()),
                Ok(Err(e)) => Err(e.to_string()),
                Err(_) => Err("timeout".into()),
            };
        }
        let mut conn = self.conn.lock().await;
        if let Some(c) = conn.as_mut() {
            // the connection kept from the last flush
            if self.write(c, packet).await.is_ok() {
                return Ok(());
            }
            *conn = None;
        }
        let mut c = self.connect_tcp().await?;
        self.write(&mut c, packet).await?;
        *conn = Some(c);
        Ok(())
    }

    async fn write(&self, c: &mut Box<dyn Conn>, packet: &[u8]) -> Result<(), String> {
        let sent = async {
            c.write_all(packet).await?;
            c.flush().await
        };
        match tokio::time::timeout(self.target.timeout, sent).await {
            Ok(Ok(())) => Ok(()),
            Ok(Err(e)) => Err(e.to_string()),
            Err(_) => Err("timeout".into()),
        }
    }

    /// Tries connecting `MAX_RETRY` more times when it fails.
    async fn retrying<T, F, Fut>(&self, mut once: F) -> Result<T, String>
    where
        F: FnMut() -> Fut,
        Fut: std::future::Future<Output = Result<T, String>>,
    {
        let mut err = String::new();
        for attempt in 0..=MAX_RETRY {
            let r = tokio::time::timeout(self.target.timeout, once()).await;
            match r {
                Ok(Ok(c)) => return Ok(c),
                Ok(Err(e)) => err = e,
                Err(_) => err = "timeout".into(),
            }
            if attempt < MAX_RETRY {
                tokio::time::sleep(RETRY_INTERVAL).await;
            }
        }
        Err(format!(
            "try to connect to the log server failed after {MAX_RETRY} retries: {err}"
        ))
    }

    async fn address(&self) -> Result<std::net::SocketAddr, String> {
        let t = &self.target;
        tokio::net::lookup_host((t.host.as_str(), t.port))
            .await
            .map_err(|e| e.to_string())?
            .next()
            .ok_or_else(|| format!("{} could not be resolved", t.host))
    }

    async fn connect_tcp(&self) -> Result<Box<dyn Conn>, String> {
        self.retrying(|| async {
            let addr = self.address().await?;
            let tcp = TcpStream::connect(addr).await.map_err(|e| e.to_string())?;
            if !self.target.tls {
                return Ok(Box::new(tcp) as Box<dyn Conn>);
            }
            crate::health::tls(tcp, &self.target.host, true)
                .await
                .map(|s| Box::new(s) as Box<dyn Conn>)
        })
        .await
    }

    async fn connect_udp(&self) -> Result<UdpSocket, String> {
        self.retrying(|| async {
            let addr = self.address().await?;
            let local = if addr.is_ipv4() {
                "0.0.0.0:0"
            } else {
                "[::]:0"
            };
            let sock = UdpSocket::bind(local).await.map_err(|e| e.to_string())?;
            sock.connect(addr).await.map_err(|e| e.to_string())?;
            Ok(sock)
        })
        .await
    }
}

/// The batches of lines, given to the socket logger as one text each.
struct SyslogSink {
    logger: Arc<SocketLogger>,
    /// The Lua logger refuses `flush_limit >= drop_limit` when it is made,
    /// so every batch fails.
    invalid: Option<String>,
}

impl Sink for SyslogSink {
    fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            if let Some(e) = &self.invalid {
                return Err(format!(
                    "failed when initiating the sys logger processor: {e}"
                ));
            }
            let text: String = entries.iter().filter_map(Value::as_str).collect();
            if let Err(e) = self.logger.log(text.as_bytes()) {
                // APISIX does not report it (the Lua logger answers the
                // bytes buffered along with the error, taken as success)
                error!("syslog: {e}");
            }
            Ok(())
        })
    }
}

/// An RFC 5424 line: facility SYSLOG, severity INFO, app `apisix`.
fn line(host: Option<&str>, json: &str, now: SystemTime) -> String {
    let t = now.duration_since(UNIX_EPOCH).unwrap_or_default();
    let (y, mo, d, h, mi, s) = civil(t.as_secs() as i64);
    format!(
        "<46>1 {y:04}-{mo:02}-{d:02}T{h:02}:{mi:02}:{s:02}.{:03}Z {} apisix {} - - {json}\n",
        t.subsec_millis(),
        host.filter(|h| !h.is_empty()).unwrap_or("-"),
        std::process::id(),
    )
}

fn envelope(entry: Value, req: &RequestInfo, ctx: &PluginCtx) -> Value {
    let host = super::var_text("host", req, ctx);
    Value::from(line(host.as_deref(), &entry.to_string(), SystemTime::now()))
}

pub struct Syslog;

impl Syslog {
    /// The HTTP plugin; `key` names its socket logger, shared by the
    /// revisions that keep its configuration.
    pub fn from_conf(conf: &Value, key: &str) -> Result<BatchedLogger, BuildError> {
        Self::build(conf, key, "sys logger", &BACKLOG)
    }

    /// The stream plugin: it logs only with a `log_format` (stream
    /// connections have no default entry), else `None`.
    pub fn for_stream(conf: &Value, key: &str) -> Result<Option<BatchedLogger>, BuildError> {
        let p = Self::build(conf, key, "stream sys logger", &STREAM_BACKLOG)?;
        Ok(conf
            .get("log_format")
            .is_some_and(Value::is_object)
            .then_some(p))
    }

    fn build(
        conf: &Value,
        key: &str,
        name: &str,
        backlog: &'static Backlog,
    ) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let port = u16::try_from(c.port).map_err(|_| invalid(NAME, "port must be 0 to 65535"))?;
        if c.flush_limit < 1 {
            return Err(invalid(NAME, "flush_limit must be at least 1"));
        }
        if c.timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        if c.pool_size < 5 {
            return Err(invalid(NAME, "pool_size must be at least 5"));
        }
        let udp = match c.sock_type.as_str() {
            "tcp" => false,
            "udp" => true,
            _ => return Err(invalid(NAME, "sock_type must be tcp or udp")),
        };
        let invalid_limits = (c.flush_limit >= c.drop_limit)
            .then(|| "\"flush_limit\" should be < \"drop_limit\"".to_string());
        let target = Target {
            host: c.host,
            port,
            udp,
            tls: c.tls,
            timeout: Duration::from_millis(c.timeout as u64),
        };
        let (flush, drop) = (c.flush_limit as usize, c.drop_limit.max(0) as usize);
        let logger = crate::plugins::state::shared(key, || SocketLogger::new(target, flush, drop));
        let sink = SyslogSink {
            logger,
            invalid: invalid_limits,
        };
        Ok(BatchedLogger {
            name: NAME,
            priority: 401,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, name, conf)?,
                Arc::new(sink),
                backlog,
            ),
            original: false,
            envelope: Some(Box::new(envelope)),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use tokio::io::AsyncReadExt;
    use tokio::net::TcpListener;

    fn target(port: u16, udp: bool) -> Target {
        Target {
            host: "127.0.0.1".into(),
            port,
            udp,
            tls: false,
            timeout: Duration::from_secs(2),
        }
    }

    /// Reads what arrives on one connection for `wait`.
    async fn read_for(c: &mut TcpStream, wait: Duration) -> Vec<u8> {
        let mut out = Vec::new();
        let mut buf = [0u8; 4096];
        let deadline = tokio::time::Instant::now() + wait;
        while let Ok(Ok(n)) = tokio::time::timeout_at(deadline, c.read(&mut buf)).await {
            if n == 0 {
                break;
            }
            out.extend_from_slice(&buf[..n]);
        }
        out
    }

    #[tokio::test]
    async fn texts_wait_for_the_flush_limit_and_go_on_one_connection() {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = l.local_addr().unwrap().port();
        let logger = Arc::new(SocketLogger::new(target(port, false), 10, 100));
        logger.log(b"abcd").unwrap();
        logger.log(b"efgh").unwrap();
        // 8 bytes: under the limit, nothing is sent
        let accepted = tokio::time::timeout(Duration::from_millis(300), l.accept()).await;
        assert!(accepted.is_err(), "nothing sent yet");
        logger.log(b"ij").unwrap(); // 10: reaches it
        let (mut c, _) = l.accept().await.unwrap();
        assert_eq!(
            read_for(&mut c, Duration::from_millis(300)).await,
            b"abcdefghij"
        );
        // the next flush uses the same connection
        logger.log(b"0123456789ab").unwrap();
        assert_eq!(
            read_for(&mut c, Duration::from_millis(300)).await,
            b"0123456789ab"
        );
        let again = tokio::time::timeout(Duration::from_millis(200), l.accept()).await;
        assert!(again.is_err(), "no second connection");
    }

    #[tokio::test]
    async fn udp_sends_each_flush_as_a_datagram() {
        let sock = UdpSocket::bind("127.0.0.1:0").await.unwrap();
        let port = sock.local_addr().unwrap().port();
        let logger = Arc::new(SocketLogger::new(target(port, true), 1, 100));
        logger.log(b"one\n").unwrap();
        let mut buf = [0u8; 100];
        let n = sock.recv(&mut buf).await.unwrap();
        assert_eq!(&buf[..n], b"one\n");
        logger.log(b"two\n").unwrap();
        let n = sock.recv(&mut buf).await.unwrap();
        assert_eq!(&buf[..n], b"two\n");
    }

    #[tokio::test]
    async fn text_logged_during_a_flush_is_sent_after_it() {
        let sock = UdpSocket::bind("127.0.0.1:0").await.unwrap();
        let port = sock.local_addr().unwrap().port();
        let logger = Arc::new(SocketLogger::new(target(port, true), 1, 100));
        for line in ["a\n", "b\n", "c\n", "d\n"] {
            logger.log(line.as_bytes()).unwrap();
        }
        // every line arrives, without a further one to push them out
        let mut got = Vec::new();
        let mut buf = [0u8; 100];
        while got.len() < 8 {
            let r = tokio::time::timeout(Duration::from_secs(2), sock.recv(&mut buf)).await;
            let n = r.expect("all lines sent").unwrap();
            got.extend_from_slice(&buf[..n]);
        }
        assert_eq!(got, b"a\nb\nc\nd\n");
    }

    #[tokio::test]
    async fn a_text_past_the_drop_limit_is_dropped() {
        let sock = UdpSocket::bind("127.0.0.1:0").await.unwrap();
        let port = sock.local_addr().unwrap().port();
        let logger = Arc::new(SocketLogger::new(target(port, true), 8, 10));
        logger.log(b"abc").unwrap();
        logger.log(b"0123456789").unwrap(); // 13 > 10: dropped, "abc" sent
        let mut buf = [0u8; 100];
        let n = sock.recv(&mut buf).await.unwrap();
        assert_eq!(&buf[..n], b"abc");
    }

    #[tokio::test]
    async fn a_failed_flush_drops_the_buffer_and_reports_with_the_next_text() {
        // a port nobody listens on
        let port = {
            let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().port()
        };
        let logger = Arc::new(SocketLogger::new(target(port, false), 1, 100));
        logger.log(b"lost").unwrap();
        // four sends of four connection attempts, 100 ms apart
        tokio::time::sleep(Duration::from_millis(2500)).await;
        assert!(logger.pending().data.is_empty() && logger.pending().in_flight == 0);
        let l = TcpListener::bind(("127.0.0.1", port)).await.unwrap();
        let err = logger.log(b"kept").unwrap_err();
        assert!(
            err.starts_with(
                "try to send log messages to the log server failed after 3 retries: \
                 try to connect to the log server failed after 3 retries:"
            ),
            "{err}"
        );
        let (mut c, _) = l.accept().await.unwrap();
        assert_eq!(read_for(&mut c, Duration::from_millis(300)).await, b"kept");
    }

    #[test]
    fn lines_are_rfc5424() {
        // 2026-12-22 20:40:18.625 UTC
        let t = UNIX_EPOCH + Duration::from_millis(1797972018625);
        let pid = std::process::id();
        assert_eq!(
            line(Some("api.test"), r#"{"a":1}"#, t),
            format!("<46>1 2026-12-22T20:40:18.625Z api.test apisix {pid} - - {{\"a\":1}}\n")
        );
        assert_eq!(
            line(None, "{}", t),
            format!("<46>1 2026-12-22T20:40:18.625Z - apisix {pid} - - {{}}\n")
        );
    }

    #[tokio::test]
    async fn batches_are_concatenated_lines() {
        let sock = UdpSocket::bind("127.0.0.1:0").await.unwrap();
        let port = sock.local_addr().unwrap().port();
        let sink = SyslogSink {
            logger: Arc::new(SocketLogger::new(target(port, true), 1, 100)),
            invalid: None,
        };
        sink.send(&[json!("a\n"), json!("b\n")], 10).await.unwrap();
        let mut buf = [0u8; 100];
        let n = sock.recv(&mut buf).await.unwrap();
        assert_eq!(&buf[..n], b"a\nb\n");
        let bad = SyslogSink {
            invalid: Some("\"flush_limit\" should be < \"drop_limit\"".into()),
            ..sink
        };
        let err = bad.send(&[json!("a\n")], 1).await.unwrap_err();
        assert!(err.starts_with("failed when initiating the sys logger processor"));
    }

    #[test]
    fn configuration() {
        let ok = |c: Value| Syslog::from_conf(&c, &c.to_string()).is_ok();
        assert!(ok(json!({"host": "l", "port": 514})));
        assert!(ok(
            json!({"host": "l", "port": 514, "sock_type": "udp", "tls": true})
        ));
        // accepted, as APISIX: each batch fails
        assert!(ok(
            json!({"host": "l", "port": 514, "flush_limit": 10, "drop_limit": 5})
        ));
        for bad in [
            json!({"host": "l"}),
            json!({"port": 1}),
            json!({"host": "l", "port": 70000}),
            json!({"host": "l", "port": 1, "timeout": 0}),
            json!({"host": "l", "port": 1, "flush_limit": 0}),
            json!({"host": "l", "port": 1, "pool_size": 4}),
            json!({"host": "l", "port": 1, "sock_type": "unix"}),
        ] {
            assert!(Syslog::from_conf(&bad, "k").is_err(), "{bad}");
        }
        // stream: only with a log_format
        let plain = json!({"host": "l", "port": 1});
        assert!(Syslog::for_stream(&plain, "k1").unwrap().is_none());
        let custom = json!({"host": "l", "port": 1, "log_format": {"s": "$status"}});
        assert!(Syslog::for_stream(&custom, "k2").unwrap().is_some());
    }
}
