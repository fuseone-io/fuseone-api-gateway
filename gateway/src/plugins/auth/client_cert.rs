// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! client-cert (FuseOne's own, fuseone-gw only), after FuseOne's Gravitee
//! certificate policies (authority, revocation, thumbprint): checks the
//! client's certificate per route. The certificate comes from the TLS
//! handshake (the `ssls` entry's `client` asked for it), from a header a
//! proxy in front sets (Cloudflare, a load balancer ending TLS) or from a
//! JSON field of the body. It must chain to `ca`, be valid, have an allowed
//! subject, not be revoked (CRL or OCSP, answers cached), and match the
//! certificate an access token was bound to (RFC 8705 `cnf.x5t#S256`).

use super::super::{Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo};
use crate::ipmatch::IpMatcher;
use crate::metrics::metrics;
use base64::Engine as _;
use foreign_types::ForeignTypeRef;
use openssl::asn1::Asn1Time;
use openssl::hash::MessageDigest;
use openssl::nid::Nid;
use openssl::ocsp::OcspResponseStatus;
use openssl::ocsp::{OcspCertId, OcspCertStatus, OcspFlag, OcspRequest, OcspResponse};
use openssl::stack::Stack;
use openssl::x509::store::{X509Store, X509StoreBuilder};
use openssl::x509::verify::X509VerifyFlags;
use openssl::x509::{CrlStatus, X509Crl, X509StoreContext, X509VerifyResult, X509};
use serde_json::{json, Value};
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

const NAME: &str = "client-cert";

/// Where the certificate comes from.
enum Source {
    /// The TLS handshake of the connection.
    Tls,
    /// A header (URL-encoded PEM, PEM, or base64 DER as Cloudflare sends
    /// it), trusted only from `trusted` peers when set.
    Header {
        name: String,
        trusted: Option<IpMatcher>,
    },
    /// A string field of the JSON body.
    Body { field: String },
}

/// What the certificate's CN is compared with.
enum CnMatch {
    Var(String),
    BodyField(String),
}

pub struct ClientCert {
    source: Source,
    required: bool,
    /// Empty with the `tls` source: the handshake's check is relied on.
    store: Option<X509Store>,
    cas: Vec<X509>,
    check_validity: bool,
    allowed_cn: Vec<String>,
    blocked_cn: Vec<String>,
    cn_first_label: bool,
    cn_match: Option<CnMatch>,
    revocation: Option<Revocation>,
    binding: Option<String>,
    status: u16,
    message: String,
    max_body: usize,
}

/// Why a certificate was refused (the metric's outcome).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Refusal {
    Missing,
    Invalid,
    UntrustedSource,
    Untrusted,
    Expired,
    Blocked,
    Mismatch,
    Revoked,
    RevocationUnavailable,
    Unbound,
}

impl Refusal {
    pub fn outcome(self) -> &'static str {
        match self {
            Refusal::Missing => "missing",
            Refusal::Invalid => "invalid",
            Refusal::UntrustedSource => "untrusted_source",
            Refusal::Untrusted => "untrusted",
            Refusal::Expired => "expired",
            Refusal::Blocked => "blocked",
            Refusal::Mismatch => "mismatch",
            Refusal::Revoked => "revoked",
            Refusal::RevocationUnavailable => "revocation_unavailable",
            Refusal::Unbound => "unbound",
        }
    }
}

fn strings(v: &Value, key: &str) -> Result<Vec<String>, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(Vec::new()),
        Some(Value::Array(a)) => a
            .iter()
            .map(|x| {
                x.as_str()
                    .map(str::to_string)
                    .ok_or_else(|| format!("{NAME}: {key} holds strings"))
            })
            .collect(),
        _ => Err(format!("{NAME}: {key} must be an array of strings")),
    }
}

fn int(v: &Value, key: &str, default: u64, min: u64, max: u64) -> Result<u64, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(default),
        Some(x) => x
            .as_u64()
            .filter(|n| (min..=max).contains(n))
            .ok_or_else(|| format!("{NAME}: {key} must be an integer in {min}..={max}")),
    }
}

fn flag(v: &Value, key: &str, default: bool) -> Result<bool, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(default),
        Some(Value::Bool(b)) => Ok(*b),
        _ => Err(format!("{NAME}: {key} must be a boolean")),
    }
}

