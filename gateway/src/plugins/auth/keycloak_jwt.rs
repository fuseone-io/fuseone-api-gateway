//! `keycloak-jwt`: FuseOne's own. Keycloak access tokens as credentials,
//! after Gravitee's JWT plan.
//!
//! The token (`Authorization: Bearer`, else the `access_token` query
//! argument) is verified with the realm's keys: the JWKS its discovery
//! document names (`issuer` is the realm URL), a `jwks_uri`, or a
//! `public_key`. Then:
//! - `iss` must be the realm, `aud` one of `audience` when given, `exp` and
//!   `nbf` hold (with `clock_skew`), and `typ` one of `token_types`
//!   (`Bearer`: Keycloak's ID and refresh tokens are refused);
//! - the client claim (`client_id_claim`, by default `azp`, else `aud`, else
//!   `client_id`, as Gravitee reads it) names the consumer whose credential
//!   is `{"client_id": ...}`;
//! - `required_realm_roles` (`realm_access.roles`), `required_client_roles`
//!   (`resource_access.<client>.roles`) and `required_scopes` (`scope`) must
//!   all be held, else 403;
//! - `claims_to_headers` sends claims upstream (the client's headers of the
//!   same names are replaced or removed), and `propagate_auth_header: false`
//!   keeps the token from the upstream.

use crate::plugins::auth;
use crate::plugins::integration::api_composition::describe;
use crate::plugins::{
    invalid, parse, BuildError, Consumer, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply,
    RequestInfo,
};
use jsonwebtoken::jwk::{AlgorithmParameters, Jwk};
use jsonwebtoken::{Algorithm, DecodingKey, Validation};
use serde::Deserialize;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::str::FromStr;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

const NAME: &str = "keycloak-jwt";
/// An unknown `kid` refetches the JWKS at most this often.
const REFETCH_INTERVAL: Duration = Duration::from_secs(10);

fn yes() -> bool {
    true
}

#[derive(Deserialize)]
#[serde(untagged)]
enum OneOrMany {
    One(String),
    Many(Vec<String>),
}

