// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `jwt-auth`: authenticates a consumer from a signed JWT. The token's key
//! claim names the consumer, whose credential holds the secret or public key.
//! Compatible with the APISIX 3.21 plugin.

use crate::plugins::auth;
use crate::plugins::{
    BuildError, Consumer, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo,
};
use base64::alphabet;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::Engine;
use jsonwebtoken::{Algorithm, DecodingKey};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::{Arc, OnceLock};
use std::time::{SystemTime, UNIX_EPOCH};

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(default)]
struct Conf {
    header: String,
    query: String,
    cookie: String,
    hide_credentials: bool,
    key_claim_name: String,
    realm: Option<String>,
    anonymous_consumer: Option<String>,
    claims_to_verify: Vec<String>,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            header: "authorization".into(),
            query: "jwt".into(),
            cookie: "jwt".into(),
            hide_credentials: false,
            key_claim_name: "key".into(),
            realm: None,
            anonymous_consumer: None,
            claims_to_verify: Vec::new(),
        }
    }
}

#[derive(Debug)]
pub struct JwtAuth {
    conf: Conf,
    realm: String,
}

/// A consumer's jwt-auth credential, ready to verify signatures.
pub struct Credential {
    algorithm: String,
    /// `None` when the configured key cannot be used: verification fails.
    key: Option<(Algorithm, DecodingKey)>,
    grace: i64,
}

impl std::fmt::Debug for Credential {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // never print key material
        f.debug_struct("Credential")
            .field("algorithm", &self.algorithm)
            .finish_non_exhaustive()
    }
}

impl JwtAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let mut c: Conf = serde_json::from_value(conf.clone())
            .map_err(|e| BuildError::Invalid(format!("jwt-auth: {e}")))?;
        if c.key_claim_name.is_empty()
            || c.claims_to_verify.iter().any(|n| n != "exp" && n != "nbf")
        {
            return Err(BuildError::Invalid(
                "jwt-auth: invalid configuration".into(),
            ));
        }
        c.header = c.header.to_ascii_lowercase();
        let realm = auth::realm("jwt-auth", c.realm.take(), "jwt")?;
        Ok(JwtAuth { conf: c, realm })
    }

    /// The token and, with hide_credentials, its removal from the request.
    fn fetch<'a>(&self, req: &'a RequestInfo, ctx: &mut PluginCtx) -> Option<&'a str> {
        let hide = self.conf.hide_credentials;
        if let Some(v) = req.header(&self.conf.header) {
            if hide {
                ctx.remove_headers.push(self.conf.header.clone());
            }
            return Some(match v.get(..7) {
                Some("Bearer ") | Some("bearer ") => &v[7..],
                _ => v,
            });
        }
        if let Some(v) = req.query_param(&self.conf.query) {
            if hide {
                ctx.remove_query_args.push(self.conf.query.clone());
            }
            return Some(v);
        }
        let v = req.cookie(&self.conf.cookie)?;
        if hide {
            ctx.redact_cookies.push(self.conf.cookie.clone());
            let rest = without_cookie(req.header("cookie").unwrap_or_default(), &self.conf.cookie);
            ctx.set_headers.push(("cookie".into(), rest));
        }
        Some(v)
    }

    fn find(
        &self,
        token: &str,
        consumers: &Consumers,
        now: i64,
    ) -> Result<Arc<Consumer>, &'static str> {
        const FAILED: &str = "failed to verify jwt";
        let parsed = parse(token).ok_or("JWT token invalid")?;
        let user_key = match parsed.payload.get(&self.conf.key_claim_name) {
            None | Some(Value::Null) | Some(Value::Bool(false)) => {
                return Err("missing user key in JWT token")
            }
            Some(v) => v.as_str().unwrap_or_default(),
        };
        let (consumer, cred) = consumers
            .by_jwt_key
            .get(user_key)
            .ok_or("Invalid user key in JWT token")?;
        if parsed.header.get("alg").and_then(Value::as_str) != Some(cred.algorithm.as_str()) {
            return Err(FAILED);
        }
        let (alg, key) = cred.key.as_ref().ok_or(FAILED)?;
        let message = &token[..parsed.signed_len];
        match jsonwebtoken::crypto::verify(parsed.signature, message.as_bytes(), key, *alg) {
            Ok(true) => {}
            _ => return Err(FAILED),
        }
        verify_claims(
            &parsed.payload,
            &self.conf.claims_to_verify,
            cred.grace,
            now,
        )
        .map_err(|_| FAILED)?;
        Ok(consumer.clone())
    }
}