fn text<'a>(v: &'a Value, key: &str) -> Result<Option<&'a str>, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(s)) if !s.is_empty() => Ok(Some(s)),
        _ => Err(format!("{NAME}: {key} must be a non-empty string")),
    }
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    json!({
        "type": "object",
        "properties": {
            "source": {"type": "string", "enum": ["tls", "header", "body"], "default": "tls"},
            "header": {"type": "string", "minLength": 1, "default": "ssl-client-cert"},
            "trusted_addresses": {"type": "array", "items": {"type": "string"}},
            "body_field": {"type": "string", "minLength": 1, "default": "certificate"},
            "ca": {"type": "string", "minLength": 1},
            "check_validity": {"type": "boolean", "default": true},
            "required": {"type": "boolean", "default": true},
            "allowed_cn": {"type": "array", "items": {"type": "string"}},
            "blocked_cn": {"type": "array", "items": {"type": "string"}},
            "cn_first_label": {"type": "boolean", "default": false},
            "cn_match": {
                "type": "object",
                "properties": {
                    "var": {"type": "string", "minLength": 1},
                    "body_field": {"type": "string", "minLength": 1}
                }
            },
            "revocation": {
                "type": "object",
                "properties": {
                    "mode": {"type": "string", "enum": ["crl", "ocsp"], "default": "crl"},
                    "endpoints": {"type": "array", "items": {"type": "string"}},
                    "use_certificate_endpoints": {"type": "boolean", "default": true},
                    "connect_timeout_ms": {"type": "integer", "minimum": 1, "maximum": 60000, "default": 2000},
                    "timeout_ms": {"type": "integer", "minimum": 1, "maximum": 60000, "default": 5000},
                    "tls_verify": {"type": "boolean", "default": true},
                    "on_unavailable": {"type": "string", "enum": ["fail", "pass"], "default": "fail"},
                    "allowed_hosts": {"type": "array", "items": {"type": "string"}},
                    "max_bytes": {"type": "integer", "minimum": 1, "maximum": 67108864, "default": 16777216},
                    "cache_ttl": {"type": "integer", "minimum": 0, "maximum": 604800, "default": 3600}
                }
            },
            "token_binding": {
                "type": "object",
                "properties": {
                    "header": {"type": "string", "minLength": 1, "default": "authorization"}
                }
            },
            "rejected_code": {"type": "integer", "minimum": 200, "maximum": 599, "default": 401},
            "rejected_msg": {"type": "string", "minLength": 1, "default": "Client certificate refused"},
            "max_body_size": {"type": "integer", "minimum": 1, "maximum": 10485760, "default": 65536}
        }
    })
}

impl ClientCert {
    pub fn from_conf(conf: &Value) -> Result<ClientCert, String> {
        let source = match text(conf, "source")?.unwrap_or("tls") {
            "tls" => Source::Tls,
            "header" => {
                let trusted = strings(conf, "trusted_addresses")?;
                Source::Header {
                    name: text(conf, "header")?
                        .unwrap_or("ssl-client-cert")
                        .to_ascii_lowercase(),
                    trusted: if trusted.is_empty() {
                        None
                    } else {
                        Some(IpMatcher::new(&trusted).map_err(|e| format!("{NAME}: {e}"))?)
                    },
                }
            }
            "body" => Source::Body {
                field: text(conf, "body_field")?
                    .unwrap_or("certificate")
                    .to_string(),
            },
            other => return Err(format!("{NAME}: source {other:?}: tls, header or body")),
        };
        let cas = match text(conf, "ca")? {
            Some(pem) => X509::stack_from_pem(pem.as_bytes())
                .ok()
                .filter(|c| !c.is_empty())
                .ok_or(format!("{NAME}: ca is not a PEM certificate bundle"))?,
            None => Vec::new(),
        };
        if cas.is_empty() && !matches!(source, Source::Tls) {
            return Err(format!(
                "{NAME}: ca is required with the header and body sources"
            ));
        }
        let check_validity = flag(conf, "check_validity", true)?;
        let store = if cas.is_empty() {
            None
        } else {
            Some(build_store(&cas, check_validity).map_err(|e| format!("{NAME}: ca: {e}"))?)
        };
        let cn_match = match conf.get("cn_match") {
            None | Some(Value::Null) => None,
            Some(m) => match (text(m, "var")?, text(m, "body_field")?) {
                (Some(v), None) => Some(CnMatch::Var(v.trim_start_matches('$').to_string())),
                (None, Some(f)) => Some(CnMatch::BodyField(f.to_string())),
                _ => return Err(format!("{NAME}: cn_match takes one of var or body_field")),
            },
        };
        let revocation = match conf.get("revocation") {
            None | Some(Value::Null) => None,
            Some(r) => Some(Revocation::from_conf(r)?),
        };
        let binding = match conf.get("token_binding") {
            None | Some(Value::Null) => None,
            Some(b) => Some(
                text(b, "header")?
                    .unwrap_or("authorization")
                    .to_ascii_lowercase(),
            ),
        };
        let status = int(conf, "rejected_code", 401, 200, 599)? as u16;
        let message = text(conf, "rejected_msg")?
            .unwrap_or("Client certificate refused")
            .to_string();
        Ok(ClientCert {
            source,
            required: flag(conf, "required", true)?,
            store,
            cas,
            check_validity,
            allowed_cn: strings(conf, "allowed_cn")?,
            blocked_cn: strings(conf, "blocked_cn")?,
            cn_first_label: flag(conf, "cn_first_label", false)?,
            cn_match,
            revocation,
            binding,
            status,
            message,
            max_body: int(conf, "max_body_size", 65536, 1, 10 << 20)? as usize,
        })
    }

    fn reads_body(&self) -> bool {
        matches!(self.source, Source::Body { .. })
            || matches!(self.cn_match, Some(CnMatch::BodyField(_)))
    }

