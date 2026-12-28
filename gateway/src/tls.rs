// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Downstream TLS: certificates chosen per handshake from the SNI, with the
//! same matching rules as APISIX, the post-quantum hybrid key exchange
//! X25519MLKEM768 preferred over classical groups, and client certificates
//! checked as APISIX's `client` setting asks (mTLS).

use crate::config::Ssl;
use crate::metrics::metrics;
use crate::provider::Store;
use async_trait::async_trait;
use foreign_types::ForeignTypeRef;
use openssl::error::ErrorStack;
use openssl::hash::MessageDigest;
use openssl::pkey::{PKey, Private};
use openssl::ssl::{NameType, SslRef, SslVerifyMode};
use openssl::stack::Stack;
use openssl::x509::store::X509StoreBuilder;
use openssl::x509::verify::X509VerifyParam;
use openssl::x509::{X509NameRef, X509VerifyResult, X509};
use pingora::listeners::TlsAccept;
use pingora::tls::ext::{ssl_add_chain_cert, ssl_use_certificate, ssl_use_private_key};
use regex::Regex;
use std::any::Any;
use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

/// Key exchange groups in OpenSSL 3.5 tuple syntax. The hybrid post-quantum
/// group (ML-KEM-768 with X25519) forms the first tuple, so the server picks
/// it whenever the client supports it, asking for its key share with a
/// HelloRetryRequest if the client led with a classical one. Clients without
/// it get the classical groups of the second tuple.
pub const DEFAULT_GROUPS: &str = "X25519MLKEM768/X25519:P-256:P-384";

/// A certificate chain (leaf first) and its private key.
pub struct CertKey {
    pub chain: Vec<X509>,
    pub key: PKey<Private>,
    /// Client certificates asked for and checked (APISIX `client`).
    pub client: Option<Arc<ClientVerify>>,
}

/// The client certificate check of an `ssls` entry: APISIX's `client`
/// (`ca`, `depth`, `skip_mtls_uri_regex`).
pub struct ClientVerify {
    cas: Vec<X509>,
    depth: u32,
    /// URIs let through without a certificate. With none, the handshake
    /// requires a valid one; with some, it asks for one, and requests to
    /// other URIs without a valid certificate are refused (400).
    skip: Vec<Regex>,
}

impl ClientVerify {
    pub(crate) fn parse(v: &serde_json::Value) -> Result<ClientVerify, String> {
        let ca = v["ca"].as_str().ok_or("client: ca missing")?;
        let cas = X509::stack_from_pem(ca.as_bytes())
            .ok()
            .filter(|c| !c.is_empty())
            .ok_or("client: ca is not a PEM certificate")?;
        let depth = match &v["depth"] {
            serde_json::Value::Null => 1,
            d => d
                .as_u64()
                .and_then(|d| u32::try_from(d).ok())
                .ok_or("client: depth must be an integer >= 0")?,
        };
        let skip = match &v["skip_mtls_uri_regex"] {
            serde_json::Value::Null => Vec::new(),
            serde_json::Value::Array(list) if !list.is_empty() => list
                .iter()
                .map(|p| {
                    let p = p
                        .as_str()
                        .ok_or("client: skip_mtls_uri_regex holds strings")?;
                    Regex::new(p).map_err(|e| format!("client: skip_mtls_uri_regex {p:?}: {e}"))
                })
                .collect::<Result<_, String>>()?,
            _ => return Err("client: skip_mtls_uri_regex must be a non-empty array".into()),
        };
        Ok(ClientVerify { cas, depth, skip })
    }

    /// The certificate authorities clients must chain to.
    pub fn cas(&self) -> &[X509] {
        &self.cas
    }

    /// The handshake fails without a valid certificate (no URI skips the check).
    pub fn rejects_in_handshake(&self) -> bool {
        self.skip.is_empty()
    }

    /// The request may go without a valid certificate: its path, decoded and
    /// as sent (so an encoded slash cannot dodge a pattern), matches a pattern.
    pub fn skips(&self, path: &str, raw_path: &str) -> bool {
        let matches = |p: &str| self.skip.iter().any(|r| r.is_match(p));
        !self.skip.is_empty() && matches(path) && matches(raw_path)
    }

    /// Asks the client for its certificate on `ssl`; `reject` fails the
    /// handshake without a valid one.
    fn apply(&self, ssl: &mut SslRef, reject: bool) -> Result<(), ErrorStack> {
        let mut store = X509StoreBuilder::new()?;
        let mut names = Stack::new()?;
        for ca in &self.cas {
            store.add_cert(ca.clone())?;
            names.push(ca.subject_name().to_owned()?)?;
        }
        let mut param = X509VerifyParam::new()?;
        param.set_depth(self.depth as i32);
        store.set_param(&param)?;
        ssl.set_verify_cert_store(store.build())?;
        ssl.set_client_ca_list(names);
        let mode = if reject {
            SslVerifyMode::PEER | SslVerifyMode::FAIL_IF_NO_PEER_CERT
        } else {
            SslVerifyMode::PEER
        };
        // optional: the result is kept for the request (nginx's `optional`)
        ssl.set_verify_callback(mode, move |ok, _| ok || !reject);
        Ok(())
    }
}

