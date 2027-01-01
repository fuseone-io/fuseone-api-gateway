// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Secret references in the configuration, as APISIX 3.21 resolves them:
//! `$env://NAME` (or `$ENV://NAME/field` for a field of a JSON value) and
//! `$secret://<manager>/<id>/<key>`, the manager's settings being the
//! `secrets` resource `<manager>/<id>`: HashiCorp Vault (KV), AWS Secrets
//! Manager and GCP Secret Manager.
//! A manager may also authenticate with the identity of the workload the
//! data plane runs as instead of credentials (see `workload`).
//!
//! References are resolved in plugin settings (routes, services, consumers,
//! plugin configs, global rules, consumer groups) and certificates, when a
//! snapshot is composed: plugins only ever see values. Values are cached for
//! 300 seconds, a missing one for 60 (APISIX's defaults), and a value whose
//! refresh fails is kept until the manager answers again. A reference that
//! cannot be resolved stays as it is (as in APISIX), except in a consumer's
//! credentials: that consumer loses the credential (APISIX skips it), so the
//! reference itself never authenticates anyone.

use crate::cloud::{amz_date, google_token, now_secs, sigv4};
use crate::config::Snapshot;
use crate::plugins::AUTH_PLUGINS;
use base64::Engine;
use log::{error, warn};
use serde_json::{json, Map, Value};
use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

mod workload;

const SECRET_PREFIX: &str = "$secret://";
const ENV_PREFIX: &str = "$ENV://";
const TTL: Duration = Duration::from_secs(300);
const NEG_TTL: Duration = Duration::from_secs(60);

/// A parsed reference.
#[derive(Debug, Clone, PartialEq)]
enum Ref {
    Env {
        key: String,
        sub_key: String,
    },
    Secret {
        manager: String,
        id: String,
        key: String,
    },
}

/// Whether `s` is a reference, as APISIX's `is_secret_ref`.
pub fn is_ref(s: &str) -> bool {
    s.starts_with(SECRET_PREFIX)
        || s.get(..ENV_PREFIX.len())
            .is_some_and(|p| p.eq_ignore_ascii_case(ENV_PREFIX))
}

/// A reference after literal text, as in `Bearer $secret://...`: the
/// text and the reference (to the end of the value). A fuseone-gw
/// extension: APISIX resolves whole values only.
fn embedded_ref(s: &str) -> Option<(&str, &str)> {
    if is_ref(s) {
        return None;
    }
    let i = s
        .match_indices('$')
        .map(|(i, _)| i)
        .find(|&i| is_ref(&s[i..]))?;
    Some((&s[..i], &s[i..]))
}

fn parse(s: &str) -> Result<Ref, String> {
    if s.get(..ENV_PREFIX.len())
        .is_some_and(|p| p.eq_ignore_ascii_case(ENV_PREFIX))
    {
        let path = &s[ENV_PREFIX.len()..];
        let (key, sub_key) = path.split_once('/').unwrap_or((path, ""));
        return Ok(Ref::Env {
            key: key.into(),
            sub_key: sub_key.into(),
        });
    }
    let path = s
        .strip_prefix(SECRET_PREFIX)
        .ok_or_else(|| format!("error secret_uri prefix: {s}"))?;
    let (manager, rest) = path
        .split_once('/')
        .ok_or("error format: no secret manager")?;
    let (id, key) = rest
        .split_once('/')
        .ok_or("error format: no secret conf id")?;
    if key.is_empty() {
        return Err("error format: no secret key id".into());
    }
    Ok(Ref::Secret {
        manager: manager.into(),
        id: id.into(),
        key: key.into(),
    })
}

/// `$env://` lookups; a JSON field when the reference names one.
fn env_value(key: &str, sub_key: &str) -> Result<Option<Value>, String> {
    let Ok(main) = std::env::var(key) else {
        return Ok(None);
    };
    if sub_key.is_empty() {
        return Ok(Some(Value::String(main)));
    }
    let v: Value = serde_json::from_str(&main)
        .map_err(|e| format!("decode failed, err: {e}, value: {main}"))?;
    Ok(v.get(sub_key).filter(|v| !v.is_null()).cloned())
}

/// A manager setting that may itself be an `$env://` reference.
fn env_or(v: Option<&Value>) -> Option<String> {
    let s = v?.as_str()?;
    if s.get(..ENV_PREFIX.len())
        .is_some_and(|p| p.eq_ignore_ascii_case(ENV_PREFIX))
    {
        if let Ok(Ref::Env { key, sub_key }) = parse(s) {
            if let Ok(Some(Value::String(v))) = env_value(&key, &sub_key) {
                return Some(v);
            }
        }
    }
    Some(s.to_string())
}

/// penlight's `path.normpath` for an absolute path.
fn normpath(path: &str) -> String {
    let mut parts: Vec<&str> = Vec::new();
    for p in path.split('/') {
        match p {
            "" | "." => {}
            ".." => {
                parts.pop();
            }
            p => parts.push(p),
        }
    }
    format!("/{}", parts.join("/"))
}

