// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `rocketmq-logger`: sends log entries in batches to a RocketMQ topic, as
//! APISIX 3.21's rocketmq-logger does through lua-resty-rocketmq: RocketMQ's
//! remoting protocol (JSON headers), the topic's route from a nameserver,
//! write queues in turn, `SEND_MESSAGE_V2` to the queue's master broker, the
//! message's KEYS and TAGS, ACL signatures (HMAC-SHA1) with an access key,
//! and TLS (certificate not verified, as lua-resty-rocketmq).
//!
//! Differences: one connection per request (lua-resty-rocketmq keeps a pool);
//! the route is read again every 30 seconds and after a failed send
//! (APISIX's producer keeps its first route).

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::BatchedLogger;
use crate::plugins::{invalid, BuildError};
use base64::Engine;
use serde_json::{json, Map, Value};
use std::pin::Pin;
use std::sync::atomic::{AtomicU32, AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

const NAME: &str = "rocketmq-logger";
static BACKLOG: Backlog = Backlog::new();
const GET_ROUTEINFO_BY_TOPIC: i64 = 105;
const SEND_MESSAGE_V2: i64 = 310;
const SUCCESS: i64 = 0;
const PERM_WRITE: i64 = 2;
const PRODUCER_GROUP: &str = "apisixLogProducer";
const ROUTE_TTL: Duration = Duration::from_secs(30);
/// lua-resty-rocketmq's checkMessage: messages under 4 MiB.
const MAX_MESSAGE: usize = 4 * 1024 * 1024;

static OPAQUE: AtomicU32 = AtomicU32::new(0);

/// A remoting frame: total length, serialize type (0, JSON) with the header
/// length, the JSON header, the body.
fn encode_frame(header: &Value, body: &[u8]) -> Vec<u8> {
    let header = header.to_string().into_bytes();
    let mut out = Vec::with_capacity(8 + header.len() + body.len());
    out.extend_from_slice(&((4 + header.len() + body.len()) as u32).to_be_bytes());
    out.push(0);
    out.extend_from_slice(&(header.len() as u32).to_be_bytes()[1..]);
    out.extend_from_slice(&header);
    out.extend_from_slice(body);
    out
}

/// Splits a frame (without its length prefix) into header and body.
/// Headers in RocketMQ's binary serialization are decoded too.
fn decode_frame(frame: &[u8]) -> Result<(Value, Vec<u8>), String> {
    if frame.len() < 4 {
        return Err("short frame".into());
    }
    let len = u32::from_be_bytes([0, frame[1], frame[2], frame[3]]) as usize;
    let raw = frame.get(4..4 + len).ok_or("short header")?;
    let body = frame[4 + len..].to_vec();
    if frame[0] == 0 {
        let header =
            serde_json::from_slice(raw).map_err(|e| format!("bad response header: {e}"))?;
        return Ok((header, body));
    }
    // ROCKETMQ: code(2) language(1) version(2) opaque(4) flag(4) remark(4+n) ext(4+n)
    let int = |at: usize| -> Result<u32, String> {
        raw.get(at..at + 4)
            .map(|b| u32::from_be_bytes([b[0], b[1], b[2], b[3]]))
            .ok_or_else(|| "short header".to_string())
    };
    let code = raw
        .get(0..2)
        .map(|b| i16::from_be_bytes([b[0], b[1]]))
        .ok_or("short header")?;
    let opaque = int(5)?;
    let flag = int(9)?;
    let remark_len = int(13)? as usize;
    let remark = raw.get(17..17 + remark_len).ok_or("short header")?;
    let ext_len = int(17 + remark_len)? as usize;
    let mut at = 21 + remark_len;
    let end = at + ext_len;
    let mut ext = Map::new();
    while at < end {
        let kl = raw
            .get(at..at + 2)
            .map(|b| u16::from_be_bytes([b[0], b[1]]))
            .ok_or("short header")? as usize;
        let k = raw.get(at + 2..at + 2 + kl).ok_or("short header")?;
        let vl = int(at + 2 + kl)? as usize;
        let v = raw
            .get(at + 6 + kl..at + 6 + kl + vl)
            .ok_or("short header")?;
        ext.insert(
            String::from_utf8_lossy(k).into(),
            String::from_utf8_lossy(v).into(),
        );
        at += 6 + kl + vl;
    }
    Ok((
        json!({"code": code, "opaque": opaque, "flag": flag,
            "remark": String::from_utf8_lossy(remark), "extFields": ext}),
        body,
    ))
}

/// fastjson writes the broker address map with bare integer keys
/// (`{0:"host:port"}`): quotes them, outside strings.
fn quote_integer_keys(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 8);
    let mut chars = s.chars().peekable();
    let (mut in_str, mut escaped, mut after_open) = (false, false, false);
    while let Some(c) = chars.next() {
        if in_str {
            out.push(c);
            match (escaped, c) {
                (true, _) => escaped = false,
                (false, '\\') => escaped = true,
                (false, '"') => in_str = false,
                _ => {}
            }
            continue;
        }
        if after_open && (c.is_ascii_digit() || c == '-') {
            let mut key = String::from(c);
            while let Some(&d) = chars.peek() {
                if d.is_ascii_digit() {
                    key.push(d);
                    chars.next();
                } else {
                    break;
                }
            }
            out.push_str(&format!("\"{key}\""));
            after_open = false;
            continue;
        }
        match c {
            '"' => in_str = true,
            '{' | ',' => {}
            c if c.is_whitespace() => {
                out.push(c);
                continue;
            }
            _ => {}
        }
        after_open = matches!(c, '{' | ',');
        out.push(c);
    }
    out
}