struct Parsed<'a> {
    header: serde_json::Map<String, Value>,
    payload: serde_json::Map<String, Value>,
    signature: &'a str,
    /// Length of `header.payload`, the signed part of the token.
    signed_len: usize,
}

fn parse(token: &str) -> Option<Parsed<'_>> {
    let mut parts = token.split('.');
    let (h, p, sig) = (parts.next()?, parts.next()?, parts.next()?);
    if parts.next().is_some() {
        return None;
    }
    let decode = |part: &str| -> Option<serde_json::Map<String, Value>> {
        let bytes = BASE64URL.decode(part).ok()?;
        match serde_json::from_slice(&bytes).ok()? {
            Value::Object(m) => Some(m),
            _ => None,
        }
    };
    Some(Parsed {
        header: decode(h)?,
        payload: decode(p)?,
        signature: sig,
        signed_len: h.len() + 1 + p.len(),
    })
}

/// exp and nbf, as APISIX checks them: when `required` is empty, only the
/// ones present; otherwise the listed ones must be present.
fn verify_claims(
    payload: &serde_json::Map<String, Value>,
    required: &[String],
    grace: i64,
    now: i64,
) -> Result<(), String> {
    let names: Vec<&str> = if required.is_empty() {
        vec!["nbf", "exp"]
    } else {
        required.iter().map(String::as_str).collect()
    };
    for name in names {
        let value = match payload.get(name) {
            None if required.is_empty() => continue,
            None => return Err(format!("claim {name} is missing")),
            Some(v) => v.as_f64().ok_or(format!("claim {name} is not a number"))?,
        };
        let ok = match name {
            "exp" => value > (now - grace) as f64,
            _ => value < (now + grace) as f64,
        };
        if !ok {
            return Err(format!("claim {name} not valid"));
        }
    }
    Ok(())
}

/// The Cookie header without `name`, rebuilt as APISIX does.
fn without_cookie(header: &str, name: &str) -> String {
    static RE: OnceLock<Regex> = OnceLock::new();
    let re = RE
        .get_or_init(|| Regex::new(r"([a-zA-Z0-9\-_]*)=([a-zA-Z0-9\-._]*)").expect("valid regex"));
    re.captures_iter(header)
        .filter(|c| &c[1] != name)
        .map(|c| c[0].to_string())
        .collect::<Vec<_>>()
        .join("; ")
}

const BASE64URL: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

const ALGORITHMS: &[&str] = &[
    "HS256", "HS384", "HS512", "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "PS256",
    "PS384", "PS512", "EdDSA",
];

/// Indexes a consumer's `{"key": ..., "secret" | "public_key": ..., "algorithm": ...}`.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let field = |name: &str| {
        conf.get(name)
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
    };
    let key = field("key").ok_or("jwt-auth credential without key")?;
    let algorithm = field("algorithm").unwrap_or("HS256");
    if !ALGORITHMS.contains(&algorithm) {
        return Err(format!("jwt-auth: unknown algorithm {algorithm}"));
    }
    let grace = conf
        .get("lifetime_grace_period")
        .and_then(Value::as_i64)
        .unwrap_or(0)
        .max(0);

    let decoding = if algorithm.starts_with("HS") {
        let secret = field("secret").ok_or("jwt-auth: HS algorithms need a secret")?;
        let bytes = if conf.get("base64_secret").and_then(Value::as_bool) == Some(true) {
            BASE64
                .decode(secret)
                .map_err(|_| "jwt-auth: base64_secret but the secret is not base64")?
        } else {
            secret.as_bytes().to_vec()
        };
        Ok(DecodingKey::from_secret(&bytes))
    } else {
        let pem = field("public_key").ok_or("jwt-auth: missing public key")?;
        let pem = pem.as_bytes();
        match &algorithm[..2] {
            "RS" | "PS" => DecodingKey::from_rsa_pem(pem).map_err(|e| e.to_string()),
            "ES" if algorithm == "ES512" => Err("ES512 is not supported yet".to_string()),
            "ES" => DecodingKey::from_ec_pem(pem).map_err(|e| e.to_string()),
            _ => DecodingKey::from_ed_pem(pem).map_err(|e| e.to_string()),
        }
    };
    let alg: Algorithm = algorithm.parse().map_err(|_| "unsupported algorithm")?;
    // An unusable key still indexes the consumer, so its tokens fail as
    // "failed to verify jwt", as in APISIX, and the problem is reported.
    let (key_ok, warning) = match decoding {
        Ok(k) => (Some((alg, k)), None),
        Err(e) => (
            None,
            Some(format!("jwt-auth key of {}: {e}", consumer.username)),
        ),
    };
    let cred = Arc::new(Credential {
        algorithm: algorithm.to_string(),
        key: key_ok,
        grace,
    });
    if let Some((prev, _)) = idx
        .by_jwt_key
        .insert(key.to_string(), (consumer.clone(), cred))
    {
        return Err(format!(
            "consumers {} and {} share the jwt-auth key {key}",
            prev.username, consumer.username
        ));
    }
    warning.map_or(Ok(()), Err)
}