/// A GCP access token, reused until a minute before it expires.
#[derive(Clone)]
struct GcpToken {
    token: String,
    kind: String,
    expires: i64,
}

#[derive(Clone)]
struct Fetcher {
    http: reqwest::Client,
    insecure: reqwest::Client,
    gcp_tokens: Arc<Mutex<HashMap<String, GcpToken>>>,
    workload: Arc<workload::Workload>,
}

type Fetched = Result<Option<Value>, String>;

impl Fetcher {
    fn new() -> Self {
        Self::with_env(workload::Env::from_process())
    }

    fn with_env(env: workload::Env) -> Self {
        let build = |insecure: bool| {
            reqwest::Client::builder()
                .timeout(Duration::from_secs(10))
                .danger_accept_invalid_certs(insecure)
                .build()
                .unwrap_or_default()
        };
        Fetcher {
            http: build(false),
            insecure: build(true),
            gcp_tokens: Arc::default(),
            workload: Arc::new(workload::Workload::new(env)),
        }
    }

    async fn fetch(&self, r: &Ref, managers: &HashMap<String, Map<String, Value>>) -> Fetched {
        match r {
            Ref::Env { key, sub_key } => env_value(key, sub_key),
            Ref::Secret { manager, id, key } => {
                let conf = managers
                    .get(&format!("{manager}/{id}"))
                    .ok_or("no secret conf")?;
                match manager.as_str() {
                    "vault" => self.vault(conf, key).await,
                    "aws" => self.aws(conf, key).await,
                    "gcp" => self.gcp(conf, key).await,
                    m => Err(format!("no secret manager: {m}")),
                }
            }
        }
    }

    /// Vault's KV engine: `<prefix>/<path>` read, its field `<name>` taken
    /// (`key` is `<path>/<name>`). A KV version 2 answer (`data.data`) is
    /// read too, which APISIX does not.
    async fn vault(&self, conf: &Map<String, Value>, key: &str) -> Fetched {
        let (main, sub) = key
            .rsplit_once('/')
            .ok_or_else(|| format!("error key format, key: {key}"))?;
        if main.is_empty() {
            return Err(format!("can't find main key, key: {key}"));
        }
        if sub.is_empty() {
            return Err(format!("can't find sub key, key: {key}"));
        }
        let uri = conf.get("uri").and_then(Value::as_str).unwrap_or_default();
        let prefix = conf
            .get("prefix")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let url = format!("{uri}{}", normpath(&format!("/v1/{prefix}/{main}")));
        let timeout = conf.get("timeout").and_then(Value::as_f64).unwrap_or(5.0);
        let workload = workload::enabled(conf);
        let token = if workload {
            self.workload.vault(&self.http, conf).await?
        } else {
            env_or(conf.get("token")).unwrap_or_default()
        };
        let mut req = self
            .http
            .get(url)
            .timeout(Duration::from_secs_f64(timeout.max(0.001)))
            .header("X-Vault-Token", token.as_str());
        if let Some(ns) = conf.get("namespace").and_then(Value::as_str) {
            req = req.header("X-Vault-Namespace", ns);
        }
        let resp = req
            .send()
            .await
            .map_err(|e| format!("failed to retrtive data from vault kv engine: {e}"))?;
        if workload && resp.status() == reqwest::StatusCode::FORBIDDEN {
            // revoked or expired early: log in again next time
            self.workload.forget_vault(conf, &token);
            return Err(format!(
                "vault refused the token of role {}",
                conf.get("role").and_then(Value::as_str).unwrap_or_default()
            ));
        }
        let body = resp.text().await.map_err(|e| e.to_string())?;
        let ret: Value = serde_json::from_str(&body).unwrap_or(Value::Null);
        let data = ret
            .get("data")
            .filter(|d| d.is_object())
            .ok_or_else(|| format!("failed to decode result, path: {main}"))?;
        let field = match data.get(sub) {
            Some(v) if !v.is_null() => Some(v.clone()),
            _ => data
                .get("data")
                .filter(|_| data.get("metadata").is_some())
                .and_then(|d| d.get(sub))
                .filter(|v| !v.is_null())
                .cloned(),
        };
        Ok(field)
    }

    /// GetSecretValue of AWS Secrets Manager. As secret names may hold
    /// slashes, `a/b/c` is tried as the secret `a/b/c`, then the field `c`
    /// of `a/b`, then the field `b/c` of `a`, while the secret is not found.
    async fn aws(&self, conf: &Map<String, Value>, key: &str) -> Fetched {
        if key.is_empty() || key.starts_with('/') {
            return Err(format!("can't find main key, key: {key}"));
        }
        let mut main = key.to_string();
        let mut sub: Option<String> = None;
        let last_err;
        loop {
            match self.aws_get(conf, &main).await {
                Ok(s) => {
                    let Some(sub) = sub else {
                        return Ok(Some(Value::String(s)));
                    };
                    let data: Value = serde_json::from_str(&s).map_err(|e| {
                        format!("failed to decode result, secret: {main}, field: {sub}, err: {e}")
                    })?;
                    return Ok(data.get(&sub).filter(|v| !v.is_null()).cloned());
                }
                Err((e, not_found)) => {
                    if !not_found {
                        last_err = e;
                        break;
                    }
                    match main.rfind('/') {
                        Some(i) => {
                            sub = Some(key[i + 1..].to_string());
                            main = key[..i].to_string();
                        }
                        None => {
                            last_err = e;
                            break;
                        }
                    }
                }
            }
        }
        Err(format!(
            "failed to retrieve data from aws secret manager: {last_err}"
        ))
    }