impl OneOrMany {
    fn into_vec(self) -> Vec<String> {
        match self {
            OneOrMany::One(s) => vec![s],
            OneOrMany::Many(v) => v,
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Conf {
    issuer: Option<String>,
    jwks_uri: Option<String>,
    public_key: Option<String>,
    algorithms: Option<Vec<String>>,
    audience: Option<OneOrMany>,
    token_types: Option<Vec<String>>,
    #[serde(default)]
    clock_skew: i64,
    client_id_claim: Option<String>,
    #[serde(default = "yes")]
    consumer_required: bool,
    anonymous_consumer: Option<String>,
    #[serde(default)]
    required_realm_roles: Vec<String>,
    #[serde(default)]
    required_client_roles: HashMap<String, Vec<String>>,
    #[serde(default)]
    required_scopes: Vec<String>,
    #[serde(default)]
    claims_to_headers: Map<String, Value>,
    #[serde(default = "yes")]
    propagate_auth_header: bool,
    jwks_cache_ttl: Option<i64>,
    timeout: Option<i64>,
    #[serde(default = "yes")]
    ssl_verify: bool,
    realm: Option<String>,
}

enum Keys {
    /// The realm's JWKS, at this URL or the one its discovery document names.
    Jwks {
        url: Option<String>,
        ttl: Duration,
    },
    Given(Vec<DecodingKey>),
}

pub struct KeycloakJwt {
    issuer: Option<String>,
    discovery: Option<String>,
    keys: Keys,
    algorithms: Vec<Algorithm>,
    audience: Option<Vec<String>>,
    token_types: Vec<String>,
    clock_skew: u64,
    client_id_claim: Option<String>,
    consumer_required: bool,
    anonymous_consumer: Option<String>,
    required_realm_roles: Vec<String>,
    required_client_roles: Vec<(String, Vec<String>)>,
    required_scopes: Vec<String>,
    claims_to_headers: Vec<(String, Vec<String>)>,
    propagate_auth_header: bool,
    realm: String,
    client: reqwest::Client,
    /// The JWKS URL found by discovery.
    discovered: Mutex<Option<String>>,
}

/// The JWKS fetched per URL, shared by the routes of a realm.
struct JwksEntry {
    keys: Arc<Vec<Jwk>>,
    fetched: Instant,
}

fn jwks_cache() -> &'static Mutex<HashMap<String, JwksEntry>> {
    static CACHE: OnceLock<Mutex<HashMap<String, JwksEntry>>> = OnceLock::new();
    CACHE.get_or_init(Default::default)
}

/// Why a request is refused.
enum Failure {
    /// 401: the token is missing or not valid.
    Unauthenticated(&'static str),
    /// 503: the realm's keys cannot be had.
    Unavailable,
}

fn key_from_pem(pem: &str) -> Result<DecodingKey, BuildError> {
    let pem = pem.as_bytes();
    DecodingKey::from_rsa_pem(pem)
        .or_else(|_| DecodingKey::from_ec_pem(pem))
        .or_else(|_| DecodingKey::from_ed_pem(pem))
        .map_err(|_| invalid(NAME, "public_key is not a PEM public key"))
}

fn http_url(name: &str, url: &str) -> Result<(), BuildError> {
    match reqwest::Url::parse(url) {
        Ok(u) if matches!(u.scheme(), "http" | "https") && u.host().is_some() => Ok(()),
        _ => Err(invalid(NAME, format!("{name} must be an http(s) URL"))),
    }
}

/// A claim by dotted path (`realm_access.roles`).
fn claim<'a>(claims: &'a Value, path: &[String]) -> Option<&'a Value> {
    path.iter().try_fold(claims, |v, k| v.get(k))
}

fn strings(v: Option<&Value>) -> Vec<&str> {
    match v {
        Some(Value::Array(a)) => a.iter().filter_map(Value::as_str).collect(),
        Some(Value::String(s)) => vec![s.as_str()],
        _ => Vec::new(),
    }
}

/// A claim as header values: strings as they are, lists one value each
/// joined with commas, anything else as JSON.
fn header_value(v: &Value) -> Option<String> {
    match v {
        Value::Null => None,
        Value::String(s) => Some(s.clone()),
        Value::Array(a) => Some(
            a.iter()
                .map(|x| x.as_str().map_or_else(|| x.to_string(), str::to_string))
                .collect::<Vec<_>>()
                .join(","),
        ),
        other => Some(other.to_string()),
    }
}

impl KeycloakJwt {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let given = [c.jwks_uri.is_some(), c.public_key.is_some()];
        if given.iter().filter(|g| **g).count() > 1 {
            return Err(invalid(NAME, "set jwks_uri or public_key, not both"));
        }
        if c.issuer.is_none() && c.jwks_uri.is_none() && c.public_key.is_none() {
            return Err(invalid(
                NAME,
                "set issuer (the realm URL), jwks_uri or public_key",
            ));
        }
        let issuer = c.issuer.map(|i| i.trim_end_matches('/').to_string());
        if let Some(i) = &issuer {
            http_url("issuer", i)?;
        }
        if let Some(u) = &c.jwks_uri {
            http_url("jwks_uri", u)?;
        }
        let ttl = c.jwks_cache_ttl.unwrap_or(300);
        if ttl < 1 {
            return Err(invalid(NAME, "jwks_cache_ttl must be at least 1"));
        }
        let keys = match c.public_key {
            Some(pem) => Keys::Given(vec![key_from_pem(&pem)?]),
            None => Keys::Jwks {
                url: c.jwks_uri,
                ttl: Duration::from_secs(ttl as u64),
            },
        };
        let mut algorithms = Vec::new();
        for a in c.algorithms.unwrap_or_else(|| vec!["RS256".into()]) {
            let alg = Algorithm::from_str(&a)
                .map_err(|_| invalid(NAME, format!("unknown algorithm {a}")))?;
            if matches!(alg, Algorithm::HS256 | Algorithm::HS384 | Algorithm::HS512) {
                return Err(invalid(
                    NAME,
                    format!("{a}: only the realm's public keys are used"),
                ));
            }
            algorithms.push(alg);
        }
        if algorithms.is_empty() {
            return Err(invalid(NAME, "algorithms must not be empty"));
        }
        let timeout = c.timeout.unwrap_or(3000);
        if !(1..=60_000).contains(&timeout) {
            return Err(invalid(NAME, "timeout must be 1 to 60000 ms"));
        }
        if c.clock_skew < 0 {
            return Err(invalid(NAME, "clock_skew must not be negative"));
        }
        let mut claims_to_headers = Vec::new();
        for (header, path) in c.claims_to_headers {
            http::HeaderName::from_bytes(header.as_bytes())
                .map_err(|_| invalid(NAME, format!("invalid header name {header}")))?;
            let Some(path) = path.as_str().filter(|p| !p.is_empty()) else {
                return Err(invalid(
                    NAME,
                    format!("claims_to_headers.{header} must be a claim"),
                ));
            };
            claims_to_headers.push((header, path.split('.').map(str::to_string).collect()));
        }
        let mut required_client_roles: Vec<_> = c.required_client_roles.into_iter().collect();
        required_client_roles.sort();
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(KeycloakJwt {
            discovery: issuer
                .as_ref()
                .map(|i| format!("{i}/.well-known/openid-configuration")),
            issuer,
            keys,
            algorithms,
            audience: c.audience.map(OneOrMany::into_vec),
            token_types: c.token_types.unwrap_or_else(|| vec!["Bearer".into()]),
            clock_skew: c.clock_skew as u64,
            client_id_claim: c.client_id_claim,
            consumer_required: c.consumer_required,
            anonymous_consumer: c.anonymous_consumer,
            required_realm_roles: c.required_realm_roles,
            required_client_roles,
            required_scopes: c.required_scopes,
            claims_to_headers,
            propagate_auth_header: c.propagate_auth_header,
            realm: auth::realm(NAME, c.realm, "keycloak")?,
            client,
            discovered: Mutex::new(None),
        })
    }

