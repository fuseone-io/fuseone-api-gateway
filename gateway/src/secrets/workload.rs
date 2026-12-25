// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Workload identity for secret managers (`"auth_method":
//! "workload_identity"`, a fuseone-gw extension): the data plane takes its
//! identity from where it runs, so no credential is configured, stored or
//! streamed.
//!
//! - AWS: IRSA / EKS (`AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN`,
//!   exchanged with STS), then the ECS container credentials, then the EC2
//!   instance role (IMDSv2); with `role_arn`, that role is assumed on top.
//! - GCP: the metadata server (GKE workload identity, a GCE service account).
//! - Vault: the Kubernetes auth method, with the pod's service account token.
//!
//! What is obtained is held in memory only, and asked again before it
//! expires.

use crate::cloud::{amz_date, now_secs, sigv4};
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::future::Future;
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::OnceCell;

pub(super) const WORKLOAD_IDENTITY: &str = "workload_identity";

/// Whether a manager authenticates with workload identity.
pub(super) fn enabled(conf: &Map<String, Value>) -> bool {
    conf.get("auth_method").and_then(Value::as_str) == Some(WORKLOAD_IDENTITY)
}

/// Where the identity is found: the process environment, as the clouds'
/// SDKs read it.
#[derive(Clone, Debug)]
pub(super) struct Env {
    pub aws_web_identity_token_file: Option<String>,
    pub aws_role_arn: Option<String>,
    pub aws_role_session_name: Option<String>,
    pub aws_region: Option<String>,
    pub aws_sts_endpoint: Option<String>,
    pub aws_container_full_uri: Option<String>,
    pub aws_container_relative_uri: Option<String>,
    pub aws_container_token: Option<String>,
    pub aws_container_token_file: Option<String>,
    pub aws_imds_endpoint: String,
    pub aws_imds_disabled: bool,
    pub gce_metadata_host: String,
    pub k8s_token_file: String,
}

impl Env {
    pub(super) fn from_process() -> Env {
        let var = |k: &str| std::env::var(k).ok().filter(|v| !v.trim().is_empty());
        Env {
            aws_web_identity_token_file: var("AWS_WEB_IDENTITY_TOKEN_FILE"),
            aws_role_arn: var("AWS_ROLE_ARN"),
            aws_role_session_name: var("AWS_ROLE_SESSION_NAME"),
            aws_region: var("AWS_REGION").or_else(|| var("AWS_DEFAULT_REGION")),
            aws_sts_endpoint: var("AWS_ENDPOINT_URL_STS"),
            aws_container_full_uri: var("AWS_CONTAINER_CREDENTIALS_FULL_URI"),
            aws_container_relative_uri: var("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"),
            aws_container_token: var("AWS_CONTAINER_AUTHORIZATION_TOKEN"),
            aws_container_token_file: var("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"),
            aws_imds_endpoint: var("AWS_EC2_METADATA_SERVICE_ENDPOINT")
                .unwrap_or_else(|| "http://169.254.169.254".into()),
            aws_imds_disabled: var("AWS_EC2_METADATA_DISABLED")
                .is_some_and(|v| v.eq_ignore_ascii_case("true")),
            gce_metadata_host: var("GCE_METADATA_HOST")
                .unwrap_or_else(|| "metadata.google.internal".into()),
            k8s_token_file: var("FUSEONE_GW_K8S_TOKEN_FILE")
                .unwrap_or_else(|| "/var/run/secrets/kubernetes.io/serviceaccount/token".into()),
        }
    }
}

/// AWS credentials, from wherever they came.
#[derive(Clone, Debug, PartialEq)]
pub(super) struct AwsCreds {
    pub access: String,
    pub secret: String,
    pub token: Option<String>,
    /// Unix seconds; 0 when they do not expire.
    expires: i64,
}

/// A bearer token (GCP, Vault) and when to ask for a new one.
#[derive(Clone, Debug)]
pub(super) struct Bearer {
    pub token: String,
    pub kind: String,
    renew: i64,
}

/// Temporary AWS credentials are asked again five minutes before they
/// expire, as the SDKs do.
const AWS_MARGIN: i64 = 300;
/// How long a short request to a metadata endpoint may take: off its cloud,
/// such an address does not answer at all.
const METADATA_TIMEOUT: Duration = Duration::from_secs(2);

pub(super) struct Workload {
    env: Env,
    aws: IdentityCache<AwsCreds>,
    gcp: IdentityCache<Bearer>,
    project: IdentityCache<String>,
    vault: IdentityCache<Bearer>,
}

// The resolver fetches distinct secrets concurrently. Publish one pending
// exchange per identity, releasing the map lock before any network I/O.
// Waiters share failures too, but a subsequent call can retry.
type Exchange<T> = Arc<OnceCell<Result<T, String>>>;
struct IdentityCache<T>(Mutex<HashMap<String, Exchange<T>>>);

impl<T: Clone> IdentityCache<T> {
    fn new() -> Self {
        Self(Mutex::default())
    }

    async fn get<F: Future<Output = Result<T, String>>>(
        &self,
        key: &str,
        valid: impl Fn(&T) -> bool,
        fetch: impl FnOnce() -> F,
    ) -> Result<T, String> {
        let exchange = {
            let mut entries = self.0.lock().unwrap();
            let slot = entries.entry(key.to_owned()).or_default();
            if let Some(value) = slot.get() {
                match value {
                    Ok(v) if valid(v) => return Ok(v.clone()),
                    _ => *slot = Exchange::default(),
                }
            }
            Arc::clone(slot)
        };
        exchange.get_or_init(fetch).await.clone()
    }

