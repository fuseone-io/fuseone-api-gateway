// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `authz-keycloak`: asks Keycloak's authorization services whether the
//! request's bearer token holds the route's permissions, as APISIX 3.21's
//! authz-keycloak does.
//!
//! The permissions are the configured `resource#scope,...` list, or with
//! `lazy_load_paths` the resources Keycloak matches to the request path
//! (looked up with the client's service account token). The token endpoint
//! is asked for an UMA ticket with `response_mode=permissions`, and every
//! permission asked for must come back with all its scopes. With
//! `password_grant_token_generation_incoming_uri`, a form POST to that URI is
//! answered with a token from the password grant instead.

use crate::lua::cjson_decode;
use crate::plugins::auth::openid_connect::escape_uri;
use crate::plugins::integration::api_composition::describe;
use crate::plugins::security::request_validation::decode_form;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const NAME: &str = "authz-keycloak";
const UMA_TICKET: &str = "urn:ietf:params:oauth:grant-type:uma-ticket";
const NOT_AUTHORIZED: &str = r#"{"error":"access_denied","error_description":"not_authorized"}"#;

fn yes() -> bool {
    true
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "default_body")]
    max_req_body_size: i64,
    discovery: Option<String>,
    token_endpoint: Option<String>,
    resource_registration_endpoint: Option<String>,
    client_id: String,
    client_secret: Option<String>,
    grant_type: Option<String>,
    #[schemars(extend("enum" = ["ENFORCING", "PERMISSIVE"], "default" = "ENFORCING"))]
    policy_enforcement_mode: Option<String>,
    #[serde(default)]
    permissions: Vec<String>,
    #[serde(default)]
    lazy_load_paths: bool,
    #[serde(default)]
    http_method_as_scope: bool,
    #[serde(default = "default_timeout")]
    timeout: i64,
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[serde(default = "default_cache_ttl")]
    cache_ttl_seconds: i64,
    #[serde(default = "yes")]
    keepalive: bool,
    #[serde(default = "default_keepalive_timeout")]
    keepalive_timeout: i64,
    #[serde(default = "default_keepalive_pool")]
    keepalive_pool: i64,
    access_denied_redirect_uri: Option<String>,
    #[serde(default = "default_access_expires")]
    access_token_expires_in: i64,
    #[serde(default)]
    access_token_expires_leeway: i64,
    #[serde(default = "default_refresh_expires")]
    refresh_token_expires_in: i64,
    #[serde(default)]
    refresh_token_expires_leeway: i64,
    password_grant_token_generation_incoming_uri: Option<String>,
}

fn default_body() -> i64 {
    64 * 1024 * 1024
}
fn default_timeout() -> i64 {
    3000
}
fn default_cache_ttl() -> i64 {
    24 * 60 * 60
}
fn default_keepalive_timeout() -> i64 {
    60000
}
fn default_keepalive_pool() -> i64 {
    5
}
fn default_access_expires() -> i64 {
    300
}
fn default_refresh_expires() -> i64 {
    3600
}

pub struct AuthzKeycloak {
    max_req_body_size: usize,
    discovery: Option<String>,
    token_endpoint: Option<String>,
    resource_registration_endpoint: Option<String>,
    client_id: String,
    client_secret: Option<String>,
    enforcing: bool,
    permissions: Vec<String>,
    lazy_load_paths: bool,
    http_method_as_scope: bool,
    cache_ttl: Duration,
    access_denied_redirect_uri: Option<String>,
    access_token_expires_in: i64,
    access_token_expires_leeway: i64,
    refresh_token_expires_in: i64,
    refresh_token_expires_leeway: i64,
    password_grant_uri: Option<String>,
    /// The discovery document, once fetched (APISIX keeps it in the conf).
    discovered: Mutex<Option<Arc<Value>>>,
    client: reqwest::Client,
}

/// How a request is refused: APISIX's `return status, body`.
enum Refusal {
    /// A string body, sent as is.
    Text(u16, String),
    /// A `{"message": ...}` body.
    Message(u16, &'static str),
    /// No body: nginx's page.
    Page(u16),
    /// 307 to `access_denied_redirect_uri`.
    Redirect(String),
}

impl From<Refusal> for Outcome {
    fn from(r: Refusal) -> Outcome {
        Outcome::Reply(match r {
            Refusal::Text(status, body) => Reply {
                status,
                // nginx's default_type
                headers: vec![("content-type".into(), "text/plain".into())],
                body,
            },
            Refusal::Message(status, message) => Reply::message(status, message),
            Refusal::Page(status) => Reply::status_page(status),
            Refusal::Redirect(location) => {
                Reply::status_page(307).with_header("location", location)
            }
        })
    }
}

/// A service account session, shared by the routes of a client as APISIX's
/// `access-tokens` cache is.
#[derive(Clone)]
struct Session {
    access_token: String,
    access_token_expiration: i64,
    refresh_token: Option<String>,
    refresh_token_expiration: Option<i64>,
}

fn sessions() -> &'static Mutex<HashMap<String, (Session, Instant)>> {
    static SESSIONS: OnceLock<Mutex<HashMap<String, (Session, Instant)>>> = OnceLock::new();
    SESSIONS.get_or_init(Default::default)
}

fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs() as i64)
}

/// `ngx.encode_args`: values `None` are left out, lists repeat the key.
fn encode_args(args: &[(&str, Vec<String>)]) -> String {
    let mut out = Vec::new();
    for (k, values) in args {
        for v in values {
            out.push(format!("{}={}", escape_uri(k), escape_uri(v)));
        }
    }
    out.join("&")
}

fn one(v: &Option<String>) -> Vec<String> {
    v.iter().cloned().collect()
}

/// `authz_keycloak_parse_json_response`.
fn parse_json(status: u16, body: &str) -> Result<Value, String> {
    if status != 200 {
        return Err(format!(
            "response indicates failure, status={status}, body={body}"
        ));
    }
    cjson_decode(body.as_bytes()).ok_or_else(|| "JSON decoding failed: invalid JSON".into())
}

/// Splits `resource#scope1, scope2` into the resource and its scopes.
fn parse_permission(permission: &str) -> (String, Vec<String>) {
    let (resource, scopes) = permission.split_once('#').unwrap_or((permission, ""));
    let trim = |s: &str| {
        s.trim_matches(|c: char| c.is_ascii_whitespace())
            .to_string()
    };
    let scopes = scopes
        .split(',')
        .map(trim)
        .filter(|s| !s.is_empty())
        .collect();
    (trim(resource), scopes)
}

/// Whether one of the granted permissions covers `resource` and all its
/// `scopes`.
fn granted(permissions: &Value, resource: &str, scopes: &[String]) -> bool {
    lua_array(permissions).iter().any(|perm| {
        let Some(perm) = perm.as_object() else {
            return false;
        };
        let names = |k| perm.get(k).and_then(Value::as_str) == Some(resource);
        if !(resource.is_empty() || names("rsname") || names("rsid")) {
            return false;
        }
        let have = perm.get("scopes").map(lua_array).unwrap_or_default();
        scopes
            .iter()
            .all(|s| have.iter().any(|h| h.as_str() == Some(s)))
    })
}

/// `ipairs`: the elements of an array; nothing for anything else.
fn lua_array(v: &Value) -> Vec<Value> {
    match v {
        Value::Array(a) => a.clone(),
        _ => Vec::new(),
    }
}

impl AuthzKeycloak {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let len = |name: &str, v: &Option<String>, max: usize| match v {
            Some(s) if s.is_empty() || s.chars().count() > max => Err(invalid(
                NAME,
                format!("{name} must have 1 to {max} characters"),
            )),
            _ => Ok(()),
        };
        len("discovery", &c.discovery, 4096)?;
        len("token_endpoint", &c.token_endpoint, 4096)?;
        len(
            "resource_registration_endpoint",
            &c.resource_registration_endpoint,
            4096,
        )?;
        len("client_id", &Some(c.client_id.clone()), 100)?;
        len("client_secret", &c.client_secret, 100)?;
        len(
            "access_denied_redirect_uri",
            &c.access_denied_redirect_uri,
            2048,
        )?;
        len(
            "password_grant_token_generation_incoming_uri",
            &c.password_grant_token_generation_incoming_uri,
            4096,
        )?;
        if c.grant_type.as_deref().is_some_and(|g| g != UMA_TICKET) {
            return Err(invalid(NAME, format!("grant_type must be {UMA_TICKET}")));
        }
        let enforcing = match c.policy_enforcement_mode.as_deref() {
            None | Some("ENFORCING") => true,
            Some("PERMISSIVE") => false,
            Some(_) => {
                return Err(invalid(
                    NAME,
                    "policy_enforcement_mode must be ENFORCING or PERMISSIVE",
                ))
            }
        };
        for (i, p) in c.permissions.iter().enumerate() {
            if p.is_empty() || p.chars().count() > 100 {
                return Err(invalid(NAME, "permissions must have 1 to 100 characters"));
            }
            if c.permissions[..i].contains(p) {
                return Err(invalid(NAME, "permissions must be unique"));
            }
        }
        if c.discovery.is_none() && c.token_endpoint.is_none() {
            return Err(invalid(NAME, "set discovery or token_endpoint"));
        }
        if c.lazy_load_paths && c.discovery.is_none() && c.resource_registration_endpoint.is_none()
        {
            return Err(invalid(
                NAME,
                "lazy_load_paths needs discovery or resource_registration_endpoint",
            ));
        }
        let min = |name: &str, v: i64, min: i64| {
            if v < min {
                Err(invalid(NAME, format!("{name} must be at least {min}")))
            } else {
                Ok(())
            }
        };
        min("max_req_body_size", c.max_req_body_size, 1)?;
        min("timeout", c.timeout, 1000)?;
        min("cache_ttl_seconds", c.cache_ttl_seconds, 1)?;
        min("keepalive_timeout", c.keepalive_timeout, 1000)?;
        min("keepalive_pool", c.keepalive_pool, 1)?;
        min("access_token_expires_in", c.access_token_expires_in, 1)?;
        min(
            "access_token_expires_leeway",
            c.access_token_expires_leeway,
            0,
        )?;
        min("refresh_token_expires_in", c.refresh_token_expires_in, 1)?;
        min(
            "refresh_token_expires_leeway",
            c.refresh_token_expires_leeway,
            0,
        )?;
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(c.timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .pool_idle_timeout(Duration::from_millis(c.keepalive_timeout as u64))
            .pool_max_idle_per_host(if c.keepalive {
                c.keepalive_pool as usize
            } else {
                0
            })
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(AuthzKeycloak {
            max_req_body_size: c.max_req_body_size as usize,
            discovery: c.discovery,
            token_endpoint: c.token_endpoint,
            resource_registration_endpoint: c.resource_registration_endpoint,
            client_id: c.client_id,
            client_secret: c.client_secret,
            enforcing,
            permissions: c.permissions,
            lazy_load_paths: c.lazy_load_paths,
            http_method_as_scope: c.http_method_as_scope,
            cache_ttl: Duration::from_secs(c.cache_ttl_seconds as u64),
            access_denied_redirect_uri: c.access_denied_redirect_uri,
            access_token_expires_in: c.access_token_expires_in,
            access_token_expires_leeway: c.access_token_expires_leeway,
            refresh_token_expires_in: c.refresh_token_expires_in,
            refresh_token_expires_leeway: c.refresh_token_expires_leeway,
            password_grant_uri: c.password_grant_token_generation_incoming_uri,
            discovered: Mutex::new(None),
            client,
        })
    }