    /// The certificate and the chain sent after it; `Ok(None)` when there is
    /// none.
    fn certificate(
        &self,
        req: &RequestInfo,
        ctx: &PluginCtx,
    ) -> Result<Option<(X509, Vec<X509>)>, Refusal> {
        match &self.source {
            Source::Tls => Ok(ctx
                .tls
                .as_ref()
                .and_then(|t| Some((t.cert()?.clone(), t.chain().to_vec())))),
            Source::Header { name, trusted } => {
                let Some(raw) = req.header(name) else {
                    return Ok(None);
                };
                // the peer itself, not an address a header claims
                let peer = ctx.peer_ip.as_deref().unwrap_or(req.client_ip);
                if trusted.as_ref().is_some_and(|t| !t.matches(peer)) {
                    return Err(Refusal::UntrustedSource);
                }
                decode(raw).map(Some).ok_or(Refusal::Invalid)
            }
            Source::Body { field } => match body_field(ctx, field) {
                None => Ok(None),
                Some(raw) => decode(&raw).map(Some).ok_or(Refusal::Invalid),
            },
        }
    }

    /// The certificate chains to the CAs: the certificate that issued it
    /// (itself when it is one of the CAs), when known.
    fn chain_to_ca(
        &self,
        cert: &X509,
        chain: &[X509],
        ctx: &PluginCtx,
    ) -> Result<Option<X509>, Refusal> {
        let Some(store) = &self.store else {
            // without a ca of its own, the handshake's check decides
            if !ctx.tls.as_ref().is_some_and(|t| t.verified()) {
                return Err(Refusal::Untrusted);
            }
            if self.check_validity && !valid_now(cert) {
                return Err(Refusal::Expired);
            }
            // checked in the handshake: its CAs and the chain sent
            let cas = ctx.tls.as_ref().and_then(|t| t.client()).map(|c| c.cas());
            return Ok(issuer_of(cert, chain.iter().chain(cas.unwrap_or_default())));
        };
        let verified = verify(store, cert, chain).map_err(|_| Refusal::Untrusted)?;
        match verified {
            Ok(issued_by) => Ok(Some(issued_by)),
            Err(code) => Err(match code {
                // X509_V_ERR_CERT_NOT_YET_VALID, X509_V_ERR_CERT_HAS_EXPIRED
                9 | 10 => Refusal::Expired,
                _ => Refusal::Untrusted,
            }),
        }
    }

    fn check_subject(&self, cn: &str, req: &RequestInfo, ctx: &PluginCtx) -> Result<(), Refusal> {
        let name = if self.cn_first_label {
            cn.split('.').next().unwrap_or(cn)
        } else {
            cn
        };
        if self.blocked_cn.iter().any(|b| b == name)
            || (!self.allowed_cn.is_empty() && !self.allowed_cn.iter().any(|a| a == name))
        {
            return Err(Refusal::Blocked);
        }
        let expected = match &self.cn_match {
            None => return Ok(()),
            Some(CnMatch::Var(v)) => crate::vars::get(v, req, ctx).map(|v| v.into_owned()),
            Some(CnMatch::BodyField(f)) => body_field(ctx, f),
        };
        match expected {
            Some(e) if e == name => Ok(()),
            _ => Err(Refusal::Mismatch),
        }
    }