    fn remove_if(&self, key: &str, matches: impl FnOnce(&T) -> bool) {
        let mut entries = self.0.lock().unwrap();
        if let Some(Ok(v)) = entries.get(key).and_then(|slot| slot.get()) {
            if matches(v) {
                entries.remove(key);
            }
        }
    }
}

fn text<'a>(conf: &'a Map<String, Value>, k: &str) -> Option<&'a str> {
    conf.get(k)
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
}

impl Workload {
    pub(super) fn new(env: Env) -> Self {
        Workload {
            env,
            aws: IdentityCache::new(),
            gcp: IdentityCache::new(),
            project: IdentityCache::new(),
            vault: IdentityCache::new(),
        }
    }

    /// The credentials of an AWS manager: those of the workload, or of the
    /// manager's `role_arn` assumed with them.
    pub(super) async fn aws(
        &self,
        http: &reqwest::Client,
        conf: &Map<String, Value>,
        region: &str,
    ) -> Result<AwsCreds, String> {
        let usable = |c: &AwsCreds| c.expires == 0 || now_secs() < c.expires - AWS_MARGIN;
        let source = || self.aws.get("", usable, || self.aws_workload(http, region));
        let Some(role) = text(conf, "role_arn") else {
            return source().await;
        };
        // The role may still be usable when its source needs refreshing.
        self.aws
            .get(role, usable, || async {
                let base = source().await?;
                self.assume_role(http, &base, role, region).await
            })
            .await
    }

    async fn aws_workload(&self, http: &reqwest::Client, region: &str) -> Result<AwsCreds, String> {
        let e = &self.env;
        if let (Some(file), Some(role)) = (&e.aws_web_identity_token_file, &e.aws_role_arn) {
            return self.web_identity(http, file, role, region).await;
        }
        if let Some(url) = self.container_uri() {
            return self.container(http, &url).await;
        }
        if !e.aws_imds_disabled {
            return self.imds(http).await;
        }
        Err(
            "no AWS workload identity: set AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN (IRSA), \
             or run on ECS or on EC2 with an instance role"
                .into(),
        )
    }

    fn sts(&self, region: &str) -> String {
        let region = self.env.aws_region.as_deref().unwrap_or(region);
        self.env
            .aws_sts_endpoint
            .clone()
            .unwrap_or_else(|| format!("https://sts.{region}.amazonaws.com"))
    }

    fn session_name(&self) -> String {
        self.env
            .aws_role_session_name
            .clone()
            .unwrap_or_else(|| "fuseone-gw".into())
    }

    /// AssumeRoleWithWebIdentity: the service account's token for the role's
    /// credentials (unsigned, as the token is the proof).
    async fn web_identity(
        &self,
        http: &reqwest::Client,
        file: &str,
        role: &str,
        region: &str,
    ) -> Result<AwsCreds, String> {
        let jwt = tokio::fs::read_to_string(file)
            .await
            .map_err(|e| format!("reading the web identity token {file}: {e}"))?;
        let session = self.session_name();
        let resp = http
            .post(format!("{}/", self.sts(region).trim_end_matches('/')))
            .form(&[
                ("Action", "AssumeRoleWithWebIdentity"),
                ("Version", "2011-06-15"),
                ("RoleArn", role),
                ("RoleSessionName", session.as_str()),
                ("WebIdentityToken", jwt.trim()),
            ])
            .send()
            .await
            .map_err(|e| format!("AWS STS AssumeRoleWithWebIdentity: {e}"))?;
        sts_credentials(resp, "AssumeRoleWithWebIdentity").await
    }

    /// AssumeRole, signed with the workload's credentials.
    async fn assume_role(
        &self,
        http: &reqwest::Client,
        base: &AwsCreds,
        role: &str,
        region: &str,
    ) -> Result<AwsCreds, String> {
        let endpoint = self.sts(region);
        let url = reqwest::Url::parse(&endpoint).map_err(|e| format!("{endpoint}: {e}"))?;
        let host = match url.port() {
            Some(p) => format!("{}:{p}", url.host_str().unwrap_or_default()),
            None => url.host_str().unwrap_or_default().to_string(),
        };
        let body = url::form_urlencoded::Serializer::new(String::new())
            .append_pair("Action", "AssumeRole")
            .append_pair("Version", "2011-06-15")
            .append_pair("RoleArn", role)
            .append_pair("RoleSessionName", &self.session_name())
            .finish();
        let date = amz_date(now_secs());
        let sign_region = self.env.aws_region.as_deref().unwrap_or(region);
        let mut headers = vec![
            (
                "content-type",
                "application/x-www-form-urlencoded; charset=utf-8",
            ),
            ("host", host.as_str()),
            ("x-amz-date", date.as_str()),
        ];
        if let Some(t) = &base.token {
            headers.push(("x-amz-security-token", t.as_str()));
        }
        let auth = sigv4(
            "POST",
            "/",
            "",
            &headers,
            body.as_bytes(),
            (&base.access, &base.secret),
            (sign_region, "sts"),
        );
        let mut req = http
            .post(format!("{}://{host}/", url.scheme()))
            .header("Authorization", auth)
            .body(body);
        for (k, v) in &headers {
            if *k != "host" {
                req = req.header(*k, *v);
            }
        }
        let resp = req
            .send()
            .await
            .map_err(|e| format!("AWS STS AssumeRole {role}: {e}"))?;
        sts_credentials(resp, "AssumeRole").await
    }

    // AWS uses the full URI only if the relative URI is absent.
    fn container_uri(&self) -> Option<String> {
        let e = &self.env;
        e.aws_container_relative_uri
            .as_ref()
            .map(|rel| format!("http://169.254.170.2{rel}"))
            .or_else(|| e.aws_container_full_uri.clone())
    }