    async fn aws_get(&self, conf: &Map<String, Value>, id: &str) -> Result<String, (String, bool)> {
        let region = conf
            .get("region")
            .and_then(Value::as_str)
            .unwrap_or("us-east-1");
        let default = format!("https://secretsmanager.{region}.amazonaws.com");
        let endpoint = conf
            .get("endpoint_url")
            .and_then(Value::as_str)
            .unwrap_or(&default);
        let url = reqwest::Url::parse(endpoint).map_err(|e| (e.to_string(), false))?;
        let host = match url.port() {
            Some(p) => format!("{}:{p}", url.host_str().unwrap_or_default()),
            None => url.host_str().unwrap_or_default().to_string(),
        };
        let (access, secret, token) = if workload::enabled(conf) {
            let c = self
                .workload
                .aws(&self.http, conf, region)
                .await
                .map_err(|e| (e, false))?;
            (c.access, c.secret, c.token)
        } else {
            (
                env_or(conf.get("access_key_id")).unwrap_or_default(),
                env_or(conf.get("secret_access_key")).unwrap_or_default(),
                env_or(conf.get("session_token")),
            )
        };
        let body = json!({"SecretId": id, "VersionStage": "AWSCURRENT"}).to_string();
        let date = amz_date(now_secs());
        let mut headers = vec![
            ("content-type", "application/x-amz-json-1.1"),
            ("host", host.as_str()),
            ("x-amz-date", date.as_str()),
            ("x-amz-target", "secretsmanager.GetSecretValue"),
        ];
        if let Some(t) = &token {
            headers.push(("x-amz-security-token", t.as_str()));
        }
        let auth = sigv4(
            "POST",
            "/",
            "",
            &headers,
            body.as_bytes(),
            (&access, &secret),
            (region, "secretsmanager"),
        );
        let mut req = self
            .http
            .post(format!("{}://{host}/", url.scheme()))
            .header("Authorization", auth)
            .body(body);
        for (k, v) in &headers {
            if *k != "host" {
                req = req.header(*k, *v);
            }
        }
        let resp = req.send().await.map_err(|e| (e.to_string(), false))?;
        let status = resp.status().as_u16();
        let body: Value = resp.json().await.unwrap_or(Value::Null);
        if status != 200 {
            let not_found = body
                .get("__type")
                .and_then(Value::as_str)
                .is_some_and(|t| t.contains("ResourceNotFoundException"));
            return Err((format!("invalid status code {status}, {body}"), not_found));
        }
        body.get("SecretString")
            .and_then(Value::as_str)
            .map(str::to_string)
            .ok_or(("no SecretString".into(), false))
    }

    /// The latest version of a GCP secret (`key` is `<secret>` or
    /// `<secret>/<field of its JSON>`), with an access token from a service
    /// account's key (`auth_config`, or the JSON file `auth_file`).
    async fn gcp(&self, conf: &Map<String, Value>, key: &str) -> Fetched {
        let (main, sub) = match key.split_once('/') {
            Some((m, s)) => (m, Some(s)),
            None => (key, None),
        };
        if main.is_empty() {
            return Err(format!("can't find main key, key: {key}"));
        }
        let fail = |e: String| format!("failed to retrtive data from gcp secret manager: {e}");
        let verify = conf
            .get("ssl_verify")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        let http = if verify { &self.http } else { &self.insecure };
        let (token, project, entries_uri) = if workload::enabled(conf) {
            let (b, project) = self.workload.gcp(&self.http, conf).await.map_err(fail)?;
            let entries_uri = conf
                .get("entries_uri")
                .and_then(Value::as_str)
                .unwrap_or("https://secretmanager.googleapis.com/v1")
                .to_string();
            (
                GcpToken {
                    token: b.token,
                    kind: b.kind,
                    expires: 0,
                },
                project,
                entries_uri,
            )
        } else {
            self.gcp_key_token(http, conf).await.map_err(fail)?
        };
        let url = format!("{entries_uri}/projects/{project}/secrets/{main}/versions/latest:access");
        let resp = http
            .get(url)
            .header("Content-Type", "application/json")
            .header("Authorization", format!("{} {}", token.kind, token.token))
            .send()
            .await
            .map_err(|e| fail(e.to_string()))?;
        let status = resp.status();
        let body = resp.text().await.map_err(|e| fail(e.to_string()))?;
        if !status.is_success() {
            return Err(fail(body));
        }
        let body: Value = serde_json::from_str(&body)
            .map_err(|e| fail(format!("failed to parse response data, {e}")))?;
        let data = body
            .pointer("/payload/data")
            .and_then(Value::as_str)
            .ok_or_else(|| fail("invalid payload".into()))?;
        let raw = base64::engine::general_purpose::STANDARD
            .decode(data)
            .map_err(|e| fail(e.to_string()))?;
        let value = String::from_utf8_lossy(&raw).into_owned();
        let Some(sub) = sub else {
            return Ok(Some(Value::String(value)));
        };
        let data: Value = serde_json::from_str(&value)
            .map_err(|e| format!("failed to decode result, err: {e}"))?;
        Ok(data.get(sub).filter(|v| !v.is_null()).cloned())
    }

