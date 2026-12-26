// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ldap-auth`: HTTP Basic credentials checked with an LDAP simple bind, as
//! APISIX 3.21's ldap-auth does.
//!
//! The bind DN is `<uid>=<username>,<base_dn>` (the username escaped per RFC
//! 4514); a successful bind identifies the consumer whose `user_dn` is that
//! DN. Connections are kept for reuse, like APISIX's 60 s keepalive.

use crate::plugins::auth::{self, basic_auth::BASE64};
use crate::plugins::{
    invalid, parse, BuildError, Consumer, Consumers, IoFuture, Outcome, Plugin, PluginCtx,
    RequestInfo,
};
use base64::Engine;
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::atomic::{AtomicI32, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::TcpStream;

const NAME: &str = "ldap-auth";
/// resty.ldap's socket timeout and keepalive.
const TIMEOUT: Duration = Duration::from_secs(10);
const KEEPALIVE: Duration = Duration::from_secs(60);
const POOL_SIZE: usize = 32;
/// resty.ldap's bound on one LDAP message.
const MAX_MESSAGE: usize = 16 * 1024 * 1024;

fn cn() -> String {
    "cn".into()
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    base_dn: String,
    ldap_uri: String,
    #[serde(default)]
    use_tls: bool,
    #[serde(default)]
    tls_verify: bool,
    #[serde(default = "cn")]
    uid: String,
    #[serde(default)]
    hide_credentials: bool,
    realm: Option<String>,
}

pub struct LdapAuth {
    base_dn: String,
    uid: String,
    hide_credentials: bool,
    realm: String,
    server: Arc<Server>,
}

impl LdapAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let (host, port) =
            parse_addr(&c.ldap_uri).ok_or_else(|| invalid(NAME, "invalid ldap_uri"))?;
        let tls = if c.use_tls {
            let mut b = openssl::ssl::SslConnector::builder(openssl::ssl::SslMethod::tls_client())
                .map_err(|e| invalid(NAME, e))?;
            if !c.tls_verify {
                b.set_verify(openssl::ssl::SslVerifyMode::NONE);
            }
            Some(b.build())
        } else {
            None
        };
        Ok(LdapAuth {
            base_dn: c.base_dn,
            uid: c.uid,
            hide_credentials: c.hide_credentials,
            realm: auth::realm(NAME, c.realm, "ldap")?,
            server: Arc::new(Server {
                host,
                port,
                tls,
                idle: Mutex::new(Vec::new()),
                message_id: AtomicI32::new(0),
            }),
        })
    }

    async fn check(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
        consumers: &Consumers,
    ) -> Outcome {
        ctx.redact_authorization |= self.hide_credentials;
        let fail = |message| auth::unauthorized("Basic", &self.realm, message);
        let Some(header) = req.header("authorization") else {
            return fail("Missing authorization in request");
        };
        let Some((user, password)) = credentials(header) else {
            return fail("Invalid authorization in request");
        };
        // An empty password is an unauthenticated bind, which some servers
        // accept: never sent.
        if password.is_empty() {
            return fail("Invalid user authorization");
        }
        let dn = format!("{}={},{}", self.uid, escape_dn_value(&user), self.base_dn);
        match self.server.bind(&dn, &password).await {
            Ok(true) => {}
            Ok(false) => return fail("Invalid user authorization"),
            Err(e) => {
                log::error!(
                    "ldap-auth: bind to {}:{} failed: {e}",
                    self.server.host,
                    self.server.port
                );
                return fail("Invalid user authorization");
            }
        }
        if consumers.by_ldap_dn.is_empty() {
            return fail("Missing related consumer");
        }
        let Some(consumer) = consumers.by_ldap_dn.get(&dn) else {
            return fail("Invalid user authorization");
        };
        ctx.identify_consumer(consumer.clone());
        if self.hide_credentials {
            ctx.remove_headers.push("authorization".into());
        }
        Outcome::Continue
    }
}