    async fn get_json(&self, url: &str) -> Result<Value, String> {
        let res = self
            .client
            .get(url)
            .send()
            .await
            .map_err(|e| describe(&e))?;
        let status = res.status();
        let body = res.bytes().await.map_err(|e| describe(&e))?;
        if !status.is_success() {
            return Err(format!("{url} answered {status}"));
        }
        serde_json::from_slice(&body).map_err(|e| format!("{url}: {e}"))
    }

    async fn jwks_url(&self, configured: &Option<String>) -> Result<String, String> {
        if let Some(u) = configured {
            return Ok(u.clone());
        }
        if let Some(u) = self
            .discovered
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone()
        {
            return Ok(u);
        }
        let discovery = self
            .discovery
            .as_deref()
            .expect("issuer or jwks_uri is set");
        let doc = self.get_json(discovery).await?;
        let url = doc
            .get("jwks_uri")
            .and_then(Value::as_str)
            .ok_or_else(|| format!("{discovery} names no jwks_uri"))?
            .to_string();
        *self.discovered.lock().unwrap_or_else(|e| e.into_inner()) = Some(url.clone());
        Ok(url)
    }

    /// The realm's keys, fetched again when stale or, at most every
    /// [`REFETCH_INTERVAL`], when `kid` is not among them. A failed fetch
    /// keeps the keys fetched before.
    async fn jwks(
        &self,
        url: &str,
        ttl: Duration,
        kid: Option<&str>,
    ) -> Result<Arc<Vec<Jwk>>, String> {
        let cached = jwks_cache()
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .get(url)
            .map(|e| (e.keys.clone(), e.fetched));
        let fresh = |keys: &Vec<Jwk>, fetched: Instant| {
            fetched.elapsed() < ttl
                && kid.is_none_or(|k| {
                    keys.iter().any(|j| j.common.key_id.as_deref() == Some(k))
                        || fetched.elapsed() < REFETCH_INTERVAL
                })
        };
        if let Some((keys, fetched)) = &cached {
            if fresh(keys, *fetched) {
                return Ok(keys.clone());
            }
        }
        match self.get_json(url).await {
            Ok(doc) => {
                // keys this gateway cannot use are skipped, not fatal
                let keys: Vec<Jwk> = doc
                    .get("keys")
                    .and_then(Value::as_array)
                    .into_iter()
                    .flatten()
                    .filter_map(|k| serde_json::from_value(k.clone()).ok())
                    .collect();
                let keys = Arc::new(keys);
                jwks_cache()
                    .lock()
                    .unwrap_or_else(|e| e.into_inner())
                    .insert(
                        url.to_string(),
                        JwksEntry {
                            keys: keys.clone(),
                            fetched: Instant::now(),
                        },
                    );
                Ok(keys)
            }
            Err(e) => match cached {
                Some((keys, _)) => {
                    log::warn!("{NAME}: {e}; keeping the keys fetched before");
                    Ok(keys)
                }
                None => Err(e),
            },
        }
    }