    /// An access token of a service account's key (`auth_config`, or the
    /// JSON file `auth_file`), its project and the API's address.
    async fn gcp_key_token(
        &self,
        http: &reqwest::Client,
        conf: &Map<String, Value>,
    ) -> Result<(GcpToken, String, String), String> {
        let auth: Map<String, Value> = match (conf.get("auth_config"), conf.get("auth_file")) {
            (Some(Value::Object(a)), _) => a.clone(),
            (_, Some(Value::String(f))) => {
                let text = tokio::fs::read_to_string(f)
                    .await
                    .map_err(|e| format!("failed to read configuration, file: {f}, err: {e}"))?;
                serde_json::from_str(&text)
                    .map_err(|e| format!("config parse failure, file: {f}, err: {e}"))?
            }
            _ => return Err("no auth_config or auth_file".into()),
        };
        let text = |k: &str| auth.get(k).and_then(Value::as_str).unwrap_or_default();
        let (email, project) = (text("client_email"), text("project_id"));
        let token_uri = auth
            .get("token_uri")
            .and_then(Value::as_str)
            .unwrap_or("https://oauth2.googleapis.com/token");
        let entries_uri = auth
            .get("entries_uri")
            .and_then(Value::as_str)
            .unwrap_or("https://secretmanager.googleapis.com/v1");
        let scope = match auth.get("scope") {
            Some(Value::String(s)) => s.clone(),
            Some(Value::Array(l)) => l
                .iter()
                .filter_map(Value::as_str)
                .collect::<Vec<_>>()
                .join(" "),
            _ => "https://www.googleapis.com/auth/cloud-platform".into(),
        };
        let cache_key = format!("{email}#{project}");
        let cached = self
            .gcp_tokens
            .lock()
            .unwrap()
            .get(&cache_key)
            .filter(|t| now_secs() <= t.expires - 60)
            .cloned();
        let token = match cached {
            Some(t) => t,
            None => {
                let now = now_secs();
                let t = google_token(http, email, text("private_key"), token_uri, &scope).await?;
                let token = GcpToken {
                    token: t.token,
                    kind: t.kind,
                    expires: now + t.expires_in,
                };
                self.gcp_tokens
                    .lock()
                    .unwrap()
                    .insert(cache_key, token.clone());
                token
            }
        };
        Ok((token, project.to_string(), entries_uri.to_string()))
    }
}

struct Entry {
    value: Option<Value>,
    until: Instant,
}

/// Resolves the references of each snapshot, with a cache shared by all.
pub struct Resolver {
    fetcher: Fetcher,
    /// By reference and the settings of its manager, so that new settings
    /// are read again.
    cache: Mutex<HashMap<(String, String), Entry>>,
}

impl Default for Resolver {
    fn default() -> Self {
        Resolver {
            fetcher: Fetcher::new(),
            cache: Mutex::default(),
        }
    }
}

#[cfg(test)]
impl Resolver {
    fn with_fetcher(fetcher: Fetcher) -> Self {
        Resolver {
            fetcher,
            cache: Mutex::default(),
        }
    }

    /// Forgets the values, as their time to live had passed.
    fn clear_cache(&self) {
        self.cache.lock().unwrap().clear();
    }
}

/// Every string in a JSON value, mutably.
fn strings_mut<'a>(v: &'a mut Value, out: &mut Vec<&'a mut String>) {
    match v {
        Value::String(s) => out.push(s),
        Value::Array(l) => l.iter_mut().for_each(|v| strings_mut(v, out)),
        Value::Object(m) => m.values_mut().for_each(|v| strings_mut(v, out)),
        _ => {}
    }
}

/// The same whole or embedded reference that the resolver looks for.
pub(crate) fn contains_reference(s: &str) -> bool {
    is_ref(s) || embedded_ref(s).is_some()
}

pub(crate) fn has_ref(v: &Value) -> bool {
    match v {
        Value::String(s) => contains_reference(s),
        Value::Array(l) => l.iter().any(has_ref),
        Value::Object(m) => m.values().any(has_ref),
        _ => false,
    }
}

