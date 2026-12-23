// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A small Redis client for the counters of the limit plugins: RESP2 over
//! TCP or TLS, connections kept per pool as lua-resty-redis keeps them,
//! slot routing for `redis-cluster` and master/replica discovery through
//! Redis Sentinel.
//!
//! Only what single-key scripts need: `EVALSHA`/`EVAL` and `GET`.

use std::collections::HashMap;
use std::fmt;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, BufStream};
use tokio::net::TcpStream;

/// Bound on one bulk reply, and on the nesting of arrays.
const MAX_BULK: usize = 16 * 1024 * 1024;
const MAX_DEPTH: usize = 8;
/// How long a sentinel's answer is trusted before it is asked again.
const SENTINEL_TTL: Duration = Duration::from_secs(5);
const CLUSTER_SLOTS: u16 = 16384;

/// A RESP2 reply.
#[derive(Debug, Clone, PartialEq)]
pub enum Value {
    Nil,
    Status(String),
    Error(String),
    Int(i64),
    Bulk(Vec<u8>),
    Array(Vec<Value>),
}

impl Value {
    /// An integer reply, or a bulk string holding one (Lua numbers converted
    /// by Redis are integers; strings stay strings).
    pub fn as_i64(&self) -> Option<i64> {
        match self {
            Value::Int(n) => Some(*n),
            Value::Bulk(b) => std::str::from_utf8(b).ok()?.trim().parse().ok(),
            Value::Status(s) => s.trim().parse().ok(),
            _ => None,
        }
    }
}

#[derive(Debug, Clone, PartialEq)]
pub enum Error {
    /// The server could not be reached or the connection failed.
    Io(String),
    /// The server answered with an error.
    Server(String),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Io(e) | Error::Server(e) => f.write_str(e),
        }
    }
}

fn io(e: impl fmt::Display) -> Error {
    Error::Io(e.to_string())
}

/// Where and how to connect to one server.
#[derive(Debug, Clone, PartialEq)]
pub struct Endpoint {
    pub host: String,
    pub port: u16,
    pub tls: Option<Tls>,
    pub username: Option<String>,
    pub password: Option<String>,
    pub database: u32,
    pub timeout: Duration,
    pub keepalive: Duration,
    pub pool_size: usize,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Tls {
    pub verify: bool,
    /// SNI and the name verified; the host when not set.
    pub server_name: Option<String>,
}

impl Endpoint {
    pub fn new(host: &str, port: u16) -> Self {
        Endpoint {
            host: host.to_string(),
            port,
            tls: None,
            username: None,
            password: None,
            database: 0,
            timeout: Duration::from_secs(1),
            keepalive: Duration::from_secs(10),
            pool_size: 100,
        }
    }

    /// The pool a connection belongs to: AUTH, SELECT and the TLS handshake
    /// happen on new connections only, so connections that differ in any of
    /// them are never shared (as APISIX names its pools).
    fn pool_name(&self) -> String {
        let scheme = match &self.tls {
            None => "redis",
            Some(t) if t.verify => "rediss-verify",
            Some(_) => "rediss",
        };
        let mut name = format!("{scheme}#{}#{}#{}", self.host, self.port, self.database);
        if let Some(p) = self.password.as_deref().filter(|p| !p.is_empty()) {
            let creds = format!("{}:{p}", self.username.as_deref().unwrap_or(""));
            name.push_str(&format!("#{}", crc32fast::hash(creds.as_bytes())));
        }
        if let Some(sni) = self.tls.as_ref().and_then(|t| t.server_name.as_deref()) {
            name.push_str(&format!("#{sni}"));
        }
        name
    }
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}

type Conn = BufStream<Box<dyn Stream>>;

/// One server and the connections kept to it.
pub struct Node {
    ep: Endpoint,
    idle: Mutex<Vec<(Instant, Conn)>>,
}

/// The node for `ep`, shared by everything that connects the same way.
pub fn node(ep: Endpoint) -> Arc<Node> {
    static NODES: OnceLock<Mutex<HashMap<String, Arc<Node>>>> = OnceLock::new();
    let mut nodes = NODES
        .get_or_init(Default::default)
        .lock()
        .unwrap_or_else(|p| p.into_inner());
    nodes
        .entry(ep.pool_name())
        .or_insert_with(|| {
            Arc::new(Node {
                ep,
                idle: Mutex::new(Vec::new()),
            })
        })
        .clone()
}

/// A command from its words.
pub fn cmd<I, A>(words: I) -> Vec<Vec<u8>>
where
    I: IntoIterator<Item = A>,
    A: AsRef<[u8]>,
{
    words.into_iter().map(|w| w.as_ref().to_vec()).collect()
}

fn encode(cmds: &[Vec<Vec<u8>>]) -> Vec<u8> {
    let mut out = Vec::new();
    for c in cmds {
        out.extend_from_slice(format!("*{}\r\n", c.len()).as_bytes());
        for w in c {
            out.extend_from_slice(format!("${}\r\n", w.len()).as_bytes());
            out.extend_from_slice(w);
            out.extend_from_slice(b"\r\n");
        }
    }
    out
}

/// Why an exchange failed, and whether the command may be sent again.
enum Failure {
    /// Nothing reached the server, or it closed the connection before
    /// answering anything: safe to send again on a new connection.
    Stale(Error),
    Other(Error),
}

impl Node {
    pub fn endpoint(&self) -> &Endpoint {
        &self.ep
    }