    /// Status and body of a call; `Err` is lua-resty-http's error.
    async fn send(&self, call: reqwest::RequestBuilder) -> Result<(u16, String), String> {
        let res = call.send().await.map_err(|e| describe(&e))?;
        let status = res.status().as_u16();
        let body = res.bytes().await.map_err(|e| describe(&e))?;
        Ok((status, String::from_utf8_lossy(&body).into_owned()))
    }

    fn post_form(&self, url: &str, form: String) -> reqwest::RequestBuilder {
        self.client
            .post(url)
            .header("content-type", "application/x-www-form-urlencoded")
            .body(form)
    }

    /// `authz_keycloak_ensure_discovered_data`.
    async fn discover(&self) -> Result<Option<Arc<Value>>, String> {
        let Some(url) = &self.discovery else {
            return Ok(None);
        };
        if let Some(doc) = self
            .discovered
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone()
        {
            return Ok(Some(doc));
        }
        let (status, body) = self
            .send(self.client.get(url))
            .await
            .map_err(|e| format!("Accessing discovery URL ({url}) failed: {e}"))?;
        let doc = parse_json(status, &body)
            .map_err(|e| format!("could not decode JSON from Discovery data: {e}"))?;
        let doc = Arc::new(doc);
        *self.discovered.lock().unwrap_or_else(|e| e.into_inner()) = Some(doc.clone());
        Ok(Some(doc))
    }

    /// `authz_keycloak_get_endpoint`: the configured one, else the discovered.
    fn endpoint(
        &self,
        configured: &Option<String>,
        discovered: Option<&Value>,
        name: &str,
    ) -> Option<String> {
        configured.clone().or_else(|| {
            discovered
                .and_then(|d| d.get(name))
                .and_then(Value::as_str)
                .map(str::to_string)
        })
    }

    fn token_expiry(&self, now: i64, expires_in: Option<&Value>, refresh: bool) -> i64 {
        let (default, leeway) = if refresh {
            (
                self.refresh_token_expires_in,
                self.refresh_token_expires_leeway,
            )
        } else {
            (
                self.access_token_expires_in,
                self.access_token_expires_leeway,
            )
        };
        let expires_in = expires_in
            .and_then(Value::as_f64)
            .map_or(default, |n| n as i64);
        now + expires_in - 1 - leeway
    }