/// Indexes a consumer's `{"user_dn": ...}` credential.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let Some(dn) = conf.get("user_dn").and_then(Value::as_str) else {
        return Err("ldap-auth credential needs user_dn".into());
    };
    match idx.by_ldap_dn.insert(dn.to_string(), consumer.clone()) {
        Some(other) => Err(format!(
            "consumers {} and {} share the ldap-auth user_dn {dn}",
            other.username, consumer.username
        )),
        None => Ok(()),
    }
}

/// `core.utils.parse_addr`: `host`, `host:port` or `[v6]:port`; the port
/// defaults to 389.
fn parse_addr(addr: &str) -> Option<(String, u16)> {
    let (host, port) = if let Some(rest) = addr.strip_prefix('[') {
        let (host, after) = rest.split_once(']')?;
        match after.strip_prefix(':') {
            Some(p) => (host, Some(p)),
            None if after.is_empty() => (host, None),
            None => return None,
        }
    } else {
        match addr.rsplit_once(':') {
            Some((h, p)) if !h.contains(':') => (h, Some(p)),
            _ => (addr, None),
        }
    };
    if host.is_empty() {
        return None;
    }
    let port = match port {
        Some(p) => p.parse().ok()?,
        None => 389,
    };
    Some((host.to_string(), port))
}

/// Username and password from `Authorization: Basic ...`, as APISIX's
/// ldap-auth reads them: the decoded value split at every `:` (the first two
/// fields kept, empty ones at the end dropped), whitespace removed.
fn credentials(header: &str) -> Option<(String, String)> {
    static RE: OnceLock<Regex> = OnceLock::new();
    let re = RE.get_or_init(|| Regex::new(r"(?i:basic)\s(.+)").expect("valid regex"));
    let encoded = re.captures(header)?.get(1)?.as_str();
    let decoded = BASE64.decode(encoded).ok()?;
    let decoded = String::from_utf8_lossy(&decoded);
    // ngx_re.split: empty fields at the end are dropped
    let mut fields: Vec<&str> = decoded.split(':').collect();
    while fields.last() == Some(&"") {
        fields.pop();
    }
    let [user, password, ..] = fields[..] else {
        return None;
    };
    let strip = |s: &str| {
        s.chars()
            .filter(|c| !matches!(c, ' ' | '\t' | '\n' | '\x0b' | '\x0c' | '\r'))
            .collect::<String>()
    };
    Some((strip(user), strip(password)))
}

/// RFC 4514 escaping of an attribute value, as resty.ldap does it.
fn escape_dn_value(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        match c {
            '\\' | '"' | ',' | '+' | '<' | '>' | ';' | '=' => {
                out.push('\\');
                out.push(c);
            }
            '\0' => out.push_str("\\00"),
            _ => out.push(c),
        }
    }
    if value.len() > 1 && value.ends_with(' ') {
        out.pop();
        out.push_str("\\ ");
    }
    if value.starts_with(' ') || value.starts_with('#') {
        out.insert(0, '\\');
    }
    out
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}

/// An LDAP server and the connections kept to it.
struct Server {
    host: String,
    port: u16,
    tls: Option<openssl::ssl::SslConnector>,
    idle: Mutex<Vec<(Instant, Box<dyn Stream>)>>,
    message_id: AtomicI32,
}

impl Server {
    /// Simple bind: `Ok(true)` when the server accepts the credentials,
    /// `Ok(false)` when it refuses them, `Err` when it cannot be asked.
    async fn bind(&self, dn: &str, password: &str) -> Result<bool, String> {
        if let Some(mut conn) = self.take_idle() {
            // a kept connection the server may have closed since: on failure,
            // asked again on a new one
            if let Ok(code) = self.exchange(&mut conn, dn, password).await {
                self.keep(conn);
                return Ok(code == 0);
            }
        }
        let mut conn = tokio::time::timeout(TIMEOUT, self.connect())
            .await
            .map_err(|_| "connect timed out".to_string())??;
        let code = self.exchange(&mut conn, dn, password).await?;
        // kept whatever the answer: a refused bind leaves the connection
        // anonymous (RFC 4513 s4), and the next request binds again
        self.keep(conn);
        Ok(code == 0)
    }