/// Sets the certificate chain and key of `cert` on `ssl`, and asks for the
/// client's certificate when the entry checks it (`stream`: always in the
/// handshake, as APISIX's stream proxy).
pub fn use_cert(ssl: &mut SslRef, cert: &CertKey, stream: bool) -> Result<(), ErrorStack> {
    ssl_use_certificate(ssl, &cert.chain[0])?;
    ssl_use_private_key(ssl, &cert.key)?;
    cert.chain[1..]
        .iter()
        .try_for_each(|c| ssl_add_chain_cert(ssl, c))?;
    if let Some(client) = &cert.client {
        client.apply(ssl, stream || client.rejects_in_handshake())?;
    }
    Ok(())
}

/// What a TLS handshake learned of the client: the server name it asked for
/// and its certificate. Kept with the connection for its requests.
#[derive(Clone)]
pub struct ClientTls(Arc<ClientTlsInner>);

struct ClientTlsInner {
    sni: Option<String>,
    client: Option<Arc<ClientVerify>>,
    verify: String,
    cert: Option<X509>,
    chain: Vec<X509>,
}

impl ClientTls {
    /// `verify`: nginx's `$ssl_client_verify` (SUCCESS, FAILED:reason, NONE).
    pub fn new(
        sni: Option<String>,
        client: Option<Arc<ClientVerify>>,
        verify: String,
        cert: Option<X509>,
        chain: Vec<X509>,
    ) -> ClientTls {
        ClientTls(Arc::new(ClientTlsInner {
            sni,
            client,
            verify,
            cert,
            chain,
        }))
    }

    /// From a finished handshake on `ssl`, whose certificate entry checks
    /// clients by `client`.
    pub(crate) fn of(
        ssl: &SslRef,
        sni: Option<String>,
        client: Option<Arc<ClientVerify>>,
    ) -> ClientTls {
        let cert = ssl.peer_certificate();
        let mut verify = match &cert {
            None => "NONE".to_string(),
            Some(_) => verify_text(ssl.verify_result()),
        };
        // A session resumed from another server name skipped this entry's check
        if client.is_some() && ssl.session_reused() && session_hostname(ssl) != sni {
            verify = "FAILED:session resumed from another server name".into();
        }
        // On the server side the peer chain leaves the leaf out
        let chain = ssl
            .peer_cert_chain()
            .map(|c| c.iter().map(|x| x.to_owned()).collect())
            .unwrap_or_default();
        ClientTls::new(sni, client, verify, cert, chain)
    }

    /// The server name the client asked for.
    pub fn sni(&self) -> Option<&str> {
        self.0.sni.as_deref()
    }

    /// The client check of the certificate entry the handshake used.
    pub fn client(&self) -> Option<&ClientVerify> {
        self.0.client.as_deref()
    }

    /// The certificate passed the entry's check.
    pub fn verified(&self) -> bool {
        self.0.verify == "SUCCESS"
    }

    pub fn verify(&self) -> &str {
        &self.0.verify
    }

    /// The client's certificate, verified or not.
    pub fn cert(&self) -> Option<&X509> {
        self.0.cert.as_ref()
    }

    /// The certificates the client sent after its own (intermediates).
    pub fn chain(&self) -> &[X509] {
        &self.0.chain
    }

    /// nginx's `$ssl_*` variables of the connection.
    pub fn var(&self, name: &str) -> Option<String> {
        if name == "ssl_server_name" {
            return self.0.sni.clone();
        }
        if name == "ssl_client_verify" {
            return Some(self.0.verify.clone());
        }
        cert_var(self.0.cert.as_ref()?, name)
    }
}