/// A write queue: the broker it is on, its master's address, its id.
#[derive(Debug, Clone, PartialEq)]
struct Queue {
    broker: String,
    addr: String,
    id: i64,
}

/// lua-resty-rocketmq's topicRouteData2TopicPublishInfo: the write queues
/// of brokers with a master, brokers by descending name.
fn write_queues(route: &Value) -> Vec<Queue> {
    let mut qds: Vec<&Value> = route["queueDatas"]
        .as_array()
        .map(|a| a.iter().collect())
        .unwrap_or_default();
    qds.sort_by(|a, b| b["brokerName"].as_str().cmp(&a["brokerName"].as_str()));
    let mut out = Vec::new();
    for qd in qds {
        if qd["perm"].as_i64().unwrap_or(0) & PERM_WRITE == 0 {
            continue;
        }
        let name = qd["brokerName"].as_str().unwrap_or_default();
        let master = route["brokerDatas"]
            .as_array()
            .into_iter()
            .flatten()
            .find(|bd| bd["brokerName"].as_str() == Some(name))
            .and_then(|bd| bd["brokerAddrs"]["0"].as_str());
        let Some(addr) = master else { continue };
        for id in 0..qd["writeQueueNums"].as_i64().unwrap_or(0) {
            out.push(Queue {
                broker: name.to_string(),
                addr: addr.to_string(),
                id,
            });
        }
    }
    out
}

/// Message properties: name \x01 value \x02, one after the other.
fn properties(props: &[(&str, &str)]) -> String {
    props
        .iter()
        .map(|(k, v)| format!("{k}\u{1}{v}\u{2}"))
        .collect()
}

/// The ACL signature of a request: HMAC-SHA1 over the header fields' values
/// in key order (Signature aside), then the body, in base64.
fn signature(secret: &str, ext: &Map<String, Value>, body: &[u8]) -> String {
    let mut keys: Vec<&String> = ext
        .keys()
        .filter(|k| *k != "Signature" && *k != "_UNIQUE_KEY_QUERY")
        .collect();
    keys.sort();
    let mut data = Vec::new();
    for k in keys {
        match &ext[k] {
            Value::String(s) => data.extend_from_slice(s.as_bytes()),
            v => data.extend_from_slice(v.to_string().as_bytes()),
        }
    }
    data.extend_from_slice(body);
    let mac = openssl::pkey::PKey::hmac(secret.as_bytes())
        .and_then(|key| {
            let mut s = openssl::sign::Signer::new(openssl::hash::MessageDigest::sha1(), &key)?;
            s.update(&data)?;
            s.sign_to_vec()
        })
        .unwrap_or_default();
    base64::engine::general_purpose::STANDARD.encode(mac)
}