    async fn exchange(
        &self,
        conn: &mut Box<dyn Stream>,
        dn: &str,
        password: &str,
    ) -> Result<u8, String> {
        let id = self.next_id();
        let answer = async {
            conn.write_all(&bind_request(id, dn, password))
                .await
                .map_err(|e| e.to_string())?;
            read_message(conn).await
        };
        let message = tokio::time::timeout(TIMEOUT, answer)
            .await
            .map_err(|_| "timed out".to_string())??;
        bind_result(&message, id)
    }

    fn next_id(&self) -> i32 {
        // message ids are 1..=i32::MAX; 0 is the server's unsolicited notices
        (self.message_id.fetch_add(1, Ordering::Relaxed) & i32::MAX).max(1)
    }

    async fn connect(&self) -> Result<Box<dyn Stream>, String> {
        let tcp = TcpStream::connect((self.host.as_str(), self.port))
            .await
            .map_err(|e| e.to_string())?;
        let Some(tls) = &self.tls else {
            return Ok(Box::new(tcp));
        };
        let ssl = tls
            .configure()
            .and_then(|c| c.into_ssl(&self.host))
            .map_err(|e| e.to_string())?;
        let mut stream = tokio_openssl::SslStream::new(ssl, tcp).map_err(|e| e.to_string())?;
        std::pin::Pin::new(&mut stream)
            .connect()
            .await
            .map_err(|e| format!("TLS handshake: {e}"))?;
        Ok(Box::new(stream))
    }

    fn take_idle(&self) -> Option<Box<dyn Stream>> {
        let mut idle = self.idle.lock().unwrap_or_else(|e| e.into_inner());
        idle.retain(|(since, _)| since.elapsed() < KEEPALIVE);
        idle.pop().map(|(_, conn)| conn)
    }

    fn keep(&self, conn: Box<dyn Stream>) {
        let mut idle = self.idle.lock().unwrap_or_else(|e| e.into_inner());
        if idle.len() < POOL_SIZE {
            idle.push((Instant::now(), conn));
        }
    }
}

/// A BER TLV.
fn tlv(tag: u8, content: &[u8]) -> Vec<u8> {
    let mut out = vec![tag];
    let len = content.len();
    if len < 0x80 {
        out.push(len as u8);
    } else {
        let bytes = len.to_be_bytes();
        let skip = bytes.iter().take_while(|b| **b == 0).count();
        out.push(0x80 | (bytes.len() - skip) as u8);
        out.extend_from_slice(&bytes[skip..]);
    }
    out.extend_from_slice(content);
    out
}

/// A non-negative BER INTEGER.
fn integer(n: i32) -> Vec<u8> {
    let bytes = n.to_be_bytes();
    let mut skip = 0;
    while skip < 3 && bytes[skip] == 0 && bytes[skip + 1] < 0x80 {
        skip += 1;
    }
    tlv(0x02, &bytes[skip..])
}

/// LDAPMessage { messageID, BindRequest { version 3, name, simple } }.
fn bind_request(id: i32, dn: &str, password: &str) -> Vec<u8> {
    let mut op = tlv(0x02, &[3]);
    op.extend(tlv(0x04, dn.as_bytes()));
    op.extend(tlv(0x80, password.as_bytes()));
    let mut message = integer(id);
    message.extend(tlv(0x60, &op));
    tlv(0x30, &message)
}

/// Splits one TLV off `buf`: its tag, content and what follows.
fn take(buf: &[u8]) -> Option<(u8, &[u8], &[u8])> {
    let (&tag, rest) = buf.split_first()?;
    let (&first, rest) = rest.split_first()?;
    let (len, rest) = if first < 0x80 {
        (first as usize, rest)
    } else {
        let n = (first & 0x7f) as usize;
        if n == 0 || n > 4 || rest.len() < n {
            return None;
        }
        let len = rest[..n]
            .iter()
            .fold(0usize, |acc, b| acc << 8 | *b as usize);
        (len, &rest[n..])
    };
    (rest.len() >= len).then(|| (tag, &rest[..len], &rest[len..]))
}