    /// Sends one command; a server error is `Err(Error::Server)`.
    pub async fn query(&self, command: Vec<Vec<u8>>) -> Result<Value, Error> {
        match self.pipeline(vec![command]).await?.pop() {
            Some(Value::Error(e)) => Err(Error::Server(e)),
            Some(v) => Ok(v),
            None => Err(Error::Io("no reply".into())),
        }
    }

    /// Sends commands on one connection and returns their replies, server
    /// errors included as [`Value::Error`].
    pub async fn pipeline(&self, cmds: Vec<Vec<Vec<u8>>>) -> Result<Vec<Value>, Error> {
        let payload = encode(&cmds);
        if let Some(mut conn) = self.take_idle() {
            // a kept connection the server may have closed since
            match self.exchange(&mut conn, &payload, cmds.len()).await {
                Ok(replies) => {
                    self.keep(conn);
                    return Ok(replies);
                }
                Err(Failure::Other(e)) => return Err(e),
                Err(Failure::Stale(_)) => {}
            }
        }
        let mut conn = self.connect().await?;
        match self.exchange(&mut conn, &payload, cmds.len()).await {
            Ok(replies) => {
                self.keep(conn);
                Ok(replies)
            }
            Err(Failure::Stale(e) | Failure::Other(e)) => Err(e),
        }
    }

    async fn exchange(
        &self,
        conn: &mut Conn,
        payload: &[u8],
        n: usize,
    ) -> Result<Vec<Value>, Failure> {
        let timeout = self.ep.timeout;
        let write = async {
            conn.write_all(payload).await?;
            conn.flush().await
        };
        match tokio::time::timeout(timeout, write).await {
            Ok(Ok(())) => {}
            Ok(Err(e)) => return Err(Failure::Stale(io(e))),
            Err(_) => return Err(Failure::Other(Error::Io("timeout".into()))),
        }
        let mut replies = Vec::with_capacity(n);
        for i in 0..n {
            match tokio::time::timeout(timeout, read_value(conn, 0)).await {
                Ok(Ok(v)) => replies.push(v),
                Ok(Err(Read::Closed)) if i == 0 => {
                    return Err(Failure::Stale(Error::Io("closed".into())))
                }
                Ok(Err(Read::Closed)) => return Err(Failure::Other(Error::Io("closed".into()))),
                Ok(Err(Read::Bad(e))) => return Err(Failure::Other(Error::Io(e))),
                Err(_) => return Err(Failure::Other(Error::Io("timeout".into()))),
            }
        }
        Ok(replies)
    }

    async fn connect(&self) -> Result<Conn, Error> {
        let ep = &self.ep;
        let open = async {
            let tcp = TcpStream::connect((ep.host.as_str(), ep.port))
                .await
                .map_err(io)?;
            let _ = tcp.set_nodelay(true);
            let stream: Box<dyn Stream> = match &ep.tls {
                None => Box::new(tcp),
                Some(t) => Box::new(tls(tcp, &ep.host, t).await?),
            };
            Ok::<_, Error>(BufStream::new(stream))
        };
        let mut conn = tokio::time::timeout(ep.timeout, open)
            .await
            .map_err(|_| Error::Io("timeout".into()))??;
        let mut setup = Vec::new();
        if let Some(p) = ep.password.as_deref().filter(|p| !p.is_empty()) {
            setup.push(match &ep.username {
                Some(u) => cmd(["AUTH", u, p]),
                None => cmd(["AUTH", p]),
            });
        }
        if ep.database != 0 {
            setup.push(cmd(["SELECT".to_string(), ep.database.to_string()]));
        }
        if !setup.is_empty() {
            let replies = self
                .exchange(&mut conn, &encode(&setup), setup.len())
                .await
                .map_err(|(Failure::Stale(e) | Failure::Other(e))| e)?;
            for r in replies {
                if let Value::Error(e) = r {
                    return Err(Error::Server(e));
                }
            }
        }
        Ok(conn)
    }

