// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `openid-connect`: validates OAuth 2.0 bearer tokens issued by an OpenID
//! Connect provider, as APISIX 3.21's openid-connect does with
//! `bearer_only: true` (lua-resty-openidc's bearer_jwt_verify and introspect).
//!
//! A token is checked locally against `public_key` or the provider's JWKS
//! (`use_jwks`), or else by the provider's token introspection endpoint.
//! Valid tokens go upstream with the token (`X-Access-Token` or
//! `Authorization`), the claims (`X-Userinfo`) and `upstream_headers`.
//!
//! The browser login (authorization code flow with a session cookie,
//! `bearer_only: false`) is not implemented: routes that ask for it fail
//! closed.

use crate::jsonschema::Validator;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Phase, Plugin, PluginCtx, Reply,
    RequestInfo,
};
use base64::Engine;
use jsonwebtoken::{Algorithm, DecodingKey};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const NAME: &str = "openid-connect";

/// Headers the plugin hands to the upstream: client values never get through.
const OUTPUT_HEADERS: [&str; 5] = [
    "X-Access-Token",
    "X-Userinfo",
    "X-ID-Token",
    "X-Refresh-Token",
    "X-Raw-ID-Token",
];

fn yes() -> bool {
    true
}
fn three() -> i64 {
    3
}
fn apisix() -> String {
    "apisix".into()
}
fn client_secret_basic() -> String {
    "client_secret_basic".into()
}
fn slack() -> i64 {
    120
}
fn day() -> i64 {
    86400
}
fn aud() -> String {
    "aud".into()
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    client_id: String,
    client_secret: Option<String>,
    discovery: String,
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[serde(default = "three")]
    timeout: i64,
    introspection_endpoint: Option<String>,
    #[serde(default = "client_secret_basic")]
    introspection_endpoint_auth_method: String,
    #[serde(default)]
    #[schemars(extend("enum" = [true], "default" = true))]
    bearer_only: bool,
    #[serde(default = "apisix")]
    realm: String,
    #[serde(default)]
    claim_validator: ClaimValidator,
    public_key: Option<String>,
    #[serde(default)]
    use_jwks: bool,
    token_signing_alg_values_expected: Option<String>,
    #[serde(default = "yes")]
    set_access_token_header: bool,
    #[serde(default)]
    access_token_in_authorization_header: bool,
    #[serde(default = "yes")]
    set_userinfo_header: bool,
    #[schemars(skip)]
    proxy_opts: Option<Value>,
    #[serde(default = "slack")]
    iat_slack: i64,
    #[serde(default)]
    accept_none_alg: bool,
    #[serde(default = "day")]
    jwk_expires_in: i64,
    #[serde(default)]
    introspection_interval: i64,
    introspection_expiry_claim: Option<String>,
    introspection_addon_headers: Option<Vec<String>>,
    required_scopes: Option<Vec<String>>,
    claim_schema: Option<Value>,
    upstream_headers: Option<Vec<UpstreamHeader>>,
}

#[derive(Deserialize, Default, JsonSchema)]
struct ClaimValidator {
    issuer: Option<Issuer>,
    audience: Option<Audience>,
}

#[derive(Deserialize, JsonSchema)]
struct Issuer {
    valid_issuers: Option<Vec<String>>,
}

#[derive(Deserialize, JsonSchema)]
struct Audience {
    #[serde(default = "aud")]
    claim: String,
    #[serde(default)]
    required: bool,
    #[serde(default)]
    match_with_client_id: bool,
}

#[derive(Deserialize, JsonSchema)]
struct UpstreamHeader {
    header: String,
    path: Vec<String>,
}

/// How tokens are checked.
enum Check {
    /// Locally, as JWTs: with `public_key` (or the error its PEM gave), or
    /// with the provider's JWKS when `None`.
    Jwt(Option<Result<DecodingKey, &'static str>>),
    /// By the introspection endpoint (from discovery when not configured).
    Introspect {
        endpoint: Option<String>,
        post_credentials: bool,
        addon_headers: Vec<String>,
    },
}

pub struct OpenidConnect {
    client_id: String,
    client_secret: Option<String>,
    discovery: String,
    realm: String,
    check: Check,
    valid_issuers: Option<Vec<String>>,
    audience: Option<Audience>,
    expected_alg: Option<String>,
    accept_none_alg: bool,
    iat_slack: i64,
    jwk_expires_in: Duration,
    introspection_interval: i64,
    introspection_expiry_claim: String,
    required_scopes: Option<Vec<String>>,
    claim_schema: Option<Validator>,
    set_access_token_header: bool,
    access_token_in_authorization_header: bool,
    set_userinfo_header: bool,
    upstream_headers: Vec<UpstreamHeader>,
    client: reqwest::Client,
}

/// The token in a PEM public key or certificate, as lua-resty-jwt reads
/// `public_key`.
fn decoding_key(pem: &str) -> Result<DecodingKey, &'static str> {
    const BAD: &str = "Decode secret is not a valid cert/public key";
    if pem.contains("CERTIFICATE") {
        let cert = openssl::x509::X509::from_pem(pem.as_bytes()).map_err(|_| BAD)?;
        return cert_key(&cert).ok_or(BAD);
    }
    if pem.contains("PUBLIC KEY") {
        return DecodingKey::from_rsa_pem(pem.as_bytes()).map_err(|_| BAD);
    }
    Err(BAD)
}

fn cert_key(cert: &openssl::x509::X509) -> Option<DecodingKey> {
    let pem = cert.public_key().ok()?.public_key_to_pem().ok()?;
    DecodingKey::from_rsa_pem(&pem).ok()
}