    /// The ECS (or EKS Pod Identity) container credentials endpoint.
    async fn container(&self, http: &reqwest::Client, url: &str) -> Result<AwsCreds, String> {
        let e = &self.env;
        let token = match &e.aws_container_token_file {
            Some(f) => Some(
                tokio::fs::read_to_string(f)
                    .await
                    .map_err(|err| format!("reading {f}: {err}"))?
                    .trim()
                    .to_string(),
            ),
            None => e.aws_container_token.clone(),
        };
        let mut req = http.get(url).timeout(METADATA_TIMEOUT);
        if let Some(t) = token {
            req = req.header("Authorization", t);
        }
        let resp = req
            .send()
            .await
            .map_err(|err| format!("AWS container credentials: {err}"))?;
        json_credentials(resp, "AWS container credentials").await
    }

    /// The instance role, from IMDSv2.
    async fn imds(&self, http: &reqwest::Client) -> Result<AwsCreds, String> {
        let base = self.env.aws_imds_endpoint.trim_end_matches('/');
        let fail = |e: String| format!("AWS instance metadata (IMDSv2): {e}");
        let token = http
            .put(format!("{base}/latest/api/token"))
            .timeout(METADATA_TIMEOUT)
            .header("X-aws-ec2-metadata-token-ttl-seconds", "21600")
            .send()
            .await
            .and_then(reqwest::Response::error_for_status)
            .map_err(|e| fail(e.to_string()))?
            .text()
            .await
            .map_err(|e| fail(e.to_string()))?;
        let get = |path: String| {
            http.get(format!("{base}{path}"))
                .timeout(METADATA_TIMEOUT)
                .header("X-aws-ec2-metadata-token", token.trim())
                .send()
        };
        let roles = get("/latest/meta-data/iam/security-credentials/".into())
            .await
            .and_then(reqwest::Response::error_for_status)
            .map_err(|e| fail(format!("no instance role ({e})")))?
            .text()
            .await
            .map_err(|e| fail(e.to_string()))?;
        let role = roles
            .lines()
            .map(str::trim)
            .find(|l| !l.is_empty())
            .ok_or_else(|| fail("no instance role".into()))?
            .to_string();
        let resp = get(format!("/latest/meta-data/iam/security-credentials/{role}"))
            .await
            .map_err(|e| fail(e.to_string()))?;
        json_credentials(resp, "AWS instance metadata (IMDSv2)").await
    }

    /// An access token of the service account the workload runs as, and
    /// the project (the manager's `project_id`, else the workload's).
    pub(super) async fn gcp(
        &self,
        http: &reqwest::Client,
        conf: &Map<String, Value>,
    ) -> Result<(Bearer, String), String> {
        let host = &self.env.gce_metadata_host;
        let fail = |e: String| format!("GCP metadata server: {e}");
        let get = |path: String| {
            http.get(format!("http://{host}/computeMetadata/v1/{path}"))
                .timeout(METADATA_TIMEOUT)
                .header("Metadata-Flavor", "Google")
                .send()
        };
        let project = match text(conf, "project_id") {
            Some(p) => p.to_string(),
            None => {
                self.project
                    .get(
                        host,
                        |_| true,
                        || async {
                            let project = get("project/project-id".into())
                                .await
                                .and_then(reqwest::Response::error_for_status)
                                .map_err(|e| fail(e.to_string()))?
                                .text()
                                .await
                                .map_err(|e| fail(e.to_string()))?;
                            if project.trim().is_empty() {
                                return Err(fail("empty project id".into()));
                            }
                            Ok(project.trim().to_string())
                        },
                    )
                    .await?
            }
        };
        let account = text(conf, "service_account").unwrap_or("default");
        let b = self
            .gcp
            .get(
                account,
                |b| now_secs() < b.renew,
                || async {
                    let path = format!(
                        "instance/service-accounts/{}/token",
                        url::form_urlencoded::byte_serialize(account.as_bytes())
                            .collect::<String>()
                    );
                    let resp = get(path).await.map_err(|e| fail(e.to_string()))?;
                    let ok = resp.status().is_success();
                    let body: Value = resp.json().await.unwrap_or(Value::Null);
                    let (Some(token), true) =
                        (body.get("access_token").and_then(Value::as_str), ok)
                    else {
                        return Err(fail(format!("no access token for {account}")));
                    };
                    let expires_in = body.get("expires_in").and_then(Value::as_i64).unwrap_or(0);
                    let b = Bearer {
                        token: token.to_string(),
                        kind: body
                            .get("token_type")
                            .and_then(Value::as_str)
                            .unwrap_or("Bearer")
                            .to_string(),
                        renew: now_secs() + expires_in - 60,
                    };
                    Ok(b)
                },
            )
            .await?;
        Ok((b, project))
    }

    fn vault_key(conf: &Map<String, Value>) -> String {
        [
            text(conf, "uri"),
            text(conf, "namespace"),
            text(conf, "auth_mount"),
            text(conf, "role"),
        ]
        .map(Option::unwrap_or_default)
        .join("#")
    }

    /// A Vault token from the Kubernetes auth method (`auth_mount`,
    /// `kubernetes` by default, and the manager's `role`).
    pub(super) async fn vault(
        &self,
        http: &reqwest::Client,
        conf: &Map<String, Value>,
    ) -> Result<String, String> {
        let key = Self::vault_key(conf);
        self.vault
            .get(
                &key,
                |b| now_secs() < b.renew,
                || self.vault_login(http, conf),
            )
            .await
            .map(|b| b.token)
    }