    /// The keys a token signed with `alg` (and `kid`) may be verified with.
    async fn candidate_keys(
        &self,
        alg: Algorithm,
        kid: Option<&str>,
    ) -> Result<Vec<DecodingKey>, Failure> {
        let (url, ttl) = match &self.keys {
            Keys::Given(keys) => return Ok(keys.clone()),
            Keys::Jwks { url, ttl } => (url, *ttl),
        };
        let unavailable = |e: String| {
            log::error!("{NAME}: the realm's keys cannot be fetched: {e}");
            Failure::Unavailable
        };
        let url = self.jwks_url(url).await.map_err(unavailable)?;
        let jwks = self.jwks(&url, ttl, kid).await.map_err(unavailable)?;
        Ok(jwks
            .iter()
            .filter(|j| kid.is_none() || j.common.key_id.as_deref() == kid)
            // Keycloak lists its encryption keys too
            .filter(|j| {
                !matches!(
                    j.common.public_key_use,
                    Some(jsonwebtoken::jwk::PublicKeyUse::Encryption)
                )
            })
            .filter(|j| {
                j.common
                    .key_algorithm
                    .is_none_or(|a| a.to_string() == format!("{alg:?}"))
            })
            .filter(|j| !matches!(j.algorithm, AlgorithmParameters::OctetKey(_)))
            .filter_map(|j| DecodingKey::from_jwk(j).ok())
            .collect())
    }

    /// The token's claims once its signature and registered claims hold.
    async fn verify(&self, token: &str) -> Result<Value, Failure> {
        let invalid_token = Failure::Unauthenticated("Invalid JWT token");
        let header = jsonwebtoken::decode_header(token)
            .map_err(|_| Failure::Unauthenticated("Invalid JWT token"))?;
        if !self.algorithms.contains(&header.alg) {
            return Err(invalid_token);
        }
        let mut validation = Validation::new(header.alg);
        validation.leeway = self.clock_skew;
        validation.validate_nbf = true;
        validation.set_required_spec_claims(&["exp"]);
        match &self.audience {
            Some(aud) => {
                validation.set_audience(aud);
                // jsonwebtoken checks aud only when the token has one
                validation.required_spec_claims.insert("aud".into());
            }
            None => validation.validate_aud = false,
        }
        if let Some(iss) = &self.issuer {
            validation.set_issuer(&[iss]);
            validation.required_spec_claims.insert("iss".into());
        }
        let keys = self
            .candidate_keys(header.alg, header.kid.as_deref())
            .await?;
        let mut expired = false;
        for key in &keys {
            match jsonwebtoken::decode::<Value>(token, key, &validation) {
                Ok(data) => {
                    let typ = data.claims.get("typ").and_then(Value::as_str);
                    if typ.is_some_and(|t| !self.token_types.iter().any(|x| x == t)) {
                        return Err(invalid_token);
                    }
                    return Ok(data.claims);
                }
                Err(e) => {
                    use jsonwebtoken::errors::ErrorKind;
                    match e.kind() {
                        ErrorKind::InvalidSignature | ErrorKind::InvalidAlgorithm => continue,
                        ErrorKind::ExpiredSignature => expired = true,
                        _ => {}
                    }
                    log::debug!("{NAME}: token refused: {e}");
                    break;
                }
            }
        }
        Err(if expired {
            Failure::Unauthenticated("JWT token expired")
        } else {
            invalid_token
        })
    }