impl OpenidConnect {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if !c.bearer_only {
            return Err(BuildError::Unsupported(format!(
                "{NAME}: only bearer_only is supported (the browser login is on the roadmap)"
            )));
        }
        if c.proxy_opts.is_some() {
            return Err(BuildError::Unsupported(format!(
                "{NAME}: proxy_opts is not supported"
            )));
        }
        let method = c.introspection_endpoint_auth_method.as_str();
        if matches!(method, "private_key_jwt" | "client_secret_jwt") {
            return Err(BuildError::Unsupported(format!(
                "{NAME}: introspection_endpoint_auth_method {method} is not supported"
            )));
        }
        let local = c.public_key.is_some() || c.use_jwks;
        if !local && c.client_secret.is_none() {
            return Err(invalid(NAME, "property \"client_secret\" is required"));
        }
        if c.timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        // seconds, unless already stored in milliseconds
        let timeout = if c.timeout >= 1000 && c.timeout % 1000 == 0 {
            c.timeout as u64
        } else {
            c.timeout as u64 * 1000
        };
        let addon_headers = c.introspection_addon_headers.unwrap_or_default();
        if addon_headers
            .iter()
            .any(|h| h.is_empty() || h.contains(':'))
        {
            return Err(invalid(
                NAME,
                "introspection_addon_headers: bad header name",
            ));
        }
        let upstream_headers = c.upstream_headers.unwrap_or_default();
        for h in &upstream_headers {
            let token = |b: u8| b.is_ascii_alphanumeric() || b"!#$%&'*+.^_`|~-".contains(&b);
            if h.header.is_empty() || !h.header.bytes().all(token) {
                return Err(invalid(
                    NAME,
                    format!("upstream_headers: bad header name {:?}", h.header),
                ));
            }
            if h.path.is_empty() || h.path.iter().any(String::is_empty) {
                return Err(invalid(
                    NAME,
                    "upstream_headers: path must be a list of claim names",
                ));
            }
        }
        let claim_schema = c
            .claim_schema
            .as_ref()
            .map(|s| {
                Validator::compile(s)
                    .map_err(|e| invalid(NAME, format!("check claim_schema failed: {e}")))
            })
            .transpose()?;
        let check = if let Some(pem) = &c.public_key {
            Check::Jwt(Some(decoding_key(pem)))
        } else if c.use_jwks {
            Check::Jwt(None)
        } else {
            Check::Introspect {
                endpoint: c.introspection_endpoint,
                post_credentials: method == "client_secret_post",
                addon_headers,
            }
        };
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(timeout))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(OpenidConnect {
            client_id: c.client_id,
            client_secret: c.client_secret,
            discovery: c.discovery,
            realm: c.realm,
            check,
            valid_issuers: c.claim_validator.issuer.and_then(|i| i.valid_issuers),
            audience: c.claim_validator.audience,
            expected_alg: c.token_signing_alg_values_expected,
            accept_none_alg: c.accept_none_alg,
            iat_slack: c.iat_slack,
            jwk_expires_in: Duration::from_secs(c.jwk_expires_in.max(0) as u64),
            introspection_interval: c.introspection_interval,
            introspection_expiry_claim: c
                .introspection_expiry_claim
                .unwrap_or_else(|| "exp".into()),
            required_scopes: c.required_scopes,
            claim_schema,
            set_access_token_header: c.set_access_token_header,
            access_token_in_authorization_header: c.access_token_in_authorization_header,
            set_userinfo_header: c.set_userinfo_header,
            upstream_headers,
            client,
        })
    }
}

/// Fetched documents (discovery, JWKS) and introspection results, by key,
/// shared by every route as lua-resty-openidc's shared dicts are.
#[derive(Default)]
struct Cache(Mutex<HashMap<String, (Arc<Value>, Instant)>>);

/// Entries kept per cache before expired ones are swept.
const CACHE_SWEEP: usize = 10_000;
/// Entries never exceeded: past it, results are not cached.
const CACHE_MAX: usize = 100_000;

impl Cache {
    fn get(&self, key: &str) -> Option<Arc<Value>> {
        let map = self.0.lock().unwrap();
        map.get(key)
            .filter(|(_, until)| *until > Instant::now())
            .map(|(v, _)| v.clone())
    }

    fn set(&self, key: String, value: Arc<Value>, ttl: Duration) {
        let mut map = self.0.lock().unwrap();
        if map.len() >= CACHE_SWEEP {
            let now = Instant::now();
            map.retain(|_, (_, until)| *until > now);
        }
        if map.len() < CACHE_MAX {
            map.insert(key, (value, Instant::now() + ttl));
        }
    }
}

static DISCOVERY: LazyLock<Cache> = LazyLock::new(Cache::default);
static JWKS: LazyLock<Cache> = LazyLock::new(Cache::default);
static INTROSPECTION: LazyLock<Cache> = LazyLock::new(Cache::default);

/// Discovery documents are kept a day (lua-resty-openidc's default).
const DISCOVERY_TTL: Duration = Duration::from_secs(86400);

fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or_default()
}

/// `ngx.escape_uri`: everything but unreserved characters is %-escaped.
pub(crate) fn escape_uri(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for &b in s.as_bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_' | b'~') {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

/// lua-resty-jwt's base64url decoding.
fn unb64url(s: &str) -> Option<Vec<u8>> {
    let mut std = s.replace('-', "+").replace('_', "/");
    let rem = std.len() % 4;
    if rem > 0 {
        std.push_str(&"=".repeat(4 - rem));
    }
    base64::engine::general_purpose::STANDARD.decode(std).ok()
}

/// Lua's `tostring` of a JSON value, as error messages format claims.
fn lua_text(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        Value::Number(n) => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
        Value::Bool(b) => b.to_string(),
        Value::Null => "nil".into(),
        _ => "table".into(),
    }
}

/// A claim serialized for `upstream_headers`: strings as they are, numbers
/// and `true` as text, objects and arrays as base64 JSON (`{}` when empty).
fn serialize_claim(v: &Value) -> Option<String> {
    let b64 = |s: &str| base64::engine::general_purpose::STANDARD.encode(s);
    match v {
        Value::String(s) => Some(s.clone()),
        Value::Number(n) => Some(match n.as_i64() {
            Some(i) if i.unsigned_abs() <= 1 << 53 => i.to_string(),
            _ => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
        }),
        Value::Bool(true) => Some("true".into()),
        Value::Array(a) if a.is_empty() => Some(b64("{}")),
        Value::Object(o) if o.is_empty() => Some(b64("{}")),
        Value::Array(_) | Value::Object(_) => Some(b64(&v.to_string())),
        _ => None,
    }
}

/// Why a token was refused: the status, and the `error_description` of the
/// `WWW-Authenticate` header when there is one.
struct Refusal {
    status: u16,
    /// `WWW-Authenticate` with the realm only.
    realm: bool,
    description: Option<String>,
}

impl Refusal {
    fn status(status: u16) -> Self {
        Refusal {
            status,
            realm: false,
            description: None,
        }
    }
    /// No bearer token in the request.
    fn no_token() -> Self {
        Refusal {
            status: 401,
            realm: true,
            description: None,
        }
    }
    fn invalid_token(why: impl Into<String>) -> Self {
        Refusal {
            status: 401,
            realm: false,
            description: Some(why.into()),
        }
    }
}