    fn take_idle(&self) -> Option<Conn> {
        let mut idle = self.idle.lock().unwrap_or_else(|p| p.into_inner());
        let keepalive = self.ep.keepalive;
        idle.retain(|(since, _)| since.elapsed() < keepalive);
        idle.pop().map(|(_, c)| c)
    }

    fn keep(&self, conn: Conn) {
        let mut idle = self.idle.lock().unwrap_or_else(|p| p.into_inner());
        if idle.len() < self.ep.pool_size {
            idle.push((Instant::now(), conn));
        }
    }

    #[cfg(test)]
    fn idle_count(&self) -> usize {
        self.idle.lock().unwrap().len()
    }
}

async fn tls(
    tcp: TcpStream,
    host: &str,
    t: &Tls,
) -> Result<tokio_openssl::SslStream<TcpStream>, Error> {
    let mut b =
        openssl::ssl::SslConnector::builder(openssl::ssl::SslMethod::tls_client()).map_err(io)?;
    if !t.verify {
        b.set_verify(openssl::ssl::SslVerifyMode::NONE);
    }
    let name = t.server_name.as_deref().unwrap_or(host);
    let mut config = b.build().configure().map_err(io)?;
    // no SNI for addresses, as APISIX
    if name.parse::<std::net::IpAddr>().is_ok() {
        config.set_use_server_name_indication(false);
    }
    if !t.verify {
        config.set_verify_hostname(false);
    }
    let ssl = config.into_ssl(name).map_err(io)?;
    let mut stream = tokio_openssl::SslStream::new(ssl, tcp).map_err(io)?;
    std::pin::Pin::new(&mut stream)
        .connect()
        .await
        .map_err(|e| Error::Io(format!("TLS handshake: {e}")))?;
    Ok(stream)
}

enum Read {
    /// The connection ended before a reply started.
    Closed,
    Bad(String),
}

async fn read_line<R: AsyncBufReadExt + Unpin>(r: &mut R) -> Result<String, Read> {
    let mut line = Vec::new();
    let n = (&mut *r)
        .take(64 * 1024)
        .read_until(b'\n', &mut line)
        .await
        .map_err(|e| Read::Bad(e.to_string()))?;
    if n == 0 {
        return Err(Read::Closed);
    }
    if !line.ends_with(b"\r\n") {
        return Err(Read::Bad("malformed reply".into()));
    }
    line.truncate(line.len() - 2);
    String::from_utf8(line).map_err(|_| Read::Bad("malformed reply".into()))
}

fn read_value<'a, R: AsyncBufReadExt + Unpin + Send>(
    r: &'a mut R,
    depth: usize,
) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<Value, Read>> + Send + 'a>> {
    Box::pin(async move {
        let line = match read_line(r).await {
            Err(Read::Closed) if depth > 0 => return Err(Read::Bad("closed".into())),
            other => other?,
        };
        let bad = || Read::Bad(format!("malformed reply: {line:.40}"));
        let (kind, rest) = match line.as_bytes().first() {
            Some(b) if b.is_ascii() => (*b, &line[1..]),
            _ => return Err(bad()),
        };
        match kind {
            b'+' => Ok(Value::Status(rest.to_string())),
            b'-' => Ok(Value::Error(rest.to_string())),
            b':' => rest.parse().map(Value::Int).map_err(|_| bad()),
            b'$' => {
                let len: i64 = rest.parse().map_err(|_| bad())?;
                if len < 0 {
                    return Ok(Value::Nil);
                }
                let len = len as usize;
                if len > MAX_BULK {
                    return Err(Read::Bad("reply too large".into()));
                }
                let mut buf = vec![0; len + 2];
                r.read_exact(&mut buf)
                    .await
                    .map_err(|e| Read::Bad(e.to_string()))?;
                if !buf.ends_with(b"\r\n") {
                    return Err(bad());
                }
                buf.truncate(len);
                Ok(Value::Bulk(buf))
            }
            b'*' => {
                let len: i64 = rest.parse().map_err(|_| bad())?;
                if len < 0 {
                    return Ok(Value::Nil);
                }
                if depth >= MAX_DEPTH || len as usize > MAX_BULK {
                    return Err(Read::Bad("reply too deep".into()));
                }
                let mut items = Vec::with_capacity((len as usize).min(1024));
                for _ in 0..len {
                    items.push(read_value(r, depth + 1).await?);
                }
                Ok(Value::Array(items))
            }
            _ => Err(bad()),
        }
    })
}

/// A Lua script sent by its SHA-1, and in full when the server does not
/// have it yet.
pub struct Script {
    src: &'static str,
    sha: String,
}

impl Script {
    pub fn new(src: &'static str) -> Self {
        let sha = openssl::sha::sha1(src.as_bytes())
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect();
        Script { src, sha }
    }
}