/// The resultCode of the BindResponse with message id `id`.
fn bind_result(message: &[u8], id: i32) -> Result<u8, String> {
    let bad = || "malformed bind response".to_string();
    let (0x02, got, rest) = take(message).ok_or_else(bad)? else {
        return Err(bad());
    };
    let got = got.iter().fold(0i64, |acc, b| acc << 8 | *b as i64);
    if got != i64::from(id) {
        return Err(format!("answer to message {got}, expected {id}"));
    }
    let (0x61, op, _) = take(rest).ok_or_else(bad)? else {
        return Err(bad());
    };
    match take(op) {
        Some((0x0a, [code], _)) => Ok(*code),
        Some((0x0a, _, _)) => Ok(u8::MAX),
        _ => Err(bad()),
    }
}

/// Reads one LDAPMessage (its content, without the SEQUENCE header).
async fn read_message(conn: &mut Box<dyn Stream>) -> Result<Vec<u8>, String> {
    let io = |e: std::io::Error| e.to_string();
    let mut head = [0u8; 2];
    conn.read_exact(&mut head).await.map_err(io)?;
    if head[0] != 0x30 {
        return Err("not an LDAP message".into());
    }
    let len = match head[1] {
        n if n < 0x80 => n as usize,
        0x80 | 0xff => return Err("invalid BER length".into()),
        n => {
            let n = (n & 0x7f) as usize;
            if n > 4 {
                return Err("invalid BER length".into());
            }
            let mut bytes = [0u8; 4];
            conn.read_exact(&mut bytes[4 - n..]).await.map_err(io)?;
            u32::from_be_bytes(bytes) as usize
        }
    };
    if len > MAX_MESSAGE {
        return Err(format!("LDAP message too large: {len} bytes"));
    }
    let mut body = vec![0u8; len];
    conn.read_exact(&mut body).await.map_err(io)?;
    Ok(body)
}