/// What a fetch of a provider document went wrong with, as
/// lua-resty-openidc words it.
enum FetchError {
    Transport(String),
    Status(u16, String),
    Json,
}

impl FetchError {
    fn text(&self, what: &str, url: &str) -> String {
        match self {
            FetchError::Transport(e) => format!("accessing {what} ({url}) failed: {e}"),
            FetchError::Status(s, body) => {
                format!("response indicates failure, status={s}, body={body}")
            }
            FetchError::Json => "JSON decoding failed".into(),
        }
    }
}

impl OpenidConnect {
    async fn fetch(&self, url: &str) -> Result<Value, FetchError> {
        let res = self
            .client
            .get(url)
            .send()
            .await
            .map_err(|e| FetchError::Transport(e.to_string()))?;
        let status = res.status().as_u16();
        let body = res
            .text()
            .await
            .map_err(|e| FetchError::Transport(e.to_string()))?;
        if status != 200 {
            return Err(FetchError::Status(status, body));
        }
        serde_json::from_str::<Value>(&body)
            .ok()
            .filter(Value::is_object)
            .ok_or(FetchError::Json)
    }

    async fn discovery(&self) -> Result<Arc<Value>, String> {
        if let Some(doc) = DISCOVERY.get(&self.discovery) {
            return Ok(doc);
        }
        match self.fetch(&self.discovery).await {
            Ok(doc) => {
                let doc = Arc::new(doc);
                DISCOVERY.set(self.discovery.clone(), doc.clone(), DISCOVERY_TTL);
                Ok(doc)
            }
            Err(FetchError::Transport(e)) => Err(format!(
                "accessing discovery url ({}) failed: {e}",
                self.discovery
            )),
            Err(e) => Err(format!(
                "could not decode JSON from Discovery data: {}",
                e.text("discovery url", &self.discovery)
            )),
        }
    }

    /// The key of the provider's JWKS for `kid`; refetches the JWKS once
    /// when the cached one does not have it.
    async fn jwk(&self, kid: Option<&Value>) -> Result<DecodingKey, String> {
        let doc = self.discovery().await?;
        let Some(url) = doc["jwks_uri"].as_str().filter(|u| !u.is_empty()) else {
            return Err("opts.discovery.jwks_uri is not present or not a string".into());
        };
        let mut err = String::new();
        for force in [false, true] {
            let jwks = match JWKS.get(url).filter(|_| !force) {
                Some(jwks) => jwks,
                None => {
                    let jwks =
                        Arc::new(self.fetch(url).await.map_err(|e| e.text("jwks url", url))?);
                    JWKS.set(url.to_string(), jwks.clone(), self.jwk_expires_in);
                    jwks
                }
            };
            match pick_jwk(&jwks, kid) {
                Ok(jwk) => return jwk_key(jwk),
                Err(e) => err = e,
            }
        }
        Err(err)
    }
}

/// lua-resty-openidc's get_jwk: RSA signing keys, by `kid`.
fn pick_jwk<'a>(jwks: &'a Value, kid: Option<&Value>) -> Result<&'a Value, String> {
    let keys: Vec<&Value> = match &jwks["keys"] {
        Value::Array(a) => a.iter().collect(),
        Value::Object(o) => o.values().collect(),
        _ => Vec::new(),
    };
    let rsa: Vec<&Value> = keys
        .into_iter()
        .filter(|k| k["kty"] == "RSA" && (k["use"].is_null() || k["use"] == "sig"))
        .collect();
    match kid {
        None => match rsa.as_slice() {
            [only] => Ok(only),
            _ => Err("JWT doesn't specify kid but the keystore contains multiple RSA keys".into()),
        },
        Some(kid) => rsa
            .into_iter()
            .find(|k| &k["kid"] == kid)
            .ok_or_else(|| format!("RSA key with id {} not found", lua_text(kid))),
    }
}

fn jwk_key(jwk: &Value) -> Result<DecodingKey, String> {
    if let Some(first) = jwk["x5c"]
        .as_array()
        .and_then(|a| a.first())
        .and_then(Value::as_str)
    {
        return base64::engine::general_purpose::STANDARD
            .decode(first)
            .ok()
            .and_then(|der| openssl::x509::X509::from_der(&der).ok())
            .and_then(|cert| cert_key(&cert))
            .ok_or_else(|| "Decode secret is not a valid cert/public key".into());
    }
    match (jwk["n"].as_str(), jwk["e"].as_str()) {
        (Some(n), Some(e)) => DecodingKey::from_rsa_components(n, e)
            .map_err(|_| "Decode secret is not a valid cert/public key".into()),
        _ => Err(format!("don't know how to create RSA key/cert for {jwk}")),
    }
}

/// The token in the Authorization header, as lua-resty-openidc reads it.
fn openidc_token(req: &RequestInfo) -> Result<String, String> {
    let Some(header) = req.header("authorization").map(str::trim) else {
        return Err("no Authorization header found".into());
    };
    match header.split_once(' ') {
        Some((scheme, token)) if scheme.eq_ignore_ascii_case("bearer") => {
            if token.is_empty() {
                Err("no Bearer access token value found".into())
            } else {
                Ok(token.to_string())
            }
        }
        _ => Err("no Bearer authorization header value found".into()),
    }
}

/// A parsed JWT: header, payload and the signed parts.
struct Jwt {
    header: Value,
    payload: Value,
    signing_input: String,
    signature: String,
}

/// lua-resty-jwt's load_jwt; errors are its reasons.
fn load_jwt(token: &str) -> Result<Jwt, String> {
    let parts: Vec<&str> = token.split('.').filter(|p| !p.is_empty()).collect();
    let json = |part: &str| -> Option<Value> {
        serde_json::from_slice::<Value>(&unb64url(part)?)
            .ok()
            .filter(Value::is_object)
    };
    match parts.as_slice() {
        [h, p, s] => {
            if unb64url(h).is_none() {
                return Err(format!("invalid header: {h}"));
            }
            let header = json(h).ok_or("invalid jwt string")?;
            if unb64url(p).is_none() {
                return Err(format!("invalid payload: {p}"));
            }
            let payload = json(p).ok_or("invalid jwt string")?;
            Ok(Jwt {
                header,
                payload,
                signing_input: format!("{h}.{p}"),
                signature: s.to_string(),
            })
        }
        [h, ..] if parts.len() == 4 || parts.len() == 5 => {
            let header = json(h).ok_or_else(|| format!("invalid header: {h}"))?;
            match header["alg"].as_str() {
                Some("dir" | "RSA-OAEP-256") => Err("JWE tokens are not supported".into()),
                _ => Err(format!("invalid algorithm: {}", lua_text(&header["alg"]))),
            }
        }
        _ => Err("invalid jwt string".into()),
    }
}