    async fn check(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Result<Option<Checked>, (Refusal, Option<String>)> {
        let Some((cert, chain)) = self.certificate(req, ctx).map_err(|r| (r, None))? else {
            return if self.required {
                Err((Refusal::Missing, None))
            } else {
                Ok(None)
            };
        };
        let cn = common_name(&cert).unwrap_or_default();
        let named = |r: Refusal| (r, Some(cn.clone()));
        let issuer = self.chain_to_ca(&cert, &chain, ctx).map_err(named)?;
        self.check_subject(&cn, req, ctx).map_err(named)?;
        if let Some(rev) = &self.revocation {
            let cas: Vec<X509> = if self.cas.is_empty() {
                ctx.tls
                    .as_ref()
                    .and_then(|t| t.client())
                    .map(|c| c.cas().to_vec())
                    .unwrap_or_default()
            } else {
                self.cas.clone()
            };
            let status = match &issuer {
                Some(issuer) => rev.status(&cert, issuer, &cas).await,
                None => Status::Unavailable("the issuer is unknown".into()),
            };
            match status {
                Status::Good => {}
                Status::Revoked => return Err(named(Refusal::Revoked)),
                Status::Unavailable(why) => {
                    log::warn!(target: "fuseone_gw::client_cert",
                        "{NAME}: revocation of {cn:?} unknown: {why}");
                    if !rev.pass_unavailable {
                        return Err(named(Refusal::RevocationUnavailable));
                    }
                }
            }
        }
        let thumbprint = x5t_s256(&cert);
        if let Some(header) = &self.binding {
            let bound = req.header(header).and_then(token_thumbprint);
            if bound.as_deref() != Some(thumbprint.as_str()) {
                return Err(named(Refusal::Unbound));
            }
        }
        Ok(Some(Checked {
            cn,
            dn: crate::tls::rfc2253(cert.subject_name()),
            serial: cert
                .serial_number()
                .to_bn()
                .ok()
                .and_then(|b| b.to_hex_str().ok().map(|h| h.to_string()))
                .unwrap_or_default(),
            thumbprint,
        }))
    }
}

/// What the plugins after it learn of an accepted certificate.
struct Checked {
    cn: String,
    dn: String,
    serial: String,
    thumbprint: String,
}

fn build_store(
    cas: &[X509],
    check_validity: bool,
) -> Result<X509Store, openssl::error::ErrorStack> {
    let mut b = X509StoreBuilder::new()?;
    for ca in cas {
        b.add_cert(ca.clone())?;
    }
    if !check_validity {
        b.set_flags(X509VerifyFlags::NO_CHECK_TIME)?;
    }
    Ok(b.build())
}

/// Verifies `cert` with `chain` as intermediates: the issuer of `cert`, or
/// OpenSSL's error code.
fn verify(
    store: &X509Store,
    cert: &X509,
    chain: &[X509],
) -> Result<Result<X509, i32>, openssl::error::ErrorStack> {
    let mut untrusted = Stack::new()?;
    for c in chain {
        untrusted.push(c.clone())?;
    }
    let mut ctx = X509StoreContext::new()?;
    ctx.init(store, cert, &untrusted, |c| {
        if !c.verify_cert()? {
            return Ok(Err(c.error().as_raw()));
        }
        let chain = c.chain().ok_or_else(openssl::error::ErrorStack::get)?;
        // leaf first; a self-issued CA is its own issuer
        let issuer = chain.get(1).or_else(|| chain.get(0)).map(|x| x.to_owned());
        Ok(issuer.ok_or(X509VerifyResult::APPLICATION_VERIFICATION.as_raw()))
    })
}

fn valid_now(cert: &X509) -> bool {
    let Ok(now) = Asn1Time::days_from_now(0) else {
        return false;
    };
    cert.not_before() <= now && cert.not_after() >= now
}

/// The certificate among `candidates` that signed `cert`.
fn issuer_of<'a>(cert: &X509, candidates: impl Iterator<Item = &'a X509>) -> Option<X509> {
    candidates
        .filter(|c| c.subject_name().to_der().ok() == cert.issuer_name().to_der().ok())
        .find(|c| {
            c.public_key()
                .is_ok_and(|k| cert.verify(&k).unwrap_or(false))
        })
        .cloned()
}

fn common_name(cert: &X509) -> Option<String> {
    cert.subject_name()
        .entries_by_nid(Nid::COMMONNAME)
        .next()?
        .data()
        .to_string()
        .ok()
}

/// `x5t#S256`: the base64url SHA-256 of the certificate's DER (RFC 8705).
pub fn x5t_s256(cert: &X509) -> String {
    let digest = cert.digest(MessageDigest::sha256()).map(|d| d.to_vec());
    base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(digest.unwrap_or_default())
}

/// The `cnf.x5t#S256` (or a top-level `x5t#S256`) of a JWT in a header
/// value (`Bearer <jwt>` or the bare token). The token itself is verified by
/// the auth plugin of the route.
fn token_thumbprint(value: &str) -> Option<String> {
    let token = value
        .split_once(' ')
        .filter(|(scheme, _)| scheme.eq_ignore_ascii_case("bearer"))
        .map_or(value, |(_, t)| t)
        .trim();
    let payload = token.split('.').nth(1)?;
    let bytes = base64::engine::general_purpose::URL_SAFE_NO_PAD
        .decode(payload.trim_end_matches('='))
        .ok()?;
    let claims: Value = serde_json::from_slice(&bytes).ok()?;
    let thumb = claims
        .pointer("/cnf/x5t#S256")
        .or_else(|| claims.get("x5t#S256"))?;
    thumb.as_str().map(str::to_string)
}

/// A string field of the JSON body read for the plugin.
fn body_field(ctx: &PluginCtx, field: &str) -> Option<String> {
    let body = ctx.request_body.as_ref()?;
    let v: Value = serde_json::from_slice(&body.data).ok()?;
    v.get(field)?.as_str().map(str::to_string)
}

fn percent_decode(s: &str) -> Option<String> {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        if b[i] == b'%' {
            let h = std::str::from_utf8(b.get(i + 1..i + 3)?).ok()?;
            out.push(u8::from_str_radix(h, 16).ok()?);
            i += 3;
        } else {
            out.push(b[i]);
            i += 1;
        }
    }
    String::from_utf8(out).ok()
}