/// The servers a plugin talks to.
#[derive(Clone)]
pub enum Client {
    Single(Arc<Node>),
    Cluster(Arc<Cluster>),
    Sentinel(Arc<Sentinel>),
}

impl Client {
    /// Runs `script` with one key and its arguments.
    pub async fn eval(&self, script: &Script, key: &str, args: &[String]) -> Result<Value, Error> {
        let build = |verb: &str, first: &str| {
            let mut c = cmd([verb, first, "1", key]);
            c.extend(args.iter().map(|a| a.as_bytes().to_vec()));
            c
        };
        match self.keyed(key, build("EVALSHA", &script.sha)).await {
            Err(Error::Server(e)) if e.starts_with("NOSCRIPT") => {
                self.keyed(key, build("EVAL", script.src)).await
            }
            other => other,
        }
    }

    pub async fn get(&self, key: &str) -> Result<Value, Error> {
        self.keyed(key, cmd(["GET", key])).await
    }

    async fn keyed(&self, key: &str, command: Vec<Vec<u8>>) -> Result<Value, Error> {
        match self {
            Client::Single(n) => n.query(command).await,
            Client::Cluster(c) => c.query(key, command).await,
            Client::Sentinel(s) => s.query(command).await,
        }
    }
}

/// CRC16/XMODEM of the key's hash tag, as Redis Cluster places keys.
pub fn slot(key: &[u8]) -> u16 {
    let tagged = key
        .iter()
        .position(|&b| b == b'{')
        .and_then(|open| {
            let close = key[open + 1..].iter().position(|&b| b == b'}')?;
            (close > 0).then(|| &key[open + 1..open + 1 + close])
        })
        .unwrap_or(key);
    let mut crc: u16 = 0;
    for &b in tagged {
        crc ^= (b as u16) << 8;
        for _ in 0..8 {
            crc = if crc & 0x8000 != 0 {
                (crc << 1) ^ 0x1021
            } else {
                crc << 1
            };
        }
    }
    crc % CLUSTER_SLOTS
}

#[derive(Debug, Clone)]
struct SlotRange {
    start: u16,
    end: u16,
    host: String,
    port: u16,
}

/// A Redis Cluster: commands go to the master of their key's slot.
pub struct Cluster {
    seeds: Vec<(String, u16)>,
    /// Connection settings of every node; host and port are replaced.
    template: Endpoint,
    slots: Mutex<Vec<SlotRange>>,
}

/// `host:port`, the port required.
pub fn parse_node(s: &str) -> Option<(String, u16)> {
    let (host, port) = s.rsplit_once(':')?;
    let host = host.trim_start_matches('[').trim_end_matches(']');
    if host.is_empty() {
        return None;
    }
    Some((host.to_string(), port.parse().ok()?))
}

impl Cluster {
    /// The cluster of `seeds`, shared by everything configured the same way.
    pub fn shared(seeds: Vec<(String, u16)>, template: Endpoint) -> Arc<Cluster> {
        static CLUSTERS: OnceLock<Mutex<HashMap<String, Arc<Cluster>>>> = OnceLock::new();
        let key = format!("{seeds:?}|{}", template.pool_name());
        let mut all = CLUSTERS
            .get_or_init(Default::default)
            .lock()
            .unwrap_or_else(|p| p.into_inner());
        all.entry(key)
            .or_insert_with(|| {
                Arc::new(Cluster {
                    seeds,
                    template,
                    slots: Mutex::new(Vec::new()),
                })
            })
            .clone()
    }

    fn node(&self, host: &str, port: u16) -> Arc<Node> {
        let mut ep = self.template.clone();
        ep.host = host.to_string();
        ep.port = port;
        node(ep)
    }

    /// Asks the seeds, then the known masters, for the slot map.
    pub async fn refresh(&self) -> Result<(), Error> {
        let mut candidates = self.seeds.clone();
        for r in self.slots.lock().unwrap_or_else(|p| p.into_inner()).iter() {
            let addr = (r.host.clone(), r.port);
            if !candidates.contains(&addr) {
                candidates.push(addr);
            }
        }
        let mut last = Error::Io("no cluster nodes".into());
        for (host, port) in candidates {
            match self
                .node(&host, port)
                .query(cmd(["CLUSTER", "SLOTS"]))
                .await
            {
                Ok(v) => match parse_slots(&v, &host) {
                    Some(map) if !map.is_empty() => {
                        *self.slots.lock().unwrap_or_else(|p| p.into_inner()) = map;
                        return Ok(());
                    }
                    _ => last = Error::Io("malformed CLUSTER SLOTS reply".into()),
                },
                Err(e) => last = e,
            }
        }
        Err(last)
    }

    fn route(&self, slot: u16) -> Option<(String, u16)> {
        self.slots
            .lock()
            .unwrap_or_else(|p| p.into_inner())
            .iter()
            .find(|r| r.start <= slot && slot <= r.end)
            .map(|r| (r.host.clone(), r.port))
    }