    /// Gravitee's client id: the configured claim, else `azp`, else a single
    /// `aud`, else `client_id`.
    fn client_id<'a>(&self, claims: &'a Value) -> Vec<&'a str> {
        match &self.client_id_claim {
            Some(c) => strings(claims.get(c)),
            None => {
                for c in ["azp", "aud", "client_id"] {
                    let found = strings(claims.get(c));
                    if !found.is_empty() {
                        return found;
                    }
                }
                Vec::new()
            }
        }
    }

    fn authorized(&self, claims: &Value) -> bool {
        let has_all =
            |held: Vec<&str>, wanted: &[String]| wanted.iter().all(|w| held.contains(&w.as_str()));
        let realm_roles = strings(claims.pointer("/realm_access/roles"));
        if !has_all(realm_roles, &self.required_realm_roles) {
            return false;
        }
        for (client, roles) in &self.required_client_roles {
            let held = strings(
                claims
                    .get("resource_access")
                    .and_then(|r| r.get(client))
                    .and_then(|c| c.get("roles")),
            );
            if !has_all(held, roles) {
                return false;
            }
        }
        let scopes: Vec<&str> = claims
            .get("scope")
            .and_then(Value::as_str)
            .map(|s| s.split(' ').filter(|x| !x.is_empty()).collect())
            .unwrap_or_default();
        has_all(scopes, &self.required_scopes)
    }

    async fn check(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
        consumers: &Consumers,
    ) -> Outcome {
        let fail = |ctx: &mut PluginCtx, message: &str| {
            auth::fail(
                self.anonymous_consumer.as_deref(),
                consumers,
                ctx,
                "Bearer",
                &self.realm,
                message,
            )
        };
        let from_header = req.header("authorization").and_then(|h| {
            let (scheme, token) = h.split_once(' ')?;
            scheme
                .eq_ignore_ascii_case("bearer")
                .then(|| token.trim().to_string())
        });
        let from_query = || {
            let q = req.query?;
            let args = crate::plugins::security::request_validation::decode_form(q.as_bytes());
            match args.get("access_token")? {
                Value::String(s) => Some(s.clone()),
                Value::Array(a) => a.first()?.as_str().map(str::to_string),
                _ => None,
            }
        };
        let (token, in_query) = match from_header {
            Some(t) => (t, false),
            None => match from_query() {
                Some(t) => (t, true),
                None => return fail(ctx, "Missing JWT token in request"),
            },
        };
        let claims = match self.verify(&token).await {
            Ok(c) => c,
            Err(Failure::Unauthenticated(m)) => return fail(ctx, m),
            Err(Failure::Unavailable) => {
                return Outcome::Reply(Reply::message(503, "Unable to verify the JWT token"))
            }
        };
        let consumer: Option<Arc<Consumer>> = self
            .client_id(&claims)
            .iter()
            .find_map(|id| consumers.by_keycloak_client.get(*id).cloned());
        match consumer {
            Some(c) => ctx.consumer = Some(c),
            None if self.consumer_required => return fail(ctx, "Invalid consumer"),
            None => {}
        }
        if !self.authorized(&claims) {
            return Outcome::Reply(Reply::message(403, "Insufficient permissions"));
        }
        for (header, path) in &self.claims_to_headers {
            let values: Vec<String> = claim(&claims, path)
                .and_then(header_value)
                .into_iter()
                .collect();
            ctx.set_request_header(header, &values);
        }
        if !self.propagate_auth_header {
            if in_query {
                ctx.remove_query_args.push("access_token".into());
            } else {
                ctx.remove_headers.push("authorization".into());
            }
        }
        Outcome::Continue
    }
}

/// Indexes a consumer's `{"client_id": ...}` credential.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let Some(id) = conf
        .get("client_id")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
    else {
        return Err("keycloak-jwt credential needs client_id".into());
    };
    match idx
        .by_keycloak_client
        .insert(id.to_string(), consumer.clone())
    {
        Some(other) => Err(format!(
            "consumers {} and {} share the keycloak-jwt client_id {id}",
            other.username, consumer.username
        )),
        None => Ok(()),
    }
}

