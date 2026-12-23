// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Signing and tokens for cloud APIs, shared by the secret managers and the
//! AI providers: AWS Signature Version 4 and Google service account tokens.

use crate::plugins::observability::civil;
use openssl::hash::{hash, MessageDigest};
use openssl::pkey::PKey;
use openssl::sign::Signer;
use serde_json::{json, Value};
use std::time::{SystemTime, UNIX_EPOCH};

pub fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

pub fn hmac_sha256(key: &[u8], data: &[u8]) -> Vec<u8> {
    PKey::hmac(key)
        .and_then(|k| {
            let mut s = Signer::new(MessageDigest::sha256(), &k)?;
            s.update(data)?;
            s.sign_to_vec()
        })
        .unwrap_or_default()
}

pub fn sha256_hex(data: &[u8]) -> String {
    hash(MessageDigest::sha256(), data)
        .map(|d| hex(&d))
        .unwrap_or_default()
}

pub fn amz_date(secs: i64) -> String {
    let (y, mo, d, h, mi, s) = civil(secs);
    format!("{y:04}{mo:02}{d:02}T{h:02}{mi:02}{s:02}Z")
}

/// AWS Signature Version 4: the Authorization header of a request whose
/// headers (lower-case names) include host and x-amz-date.
pub fn sigv4(
    method: &str,
    path: &str,
    query: &str,
    headers: &[(&str, &str)],
    body: &[u8],
    (access_key, secret_key): (&str, &str),
    (region, service): (&str, &str),
) -> String {
    let mut headers: Vec<(&str, &str)> = headers.to_vec();
    headers.sort();
    let canonical_headers: String = headers
        .iter()
        .map(|(k, v)| format!("{k}:{}\n", v.trim()))
        .collect();
    let signed: Vec<&str> = headers.iter().map(|(k, _)| *k).collect();
    let signed = signed.join(";");
    let canonical = format!(
        "{method}\n{path}\n{query}\n{canonical_headers}\n{signed}\n{}",
        sha256_hex(body)
    );
    let date = headers
        .iter()
        .find(|(k, _)| *k == "x-amz-date")
        .map(|(_, v)| *v)
        .unwrap_or_default();
    let day = &date[..8.min(date.len())];
    let scope = format!("{day}/{region}/{service}/aws4_request");
    let to_sign = format!(
        "AWS4-HMAC-SHA256\n{date}\n{scope}\n{}",
        sha256_hex(canonical.as_bytes())
    );
    let mut key = hmac_sha256(format!("AWS4{secret_key}").as_bytes(), day.as_bytes());
    for part in [region, service, "aws4_request"] {
        key = hmac_sha256(&key, part.as_bytes());
    }
    let signature = hex(&hmac_sha256(&key, to_sign.as_bytes()));
    format!("AWS4-HMAC-SHA256 Credential={access_key}/{scope}, SignedHeaders={signed}, Signature={signature}")
}

pub fn now_secs() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or_default()
}

/// The client for token requests (a minute's timeout, as lua-resty-http).
pub fn http() -> &'static reqwest::Client {
    static CLIENT: std::sync::OnceLock<reqwest::Client> = std::sync::OnceLock::new();
    CLIENT.get_or_init(|| {
        reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(60))
            .build()
            .unwrap_or_default()
    })
}

/// A Google OAuth access token, as the token endpoint answers it.
#[derive(Debug, Clone, PartialEq)]
pub struct GoogleToken {
    pub token: String,
    pub kind: String,
    /// Seconds from when it was asked for.
    pub expires_in: i64,
}

/// Exchanges a service account's signed assertion for an access token
/// (`apisix.utils.google-cloud-oauth`).
pub async fn google_token(
    http: &reqwest::Client,
    email: &str,
    private_key: &str,
    token_uri: &str,
    scope: &str,
) -> Result<GoogleToken, String> {
    let now = now_secs();
    let claims = json!({"iss": email, "aud": token_uri, "scope": scope,
        "iat": now, "exp": now + 3600});
    let jwt = jsonwebtoken::EncodingKey::from_rsa_pem(private_key.as_bytes())
        .and_then(|k| {
            jsonwebtoken::encode(
                &jsonwebtoken::Header::new(jsonwebtoken::Algorithm::RS256),
                &claims,
                &k,
            )
        })
        .map_err(|e| format!("failed to sign the google oauth assertion: {e}"))?;
    let resp = http
        .post(token_uri)
        .form(&[
            ("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer"),
            ("assertion", jwt.as_str()),
        ])
        .send()
        .await
        .map_err(|e| e.to_string())?;
    let ok = resp.status().is_success();
    let body: Value = resp.json().await.unwrap_or(Value::Null);
    let t = body.get("access_token").and_then(Value::as_str);
    let (Some(t), true) = (t, ok) else {
        return Err("failed to get google oauth token".into());
    };
    Ok(GoogleToken {
        token: t.to_string(),
        kind: body
            .get("token_type")
            .and_then(Value::as_str)
            .unwrap_or("Bearer")
            .to_string(),
        expires_in: body.get("expires_in").and_then(Value::as_i64).unwrap_or(0),
    })
}