    async fn query(&self, key: &str, command: Vec<Vec<u8>>) -> Result<Value, Error> {
        let slot = slot(key.as_bytes());
        let mut target = match self.route(slot) {
            Some(t) => t,
            None => {
                self.refresh().await?;
                self.route(slot)
                    .ok_or_else(|| Error::Io(format!("no node for slot {slot}")))?
            }
        };
        let mut asking = false;
        for _ in 0..5 {
            let node = self.node(&target.0, target.1);
            let reply = if asking {
                node.pipeline(vec![cmd(["ASKING"]), command.clone()])
                    .await
                    .map(|mut r| r.pop().unwrap_or(Value::Nil))
            } else {
                node.pipeline(vec![command.clone()])
                    .await
                    .map(|mut r| r.pop().unwrap_or(Value::Nil))
            };
            let err = match reply {
                Ok(Value::Error(e)) => e,
                Ok(v) => return Ok(v),
                Err(e) => {
                    // the map may be stale; the command is not sent again
                    let _ = self.refresh().await;
                    return Err(e);
                }
            };
            let mut words = err.split(' ');
            let redirect = match words.next() {
                Some("MOVED") => Some(false),
                Some("ASK") => Some(true),
                _ => None,
            };
            let to = words.nth(1).and_then(parse_node);
            match (redirect, to) {
                (Some(ask), Some(to)) => {
                    if !ask {
                        let _ = self.refresh().await;
                    }
                    asking = ask;
                    target = to;
                }
                _ => return Err(Error::Server(err)),
            }
        }
        Err(Error::Io("too many cluster redirections".into()))
    }
}

/// `CLUSTER SLOTS`: `[[start, end, [host, port, ...], replicas...], ...]`.
/// An empty host means the node that answered.
fn parse_slots(v: &Value, asked: &str) -> Option<Vec<SlotRange>> {
    let Value::Array(ranges) = v else { return None };
    ranges
        .iter()
        .map(|r| {
            let Value::Array(r) = r else { return None };
            let Value::Array(master) = r.get(2)? else {
                return None;
            };
            let host = match master.first()? {
                Value::Bulk(h) if h.is_empty() || h == b"?" => asked.to_string(),
                Value::Bulk(h) => String::from_utf8(h.clone()).ok()?,
                _ => return None,
            };
            Some(SlotRange {
                start: u16::try_from(r.first()?.as_i64()?).ok()?,
                end: u16::try_from(r.get(1)?.as_i64()?).ok()?,
                host,
                port: u16::try_from(master.get(1)?.as_i64()?).ok()?,
            })
        })
        .collect()
}

/// Servers found through Redis Sentinel.
pub struct Sentinel {
    sentinels: Vec<Endpoint>,
    master_name: String,
    replica: bool,
    /// Connection settings of the data node; host and port are replaced.
    template: Endpoint,
    found: Mutex<Option<(Instant, String, u16)>>,
}

impl Sentinel {
    pub fn shared(
        sentinels: Vec<Endpoint>,
        master_name: &str,
        replica: bool,
        template: Endpoint,
    ) -> Arc<Sentinel> {
        static ALL: OnceLock<Mutex<HashMap<String, Arc<Sentinel>>>> = OnceLock::new();
        let names: Vec<_> = sentinels.iter().map(Endpoint::pool_name).collect();
        let key = format!("{names:?}|{master_name}|{replica}|{}", template.pool_name());
        let mut all = ALL
            .get_or_init(Default::default)
            .lock()
            .unwrap_or_else(|p| p.into_inner());
        all.entry(key)
            .or_insert_with(|| {
                Arc::new(Sentinel {
                    sentinels,
                    master_name: master_name.to_string(),
                    replica,
                    template,
                    found: Mutex::new(None),
                })
            })
            .clone()
    }

    async fn discover(&self) -> Result<(String, u16), Error> {
        let mut last = Error::Io("no sentinels".into());
        for s in &self.sentinels {
            let sentinel = node(s.clone());
            if self.replica {
                match sentinel
                    .query(cmd(["SENTINEL", "replicas", &self.master_name]))
                    .await
                {
                    Ok(v) => {
                        if let Some(addr) = pick_replica(&v) {
                            return Ok(addr);
                        }
                        // no healthy replica: the master, as
                        // lua-resty-redis-connector falls back
                    }
                    Err(e) => {
                        last = e;
                        continue;
                    }
                }
            }
            match sentinel
                .query(cmd([
                    "SENTINEL",
                    "get-master-addr-by-name",
                    &self.master_name,
                ]))
                .await
            {
                Ok(Value::Array(a)) if a.len() == 2 => {
                    let host = match &a[0] {
                        Value::Bulk(h) => String::from_utf8_lossy(h).into_owned(),
                        _ => continue,
                    };
                    match a[1].as_i64().and_then(|p| u16::try_from(p).ok()) {
                        Some(port) => return Ok((host, port)),
                        None => continue,
                    }
                }
                Ok(_) => last = Error::Io(format!("master {} unknown", self.master_name)),
                Err(e) => last = e,
            }
        }
        Err(last)
    }