/// A message id like RocketMQ's: address, pid, a random per process, the
/// milliseconds of the month and a counter, in hex.
fn uniq_id() -> String {
    static SALT: std::sync::LazyLock<u32> = std::sync::LazyLock::new(rand::random);
    static COUNTER: AtomicU32 = AtomicU32::new(0);
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or_default();
    let mut b = Vec::with_capacity(16);
    b.extend_from_slice(&[127, 0, 0, 1]);
    b.extend_from_slice(&(std::process::id() as u16).to_be_bytes());
    b.extend_from_slice(&SALT.to_be_bytes());
    b.extend_from_slice(&((now % (31 * 86_400_000)) as u32).to_be_bytes());
    b.extend_from_slice(&(COUNTER.fetch_add(1, Ordering::Relaxed) as u16).to_be_bytes());
    b.iter().map(|x| format!("{x:02X}")).collect()
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}

struct RocketSink {
    nameservers: Vec<String>,
    topic: String,
    key: Option<String>,
    tag: Option<String>,
    /// Set when the connections use TLS (`use_tls`).
    tls: Option<openssl::ssl::SslConnector>,
    /// `ssl_verify`: the certificate's chain and the address's name.
    verify: bool,
    acl: Option<(String, String)>,
    timeout: Duration,
    /// For error messages, as APISIX writes them.
    nameserver_list: String,
    next_nameserver: AtomicUsize,
    route: tokio::sync::Mutex<Option<(Vec<Queue>, Instant)>>,
    next_queue: AtomicUsize,
}

impl RocketSink {
    async fn connect(&self, addr: &str) -> Result<Box<dyn Stream>, String> {
        let tcp = tokio::net::TcpStream::connect(addr)
            .await
            .map_err(|e| format!("connect {addr} fail:{e}"))?;
        let Some(connector) = &self.tls else {
            return Ok(Box::new(tcp));
        };
        let mut cfg = connector.configure().map_err(|e| e.to_string())?;
        // Without ssl_verify, as APISIX: no name sent, no check.
        let host = match addr.rsplit_once(':') {
            Some((h, _)) => h.trim_start_matches('[').trim_end_matches(']'),
            None => addr,
        };
        cfg.set_use_server_name_indication(self.verify);
        cfg.set_verify_hostname(self.verify);
        let ssl = cfg
            .into_ssl(if self.verify { host } else { "" })
            .map_err(|e| e.to_string())?;
        let mut tls = tokio_openssl::SslStream::new(ssl, tcp).map_err(|e| e.to_string())?;
        Pin::new(&mut tls)
            .connect()
            .await
            .map_err(|e| format!("failed to do ssl handshake: {e}"))?;
        Ok(Box::new(tls))
    }

