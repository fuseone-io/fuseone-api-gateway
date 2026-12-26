// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `hmac-auth`: authenticates a consumer by an HMAC signature of the request
//! (`Authorization: Signature keyId=...,algorithm=...,headers=...,signature=...`).
//! Compatible with the APISIX 3.21 plugin.

use crate::plugins::{
    auth, invalid, parse, BuildError, Consumer, Consumers, Outcome, Phase, Plugin, PluginCtx,
    Reply, RequestInfo,
};
use base64::engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig};
use base64::engine::DecodePaddingMode;
use base64::Engine;
use openssl::hash::MessageDigest;
use openssl::pkey::PKey;
use openssl::sign::Signer;
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::{Arc, OnceLock};

const NAME: &str = "hmac-auth";
const ALGORITHMS: [&str; 3] = ["hmac-sha1", "hmac-sha256", "hmac-sha512"];

/// `ngx.decode_base64`: padding optional.
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &base64::alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

fn default_algorithms() -> Vec<String> {
    ALGORITHMS.iter().map(|a| a.to_string()).collect()
}
fn default_skew() -> i64 {
    300
}
fn default_signed() -> Vec<String> {
    vec!["date".into()]
}
fn default_max() -> i64 {
    64 << 20
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "default_algorithms")]
    allowed_algorithms: Vec<String>,
    #[serde(default = "default_skew")]
    clock_skew: i64,
    #[serde(default = "default_signed")]
    signed_headers: Vec<String>,
    #[serde(default)]
    validate_request_body: bool,
    #[serde(default = "default_max")]
    max_req_body_size: i64,
    #[serde(default)]
    hide_credentials: bool,
    realm: Option<String>,
    anonymous_consumer: Option<String>,
}

#[derive(Debug)]
pub struct HmacAuth {
    algorithms: Vec<String>,
    clock_skew: u64,
    signed_headers: Vec<String>,
    /// The body size read to check its digest, when it is checked.
    body: Option<usize>,
    hide_credentials: bool,
    realm: String,
    anonymous_consumer: Option<String>,
}

/// The fields of the `Authorization: Signature ...` header.
#[derive(Debug, Default)]
struct Params {
    key_id: Option<String>,
    algorithm: Option<String>,
    signature: Option<String>,
    headers: Option<Vec<String>>,
}

/// Why a request was not authenticated.
enum Failure {
    /// Answered as is (an oversized body).
    Status(u16, String),
    /// 401, or the anonymous consumer.
    Unauthorized(String),
}