    async fn query(&self, command: Vec<Vec<u8>>) -> Result<Value, Error> {
        let cached = self
            .found
            .lock()
            .unwrap_or_else(|p| p.into_inner())
            .clone()
            .filter(|(at, _, _)| at.elapsed() < SENTINEL_TTL);
        let (host, port) = match cached {
            Some((_, h, p)) => (h, p),
            None => {
                let (h, p) = self.discover().await?;
                *self.found.lock().unwrap_or_else(|p| p.into_inner()) =
                    Some((Instant::now(), h.clone(), p));
                (h, p)
            }
        };
        let mut ep = self.template.clone();
        ep.host = host;
        ep.port = port;
        let result = node(ep).query(command).await;
        // a failover moves the master: ask the sentinels again
        if matches!(&result, Err(Error::Io(_)))
            || matches!(&result, Err(Error::Server(e)) if e.starts_with("READONLY"))
        {
            *self.found.lock().unwrap_or_else(|p| p.into_inner()) = None;
        }
        result
    }
}

/// A replica not flagged down or disconnected, at random.
fn pick_replica(v: &Value) -> Option<(String, u16)> {
    use rand::seq::SliceRandom;
    let Value::Array(replicas) = v else {
        return None;
    };
    let healthy: Vec<(String, u16)> = replicas
        .iter()
        .filter_map(|r| {
            let Value::Array(kv) = r else { return None };
            let mut fields = HashMap::new();
            for pair in kv.chunks(2) {
                if let [Value::Bulk(k), Value::Bulk(v)] = pair {
                    fields.insert(
                        String::from_utf8_lossy(k).into_owned(),
                        String::from_utf8_lossy(v).into_owned(),
                    );
                }
            }
            let flags = fields.get("flags")?;
            if flags
                .split(',')
                .any(|f| matches!(f, "s_down" | "o_down" | "disconnected"))
            {
                return None;
            }
            Some((fields.get("ip")?.clone(), fields.get("port")?.parse().ok()?))
        })
        .collect();
    healthy.choose(&mut rand::thread_rng()).cloned()
}

#[cfg(test)]
pub(crate) mod fake {
    //! A Redis server for tests: answers commands with a handler and
    //! records them.
    use std::io::{BufRead, BufReader, Write};
    use std::sync::{Arc, Mutex};

    pub type Seen = Arc<Mutex<Vec<Vec<String>>>>;

    fn read_command(r: &mut impl BufRead) -> Option<Vec<String>> {
        let mut line = String::new();
        if r.read_line(&mut line).ok()? == 0 {
            return None;
        }
        let n: usize = line.trim_end().strip_prefix('*')?.parse().ok()?;
        let mut words = Vec::with_capacity(n);
        for _ in 0..n {
            line.clear();
            r.read_line(&mut line).ok()?;
            let len: usize = line.trim_end().strip_prefix('$')?.parse().ok()?;
            let mut buf = vec![0; len + 2];
            r.read_exact(&mut buf).ok()?;
            buf.truncate(len);
            words.push(String::from_utf8(buf).ok()?);
        }
        Some(words)
    }

    /// A server answering each command with the RESP `handler` returns
    /// (nothing: closes the connection).
    pub fn server(
        handler: impl Fn(&[String]) -> String + Send + Sync + 'static,
    ) -> (String, u16, Seen) {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let seen = Seen::default();
        let kept = seen.clone();
        let handler = Arc::new(handler);
        std::thread::spawn(move || {
            for conn in listener.incoming() {
                let Ok(conn) = conn else { continue };
                let (seen, handler) = (kept.clone(), handler.clone());
                std::thread::spawn(move || {
                    let mut w = conn.try_clone().unwrap();
                    let mut r = BufReader::new(conn);
                    while let Some(c) = read_command(&mut r) {
                        let reply = handler(&c);
                        seen.lock().unwrap().push(c);
                        // an empty answer closes the connection
                        if reply.is_empty() || w.write_all(reply.as_bytes()).is_err() {
                            break;
                        }
                    }
                });
            }
        });
        ("127.0.0.1".into(), port, seen)
    }

    pub fn bulk(s: &str) -> String {
        format!("${}\r\n{s}\r\n", s.len())
    }
}

#[cfg(test)]
mod tests {
    use super::fake::{bulk, server};
    use super::*;
    use crate::plugins::testutil::block_on;