/// Envoy's `x-forwarded-client-cert`: the `Chain` (else `Cert`) of its last
/// element, the one the nearest proxy added
/// (`By=...;Hash=...;Cert="<URL-encoded PEM>";Chain="..."`).
fn xfcc_cert(raw: &str) -> Option<String> {
    if !raw.contains("Cert=") && !raw.contains("cert=") {
        return None;
    }
    // elements are comma-separated, pairs semicolon-separated; values may
    // be quoted (URL-encoded PEM holds neither comma nor semicolon)
    let element = raw
        .rsplit(',')
        .find(|e| e.to_ascii_lowercase().contains("cert="))?;
    let field = |name: &str| {
        element.split(';').find_map(|pair| {
            let (k, v) = pair.trim().split_once('=')?;
            k.eq_ignore_ascii_case(name)
                .then(|| v.trim().trim_matches('"').to_string())
        })
    };
    field("Chain")
        .filter(|v| !v.is_empty())
        .or_else(|| field("Cert"))
}

/// A certificate as proxies pass it on: URL-encoded PEM (nginx's
/// `$ssl_client_escaped_cert`, ingress-nginx's `ssl-client-cert`), Envoy's
/// XFCC, PEM (with its chain,
/// tab-indented as `$ssl_client_cert` too), or base64 DER (Cloudflare's
/// `cf-client-cert-der-base64`).
pub fn decode(raw: &str) -> Option<(X509, Vec<X509>)> {
    let xfcc = xfcc_cert(raw);
    let raw = xfcc.as_deref().unwrap_or(raw).trim();
    let text = if raw.contains('%') {
        percent_decode(raw)?
    } else {
        raw.to_string()
    };
    let certs = if text.contains("-----BEGIN") {
        let pem: String = text
            .split('\n')
            .map(|l| l.trim())
            .collect::<Vec<_>>()
            .join("\n");
        X509::stack_from_pem(pem.as_bytes()).ok()?
    } else {
        let clean: String = text.chars().filter(|c| !c.is_whitespace()).collect();
        let der = base64::engine::general_purpose::STANDARD
            .decode(clean)
            .ok()?;
        vec![X509::from_der(&der).ok()?]
    };
    let mut it = certs.into_iter();
    let leaf = it.next()?;
    Some((leaf, it.collect()))
}

impl Plugin for ClientCert {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // before the auth plugins (key-auth 2500 ... openid-connect 2599)
        2620
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.reads_body().then_some(self.max_body)
    }
    fn access(&self, _req: &RequestInfo, _ctx: &mut PluginCtx, _c: &Consumers) -> Outcome {
        Outcome::Reply(Reply::status_page(500))
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            // Another reader may have requested a larger buffer.
            if self.reads_body()
                && ctx
                    .request_body
                    .as_ref()
                    .is_some_and(|b| !b.complete || b.data.len() > self.max_body)
            {
                metrics()
                    .client_certs
                    .with_label_values(&[req.route_id, "too_large"])
                    .inc();
                return Outcome::Reply(Reply::status_page(413));
            }
            let result = self.check(req, ctx).await;
            let outcome = match &result {
                Ok(_) => "ok",
                Err((r, _)) => r.outcome(),
            };
            metrics()
                .client_certs
                .with_label_values(&[req.route_id, outcome])
                .inc();
            match result {
                Ok(None) => Outcome::Continue,
                Ok(Some(c)) => {
                    log::debug!(target: "fuseone_gw::client_cert", "{}",
                        json!({"route": req.route_id, "outcome": "ok", "cn": c.cn, "serial": c.serial}));
                    for (k, v) in [
                        ("client_cert_cn", c.cn),
                        ("client_cert_dn", c.dn),
                        ("client_cert_serial", c.serial),
                        ("client_cert_x5t_s256", c.thumbprint),
                    ] {
                        ctx.vars.retain(|(n, _)| n != k);
                        ctx.vars.push((k.to_string(), v));
                    }
                    Outcome::Continue
                }
                Err((refusal, cn)) => {
                    log::warn!(target: "fuseone_gw::client_cert", "{}",
                        json!({"route": req.route_id, "outcome": refusal.outcome(),
                               "cn": cn, "client_ip": req.client_ip}));
                    Outcome::Reply(Reply::message(self.status, &self.message))
                }
            }
        })
    }
}

// ---- revocation ----------------------------------------------------------

#[derive(Clone, Copy, PartialEq, Eq)]
enum Mode {
    Crl,
    Ocsp,
}

impl Mode {
    fn label(self) -> &'static str {
        match self {
            Mode::Crl => "crl",
            Mode::Ocsp => "ocsp",
        }
    }
}

struct Revocation {
    mode: Mode,
    endpoints: Vec<String>,
    from_cert: bool,
    allowed_hosts: Vec<String>,
    client: reqwest::Client,
    max_bytes: usize,
    cache_ttl: Duration,
    pass_unavailable: bool,
}

#[derive(Debug, PartialEq, Eq)]
enum Status {
    Good,
    Revoked,
    Unavailable(String),
}