impl Plugin for KeycloakJwt {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // with the other auth plugins, after jwt-auth (2510)
        2505
    }
    fn phase(&self) -> crate::plugins::Phase {
        crate::plugins::Phase::Rewrite
    }
    fn is_auth(&self) -> bool {
        true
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
        consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(self.check(req, ctx, consumers))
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
    const RSA_N: &str = "vUXBDiPMFAQe6_9BwNJxGTK_jFlFxKuiXe5JPAO4UDN1uuGgyyY7lQEGhRLTnB7lCW1Bb0bJqQQpmANGknthr1XFeyBmRdHz5auPpXQ4t0C4i_JrAt_-JdGtHwlBbEylmxjGrc5OC-zuQ_SGANsq4-y5s63Oj1QMA2rlv8BUMeba6Bl6TD_6W6xpV0IVkJbsmjY73kPE4lXJ_8KDTERrogyDvfjxbqKyieYE300IsvEPGYg2x-IsylCX59hA770tPty4rxxJmRBRARS2a1gZMHKSYKT6EaD_2s8HY5hCxyGE3_n9jaZFjaWV0RGjYXrktU1X_4w1vAh3sLcqN6dSjQ";

    fn now() -> i64 {
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_secs() as i64
    }

    /// A Keycloak realm stand-in on 127.0.0.1: discovery, and a JWKS with
    /// the fixture key as `k1` (plus an encryption key). Returns the realm
    /// URL and the requests it got.
    fn realm() -> (String, Seen) {
        let (addr, seen) = http_server(|raw| {
            let line = raw.lines().next().unwrap_or_default();
            let host = raw
                .lines()
                .find_map(|l| {
                    l.strip_prefix("host: ")
                        .or_else(|| l.strip_prefix("Host: "))
                })
                .unwrap_or_default()
                .to_string();
            let body = if line.contains("/.well-known/openid-configuration") {
                json!({"issuer": format!("http://{host}/realms/r"),
                       "jwks_uri": format!("http://{host}/realms/r/protocol/openid-connect/certs")})
            } else {
                json!({"keys": [
                    {"kid": "enc", "kty": "RSA", "use": "enc", "alg": "RSA-OAEP", "n": RSA_N, "e": "AQAB"},
                    {"kid": "k1", "kty": "RSA", "use": "sig", "alg": "RS256", "n": RSA_N, "e": "AQAB"},
                    {"kid": "weird", "kty": "XYZ"}
                ]})
            };
            http_response(
                200,
                &[("content-type", "application/json")],
                &body.to_string(),
            )
        });
        (format!("http://{addr}/realms/r"), seen)
    }

    fn token(claims: &Value, kid: Option<&str>) -> String {
        let mut h = Header::new(Algorithm::RS256);
        h.kid = kid.map(str::to_string);
        encode(
            &h,
            claims,
            &EncodingKey::from_rsa_pem(RSA_PRIVATE.as_bytes()).unwrap(),
        )
        .unwrap()
    }

    fn claims(iss: &str) -> Value {
        json!({"iss": iss, "sub": "u1", "typ": "Bearer", "azp": "fuse", "aud": "account",
               "exp": now() + 300, "scope": "openid orders",
               "realm_access": {"roles": ["member", "admin"]},
               "resource_access": {"fuse": {"roles": ["reader"]}},
               "email": "ann@example.com"})
    }

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let app = c.add("fuse-app");
        index(&json!({"client_id": "fuse"}), &app, &mut c).unwrap();
        c
    }

    fn run(p: &KeycloakJwt, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        block_on(p.access_io(&req.info(), ctx, &consumers()))
    }

    fn bearer(t: &str) -> Req {
        Req::get("/x").header("authorization", &format!("Bearer {t}"))
    }

    fn refused(out: Outcome) -> (u16, String) {
        match out {
            Outcome::Reply(r) => (r.status, r.body),
            Outcome::Continue => panic!("expected a refusal"),
        }
    }

    fn msg(m: &str) -> String {
        format!("{{\"message\":\"{m}\"}}\n")
    }

    #[test]
    fn a_realm_token_identifies_the_client_consumer() {
        let (iss, seen) = realm();
        let p = KeycloakJwt::from_conf(&json!({"issuer": iss,
            "claims_to_headers": {"X-User-ID": "sub", "X-Roles": "realm_access.roles", "X-None": "nope"}}))
        .unwrap();
        let mut ctx = PluginCtx::default();
        let out = run(
            &p,
            &bearer(&token(&claims(&iss), Some("k1"))).header("x-none", "spoof"),
            &mut ctx,
        );
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(ctx.consumer.as_ref().unwrap().username, "fuse-app");
        assert!(ctx.set_headers.contains(&("X-User-ID".into(), "u1".into())));
        assert!(ctx
            .set_headers
            .contains(&("X-Roles".into(), "member,admin".into())));
        assert!(ctx.remove_headers.contains(&"X-None".to_string()));
        assert!(!ctx.remove_headers.contains(&"authorization".to_string()));
        // discovery and keys fetched once
        let mut ctx = PluginCtx::default();
        assert!(matches!(
            run(&p, &bearer(&token(&claims(&iss), None)), &mut ctx),
            Outcome::Continue
        ));
        assert_eq!(seen.lock().unwrap().len(), 2);
    }

    #[test]
    fn tokens_that_do_not_hold_are_refused() {
        let (iss, _) = realm();
        let p = KeycloakJwt::from_conf(&json!({"issuer": iss, "audience": "account"})).unwrap();
        let ask = |c: Value, kid: Option<&str>| {
            refused(run(&p, &bearer(&token(&c, kid)), &mut PluginCtx::default()))
        };
        let with = |k: &str, v: Value| {
            let mut c = claims(&iss);
            c[k] = v;
            c
        };
        let invalid = (401, msg("Invalid JWT token"));
        assert_eq!(
            ask(with("exp", json!(now() - 10)), None),
            (401, msg("JWT token expired"))
        );
        assert_eq!(ask(with("nbf", json!(now() + 100)), None), invalid);
        assert_eq!(
            ask(with("iss", json!("http://evil/realms/r")), None),
            invalid
        );
        assert_eq!(ask(with("aud", json!("other")), None), invalid);
        assert_eq!(ask(with("typ", json!("ID")), None), invalid);
        assert_eq!(ask(with("typ", json!("Refresh")), None), invalid);
        assert_eq!(
            ask(with("azp", json!("unknown")), None),
            (401, msg("Invalid consumer"))
        );
        assert_eq!(ask(claims(&iss), Some("enc")), invalid);
        assert_eq!(ask(claims(&iss), Some("k9")), invalid);
        // audience configured: a token without aud does not hold
        let mut no_aud = claims(&iss);
        no_aud.as_object_mut().unwrap().remove("aud");
        assert_eq!(ask(no_aud, None), invalid);
        let mut no_exp = claims(&iss);
        no_exp.as_object_mut().unwrap().remove("exp");
        assert_eq!(ask(no_exp, None), invalid);
        // tampered, unsigned, other algorithm
        let t = token(&claims(&iss), None);
        let (h, rest) = t.split_once('.').unwrap();
        let (_, sig) = rest.split_once('.').unwrap();
        use base64::Engine;
        let forged = base64::engine::general_purpose::URL_SAFE_NO_PAD
            .encode(with("azp", json!("fuse")).to_string().replace("u1", "root"));
        let tampered = format!("{h}.{forged}.{sig}");
        let none = format!(
            "{}.{forged}.",
            base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(r#"{"alg":"none"}"#)
        );
        let hs = encode(
            &Header::new(Algorithm::HS256),
            &claims(&iss),
            &EncodingKey::from_secret(RSA_PUBLIC.as_bytes()),
        )
        .unwrap();
        for bad in [tampered, none, hs, "garbage".to_string()] {
            assert_eq!(
                refused(run(&p, &bearer(&bad), &mut PluginCtx::default())),
                invalid,
                "{bad}"
            );
        }
        // no token
        let (status, body) = refused(run(&p, &Req::get("/x"), &mut PluginCtx::default()));
        assert_eq!((status, body), (401, msg("Missing JWT token in request")));
        let Outcome::Reply(r) = run(
            &p,
            &Req::get("/x").header("authorization", "Basic x"),
            &mut PluginCtx::default(),
        ) else {
            panic!()
        };
        assert!(r.headers.contains(&(
            "www-authenticate".into(),
            "Bearer realm=\"keycloak\"".into()
        )));
    }

    #[test]
    fn roles_and_scopes_are_required() {
        let (iss, _) = realm();
        let ask = |conf: Value| {
            let mut conf = conf;
            conf["issuer"] = json!(iss);
            let p = KeycloakJwt::from_conf(&conf).unwrap();
            run(
                &p,
                &bearer(&token(&claims(&iss), None)),
                &mut PluginCtx::default(),
            )
        };
        assert!(matches!(
            ask(json!({"required_realm_roles": ["member", "admin"],
            "required_client_roles": {"fuse": ["reader"]}, "required_scopes": ["orders"]})),
            Outcome::Continue
        ));
        let forbidden = (403, msg("Insufficient permissions"));
        assert_eq!(
            refused(ask(json!({"required_realm_roles": ["root"]}))),
            forbidden
        );
        assert_eq!(
            refused(ask(json!({"required_client_roles": {"fuse": ["writer"]}}))),
            forbidden
        );
        assert_eq!(
            refused(ask(json!({"required_client_roles": {"other": ["reader"]}}))),
            forbidden
        );
        assert_eq!(
            refused(ask(json!({"required_scopes": ["admin"]}))),
            forbidden
        );
    }

    #[test]
    fn client_claims_and_consumers() {
        let (iss, _) = realm();
        let run_with = |conf: Value, c: Value| {
            let mut conf = conf;
            conf["issuer"] = json!(iss);
            let p = KeycloakJwt::from_conf(&conf).unwrap();
            let mut ctx = PluginCtx::default();
            let out = run(&p, &bearer(&token(&c, None)), &mut ctx);
            (out, ctx.consumer.map(|c| c.username.clone()))
        };
        // no azp: a single aud, then client_id
        let mut c = claims(&iss);
        c.as_object_mut().unwrap().remove("azp");
        c["aud"] = json!("fuse");
        assert_eq!(
            run_with(json!({}), c.clone()).1.as_deref(),
            Some("fuse-app")
        );
        c["aud"] = json!(["account"]);
        c["client_id"] = json!("fuse");
        assert_eq!(run_with(json!({}), c.clone()).1, None);
        assert_eq!(
            run_with(json!({"client_id_claim": "client_id"}), c.clone())
                .1
                .as_deref(),
            Some("fuse-app")
        );
        // without consumers
        let mut other = claims(&iss);
        other["azp"] = json!("web");
        let (out, consumer) = run_with(json!({"consumer_required": false}), other);
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer, None);
    }

    #[test]
    fn query_tokens_given_keys_and_hidden_credentials() {
        let iss = "http://kc/realms/r";
        let p = KeycloakJwt::from_conf(&json!({"issuer": iss, "public_key": RSA_PUBLIC,
            "propagate_auth_header": false}))
        .unwrap();
        let t = token(&claims(iss), None);
        let mut ctx = PluginCtx::default();
        assert!(matches!(
            run(&p, &Req::get(&format!("/x?access_token={t}")), &mut ctx),
            Outcome::Continue
        ));
        assert_eq!(ctx.remove_query_args, ["access_token"]);
        let mut ctx = PluginCtx::default();
        assert!(matches!(run(&p, &bearer(&t), &mut ctx), Outcome::Continue));
        assert_eq!(ctx.remove_headers, ["authorization"]);
    }

    #[test]
    fn an_unreachable_realm_answers_503() {
        let p = KeycloakJwt::from_conf(&json!({"issuer": "http://127.0.0.1:1/realms/r"})).unwrap();
        let t = token(&claims("http://127.0.0.1:1/realms/r"), None);
        assert_eq!(
            refused(run(&p, &bearer(&t), &mut PluginCtx::default())),
            (503, msg("Unable to verify the JWT token"))
        );
    }

    #[test]
    fn configuration() {
        let bad = [
            json!({}),
            json!({"issuer": "kc"}),
            json!({"issuer": "http://kc/r", "algorithms": ["HS256"]}),
            json!({"issuer": "http://kc/r", "algorithms": ["XX1"]}),
            json!({"issuer": "http://kc/r", "algorithms": []}),
            json!({"jwks_uri": "http://kc/c", "public_key": RSA_PUBLIC}),
            json!({"public_key": "nope"}),
            json!({"issuer": "http://kc/r", "claims_to_headers": {"X-A": 1}}),
            json!({"issuer": "http://kc/r", "claims_to_headers": {"bad header": "sub"}}),
            json!({"issuer": "http://kc/r", "unknown": true}),
        ];
        for conf in bad {
            assert!(KeycloakJwt::from_conf(&conf).is_err(), "{conf}");
        }
        let mut c = Consumers::default();
        let (a, b) = (c.add("a"), c.add("b"));
        index(&json!({"client_id": "x"}), &a, &mut c).unwrap();
        assert!(index(&json!({"client_id": "x"}), &b, &mut c).is_err());
        assert!(index(&json!({}), &b, &mut c).is_err());
    }
}