    fn ep(host: &str, port: u16) -> Endpoint {
        Endpoint::new(host, port)
    }

    #[test]
    fn slots_follow_hash_tags() {
        // values from the Redis Cluster specification
        assert_eq!(slot(b"123456789"), 0x31C3);
        assert_eq!(slot(b"{user1000}.following"), slot(b"user1000"));
        assert_eq!(slot(b"foo{}{bar}"), slot(b"foo{}{bar}"));
        assert_ne!(slot(b"foo{}{bar}"), slot(b"bar"));
        assert_eq!(slot(b"foo{{bar}}zap"), slot(b"{bar"));
    }

    #[test]
    fn scripts_go_by_sha_then_in_full() {
        let (host, port, seen) = server(|c| match c[0].as_str() {
            "EVALSHA" => "-NOSCRIPT No matching script.\r\n".into(),
            "EVAL" => "*2\r\n$1\r\n1\r\n:60000\r\n".into(),
            _ => "-ERR unknown\r\n".into(),
        });
        let client = Client::Single(node(ep(&host, port)));
        let script = Script::new("return 1");
        let v = block_on(client.eval(&script, "k", &["5".into(), "60".into()])).unwrap();
        assert_eq!(
            v,
            Value::Array(vec![Value::Bulk(b"1".to_vec()), Value::Int(60000)])
        );
        let seen = seen.lock().unwrap();
        assert_eq!(
            seen[0],
            [
                "EVALSHA",
                "e0e1f9fabfc9d4800c877a703b823ac0578ff8db",
                "1",
                "k",
                "5",
                "60"
            ]
        );
        assert_eq!(seen[1], ["EVAL", "return 1", "1", "k", "5", "60"]);
    }

    #[test]
    fn new_connections_authenticate_and_select_then_are_kept() {
        let (host, port, seen) = server(|c| match c[0].as_str() {
            "AUTH" | "SELECT" => "+OK\r\n".into(),
            "GET" => bulk("7"),
            _ => "-ERR\r\n".into(),
        });
        let mut e = ep(&host, port);
        e.username = Some("app".into());
        e.password = Some("pw".into());
        e.database = 2;
        let n = node(e);
        block_on(async {
            assert_eq!(n.query(cmd(["GET", "a"])).await.unwrap().as_i64(), Some(7));
            assert_eq!(n.query(cmd(["GET", "b"])).await.unwrap().as_i64(), Some(7));
        });
        let seen = seen.lock().unwrap();
        let verbs: Vec<_> = seen.iter().map(|c| c.join(" ")).collect();
        assert_eq!(verbs, ["AUTH app pw", "SELECT 2", "GET a", "GET b"]);
        assert_eq!(n.idle_count(), 1);
    }