    async fn vault_login(
        &self,
        http: &reqwest::Client,
        conf: &Map<String, Value>,
    ) -> Result<Bearer, String> {
        let fail = |e: String| format!("vault kubernetes login: {e}");
        let role = text(conf, "role").ok_or_else(|| fail("no role".into()))?;
        let mount = text(conf, "auth_mount")
            .unwrap_or("kubernetes")
            .trim_matches('/');
        let file = &self.env.k8s_token_file;
        let jwt = tokio::fs::read_to_string(file)
            .await
            .map_err(|e| fail(format!("reading the service account token {file}: {e}")))?;
        let uri = text(conf, "uri").unwrap_or_default().trim_end_matches('/');
        let mut req = http
            .post(format!("{uri}/v1/auth/{mount}/login"))
            .json(&serde_json::json!({"role": role, "jwt": jwt.trim()}));
        if let Some(ns) = text(conf, "namespace") {
            req = req.header("X-Vault-Namespace", ns);
        }
        let resp = req.send().await.map_err(|e| fail(e.to_string()))?;
        let status = resp.status();
        let body: Value = resp.json().await.unwrap_or(Value::Null);
        let token = body.pointer("/auth/client_token").and_then(Value::as_str);
        let (Some(token), true) = (token, status.is_success()) else {
            let errors = body.get("errors").cloned().unwrap_or(Value::Null);
            return Err(fail(format!("status {status}, {errors}")));
        };
        let lease = body
            .pointer("/auth/lease_duration")
            .and_then(Value::as_i64)
            .unwrap_or(0);
        // a token without a lease is logged in again hourly all the same
        let lease = if lease > 0 { lease } else { 3600 };
        let b = Bearer {
            token: token.to_string(),
            kind: String::new(),
            renew: now_secs() + lease * 4 / 5,
        };
        Ok(b)
    }

    /// Drops a Vault token the server refused, so the next fetch logs in.
    pub(super) fn forget_vault(&self, conf: &Map<String, Value>, refused: &str) {
        // A delayed 403 from a previous login must not evict its replacement.
        self.vault
            .remove_if(&Self::vault_key(conf), |b| b.token == refused);
    }
}

/// The text of the first `<tag>` element of an XML answer.
fn xml_tag(xml: &str, tag: &str) -> Option<String> {
    let open = format!("<{tag}>");
    let start = xml.find(&open)? + open.len();
    let end = start + xml[start..].find(&format!("</{tag}>"))?;
    Some(
        xml[start..end]
            .trim()
            .replace("&lt;", "<")
            .replace("&gt;", ">")
            .replace("&quot;", "\"")
            .replace("&apos;", "'")
            .replace("&amp;", "&"),
    )
}

async fn sts_credentials(resp: reqwest::Response, action: &str) -> Result<AwsCreds, String> {
    let status = resp.status();
    let xml = resp.text().await.map_err(|e| e.to_string())?;
    if !status.is_success() {
        let code = xml_tag(&xml, "Code").unwrap_or_default();
        let message = xml_tag(&xml, "Message").unwrap_or_default();
        return Err(format!(
            "AWS STS {action}: status {status}, {code}: {message}"
        ));
    }
    let field =
        |t: &str| xml_tag(&xml, t).ok_or_else(|| format!("AWS STS {action}: no {t} in the answer"));
    Ok(AwsCreds {
        access: field("AccessKeyId")?,
        secret: field("SecretAccessKey")?,
        token: Some(field("SessionToken")?),
        expires: parse_utc(&field("Expiration")?)
            .ok_or_else(|| format!("AWS STS {action}: bad Expiration"))?,
    })
}

/// The JSON credentials of the ECS and EC2 endpoints.
async fn json_credentials(resp: reqwest::Response, what: &str) -> Result<AwsCreds, String> {
    let status = resp.status();
    let body: Value = resp.json().await.unwrap_or(Value::Null);
    let field = |k: &str| body.get(k).and_then(Value::as_str).map(str::to_string);
    let (Some(access), Some(secret), true) = (
        field("AccessKeyId"),
        field("SecretAccessKey"),
        status.is_success(),
    ) else {
        let why = field("Message")
            .or_else(|| field("Code"))
            .unwrap_or_default();
        return Err(format!("{what}: status {status} {why}"));
    };
    let expires = match field("Expiration") {
        Some(e) => parse_utc(&e).ok_or_else(|| format!("{what}: bad Expiration {e}"))?,
        None => 0,
    };
    Ok(AwsCreds {
        access,
        secret,
        token: field("Token"),
        expires,
    })
}