    /// One request and its response (the frame answering our opaque).
    async fn request(
        &self,
        addr: &str,
        code: i64,
        mut ext: Map<String, Value>,
        body: &[u8],
    ) -> Result<(Value, Vec<u8>), String> {
        if let Some((ak, sk)) = &self.acl {
            ext.insert("AccessKey".into(), Value::from(ak.as_str()));
            let sig = signature(sk, &ext, body);
            ext.insert("Signature".into(), Value::from(sig));
        }
        let opaque = OPAQUE.fetch_add(1, Ordering::Relaxed) + 1;
        let header = json!({"code": code, "language": "OTHER", "flag": 0, "opaque": opaque,
            "serializeTypeCurrentRPC": "JSON", "version": 373, "extFields": ext, "remark": ""});
        let mut s = self.connect(addr).await?;
        s.write_all(&encode_frame(&header, body))
            .await
            .map_err(|e| e.to_string())?;
        loop {
            let len = s.read_u32().await.map_err(|e| e.to_string())? as usize;
            if len > 64 << 20 {
                return Err(format!("frame of {len} bytes"));
            }
            let mut frame = vec![0; len];
            s.read_exact(&mut frame).await.map_err(|e| e.to_string())?;
            let (h, b) = decode_frame(&frame)?;
            let response = h["flag"].as_i64().unwrap_or(0) & 1 == 1;
            if response && h["opaque"].as_u64() == Some(opaque as u64) {
                return Ok((h, b));
            }
        }
    }

    async fn queues(&self) -> Result<Vec<Queue>, String> {
        let mut route = self.route.lock().await;
        if let Some((q, at)) = route.as_ref() {
            if at.elapsed() < ROUTE_TTL {
                return Ok(q.clone());
            }
        }
        let i = self.next_nameserver.fetch_add(1, Ordering::Relaxed) % self.nameservers.len();
        let mut ext = Map::new();
        ext.insert("topic".into(), Value::from(self.topic.as_str()));
        let (h, body) = self
            .request(&self.nameservers[i], GET_ROUTEINFO_BY_TOPIC, ext, b"")
            .await?;
        if h["code"].as_i64() != Some(SUCCESS) {
            return Err(format!(
                "getTopicRouteInfoFromNameserver return {}, {}",
                h["code"],
                h["remark"].as_str().unwrap_or_default()
            ));
        }
        let data: Value =
            serde_json::from_str(&quote_integer_keys(&String::from_utf8_lossy(&body)))
                .map_err(|e| format!("bad route: {e}"))?;
        let queues = write_queues(&data);
        if queues.is_empty() {
            return Err("writable queue num is zero".into());
        }
        *route = Some((queues.clone(), Instant::now()));
        Ok(queues)
    }

    async fn produce(&self, message: String) -> Result<(), String> {
        if self.topic.len() >= 127 || message.len() >= MAX_MESSAGE {
            return Err("invalid topic or message".into());
        }
        let queues = self.queues().await?;
        let q = &queues[self.next_queue.fetch_add(1, Ordering::Relaxed) % queues.len()];
        let uniq = uniq_id();
        let mut props = vec![("UNIQ_KEY", uniq.as_str()), ("WAIT", "true")];
        if let Some(k) = &self.key {
            props.push(("KEYS", k));
        }
        if let Some(t) = &self.tag {
            props.push(("TAGS", t));
        }
        let born = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_millis() as u64)
            .unwrap_or_default();
        let mut ext = Map::new();
        for (k, v) in [
            ("a", PRODUCER_GROUP.to_string()),
            ("b", self.topic.clone()),
            ("c", "TBW102".into()),
            ("d", "4".into()),
            ("e", q.id.to_string()),
            ("f", "0".into()),
            ("g", born.to_string()),
            ("h", "0".into()),
            ("i", properties(&props)),
            ("j", "0".into()),
            ("k", "false".into()),
            ("l", "0".into()),
            ("m", "false".into()),
            ("n", q.broker.clone()),
        ] {
            ext.insert(k.into(), Value::from(v));
        }
        let (h, _) = self
            .request(&q.addr, SEND_MESSAGE_V2, ext, message.as_bytes())
            .await?;
        if h["code"].as_i64() != Some(SUCCESS) {
            // the route may be stale
            *self.route.lock().await = None;
            return Err(h["remark"].as_str().unwrap_or("send failed").to_string());
        }
        Ok(())
    }
}