/// An unsigned (`alg: none`) JWT, as openidc_load_jwt_none_alg finds one.
fn none_alg(token: &str) -> Option<Value> {
    let rest = token.strip_suffix('.')?;
    let (h, p) = rest.rsplit_once('.')?;
    if h.is_empty() || p.is_empty() {
        return None;
    }
    let json = |part: &str| serde_json::from_slice::<Value>(&unb64url(part)?).ok();
    let header = json(h)?;
    let payload = json(p)?;
    (header["alg"] == "none").then_some(payload)
}

impl OpenidConnect {
    /// lua-resty-openidc's jwt_verify with the `valid_issuers` claim spec.
    async fn verify_jwt(
        &self,
        public_key: Option<&Result<DecodingKey, &'static str>>,
        token: &str,
        valid_issuers: &[String],
    ) -> Result<Value, String> {
        let payload = self
            .verify_jwt_crypto(public_key, token, valid_issuers)
            .await?;
        let exp = match &payload["exp"] {
            Value::Number(n) => n.as_f64(),
            Value::String(s) => s.trim().parse::<f64>().ok(),
            _ => None,
        };
        if exp.is_some_and(|exp| exp + (self.iat_slack as f64) < now() as f64) {
            return Err("JWT expired".into());
        }
        Ok(payload)
    }

    async fn verify_jwt_crypto(
        &self,
        public_key: Option<&Result<DecodingKey, &'static str>>,
        token: &str,
        valid_issuers: &[String],
    ) -> Result<Value, String> {
        if let Some(payload) = none_alg(token) {
            if self.accept_none_alg {
                return Ok(payload);
            }
            return Err("token uses \"none\" alg but accept_none_alg is not enabled".into());
        }
        let jwt = load_jwt(token).map_err(|e| format!("invalid jwt: {e}"))?;
        let alg = &jwt.header["alg"];
        if let Some(expected) = &self.expected_alg {
            if !alg.is_null() && alg != expected.as_str() {
                let shown = alg.as_str().unwrap_or("no algorithm at all");
                return Err(format!(
                    "token is signed by unexpected algorithm \"{shown}\""
                ));
            }
        }
        let alg = alg.as_str();
        // lua-resty-openidc finds a key for RS algorithms only
        let key: Option<Result<DecodingKey, &str>> = match (alg, public_key) {
            (Some(a), Some(pk)) if a.starts_with("RS") => Some(pk.clone()),
            (Some(a), None) if a.starts_with("RS") => {
                Some(Ok(self.jwk(jwt.header.get("kid")).await?))
            }
            _ => None,
        };
        let failed = |why: &str| format!("jwt signature verification failed: {why}");
        let iss = &jwt.payload["iss"];
        if iss.is_null() {
            return Err(failed("'iss' claim is required."));
        }
        if !valid_issuers.iter().any(|v| iss == v.as_str()) {
            return Err(failed(&format!(
                "Claim 'iss' ('{}') returned failure",
                lua_text(iss)
            )));
        }
        let algorithm = match alg {
            None => return Err(failed("No algorithm supplied")),
            Some("HS256" | "HS512") => {
                return Err(failed("invalid secret type (must be string or function)"))
            }
            Some("RS256") => Algorithm::RS256,
            Some("RS512") => Algorithm::RS512,
            Some("ES256" | "ES512") => return Err(failed("No trusted certs loaded")),
            Some(other) => return Err(failed(&format!("Unsupported algorithm {other}"))),
        };
        let key = match key {
            None => return Err(failed("No trusted certs loaded")),
            Some(Err(e)) => return Err(failed(e)),
            Some(Ok(k)) => k,
        };
        if unb64url(&jwt.signature).is_none() {
            return Err(failed("Wrongly encoded signature"));
        }
        match jsonwebtoken::crypto::verify(
            &jwt.signature,
            jwt.signing_input.as_bytes(),
            &key,
            algorithm,
        ) {
            Ok(true) => Ok(jwt.payload),
            _ => Err(failed("Verification failed")),
        }
    }

    /// lua-resty-openidc's introspect; refusals carry the status APISIX
    /// answers.
    async fn introspect(
        &self,
        req: &RequestInfo<'_>,
        endpoint: Option<&str>,
        post_credentials: bool,
        addon_headers: &[String],
    ) -> Result<Arc<Value>, Refusal> {
        let token = openidc_token(req).map_err(|_| Refusal::status(401))?;
        let endpoint = match endpoint {
            Some(e) => e.to_string(),
            None => {
                let doc = self.discovery().await.map_err(|_| Refusal::status(503))?;
                doc["introspection_endpoint"]
                    .as_str()
                    .map(str::to_string)
                    .ok_or_else(|| Refusal::status(500))?
            }
        };
        let key = format!(
            "{endpoint},{},{}:{token}",
            self.client_id,
            if self.client_secret.is_some() {
                "secret"
            } else {
                "no-client_secret"
            }
        );
        if let Some(cached) = INTROSPECTION.get(&key) {
            return Ok(cached);
        }
        let mut body = format!("token={}", escape_uri(&token));
        let mut call = self
            .client
            .post(&endpoint)
            .header("content-type", "application/x-www-form-urlencoded");
        let secret = self.client_secret.as_deref().unwrap_or("");
        if post_credentials {
            body.push_str(&format!("&client_id={}", escape_uri(&self.client_id)));
            if self.client_secret.is_some() {
                body.push_str(&format!("&client_secret={}", escape_uri(secret)));
            }
        } else {
            let pair = format!("{}:{}", escape_uri(&self.client_id), escape_uri(secret));
            call = call.header(
                "authorization",
                format!(
                    "Basic {}",
                    base64::engine::general_purpose::STANDARD.encode(pair)
                ),
            );
        }
        for name in addon_headers {
            if let Some(v) = req.header(name) {
                call = call.header(name.as_str(), v);
            }
        }
        let res = call.body(body).send().await.map_err(|e| {
            log::error!("{NAME}: accessing introspection endpoint ({endpoint}) failed: {e}");
            Refusal::status(503)
        })?;
        let status = res.status().as_u16();
        let text = res.text().await.map_err(|_| Refusal::status(503))?;
        if status != 200 {
            log::error!("{NAME}: introspection answered {status}: {text}");
            return Err(Refusal::status(503));
        }
        let json: Value = serde_json::from_str(&text).map_err(|_| Refusal::status(503))?;
        match json["active"] {
            Value::Bool(true) => {}
            Value::Bool(false) => return Err(Refusal::invalid_token("invalid token")),
            _ => return Err(Refusal::status(503)),
        }
        let json = Arc::new(json);
        let expiry = &json[self.introspection_expiry_claim.as_str()];
        if let Some(at) = expiry.as_f64() {
            let mut ttl = if self.introspection_expiry_claim == "exp" {
                at - now() as f64
            } else {
                at
            };
            if self.introspection_interval > 0 {
                ttl = ttl.min(self.introspection_interval as f64);
            }
            if ttl >= 1.0 {
                INTROSPECTION.set(key, json.clone(), Duration::from_secs_f64(ttl));
            }
        }
        Ok(json)
    }