/// nginx's `$ssl_client_<x>` of `cert`.
pub fn cert_var(cert: &X509, name: &str) -> Option<String> {
    let pem = || String::from_utf8(cert.to_pem().ok()?).ok();
    Some(match name.strip_prefix("ssl_client_")? {
        "s_dn" => rfc2253(cert.subject_name()),
        "i_dn" => rfc2253(cert.issuer_name()),
        "serial" => cert
            .serial_number()
            .to_bn()
            .ok()?
            .to_hex_str()
            .ok()?
            .to_string(),
        "fingerprint" => hex(&cert.digest(MessageDigest::sha1()).ok()?),
        "raw_cert" => pem()?.trim_end().to_string(),
        "cert" => pem()?.trim_end().replace('\n', "\n\t"),
        // NGX_ESCAPE_URI_COMPONENT: all but unreserved characters
        "escaped_cert" => crate::plugins::auth::openid_connect::escape_uri(&pem()?),
        "v_start" => cert.not_before().to_string(),
        "v_end" => cert.not_after().to_string(),
        "v_remain" => {
            let now = openssl::asn1::Asn1Time::days_from_now(0).ok()?;
            let left = now.diff(cert.not_after()).ok()?;
            left.days.max(0).to_string()
        }
        _ => return None,
    })
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// A name as RFC 2253 writes it (nginx's `$ssl_client_s_dn`): the last
/// attribute first, special characters escaped.
pub fn rfc2253(name: &X509NameRef) -> String {
    let mut parts: Vec<String> = name
        .entries()
        .map(|e| {
            let key = e.object().nid().short_name().unwrap_or("?").to_string();
            let value = e.data().to_string().unwrap_or_default();
            format!("{key}={}", escape_dn(&value))
        })
        .collect();
    parts.reverse();
    parts.join(",")
}

fn escape_dn(v: &str) -> String {
    let mut out = String::with_capacity(v.len());
    let last = v.chars().count().saturating_sub(1);
    for (i, c) in v.chars().enumerate() {
        let edge = (i == 0 && (c == ' ' || c == '#')) || (i == last && c == ' ');
        if edge || matches!(c, ',' | '+' | '"' | '\\' | '<' | '>' | ';') {
            out.push('\\');
        }
        out.push(c);
    }
    out
}

fn verify_text(result: X509VerifyResult) -> String {
    if result == X509VerifyResult::OK {
        "SUCCESS".into()
    } else {
        format!("FAILED:{}", result.error_string())
    }
}

extern "C" {
    // OpenSSL 1.1.1+, not bound by openssl-sys
    fn SSL_SESSION_get0_hostname(s: *const openssl_sys::SSL_SESSION) -> *const std::ffi::c_char;
}

/// The server name a resumed session was first made for.
fn session_hostname(ssl: &SslRef) -> Option<String> {
    let session = ssl.session()?;
    // SAFETY: a live session; OpenSSL returns a string it owns, or null.
    let name = unsafe { SSL_SESSION_get0_hostname(session.as_ptr()) };
    if name.is_null() {
        return None;
    }
    // SAFETY: non-null and NUL-terminated, alive as long as the session.
    let name = unsafe { std::ffi::CStr::from_ptr(name) };
    Some(normalize_sni(&name.to_string_lossy()))
}

/// Certificates by SNI.
#[derive(Default)]
pub struct CertStore {
    exact: HashMap<String, Arc<CertKey>>,
    /// `*.example.com` stored as `example.com`
    wildcard: HashMap<String, Arc<CertKey>>,
    any: Option<Arc<CertKey>>,
}

/// Lowercase, without a trailing dot.
pub fn normalize_sni(sni: &str) -> String {
    sni.trim_end_matches('.').to_ascii_lowercase()
}

impl CertStore {
    /// The certificate for an SNI, as APISIX matches it: exact name first,
    /// then `*.parent` (one label only), then `*`.
    pub fn lookup(&self, sni: &str) -> Option<&Arc<CertKey>> {
        self.exact
            .get(sni)
            .or_else(|| {
                let (_, parent) = sni.split_once('.')?;
                self.wildcard.get(parent)
            })
            .or(self.any.as_ref())
    }

    fn insert(&mut self, sni: &str, cert: &Arc<CertKey>) -> bool {
        let slot = if sni == "*" {
            if self.any.is_some() {
                return false;
            }
            self.any = Some(cert.clone());
            return true;
        } else if let Some(parent) = sni.strip_prefix("*.") {
            self.wildcard.entry(parent.to_string())
        } else {
            self.exact.entry(sni.to_string())
        };
        match slot {
            std::collections::hash_map::Entry::Occupied(_) => false,
            std::collections::hash_map::Entry::Vacant(v) => {
                v.insert(cert.clone());
                true
            }
        }
    }

    pub fn is_empty(&self) -> bool {
        self.exact.is_empty() && self.wildcard.is_empty() && self.any.is_none()
    }

    /// Builds the store from `ssls`; entries that cannot be served are
    /// skipped with a warning.
    pub fn compile(ssls: &[Ssl], warnings: &mut Vec<String>) -> CertStore {
        let mut store = CertStore::default();
        for ssl in ssls {
            if ssl.status == Some(0) || ssl.kind.as_deref().is_some_and(|k| k != "server") {
                continue;
            }
            let cert = match parse(ssl) {
                Ok(c) => Arc::new(c),
                Err(e) => {
                    warnings.push(format!("ssl {}: {e}", ssl.id));
                    continue;
                }
            };
            for sni in ssl.all_snis() {
                let sni = normalize_sni(&sni);
                if !store.insert(&sni, &cert) {
                    warnings.push(format!(
                        "ssl {}: SNI {sni} already has a certificate, keeping the first",
                        ssl.id
                    ));
                }
            }
        }
        store
    }
}

/// Parses and checks one `ssls` entry.
fn parse(ssl: &Ssl) -> Result<CertKey, String> {
    let client = match &ssl.client {
        Some(c) if !c.is_null() => Some(Arc::new(ClientVerify::parse(c)?)),
        _ => None,
    };
    if ssl.all_snis().is_empty() {
        return Err("no SNI".into());
    }
    let (Some(cert), Some(key)) = (&ssl.cert, &ssl.key) else {
        return Err("certificate or key missing".into());
    };
    if !key.trim_start().starts_with("---") {
        return Err("the key is not PEM (encrypted with the APISIX keyring?)".into());
    }
    let chain = X509::stack_from_pem(cert.as_bytes()).map_err(|e| format!("certificate: {e}"))?;
    let leaf = chain.first().ok_or("empty certificate")?;
    let key = PKey::private_key_from_pem(key.as_bytes()).map_err(|e| format!("key: {e}"))?;
    let public = leaf.public_key().map_err(|e| e.to_string())?;
    if !public.public_eq(&key) {
        return Err("the key does not match the certificate".into());
    }
    Ok(CertKey { chain, key, client })
}

/// DNS subject alternative names of a certificate, or its CN without them.
fn names(cert_pem: &str) -> Vec<String> {
    let Ok(cert) = X509::from_pem(cert_pem.as_bytes()) else {
        return Vec::new();
    };
    let sans: Vec<String> = cert
        .subject_alt_names()
        .map(|names| {
            names
                .iter()
                .filter_map(|n| n.dnsname().map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    if !sans.is_empty() {
        return sans;
    }
    cert.subject_name()
        .entries_by_nid(openssl::nid::Nid::COMMONNAME)
        .filter_map(|e| e.data().to_string().ok())
        .collect()
}

/// Reads `<name>.crt` and `<name>.key` pairs from `dir`. The SNIs of each
/// certificate are its DNS subject alternative names (or its CN).
pub fn load_dir(dir: &Path) -> Result<Vec<Ssl>, String> {
    let entries = std::fs::read_dir(dir).map_err(|e| format!("{}: {e}", dir.display()))?;
    let mut crts: Vec<_> = entries
        .filter_map(Result::ok)
        .map(|e| e.path())
        .filter(|p| p.extension().is_some_and(|x| x == "crt"))
        .collect();
    crts.sort();
    let mut out = Vec::new();
    for crt in crts {
        let stem = crt
            .file_stem()
            .map(|s| s.to_string_lossy().into_owned())
            .unwrap_or_default();
        let cert = std::fs::read_to_string(&crt).map_err(|e| format!("{}: {e}", crt.display()))?;
        // A missing key leaves `key` empty: compile() reports it.
        let key = std::fs::read_to_string(crt.with_extension("key")).ok();
        out.push(Ssl {
            id: format!("file:{stem}"),
            snis: names(&cert),
            cert: Some(cert),
            key,
            ..Default::default()
        });
    }
    Ok(out)
}

/// Chooses the certificate during each handshake from the configuration
/// being served, so certificate changes apply without a restart.
pub struct CertResolver {
    pub store: Store,
    /// SNI assumed for clients that send none (APISIX `fallback_sni`).
    pub fallback_sni: Option<String>,
}

/// Name of the key exchange group negotiated on `ssl` (OpenSSL 3.2+).
pub fn negotiated_group(ssl: &SslRef) -> Option<String> {
    // SAFETY: `ssl` is a live SSL object; OpenSSL returns a static string or null.
    let name = unsafe { openssl_sys::SSL_get0_group_name(ssl.as_ptr()) };
    if name.is_null() {
        return None;
    }
    // SAFETY: non-null, NUL-terminated, owned by OpenSSL for the process lifetime.
    let name = unsafe { std::ffi::CStr::from_ptr(name) };
    Some(name.to_string_lossy().into_owned())
}

#[async_trait]
impl TlsAccept for CertResolver {
    async fn certificate_callback(&self, ssl: &mut SslRef) {
        let sni = ssl
            .servername(NameType::HOST_NAME)
            .map(normalize_sni)
            .or_else(|| self.fallback_sni.clone());
        let Some(sni) = sni else {
            metrics()
                .tls_sni_misses
                .with_label_values(&["no_sni"])
                .inc();
            return;
        };
        let cfg = self.store.load();
        let Some(cert) = cfg.tls.lookup(&sni) else {
            // No certificate: OpenSSL aborts the handshake.
            metrics()
                .tls_sni_misses
                .with_label_values(&["unknown_sni"])
                .inc();
            return;
        };
        if let Err(e) = use_cert(ssl, cert, false) {
            log::error!("TLS certificate for {sni}: {e}");
        }
    }

    async fn handshake_complete_callback(
        &self,
        ssl: &SslRef,
    ) -> Option<Arc<dyn Any + Send + Sync>> {
        let group = negotiated_group(ssl).unwrap_or_default();
        metrics()
            .tls_handshakes
            .with_label_values(&[ssl.version_str(), &group])
            .inc();
        let sni = ssl.servername(NameType::HOST_NAME).map(normalize_sni);
        let chosen = sni.clone().or_else(|| self.fallback_sni.clone());
        let client = chosen.and_then(|n| self.store.load().tls.lookup(&n)?.client.clone());
        Some(Arc::new(ClientTls::of(ssl, sni, client)))
    }
}

/// Self-signed certificates for tests.
#[doc(hidden)]
pub mod testcert {
    use openssl::asn1::Asn1Time;
    use openssl::bn::BigNum;
    use openssl::ec::{EcGroup, EcKey};
    use openssl::hash::MessageDigest;
    use openssl::nid::Nid;
    use openssl::pkey::PKey;
    use openssl::x509::extension::SubjectAlternativeName;
    use openssl::x509::{X509NameBuilder, X509};

    /// A P-256 certificate for `names` (first one is the CN): (cert PEM, key PEM).
    pub fn self_signed(names: &[&str]) -> (String, String) {
        let group = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1).unwrap();
        let key = PKey::from_ec_key(EcKey::generate(&group).unwrap()).unwrap();
        let mut name = X509NameBuilder::new().unwrap();
        name.append_entry_by_text("CN", names[0]).unwrap();
        let name = name.build();
        let mut b = X509::builder().unwrap();
        b.set_version(2).unwrap();
        b.set_serial_number(&BigNum::from_u32(1).unwrap().to_asn1_integer().unwrap())
            .unwrap();
        b.set_subject_name(&name).unwrap();
        b.set_issuer_name(&name).unwrap();
        b.set_pubkey(&key).unwrap();
        b.set_not_before(&Asn1Time::days_from_now(0).unwrap())
            .unwrap();
        b.set_not_after(&Asn1Time::days_from_now(30).unwrap())
            .unwrap();
        let mut san = SubjectAlternativeName::new();
        for n in names {
            san.dns(n);
        }
        let san = san.build(&b.x509v3_context(None, None)).unwrap();
        b.append_extension(san).unwrap();
        b.sign(&key, MessageDigest::sha256()).unwrap();
        let cert = String::from_utf8(b.build().to_pem().unwrap()).unwrap();
        let key = String::from_utf8(key.private_key_to_pem_pkcs8().unwrap()).unwrap();
        (cert, key)
    }

    /// A certificate authority named `cn`: (cert PEM, key PEM).
    pub fn ca(cn: &str) -> (String, String) {
        issue(cn, None, true, 3650, 1)
    }

    /// A client certificate for `cn` issued by `ca` (cert PEM, key PEM), valid
    /// for `days` (negative: expired that many days ago), with `serial`.
    pub fn client(cn: &str, ca: &(String, String), days: i64, serial: u32) -> (String, String) {
        issue(cn, Some(ca), false, days, serial)
    }

    /// A server certificate for `names` (the first is the CN) issued by `ca`.
    pub fn server(names: &[&str], ca: &(String, String)) -> (String, String) {
        let san = names
            .iter()
            .map(|n| format!("DNS:{n}"))
            .collect::<Vec<_>>()
            .join(",");
        issue_with(
            names[0],
            Some(ca),
            false,
            30,
            3,
            &[(Nid::SUBJECT_ALT_NAME, san)],
        )
    }

    /// A server certificate named `cn` issued by `ca`, with the subject
    /// alternative names `san` as OpenSSL writes them
    /// (`DNS:localhost,IP:127.0.0.1`).
    pub fn server_with_san(cn: &str, san: &str, ca: &(String, String)) -> (String, String) {
        issue_with(
            cn,
            Some(ca),
            false,
            30,
            3,
            &[(Nid::SUBJECT_ALT_NAME, san.to_string())],
        )
    }

    /// An intermediate authority named `cn` issued by `ca`.
    pub fn intermediate(cn: &str, ca: &(String, String)) -> (String, String) {
        issue(cn, Some(ca), true, 3650, 2)
    }

    /// A client certificate naming where its revocation is published: a CRL
    /// distribution point and an OCSP responder.
    pub fn client_published(
        cn: &str,
        ca: &(String, String),
        serial: u32,
        crl: Option<&str>,
        ocsp: Option<&str>,
    ) -> (String, String) {
        let mut ext = Vec::new();
        if let Some(u) = crl {
            ext.push((Nid::CRL_DISTRIBUTION_POINTS, format!("URI:{u}")));
        }
        if let Some(u) = ocsp {
            ext.push((Nid::INFO_ACCESS, format!("OCSP;URI:{u}")));
        }
        issue_with(cn, Some(ca), false, 30, serial, &ext)
    }

    fn time(days: i64) -> Asn1Time {
        let t = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_secs() as i64
            + days * 86400;
        Asn1Time::from_unix(t).unwrap()
    }

    /// A CRL of `ca` (DER) revoking `serials`, next updated in `next_days`
    /// (negative: overdue), signed by `signer` (the CA's key by default).
    pub fn crl(
        ca: &(String, String),
        serials: &[u32],
        next_days: i64,
        signer: Option<&(String, String)>,
    ) -> Vec<u8> {
        use foreign_types::{ForeignType, ForeignTypeRef};
        use openssl::x509::X509Crl;
        let cert = X509::from_pem(ca.0.as_bytes()).unwrap();
        let key = PKey::private_key_from_pem(signer.unwrap_or(ca).1.as_bytes()).unwrap();
        // SAFETY: each object is created here, handed to the CRL that owns
        // it (add0) or copied (set1), and the CRL is owned by X509Crl.
        unsafe {
            let crl = openssl_sys::X509_CRL_new();
            assert!(!crl.is_null());
            openssl_sys::X509_CRL_set_version(crl, 1);
            openssl_sys::X509_CRL_set_issuer_name(crl, cert.subject_name().as_ptr());
            openssl_sys::X509_CRL_set1_lastUpdate(crl, time(-1).as_ptr());
            openssl_sys::X509_CRL_set1_nextUpdate(crl, time(next_days).as_ptr());
            for s in serials {
                let r = openssl_sys::X509_REVOKED_new();
                let n = BigNum::from_u32(*s).unwrap().to_asn1_integer().unwrap();
                openssl_sys::X509_REVOKED_set_serialNumber(r, n.as_ptr());
                openssl_sys::X509_REVOKED_set_revocationDate(r, time(-1).as_ptr());
                openssl_sys::X509_CRL_add0_revoked(crl, r);
            }
            openssl_sys::X509_CRL_sort(crl);
            assert!(openssl_sys::X509_CRL_sign(crl, key.as_ptr(), openssl_sys::EVP_sha256()) > 0);
            X509Crl::from_ptr(crl).to_der().unwrap()
        }
    }

    extern "C" {
        fn OCSP_basic_add1_status(
            rsp: *mut openssl_sys::OCSP_BASICRESP,
            cid: *mut openssl_sys::OCSP_CERTID,
            status: std::ffi::c_int,
            reason: std::ffi::c_int,
            revtime: *mut openssl_sys::ASN1_TIME,
            thisupd: *mut openssl_sys::ASN1_TIME,
            nextupd: *mut openssl_sys::ASN1_TIME,
        ) -> *mut std::ffi::c_void;
        fn OCSP_basic_sign(
            brsp: *mut openssl_sys::OCSP_BASICRESP,
            signer: *mut openssl_sys::X509,
            key: *mut openssl_sys::EVP_PKEY,
            dgst: *const openssl_sys::EVP_MD,
            certs: *mut openssl_sys::stack_st_X509,
            flags: std::ffi::c_ulong,
        ) -> std::ffi::c_int;
    }

    /// An OCSP answer (DER) of `ca` for `cert`: 0 good, 1 revoked, 2
    /// unknown; next updated in `next_days`; signed by `signer` (the CA by
    /// default).
    pub fn ocsp(
        ca: &(String, String),
        cert: &str,
        status: i32,
        next_days: i64,
        signer: Option<&(String, String)>,
    ) -> Vec<u8> {
        use foreign_types::ForeignType;
        use openssl::ocsp::{OcspBasicResponse, OcspCertId, OcspResponse, OcspResponseStatus};
        let issuer = X509::from_pem(ca.0.as_bytes()).unwrap();
        let cert = X509::from_pem(cert.as_bytes()).unwrap();
        let signer = signer.unwrap_or(ca);
        let sign_cert = X509::from_pem(signer.0.as_bytes()).unwrap();
        let key = PKey::private_key_from_pem(signer.1.as_bytes()).unwrap();
        let id = OcspCertId::from_cert(MessageDigest::sha1(), &cert, &issuer).unwrap();
        // SAFETY: the basic response is owned by OcspBasicResponse; the id
        // and times are copied by add1_status; signing borrows cert and key.
        unsafe {
            let basic = OcspBasicResponse::from_ptr(openssl_sys::OCSP_BASICRESP_new());
            let revoked = time(-1);
            OCSP_basic_add1_status(
                basic.as_ptr(),
                id.as_ptr(),
                status,
                if status == 1 { 0 } else { -1 },
                if status == 1 {
                    revoked.as_ptr()
                } else {
                    std::ptr::null_mut()
                },
                time(0).as_ptr(),
                time(next_days).as_ptr(),
            );
            assert!(
                OCSP_basic_sign(
                    basic.as_ptr(),
                    sign_cert.as_ptr(),
                    key.as_ptr(),
                    openssl_sys::EVP_sha256(),
                    std::ptr::null_mut(),
                    0,
                ) > 0
            );
            OcspResponse::create(OcspResponseStatus::SUCCESSFUL, Some(&basic))
                .unwrap()
                .to_der()
                .unwrap()
        }
    }

    fn issue(
        cn: &str,
        issuer: Option<&(String, String)>,
        is_ca: bool,
        days: i64,
        serial: u32,
    ) -> (String, String) {
        issue_with(cn, issuer, is_ca, days, serial, &[])
    }

    #[allow(deprecated)]
    fn issue_with(
        cn: &str,
        issuer: Option<&(String, String)>,
        is_ca: bool,
        days: i64,
        serial: u32,
        extensions: &[(Nid, String)],
    ) -> (String, String) {
        use openssl::x509::extension::{BasicConstraints, KeyUsage};
        let group = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1).unwrap();
        let key = PKey::from_ec_key(EcKey::generate(&group).unwrap()).unwrap();
        let mut name = X509NameBuilder::new().unwrap();
        name.append_entry_by_text("C", "BR").unwrap();
        name.append_entry_by_text("O", "FuseOne Test").unwrap();
        name.append_entry_by_text("CN", cn).unwrap();
        let name = name.build();
        let (issuer_cert, issuer_key) = match issuer {
            Some((c, k)) => (
                Some(X509::from_pem(c.as_bytes()).unwrap()),
                PKey::private_key_from_pem(k.as_bytes()).unwrap(),
            ),
            None => (None, key.clone()),
        };
        let mut b = X509::builder().unwrap();
        b.set_version(2).unwrap();
        b.set_serial_number(&BigNum::from_u32(serial).unwrap().to_asn1_integer().unwrap())
            .unwrap();
        b.set_subject_name(&name).unwrap();
        b.set_issuer_name(issuer_cert.as_ref().map_or(&*name, |c| c.subject_name()))
            .unwrap();
        b.set_pubkey(&key).unwrap();
        let (start, end) = if days < 0 {
            (days * 2, days)
        } else {
            (-1, days)
        };
        b.set_not_before(&time(start)).unwrap();
        b.set_not_after(&time(end)).unwrap();
        if is_ca {
            b.append_extension(BasicConstraints::new().critical().ca().build().unwrap())
                .unwrap();
            b.append_extension(KeyUsage::new().key_cert_sign().crl_sign().build().unwrap())
                .unwrap();
        }
        for (nid, value) in extensions {
            let ext = openssl::x509::X509Extension::new_nid(None, None, *nid, value).unwrap();
            b.append_extension(ext).unwrap();
        }
        b.sign(&issuer_key, MessageDigest::sha256()).unwrap();
        let cert = String::from_utf8(b.build().to_pem().unwrap()).unwrap();
        let key = String::from_utf8(key.private_key_to_pem_pkcs8().unwrap()).unwrap();
        (cert, key)
    }
}

#[cfg(test)]
mod tests {
    use super::testcert::self_signed;
    use super::*;

    fn ssl(id: &str, names: &[&str], snis: &[&str]) -> Ssl {
        let (cert, key) = self_signed(names);
        Ssl {
            id: id.into(),
            cert: Some(cert),
            key: Some(key),
            snis: snis.iter().map(|s| s.to_string()).collect(),
            ..Default::default()
        }
    }

    fn cn(c: &CertKey) -> String {
        let leaf = &c.chain[0];
        let e = leaf.subject_name().entries().next().unwrap();
        e.data().to_string().unwrap()
    }

    fn served(store: &CertStore, sni: &str) -> Option<String> {
        store.lookup(sni).map(|c| cn(c))
    }

    #[test]
    fn matches_like_apisix() {
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                ssl("1", &["api.example.com"], &["api.example.com"]),
                ssl("2", &["*.example.com"], &["*.example.com"]),
                ssl("3", &["fallback"], &["*"]),
            ],
            &mut w,
        );
        assert!(w.is_empty(), "{w:?}");
        assert_eq!(
            served(&store, "api.example.com").as_deref(),
            Some("api.example.com")
        );
        assert_eq!(
            served(&store, "web.example.com").as_deref(),
            Some("*.example.com")
        );
        // one label only, and the bare domain is not covered by the wildcard
        assert_eq!(
            served(&store, "a.b.example.com").as_deref(),
            Some("fallback")
        );
        assert_eq!(served(&store, "example.com").as_deref(), Some("fallback"));
        assert_eq!(served(&store, "other.org").as_deref(), Some("fallback"));
    }

    #[test]
    fn unknown_sni_without_catch_all() {
        let store = CertStore::compile(&[ssl("1", &["a.test"], &["a.test"])], &mut Vec::new());
        assert!(store.lookup("b.test").is_none());
        assert_eq!(normalize_sni("A.Test."), "a.test");
    }

    #[test]
    fn skips_what_cannot_be_served_safely() {
        let (_, other_key) = self_signed(&["x"]);
        let mut mismatched = ssl("mismatch", &["m.test"], &["m.test"]);
        mismatched.key = Some(other_key);
        let mut disabled = ssl("off", &["d.test"], &["d.test"]);
        disabled.status = Some(0);
        let mut client = ssl("client", &["c.test"], &["c.test"]);
        client.kind = Some("client".into());
        let mut mtls = ssl("mtls", &["t.test"], &["t.test"]);
        mtls.client = Some(serde_json::json!({"ca": "-----BEGIN CERTIFICATE-----"}));
        let mut encrypted = ssl("enc", &["e.test"], &["e.test"]);
        encrypted.key = Some("c29tZSBjaXBoZXJ0ZXh0".into());
        let no_sni = ssl("nosni", &["n.test"], &[]);

        let mut w = Vec::new();
        let store = CertStore::compile(
            &[mismatched, disabled, client, mtls, encrypted, no_sni],
            &mut w,
        );
        assert!(store.is_empty());
        let all = w.join("\n");
        for id in ["mismatch", "mtls", "enc", "nosni"] {
            assert!(
                all.contains(&format!("ssl {id}")),
                "warning for {id}: {all}"
            );
        }
        assert!(
            all.contains("ssl mtls: client: ca is not a PEM certificate"),
            "{all}"
        );
    }

    fn mtls_ssl(id: &str, sni: &str, client: serde_json::Value) -> Ssl {
        let mut s = ssl(id, &[sni], &[sni]);
        s.client = Some(client);
        s
    }

    #[test]
    fn mtls_entries_are_served_with_their_client_check() {
        let (ca, _) = super::testcert::ca("Test CA");
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                mtls_ssl("strict", "a.test", serde_json::json!({"ca": ca})),
                mtls_ssl(
                    "skips",
                    "b.test",
                    serde_json::json!({"ca": ca, "depth": 2, "skip_mtls_uri_regex": ["^/public/"]}),
                ),
                ssl("plain", &["c.test"], &["c.test"]),
            ],
            &mut w,
        );
        assert!(w.is_empty(), "{w:?}");
        let strict = store.lookup("a.test").unwrap().client.clone().unwrap();
        assert_eq!(strict.depth, 1, "APISIX's default depth");
        assert!(strict.rejects_in_handshake());
        assert!(!strict.skips("/public/x", "/public/x"));
        let skips = store.lookup("b.test").unwrap().client.clone().unwrap();
        assert_eq!(skips.depth, 2);
        assert!(!skips.rejects_in_handshake());
        assert!(skips.skips("/public/x", "/public/x"));
        assert!(!skips.skips("/private", "/private"));
        // an encoded slash does not dodge the pattern: both forms must match
        assert!(!skips.skips("/public/x", "/public%2Fx"));
        assert!(store.lookup("c.test").unwrap().client.is_none());
    }

    #[test]
    fn bad_client_checks_are_not_served() {
        let (ca, _) = super::testcert::ca("Test CA");
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                mtls_ssl("noca", "a.test", serde_json::json!({"depth": 1})),
                mtls_ssl(
                    "depth",
                    "b.test",
                    serde_json::json!({"ca": ca, "depth": -1}),
                ),
                mtls_ssl(
                    "regex",
                    "c.test",
                    serde_json::json!({"ca": ca, "skip_mtls_uri_regex": ["("]}),
                ),
                mtls_ssl(
                    "empty",
                    "d.test",
                    serde_json::json!({"ca": ca, "skip_mtls_uri_regex": []}),
                ),
            ],
            &mut w,
        );
        assert!(store.is_empty());
        let all = w.join("\n");
        for (id, msg) in [
            ("noca", "ca missing"),
            ("depth", "depth must be an integer"),
            ("regex", "skip_mtls_uri_regex \"(\""),
            ("empty", "non-empty array"),
        ] {
            assert!(
                all.contains(&format!("ssl {id}: client: ")) && all.contains(msg),
                "{id}: {all}"
            );
        }
    }

    #[test]
    fn client_certificate_variables_as_nginx_writes_them() {
        let ca = super::testcert::ca("Test CA");
        let (pem, _) = super::testcert::client("alice", &ca, 30, 0x1f2);
        let cert = X509::from_pem(pem.as_bytes()).unwrap();
        let t = ClientTls::new(
            Some("api.test".into()),
            None,
            "SUCCESS".into(),
            Some(cert.clone()),
            vec![],
        );
        let v = |n: &str| t.var(n).unwrap();
        assert_eq!(v("ssl_server_name"), "api.test");
        assert_eq!(v("ssl_client_verify"), "SUCCESS");
        assert_eq!(v("ssl_client_s_dn"), "CN=alice,O=FuseOne Test,C=BR");
        assert_eq!(v("ssl_client_i_dn"), "CN=Test CA,O=FuseOne Test,C=BR");
        assert_eq!(v("ssl_client_serial"), "01F2");
        let sha1 = cert.digest(MessageDigest::sha1()).unwrap();
        assert_eq!(v("ssl_client_fingerprint"), hex(&sha1));
        assert_eq!(v("ssl_client_fingerprint").len(), 40);
        assert!(v("ssl_client_raw_cert").starts_with("-----BEGIN CERTIFICATE-----\nMII"));
        assert!(v("ssl_client_raw_cert").ends_with("-----END CERTIFICATE-----"));
        assert!(v("ssl_client_cert").contains("\n\t"));
        let escaped = v("ssl_client_escaped_cert");
        assert!(
            escaped.starts_with("-----BEGIN%20CERTIFICATE-----%0A"),
            "{escaped}"
        );
        assert!(!escaped.contains(['/', '+', '=']), "{escaped}");
        assert!(v("ssl_client_v_end").ends_with(" GMT"));
        let remain: i32 = v("ssl_client_v_remain").parse().unwrap();
        assert!((29..=30).contains(&remain), "{remain}");
        assert_eq!(t.var("ssl_client_unknown"), None);

        let (old, _) = super::testcert::client("bob", &ca, -3, 2);
        let old = X509::from_pem(old.as_bytes()).unwrap();
        let none = ClientTls::new(None, None, "NONE".into(), None, vec![]);
        assert_eq!(none.var("ssl_client_verify").as_deref(), Some("NONE"));
        assert_eq!(none.var("ssl_client_s_dn"), None);
        assert_eq!(none.var("ssl_server_name"), None);
        assert_eq!(cert_var(&old, "ssl_client_v_remain").as_deref(), Some("0"));
    }

    #[test]
    fn distinguished_names_are_escaped() {
        let mut n = openssl::x509::X509NameBuilder::new().unwrap();
        n.append_entry_by_text("O", "Acme, Inc.").unwrap();
        n.append_entry_by_text("CN", " #lead+trail ").unwrap();
        let n = n.build();
        assert_eq!(rfc2253(&n), "CN=\\ #lead\\+trail\\ ,O=Acme\\, Inc.");
    }

    #[test]
    fn first_certificate_wins_for_a_duplicate_sni() {
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                ssl("1", &["first"], &["dup.test"]),
                ssl("2", &["second"], &["dup.test", "only2.test"]),
            ],
            &mut w,
        );
        assert_eq!(served(&store, "dup.test").as_deref(), Some("first"));
        assert_eq!(served(&store, "only2.test").as_deref(), Some("second"));
        assert!(w.iter().any(|m| m.contains("dup.test")));
    }

    #[test]
    fn loads_pairs_from_a_directory() {
        let dir = tempfile::tempdir().unwrap();
        let (cert, key) = self_signed(&["shop.test", "www.shop.test"]);
        std::fs::write(dir.path().join("shop.crt"), cert).unwrap();
        std::fs::write(dir.path().join("shop.key"), key).unwrap();
        let (orphan, _) = self_signed(&["orphan.test"]);
        std::fs::write(dir.path().join("orphan.crt"), orphan).unwrap();
        std::fs::write(dir.path().join("README"), "ignored").unwrap();

        let ssls = load_dir(dir.path()).unwrap();
        assert_eq!(ssls.len(), 2);
        let shop = ssls.iter().find(|s| s.id == "file:shop").unwrap();
        assert_eq!(shop.snis, vec!["shop.test", "www.shop.test"]);

        let mut w = Vec::new();
        let store = CertStore::compile(&ssls, &mut w);
        assert!(store.lookup("www.shop.test").is_some());
        assert!(store.lookup("orphan.test").is_none());
        assert!(w.iter().any(|m| m.contains("file:orphan")), "{w:?}");
    }

    #[test]
    fn missing_directory_is_an_error() {
        assert!(load_dir(Path::new("/nonexistent/certs")).is_err());
    }
}