    /// `authz_keycloak_ensure_sa_access_token`.
    async fn service_account_token(&self, token_endpoint: &str) -> Result<String, String> {
        let key = format!("{token_endpoint}:{}", self.client_id);
        let cached = {
            let mut all = sessions().lock().unwrap_or_else(|e| e.into_inner());
            all.retain(|_, (_, until)| *until > Instant::now());
            all.get(&key).map(|(s, _)| s.clone())
        };
        let store = |s: &Session| {
            sessions()
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .insert(key.clone(), (s.clone(), Instant::now() + self.cache_ttl));
        };
        let token_error = |e: String| format!("Could not decode JSON from token endpoint: {e}");
        let mut session = None;
        if let Some(mut s) = cached {
            let now = now();
            if now < s.access_token_expiration {
                return Ok(s.access_token);
            }
            let refreshable = s
                .refresh_token
                .clone()
                .filter(|_| s.refresh_token_expiration.is_none_or(|e| now < e));
            if let Some(refresh_token) = refreshable {
                let form = encode_args(&[
                    ("grant_type", vec!["refresh_token".into()]),
                    ("client_id", vec![self.client_id.clone()]),
                    ("client_secret", one(&self.client_secret)),
                    ("refresh_token", vec![refresh_token]),
                ]);
                let (status, body) = self
                    .send(self.post_form(token_endpoint, form))
                    .await
                    .map_err(|e| {
                        format!("Accessing token endpoint URL ({token_endpoint}) failed: {e}")
                    })?;
                let answer = parse_json(status, &body).map_err(token_error)?;
                if let Some(token) = answer.get("access_token").and_then(Value::as_str) {
                    s.access_token = token.to_string();
                    s.access_token_expiration =
                        self.token_expiry(now, answer.get("expires_in"), false);
                    if let Some(refresh) = answer.get("refresh_token").and_then(Value::as_str) {
                        s.refresh_token = Some(refresh.to_string());
                        s.refresh_token_expiration =
                            Some(self.token_expiry(now, answer.get("refresh_expires_in"), true));
                    }
                    store(&s);
                    session = Some(s);
                }
            }
        }
        if let Some(s) = session {
            return Ok(s.access_token);
        }
        let form = encode_args(&[
            ("grant_type", vec!["client_credentials".into()]),
            ("client_id", vec![self.client_id.clone()]),
            ("client_secret", one(&self.client_secret)),
        ]);
        let now = now();
        let (status, body) = self
            .send(self.post_form(token_endpoint, form))
            .await
            .map_err(|e| format!("Accessing token endpoint URL ({token_endpoint}) failed: {e}"))?;
        let answer = parse_json(status, &body).map_err(token_error)?;
        let Some(token) = answer.get("access_token").and_then(Value::as_str) else {
            return Err("Response does not contain access_token field.".into());
        };
        let refresh_token = answer
            .get("refresh_token")
            .and_then(Value::as_str)
            .map(str::to_string);
        let s = Session {
            access_token: token.to_string(),
            access_token_expiration: self.token_expiry(now, answer.get("expires_in"), false),
            refresh_token_expiration: refresh_token
                .as_ref()
                .map(|_| self.token_expiry(now, answer.get("refresh_expires_in"), true)),
            refresh_token,
        };
        store(&s);
        Ok(s.access_token)
    }

    /// `authz_keycloak_resolve_resource`: the ids of the resources matching
    /// `uri`; `Ok(None)` when the answer holds none (APISIX answers 503).
    async fn resolve_resources(
        &self,
        endpoint: Option<String>,
        uri: &str,
        token: &str,
    ) -> Result<Option<Vec<String>>, String> {
        let Some(endpoint) = endpoint else {
            return Err("Unable to determine registration endpoint.".into());
        };
        let call = self
            .client
            .get(&endpoint)
            .query(&[("uri", uri), ("matchingUri", "true")])
            .header("authorization", format!("Bearer {token}"));
        let (status, body) = self.send(call).await.map_err(|e| {
            format!("Accessing resource registration endpoint URL ({endpoint}) failed: {e}")
        })?;
        let wrapped = format!("{{\"resources\": {body}}}");
        let answer = parse_json(status, &wrapped).map_err(|e| {
            format!("Could not decode JSON from resource registration endpoint: {e}")
        })?;
        Ok(match answer.get("resources") {
            None | Some(Value::Null) => None,
            Some(v) => Some(
                lua_array(v)
                    .iter()
                    .map(|id| match id {
                        Value::String(s) => s.clone(),
                        other => crate::lua::cjson_encode(other),
                    })
                    .collect(),
            ),
        })
    }

    fn denied(&self) -> Refusal {
        match &self.access_denied_redirect_uri {
            Some(uri) => Refusal::Redirect(uri.clone()),
            None => Refusal::Text(403, NOT_AUTHORIZED.into()),
        }
    }