impl Revocation {
    fn from_conf(r: &Value) -> Result<Revocation, String> {
        let mode = match text(r, "mode")?.unwrap_or("crl") {
            "crl" => Mode::Crl,
            "ocsp" => Mode::Ocsp,
            other => return Err(format!("{NAME}: revocation.mode {other:?}: crl or ocsp")),
        };
        let endpoints = strings(r, "endpoints")?;
        for e in &endpoints {
            let url =
                reqwest::Url::parse(e).map_err(|err| format!("{NAME}: endpoint {e}: {err}"))?;
            if !matches!(url.scheme(), "http" | "https") {
                return Err(format!("{NAME}: endpoint {e}: http or https"));
            }
        }
        let from_cert = flag(r, "use_certificate_endpoints", true)?;
        if endpoints.is_empty() && !from_cert {
            return Err(format!(
                "{NAME}: revocation needs endpoints or use_certificate_endpoints"
            ));
        }
        let connect = int(r, "connect_timeout_ms", 2000, 1, 60_000)?;
        let timeout = int(r, "timeout_ms", 5000, 1, 60_000)?;
        let client = reqwest::Client::builder()
            .connect_timeout(Duration::from_millis(connect))
            .timeout(Duration::from_millis(timeout))
            .redirect(reqwest::redirect::Policy::none())
            .danger_accept_invalid_certs(!flag(r, "tls_verify", true)?)
            .build()
            .map_err(|e| format!("{NAME}: {e}"))?;
        let pass_unavailable = match text(r, "on_unavailable")?.unwrap_or("fail") {
            "fail" => false,
            "pass" => true,
            other => return Err(format!("{NAME}: on_unavailable {other:?}: fail or pass")),
        };
        Ok(Revocation {
            mode,
            endpoints,
            from_cert,
            allowed_hosts: strings(r, "allowed_hosts")?
                .into_iter()
                .map(|h| h.to_ascii_lowercase())
                .collect(),
            client,
            max_bytes: int(r, "max_bytes", 16 << 20, 1, 64 << 20)? as usize,
            cache_ttl: Duration::from_secs(int(r, "cache_ttl", 3600, 0, 86400 * 7)?),
            pass_unavailable,
        })
    }

    /// The URLs to ask, in order: the configured ones, then the
    /// certificate's (CRL distribution points, OCSP responders), as far as
    /// `allowed_hosts` lets them.
    fn urls(&self, cert: &X509) -> Vec<String> {
        let mut urls = self.endpoints.clone();
        if self.from_cert {
            match self.mode {
                Mode::Crl => {
                    for dp in cert.crl_distribution_points().iter().flatten() {
                        let names = dp.distpoint().and_then(|n| n.fullname());
                        urls.extend(
                            names
                                .iter()
                                .flat_map(|n| n.iter())
                                .filter_map(|g| g.uri().map(str::to_string)),
                        );
                    }
                }
                Mode::Ocsp => {
                    if let Ok(list) = cert.ocsp_responders() {
                        urls.extend(list.iter().map(|u| u.to_string()));
                    }
                }
            }
        }
        urls.retain(|u| self.allowed(u));
        urls.dedup();
        urls
    }

    fn allowed(&self, url: &str) -> bool {
        let Ok(u) = reqwest::Url::parse(url) else {
            return false;
        };
        if !matches!(u.scheme(), "http" | "https") {
            return false;
        }
        let host = u.host_str().unwrap_or_default().to_ascii_lowercase();
        self.allowed_hosts.is_empty()
            || self
                .allowed_hosts
                .iter()
                .any(|a| host == *a || host.ends_with(&format!(".{a}")))
    }

    async fn status(&self, cert: &X509, issuer: &X509, cas: &[X509]) -> Status {
        let urls = self.urls(cert);
        if urls.is_empty() {
            return Status::Unavailable("no revocation endpoint".into());
        }
        let mut why = Vec::new();
        for url in urls {
            let got = match self.mode {
                Mode::Crl => self.crl(&url, cert, issuer).await,
                Mode::Ocsp => self.ocsp(&url, cert, issuer, cas).await,
            };
            match got {
                Ok(true) => return Status::Revoked,
                Ok(false) => return Status::Good,
                Err(e) => why.push(format!("{url}: {e}")),
            }
        }
        Status::Unavailable(why.join("; "))
    }

    async fn fetch(&self, url: &str, ocsp: Option<Vec<u8>>) -> Result<Vec<u8>, String> {
        let req = match ocsp {
            None => self.client.get(url),
            Some(body) => self
                .client
                .post(url)
                .header("content-type", "application/ocsp-request")
                .body(body),
        };
        let mut resp = req.send().await.map_err(error_text)?;
        if !resp.status().is_success() {
            return Err(format!("HTTP {}", resp.status().as_u16()));
        }
        let mut out = Vec::new();
        while let Some(chunk) = resp.chunk().await.map_err(error_text)? {
            if out.len() + chunk.len() > self.max_bytes {
                return Err(format!("answer larger than {} bytes", self.max_bytes));
            }
            out.extend_from_slice(&chunk);
        }
        Ok(out)
    }