impl Sink for RocketSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        let data = super::kafka_logger::message(entries, batch_max_size);
        Box::pin(async move {
            let fail = |e: String| {
                format!(
                    "failed to send data to rocketmq topic: {e}, nameserver_list: {}",
                    self.nameserver_list
                )
            };
            match tokio::time::timeout(self.timeout, self.produce(data)).await {
                Ok(r) => r.map_err(fail),
                Err(_) => Err(fail("timeout".into())),
            }
        })
    }
}

/// The configuration's JSON Schema: its own fields, the logger's and the
/// batch's.
pub(crate) fn schema() -> Value {
    let own = serde_json::json!({
        "type": "object",
        "properties": {
            "nameserver_list": {"type": "array", "items": {"type": "string"}, "minItems": 1},
            "topic": {"type": "string"},
            "key": {"type": "string"},
            "tag": {"type": "string"},
            "access_key": {"type": "string", "default": ""},
            "secret_key": {"type": "string", "default": ""},
            "timeout": {"type": "integer", "minimum": 1, "default": 3},
            "use_tls": {"type": "boolean", "default": false},
            "ssl_verify": {"type": "boolean", "default": false},
            "meta_format": {"type": "string", "enum": ["default", "origin"], "default": "default"}
        },
        "required": ["nameserver_list", "topic"]
    });
    crate::plugins::schema::merged([own, super::logger::schema(), super::batch::schema()])
}

pub struct RocketmqLogger;

