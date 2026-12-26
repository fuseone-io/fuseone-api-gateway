// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `oidc-jwt`: FuseOne's own. Access tokens of an OpenID Connect provider
//! as credentials, after Gravitee's JWT plan, with presets for Keycloak,
//! Okta, Auth0 and Microsoft Entra ID (`provider`).
//!
//! The token (`Authorization: Bearer`, else the `access_token` query
//! argument) is verified with the provider's keys: the JWKS its discovery
//! document names (`issuer`, or `discovery`), a `jwks_uri`, or a
//! `public_key`. Then:
//! - `iss` must be `issuer` (Entra's `{tenantid}` placeholder is the token's
//!   `tid`, limited to `allowed_tenants` when given), `aud` one of `audience`
//!   when given, `exp` and `nbf` hold (with `clock_skew`), and `typ` one of
//!   `token_types` when given (Keycloak: `Bearer`, so its ID and refresh
//!   tokens are refused);
//! - the client claim (`client_id_claim`, else the provider's: Keycloak
//!   `azp`/`aud`/`client_id` as Gravitee reads it, Okta `cid`, Auth0
//!   `azp`/`client_id`, Entra `azp`/`appid`) names the consumer whose
//!   credential is `{"client_id": ...}`;
//! - `required_roles` (in `roles_claim`, else the provider's: Keycloak
//!   `realm_access.roles`, Okta `groups`, Auth0 `permissions`, Entra
//!   `roles`), Keycloak's `required_client_roles`
//!   (`resource_access.<client>.roles`) and `required_scopes` (`scopes_claim`,
//!   else `scope`, or `scp` for Okta and Entra) must all be held, else 403;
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
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::str::FromStr;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

const NAME: &str = "oidc-jwt";
/// An unknown `kid` refetches the JWKS at most this often.
const REFETCH_INTERVAL: Duration = Duration::from_secs(10);

fn yes() -> bool {
    true
}

#[derive(Deserialize, JsonSchema)]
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

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct Conf {
    #[schemars(extend("enum" = ["keycloak", "okta", "auth0", "entra", "generic"], "default" = "generic"))]
    provider: Option<String>,
    issuer: Option<String>,
    discovery: Option<String>,
    jwks_uri: Option<String>,
    public_key: Option<String>,
    algorithms: Option<Vec<String>>,
    audience: Option<OneOrMany>,
    token_types: Option<Vec<String>>,
    #[serde(default)]
    clock_skew: i64,
    client_id_claim: Option<OneOrMany>,
    roles_claim: Option<OneOrMany>,
    scopes_claim: Option<String>,
    #[serde(default)]
    allowed_tenants: Vec<String>,
    #[serde(default = "yes")]
    consumer_required: bool,
    anonymous_consumer: Option<String>,
    #[serde(default)]
    required_roles: Vec<String>,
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

#[derive(Clone, Copy, PartialEq, Debug)]
enum Provider {
    Keycloak,
    Okta,
    Auth0,
    Entra,
    Generic,
}

impl Provider {
    fn parse(name: Option<&str>) -> Result<Self, BuildError> {
        Ok(match name.unwrap_or("generic") {
            "keycloak" => Provider::Keycloak,
            "okta" => Provider::Okta,
            "auth0" => Provider::Auth0,
            "entra" => Provider::Entra,
            "generic" => Provider::Generic,
            other => {
                return Err(invalid(
                    NAME,
                    format!("provider {other}: use keycloak, okta, auth0, entra or generic"),
                ))
            }
        })
    }

    fn client_claims(self) -> &'static [&'static str] {
        match self {
            Provider::Keycloak => &["azp", "aud", "client_id"],
            Provider::Okta => &["cid"],
            Provider::Auth0 => &["azp", "client_id"],
            Provider::Entra => &["azp", "appid"],
            Provider::Generic => &["azp", "client_id", "aud"],
        }
    }

    fn roles_claims(self) -> &'static [&'static str] {
        match self {
            Provider::Keycloak => &["realm_access.roles"],
            Provider::Okta => &["groups"],
            Provider::Auth0 => &["permissions"],
            Provider::Entra => &["roles"],
            Provider::Generic => &[],
        }
    }

    fn scopes_claim(self) -> &'static str {
        match self {
            Provider::Okta | Provider::Entra => "scp",
            _ => "scope",
        }
    }

    fn token_types(self) -> Vec<String> {
        match self {
            Provider::Keycloak => vec!["Bearer".into()],
            _ => Vec::new(),
        }
    }
}