/// Unix seconds of an RFC 3339 UTC time (`2026-12-25T03:00:00Z`, with or
/// without fractions, `Z` or `+00:00`).
fn parse_utc(s: &str) -> Option<i64> {
    let s = s.trim();
    let s = s.strip_suffix('Z').or_else(|| s.strip_suffix("+00:00"))?;
    let (date, time) = s.split_once('T')?;
    let mut d = date.splitn(3, '-').map(|p| p.parse::<i64>().ok());
    let (y, m, day) = (d.next()??, d.next()??, d.next()??);
    let time = time.split('.').next()?;
    let mut t = time.splitn(3, ':').map(|p| p.parse::<i64>().ok());
    let (h, mi, sec) = (t.next()??, t.next()??, t.next()??);
    if !(1..=12).contains(&m) || !(1..=31).contains(&day) || h > 23 || mi > 59 || sec > 60 {
        return None;
    }
    // days from the civil date (Howard Hinnant)
    let y = if m <= 2 { y - 1 } else { y };
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let mp = (m + 9) % 12;
    let doy = (153 * mp + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146097 + doe - 719468;
    Some(days * 86400 + h * 3600 + mi * 60 + sec)
}

#[cfg(test)]
mod tests {
    use super::super::tests::{server, snapshot};
    use super::super::{Fetcher, Resolver};
    use super::*;
    use base64::Engine;
    use serde_json::json;

    fn env() -> Env {
        Env {
            aws_web_identity_token_file: None,
            aws_role_arn: None,
            aws_role_session_name: None,
            aws_region: None,
            aws_sts_endpoint: None,
            aws_container_full_uri: None,
            aws_container_relative_uri: None,
            aws_container_token: None,
            aws_container_token_file: None,
            aws_imds_endpoint: "http://127.0.0.1:9".into(),
            aws_imds_disabled: true,
            gce_metadata_host: "127.0.0.1:9".into(),
            k8s_token_file: "/nonexistent".into(),
        }
    }

    fn file(content: &str) -> (tempfile::TempDir, String) {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("token");
        std::fs::write(&path, content).unwrap();
        let path = path.to_string_lossy().into_owned();
        (dir, path)
    }

    fn resolver(env: Env) -> Resolver {
        Resolver::with_fetcher(Fetcher::with_env(env))
    }

    const STS_OK: &str = "<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult>\
        <Credentials><AccessKeyId>ASIAWEB</AccessKeyId><SecretAccessKey>web-secret</SecretAccessKey>\
        <SessionToken>web+token/=</SessionToken><Expiration>2999-01-01T00:00:00Z</Expiration>\
        </Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>";

    /// A Secrets Manager that answers `plain` to anyone, and STS.
    fn aws_answer(req: &str) -> (u16, String) {
        let lower = req.to_lowercase();
        if lower.contains("x-amz-target: secretsmanager.getsecretvalue") {
            (200, r#"{"SecretString":"value"}"#.into())
        } else if req.contains("Action=AssumeRoleWithWebIdentity") {
            (200, STS_OK.into())
        } else if req.contains("Action=AssumeRole&") {
            (
                200,
                STS_OK
                    .replace("ASIAWEB", "ASIAROLE")
                    .replace("web+token/=", "role-token"),
            )
        } else {
            (404, String::new())
        }
    }

    fn aws_manager(uri: &str, extra: Value) -> Value {
        let mut m = json!({"id": "aws/wi", "auth_method": "workload_identity",
            "region": "eu-west-1", "endpoint_url": uri});
        m.as_object_mut()
            .unwrap()
            .extend(extra.as_object().unwrap().clone());
        m
    }

    async fn requests(seen: &mut tokio::sync::mpsc::UnboundedReceiver<String>) -> Vec<String> {
        let mut out = Vec::new();
        while let Ok(r) = seen.try_recv() {
            out.push(r);
        }
        out
    }

    #[tokio::test]
    async fn aws_irsa_exchanges_the_service_account_token_with_sts() {
        let (uri, mut seen) = server(aws_answer).await;
        let (_dir, token) = file("sa-jwt\n");
        let mut e = env();
        e.aws_web_identity_token_file = Some(token);
        e.aws_role_arn = Some("arn:aws:iam::1:role/gw".into());
        e.aws_sts_endpoint = Some(uri.clone());
        let r = resolver(e);
        let mut s = snapshot(json!({"secrets": [aws_manager(&uri, json!({}))],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://aws/wi/plain"}}}]}));
        r.resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "value");
        let reqs = requests(&mut seen).await;
        let sts = reqs
            .iter()
            .find(|r| r.contains("AssumeRoleWithWebIdentity"))
            .expect("STS asked");
        assert!(
            sts.contains("WebIdentityToken=sa-jwt&") || sts.ends_with("WebIdentityToken=sa-jwt")
        );
        assert!(sts.contains("RoleArn=arn%3Aaws%3Aiam%3A%3A1%3Arole%2Fgw"));
        assert!(!sts.to_lowercase().contains("authorization:"));
        let get = reqs
            .iter()
            .find(|r| r.to_lowercase().contains("secretsmanager"))
            .unwrap()
            .to_lowercase();
        assert!(get.contains("credential=asiaweb/"), "{get}");
        assert!(get.contains("x-amz-security-token: web+token/="));

        // the credentials are kept: another manager's fetch asks STS no more
        let mut again = snapshot(
            json!({"secrets": [aws_manager(&uri, json!({"id": "aws/other"}))],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://aws/other/plain"}}}]}),
        );
        r.resolve(&mut again).await;
        assert_eq!(again.routes[0].plugins["p"]["a"], "value");
        let reqs = requests(&mut seen).await;
        assert!(!reqs.iter().any(|r| r.contains("AssumeRoleWithWebIdentity")));
    }

    #[test]
    fn aws_relative_container_uri_takes_precedence() {
        let mut e = env();
        e.aws_container_full_uri = Some("http://127.0.0.1/other".into());
        e.aws_container_relative_uri = Some("/v2/credentials/task".into());
        let w = Workload::new(e);
        assert_eq!(
            w.container_uri().as_deref(),
            Some("http://169.254.170.2/v2/credentials/task")
        );
    }

    #[tokio::test]
    async fn aws_container_credentials_then_an_assumed_role() {
        let (uri, mut seen) = server(|req| {
            if req.starts_with("GET /creds ") {
                if req.to_lowercase().contains("authorization: pod-token") {
                    return (
                        200,
                        r#"{"AccessKeyId":"ASIABASE","SecretAccessKey":"base-secret","Token":"base-token","Expiration":"2999-01-01T00:00:00Z"}"#.into(),
                    );
                }
                return (401, "{}".into());
            }
            aws_answer(req)
        })
        .await;
        let (_dir, token) = file("pod-token\n");
        let mut e = env();
        e.aws_container_full_uri = Some(format!("{uri}/creds"));
        e.aws_container_token_file = Some(token);
        e.aws_sts_endpoint = Some(uri.clone());
        let mut s = snapshot(
            json!({"secrets": [aws_manager(&uri, json!({"role_arn": "arn:aws:iam::2:role/reader"}))],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://aws/wi/plain"}}}]}),
        );
        resolver(e).resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "value");
        let reqs = requests(&mut seen).await;
        let assume = reqs
            .iter()
            .find(|r| r.contains("Action=AssumeRole&"))
            .expect("the role assumed")
            .to_lowercase();
        assert!(assume.contains("credential=asiabase/"), "{assume}");
        assert!(assume.contains("/eu-west-1/sts/aws4_request"));
        assert!(assume.contains("x-amz-security-token: base-token"));
        let get = reqs
            .iter()
            .find(|r| r.to_lowercase().contains("secretsmanager"))
            .unwrap()
            .to_lowercase();
        assert!(get.contains("credential=asiarole/"), "{get}");
        assert!(get.contains("x-amz-security-token: role-token"));
    }

    #[tokio::test]
    async fn aws_instance_role_from_imdsv2() {
        let (uri, mut seen) = server(|req| {
            let lower = req.to_lowercase();
            if req.starts_with("PUT /latest/api/token ") {
                assert!(lower.contains("x-aws-ec2-metadata-token-ttl-seconds: 21600"));
                return (200, "imds-token".into());
            }
            if req.starts_with("GET /latest/meta-data/iam/security-credentials/") {
                if !lower.contains("x-aws-ec2-metadata-token: imds-token") {
                    return (401, String::new());
                }
                if req.starts_with("GET /latest/meta-data/iam/security-credentials/ ") {
                    return (200, "gw-instance\n".into());
                }
                if req.starts_with("GET /latest/meta-data/iam/security-credentials/gw-instance ") {
                    return (
                        200,
                        r#"{"Code":"Success","AccessKeyId":"ASIAEC2","SecretAccessKey":"ec2-secret","Token":"ec2-token","Expiration":"2999-01-01T00:00:00Z"}"#.into(),
                    );
                }
            }
            aws_answer(req)
        })
        .await;
        let mut e = env();
        e.aws_imds_disabled = false;
        e.aws_imds_endpoint = uri.clone();
        let mut s = snapshot(json!({"secrets": [aws_manager(&uri, json!({}))],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://aws/wi/plain"}}}]}));
        resolver(e).resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "value");
        let get = requests(&mut seen)
            .await
            .into_iter()
            .find(|r| r.to_lowercase().contains("secretsmanager"))
            .unwrap()
            .to_lowercase();
        assert!(get.contains("credential=asiaec2/"), "{get}");
        assert!(get.contains("x-amz-security-token: ec2-token"));
    }

    #[tokio::test]
    async fn aws_without_a_workload_identity_fetches_nothing() {
        let (uri, mut seen) = server(aws_answer).await;
        let mut s = snapshot(json!({"secrets": [aws_manager(&uri, json!({}))],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://aws/wi/plain"}}}]}));
        resolver(env()).resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "$secret://aws/wi/plain");
        assert!(requests(&mut seen).await.is_empty());
    }

    #[tokio::test]
    async fn gcp_token_from_the_metadata_server() {
        let (uri, mut seen) = server(|req| {
            let lower = req.to_lowercase();
            if req.starts_with("GET /computeMetadata/v1/instance/service-accounts/default/token ") {
                if !lower.contains("metadata-flavor: google") {
                    return (403, String::new());
                }
                return (
                    200,
                    r#"{"access_token":"md-token","expires_in":3599,"token_type":"Bearer"}"#.into(),
                );
            }
            if req.starts_with("GET /computeMetadata/v1/project/project-id ") {
                return (200, "from-metadata".into());
            }
            if req.starts_with("GET /v1/projects/proj/secrets/app/versions/latest:access ")
                && lower.contains("authorization: bearer md-token")
            {
                let data = base64::engine::general_purpose::STANDARD.encode("v1");
                return (200, format!(r#"{{"payload":{{"data":"{data}"}}}}"#));
            }
            (404, "not found".into())
        })
        .await;
        let mut e = env();
        e.gce_metadata_host = uri.trim_start_matches("http://").to_string();
        let mut s = snapshot(json!({
            "secrets": [{"id": "gcp/wi", "auth_method": "workload_identity", "project_id": "proj",
                         "entries_uri": format!("{uri}/v1")}],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://gcp/wi/app"}}}]}));
        resolver(e).resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "v1");
        let reqs = requests(&mut seen).await;
        assert!(
            !reqs.iter().any(|r| r.contains("project-id")),
            "the manager names its project"
        );
    }

    #[tokio::test]
    async fn vault_kubernetes_login_and_a_new_one_after_a_refusal() {
        let logins = std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counted = logins.clone();
        let (uri, mut seen) = server(move |req| {
            let lower = req.to_lowercase();
            if req.starts_with("POST /v1/auth/k8s-gw/login ") {
                let n = counted.fetch_add(1, std::sync::atomic::Ordering::SeqCst) + 1;
                let body: Value =
                    serde_json::from_str(req.split("\r\n\r\n").nth(1).unwrap_or_default())
                        .unwrap_or_default();
                if body != json!({"role": "gw", "jwt": "pod-sa-jwt"}) {
                    return (400, r#"{"errors":["bad login"]}"#.into());
                }
                return (
                    200,
                    format!(r#"{{"auth":{{"client_token":"vt-{n}","lease_duration":3600}}}}"#),
                );
            }
            if req.starts_with("GET /v1/kv/app ") {
                if lower.contains("x-vault-token: vt-2") {
                    return (200, r#"{"data":{"key":"k"}}"#.into());
                }
                return (403, r#"{"errors":["permission denied"]}"#.into());
            }
            (404, "{}".into())
        })
        .await;
        let (_dir, jwt) = file("pod-sa-jwt\n");
        let mut e = env();
        e.k8s_token_file = jwt;
        let manager = json!({"id": "vault/wi", "auth_method": "workload_identity", "uri": uri,
            "prefix": "kv", "role": "gw", "auth_mount": "k8s-gw"});
        let r = resolver(e);
        // the first token is refused (revoked meanwhile, say): it is dropped
        let mut s = snapshot(json!({"secrets": [manager.clone()],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://vault/wi/app/key"}}}]}));
        r.resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "$secret://vault/wi/app/key");
        r.clear_cache();
        let mut s = snapshot(json!({"secrets": [manager],
            "routes": [{"id": "r", "uri": "/", "plugins": {"p": {"a": "$secret://vault/wi/app/key"}}}]}));
        r.resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["a"], "k");
        assert_eq!(logins.load(std::sync::atomic::Ordering::SeqCst), 2);
        let reqs = requests(&mut seen).await;
        assert!(reqs
            .iter()
            .all(|r| !r.contains("pod-sa-jwt") || r.contains("/login ")));
    }

    // Each reference needs its own read. All of them share an identity.
    async fn resolve_many(r: &Resolver, manager: Value, suffix: &str, expected: &str) {
        let id = manager["id"].as_str().unwrap();
        let keys: Vec<_> = (0..32)
            .map(|n| format!("$secret://{id}/item{n}{suffix}"))
            .collect();
        let mut s = snapshot(json!({"secrets": [manager],
            "routes": [{"id":"r","uri":"/","plugins":{"p":{"keys":keys}}}]}));
        r.resolve(&mut s).await;
        assert_eq!(s.routes[0].plugins["p"]["keys"], json!(vec![expected; 32]));
    }

    #[tokio::test]
    async fn aws_concurrent_secrets_share_both_sts_exchanges() {
        let (uri, mut seen) = server(aws_answer).await;
        let (_dir, token) = file("sa-jwt");
        let mut e = env();
        e.aws_web_identity_token_file = Some(token);
        e.aws_role_arn = Some("arn:aws:iam::1:role/gw".into());
        e.aws_sts_endpoint = Some(uri.clone());
        let m = aws_manager(&uri, json!({"role_arn":"arn:aws:iam::1:role/reader"}));
        resolve_many(&resolver(e), m, "", "value").await;
        let reqs = requests(&mut seen).await;
        let count = |s: &str| reqs.iter().filter(|r| r.contains(s)).count();
        assert_eq!(
            (
                count("Action=AssumeRoleWithWebIdentity"),
                count("Action=AssumeRole&"),
                reqs.len()
            ),
            (1, 1, 34)
        );
    }

    #[tokio::test]
    async fn vault_concurrent_secrets_share_one_login() {
        let (uri, mut seen) = server(|req| {
            if req.starts_with("POST /v1/auth/kubernetes/login ") {
                (
                    200,
                    r#"{"auth":{"client_token":"vt","lease_duration":3600}}"#.into(),
                )
            } else if req.starts_with("GET /v1/kv/item") {
                (200, r#"{"data":{"key":"ok"}}"#.into())
            } else {
                (404, "{}".into())
            }
        })
        .await;
        let (_dir, jwt) = file("sa-jwt");
        let mut e = env();
        e.k8s_token_file = jwt;
        let m = json!({"id":"vault/wi","auth_method":"workload_identity","uri":uri,"prefix":"kv","role":"gw"});
        resolve_many(&resolver(e), m, "/key", "ok").await;
        let reqs = requests(&mut seen).await;
        assert_eq!(reqs.iter().filter(|r| r.starts_with("POST ")).count(), 1);
        assert_eq!(reqs.len(), 33);
    }

    #[tokio::test]
    async fn gcp_concurrent_secrets_share_project_lookup_and_token() {
        let (uri, mut seen) = server(|req| {
            if req.starts_with("GET /computeMetadata/v1/project/project-id ") {
                (200, "test-project".into())
            } else if req
                .starts_with("GET /computeMetadata/v1/instance/service-accounts/default/token ")
            {
                (200, r#"{"access_token":"md","expires_in":3599}"#.into())
            } else if req.starts_with("GET /v1/projects/test-project/secrets/item") {
                (200, r#"{"payload":{"data":"b2s="}}"#.into())
            } else {
                (404, "{}".into())
            }
        })
        .await;
        let mut e = env();
        e.gce_metadata_host = uri.trim_start_matches("http://").into();
        let r = resolver(e);
        let m = json!({"id":"gcp/wi","auth_method":"workload_identity","entries_uri":format!("{uri}/v1")});
        let mut counts = Vec::new();
        for _ in 0..2 {
            r.clear_cache();
            resolve_many(&r, m.clone(), "", "ok").await;
            let reqs = requests(&mut seen).await;
            let count = |s: &str| reqs.iter().filter(|r| r.contains(s)).count();
            counts.push((
                count("project/project-id "),
                count("default/token "),
                reqs.len(),
            ));
        }
        assert_eq!(counts, [(1, 1, 34), (0, 0, 32)]);
    }

    #[tokio::test]
    async fn aws_uses_a_fresh_assumed_role_even_if_the_source_needs_refreshing() {
        // The source has two minutes left, the assumed role has its own lifetime.
        let (uri, mut seen) = server(|req| {
            if req.contains("Action=AssumeRoleWithWebIdentity") {
                let (y, m, d, h, i, s) = crate::plugins::observability::civil(now_secs() + 120);
                let soon = format!("{y:04}-{m:02}-{d:02}T{h:02}:{i:02}:{s:02}Z");
                (200, STS_OK.replace("2999-01-01T00:00:00Z", &soon))
            } else {
                aws_answer(req)
            }
        })
        .await;
        let (_dir, token) = file("sa-jwt");
        let mut e = env();
        e.aws_web_identity_token_file = Some(token.clone());
        e.aws_role_arn = Some("arn:aws:iam::1:role/gw".into());
        e.aws_sts_endpoint = Some(uri.clone());
        let m = aws_manager(&uri, json!({"role_arn":"arn:aws:iam::1:role/reader"}));
        let w = Workload::new(e);
        let http = reqwest::Client::new();
        let role = || w.aws(&http, m.as_object().unwrap(), "eu-west-1");
        assert_eq!(role().await.unwrap().access, "ASIAROLE");
        std::fs::remove_file(token).unwrap();
        assert_eq!(role().await.unwrap().access, "ASIAROLE");
        assert_eq!(requests(&mut seen).await.len(), 2);
    }

    #[tokio::test]
    async fn refresh_shares_a_failure_and_retries_afterwards() {
        let cache = IdentityCache::<u32>::new();
        let first = cache.get(
            "one",
            |_| true,
            || async {
                tokio::task::yield_now().await;
                Err("unavailable".into())
            },
        );
        let waiter = cache.get("one", |_| true, || async { panic!("duplicate refresh") });
        let (a, b) = tokio::join!(biased; first, waiter);
        assert_eq!(a, Err("unavailable".into()));
        assert_eq!(a, b);
        assert_eq!(cache.get("one", |_| true, || async { Ok(1) }).await, Ok(1));
        assert_eq!(cache.get("one", |_| false, || async { Ok(2) }).await, Ok(2));
        cache.remove_if("one", |value| *value == 1);
        assert_eq!(
            cache
                .get(
                    "one",
                    |_| true,
                    || async { panic!("late refusal evicted new value") }
                )
                .await,
            Ok(2)
        );
    }

    #[test]
    fn utc_times() {
        assert_eq!(parse_utc("1970-01-01T00:00:00Z"), Some(0));
        assert_eq!(parse_utc("2026-12-25T03:00:00Z"), Some(1798167600));
        assert_eq!(parse_utc("2026-12-25T03:00:00.123Z"), Some(1798167600));
        assert_eq!(parse_utc("2026-12-25T03:00:00+00:00"), Some(1798167600));
        assert_eq!(parse_utc("2024-02-29T12:00:00Z"), Some(1709208000));
        assert_eq!(parse_utc("2026-12-25 03:00:00"), None);
        assert_eq!(parse_utc("2026-13-25T03:00:00Z"), None);
    }

    #[test]
    fn xml_fields() {
        assert_eq!(
            xml_tag("<a><Code>X&amp;Y</Code></a>", "Code").as_deref(),
            Some("X&Y")
        );
        assert_eq!(xml_tag("<a></a>", "Code"), None);
    }

    #[tokio::test]
    async fn cancelled_exchange_is_retried_without_blocking_other_identities() {
        let cache = Arc::new(IdentityCache::<u32>::new());
        let c = cache.clone();
        let (started, ready) = tokio::sync::oneshot::channel();
        let leader = tokio::spawn(async move {
            c.get(
                "a",
                |_| true,
                || async {
                    started.send(()).unwrap();
                    std::future::pending().await
                },
            )
            .await
        });
        ready.await.unwrap();
        let check = async {
            let b = cache.get("b", |_| true, || async { Ok(11) }).await;
            assert_eq!(b, Ok(11));
            let waiter = cache.get("a", |_| true, || async { Ok(22) });
            let cancel = async {
                leader.abort();
                assert!(leader.await.unwrap_err().is_cancelled());
            };
            let (v, _) = tokio::join!(biased; waiter, cancel);
            assert_eq!(v, Ok(22));
            assert_eq!(
                cache.get("a", |_| true, || async { panic!() }).await,
                Ok(22)
            );
        };
        tokio::time::timeout(Duration::from_secs(3), check)
            .await
            .unwrap();
    }

    #[tokio::test]
    async fn vault_late_refusal_does_not_invalidate_second_login() {
        let calls = std::sync::atomic::AtomicUsize::new(0);
        let (uri, mut seen) = server(move |req| {
            if req.starts_with("POST /v1/auth/kubernetes/login ") {
                let n = calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst) + 1;
                (
                    200,
                    json!({"auth":{"client_token":format!("issued-{n}"),"lease_duration":3600}})
                        .to_string(),
                )
            } else {
                (404, "{}".to_string())
            }
        })
        .await;
        let (_d, file) = file("fixture");
        let mut e = env();
        e.k8s_token_file = file;
        let w = Workload::new(e);
        let http = reqwest::Client::new();
        let m = json!({"uri":uri,"role":"test","auth_method":"workload_identity"});
        let conf = m.as_object().unwrap();
        let first = w.vault(&http, conf).await.unwrap();
        assert_eq!(first, "issued-1");
        w.forget_vault(conf, &first);
        let second = w.vault(&http, conf).await.unwrap();
        assert_eq!(second, "issued-2");
        w.forget_vault(conf, &first);
        assert_eq!(w.vault(&http, conf).await.unwrap(), second);
        assert_eq!(requests(&mut seen).await.len(), 2);
    }
}