    #[test]
    fn a_kept_connection_closed_by_the_server_is_replaced() {
        let calls = std::sync::atomic::AtomicUsize::new(0);
        let (host, port, seen) =
            server(
                move |_| match calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst) {
                    1 => String::new(),
                    _ => bulk("ok"),
                },
            );
        let n = node(ep(&host, port));
        block_on(async {
            assert!(n.query(cmd(["GET", "a"])).await.is_ok());
            assert_eq!(
                n.query(cmd(["GET", "b"])).await.unwrap(),
                Value::Bulk(b"ok".to_vec())
            );
        });
        assert_eq!(seen.lock().unwrap().len(), 3);
    }

    #[test]
    fn refused_credentials_are_errors() {
        let (host, port, _) = server(|c| match c[0].as_str() {
            "AUTH" => "-WRONGPASS invalid username-password pair\r\n".into(),
            _ => bulk("1"),
        });
        let mut e = ep(&host, port);
        e.password = Some("bad".into());
        let err = block_on(node(e).query(cmd(["GET", "a"]))).unwrap_err();
        assert_eq!(
            err,
            Error::Server("WRONGPASS invalid username-password pair".into())
        );
    }

    #[test]
    fn pools_are_kept_apart_by_database_and_credentials() {
        let a = ep("h", 1);
        let mut b = a.clone();
        b.database = 1;
        let mut c = a.clone();
        c.password = Some("x".into());
        let names = [a.pool_name(), b.pool_name(), c.pool_name()];
        assert_eq!(names[0], "redis#h#1#0");
        assert_eq!(names[1], "redis#h#1#1");
        assert!(names[2].starts_with("redis#h#1#0#"));
        assert!(!names[2].contains('x'));
    }

    #[test]
    fn cluster_routes_by_slot_and_follows_redirections() {
        // node b owns everything; node a answers CLUSTER SLOTS and redirects
        let (bh, bp, b_seen) = server(|c| match c[0].as_str() {
            "ASKING" => "+OK\r\n".into(),
            _ => bulk("from-b"),
        });
        let slots = format!("*1\r\n*3\r\n:0\r\n:16383\r\n*2\r\n{}:{bp}\r\n", bulk(&bh));
        let moved = format!("-MOVED 1 {bh}:{bp}\r\n");
        let (ah, ap, _) = server(move |c| match c[0].as_str() {
            "CLUSTER" => slots.clone(),
            _ => moved.clone(),
        });
        let cluster = Cluster::shared(vec![(ah, ap)], ep("", 0));
        let client = Client::Cluster(cluster.clone());
        let v = block_on(client.get("k")).unwrap();
        assert_eq!(v, Value::Bulk(b"from-b".to_vec()));
        assert_eq!(cluster.route(slot(b"k")), Some((bh.clone(), bp)));
        assert_eq!(b_seen.lock().unwrap()[0], ["GET", "k"]);

        // ASK: one command to the other node, preceded by ASKING
        let ask = format!("-ASK 5 {bh}:{bp}\r\n");
        let (ch, cp, _) = server(move |c| match c[0].as_str() {
            "CLUSTER" => "-ERR not asked\r\n".into(),
            _ => ask.clone(),
        });
        let c2 = Cluster::shared(vec![(ch.clone(), cp)], ep("", 0));
        *c2.slots.lock().unwrap() = vec![SlotRange {
            start: 0,
            end: 16383,
            host: ch.clone(),
            port: cp,
        }];
        let v = block_on(Client::Cluster(c2.clone()).get("x")).unwrap();
        assert_eq!(v, Value::Bulk(b"from-b".to_vec()));
        let b_seen = b_seen.lock().unwrap();
        assert_eq!(b_seen[b_seen.len() - 2], ["ASKING"]);
        // ASK does not change the map
        assert_eq!(c2.route(slot(b"x")), Some((ch, cp)));
    }

    #[test]
    fn sentinel_finds_the_master_and_replicas() {
        let (mh, mp, m_seen) = server(|_| bulk("from-master"));
        let (rh, rp, _) = server(|_| bulk("from-replica"));
        let master = format!("*2\r\n{}{}", bulk(&mh), bulk(&mp.to_string()));
        let replica = |flags: &str, port: u16| {
            let kv = [
                ("ip", rh.clone()),
                ("port", port.to_string()),
                ("flags", flags.to_string()),
            ];
            let mut s = format!("*{}\r\n", kv.len() * 2);
            for (k, v) in kv {
                s.push_str(&bulk(k));
                s.push_str(&bulk(&v));
            }
            s
        };
        let replicas = format!(
            "*2\r\n{}{}",
            replica("slave,s_down", 1),
            replica("slave", rp)
        );
        let (sh, sp, s_seen) = server(move |c| match (c[0].as_str(), c[1].as_str()) {
            ("AUTH", _) => "+OK\r\n".into(),
            ("SENTINEL", "get-master-addr-by-name") if c[2] == "mymaster" => master.clone(),
            ("SENTINEL", "get-master-addr-by-name") => "*-1\r\n".into(),
            ("SENTINEL", "replicas") => replicas.clone(),
            _ => "-ERR\r\n".into(),
        });
        let mut s = ep(&sh, sp);
        s.password = Some("sentinel-pw".into());
        let m = Sentinel::shared(vec![s.clone()], "mymaster", false, ep("", 0));
        let v = block_on(Client::Sentinel(m).get("k")).unwrap();
        assert_eq!(v, Value::Bulk(b"from-master".to_vec()));
        assert_eq!(m_seen.lock().unwrap()[0], ["GET", "k"]);
        assert_eq!(s_seen.lock().unwrap()[0], ["AUTH", "sentinel-pw"]);

        let r = Sentinel::shared(vec![s.clone()], "mymaster", true, ep("", 0));
        let v = block_on(Client::Sentinel(r).get("k")).unwrap();
        assert_eq!(v, Value::Bulk(b"from-replica".to_vec()));

        let unknown = Sentinel::shared(vec![s], "other", false, ep("", 0));
        assert!(block_on(Client::Sentinel(unknown).get("k")).is_err());
    }

    #[test]
    fn unreachable_servers_are_io_errors() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        drop(listener);
        let err = block_on(node(ep("127.0.0.1", port)).query(cmd(["GET", "a"]))).unwrap_err();
        assert!(matches!(err, Error::Io(_)), "{err:?}");
    }

    #[test]
    fn parses_node_addresses() {
        assert_eq!(parse_node("10.0.0.1:7000"), Some(("10.0.0.1".into(), 7000)));
        assert_eq!(parse_node("[::1]:7000"), Some(("::1".into(), 7000)));
        assert_eq!(parse_node("redis"), None);
        assert_eq!(parse_node(":7000"), None);
    }
}