    /// `evaluate_permissions`: `None` when the request may go on.
    async fn evaluate(&self, req: &RequestInfo<'_>, token: &str) -> Option<Refusal> {
        let discovered = match self.discover().await {
            Ok(d) => d,
            Err(e) => {
                log::error!("{NAME}: {e}");
                return Some(Refusal::Text(503, e));
            }
        };
        let discovered = discovered.as_deref();
        let token_endpoint = self.endpoint(&self.token_endpoint, discovered, "token_endpoint");
        let permissions = if self.lazy_load_paths {
            let Some(token_endpoint) = &token_endpoint else {
                return Some(Refusal::Text(
                    503,
                    "Unable to determine token endpoint.".into(),
                ));
            };
            let sa_token = match self.service_account_token(token_endpoint).await {
                Ok(t) => t,
                Err(e) => {
                    log::error!("{NAME}: {e}");
                    return Some(Refusal::Text(503, e));
                }
            };
            let endpoint = self.endpoint(
                &self.resource_registration_endpoint,
                discovered,
                "resource_registration_endpoint",
            );
            match self.resolve_resources(endpoint, req.path, &sa_token).await {
                Ok(Some(ids)) => ids,
                Ok(None) => return Some(Refusal::Page(503)),
                Err(e) => {
                    log::error!("{NAME}: {e}");
                    return Some(Refusal::Text(503, e));
                }
            }
        } else {
            self.permissions.clone()
        };
        if permissions.is_empty() && self.enforcing {
            return Some(self.denied());
        }
        let mut requested = Vec::with_capacity(permissions.len());
        let mut encoded = Vec::with_capacity(permissions.len());
        for p in &permissions {
            let (resource, mut scopes) = parse_permission(p);
            if self.http_method_as_scope {
                scopes.push(req.method.to_string());
            }
            encoded.push(if scopes.is_empty() {
                resource.clone()
            } else {
                format!("{resource}#{}", scopes.join(","))
            });
            requested.push((resource, scopes));
        }
        let Some(token_endpoint) = token_endpoint else {
            return Some(Refusal::Text(
                503,
                "Unable to determine token endpoint.".into(),
            ));
        };
        let form = encode_args(&[
            ("grant_type", vec![UMA_TICKET.into()]),
            ("audience", vec![self.client_id.clone()]),
            ("response_mode", vec!["permissions".into()]),
            ("permission", encoded),
        ]);
        let call = self
            .post_form(&token_endpoint, form)
            .header("authorization", token);
        let (status, body) = match self.send(call).await {
            Ok(answer) => answer,
            Err(e) => {
                log::error!("{NAME}: error while sending authz request to {token_endpoint}: {e}");
                return Some(Refusal::Page(503));
            }
        };
        if status == 403 && self.access_denied_redirect_uri.is_some() {
            return Some(self.denied());
        }
        if status >= 400 {
            return Some(Refusal::Text(status, body));
        }
        let granted_permissions = match parse_json(status, &body) {
            Ok(v @ (Value::Array(_) | Value::Object(_))) => v,
            Ok(_) => {
                return Some(Refusal::Text(
                    503,
                    "Could not decode JSON from token endpoint.".into(),
                ))
            }
            Err(e) => {
                return Some(Refusal::Text(
                    503,
                    format!("Could not decode JSON from token endpoint: {e}"),
                ))
            }
        };
        for (resource, scopes) in &requested {
            if !granted(&granted_permissions, resource, scopes) {
                return Some(self.denied());
            }
        }
        None
    }

    /// `generate_token_using_password_grant`.
    async fn password_grant(&self, ctx: &PluginCtx) -> Refusal {
        let body = match ctx.body(self.max_req_body_size) {
            Ok(Some(body)) => body,
            Ok(None) | Err(_) => return Refusal::Page(503),
        };
        let args = decode_form(body);
        let values = |name: &str| -> Option<Vec<String>> {
            match args.get(name)? {
                Value::String(s) => Some(vec![s.clone()]),
                Value::Bool(true) => Some(vec![String::new()]),
                Value::Array(a) => Some(
                    a.iter()
                        .map(|v| v.as_str().unwrap_or_default().to_string())
                        .collect(),
                ),
                _ => None,
            }
        };
        let Some(username) = values("username") else {
            return Refusal::Message(422, "username is missing.");
        };
        let Some(password) = values("password") else {
            return Refusal::Message(422, "password is missing.");
        };
        let discovered = self.discover().await.ok().flatten();
        let Some(token_endpoint) = self.endpoint(
            &self.token_endpoint,
            discovered.as_deref(),
            "token_endpoint",
        ) else {
            return Refusal::Message(503, "Unable to determine token endpoint.");
        };
        let form = encode_args(&[
            ("grant_type", vec!["password".into()]),
            ("client_id", vec![self.client_id.clone()]),
            ("client_secret", one(&self.client_secret)),
            ("username", username),
            ("password", password),
        ]);
        match self.send(self.post_form(&token_endpoint, form)).await {
            Err(e) => {
                log::error!("{NAME}: accessing token endpoint URL ({token_endpoint}) failed: {e}");
                Refusal::Message(401, "Accessing token endpoint URL failed.")
            }
            Ok((status, body)) => match parse_json(status, &body) {
                Ok(_) => Refusal::Text(status, body),
                Err(_) => Refusal::Message(401, "Could not decode JSON from response."),
            },
        }
    }

    fn wants_password_grant(&self, req: &RequestInfo) -> bool {
        let Some(uri) = &self.password_grant_uri else {
            return false;
        };
        let request_uri = match req.query {
            Some(q) => format!("{}?{q}", req.path),
            None => req.path.to_string(),
        };
        *uri == request_uri
            && req.header("content-type") == Some("application/x-www-form-urlencoded")
            && req.method == "POST"
    }

    async fn check(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        if self.wants_password_grant(req) {
            return self.password_grant(ctx).await.into();
        }
        let Some(token) = req.header("authorization") else {
            return Refusal::Message(401, "Missing JWT token in request").into();
        };
        let token = match token.get(..7) {
            Some("Bearer " | "bearer ") => token.to_string(),
            _ => format!("Bearer {token}"),
        };
        match self.evaluate(req, &token).await {
            Some(refusal) => refusal.into(),
            None => Outcome::Continue,
        }
    }
}

impl Plugin for AuthzKeycloak {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2000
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
        Box::pin(self.check(req, ctx))
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.password_grant_uri
            .as_ref()
            .map(|_| self.max_req_body_size)
    }
}