fn field_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    // Lua: '%s*(%w+)="(.-)"'
    RE.get_or_init(|| Regex::new(r#"\s*([A-Za-z0-9]+)="(.*?)""#).expect("valid"))
}

fn params(req: &RequestInfo) -> Result<Params, String> {
    let auth = req
        .header("authorization")
        .ok_or("missing Authorization header")?;
    if !auth.starts_with("Signature") {
        return Err("Authorization header does not start with 'Signature'".into());
    }
    let mut p = Params::default();
    for field in auth.get(9..).unwrap_or_default().split(',') {
        let Some(c) = field_re().captures(field) else {
            continue;
        };
        let value = c[2].to_string();
        match &c[1] {
            "keyId" => p.key_id = Some(value),
            "algorithm" => p.algorithm = Some(value),
            "signature" => p.signature = Some(value),
            "headers" => p.headers = Some(value.split(' ').map(str::to_string).collect()),
            _ => {}
        }
    }
    Ok(p)
}

fn hmac(algorithm: &str, key: &str, message: &str) -> Option<Vec<u8>> {
    let md = match algorithm {
        "hmac-sha1" => MessageDigest::sha1(),
        "hmac-sha256" => MessageDigest::sha256(),
        "hmac-sha512" => MessageDigest::sha512(),
        _ => return None,
    };
    let key = PKey::hmac(key.as_bytes()).ok()?;
    let mut signer = Signer::new(md, &key).ok()?;
    signer.update(message.as_bytes()).ok()?;
    signer.sign_to_vec().ok()
}

/// `ngx.parse_http_time`: RFC 1123, RFC 850 and asctime dates.
pub(crate) fn parse_http_time(s: &str) -> Option<u64> {
    const MONTHS: [&str; 12] = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ];
    let month = |m: &str| MONTHS.iter().position(|x| *x == m).map(|i| i as i64 + 1);
    let hms = |t: &str| -> Option<(i64, i64, i64)> {
        let mut it = t.split(':').map(|n| n.parse::<i64>().ok());
        let (h, m, s) = (it.next()??, it.next()??, it.next()??);
        (it.next().is_none() && h < 24 && m < 60 && s < 61).then_some((h, m, s))
    };
    let (day, mon, year, time): (i64, i64, i64, (i64, i64, i64)) = if let Some((_, rest)) =
        s.split_once(", ")
    {
        let parts: Vec<&str> = rest.split_whitespace().collect();
        match parts.as_slice() {
            // Sun, 06 Nov 1994 08:49:37 GMT
            [d, m, y, t, "GMT"] => (d.parse().ok()?, month(m)?, y.parse::<i64>().ok()?, hms(t)?),
            // Sunday, 06-Nov-94 08:49:37 GMT
            [dmy, t, "GMT"] => {
                let mut it = dmy.split('-');
                let (d, m, y) = (it.next()?, it.next()?, it.next()?);
                let y: i64 = y.parse().ok()?;
                let y = if y < 100 {
                    y + if y < 70 { 2000 } else { 1900 }
                } else {
                    y
                };
                (d.parse().ok()?, month(m)?, y, hms(t)?)
            }
            _ => return None,
        }
    } else {
        // Sun Nov  6 08:49:37 1994
        match s.split_whitespace().collect::<Vec<_>>().as_slice() {
            [_, m, d, t, y] => (d.parse().ok()?, month(m)?, y.parse().ok()?, hms(t)?),
            _ => return None,
        }
    };
    if !(1..=31).contains(&day) || year < 1970 {
        return None;
    }
    // days-from-civil (Howard Hinnant)
    let (y, m) = if mon <= 2 {
        (year - 1, mon + 9)
    } else {
        (year, mon - 3)
    };
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let doy = (153 * m + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146097 + doe - 719468;
    let (h, mi, se) = time;
    u64::try_from(days * 86400 + h * 3600 + mi * 60 + se).ok()
}

/// Indexes a consumer's `{"key_id": ..., "secret_key": ...}` credential.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let field = |k: &str| {
        conf.get(k)
            .and_then(Value::as_str)
            .filter(|v| (1..=256).contains(&v.len()))
            .ok_or_else(|| format!("hmac-auth credential needs {k} (1 to 256 characters)"))
    };
    let (key_id, secret) = (field("key_id")?, field("secret_key")?);
    let entry = (consumer.clone(), secret.to_string());
    if let Some((prev, _)) = idx.by_hmac_key.insert(key_id.to_string(), entry) {
        return Err(format!(
            "consumers {} and {} share the hmac-auth key_id {key_id}",
            prev.username, consumer.username
        ));
    }
    Ok(())
}