impl RocketmqLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let bad = |m: &str| invalid(NAME, m);
        let nameservers: Vec<String> = match conf.get("nameserver_list") {
            Some(Value::Array(l)) if !l.is_empty() => l
                .iter()
                .map(|v| v.as_str().map(str::to_string))
                .collect::<Option<_>>()
                .ok_or_else(|| bad("nameserver_list must hold strings"))?,
            _ => return Err(bad("nameserver_list must be a non-empty array")),
        };
        let text = |k: &str| -> Result<Option<String>, BuildError> {
            match conf.get(k) {
                None | Some(Value::Null) => Ok(None),
                Some(Value::String(s)) => Ok(Some(s.clone())),
                Some(_) => Err(invalid(NAME, format!("{k} must be a string"))),
            }
        };
        let topic = text("topic")?.ok_or_else(|| bad("topic is required"))?;
        let access_key = text("access_key")?.unwrap_or_default();
        let secret_key = text("secret_key")?.unwrap_or_default();
        let timeout = match conf.get("timeout") {
            None | Some(Value::Null) => 3,
            Some(v) => v
                .as_i64()
                .filter(|n| *n >= 1)
                .ok_or_else(|| bad("timeout must be at least 1"))?,
        };
        let tls = match conf.get("use_tls") {
            None | Some(Value::Null) => false,
            Some(Value::Bool(b)) => *b,
            Some(_) => return Err(bad("use_tls must be a boolean")),
        };
        let verify = match conf.get("ssl_verify") {
            None | Some(Value::Null) => false,
            Some(Value::Bool(b)) => *b,
            Some(_) => return Err(bad("ssl_verify must be a boolean")),
        };
        let tls = match tls {
            true => Some(
                crate::plugins::tls_trust::connector(verify, &[]).map_err(|e| invalid(NAME, e))?,
            ),
            false => None,
        };
        let original = match text("meta_format")?.as_deref() {
            None | Some("default") => false,
            Some("origin") => true,
            Some(_) => return Err(bad("meta_format must be default or origin")),
        };
        Ok(BatchedLogger {
            name: NAME,
            priority: 402,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, "rocketmq logger", conf)?,
                Arc::new(RocketSink {
                    nameserver_list: Value::from(nameservers.clone()).to_string(),
                    nameservers,
                    topic,
                    key: text("key")?,
                    tag: text("tag")?,
                    tls,
                    verify,
                    acl: (!access_key.is_empty()).then_some((access_key, secret_key)),
                    timeout: Duration::from_secs(timeout as u64),
                    next_nameserver: AtomicUsize::new(0),
                    route: tokio::sync::Mutex::new(None),
                    next_queue: AtomicUsize::new(0),
                }),
                &BACKLOG,
            ),
            original,
            envelope: None,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::net::TcpListener;

    #[test]
    fn frames_round_trip() {
        let frame = encode_frame(&json!({"code": 105, "opaque": 7, "flag": 1}), b"body");
        let len = u32::from_be_bytes(frame[..4].try_into().unwrap()) as usize;
        assert_eq!(len, frame.len() - 4);
        let (h, b) = decode_frame(&frame[4..]).unwrap();
        assert_eq!(
            (h["code"].as_i64(), h["opaque"].as_i64(), &b[..]),
            (Some(105), Some(7), &b"body"[..])
        );
    }

    #[test]
    fn binary_headers_are_read() {
        let mut raw = Vec::new();
        raw.extend_from_slice(&0i16.to_be_bytes());
        raw.push(0);
        raw.extend_from_slice(&475u16.to_be_bytes());
        raw.extend_from_slice(&9u32.to_be_bytes());
        raw.extend_from_slice(&1u32.to_be_bytes());
        raw.extend_from_slice(&2u32.to_be_bytes());
        raw.extend_from_slice(b"ok");
        let ext = [&2u16.to_be_bytes()[..], b"id", &1u32.to_be_bytes(), b"3"].concat();
        raw.extend_from_slice(&(ext.len() as u32).to_be_bytes());
        raw.extend_from_slice(&ext);
        let mut frame = vec![1];
        frame.extend_from_slice(&(raw.len() as u32).to_be_bytes()[1..]);
        frame.extend_from_slice(&raw);
        let (h, _) = decode_frame(&frame).unwrap();
        assert_eq!(
            h,
            json!({"code": 0, "opaque": 9, "flag": 1, "remark": "ok", "extFields": {"id": "3"}})
        );
    }

    #[test]
    fn routes_from_fastjson() {
        // as a RocketMQ 5.3 nameserver answers
        let body = r#"{"brokerDatas":[{"brokerAddrs":{0:"b-a:10911",1:"b-a-slave:10911"},"brokerName":"a"},{"brokerAddrs":{1:"x:1"},"brokerName":"nomaster"},{"brokerAddrs":{0:"b-z:10911"},"brokerName":"z"}],"queueDatas":[{"brokerName":"a","perm":6,"writeQueueNums":2},{"brokerName":"z","perm":6,"writeQueueNums":1},{"brokerName":"nomaster","perm":6,"writeQueueNums":4},{"brokerName":"ro","perm":4,"writeQueueNums":4}],"remark":"a {1:\"x\"}"}"#;
        let route: Value = serde_json::from_str(&quote_integer_keys(body)).unwrap();
        assert_eq!(route["remark"], r#"a {1:"x"}"#);
        let q = write_queues(&route);
        let ids: Vec<_> = q
            .iter()
            .map(|q| (q.broker.as_str(), q.addr.as_str(), q.id))
            .collect();
        assert_eq!(
            ids,
            [
                ("z", "b-z:10911", 0),
                ("a", "b-a:10911", 0),
                ("a", "b-a:10911", 1)
            ]
        );
    }

    #[test]
    fn acl_signs_sorted_values_then_body() {
        let mut ext = Map::new();
        ext.insert("topic".into(), json!("t"));
        ext.insert("AccessKey".into(), json!("ak"));
        // python3 -c 'import hmac,hashlib,base64;print(base64.b64encode(hmac.new(b"sk",b"aktbody",hashlib.sha1).digest()).decode())'
        assert_eq!(
            signature("sk", &ext, b"body"),
            "jsBg6qBWPsQB8Z/o/+d0i9nZ9Oo="
        );
    }

    #[test]
    fn uniq_ids_are_32_hex_digits() {
        let (a, b) = (uniq_id(), uniq_id());
        assert_eq!(a.len(), 32);
        assert_ne!(a, b);
        assert_eq!(
            properties(&[("KEYS", "k"), ("WAIT", "true")]),
            "KEYS\u{1}k\u{2}WAIT\u{1}true\u{2}"
        );
    }

    /// A nameserver and a broker in one: answers routes and sends, and
    /// reports what it was sent.
    async fn fake_rocketmq() -> (
        String,
        tokio::sync::mpsc::UnboundedReceiver<(Value, Vec<u8>)>,
    ) {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = l.local_addr().unwrap().to_string();
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        let me = addr.clone();
        tokio::spawn(async move {
            loop {
                let (mut s, _) = l.accept().await.unwrap();
                let len = s.read_u32().await.unwrap() as usize;
                let mut frame = vec![0; len];
                s.read_exact(&mut frame).await.unwrap();
                let (h, body) = decode_frame(&frame).unwrap();
                let opaque = h["opaque"].clone();
                let reply = if h["code"] == GET_ROUTEINFO_BY_TOPIC {
                    let route = format!(
                        r#"{{"brokerDatas":[{{"brokerAddrs":{{0:"{me}"}},"brokerName":"b"}}],"queueDatas":[{{"brokerName":"b","perm":6,"writeQueueNums":2}}]}}"#
                    );
                    encode_frame(
                        &json!({"code": 0, "flag": 1, "opaque": opaque}),
                        route.as_bytes(),
                    )
                } else {
                    encode_frame(
                        &json!({"code": 0, "flag": 1, "opaque": opaque, "extFields": {"queueId": "0"}}),
                        b"",
                    )
                };
                // an unrelated request first: it must be skipped
                s.write_all(&encode_frame(
                    &json!({"code": 34, "flag": 0, "opaque": 0}),
                    b"",
                ))
                .await
                .unwrap();
                s.write_all(&reply).await.unwrap();
                tx.send((h, body)).unwrap();
            }
        });
        (addr, rx)
    }

    #[tokio::test]
    async fn sends_to_the_queues_in_turn_with_keys_tags_and_signature() {
        let (addr, mut seen) = fake_rocketmq().await;
        let sink = RocketSink {
            nameservers: vec![addr.clone()],
            topic: "logs".into(),
            key: Some("k1".into()),
            tag: Some("t1".into()),
            tls: None,
            verify: false,
            acl: Some(("ak".into(), "sk".into())),
            timeout: Duration::from_secs(2),
            nameserver_list: "[]".into(),
            next_nameserver: AtomicUsize::new(0),
            route: tokio::sync::Mutex::new(None),
            next_queue: AtomicUsize::new(0),
        };
        sink.send(&[json!({"a": 1})], 1).await.unwrap();
        sink.send(&[json!({"b": 2}), json!({"c": 3})], 5)
            .await
            .unwrap();
        let (route, _) = seen.recv().await.unwrap();
        assert_eq!(route["code"], GET_ROUTEINFO_BY_TOPIC);
        assert_eq!(route["extFields"]["topic"], "logs");
        let (first, body) = seen.recv().await.unwrap();
        assert_eq!(first["code"], SEND_MESSAGE_V2);
        assert_eq!(body, br#"{"a":1}"#);
        let ext = first["extFields"].as_object().unwrap();
        assert_eq!(
            (
                ext["a"].as_str(),
                ext["b"].as_str(),
                ext["e"].as_str(),
                ext["n"].as_str()
            ),
            (
                Some("apisixLogProducer"),
                Some("logs"),
                Some("0"),
                Some("b")
            )
        );
        let props = ext["i"].as_str().unwrap();
        assert!(
            props.contains("KEYS\u{1}k1\u{2}") && props.contains("TAGS\u{1}t1\u{2}"),
            "{props}"
        );
        let mut unsigned = ext.clone();
        let sig = unsigned.remove("Signature").unwrap();
        assert_eq!(sig, signature("sk", &unsigned, &body));
        let (second, body) = seen.recv().await.unwrap();
        assert_eq!(second["extFields"]["e"], "1");
        assert_eq!(body, br#"[{"b":2},{"c":3}]"#);
    }

    #[test]
    fn configuration() {
        assert!(
            RocketmqLogger::from_conf(&json!({"nameserver_list": ["n:9876"], "topic": "t",
            "key": "k", "tag": "g", "use_tls": true, "access_key": "a", "secret_key": "s",
            "meta_format": "origin"}))
            .is_ok()
        );
        for bad in [
            json!({"topic": "t"}),
            json!({"nameserver_list": [], "topic": "t"}),
            json!({"nameserver_list": ["n:1"]}),
            json!({"nameserver_list": ["n:1"], "topic": "t", "timeout": 0}),
            json!({"nameserver_list": ["n:1"], "topic": "t", "meta_format": "x"}),
            json!({"nameserver_list": [1], "topic": "t"}),
        ] {
            assert!(RocketmqLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }

    /// A sink using TLS, with ssl_verify trusting `extra` besides the public roots.
    fn tls_sink(verify: bool, extra: &[&str]) -> RocketSink {
        let extra: Vec<_> = extra
            .iter()
            .map(|pem| openssl::x509::X509::from_pem(pem.as_bytes()).unwrap())
            .collect();
        RocketSink {
            nameservers: vec![],
            topic: "logs".into(),
            key: None,
            tag: None,
            tls: Some(crate::plugins::tls_trust::connector(verify, &extra).unwrap()),
            verify,
            acl: None,
            timeout: Duration::from_secs(2),
            nameserver_list: "[]".into(),
            next_nameserver: AtomicUsize::new(0),
            route: tokio::sync::Mutex::new(None),
            next_queue: AtomicUsize::new(0),
        }
    }

    /// A TLS listener on 127.0.0.1 with `cert`; it completes handshakes only.
    async fn tls_listener((cert, key): (String, String)) -> u16 {
        use openssl::ssl::{SslAcceptor, SslMethod};
        let mut acceptor = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
        let cert = openssl::x509::X509::from_pem(cert.as_bytes()).unwrap();
        let key = openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap();
        acceptor.set_certificate(&cert).unwrap();
        acceptor.set_private_key(&key).unwrap();
        let acceptor = acceptor.build();
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = l.local_addr().unwrap().port();
        tokio::spawn(async move {
            while let Ok((c, _)) = l.accept().await {
                let ssl = openssl::ssl::Ssl::new(acceptor.context()).unwrap();
                let mut s = tokio_openssl::SslStream::new(ssl, c).unwrap();
                let _ = Pin::new(&mut s).accept().await;
            }
        });
        port
    }

    #[tokio::test]
    async fn without_ssl_verify_any_certificate_is_accepted() {
        let port = tls_listener(crate::tls::testcert::self_signed(&["other.test"])).await;
        assert!(tls_sink(false, &[])
            .connect(&format!("127.0.0.1:{port}"))
            .await
            .is_ok());
    }

    #[tokio::test]
    async fn ssl_verify_checks_the_chain_and_the_name() {
        let ca = crate::tls::testcert::ca("Broker CA");
        let untrusted = tls_listener(crate::tls::testcert::self_signed(&["localhost"])).await;
        let trusted = tls_listener(crate::tls::testcert::server(&["localhost"], &ca)).await;
        let other = tls_listener(crate::tls::testcert::server(&["other.test"], &ca)).await;
        let sink = tls_sink(true, &[&ca.0]);
        let err = |r: Result<Box<dyn Stream>, String>| r.err().unwrap_or_default();
        assert!(
            err(sink.connect(&format!("localhost:{untrusted}")).await)
                .starts_with("failed to do ssl handshake"),
            "an untrusted chain"
        );
        assert!(sink.connect(&format!("localhost:{trusted}")).await.is_ok());
        assert!(
            err(sink.connect(&format!("localhost:{other}")).await)
                .starts_with("failed to do ssl handshake"),
            "another name"
        );
    }
}