    /// Whether `cert` is on the CRL at `url` (signed by `issuer`, current).
    async fn crl(&self, url: &str, cert: &X509, issuer: &X509) -> Result<bool, String> {
        let key = format!(
            "crl|{url}|{}",
            hex(&issuer
                .digest(MessageDigest::sha256())
                .map_err(|e| e.to_string())?)
        );
        let crl = match cached(&key) {
            Some(Entry::Crl(c)) => {
                count(Mode::Crl, "cached");
                c
            }
            _ => {
                let flight = flight(&key);
                let _turn = flight.lock().await;
                if let Some(Entry::Crl(c)) = cached(&key) {
                    count(Mode::Crl, "cached");
                    c
                } else {
                    let got = self.fetch(url, None).await.and_then(|der| {
                        let crl = X509Crl::from_der(&der)
                            .or_else(|_| X509Crl::from_pem(&der))
                            .map_err(|_| "not a CRL".to_string())?;
                        check_crl(&crl, issuer)?;
                        Ok((Arc::new(crl), der.len()))
                    });
                    let (crl, size) = got.inspect_err(|_| count(Mode::Crl, "failed"))?;
                    count(Mode::Crl, "fetched");
                    let until = until(self.cache_ttl, crl.next_update());
                    store(key, Entry::Crl(crl.clone()), size, until);
                    crl
                }
            }
        };
        // a CRL cached past its nextUpdate is never used
        check_current(crl.next_update())?;
        Ok(matches!(crl.get_by_cert(cert), CrlStatus::Revoked(_)))
    }

    /// Whether the OCSP responder at `url` says `cert` is revoked.
    async fn ocsp(
        &self,
        url: &str,
        cert: &X509,
        issuer: &X509,
        cas: &[X509],
    ) -> Result<bool, String> {
        let digest = cert
            .digest(MessageDigest::sha256())
            .map_err(|e| e.to_string())?;
        let key = format!("ocsp|{url}|{}", hex(&digest));
        if let Some(Entry::Ocsp(revoked)) = cached(&key) {
            count(Mode::Ocsp, "cached");
            return Ok(revoked);
        }
        let flight = flight(&key);
        let _turn = flight.lock().await;
        if let Some(Entry::Ocsp(revoked)) = cached(&key) {
            count(Mode::Ocsp, "cached");
            return Ok(revoked);
        }
        let id = || {
            OcspCertId::from_cert(MessageDigest::sha1(), cert, issuer).map_err(|e| e.to_string())
        };
        let mut request = OcspRequest::new().map_err(|e| e.to_string())?;
        request.add_id(id()?).map_err(|e| e.to_string())?;
        let der = request.to_der().map_err(|e| e.to_string())?;
        let answer = self
            .fetch(url, Some(der))
            .await
            .and_then(|body| ocsp_answer(&body, &id()?, issuer, cas))
            .inspect_err(|_| count(Mode::Ocsp, "failed"))?;
        count(Mode::Ocsp, "fetched");
        let (revoked, next) = answer;
        if let Some(next) = next {
            store(
                key,
                Entry::Ocsp(revoked),
                0, // held in the slot itself
                until_secs(self.cache_ttl, next),
            );
        }
        Ok(revoked)
    }
}

/// The CRL is the issuer's, signed by it and current.
fn check_crl(crl: &X509Crl, issuer: &X509) -> Result<(), String> {
    if crl.issuer_name().to_der().ok() != issuer.subject_name().to_der().ok() {
        return Err("CRL of another issuer".into());
    }
    let key = issuer.public_key().map_err(|e| e.to_string())?;
    if !crl.verify(&key).unwrap_or(false) {
        return Err("CRL signature does not verify".into());
    }
    check_current(crl.next_update())
}

fn check_current(next: Option<&openssl::asn1::Asn1TimeRef>) -> Result<(), String> {
    let now = Asn1Time::days_from_now(0).map_err(|e| e.to_string())?;
    match next {
        Some(n) if *n < now => Err("CRL past its nextUpdate".into()),
        _ => Ok(()),
    }
}

/// From an OCSP answer: revoked or not, and the seconds until its
/// nextUpdate (when it has one).
fn ocsp_answer(
    body: &[u8],
    id: &OcspCertId,
    issuer: &X509,
    cas: &[X509],
) -> Result<(bool, Option<u64>), String> {
    let resp = OcspResponse::from_der(body).map_err(|_| "not an OCSP answer".to_string())?;
    if resp.status() != OcspResponseStatus::SUCCESSFUL {
        return Err(format!("OCSP status {}", resp.status().as_raw()));
    }
    let basic = resp.basic().map_err(|e| e.to_string())?;
    let mut certs = Stack::new().map_err(|e| e.to_string())?;
    certs.push(issuer.clone()).map_err(|e| e.to_string())?;
    let store = build_store(cas, true).map_err(|e| e.to_string())?;
    basic
        .verify(&certs, &store, OcspFlag::empty())
        .map_err(|_| "OCSP answer signature does not verify".to_string())?;
    let status = basic
        .find_status(id)
        .ok_or("OCSP answer without the certificate")?;
    status
        .check_validity(300, None)
        .map_err(|_| "OCSP answer out of date".to_string())?;
    let next = status.next_update().and_then(|n| {
        // SAFETY: an ASN1_GENERALIZEDTIME is an ASN1_TIME (both ASN1_STRING),
        // which ASN1_TIME_diff reads in either form; borrowed for the call.
        let n = unsafe {
            openssl::asn1::Asn1TimeRef::from_ptr(n.as_ptr() as *mut openssl_sys::ASN1_TIME)
        };
        let now = Asn1Time::days_from_now(0).ok()?;
        let d = now.diff(n).ok()?;
        u64::try_from(d.days as i64 * 86400 + d.secs as i64).ok()
    });
    match status.status {
        OcspCertStatus::GOOD => Ok((false, next)),
        OcspCertStatus::REVOKED => Ok((true, next)),
        _ => Err("OCSP status unknown".into()),
    }
}