impl HmacAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.allowed_algorithms.is_empty()
            || c.allowed_algorithms
                .iter()
                .any(|a| !ALGORITHMS.contains(&a.as_str()))
        {
            return Err(invalid(
                NAME,
                "allowed_algorithms must list hmac-sha1, hmac-sha256 or hmac-sha512",
            ));
        }
        if c.clock_skew < 1 {
            return Err(invalid(NAME, "clock_skew must be at least 1"));
        }
        if c.signed_headers
            .iter()
            .any(|h| !(1..=50).contains(&h.len()))
        {
            return Err(invalid(NAME, "signed_headers must be 1 to 50 characters"));
        }
        if c.max_req_body_size < 1 {
            return Err(invalid(NAME, "max_req_body_size must be at least 1"));
        }
        Ok(HmacAuth {
            algorithms: c.allowed_algorithms,
            clock_skew: c.clock_skew as u64,
            signed_headers: c.signed_headers,
            body: c
                .validate_request_body
                .then_some(c.max_req_body_size as usize),
            hide_credentials: c.hide_credentials,
            realm: auth::realm(NAME, c.realm, "hmac")?,
            anonymous_consumer: c.anonymous_consumer,
        })
    }

    fn validate<'c>(
        &self,
        req: &RequestInfo,
        ctx: &PluginCtx,
        consumers: &'c Consumers,
        now: u64,
    ) -> Result<&'c Arc<Consumer>, Failure> {
        let generic = |why: &str| {
            log::warn!("{NAME}: client request can't be validated: {why}");
            Failure::Unauthorized("client request can't be validated".into())
        };
        let p = params(req).map_err(|e| {
            Failure::Unauthorized(format!("client request can't be validated: {e}"))
        })?;
        let (Some(key_id), Some(signature)) = (&p.key_id, &p.signature) else {
            return Err(generic("keyId or signature missing"));
        };
        let algorithm = p
            .algorithm
            .as_deref()
            .ok_or_else(|| generic("algorithm missing"))?;
        let (consumer, secret) = consumers
            .by_hmac_key
            .get(key_id)
            .ok_or_else(|| generic("Invalid key_id"))?;
        if !self.algorithms.iter().any(|a| a == algorithm) {
            return Err(generic("Invalid algorithm"));
        }
        let date = req
            .header("date")
            .ok_or_else(|| generic("Date header missing. failed to validate clock skew"))?;
        let time = parse_http_time(date).ok_or_else(|| generic("Invalid GMT format time"))?;
        if now.abs_diff(time) > self.clock_skew {
            return Err(generic("Clock skew exceeded"));
        }
        let signed = p.headers.clone().unwrap_or_default();
        if let Some(h) = self.signed_headers.iter().find(|h| !signed.contains(h)) {
            return Err(generic(&format!(
                "expected header \"{h}\" missing in signing"
            )));
        }
        let mut signing = format!("{key_id}\n");
        for h in &signed {
            match req.header(h) {
                Some(v) => signing.push_str(&format!("{h}: {v}\n")),
                None if h == "@request-target" => {
                    let uri = match req.query {
                        Some(q) => format!("{}?{q}", req.path),
                        None => req.path.to_string(),
                    };
                    let uri = if uri.is_empty() { "/".to_string() } else { uri };
                    signing.push_str(&format!("{} {uri}\n", req.method));
                }
                None => {}
            }
        }
        let expected =
            hmac(algorithm, secret, &signing).ok_or_else(|| generic("Invalid algorithm"))?;
        let given = BASE64.decode(signature).unwrap_or_default();
        if given.len() != expected.len() || !openssl::memcmp::eq(&given, &expected) {
            return Err(generic("Invalid signature"));
        }
        if let Some(max) = self.body {
            let digest = req
                .header("digest")
                .ok_or_else(|| generic("Invalid digest"))?;
            let body = ctx.body(max).map_err(|e| Failure::Status(413, e))?;
            let created = format!(
                "SHA-256={}",
                base64::engine::general_purpose::STANDARD
                    .encode(openssl::sha::sha256(body.unwrap_or_default()))
            );
            if created != digest {
                return Err(generic("Invalid digest"));
            }
        }
        Ok(consumer)
    }

    fn check(
        &self,
        req: &RequestInfo,
        ctx: &mut PluginCtx,
        consumers: &Consumers,
        now: u64,
    ) -> Outcome {
        ctx.redact_authorization |= self.hide_credentials;
        match self.validate(req, ctx, consumers, now) {
            Ok(consumer) => ctx.identify_consumer(consumer.clone()),
            Err(Failure::Status(status, message)) => {
                return Outcome::Reply(Reply::message(status, &message))
            }
            Err(Failure::Unauthorized(message)) => {
                let out = auth::fail(
                    self.anonymous_consumer.as_deref(),
                    consumers,
                    ctx,
                    "hmac",
                    &self.realm,
                    &message,
                );
                if out != Outcome::Continue {
                    return out;
                }
            }
        }
        if self.hide_credentials {
            ctx.remove_headers.push("authorization".into());
        }
        Outcome::Continue
    }
}

impl Plugin for HmacAuth {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2530
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn is_auth(&self) -> bool {
        true
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.body
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        self.check(req, ctx, consumers, crate::plugins::csrf::now())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::{Phase, RequestBody};
    use base64::Engine;
    use openssl::{hash::MessageDigest, pkey::PKey, sign::Signer};
    use serde_json::json;

    const NOW: u64 = 1797724800; // Sun, 20 Dec 2026 00:00:00 GMT
    const DATE: &str = "Sun, 20 Dec 2026 00:00:00 GMT";

    fn b64(b: &[u8]) -> String {
        base64::engine::general_purpose::STANDARD.encode(b)
    }

    fn hmac(alg: &str, key: &str, msg: &str) -> Vec<u8> {
        let md = match alg {
            "hmac-sha1" => MessageDigest::sha1(),
            "hmac-sha256" => MessageDigest::sha256(),
            _ => MessageDigest::sha512(),
        };
        let pkey = PKey::hmac(key.as_bytes()).unwrap();
        let mut s = Signer::new(md, &pkey).unwrap();
        s.update(msg.as_bytes()).unwrap();
        s.sign_to_vec().unwrap()
    }

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let ann = c.add("ann");
        index(
            &json!({"key_id": "ann-key", "secret_key": "s3cret"}),
            &ann,
            &mut c,
        )
        .unwrap();
        c.add("guest");
        c
    }