    /// The claims of the request's valid token, and the token.
    async fn validate(
        &self,
        req: &RequestInfo<'_>,
        x_access_token: Option<&str>,
    ) -> Result<(Value, String), Refusal> {
        // the token APISIX passes on (the provider check reads its own)
        let token = match req.header("authorization").map(str::trim) {
            Some(auth) => match auth.split_once(' ') {
                None => return Err(Refusal::status(400)),
                Some((scheme, token)) if scheme.eq_ignore_ascii_case("bearer") => {
                    Some(token.to_string())
                }
                Some(_) => None,
            },
            None => x_access_token.map(str::to_string),
        };
        let Some(token) = token else {
            return Err(Refusal::no_token());
        };
        match &self.check {
            Check::Jwt(public_key) => {
                let valid_issuers = match &self.valid_issuers {
                    Some(v) => v.clone(),
                    None => match self.discovery().await {
                        Ok(doc) => doc["issuer"]
                            .as_str()
                            .map(str::to_string)
                            .into_iter()
                            .collect(),
                        Err(e) => {
                            log::error!("{NAME}: OIDC access discovery url failed : {e}");
                            return Err(Refusal::invalid_token("issuer validation unavailable"));
                        }
                    },
                };
                if valid_issuers.is_empty() {
                    // lua-resty-jwt cannot build a validator for no issuer
                    return Err(Refusal::status(500));
                }
                let own = openidc_token(req).map_err(Refusal::invalid_token)?;
                let claims = self
                    .verify_jwt(public_key.as_ref(), &own, &valid_issuers)
                    .await
                    .map_err(Refusal::invalid_token)?;
                Ok((claims, token))
            }
            Check::Introspect {
                endpoint,
                post_credentials,
                addon_headers,
            } => {
                let claims = self
                    .introspect(req, endpoint.as_deref(), *post_credentials, addon_headers)
                    .await?;
                if let Some(valid) = &self.valid_issuers {
                    if !claims["iss"]
                        .as_str()
                        .is_some_and(|i| valid.iter().any(|v| v == i))
                    {
                        return Err(Refusal::invalid_token("issuer validation failed"));
                    }
                }
                Ok(((*claims).clone(), token))
            }
        }
    }

    fn refuse(&self, r: Refusal) -> Outcome {
        let mut reply = Reply::status_page(r.status);
        if r.realm || r.description.is_some() {
            let mut v = format!("Bearer realm=\"{}\"", self.realm);
            if let Some(d) = &r.description {
                v.push_str(&format!(
                    ", error=\"invalid_token\", error_description=\"{d}\""
                ));
            }
            reply = reply.with_header("WWW-Authenticate", v);
        }
        Outcome::Reply(reply)
    }

    /// The checks on a valid token's claims; `Some` is the answer.
    fn check_claims(&self, claims: &mut Value) -> Option<Outcome> {
        let forbid = |error: String| {
            Some(Outcome::Reply(Reply {
                status: 403,
                headers: vec![("content-type".into(), "text/plain".into())],
                body: serde_json::json!({ "error": error }).to_string(),
            }))
        };
        if let Some(required) = &self.required_scopes {
            let granted: Vec<&str> = claims["scope"]
                .as_str()
                .map(|s| s.split_whitespace().collect())
                .unwrap_or_default();
            if !required.iter().all(|s| granted.contains(&s.as_str())) {
                return forbid(format!(
                    "required scopes {} not present",
                    required.join(", ")
                ));
            }
        }
        if let Some(aud) = &self.audience {
            let value = &claims[aud.claim.as_str()];
            let absent = matches!(value, Value::Null | Value::Bool(false));
            if (aud.required || aud.match_with_client_id) && absent {
                return forbid("required audience claim not present".into());
            }
            if aud.match_with_client_id {
                let id = self.client_id.as_str();
                let matched = match value {
                    Value::Array(list) => list.iter().any(|v| v == id),
                    Value::Object(_) => false,
                    v => v == id,
                };
                if !matched {
                    return forbid("mismatched audience".into());
                }
            }
        }
        if let Some(schema) = &self.claim_schema {
            if let Err(e) = schema.validate(claims) {
                log::error!("{NAME}: OIDC claim validation failed: {e}");
                return Some(self.refuse(Refusal::invalid_token(e)));
            }
        }
        None
    }

    async fn run(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let x_access_token = req.header("x-access-token");
        for h in OUTPUT_HEADERS {
            ctx.set_request_header(h, &[]);
        }
        let mut claims = None;
        let out = match self.validate(req, x_access_token).await {
            Err(r) => self.refuse(r),
            Ok((mut found, token)) => match self.check_claims(&mut found) {
                Some(out) => out,
                None => {
                    if self.set_access_token_header {
                        if self.access_token_in_authorization_header {
                            ctx.set_request_header("Authorization", &[format!("Bearer {token}")]);
                        } else {
                            ctx.set_request_header("X-Access-Token", &[token]);
                        }
                    }
                    if self.set_userinfo_header {
                        let info =
                            base64::engine::general_purpose::STANDARD.encode(found.to_string());
                        ctx.set_request_header("X-Userinfo", &[info]);
                    }
                    claims = Some(found);
                    Outcome::Continue
                }
            },
        };
        // on every outcome, so spoofed values never reach the upstream
        for h in &self.upstream_headers {
            let value = claims
                .as_ref()
                .and_then(|c| {
                    h.path
                        .iter()
                        .try_fold(c, |v, k| v.as_object().and_then(|o| o.get(k)))
                })
                .and_then(serialize_claim);
            ctx.set_request_header(&h.header, &value.into_iter().collect::<Vec<_>>());
        }
        out
    }
}