/// Replaces the references of `v` found in `values`.
fn substitute(v: &mut Value, values: &HashMap<String, Value>) {
    match v {
        Value::String(s) => {
            if let Some(r) = values.get(s.as_str()) {
                *v = r.clone();
            } else if let Some((text, r)) = embedded_ref(s) {
                if let Some(Value::String(value)) = values.get(r) {
                    *v = Value::String(format!("{text}{value}"));
                }
            }
        }
        Value::Array(l) => l.iter_mut().for_each(|v| substitute(v, values)),
        Value::Object(m) => m.values_mut().for_each(|v| substitute(v, values)),
        _ => {}
    }
}

impl Resolver {
    /// Resolves the references of `snapshot` in place.
    pub async fn resolve(&self, snapshot: &mut Snapshot) {
        let mut refs = HashSet::new();
        for_each_conf(snapshot, |v| {
            let mut found = Vec::new();
            strings_mut(v, &mut found);
            refs.extend(found.into_iter().filter_map(|s| {
                if is_ref(s) {
                    Some(s.clone())
                } else {
                    embedded_ref(s).map(|(_, r)| r.to_string())
                }
            }));
        });
        if refs.is_empty() {
            return;
        }
        let managers: HashMap<String, Map<String, Value>> = snapshot
            .secrets
            .iter()
            .map(|s| (s.id.clone(), s.conf.clone()))
            .collect();
        let managers = Arc::new(managers);
        let mut values = HashMap::new();
        let mut tasks = tokio::task::JoinSet::new();
        for uri in refs {
            let parsed = match parse(&uri) {
                Ok(p) => p,
                Err(e) => {
                    error!("failed to resolve secret reference {uri}: {e}");
                    continue;
                }
            };
            let manager_conf = match &parsed {
                Ref::Secret { manager, id, .. } => managers
                    .get(&format!("{manager}/{id}"))
                    .map(|c| Value::Object(c.clone()).to_string())
                    .unwrap_or_default(),
                Ref::Env { .. } => String::new(),
            };
            let key = (uri.clone(), manager_conf);
            let fresh = {
                let cache = self.cache.lock().unwrap();
                cache
                    .get(&key)
                    .filter(|e| e.until > Instant::now())
                    .map(|e| e.value.clone())
            };
            match fresh {
                Some(Some(v)) => {
                    values.insert(uri, v);
                }
                Some(None) => {}
                None => {
                    let fetcher = self.fetcher.clone();
                    let managers = managers.clone();
                    tasks.spawn(async move {
                        let got = fetcher.fetch(&parsed, &managers).await;
                        (key, got)
                    });
                }
            }
        }
        while let Some(Ok((key, got))) = tasks.join_next().await {
            let mut cache = self.cache.lock().unwrap();
            let value = match got {
                Ok(Some(v)) => {
                    cache.insert(
                        key.clone(),
                        Entry {
                            value: Some(v.clone()),
                            until: Instant::now() + TTL,
                        },
                    );
                    Some(v)
                }
                Ok(None) => {
                    error!("failed to resolve secret reference {}: no value", key.0);
                    cache.insert(
                        key.clone(),
                        Entry {
                            value: None,
                            until: Instant::now() + NEG_TTL,
                        },
                    );
                    None
                }
                Err(e) => {
                    // Keep the value the manager gave last, if any.
                    let stale = cache.get(&key).and_then(|e| e.value.clone());
                    if stale.is_some() {
                        warn!(
                            "refreshing secret reference {}: {e}; keeping its value",
                            key.0
                        );
                    } else {
                        error!("failed to resolve secret reference {}: {e}", key.0);
                    }
                    cache.insert(
                        key.clone(),
                        Entry {
                            value: stale.clone(),
                            until: Instant::now() + NEG_TTL,
                        },
                    );
                    stale
                }
            };
            if let Some(v) = value {
                values.insert(key.0, v);
            }
        }
        for_each_conf(snapshot, |v| substitute(v, &values));
        // A credential that is still a reference must not authenticate.
        for c in &mut snapshot.consumers {
            c.plugins.retain(|name, conf| {
                let keep = !(AUTH_PLUGINS.contains(&name.as_str()) && has_ref(conf));
                if !keep {
                    error!(
                        "failed to resolve secret reference in consumer auth credential, skipping {name} of consumer {}",
                        c.username
                    );
                }
                keep
            });
        }
    }
}