    /// A request to `/orders?id=1` signed over `headers` (with their values).
    fn signed(alg: &str, headers: &[(&'static str, &str)], extra: &[(&'static str, &str)]) -> Req {
        let mut signing = "ann-key\n".to_string();
        let mut names = Vec::new();
        for (h, v) in headers {
            names.push(*h);
            if *h == "@request-target" {
                signing.push_str("POST /orders?id=1\n");
            } else {
                signing.push_str(&format!("{h}: {v}\n"));
            }
        }
        let sig = b64(&hmac(alg, "s3cret", &signing));
        let mut r = Req::get("/orders?id=1").method("POST").header(
            "authorization",
            &format!(
                "Signature keyId=\"ann-key\",algorithm=\"{alg}\",headers=\"{}\",signature=\"{sig}\"",
                names.join(" ")
            ),
        );
        for (h, v) in headers.iter().chain(extra) {
            if *h != "@request-target" {
                r = r.header(h, v);
            }
        }
        r
    }

    fn run(
        conf: Value,
        req: &Req,
        ctx: &mut PluginCtx,
    ) -> Result<(), (u16, String, Option<String>)> {
        let p = HmacAuth::from_conf(&conf).unwrap();
        match p.check(&req.info(), ctx, &consumers(), NOW) {
            Outcome::Continue => Ok(()),
            Outcome::Reply(r) => Err((
                r.status,
                r.body,
                r.headers
                    .iter()
                    .find(|(k, _)| k == "www-authenticate")
                    .map(|(_, v)| v.clone()),
            )),
        }
    }

    fn generic() -> (u16, String, Option<String>) {
        (
            401,
            "{\"message\":\"client request can't be validated\"}\n".into(),
            Some("hmac realm=\"hmac\"".into()),
        )
    }

    #[test]
    fn valid_signatures_identify_the_consumer() {
        for alg in ["hmac-sha1", "hmac-sha256", "hmac-sha512"] {
            let req = signed(
                alg,
                &[("date", DATE), ("@request-target", ""), ("x-custom", "v")],
                &[],
            );
            let mut ctx = PluginCtx::default();
            assert_eq!(run(json!({}), &req, &mut ctx), Ok(()), "{alg}");
            assert_eq!(ctx.consumer_name(), Some("ann"));
        }
        let p = HmacAuth::from_conf(&json!({})).unwrap();
        assert!(p.is_auth());
        assert_eq!(p.phase(), Phase::Rewrite);
    }

    #[test]
    fn header_problems_are_detailed() {
        let msg = |m: &str| {
            Err((
                401,
                format!("{{\"message\":\"client request can't be validated: {m}\"}}\n"),
                Some("hmac realm=\"hmac\"".into()),
            ))
        };
        let mut ctx = PluginCtx::default();
        assert_eq!(
            run(json!({}), &Req::get("/"), &mut ctx),
            msg("missing Authorization header")
        );
        let basic = Req::get("/").header("authorization", "Basic abc");
        assert_eq!(
            run(json!({}), &basic, &mut ctx),
            msg("Authorization header does not start with 'Signature'")
        );
    }

    #[test]
    fn signature_problems_are_not() {
        let mut ctx = PluginCtx::default();
        // tampered header
        let mut req = signed("hmac-sha256", &[("date", DATE), ("x-amount", "10")], &[]);
        req.headers.insert("x-amount", "1000".parse().unwrap());
        assert_eq!(run(json!({}), &req, &mut ctx), Err(generic()));
        // algorithm not allowed
        let req = signed("hmac-sha1", &[("date", DATE)], &[]);
        assert_eq!(
            run(
                json!({"allowed_algorithms": ["hmac-sha256"]}),
                &req,
                &mut ctx
            ),
            Err(generic())
        );
        // date too old, or missing
        let old = signed(
            "hmac-sha256",
            &[("date", "Sun, 19 Dec 2026 23:54:59 GMT")],
            &[],
        );
        assert_eq!(run(json!({}), &old, &mut ctx), Err(generic()));
        let undated = signed("hmac-sha256", &[("x-a", "1")], &[]);
        assert_eq!(
            run(json!({"signed_headers": []}), &undated, &mut ctx),
            Err(generic())
        );
        // a required header not signed
        let req = signed("hmac-sha256", &[("date", DATE)], &[("x-tenant", "t")]);
        assert_eq!(
            run(
                json!({"signed_headers": ["date", "x-tenant"]}),
                &req,
                &mut ctx
            ),
            Err(generic())
        );
        // unknown key
        let mut req = signed("hmac-sha256", &[("date", DATE)], &[]);
        let auth = req.headers["authorization"]
            .to_str()
            .unwrap()
            .replace("ann-key", "bob-key");
        req.headers.insert("authorization", auth.parse().unwrap());
        assert_eq!(run(json!({}), &req, &mut ctx), Err(generic()));
    }