impl Plugin for JwtAuth {
    fn name(&self) -> &'static str {
        "jwt-auth"
    }
    fn priority(&self) -> i32 {
        2510
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn is_auth(&self) -> bool {
        true
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_or(0, |d| d.as_secs() as i64);
        let found = match self.fetch(req, ctx) {
            None => Err("Missing JWT token in request"),
            Some(token) => self.find(token, consumers, now),
        };
        match found {
            Ok(consumer) => {
                ctx.identify_consumer(consumer);
                Outcome::Continue
            }
            Err(message) => auth::fail(
                self.conf.anonymous_consumer.as_deref(),
                consumers,
                ctx,
                "Bearer",
                &self.realm,
                message,
            ),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::Reply;
    use jsonwebtoken::{encode, EncodingKey, Header};
    use serde_json::json;

    const RSA_PRIVATE: &str = include_str!("../../../tests/fixtures/jwt-rs256-test.key");
    const RSA_PUBLIC: &str = include_str!("../../../tests/fixtures/jwt-rs256-test.pub");

    fn now() -> i64 {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs() as i64
    }

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let ann = c.add("ann");
        index(
            &json!({"key": "ann-key", "secret": "ann-secret"}),
            &ann,
            &mut c,
        )
        .unwrap();
        let rsa = c.add("rsa");
        index(
            &json!({"key": "rsa-key", "algorithm": "RS256", "public_key": RSA_PUBLIC}),
            &rsa,
            &mut c,
        )
        .unwrap();
        let b64 = c.add("b64");
        index(
            &json!({"key": "b64-key", "secret": "c2VjcmV0LWJ5dGVz", "base64_secret": true,
                    "algorithm": "HS512", "lifetime_grace_period": 60}),
            &b64,
            &mut c,
        )
        .unwrap();
        c.add("guest");
        c
    }

    fn hs(alg: Algorithm, secret: &[u8], claims: Value) -> String {
        encode(
            &Header::new(alg),
            &claims,
            &EncodingKey::from_secret(secret),
        )
        .unwrap()
    }

    fn ann(claims: Value) -> String {
        hs(Algorithm::HS256, b"ann-secret", claims)
    }

    fn call(conf: Value, req: Req) -> (Outcome, PluginCtx) {
        let p = JwtAuth::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(&req.info(), &mut ctx, &consumers());
        (out, ctx)
    }

    fn message(out: Outcome) -> String {
        match out {
            Outcome::Reply(Reply {
                status: 401, body, ..
            }) => serde_json::from_str::<Value>(&body).unwrap()["message"]
                .as_str()
                .unwrap()
                .to_string(),
            other => panic!("expected 401, got {other:?}"),
        }
    }

    fn bearer(token: &str) -> Req {
        Req::get("/").header("authorization", &format!("Bearer {token}"))
    }

    #[test]
    fn missing_token_answers_401_with_bearer_realm() {
        let (out, _) = call(json!({}), Req::get("/"));
        let Outcome::Reply(r) = &out else { panic!() };
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "Bearer realm=\"jwt\"".into())));
        assert_eq!(message(out), "Missing JWT token in request");
    }

    #[test]
    fn rejections_use_apisix_messages() {
        let cases = [
            ("garbage", "JWT token invalid".to_string()),
            (
                ann(json!({"sub": "x"})).leak(),
                "missing user key in JWT token".into(),
            ),
            (
                ann(json!({"key": "nobody"})).leak(),
                "Invalid user key in JWT token".into(),
            ),
            (
                hs(Algorithm::HS256, b"wrong", json!({"key": "ann-key"})).leak(),
                "failed to verify jwt".into(),
            ),
            (
                hs(Algorithm::HS512, b"ann-secret", json!({"key": "ann-key"})).leak(),
                "failed to verify jwt".into(),
            ),
            (
                ann(json!({"key": "ann-key", "exp": now() - 10})).leak(),
                "failed to verify jwt".into(),
            ),
            (
                ann(json!({"key": "ann-key", "nbf": now() + 60})).leak(),
                "failed to verify jwt".into(),
            ),
            (
                ann(json!({"key": "ann-key", "exp": "tomorrow"})).leak(),
                "failed to verify jwt".into(),
            ),
        ];
        for (token, expected) in cases {
            let (out, _) = call(json!({}), bearer(token));
            assert_eq!(message(out), expected, "token {token}");
        }
    }

    #[test]
    fn accepts_header_query_and_cookie_tokens() {
        let token = ann(json!({"key": "ann-key", "exp": now() + 60}));
        for req in [
            bearer(&token),
            Req::get("/").header("authorization", &token),
            Req::get(&format!("/?jwt={token}")),
            Req::get("/").header("cookie", &format!("a=1; jwt={token}")),
        ] {
            let (out, ctx) = call(json!({}), req);
            assert_eq!(out, Outcome::Continue);
            assert_eq!(ctx.consumer_name(), Some("ann"));
        }
    }

    #[test]
    fn rs256_public_key_and_base64_hs512_with_grace_period() {
        let token = encode(
            &Header::new(Algorithm::RS256),
            &json!({"key": "rsa-key"}),
            &EncodingKey::from_rsa_pem(RSA_PRIVATE.as_bytes()).unwrap(),
        )
        .unwrap();
        let (out, ctx) = call(json!({}), bearer(&token));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("rsa"));

        // expired 30s ago, within the 60s grace period
        let token = hs(
            Algorithm::HS512,
            b"secret-bytes",
            json!({"key": "b64-key", "exp": now() - 30}),
        );
        let (out, ctx) = call(json!({}), bearer(&token));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("b64"));
    }

    #[test]
    fn claims_to_verify_makes_claims_required() {
        let token = ann(json!({"key": "ann-key"}));
        let (out, _) = call(json!({}), bearer(&token));
        assert_eq!(out, Outcome::Continue, "exp is optional by default");
        let (out, _) = call(json!({"claims_to_verify": ["exp"]}), bearer(&token));
        assert_eq!(message(out), "failed to verify jwt");
    }

    #[test]
    fn custom_key_claim_and_anonymous_consumer() {
        let token = ann(json!({"sub": "ann-key"}));
        let (out, ctx) = call(json!({"key_claim_name": "sub"}), bearer(&token));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("ann"));

        let (out, ctx) = call(json!({"anonymous_consumer": "guest"}), Req::get("/"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("guest"));
    }

    #[test]
    fn hides_credentials_from_where_they_came() {
        let token = ann(json!({"key": "ann-key"}));
        let conf = json!({"hide_credentials": true});
        let (_, ctx) = call(conf.clone(), bearer(&token));
        assert_eq!(ctx.remove_headers, vec!["authorization".to_string()]);
        let (_, ctx) = call(conf.clone(), Req::get(&format!("/?jwt={token}&x=1")));
        assert_eq!(ctx.remove_query_args, vec!["jwt".to_string()]);
        let (_, ctx) = call(
            conf,
            Req::get("/").header("cookie", &format!("a=1; jwt={token}; b=2")),
        );
        assert_eq!(
            ctx.set_headers,
            vec![("cookie".to_string(), "a=1; b=2".to_string())]
        );
    }

    #[test]
    fn credential_validation() {
        let mut c = Consumers::default();
        let x = c.add("x");
        for bad in [
            json!({"secret": "s"}),
            json!({"key": "k"}),
            json!({"key": "k", "algorithm": "RS256"}),
            json!({"key": "k", "secret": "s", "algorithm": "XX1"}),
            json!({"key": "k", "secret": "not base64!", "base64_secret": true}),
        ] {
            assert!(index(&bad, &x, &mut c).is_err(), "{bad}");
        }
    }
}