impl Plugin for OpenidConnect {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2599
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // Runs through access_io.
        Outcome::Reply(Reply::status_page(500))
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(self.run(req, ctx))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req, Seen};
    use jsonwebtoken::{encode, EncodingKey, Header};
    use serde_json::json;

    const RSA_PRIVATE: &str = include_str!("../../../tests/fixtures/jwt-rs256-test.key");
    const RSA_PUBLIC: &str = include_str!("../../../tests/fixtures/jwt-rs256-test.pub");
    /// The modulus of the fixture key, for the provider's JWKS.
    const RSA_N: &str = "vUXBDiPMFAQe6_9BwNJxGTK_jFlFxKuiXe5JPAO4UDN1uuGgyyY7lQEGhRLTnB7lCW1Bb0bJqQQpmANGknthr1XFeyBmRdHz5auPpXQ4t0C4i_JrAt_-JdGtHwlBbEylmxjGrc5OC-zuQ_SGANsq4-y5s63Oj1QMA2rlv8BUMeba6Bl6TD_6W6xpV0IVkJbsmjY73kPE4lXJ_8KDTERrogyDvfjxbqKyieYE300IsvEPGYg2x-IsylCX59hA770tPty4rxxJmRBRARS2a1gZMHKSYKT6EaD_2s8HY5hCxyGE3_n9jaZFjaWV0RGjYXrktU1X_4w1vAh3sLcqN6dSjQ";
    const ISS: &str = "https://idp.example";

    fn claims() -> Value {
        json!({"iss": ISS, "sub": "u1", "aud": "fuse-client", "scope": "read write",
               "email": "ann@example.com", "realm_access": {"roles": ["admin", "dev"]},
               "n": 42, "flag": true, "empty": [], "exp": now() + 3600})
    }

    fn sign(claims: &Value, kid: Option<&str>) -> String {
        let mut h = Header::new(Algorithm::RS256);
        h.kid = kid.map(str::to_string);
        encode(
            &h,
            claims,
            &EncodingKey::from_rsa_pem(RSA_PRIVATE.as_bytes()).unwrap(),
        )
        .unwrap()
    }

    fn b64u(s: &str) -> String {
        base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(s)
    }

    /// A provider: discovery at /disc, JWKS (k1: the fixture key, k2:
    /// another) and introspection answering by the token's prefix.
    fn idp() -> (String, Seen) {
        http_server(|raw| {
            let host = raw
                .lines()
                .find_map(|l| {
                    l.strip_prefix("host: ")
                        .or_else(|| l.strip_prefix("Host: "))
                })
                .unwrap_or("")
                .trim()
                .to_string();
            let path = raw.split(' ').nth(1).unwrap_or("");
            let ok = |v: Value| {
                http_response(200, &[("content-type", "application/json")], &v.to_string())
            };
            match path {
                "/disc" => ok(
                    json!({"issuer": ISS, "jwks_uri": format!("http://{host}/jwks"),
                    "introspection_endpoint": format!("http://{host}/introspect")}),
                ),
                "/jwks" => ok(json!({"keys": [
                    {"kty": "RSA", "kid": "k1", "use": "sig", "e": "AQAB", "n": RSA_N},
                    {"kty": "RSA", "kid": "k2", "e": "AQAB", "n": RSA_N},
                    {"kty": "EC", "kid": "k3"}]})),
                "/introspect" => {
                    let body = raw.split("\r\n\r\n").nth(1).unwrap_or("");
                    let token = body
                        .split('&')
                        .find_map(|kv| kv.strip_prefix("token="))
                        .unwrap_or("");
                    let mut c = claims();
                    c["active"] = json!(true);
                    match token.split('-').next().unwrap() {
                        "inactive" => ok(json!({"active": false})),
                        "boom" => http_response(500, &[], "boom"),
                        "notjson" => http_response(200, &[], "hello"),
                        "noactive" => ok(json!({"sub": "u1"})),
                        "eviliss" => {
                            c["iss"] = json!("https://evil.example");
                            ok(c)
                        }
                        _ => ok(c),
                    }
                }
                _ => http_response(404, &[], "not found"),
            }
        })
    }

    fn plugin(conf: Value) -> OpenidConnect {
        OpenidConnect::from_conf(&conf).unwrap()
    }

    fn jwks_conf(addr: &str) -> Value {
        json!({"client_id": "fuse-client", "discovery": format!("http://{addr}/disc"),
               "bearer_only": true, "use_jwks": true,
               "upstream_headers": [{"header": "X-Sub", "path": ["sub"]},
                   {"header": "X-Roles", "path": ["realm_access", "roles"]},
                   {"header": "X-N", "path": ["n"]}, {"header": "X-Flag", "path": ["flag"]},
                   {"header": "X-Empty", "path": ["empty"]},
                   {"header": "X-Missing", "path": ["nope", "x"]}]})
    }

    fn run(p: &OpenidConnect, req: Req) -> (Outcome, PluginCtx) {
        let mut ctx = PluginCtx::default();
        let out = block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
        (out, ctx)
    }

    fn bearer(token: &str) -> Req {
        Req::get("/").header("authorization", &format!("Bearer {token}"))
    }

    fn set(ctx: &PluginCtx, name: &str) -> Option<String> {
        ctx.set_headers
            .iter()
            .rev()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.clone())
    }

    /// Status and WWW-Authenticate of a refusal.
    fn refused(out: Outcome) -> (u16, Option<String>) {
        match out {
            Outcome::Reply(r) => {
                let www = r
                    .headers
                    .iter()
                    .find(|(k, _)| k == "WWW-Authenticate")
                    .map(|(_, v)| v.clone());
                (r.status, www)
            }
            Outcome::Continue => panic!("expected a refusal"),
        }
    }

    fn invalid(why: &str) -> (u16, Option<String>) {
        (
            401,
            Some(format!(
                "Bearer realm=\"apisix\", error=\"invalid_token\", error_description=\"{why}\""
            )),
        )
    }

    #[test]
    fn a_valid_jwt_goes_upstream_with_its_claims() {
        let (addr, _) = idp();
        let p = plugin(jwks_conf(&addr));
        let c = claims();
        let token = sign(&c, Some("k1"));
        let req = bearer(&token)
            .header("x-userinfo", "spoof")
            .header("x-id-token", "spoof")
            .header("x-sub", "admin");
        let (out, ctx) = run(&p, req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(set(&ctx, "X-Access-Token").as_deref(), Some(token.as_str()));
        let info = base64::engine::general_purpose::STANDARD
            .decode(set(&ctx, "X-Userinfo").unwrap())
            .unwrap();
        assert_eq!(serde_json::from_slice::<Value>(&info).unwrap(), c);
        assert_eq!(set(&ctx, "X-Sub").as_deref(), Some("u1"));
        assert_eq!(
            set(&ctx, "X-Roles").as_deref(),
            Some("WyJhZG1pbiIsImRldiJd")
        );
        assert_eq!(set(&ctx, "X-N").as_deref(), Some("42"));
        assert_eq!(set(&ctx, "X-Flag").as_deref(), Some("true"));
        assert_eq!(set(&ctx, "X-Empty").as_deref(), Some("e30="));
        for h in [
            "X-ID-Token",
            "X-Refresh-Token",
            "X-Raw-ID-Token",
            "X-Missing",
        ] {
            assert!(ctx.remove_headers.iter().any(|r| r == h), "{h} not cleared");
        }
    }

    #[test]
    fn requests_without_a_bearer_token_are_refused() {
        let (addr, _) = idp();
        let p = plugin(jwks_conf(&addr));
        let realm = (401, Some("Bearer realm=\"apisix\"".to_string()));
        assert_eq!(refused(run(&p, Req::get("/")).0), realm);
        let basic = Req::get("/").header("authorization", "Basic YTpi");
        assert_eq!(refused(run(&p, basic).0), realm);
        let bare = Req::get("/").header("authorization", "Bearer");
        assert_eq!(refused(run(&p, bare).0), (400, None));
        // X-Access-Token counts as a token, but the provider check reads
        // the Authorization header only
        let token = sign(&claims(), Some("k1"));
        let (out, ctx) = run(&p, Req::get("/").header("x-access-token", &token));
        assert_eq!(refused(out), invalid("no Authorization header found"));
        // spoofed upstream headers are cleared on refusals too
        assert!(ctx.remove_headers.iter().any(|r| r == "X-Sub"));
    }

    #[test]
    fn jwt_problems_are_named_in_www_authenticate() {
        let (addr, _) = idp();
        let p = plugin(jwks_conf(&addr));
        let failed = |why: &str| invalid(&format!("jwt signature verification failed: {why}"));
        let with = |patch: Value| {
            let mut c = claims();
            for (k, v) in patch.as_object().unwrap() {
                if v.is_null() {
                    c.as_object_mut().unwrap().remove(k);
                } else {
                    c[k] = v.clone();
                }
            }
            c
        };
        let check = |token: String| refused(run(&p, bearer(&token)).0);
        assert_eq!(
            check(sign(&with(json!({"exp": now() - 1000})), Some("k1"))),
            invalid("JWT expired")
        );
        assert_eq!(
            check(sign(
                &with(json!({"iss": "https://evil.example"})),
                Some("k1")
            )),
            failed("Claim 'iss' ('https://evil.example') returned failure")
        );
        assert_eq!(
            check(sign(&with(json!({"iss": null})), Some("k1"))),
            failed("'iss' claim is required.")
        );
        assert_eq!(
            check(sign(&claims(), Some("k9"))),
            invalid("RSA key with id k9 not found")
        );
        assert_eq!(
            check(sign(&claims(), None)),
            invalid("JWT doesn't specify kid but the keystore contains multiple RSA keys")
        );
        assert_eq!(
            check("abc".into()),
            invalid("invalid jwt: invalid jwt string")
        );
        assert_eq!(
            check("a.b.c".into()),
            invalid("invalid jwt: invalid header: a")
        );
        // a character inside the signature: the last one only carries 2 bits
        let mut tampered = sign(&claims(), Some("k1"));
        let at = tampered.rfind('.').unwrap() + 10;
        let flipped = if &tampered[at..=at] == "A" { "B" } else { "A" };
        tampered.replace_range(at..=at, flipped);
        assert_eq!(check(tampered), failed("Verification failed"));
        let hs = encode(
            &Header::new(Algorithm::HS256),
            &claims(),
            &EncodingKey::from_secret(b"s"),
        )
        .unwrap();
        assert_eq!(
            check(hs),
            failed("invalid secret type (must be string or function)")
        );
        let none = format!(
            "{}.{}.",
            b64u(r#"{"alg":"none"}"#),
            b64u(&claims().to_string())
        );
        assert_eq!(
            check(none),
            invalid("token uses \"none\" alg but accept_none_alg is not enabled")
        );
        // within iat_slack, and nbf not checked (as APISIX)
        for c in [
            with(json!({"exp": now() - 30})),
            with(json!({"nbf": now() + 1000})),
        ] {
            assert_eq!(run(&p, bearer(&sign(&c, Some("k1")))).0, Outcome::Continue);
        }
    }

    #[test]
    fn a_public_key_needs_no_provider() {
        let p = plugin(
            json!({"client_id": "c", "discovery": "http://127.0.0.1:1/disc",
            "bearer_only": true, "public_key": RSA_PUBLIC, "realm": "fuse",
            "access_token_in_authorization_header": true, "set_userinfo_header": false,
            "claim_validator": {"issuer": {"valid_issuers": [ISS]}}}),
        );
        let token = sign(&claims(), None);
        let (out, ctx) = run(&p, bearer(&token));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(set(&ctx, "Authorization"), Some(format!("Bearer {token}")));
        assert_eq!(set(&ctx, "X-Userinfo"), None);
        assert_eq!(set(&ctx, "X-Access-Token"), None);
        assert_eq!(
            refused(run(&p, Req::get("/")).0),
            (401, Some("Bearer realm=\"fuse\"".into()))
        );
    }

    #[test]
    fn issuers_unknown_without_discovery_fail_closed() {
        let mut conf = jwks_conf("127.0.0.1:1");
        conf["discovery"] = json!("http://127.0.0.1:1/disc");
        let p = plugin(conf);
        let (out, _) = run(&p, bearer(&sign(&claims(), Some("k1"))));
        assert_eq!(refused(out), invalid("issuer validation unavailable"));
    }

    #[test]
    fn scopes_audience_and_claim_schema_are_checked() {
        let (addr, _) = idp();
        let token = sign(&claims(), Some("k1"));
        let body = |out: Outcome| match out {
            Outcome::Reply(r) => (r.status, r.body),
            Outcome::Continue => panic!("expected a reply"),
        };
        let mut conf = jwks_conf(&addr);
        conf["required_scopes"] = json!(["read", "admin"]);
        assert_eq!(
            body(run(&plugin(conf), bearer(&token)).0),
            (
                403,
                r#"{"error":"required scopes read, admin not present"}"#.into()
            )
        );
        let mut conf = jwks_conf(&addr);
        conf["claim_validator"] = json!({"audience": {"match_with_client_id": true}});
        let p = plugin(conf);
        assert_eq!(run(&p, bearer(&token)).0, Outcome::Continue);
        let mut c = claims();
        c["aud"] = json!(["x", "fuse-client"]);
        assert_eq!(run(&p, bearer(&sign(&c, Some("k1")))).0, Outcome::Continue);
        c["aud"] = json!("x");
        assert_eq!(
            body(run(&p, bearer(&sign(&c, Some("k1")))).0),
            (403, r#"{"error":"mismatched audience"}"#.into())
        );
        c.as_object_mut().unwrap().remove("aud");
        assert_eq!(
            body(run(&p, bearer(&sign(&c, Some("k1")))).0),
            (
                403,
                r#"{"error":"required audience claim not present"}"#.into()
            )
        );
        let mut conf = jwks_conf(&addr);
        conf["claim_schema"] = json!({"type": "object", "required": ["email"]});
        let p = plugin(conf);
        assert_eq!(run(&p, bearer(&token)).0, Outcome::Continue);
        let mut c = claims();
        c.as_object_mut().unwrap().remove("email");
        assert_eq!(
            refused(run(&p, bearer(&sign(&c, Some("k1")))).0),
            invalid("property \"email\" is required")
        );
    }

    fn intro_conf(addr: &str) -> Value {
        json!({"client_id": "fuse-client", "client_secret": "s3cr:t/",
               "discovery": format!("http://{addr}/disc"), "bearer_only": true,
               "introspection_endpoint": format!("http://{addr}/introspect"),
               "introspection_addon_headers": ["X-Tenant"]})
    }

    #[test]
    fn the_introspection_endpoint_decides_and_is_cached() {
        let (addr, seen) = idp();
        let p = plugin(intro_conf(&addr));
        let token = format!("active-{}", now());
        let (out, ctx) = run(&p, bearer(&token).header("x-tenant", "t1"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(set(&ctx, "X-Access-Token"), Some(token.clone()));
        {
            let seen = seen.lock().unwrap();
            let raw = seen.last().unwrap().to_ascii_lowercase();
            assert!(raw.starts_with("post /introspect "));
            // escaped as ngx.escape_uri does
            assert!(
                raw.contains("authorization: basic znvzzs1jbgllbnq6cznjciuzqxqlmky="),
                "{raw}"
            );
            assert!(raw.contains("content-type: application/x-www-form-urlencoded"));
            assert!(raw.contains("x-tenant: t1"));
            assert!(raw.ends_with(&format!("token={token}")));
        }
        let calls = seen.lock().unwrap().len();
        assert_eq!(run(&p, bearer(&token)).0, Outcome::Continue);
        assert_eq!(
            seen.lock().unwrap().len(),
            calls,
            "the answer is cached until exp"
        );
        let check = |t: &str| refused(run(&p, bearer(&format!("{t}-{}", now()))).0);
        assert_eq!(check("inactive"), invalid("invalid token"));
        assert_eq!(check("boom"), (503, None));
        assert_eq!(check("notjson"), (503, None));
        assert_eq!(check("noactive"), (503, None));
        assert_eq!(
            refused(run(&p, Req::get("/").header("x-access-token", "active-x")).0),
            (401, None)
        );
    }

    #[test]
    fn introspection_checks_issuers_and_can_post_credentials() {
        let (addr, seen) = idp();
        let mut conf = intro_conf(&addr);
        conf["claim_validator"] = json!({"issuer": {"valid_issuers": [ISS]}});
        conf["introspection_endpoint_auth_method"] = json!("client_secret_post");
        let p = plugin(conf);
        assert_eq!(
            run(&p, bearer(&format!("active-p{}", now()))).0,
            Outcome::Continue
        );
        let raw = seen.lock().unwrap().last().unwrap().clone();
        assert!(!raw.to_ascii_lowercase().contains("authorization:"));
        assert!(
            raw.ends_with("&client_id=fuse-client&client_secret=s3cr%3At%2F"),
            "{raw}"
        );
        assert_eq!(
            refused(run(&p, bearer(&format!("eviliss-{}", now()))).0),
            invalid("issuer validation failed")
        );
        let mut conf = intro_conf(&addr);
        conf["introspection_endpoint"] = json!("http://127.0.0.1:1/introspect");
        assert_eq!(
            refused(run(&plugin(conf), bearer("active-down")).0),
            (503, None)
        );
        // the endpoint comes from discovery when not configured
        let mut conf = intro_conf(&addr);
        conf.as_object_mut()
            .unwrap()
            .remove("introspection_endpoint");
        assert_eq!(
            run(&plugin(conf), bearer("active-disc")).0,
            Outcome::Continue
        );
    }

    #[test]
    fn unsupported_or_incomplete_configurations_are_refused() {
        let base = json!({"client_id": "c", "discovery": "http://idp/disc", "bearer_only": true});
        let with = |patch: Value| {
            let mut c = base.clone();
            for (k, v) in patch.as_object().unwrap() {
                c[k] = v.clone();
            }
            OpenidConnect::from_conf(&c).err()
        };
        assert!(matches!(
            with(json!({"bearer_only": false, "client_secret": "s"})),
            Some(BuildError::Unsupported(_))
        ));
        assert!(matches!(
            with(json!({"client_secret": "s", "proxy_opts": {}})),
            Some(BuildError::Unsupported(_))
        ));
        assert!(matches!(
            with(json!({"introspection_endpoint_auth_method": "private_key_jwt"})),
            Some(BuildError::Unsupported(_))
        ));
        assert!(
            matches!(with(json!({})), Some(BuildError::Invalid(_))),
            "client_secret required"
        );
        assert_eq!(with(json!({"use_jwks": true})), None);
        assert!(matches!(
            with(json!({"use_jwks": true, "claim_schema": {"type": 5}})),
            Some(BuildError::Invalid(_))
        ));
        assert!(matches!(
            with(
                json!({"use_jwks": true, "upstream_headers": [{"header": "a b", "path": ["sub"]}]})
            ),
            Some(BuildError::Invalid(_))
        ));
    }
}