impl Plugin for LdapAuth {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2540
    }
    fn phase(&self) -> crate::plugins::Phase {
        crate::plugins::Phase::Rewrite
    }
    fn is_auth(&self) -> bool {
        true
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // Runs through access_io.
        Outcome::Reply(crate::plugins::Reply::status_page(500))
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(self.check(req, ctx, consumers))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use crate::plugins::Reply;
    use serde_json::json;
    use std::io::{Read, Write};

    type Binds = Arc<Mutex<Vec<(String, String)>>>;

    /// An LDAP server on 127.0.0.1 accepting the binds in `accept`; returns
    /// its address, the binds it got and how many connections it took.
    fn ldap(accept: &'static [(&'static str, &'static str)]) -> (String, Binds, Arc<Mutex<usize>>) {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let binds = Binds::default();
        let conns = Arc::new(Mutex::new(0));
        let (seen, count) = (binds.clone(), conns.clone());
        std::thread::spawn(move || {
            for conn in listener.incoming() {
                let Ok(mut conn) = conn else { continue };
                *count.lock().unwrap() += 1;
                let seen = seen.clone();
                std::thread::spawn(move || loop {
                    let mut head = [0u8; 2];
                    if conn.read_exact(&mut head).is_err() {
                        return;
                    }
                    let mut body = vec![0u8; head[1] as usize];
                    conn.read_exact(&mut body).unwrap();
                    let (_, id, rest) = take(&body).unwrap();
                    let (_, op, _) = take(rest).unwrap();
                    let (_, _, op) = take(op).unwrap();
                    let (_, dn, op) = take(op).unwrap();
                    let (_, pw, _) = take(op).unwrap();
                    let (dn, pw) = (
                        String::from_utf8(dn.to_vec()).unwrap(),
                        String::from_utf8(pw.to_vec()).unwrap(),
                    );
                    let ok = accept.iter().any(|(d, p)| *d == dn && *p == pw);
                    seen.lock().unwrap().push((dn, pw));
                    let mut res = tlv(0x0a, &[if ok { 0 } else { 49 }]);
                    res.extend(tlv(0x04, b""));
                    res.extend(tlv(0x04, b""));
                    let mut message = tlv(0x02, id);
                    message.extend(tlv(0x61, &res));
                    conn.write_all(&tlv(0x30, &message)).unwrap();
                });
            }
        });
        (addr, binds, conns)
    }

    fn consumers(dn: &str) -> Consumers {
        let mut c = Consumers::default();
        let alice = c.add("alice");
        index(&json!({ "user_dn": dn }), &alice, &mut c).unwrap();
        c
    }

    fn basic(user_pass: &str) -> String {
        format!(
            "Basic {}",
            base64::engine::general_purpose::STANDARD.encode(user_pass)
        )
    }

    fn run(p: &LdapAuth, req: &Req, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        block_on(p.access_io(&req.info(), ctx, consumers))
    }

    fn plugin(addr: &str, extra: Value) -> LdapAuth {
        let mut conf = json!({"ldap_uri": addr, "base_dn": "ou=users,dc=example,dc=org"});
        conf.as_object_mut()
            .unwrap()
            .extend(extra.as_object().unwrap().clone());
        LdapAuth::from_conf(&conf).unwrap()
    }

    fn refused(out: Outcome) -> (u16, String, String) {
        let Outcome::Reply(Reply {
            status,
            body,
            headers,
        }) = out
        else {
            panic!("expected a reply")
        };
        let www = headers
            .iter()
            .find(|(k, _)| k == "www-authenticate")
            .map(|(_, v)| v.clone())
            .unwrap_or_default();
        (status, body, www)
    }

    const ALICE: &str = "cn=alice,ou=users,dc=example,dc=org";

    #[test]
    fn a_bind_identifies_the_consumer_by_its_dn() {
        let (addr, binds, _) = ldap(&[(ALICE, "secret")]);
        let p = plugin(&addr, json!({"hide_credentials": true}));
        let mut ctx = PluginCtx::default();
        let req = Req::get("/").header("authorization", &basic("alice:secret"));
        assert!(matches!(
            run(&p, &req, &mut ctx, &consumers(ALICE)),
            Outcome::Continue
        ));
        assert_eq!(ctx.consumer.unwrap().username, "alice");
        assert_eq!(ctx.remove_headers, ["authorization"]);
        assert_eq!(*binds.lock().unwrap(), [(ALICE.into(), "secret".into())]);
    }

    #[test]
    fn refusals_answer_401_with_apisix_messages() {
        let (addr, _, _) = ldap(&[(ALICE, "secret")]);
        let p = plugin(&addr, json!({"realm": "corp"}));
        let cs = consumers(ALICE);
        let www = "Basic realm=\"corp\"".to_string();
        let msg = |m: &str| format!("{{\"message\":\"{m}\"}}\n");
        let ask = |auth: Option<&str>, cs: &Consumers| {
            let mut req = Req::get("/");
            if let Some(a) = auth {
                req = req.header("authorization", a);
            }
            refused(run(&p, &req, &mut PluginCtx::default(), cs))
        };
        assert_eq!(
            ask(None, &cs),
            (401, msg("Missing authorization in request"), www.clone())
        );
        assert_eq!(
            ask(Some("Bearer x"), &cs),
            (401, msg("Invalid authorization in request"), www.clone())
        );
        assert_eq!(
            ask(Some(&basic("alice")), &cs),
            (401, msg("Invalid authorization in request"), www.clone())
        );
        assert_eq!(
            ask(Some(&basic("alice:wrong")), &cs),
            (401, msg("Invalid user authorization"), www.clone())
        );
        // ngx_re.split drops empty trailing fields: "alice:" has one
        assert_eq!(
            ask(Some(&basic("alice:")), &cs),
            (401, msg("Invalid authorization in request"), www.clone())
        );
        assert_eq!(
            ask(Some(&basic("alice::")), &cs),
            (401, msg("Invalid authorization in request"), www.clone())
        );
        // a password of whitespace is empty once stripped: never sent
        assert_eq!(
            ask(Some(&basic("alice: ")), &cs),
            (401, msg("Invalid user authorization"), www.clone())
        );
        // bound, but no consumer uses ldap-auth / none has that DN
        let none = Consumers::default();
        assert_eq!(
            ask(Some(&basic("alice:secret")), &none),
            (401, msg("Missing related consumer"), www.clone())
        );
        let other = consumers("cn=bob,ou=users,dc=example,dc=org");
        assert_eq!(
            ask(Some(&basic("alice:secret")), &other),
            (401, msg("Invalid user authorization"), www)
        );
    }

    #[test]
    fn an_unreachable_server_refuses() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        drop(listener);
        let p = plugin(&addr, json!({}));
        let req = Req::get("/").header("authorization", &basic("alice:secret"));
        let (status, body, _) =
            refused(run(&p, &req, &mut PluginCtx::default(), &consumers(ALICE)));
        assert_eq!(
            (status, body.as_str()),
            (401, "{\"message\":\"Invalid user authorization\"}\n")
        );
    }

    #[test]
    fn connections_are_reused() {
        let (addr, binds, conns) = ldap(&[(ALICE, "secret")]);
        let p = plugin(&addr, json!({}));
        let cs = consumers(ALICE);
        block_on(async {
            for pass in ["secret", "wrong", "secret"] {
                let req = Req::get("/").header("authorization", &basic(&format!("alice:{pass}")));
                p.access_io(&req.info(), &mut PluginCtx::default(), &cs)
                    .await;
            }
        });
        assert_eq!(binds.lock().unwrap().len(), 3);
        assert_eq!(*conns.lock().unwrap(), 1);
    }

    #[test]
    fn the_username_is_escaped_and_the_password_cut_at_the_second_colon() {
        let (addr, binds, _) = ldap(&[]);
        let p = plugin(&addr, json!({"uid": "uid"}));
        let req = Req::get("/").header("authorization", &basic(" #a,b+c ;\"d\" :p w:rest"));
        run(&p, &req, &mut PluginCtx::default(), &consumers(ALICE));
        assert_eq!(
            *binds.lock().unwrap(),
            [(
                "uid=\\#a\\,b\\+c\\;\\\"d\\\",ou=users,dc=example,dc=org".into(),
                "pw".into()
            )]
        );
        assert_eq!(escape_dn_value(" a "), "\\ a\\ ");
        assert_eq!(escape_dn_value(" "), "\\ ");
        assert_eq!(escape_dn_value("a\0=b\\"), "a\\00\\=b\\\\");
    }

    #[test]
    fn configuration() {
        assert!(LdapAuth::from_conf(&json!({"ldap_uri": "h"})).is_err());
        assert!(LdapAuth::from_conf(&json!({"base_dn": "d"})).is_err());
        assert!(
            LdapAuth::from_conf(&json!({"ldap_uri": "h", "base_dn": "d", "realm": "a\"b"}))
                .is_err()
        );
        assert_eq!(parse_addr("ldap.local"), Some(("ldap.local".into(), 389)));
        assert_eq!(
            parse_addr("ldap.local:636"),
            Some(("ldap.local".into(), 636))
        );
        assert_eq!(parse_addr("[::1]:1389"), Some(("::1".into(), 1389)));
        assert_eq!(parse_addr("h:x"), None);
        let mut c = Consumers::default();
        let (a, b) = (c.add("a"), c.add("b"));
        index(&json!({"user_dn": "cn=x"}), &a, &mut c).unwrap();
        assert!(index(&json!({"user_dn": "cn=x"}), &b, &mut c).is_err());
        assert!(index(&json!({}), &b, &mut c).is_err());
    }

    #[test]
    fn ber_lengths() {
        let long = vec![7u8; 300];
        let t = tlv(0x04, &long);
        assert_eq!(&t[..4], &[0x04, 0x82, 0x01, 0x2c]);
        assert_eq!(take(&t), Some((0x04, &long[..], &[][..])));
        assert_eq!(integer(5), [0x02, 1, 5]);
        assert_eq!(integer(128), [0x02, 2, 0, 128]);
        assert_eq!(integer(0x0102_0304), [0x02, 4, 1, 2, 3, 4]);
    }
}