fn path(p: &str) -> Vec<String> {
    p.split('.').map(str::to_string).collect()
}

pub struct OidcJwt {
    issuer: Option<String>,
    /// `issuer` holds Entra's `{tenantid}`.
    tenant_template: bool,
    discovery: Option<String>,
    keys: Keys,
    algorithms: Vec<Algorithm>,
    audience: Option<Vec<String>>,
    token_types: Vec<String>,
    clock_skew: u64,
    client_id_claims: Vec<String>,
    roles_claims: Vec<Vec<String>>,
    scopes_claim: Vec<String>,
    allowed_tenants: Vec<String>,
    consumer_required: bool,
    anonymous_consumer: Option<String>,
    required_roles: Vec<String>,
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

impl OidcJwt {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let provider = Provider::parse(c.provider.as_deref())?;
        let given = [c.jwks_uri.is_some(), c.public_key.is_some()];
        if given.iter().filter(|g| **g).count() > 1 {
            return Err(invalid(NAME, "set jwks_uri or public_key, not both"));
        }
        if c.issuer.is_none()
            && c.discovery.is_none()
            && c.jwks_uri.is_none()
            && c.public_key.is_none()
        {
            return Err(invalid(
                NAME,
                "set issuer, discovery, jwks_uri or public_key",
            ));
        }
        // Keycloak's and Okta's issuers have no trailing slash; Auth0's and
        // Entra v1's have one: kept as written
        let issuer = c.issuer;
        if let Some(i) = &issuer {
            http_url("issuer", i)?;
        }
        if let Some(d) = &c.discovery {
            http_url("discovery", d)?;
        }
        let tenant_template = issuer.as_deref().is_some_and(|i| i.contains("{tenantid}"));
        if !c.allowed_tenants.is_empty() && provider != Provider::Entra {
            return Err(invalid(NAME, "allowed_tenants is for provider entra"));
        }
        if !c.required_client_roles.is_empty() && provider != Provider::Keycloak {
            return Err(invalid(
                NAME,
                "required_client_roles is for provider keycloak",
            ));
        }
        let roles_claims: Vec<Vec<String>> = match c.roles_claim {
            Some(r) => r.into_vec().iter().map(|p| path(p)).collect(),
            None => provider.roles_claims().iter().map(|p| path(p)).collect(),
        };
        if !c.required_roles.is_empty() && roles_claims.is_empty() {
            return Err(invalid(NAME, "required_roles needs roles_claim"));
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
        Ok(OidcJwt {
            discovery: c.discovery.or_else(|| {
                // Entra's multi-tenant issuer: the keys are common to all
                let i = issuer.as_deref()?.replace("{tenantid}", "common");
                Some(format!(
                    "{}/.well-known/openid-configuration",
                    i.trim_end_matches('/')
                ))
            }),
            tenant_template,
            issuer,
            keys,
            algorithms,
            audience: c.audience.map(OneOrMany::into_vec),
            token_types: c.token_types.unwrap_or_else(|| provider.token_types()),
            clock_skew: c.clock_skew as u64,
            client_id_claims: match c.client_id_claim {
                Some(c) => c.into_vec(),
                None => provider
                    .client_claims()
                    .iter()
                    .map(|s| s.to_string())
                    .collect(),
            },
            roles_claims,
            scopes_claim: path(c.scopes_claim.as_deref().unwrap_or(provider.scopes_claim())),
            allowed_tenants: c.allowed_tenants,
            consumer_required: c.consumer_required,
            anonymous_consumer: c.anonymous_consumer,
            required_roles: c.required_roles,
            required_client_roles,
            required_scopes: c.required_scopes,
            claims_to_headers,
            propagate_auth_header: c.propagate_auth_header,
            realm: auth::realm(NAME, c.realm, "oidc")?,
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
            if !self.tenant_template {
                validation.set_issuer(&[iss]);
            }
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
                    if !self.token_types.is_empty()
                        && typ.is_some_and(|t| !self.token_types.iter().any(|x| x == t))
                    {
                        return Err(invalid_token);
                    }
                    if !self.tenant_ok(&data.claims) {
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

    /// Entra: the issuer with the token's tenant, which must be allowed.
    fn tenant_ok(&self, claims: &Value) -> bool {
        let tid = claims.get("tid").and_then(Value::as_str);
        if !self.allowed_tenants.is_empty()
            && !tid.is_some_and(|t| self.allowed_tenants.iter().any(|a| a == t))
        {
            return false;
        }
        if !self.tenant_template {
            return true;
        }
        let (Some(iss), Some(tid)) = (self.issuer.as_deref(), tid) else {
            return false;
        };
        claims.get("iss").and_then(Value::as_str) == Some(&iss.replace("{tenantid}", tid))
    }

    /// The client id: the first of the client claims the token has (Gravitee
    /// reads `azp`, then `aud`, then `client_id`).
    fn client_id<'a>(&self, claims: &'a Value) -> Vec<&'a str> {
        for c in &self.client_id_claims {
            let found = strings(claims.get(c));
            if !found.is_empty() {
                return found;
            }
        }
        Vec::new()
    }

    fn authorized(&self, claims: &Value) -> bool {
        let has_all =
            |held: Vec<&str>, wanted: &[String]| wanted.iter().all(|w| held.contains(&w.as_str()));
        let roles: Vec<&str> = self
            .roles_claims
            .iter()
            .flat_map(|p| strings(claim(claims, p)))
            .collect();
        if !has_all(roles, &self.required_roles) {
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
        // a space-separated string (scope, Entra's scp) or a list (Okta's scp)
        let scopes: Vec<&str> = match claim(claims, &self.scopes_claim) {
            Some(Value::String(s)) => s.split(' ').filter(|x| !x.is_empty()).collect(),
            other => strings(other),
        };
        has_all(scopes, &self.required_scopes)
    }

    async fn check(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
        consumers: &Consumers,
    ) -> Outcome {
        // Going on without verified claims (anonymous): the headers the
        // claims would fill must not carry what the client sent.
        let fail = |ctx: &mut PluginCtx, message: &str| {
            let out = auth::fail(
                self.anonymous_consumer.as_deref(),
                consumers,
                ctx,
                "Bearer",
                &self.realm,
                message,
            );
            if out == Outcome::Continue {
                for (header, _) in &self.claims_to_headers {
                    ctx.set_request_header(header, &[]);
                }
            }
            out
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
        let ids = self.client_id(&claims);
        let matched = ids
            .iter()
            .find_map(|id| Some((*id, consumers.by_oidc_client.get(*id)?.clone())));
        // The client of the token (client-ip-allowlist's `oauth` source):
        // the id that named the consumer, else the claim's only value.
        let client = match &matched {
            Some((id, _)) => Some(*id),
            None => (ids.len() == 1).then(|| ids[0]),
        };
        if let Some(id) = client {
            ctx.vars.push((
                crate::plugins::security::client_ip_allowlist::OAUTH_CLIENT_ID_VAR.into(),
                id.to_string(),
            ));
        }
        let consumer: Option<Arc<Consumer>> = matched.map(|(_, c)| c);
        match consumer {
            Some(c) => ctx.identify_consumer(c),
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
        return Err("oidc-jwt credential needs client_id".into());
    };
    match idx.by_oidc_client.insert(id.to_string(), consumer.clone()) {
        Some(other) => Err(format!(
            "consumers {} and {} share the oidc-jwt client_id {id}",
            other.username, consumer.username
        )),
        None => Ok(()),
    }
}

impl Plugin for OidcJwt {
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

    /// The plugin with the Keycloak preset unless `provider` is given.
    fn kc(conf: &Value) -> Result<OidcJwt, BuildError> {
        let mut conf = conf.clone();
        if conf.get("provider").is_none() {
            conf["provider"] = json!("keycloak");
        }
        OidcJwt::from_conf(&conf)
    }

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let app = c.add("fuse-app");
        index(&json!({"client_id": "fuse"}), &app, &mut c).unwrap();
        c
    }

    fn run(p: &OidcJwt, req: &Req, ctx: &mut PluginCtx) -> Outcome {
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
        let p = kc(&json!({"issuer": iss,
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
        let p = kc(&json!({"issuer": iss, "audience": "account"})).unwrap();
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
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "Bearer realm=\"oidc\"".into())));
    }

    #[test]
    fn roles_and_scopes_are_required() {
        let (iss, _) = realm();
        let ask = |conf: Value| {
            let mut conf = conf;
            conf["issuer"] = json!(iss);
            let p = kc(&conf).unwrap();
            run(
                &p,
                &bearer(&token(&claims(&iss), None)),
                &mut PluginCtx::default(),
            )
        };
        assert!(matches!(
            ask(json!({"required_roles": ["member", "admin"],
            "required_client_roles": {"fuse": ["reader"]}, "required_scopes": ["orders"]})),
            Outcome::Continue
        ));
        let forbidden = (403, msg("Insufficient permissions"));
        assert_eq!(refused(ask(json!({"required_roles": ["root"]}))), forbidden);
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
            let p = kc(&conf).unwrap();
            let mut ctx = PluginCtx::default();
            let out = run(&p, &bearer(&token(&c, None)), &mut ctx);
            let client = crate::vars::get("ctx_oauth_client_id", &Req::get("/").info(), &ctx)
                .map(|v| v.into_owned());
            (out, ctx.consumer.map(|c| c.username.clone()), client)
        };
        // no azp: a single aud, then client_id
        let mut c = claims(&iss);
        c.as_object_mut().unwrap().remove("azp");
        c["aud"] = json!("fuse");
        assert_eq!(
            run_with(json!({}), c.clone()).1.as_deref(),
            Some("fuse-app")
        );
        assert_eq!(run_with(json!({}), c.clone()).2.as_deref(), Some("fuse"));
        // several audiences: the one of the consumer is the client
        c["aud"] = json!(["account", "fuse"]);
        assert_eq!(run_with(json!({}), c.clone()).2.as_deref(), Some("fuse"));
        assert_eq!(
            run_with(json!({"consumer_required": false}), {
                let mut o = c.clone();
                o["aud"] = json!(["account", "other"]);
                o
            })
            .2,
            None,
            "no consumer and two audiences: no client"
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
        let (out, consumer, client) = run_with(json!({"consumer_required": false}), other);
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer, None);
        assert_eq!(
            client.as_deref(),
            Some("web"),
            "the client without a consumer"
        );
    }

    #[test]
    fn query_tokens_given_keys_and_hidden_credentials() {
        let iss = "http://kc/realms/r";
        let p = kc(&json!({"issuer": iss, "public_key": RSA_PUBLIC,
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
        let p = kc(&json!({"issuer": "http://127.0.0.1:1/realms/r"})).unwrap();
        let t = token(&claims("http://127.0.0.1:1/realms/r"), None);
        assert_eq!(
            refused(run(&p, &bearer(&t), &mut PluginCtx::default())),
            (503, msg("Unable to verify the JWT token"))
        );
    }

    /// A token signed with the fixture key, checked by a plugin that
    /// verifies with the fixture public key.
    fn given_key(conf: Value, c: &Value) -> (Outcome, Option<String>, Vec<(String, String)>) {
        let mut conf = conf;
        conf["public_key"] = json!(RSA_PUBLIC);
        let p = OidcJwt::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        let out = run(&p, &bearer(&token(c, None)), &mut ctx);
        (
            out,
            ctx.consumer.map(|c| c.username.clone()),
            ctx.set_headers,
        )
    }

    #[test]
    fn okta_preset() {
        let iss = "https://acme.okta.com/oauth2/default";
        let c = json!({"iss": iss, "cid": "fuse", "aud": "api://default", "exp": now() + 60,
                       "scp": ["orders", "openid"], "groups": ["Everyone", "Admins"], "uid": "00u1"});
        let conf = json!({"provider": "okta", "issuer": iss, "audience": "api://default",
                          "required_roles": ["Admins"], "required_scopes": ["orders"]});
        let (out, consumer, _) = given_key(conf.clone(), &c);
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer.as_deref(), Some("fuse-app"));
        let mut missing = conf.clone();
        missing["required_scopes"] = json!(["admin"]);
        assert_eq!(refused(given_key(missing, &c).0).0, 403);
        // Okta's tokens have no typ: nothing is checked
        let mut typed = c.clone();
        typed["typ"] = json!("whatever");
        assert!(matches!(given_key(conf, &typed).0, Outcome::Continue));
    }

    #[test]
    fn auth0_preset() {
        let iss = "https://acme.eu.auth0.com/";
        let c = json!({"iss": iss, "azp": "fuse", "aud": ["https://api.acme", "https://acme.eu.auth0.com/userinfo"],
                       "exp": now() + 60, "scope": "read:orders write:orders",
                       "permissions": ["read:orders"], "gty": "client-credentials"});
        let conf = json!({"provider": "auth0", "issuer": iss, "audience": "https://api.acme",
                          "required_roles": ["read:orders"], "required_scopes": ["write:orders"],
                          "claims_to_headers": {"X-Permissions": "permissions"}});
        let (out, consumer, headers) = given_key(conf.clone(), &c);
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer.as_deref(), Some("fuse-app"));
        assert_eq!(
            headers,
            [("X-Permissions".to_string(), "read:orders".to_string())]
        );
        let mut other = conf;
        other["required_roles"] = json!(["delete:orders"]);
        assert_eq!(refused(given_key(other, &c).0).0, 403);
    }

    #[test]
    fn entra_preset_with_tenants() {
        let template = "https://login.microsoftonline.com/{tenantid}/v2.0";
        let tok = |tid: &str, iss_tid: &str| {
            json!({
            "iss": format!("https://login.microsoftonline.com/{iss_tid}/v2.0"), "tid": tid,
            "azp": "fuse", "aud": "api://orders", "exp": now() + 60,
            "scp": "Orders.Read Orders.Write", "roles": ["Orders.Admin"]})
        };
        let conf = json!({"provider": "entra", "issuer": template, "audience": "api://orders",
                          "allowed_tenants": ["t1", "t2"], "required_roles": ["Orders.Admin"],
                          "required_scopes": ["Orders.Read"]});
        let (out, consumer, _) = given_key(conf.clone(), &tok("t1", "t1"));
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer.as_deref(), Some("fuse-app"));
        let invalid = (401, msg("Invalid JWT token"));
        // another tenant, or an issuer not of the token's tenant
        assert_eq!(
            refused(given_key(conf.clone(), &tok("t9", "t9")).0),
            invalid
        );
        assert_eq!(
            refused(given_key(conf.clone(), &tok("t1", "t2")).0),
            invalid
        );
        // v1 tokens name the client in appid
        let mut v1 = tok("t2", "t2");
        v1.as_object_mut().unwrap().remove("azp");
        v1["appid"] = json!("fuse");
        assert_eq!(given_key(conf, &v1).1.as_deref(), Some("fuse-app"));
        // the discovery of a multi-tenant issuer is the common one
        let p = OidcJwt::from_conf(&json!({"provider": "entra", "issuer": template})).unwrap();
        assert_eq!(
            p.discovery.as_deref(),
            Some("https://login.microsoftonline.com/common/v2.0/.well-known/openid-configuration")
        );
    }

    #[test]
    fn generic_needs_a_roles_claim_and_accepts_overrides() {
        let iss = "https://idp.example";
        let c = json!({"iss": iss, "client_id": "fuse", "exp": now() + 60,
                       "authz": {"groups": ["ops"]}, "perms": "a b"});
        let conf = json!({"issuer": iss, "roles_claim": "authz.groups", "required_roles": ["ops"],
                          "scopes_claim": "perms", "required_scopes": ["b"]});
        let (out, consumer, _) = given_key(conf, &c);
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(consumer.as_deref(), Some("fuse-app"));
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
            json!({"issuer": "http://kc/r", "provider": "ping"}),
            json!({"issuer": "http://kc/r", "provider": "okta", "required_client_roles": {"a": ["b"]}}),
            json!({"issuer": "http://kc/r", "provider": "okta", "allowed_tenants": ["t"]}),
            json!({"issuer": "http://kc/r", "provider": "generic", "required_roles": ["a"]}),
        ];
        for conf in bad {
            assert!(kc(&conf).is_err(), "{conf}");
        }
        let mut c = Consumers::default();
        let (a, b) = (c.add("a"), c.add("b"));
        index(&json!({"client_id": "x"}), &a, &mut c).unwrap();
        assert!(index(&json!({"client_id": "x"}), &b, &mut c).is_err());
        assert!(index(&json!({}), &b, &mut c).is_err());
    }

    #[test]
    fn review_anonymous_clears_reserved_headers() {
        let p = kc(
            &json!({"issuer":"https://issuer.invalid","anonymous_consumer":"fuse-app",
                            "claims_to_headers":{"X-User-ID":"sub"}}),
        )
        .unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            run(
                &p,
                &Req::get("/").header("x-user-id", "client-input"),
                &mut ctx
            ),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("fuse-app"));
        assert!(ctx
            .remove_headers
            .iter()
            .any(|h| h.eq_ignore_ascii_case("x-user-id")));
    }
}