/// The error and its causes, without the URL (it may come from a certificate).
fn error_text(e: reqwest::Error) -> String {
    let e = e.without_url();
    let mut out = e.to_string();
    let mut cause = std::error::Error::source(&e);
    while let Some(c) = cause {
        out.push_str(": ");
        out.push_str(&c.to_string());
        cause = c.source();
    }
    out
}

fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

fn count(mode: Mode, source: &str) {
    metrics()
        .revocation_fetches
        .with_label_values(&[mode.label(), source])
        .inc();
}

// ---- revocation cache ----------------------------------------------------

/// What the cache holds, for every client-cert of the process.
const CACHE_BYTES: usize = 64 << 20;
/// Larger CRLs are fetched each time rather than kept.
const ENTRY_BYTES: usize = 8 << 20;

#[derive(Clone)]
enum Entry {
    Crl(Arc<X509Crl>),
    Ocsp(bool),
}

struct Slot {
    entry: Entry,
    /// What the slot counts against the budget: the entry, its key and the
    /// cache's own bookkeeping.
    cost: usize,
    until: Instant,
}

/// The map node, its links and the slot's fields, over the key and entry.
const SLOT_BYTES: usize = 160;

/// Least recently used first out, with the bytes it holds kept as it
/// changes: storing and finding are O(1), whatever the number of entries.
struct Cache {
    map: lru::LruCache<String, Slot>,
    bytes: usize,
    budget: usize,
}

impl Cache {
    fn new(budget: usize) -> Self {
        Cache {
            map: lru::LruCache::unbounded(),
            bytes: 0,
            budget,
        }
    }

    fn get(&mut self, key: &str, now: Instant) -> Option<Entry> {
        let slot = self.map.get(key)?;
        if slot.until > now {
            return Some(slot.entry.clone());
        }
        self.remove(key);
        None
    }

    fn remove(&mut self, key: &str) {
        if let Some(old) = self.map.pop(key) {
            self.bytes -= old.cost;
        }
    }

    /// Keeps `entry`, putting out the least recently used ones it does not
    /// fit beside; one larger than the whole budget is not kept.
    fn put(&mut self, key: String, entry: Entry, size: usize, until: Instant) {
        self.remove(&key);
        let cost = size + key.len() + SLOT_BYTES;
        if cost > self.budget {
            return;
        }
        while self.bytes + cost > self.budget {
            let Some((_, old)) = self.map.pop_lru() else {
                break;
            };
            self.bytes -= old.cost;
        }
        self.bytes += cost;
        self.map.put(key, Slot { entry, cost, until });
    }
}

fn slots() -> &'static Mutex<Cache> {
    static S: OnceLock<Mutex<Cache>> = OnceLock::new();
    S.get_or_init(|| Mutex::new(Cache::new(CACHE_BYTES)))
}

/// One fetch at a time per key: concurrent misses wait for the first.
fn flight(key: &str) -> Arc<tokio::sync::Mutex<()>> {
    static F: OnceLock<Mutex<HashMap<String, Arc<tokio::sync::Mutex<()>>>>> = OnceLock::new();
    let mut f = F.get_or_init(Default::default).lock().unwrap();
    if f.len() > 4096 {
        f.retain(|_, m| Arc::strong_count(m) > 1);
    }
    f.entry(key.to_string()).or_default().clone()
}

fn cached(key: &str) -> Option<Entry> {
    slots().lock().unwrap().get(key, Instant::now())
}

fn store(key: String, entry: Entry, size: usize, until: Option<Instant>) {
    let Some(until) = until else { return };
    if size > ENTRY_BYTES {
        return;
    }
    slots().lock().unwrap().put(key, entry, size, until);
}

/// Kept until the earlier of `ttl` and the CRL's nextUpdate; `None`: not kept.
fn until(ttl: Duration, next: Option<&openssl::asn1::Asn1TimeRef>) -> Option<Instant> {
    let secs = next.and_then(|n| {
        let now = Asn1Time::days_from_now(0).ok()?;
        let d = now.diff(n).ok()?;
        u64::try_from(d.days as i64 * 86400 + d.secs as i64).ok()
    });
    match secs {
        Some(s) => until_secs(ttl, s),
        None => (!ttl.is_zero()).then(|| Instant::now() + ttl),
    }
}

fn until_secs(ttl: Duration, secs: u64) -> Option<Instant> {
    let keep = ttl.min(Duration::from_secs(secs));
    (!keep.is_zero()).then(|| Instant::now() + keep)
}

#[cfg(test)]
#[path = "client_cert_tests.rs"]
mod tests;