/// Every plugin setting and certificate of a snapshot (plugin metadata
/// aside, as in APISIX).
fn for_each_conf(s: &mut Snapshot, mut f: impl FnMut(&mut Value)) {
    let maps = s
        .routes
        .iter_mut()
        .map(|r| &mut r.plugins)
        .chain(s.services.iter_mut().map(|x| &mut x.plugins))
        .chain(s.consumers.iter_mut().map(|c| &mut c.plugins))
        .chain(s.platform_flows.iter_mut().map(|f| &mut f.plugins))
        .chain(
            s.plugin_configs
                .iter_mut()
                .chain(&mut s.global_rules)
                .chain(&mut s.consumer_groups)
                .map(|p| &mut p.plugins),
        );
    for map in maps {
        map.values_mut().for_each(&mut f);
    }
    crate::plans::policy::for_each_conf(s.plans.as_mut(), &mut f);
    for ssl in &mut s.ssls {
        let fields = ssl
            .cert
            .iter_mut()
            .chain(ssl.key.iter_mut())
            .chain(ssl.certs.iter_mut())
            .chain(ssl.keys.iter_mut());
        for field in fields {
            if is_ref(field) {
                let mut v = Value::String(std::mem::take(field));
                f(&mut v);
                *field = match v {
                    Value::String(s) => s,
                    other => other.to_string(),
                };
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn references() {
        assert!(is_ref("$secret://vault/1/a/b") && is_ref("$env://X") && is_ref("$ENV://X"));
        assert!(!is_ref("$secretx") && !is_ref("plain") && !is_ref("$en"));
        assert_eq!(
            parse("$secret://vault/1/app/db/password").unwrap(),
            Ref::Secret {
                manager: "vault".into(),
                id: "1".into(),
                key: "app/db/password".into()
            }
        );
        assert_eq!(
            parse("$Env://CONF/password").unwrap(),
            Ref::Env {
                key: "CONF".into(),
                sub_key: "password".into()
            }
        );
        assert_eq!(
            parse("$secret://vault").unwrap_err(),
            "error format: no secret manager"
        );
        assert_eq!(
            parse("$secret://vault/1").unwrap_err(),
            "error format: no secret conf id"
        );
        assert_eq!(
            parse("$secret://vault/1/").unwrap_err(),
            "error format: no secret key id"
        );
    }

    #[test]
    fn environment() {
        std::env::set_var("FOGW_TEST_PLAIN", "s3cret");
        std::env::set_var("FOGW_TEST_JSON", r#"{"user":"u","n":3}"#);
        assert_eq!(
            env_value("FOGW_TEST_PLAIN", "").unwrap(),
            Some(json!("s3cret"))
        );
        assert_eq!(env_value("FOGW_TEST_JSON", "n").unwrap(), Some(json!(3)));
        assert_eq!(env_value("FOGW_TEST_JSON", "missing").unwrap(), None);
        assert_eq!(env_value("FOGW_TEST_UNSET", "").unwrap(), None);
        assert!(env_value("FOGW_TEST_PLAIN", "x").is_err());
        assert_eq!(
            env_or(Some(&json!("$ENV://FOGW_TEST_PLAIN"))).as_deref(),
            Some("s3cret")
        );
        assert_eq!(env_or(Some(&json!("literal"))).as_deref(), Some("literal"));
    }

    #[tokio::test]
    async fn references_after_a_prefix() {
        std::env::set_var("FOGW_TEST_AI_KEY", "sk-1");
        let mut s = snapshot(json!({"routes": [{"id": "r", "uri": "/", "plugins": {
            "ai-proxy": {"auth": {"header": {
                "Authorization": "Bearer $env://FOGW_TEST_AI_KEY",
                "X-Plain": "$env://FOGW_TEST_AI_KEY",
                "X-Missing": "Bearer $env://FOGW_TEST_UNSET",
                "X-Literal": "cost $5"}}}}}]}));
        Resolver::default().resolve(&mut s).await;
        assert_eq!(
            s.routes[0].plugins["ai-proxy"]["auth"]["header"],
            json!({"Authorization": "Bearer sk-1", "X-Plain": "sk-1",
                   "X-Missing": "Bearer $env://FOGW_TEST_UNSET", "X-Literal": "cost $5"})
        );
        assert_eq!(
            embedded_ref("Bearer $env://X"),
            Some(("Bearer ", "$env://X"))
        );
        assert_eq!(embedded_ref("$env://X"), None);
        assert_eq!(
            embedded_ref("a$b $secret://vault/1/k"),
            Some(("a$b ", "$secret://vault/1/k"))
        );
    }

    #[test]
    fn paths() {
        assert_eq!(normpath("/v1/kv//apisix/./a/../b"), "/v1/kv/apisix/b");
    }

    #[test]
    fn aws_signature_v4_example() {
        // AWS's documented example (IAM ListUsers, 2015-08-30).
        let auth = sigv4(
            "GET",
            "/",
            "Action=ListUsers&Version=2010-05-08",
            &[
                (
                    "content-type",
                    "application/x-www-form-urlencoded; charset=utf-8",
                ),
                ("host", "iam.amazonaws.com"),
                ("x-amz-date", "20150830T123600Z"),
            ],
            b"",
            ("AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"),
            ("us-east-1", "iam"),
        );
        assert_eq!(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7");
        assert_eq!(amz_date(1440938160), "20150830T123600Z");
    }

    /// An HTTP server answering each request with `answer(request line,
    /// headers and body)`: (status, body).
    pub(super) async fn server(
        answer: impl Fn(&str) -> (u16, String) + Send + Sync + 'static,
    ) -> (String, tokio::sync::mpsc::UnboundedReceiver<String>) {
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = format!("http://{}", l.local_addr().unwrap());
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        let answer = Arc::new(answer);
        tokio::spawn(async move {
            loop {
                let (mut s, _) = l.accept().await.unwrap();
                let (answer, tx) = (answer.clone(), tx.clone());
                tokio::spawn(async move {
                    let mut buf = Vec::new();
                    let mut chunk = [0u8; 4096];
                    loop {
                        let n = s.read(&mut chunk).await.unwrap();
                        buf.extend_from_slice(&chunk[..n]);
                        let text = String::from_utf8_lossy(&buf).to_string();
                        if let Some(end) = text.find("\r\n\r\n") {
                            let len = text[..end]
                                .lines()
                                .find_map(|l| {
                                    l.to_lowercase()
                                        .strip_prefix("content-length: ")
                                        .map(|v| v.trim().parse::<usize>().unwrap())
                                })
                                .unwrap_or(0);
                            if buf.len() >= end + 4 + len || n == 0 {
                                break;
                            }
                        }
                        if n == 0 {
                            break;
                        }
                    }
                    let req = String::from_utf8_lossy(&buf).to_string();
                    let (status, body) = answer(&req);
                    tx.send(req).unwrap();
                    let resp = format!("HTTP/1.1 {status} X\r\ncontent-type: application/json\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{body}", body.len());
                    s.write_all(resp.as_bytes()).await.unwrap();
                });
            }
        });
        (addr, rx)
    }

    pub(super) fn snapshot(v: Value) -> Snapshot {
        Snapshot::from_json(&v.to_string()).unwrap()
    }

    #[tokio::test]
    async fn vault_kv_v1_and_v2() {
        let (uri, mut seen) = server(|req| {
            if req.starts_with("GET /v1/kv/apisix/app ") {
                (200, r#"{"data":{"key":"k-1","n":2}}"#.into())
            } else if req.starts_with("GET /v1/secret/data/app ") {
                (
                    200,
                    r#"{"data":{"data":{"key":"k-2"},"metadata":{}}}"#.into(),
                )
            } else {
                (404, r#"{"errors":[]}"#.into())
            }
        })
        .await;
        std::env::set_var("FOGW_TEST_VAULT_TOKEN", "root-token");
        let mut s = snapshot(json!({
            "secrets": [
                {"id": "vault/1", "uri": uri, "prefix": "kv/apisix", "token": "$ENV://FOGW_TEST_VAULT_TOKEN", "namespace": "ns"},
                {"id": "vault/2", "uri": uri, "prefix": "secret/data", "token": "t"}
            ],
            "routes": [{"id": "r", "uri": "/", "plugins": {"proxy-rewrite": {"headers": {"set": {
                "a": "$secret://vault/1/app/key", "b": "$secret://vault/2/app/key",
                "n": "$secret://vault/1/app/n", "missing": "$secret://vault/1/none/key"}}}}}]
        }));
        let r = Resolver::default();
        r.resolve(&mut s).await;
        let set = &s.routes[0].plugins["proxy-rewrite"]["headers"]["set"];
        assert_eq!(
            set,
            &json!({"a": "k-1", "b": "k-2", "n": 2, "missing": "$secret://vault/1/none/key"})
        );
        let mut reqs = Vec::new();
        while let Ok(r) = seen.try_recv() {
            reqs.push(r);
        }
        let first = reqs
            .iter()
            .find(|r| r.contains("/v1/kv/apisix/app"))
            .unwrap()
            .to_lowercase();
        assert!(
            first.contains("x-vault-token: root-token") && first.contains("x-vault-namespace: ns"),
            "{first}"
        );
        // cached: no request the second time
        let n = reqs.len();
        let mut again = snapshot(
            json!({"secrets": [{"id": "vault/1", "uri": uri, "prefix": "kv/apisix", "token": "$ENV://FOGW_TEST_VAULT_TOKEN", "namespace": "ns"}],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"x": "$secret://vault/1/app/key"}}}]}),
        );
        r.resolve(&mut again).await;
        assert_eq!(again.routes[0].plugins["p"]["x"], "k-1");
        assert!(seen.try_recv().is_err(), "{n} requests, then more");
    }

    #[tokio::test]
    async fn stale_values_survive_a_failing_manager_and_credentials_fail_closed() {
        let r = Resolver::default();
        let key = ("$secret://vault/1/app/key".to_string(), {
            let conf = json!({"uri": "http://127.0.0.1:1", "prefix": "kv", "token": "t"});
            conf.to_string()
        });
        r.cache.lock().unwrap().insert(
            key,
            Entry {
                value: Some(json!("old")),
                until: Instant::now(),
            },
        );
        let mut s = snapshot(json!({
            "secrets": [{"id": "vault/1", "uri": "http://127.0.0.1:1", "prefix": "kv", "token": "t"}],
            "consumers": [
                {"username": "kept", "plugins": {"key-auth": {"key": "$secret://vault/1/app/key"}}},
                {"username": "dropped", "plugins": {
                    "key-auth": {"key": "$secret://vault/1/gone/key"},
                    "limit-count": {"count": 1, "time_window": 1}}}
            ]
        }));
        r.resolve(&mut s).await;
        assert_eq!(s.consumers[0].plugins["key-auth"]["key"], "old");
        assert!(!s.consumers[1].plugins.contains_key("key-auth"));
        assert!(s.consumers[1].plugins.contains_key("limit-count"));
    }

    #[tokio::test]
    async fn aws_secrets_manager() {
        let (uri, mut seen) = server(|req| {
            let body = req.split("\r\n\r\n").nth(1).unwrap_or_default();
            let id: Value = serde_json::from_str(body).unwrap_or_default();
            match id["SecretId"].as_str() {
                Some("app/db") => (200, r#"{"SecretString":"{\"password\":\"pw\"}"}"#.into()),
                Some("plain") => (200, r#"{"SecretString":"value"}"#.into()),
                _ => (
                    400,
                    r#"{"__type":"ResourceNotFoundException","message":"no"}"#.into(),
                ),
            }
        })
        .await;
        let mut s = snapshot(json!({
            "secrets": [{"id": "aws/1", "access_key_id": "AK", "secret_access_key": "SK",
                         "session_token": "ST", "region": "eu-west-1", "endpoint_url": uri}],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {
                "a": "$secret://aws/1/plain", "b": "$secret://aws/1/app/db/password",
                "c": "$secret://aws/1/nothing/here"}}}]
        }));
        Resolver::default().resolve(&mut s).await;
        assert_eq!(
            s.routes[0].plugins["p"],
            json!({"a": "value", "b": "pw", "c": "$secret://aws/1/nothing/here"})
        );
        let req = seen.recv().await.unwrap().to_lowercase();
        assert!(req.starts_with("post / "), "{req}");
        assert!(req.contains("x-amz-target: secretsmanager.getsecretvalue"));
        assert!(req.contains("x-amz-security-token: st"));
        assert!(
            req.contains("credential=ak/")
                && req.contains("/eu-west-1/secretsmanager/aws4_request")
        );
    }

    #[tokio::test]
    async fn gcp_secret_manager() {
        let rsa = openssl::rsa::Rsa::generate(2048).unwrap();
        let pem = String::from_utf8(rsa.private_key_to_pem().unwrap()).unwrap();
        let (uri, mut seen) = server(|req| {
            if req.starts_with("POST /token ") {
                (
                    200,
                    r#"{"access_token":"at-1","token_type":"Bearer","expires_in":3600}"#.into(),
                )
            } else if req.starts_with("GET /v1/projects/proj/secrets/app/versions/latest:access ")
                && req.to_lowercase().contains("authorization: bearer at-1")
            {
                let data = base64::engine::general_purpose::STANDARD.encode(r#"{"user":"u1"}"#);
                (200, format!(r#"{{"payload":{{"data":"{data}"}}}}"#))
            } else {
                (404, "not found".into())
            }
        })
        .await;
        let mut s = snapshot(json!({
            "secrets": [{"id": "gcp/1", "auth_config": {"client_email": "sa@proj.iam", "private_key": pem,
                "project_id": "proj", "token_uri": format!("{uri}/token"), "entries_uri": format!("{uri}/v1")}}],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {
                "whole": "$secret://gcp/1/app", "field": "$secret://gcp/1/app/user"}}}]
        }));
        Resolver::default().resolve(&mut s).await;
        assert_eq!(
            s.routes[0].plugins["p"],
            json!({"whole": r#"{"user":"u1"}"#, "field": "u1"})
        );
        let mut token_reqs = 0;
        while let Ok(r) = seen.try_recv() {
            if r.starts_with("POST /token ") {
                token_reqs += 1;
                let body = r.split("\r\n\r\n").nth(1).unwrap();
                assert!(
                    body.contains(
                        "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer"
                    ),
                    "{body}"
                );
                let jwt = body.split("assertion=").nth(1).unwrap();
                let claims = jwt.split('.').nth(1).unwrap();
                let claims: Value = serde_json::from_slice(
                    &base64::engine::general_purpose::URL_SAFE_NO_PAD
                        .decode(claims)
                        .unwrap(),
                )
                .unwrap();
                assert_eq!(claims["iss"], "sa@proj.iam");
                assert_eq!(claims["aud"], format!("{uri}/token"));
                assert_eq!(
                    claims["scope"],
                    "https://www.googleapis.com/auth/cloud-platform"
                );
                assert_eq!(
                    claims["exp"].as_i64().unwrap() - claims["iat"].as_i64().unwrap(),
                    3600
                );
            }
        }
        // both references fetched concurrently may each get a token; never more
        assert!((1..=2).contains(&token_reqs), "{token_reqs}");
    }

    #[tokio::test]
    async fn certificates() {
        std::env::set_var("FOGW_TEST_KEY", "-----BEGIN PRIVATE KEY-----");
        let mut s = snapshot(
            json!({"ssls": [{"id": "1", "cert": "c", "key": "$env://FOGW_TEST_KEY", "snis": ["a"]}]}),
        );
        Resolver::default().resolve(&mut s).await;
        assert_eq!(
            s.ssls[0].key.as_deref(),
            Some("-----BEGIN PRIVATE KEY-----")
        );
    }
}