/// Test helper: forgets the cached service account sessions.
#[cfg(test)]
fn forget_sessions() {
    sessions().lock().unwrap().clear();
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req, Seen};
    use crate::plugins::RequestBody;
    use serde_json::json;

    /// A Keycloak stand-in: `answer` gets the request line and body.
    fn keycloak(answer: impl Fn(&str, &str) -> (u16, String) + Send + 'static) -> (String, Seen) {
        http_server(move |raw| {
            let (head, body) = raw.split_once("\r\n\r\n").unwrap_or((raw, ""));
            let line = head.lines().next().unwrap_or_default();
            let (status, body) = answer(line, body);
            http_response(status, &[("content-type", "application/json")], &body)
        })
    }

    fn form(raw: &str) -> Vec<(String, String)> {
        let body = raw.split_once("\r\n\r\n").map_or("", |(_, b)| b);
        body.split('&')
            .filter(|p| !p.is_empty())
            .map(|p| {
                let (k, v) = p.split_once('=').unwrap_or((p, ""));
                let d = |s: &str| {
                    crate::plugins::security::request_validation::decode_form(
                        format!("x={s}").as_bytes(),
                    )["x"]
                        .as_str()
                        .unwrap()
                        .to_string()
                };
                (k.to_string(), d(v))
            })
            .collect()
    }

    fn header<'a>(raw: &'a str, name: &str) -> Option<&'a str> {
        raw.lines().find_map(|l| {
            let (k, v) = l.split_once(':')?;
            k.eq_ignore_ascii_case(name).then(|| v.trim())
        })
    }

    fn plugin(conf: Value) -> AuthzKeycloak {
        AuthzKeycloak::from_conf(&conf).unwrap()
    }

    fn run(p: &AuthzKeycloak, req: &Req) -> Outcome {
        block_on(p.access_io(
            &req.info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        ))
    }

    fn reply(out: Outcome) -> (u16, String, Vec<(String, String)>) {
        match out {
            Outcome::Reply(r) => (r.status, r.body, r.headers),
            Outcome::Continue => panic!("expected a reply"),
        }
    }

    fn bearer(token: &str) -> Req {
        Req::get("/orders/1").header("authorization", token)
    }

    #[test]
    fn granted_permissions_let_the_request_through() {
        let (addr, seen) = keycloak(|_, _| {
            (
                200,
                json!([{"rsid": "r1", "rsname": "orders", "scopes": ["read", "GET"]},
                         {"rsname": "reports", "scopes": ["GET"]}])
                .to_string(),
            )
        });
        let p = plugin(
            json!({"client_id": "fuse", "token_endpoint": format!("http://{addr}/token"),
            "permissions": ["orders#read", " reports "], "http_method_as_scope": true}),
        );
        assert!(matches!(run(&p, &bearer("t0")), Outcome::Continue));
        let raw = &seen.lock().unwrap()[0];
        assert!(raw.starts_with("POST /token "));
        assert_eq!(header(raw, "authorization"), Some("Bearer t0"));
        assert_eq!(
            header(raw, "content-type"),
            Some("application/x-www-form-urlencoded")
        );
        assert_eq!(
            form(raw),
            [
                ("grant_type", UMA_TICKET),
                ("audience", "fuse"),
                ("response_mode", "permissions"),
                ("permission", "orders#read,GET"),
                ("permission", "reports#GET")
            ]
            .map(|(k, v)| (k.to_string(), v.to_string()))
        );
    }

    #[test]
    fn a_permission_missing_a_scope_is_refused() {
        let (addr, _) = keycloak(|_, _| {
            (
                200,
                json!([{"rsname": "orders", "scopes": ["read"]}]).to_string(),
            )
        });
        let url = format!("http://{addr}/token");
        let p = plugin(json!({"client_id": "fuse", "token_endpoint": url,
            "permissions": ["orders#read,write"]}));
        let (status, body, headers) = reply(run(&p, &bearer("Bearer t")));
        assert_eq!((status, body.as_str()), (403, NOT_AUTHORIZED));
        assert_eq!(
            headers,
            [("content-type".to_string(), "text/plain".to_string())]
        );
        // with a redirect
        let p = plugin(json!({"client_id": "fuse", "token_endpoint": url,
            "permissions": ["orders#read,write"], "access_denied_redirect_uri": "https://x/denied"}));
        let (status, _, headers) = reply(run(&p, &bearer("Bearer t")));
        assert_eq!(status, 307);
        assert!(headers.contains(&("location".to_string(), "https://x/denied".to_string())));
        // an empty resource matches any granted one
        let p =
            plugin(json!({"client_id": "fuse", "token_endpoint": url, "permissions": ["#read"]}));
        assert!(matches!(run(&p, &bearer("Bearer t")), Outcome::Continue));
    }

    #[test]
    fn keycloak_refusals_are_passed_on() {
        let (addr, _) = keycloak(|_, body| {
            let status = if body.contains("p403") {
                403
            } else if body.contains("p401") {
                401
            } else {
                500
            };
            (status, format!("{{\"error\":\"e{status}\"}}"))
        });
        let url = format!("http://{addr}/token");
        for (perm, status) in [("p403", 403), ("p401", 401), ("p500", 500)] {
            let p =
                plugin(json!({"client_id": "fuse", "token_endpoint": url, "permissions": [perm]}));
            let (got, body, _) = reply(run(&p, &bearer("Bearer t")));
            assert_eq!(
                (got, body),
                (status, format!("{{\"error\":\"e{status}\"}}"))
            );
        }
        // a 403 with a redirect configured redirects
        let p = plugin(
            json!({"client_id": "fuse", "token_endpoint": url, "permissions": ["p403"],
            "access_denied_redirect_uri": "/denied"}),
        );
        assert_eq!(reply(run(&p, &bearer("Bearer t"))).0, 307);
    }

    #[test]
    fn no_permissions() {
        let (addr, seen) = keycloak(|_, _| (200, "[]".into()));
        let url = format!("http://{addr}/token");
        let p = plugin(json!({"client_id": "fuse", "token_endpoint": url}));
        assert_eq!(reply(run(&p, &bearer("Bearer t"))).1, NOT_AUTHORIZED);
        assert!(seen.lock().unwrap().is_empty());
        // permissive: Keycloak is asked, without permissions
        let p = plugin(json!({"client_id": "fuse", "token_endpoint": url,
            "policy_enforcement_mode": "PERMISSIVE"}));
        assert!(matches!(run(&p, &bearer("Bearer t")), Outcome::Continue));
        assert!(!form(&seen.lock().unwrap()[0])
            .iter()
            .any(|(k, _)| k == "permission"));
    }

    #[test]
    fn a_missing_token_and_unreachable_servers() {
        let p = plugin(
            json!({"client_id": "fuse", "token_endpoint": "http://127.0.0.1:1/token",
            "permissions": ["a"]}),
        );
        let (status, body, _) = reply(run(&p, &Req::get("/")));
        assert_eq!(
            (status, body.as_str()),
            (401, "{\"message\":\"Missing JWT token in request\"}\n")
        );
        let (status, _, headers) = reply(run(&p, &bearer("Bearer t")));
        assert_eq!(status, 503);
        assert!(headers.iter().any(|(_, v)| v.contains("text/html")));
        let p = plugin(
            json!({"client_id": "fuse", "discovery": "http://127.0.0.1:1/.well-known",
            "permissions": ["a"]}),
        );
        let (status, body, _) = reply(run(&p, &bearer("Bearer t")));
        assert_eq!(
            (status, body.as_str()),
            (503, "Accessing discovery URL (http://127.0.0.1:1/.well-known) failed: connection refused")
        );
    }

    #[test]
    fn endpoints_are_discovered_once() {
        let (addr, seen) = keycloak(move |line, _| {
            if line.starts_with("GET /disc") {
                (
                    200,
                    json!({"token_endpoint": format!("http://{}/tok", "HOST")}).to_string(),
                )
            } else {
                (200, json!([{"rsname": "a"}]).to_string())
            }
        });
        // the discovery document names the stand-in itself
        let doc_addr = addr.clone();
        let (disc, disc_seen) = keycloak(move |_, _| {
            (
                200,
                json!({"token_endpoint": format!("http://{doc_addr}/tok")}).to_string(),
            )
        });
        let p = plugin(
            json!({"client_id": "fuse", "discovery": format!("http://{disc}/disc"),
            "permissions": ["a"]}),
        );
        assert!(matches!(run(&p, &bearer("Bearer t")), Outcome::Continue));
        assert!(matches!(run(&p, &bearer("Bearer t")), Outcome::Continue));
        assert_eq!(disc_seen.lock().unwrap().len(), 1);
        assert_eq!(seen.lock().unwrap().len(), 2);
        assert!(seen.lock().unwrap()[0].starts_with("POST /tok "));
    }

    #[test]
    fn lazy_paths_ask_for_the_resources_of_the_path() {
        forget_sessions();
        let (addr, seen) = keycloak(|line, body| {
            if line.starts_with("GET /rr") {
                (200, json!(["id-1", "id-2"]).to_string())
            } else if body.contains("client_credentials") {
                (
                    200,
                    json!({"access_token": "sa", "expires_in": 60}).to_string(),
                )
            } else {
                (
                    200,
                    json!([{"rsid": "id-1"}, {"rsid": "id-2", "scopes": ["GET"]}]).to_string(),
                )
            }
        });
        let p = plugin(json!({"client_id": "lazy", "client_secret": "s3c:r",
            "token_endpoint": format!("http://{addr}/tok"),
            "resource_registration_endpoint": format!("http://{addr}/rr"),
            "lazy_load_paths": true}));
        for _ in 0..2 {
            assert!(matches!(run(&p, &bearer("Bearer t")), Outcome::Continue));
        }
        let seen = seen.lock().unwrap();
        // one service account token for both requests
        assert_eq!(seen.len(), 5);
        assert_eq!(
            form(&seen[0]),
            [
                ("grant_type", "client_credentials"),
                ("client_id", "lazy"),
                ("client_secret", "s3c:r")
            ]
            .map(|(k, v)| (k.to_string(), v.to_string()))
        );
        assert!(seen[1].starts_with("GET /rr?uri=%2Forders%2F1&matchingUri=true "));
        assert_eq!(header(&seen[1], "authorization"), Some("Bearer sa"));
        let perms: Vec<_> = form(&seen[2])
            .into_iter()
            .filter(|(k, _)| k == "permission")
            .collect();
        assert_eq!(perms.len(), 2);
        // no resource for the path: refused when enforcing
        drop(seen);
        let (addr, _) = keycloak(|line, _| {
            if line.starts_with("GET") {
                (200, "[]".into())
            } else {
                (200, json!({"access_token": "sa2"}).to_string())
            }
        });
        let p = plugin(
            json!({"client_id": "lazy2", "token_endpoint": format!("http://{addr}/tok"),
            "resource_registration_endpoint": format!("http://{addr}/rr"), "lazy_load_paths": true}),
        );
        assert_eq!(reply(run(&p, &bearer("Bearer t"))).1, NOT_AUTHORIZED);
    }

    #[test]
    fn a_service_account_token_refused() {
        forget_sessions();
        let (addr, _) = keycloak(|_, _| (401, "{\"error\":\"unauthorized_client\"}".into()));
        let p = plugin(
            json!({"client_id": "bad", "token_endpoint": format!("http://{addr}/tok"),
            "resource_registration_endpoint": format!("http://{addr}/rr"), "lazy_load_paths": true}),
        );
        let (status, body, _) = reply(run(&p, &bearer("Bearer t")));
        assert_eq!(status, 503);
        assert_eq!(
            body,
            "Could not decode JSON from token endpoint: response indicates failure, status=401, \
             body={\"error\":\"unauthorized_client\"}"
        );
    }

    fn form_post(uri: &str, body: &str) -> (Req, PluginCtx) {
        let mut req = Req::get(uri).header("content-type", "application/x-www-form-urlencoded");
        req.method = "POST".into();
        let ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: body.as_bytes().to_vec().into(),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..PluginCtx::default()
        };
        (req, ctx)
    }

    #[test]
    fn the_password_grant_uri_answers_a_token() {
        let (addr, seen) = keycloak(|_, body| {
            if body.contains("password=good") {
                (200, "{\"access_token\":\"u\"}".into())
            } else {
                (401, "{\"error\":\"invalid_grant\"}".into())
            }
        });
        let p = plugin(json!({"client_id": "fuse", "client_secret": "cs",
            "token_endpoint": format!("http://{addr}/tok"),
            "password_grant_token_generation_incoming_uri": "/login"}));
        assert_eq!(p.request_body_limit(), Some(64 * 1024 * 1024));
        let ask = |body: &str| {
            let (req, mut ctx) = form_post("/login", body);
            reply(block_on(p.access_io(
                &req.info(),
                &mut ctx,
                &Consumers::default(),
            )))
        };
        let (status, body, _) = ask("username=ann&password=good");
        assert_eq!((status, body.as_str()), (200, "{\"access_token\":\"u\"}"));
        assert_eq!(
            form(&seen.lock().unwrap()[0]),
            [
                ("grant_type", "password"),
                ("client_id", "fuse"),
                ("client_secret", "cs"),
                ("username", "ann"),
                ("password", "good")
            ]
            .map(|(k, v)| (k.to_string(), v.to_string()))
        );
        assert_eq!(
            ask("username=ann&password=bad").1,
            "{\"message\":\"Could not decode JSON from response.\"}\n"
        );
        assert_eq!(
            ask("password=x"),
            (
                422,
                "{\"message\":\"username is missing.\"}\n".into(),
                vec![("content-type".into(), "application/json".into())]
            )
        );
        assert_eq!(
            ask("username=x").1,
            "{\"message\":\"password is missing.\"}\n"
        );
        // anything else on that URI needs a token
        let mut req = Req::get("/login");
        req.method = "POST".into();
        assert_eq!(reply(run(&p, &req)).0, 401);
    }

    #[test]
    fn configuration() {
        let bad = [
            json!({"token_endpoint": "http://k/t"}),
            json!({"client_id": "c"}),
            json!({"client_id": "c", "token_endpoint": "http://k/t", "lazy_load_paths": true}),
            json!({"client_id": "c", "token_endpoint": "http://k/t", "timeout": 999}),
            json!({"client_id": "c", "token_endpoint": "http://k/t", "permissions": ["a", "a"]}),
            json!({"client_id": "c", "token_endpoint": "http://k/t", "policy_enforcement_mode": "X"}),
            json!({"client_id": "c", "token_endpoint": "http://k/t", "grant_type": "password"}),
            json!({"client_id": "", "token_endpoint": "http://k/t"}),
        ];
        for conf in bad {
            assert!(AuthzKeycloak::from_conf(&conf).is_err(), "{conf}");
        }
        assert!(
            AuthzKeycloak::from_conf(&json!({"client_id": "c", "discovery": "http://k/d",
            "lazy_load_paths": true}))
            .is_ok()
        );
        assert_eq!(
            parse_permission(" res # a, ,b "),
            ("res".to_string(), vec!["a".to_string(), "b".to_string()])
        );
    }
}