    #[test]
    fn body_digest() {
        let body = b"{\"total\":10}";
        let digest = format!("SHA-256={}", b64(&openssl::sha::sha256(body)));
        let with_body = |data: &'static [u8]| PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::from_static(data),
                complete: true,
                declared: Some(data.len() as u64),
            }),
            ..Default::default()
        };
        let conf = json!({"validate_request_body": true, "max_req_body_size": 100});
        assert_eq!(
            HmacAuth::from_conf(&conf).unwrap().request_body_limit(),
            Some(100)
        );
        assert_eq!(
            HmacAuth::from_conf(&json!({}))
                .unwrap()
                .request_body_limit(),
            None
        );

        let req = signed("hmac-sha256", &[("date", DATE)], &[("digest", &digest)]);
        assert_eq!(run(conf.clone(), &req, &mut with_body(body)), Ok(()));
        assert_eq!(
            run(conf.clone(), &req, &mut with_body(b"{\"total\":1}")),
            Err(generic())
        );
        let undigested = signed("hmac-sha256", &[("date", DATE)], &[]);
        assert_eq!(run(conf, &undigested, &mut with_body(body)), Err(generic()));

        // too large: 413 with the reason, never the anonymous consumer
        let small = json!({"validate_request_body": true, "max_req_body_size": 5,
                           "anonymous_consumer": "guest"});
        let (status, msg, _) = run(small, &req, &mut with_body(body)).unwrap_err();
        assert_eq!(status, 413);
        assert_eq!(
            msg,
            "{\"message\":\"request size 12 is greater than the maximum size 5 allowed\"}\n"
        );
    }

    #[test]
    fn anonymous_consumer_and_hidden_credentials() {
        let mut ctx = PluginCtx::default();
        let conf = json!({"anonymous_consumer": "guest", "hide_credentials": true});
        assert_eq!(run(conf.clone(), &Req::get("/"), &mut ctx), Ok(()));
        assert_eq!(ctx.consumer_name(), Some("guest"));
        let mut ctx = PluginCtx::default();
        let req = signed("hmac-sha256", &[("date", DATE)], &[]);
        assert_eq!(run(conf, &req, &mut ctx), Ok(()));
        assert_eq!(ctx.remove_headers, ["authorization"]);
    }

    #[test]
    fn http_dates() {
        assert_eq!(parse_http_time("Sun, 20 Dec 2026 00:00:00 GMT"), Some(NOW));
        assert_eq!(parse_http_time("Sunday, 20-Dec-26 00:00:00 GMT"), Some(NOW));
        assert_eq!(parse_http_time("Sun Dec 20 00:00:00 2026"), Some(NOW));
        assert_eq!(parse_http_time("2026-12-20T00:00:00Z"), None);
    }

    #[test]
    fn credentials_and_configuration() {
        let mut c = Consumers::default();
        let a = c.add("a");
        assert!(index(&json!({"key_id": "k"}), &a, &mut c).is_err());
        index(&json!({"key_id": "k", "secret_key": "s"}), &a, &mut c).unwrap();
        let b = c.add("b");
        assert!(
            index(&json!({"key_id": "k", "secret_key": "t"}), &b, &mut c).is_err(),
            "shared key_id"
        );
        for conf in [
            json!({"allowed_algorithms": ["md5"]}),
            json!({"allowed_algorithms": []}),
            json!({"clock_skew": 0}),
            json!({"realm": "a\"b"}),
            json!({"max_req_body_size": 0}),
        ] {
            assert!(HmacAuth::from_conf(&conf).is_err(), "{conf}");
        }
    }
}
