// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! hmac-signature (FuseOne's own, fuseone-gw only), after FuseOne's Gravitee
//! HMAC signature policy: checks the HMAC a sender (a webhook: GitHub,
//! Stripe, Slack, Shopify...) computed over the request body with a shared
//! secret. The comparison takes the same time whatever the signature; the
//! schemes that sign a timestamp refuse old requests (replays).

use super::super::{Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo};
use crate::metrics::metrics;
use base64::Engine as _;
use openssl::hash::MessageDigest;
use openssl::pkey::PKey;
use openssl::sign::Signer;
use serde_json::Value;

const NAME: &str = "hmac-signature";

/// How the sender writes its signature.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Scheme {
    /// The HMAC of the body, encoded, in `header` (after `prefix`).
    Plain,
    /// `X-Hub-Signature-256: sha256=<hex>` of the body.
    Github,
    /// `Stripe-Signature: t=<unix>,v1=<hex>[,v1=...]` of `<t>.<body>`.
    Stripe,
    /// `X-Slack-Signature: v0=<hex>` of `v0:<ts>:<body>`, the timestamp in
    /// `X-Slack-Request-Timestamp`.
    Slack,
    /// `X-Shopify-Hmac-Sha256: <base64>` of the body.
    Shopify,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Encoding {
    Hex,
    Base64,
    Base64Url,
}

pub struct HmacSignature {
    scheme: Scheme,
    secrets: Vec<Vec<u8>>,
    header: String,
    prefix: String,
    digest: MessageDigest,
    encoding: Encoding,
    tolerance: i64,
    max_body: usize,
    status: u16,
    message: String,
}

fn text<'a>(v: &'a Value, key: &str) -> Result<Option<&'a str>, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(s)) => Ok(Some(s)),
        _ => Err(format!("{NAME}: {key} must be a string")),
    }
}

fn int(v: &Value, key: &str, default: i64, min: i64, max: i64) -> Result<i64, String> {
    match v.get(key) {
        None | Some(Value::Null) => Ok(default),
        Some(x) => x
            .as_i64()
            .filter(|n| (min..=max).contains(n))
            .ok_or_else(|| format!("{NAME}: {key} must be an integer in {min}..={max}")),
    }
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    serde_json::json!({
        "type": "object",
        "properties": {
            "scheme": {
                "type": "string",
                "enum": ["plain", "github", "stripe", "slack", "shopify"],
                "default": "plain"
            },
            "secret": {"type": "string", "minLength": 1},
            "secrets": {"type": "array", "items": {"type": "string", "minLength": 1}},
            "algorithm": {
                "type": "string",
                "enum": ["sha1", "sha256", "sha384", "sha512"],
                "default": "sha256"
            },
            "encoding": {"type": "string", "enum": ["hex", "base64", "base64url"]},
            "header": {"type": "string", "minLength": 1},
            "prefix": {"type": "string", "default": ""},
            "tolerance": {"type": "integer", "minimum": 0, "maximum": 86400, "default": 300},
            "max_body_size": {"type": "integer", "minimum": 1, "maximum": 10485760, "default": 1048576},
            "rejected_code": {"type": "integer", "minimum": 200, "maximum": 599, "default": 401},
            "rejected_msg": {"type": "string", "default": "Invalid signature"}
        }
    })
}

impl HmacSignature {
    pub fn from_conf(conf: &Value) -> Result<HmacSignature, String> {
        let scheme = match text(conf, "scheme")?.unwrap_or("plain") {
            "plain" => Scheme::Plain,
            "github" => Scheme::Github,
            "stripe" => Scheme::Stripe,
            "slack" => Scheme::Slack,
            "shopify" => Scheme::Shopify,
            other => {
                return Err(format!(
                    "{NAME}: scheme {other:?}: plain, github, stripe, slack or shopify"
                ))
            }
        };
        let mut secrets: Vec<Vec<u8>> = Vec::new();
        if let Some(s) = text(conf, "secret")? {
            secrets.push(s.as_bytes().to_vec());
        }
        match conf.get("secrets") {
            None | Some(Value::Null) => {}
            Some(Value::Array(list)) => {
                for s in list {
                    let s = s.as_str().ok_or(format!("{NAME}: secrets holds strings"))?;
                    secrets.push(s.as_bytes().to_vec());
                }
            }
            _ => return Err(format!("{NAME}: secrets must be an array of strings")),
        }
        if secrets.is_empty() || secrets.iter().any(|s| s.is_empty()) {
            return Err(format!("{NAME}: secret (or secrets) required, not empty"));
        }
        // a reference the gateway could not resolve stays as written: it
        // must not become a key anyone who read the configuration knows
        let unresolved = |s: &Vec<u8>| {
            let s = String::from_utf8_lossy(s).to_ascii_lowercase();
            s.starts_with("$secret://") || s.starts_with("$env://")
        };
        if secrets.iter().any(unresolved) {
            return Err(format!("{NAME}: a secret reference could not be resolved"));
        }
        let preset = scheme != Scheme::Plain;
        for key in ["algorithm", "encoding", "prefix"] {
            if preset && conf.get(key).is_some_and(|v| !v.is_null()) {
                return Err(format!("{NAME}: {key} is set by the {scheme:?} scheme"));
            }
        }
        let digest = match text(conf, "algorithm")?.unwrap_or("sha256") {
            "sha1" => MessageDigest::sha1(),
            "sha256" => MessageDigest::sha256(),
            "sha384" => MessageDigest::sha384(),
            "sha512" => MessageDigest::sha512(),
            other => {
                return Err(format!(
                    "{NAME}: algorithm {other:?}: sha1, sha256, sha384 or sha512"
                ))
            }
        };
        let encoding = match text(conf, "encoding")?.unwrap_or(match scheme {
            Scheme::Shopify => "base64",
            _ => "hex",
        }) {
            "hex" => Encoding::Hex,
            "base64" => Encoding::Base64,
            "base64url" => Encoding::Base64Url,
            other => {
                return Err(format!(
                    "{NAME}: encoding {other:?}: hex, base64 or base64url"
                ))
            }
        };
        let header = match (text(conf, "header")?, scheme) {
            (Some(h), _) if !h.is_empty() => h,
            (Some(_), _) => return Err(format!("{NAME}: header must not be empty")),
            (None, Scheme::Plain) => "x-signature",
            (None, Scheme::Github) => "x-hub-signature-256",
            (None, Scheme::Stripe) => "stripe-signature",
            (None, Scheme::Slack) => "x-slack-signature",
            (None, Scheme::Shopify) => "x-shopify-hmac-sha256",
        }
        .to_ascii_lowercase();
        let prefix = match scheme {
            Scheme::Github => "sha256=".to_string(),
            Scheme::Slack => "v0=".to_string(),
            _ => text(conf, "prefix")?.unwrap_or_default().to_string(),
        };
        Ok(HmacSignature {
            scheme,
            secrets,
            header,
            prefix,
            digest,
            encoding,
            tolerance: int(conf, "tolerance", 300, 0, 86400)?,
            max_body: int(conf, "max_body_size", 1 << 20, 1, 10 << 20)? as usize,
            status: int(conf, "rejected_code", 401, 200, 599)? as u16,
            message: text(conf, "rejected_msg")?
                .unwrap_or("Invalid signature")
                .to_string(),
        })
    }

    fn mac(&self, secret: &[u8], parts: &[&[u8]]) -> Option<Vec<u8>> {
        let key = PKey::hmac(secret).ok()?;
        let mut s = Signer::new(self.digest, &key).ok()?;
        for p in parts {
            s.update(p).ok()?;
        }
        s.sign_to_vec().ok()
    }

    fn decode(&self, sig: &str) -> Option<Vec<u8>> {
        let sig = sig.trim();
        match self.encoding {
            Encoding::Hex => {
                if !sig.len().is_multiple_of(2) {
                    return None;
                }
                (0..sig.len())
                    .step_by(2)
                    .map(|i| u8::from_str_radix(sig.get(i..i + 2)?, 16).ok())
                    .collect()
            }
            Encoding::Base64 => base64::engine::general_purpose::STANDARD.decode(sig).ok(),
            Encoding::Base64Url => base64::engine::general_purpose::URL_SAFE_NO_PAD
                .decode(sig.trim_end_matches('='))
                .ok(),
        }
    }

    /// Any secret (rotation keeps the old one valid) signs `parts` as `given`.
    fn matches(&self, given: &[Vec<u8>], parts: &[&[u8]]) -> bool {
        let mut ok = false;
        for secret in &self.secrets {
            let Some(expected) = self.mac(secret, parts) else {
                continue;
            };
            for g in given {
                // every pair is compared, so the time does not tell which matched
                ok |= g.len() == expected.len() && openssl::memcmp::eq(g, &expected);
            }
        }
        ok
    }

    /// The timestamp is within `tolerance` of now (0: not checked).
    fn fresh(&self, ts: &str) -> Result<(), Failure> {
        let ts: i64 = ts.trim().parse().map_err(|_| Failure::Malformed)?;
        if self.tolerance == 0 {
            return Ok(());
        }
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map_or(0, |d| d.as_secs() as i64);
        if (now - ts).abs() > self.tolerance {
            return Err(Failure::Stale);
        }
        Ok(())
    }

    fn check(&self, req: &RequestInfo, body: &[u8]) -> Result<(), Failure> {
        let raw = req.header(&self.header).ok_or(Failure::Missing)?;
        match self.scheme {
            Scheme::Stripe => {
                let mut t = None;
                let mut sigs = Vec::new();
                for item in raw.split(',') {
                    match item.trim().split_once('=') {
                        Some(("t", v)) => t = Some(v),
                        Some(("v1", v)) => sigs.push(self.decode(v).ok_or(Failure::Malformed)?),
                        _ => {}
                    }
                }
                let t = t.ok_or(Failure::Malformed)?;
                if sigs.is_empty() {
                    return Err(Failure::Malformed);
                }
                self.fresh(t)?;
                self.verdict(&sigs, &[t.as_bytes(), b".", body])
            }
            Scheme::Slack => {
                let ts = req
                    .header("x-slack-request-timestamp")
                    .ok_or(Failure::Missing)?;
                let sig = raw.strip_prefix(&self.prefix).ok_or(Failure::Malformed)?;
                let sig = self.decode(sig).ok_or(Failure::Malformed)?;
                self.fresh(ts)?;
                self.verdict(&[sig], &[b"v0:", ts.trim().as_bytes(), b":", body])
            }
            _ => {
                let sig = raw
                    .trim()
                    .strip_prefix(&self.prefix)
                    .ok_or(Failure::Malformed)?;
                let sig = self.decode(sig).ok_or(Failure::Malformed)?;
                self.verdict(&[sig], &[body])
            }
        }
    }

    fn verdict(&self, given: &[Vec<u8>], parts: &[&[u8]]) -> Result<(), Failure> {
        if self.matches(given, parts) {
            Ok(())
        } else {
            Err(Failure::Invalid)
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Failure {
    Missing,
    Malformed,
    Invalid,
    Stale,
    TooLarge,
}

impl Failure {
    fn outcome(self) -> &'static str {
        match self {
            Failure::Missing => "missing",
            Failure::Malformed => "malformed",
            Failure::Invalid => "invalid",
            Failure::Stale => "stale",
            Failure::TooLarge => "too_large",
        }
    }
}

impl Plugin for HmacSignature {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // with the auth plugins, before key-auth (2500)
        2540
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _c: &Consumers) -> Outcome {
        let body = ctx.request_body.as_ref();
        let result = match body {
            Some(b) if !b.complete || b.data.len() > self.max_body => Err(Failure::TooLarge),
            _ => self.check(req, body.map_or(&[][..], |b| &b.data[..])),
        };
        let outcome = result.err().map_or("ok", Failure::outcome);
        metrics()
            .hmac_signatures
            .with_label_values(&[req.route_id, outcome])
            .inc();
        match result {
            Ok(()) => Outcome::Continue,
            Err(Failure::TooLarge) => Outcome::Reply(Reply::status_page(413)),
            Err(f) => {
                log::warn!(target: "fuseone_gw::hmac_signature",
                    "{}", serde_json::json!({"route": req.route_id, "outcome": f.outcome(),
                                             "client_ip": req.client_ip}));
                Outcome::Reply(Reply::message(self.status, &self.message))
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn plugin(conf: Value) -> HmacSignature {
        HmacSignature::from_conf(&conf).unwrap()
    }

    fn ctx(body: &str) -> PluginCtx {
        PluginCtx {
            request_body: Some(RequestBody {
                data: body.to_string().into(),
                complete: true,
                declared: None,
            }),
            ..Default::default()
        }
    }

    fn hmac(algo: MessageDigest, secret: &str, data: &str) -> Vec<u8> {
        let key = PKey::hmac(secret.as_bytes()).unwrap();
        let mut s = Signer::new(algo, &key).unwrap();
        s.update(data.as_bytes()).unwrap();
        s.sign_to_vec().unwrap()
    }

    fn hex(b: &[u8]) -> String {
        b.iter().map(|x| format!("{x:02x}")).collect()
    }

    fn b64(b: &[u8]) -> String {
        base64::engine::general_purpose::STANDARD.encode(b)
    }

    fn status(p: &HmacSignature, req: &Req, body: &str) -> u16 {
        match p.access(&req.info(), &mut ctx(body), &Consumers::default()) {
            Outcome::Continue => 0,
            Outcome::Reply(r) => r.status,
        }
    }

    fn now() -> i64 {
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_secs() as i64
    }

    fn count(route: &str, outcome: &str) -> u64 {
        metrics()
            .hmac_signatures
            .with_label_values(&[route, outcome])
            .get()
    }

    fn on(route: &str) -> Req {
        let mut r = Req::get("/hook");
        r.route_id = route.into();
        r
    }

    #[test]
    fn config_checks() {
        for (conf, msg) in [
            (json!({}), "secret (or secrets) required"),
            (json!({"secret": ""}), "not empty"),
            (json!({"secrets": ["a", 1]}), "secrets holds strings"),
            (
                json!({"secret": "s", "scheme": "paypal"}),
                "scheme \"paypal\"",
            ),
            (
                json!({"secret": "s", "algorithm": "md5"}),
                "algorithm \"md5\"",
            ),
            (
                json!({"secret": "s", "encoding": "b32"}),
                "encoding \"b32\"",
            ),
            (
                json!({"secret": "s", "scheme": "github", "algorithm": "sha1"}),
                "set by the Github scheme",
            ),
            (
                json!({"secret": "s", "header": ""}),
                "header must not be empty",
            ),
            (json!({"secret": "s", "tolerance": -1}), "tolerance"),
            (
                json!({"secrets": ["ok", "$secret://vault/1/hook"]}),
                "could not be resolved",
            ),
            (
                json!({"secret": "$ENV://HOOK_SECRET"}),
                "could not be resolved",
            ),
        ] {
            let e = HmacSignature::from_conf(&conf).err().unwrap_or_default();
            assert!(e.contains(msg), "{conf}: {e}");
        }
    }

    #[test]
    fn plain_signatures_as_gravitee_configured_them() {
        // Gravitee's defaults: X-Front-Signature, HMAC-SHA1, base64
        let p = plugin(json!({"secret": "s3cret", "header": "X-Front-Signature",
                              "algorithm": "sha1", "encoding": "base64"}));
        let body = r#"{"type":"message"}"#;
        let sig = b64(&hmac(MessageDigest::sha1(), "s3cret", body));
        let r = on("plain").header("x-front-signature", &sig);
        let before = count("plain", "ok");
        assert_eq!(status(&p, &r, body), 0);
        assert_eq!(count("plain", "ok"), before + 1);
        assert_eq!(status(&p, &r, r#"{"type":"other"}"#), 401, "another body");
        let wrong = b64(&hmac(MessageDigest::sha1(), "other", body));
        assert_eq!(
            status(&p, &on("plain").header("x-front-signature", &wrong), body),
            401
        );
        let before = count("plain", "missing");
        assert_eq!(status(&p, &on("plain"), body), 401);
        assert_eq!(count("plain", "missing"), before + 1);
        let before = count("plain", "malformed");
        assert_eq!(
            status(&p, &on("plain").header("x-front-signature", "%%%"), body),
            401
        );
        assert_eq!(count("plain", "malformed"), before + 1);
    }

    #[test]
    fn encodings_prefixes_algorithms_and_rotated_secrets() {
        let body = "payload";
        for (algo, name) in [
            (MessageDigest::sha256(), "sha256"),
            (MessageDigest::sha384(), "sha384"),
            (MessageDigest::sha512(), "sha512"),
        ] {
            let mac = hmac(algo, "new", body);
            let p = plugin(json!({"secrets": ["old", "new"], "algorithm": name,
                                  "prefix": "sig=", "header": "X-Sig"}));
            let r = on("enc").header("x-sig", &format!("sig={}", hex(&mac)));
            assert_eq!(status(&p, &r, body), 0, "{name}");
            let r = on("enc").header("x-sig", &hex(&mac));
            assert_eq!(status(&p, &r, body), 401, "{name}: no prefix");
        }
        let mac = hmac(MessageDigest::sha256(), "k", body);
        let url = base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(&mac);
        let p = plugin(json!({"secret": "k", "encoding": "base64url"}));
        assert_eq!(status(&p, &on("enc").header("x-signature", &url), body), 0);
        let upper = hex(&mac).to_uppercase();
        let p = plugin(json!({"secret": "k"}));
        assert_eq!(
            status(&p, &on("enc").header("x-signature", &upper), body),
            0,
            "hex any case"
        );
        let short = &hex(&mac)[..10];
        assert_eq!(
            status(&p, &on("enc").header("x-signature", short), body),
            401
        );
    }

    #[test]
    fn github_and_shopify_presets() {
        let body = r#"{"action":"opened"}"#;
        let gh = plugin(json!({"scheme": "github", "secret": "gh"}));
        let sig = format!("sha256={}", hex(&hmac(MessageDigest::sha256(), "gh", body)));
        assert_eq!(
            status(&gh, &on("gh").header("x-hub-signature-256", &sig), body),
            0
        );
        assert_eq!(
            status(&gh, &on("gh").header("x-hub-signature", &sig), body),
            401
        );
        let shop = plugin(json!({"scheme": "shopify", "secret": "sh"}));
        let sig = b64(&hmac(MessageDigest::sha256(), "sh", body));
        assert_eq!(
            status(&shop, &on("sh").header("x-shopify-hmac-sha256", &sig), body),
            0
        );
    }

    #[test]
    fn stripe_signs_the_timestamp_and_refuses_replays() {
        let body = r#"{"id":"evt_1"}"#;
        let p = plugin(json!({"scheme": "stripe", "secret": "whsec"}));
        let t = now();
        let sig = |t: i64, secret: &str| {
            hex(&hmac(
                MessageDigest::sha256(),
                secret,
                &format!("{t}.{body}"),
            ))
        };
        // several v1 while Stripe rolls a secret; v0 ignored
        let header = format!("t={t},v1={},v1={},v0=abc", sig(t, "old"), sig(t, "whsec"));
        assert_eq!(
            status(&p, &on("stripe").header("stripe-signature", &header), body),
            0
        );
        let before = count("stripe", "stale");
        let old = t - 301;
        let header = format!("t={old},v1={}", sig(old, "whsec"));
        assert_eq!(
            status(&p, &on("stripe").header("stripe-signature", &header), body),
            401
        );
        assert_eq!(count("stripe", "stale"), before + 1);
        let lenient = plugin(json!({"scheme": "stripe", "secret": "whsec", "tolerance": 0}));
        assert_eq!(
            status(
                &lenient,
                &on("stripe").header("stripe-signature", &header),
                body
            ),
            0
        );
        // the timestamp is signed: changing it breaks the signature
        let header = format!("t={t},v1={}", sig(old, "whsec"));
        assert_eq!(
            status(&p, &on("stripe").header("stripe-signature", &header), body),
            401
        );
        for bad in ["v1=abcd", &format!("t={t}"), "t=x,v1=ab"] {
            assert_eq!(
                status(&p, &on("stripe").header("stripe-signature", bad), body),
                401,
                "{bad}"
            );
        }
    }

    #[test]
    fn slack_signs_version_timestamp_and_body() {
        let body = "token=x&team_id=T1";
        let p = plugin(json!({"scheme": "slack", "secret": "sl"}));
        let t = now().to_string();
        let sig = format!(
            "v0={}",
            hex(&hmac(
                MessageDigest::sha256(),
                "sl",
                &format!("v0:{t}:{body}")
            ))
        );
        let r = on("slack")
            .header("x-slack-signature", &sig)
            .header("x-slack-request-timestamp", &t);
        assert_eq!(status(&p, &r, body), 0);
        let r = on("slack").header("x-slack-signature", &sig);
        assert_eq!(status(&p, &r, body), 401, "no timestamp");
        let late = (now() - 3600).to_string();
        let sig = format!(
            "v0={}",
            hex(&hmac(
                MessageDigest::sha256(),
                "sl",
                &format!("v0:{late}:{body}")
            ))
        );
        let r = on("slack")
            .header("x-slack-signature", &sig)
            .header("x-slack-request-timestamp", &late);
        assert_eq!(status(&p, &r, body), 401, "a replay");
    }

    #[test]
    fn bodies_past_the_limit_and_without_body() {
        let p = plugin(json!({"secret": "k", "max_body_size": 4}));
        assert_eq!(p.request_body_limit(), Some(4));
        let mut c = ctx("abcd");
        c.request_body.as_mut().unwrap().complete = false;
        let sig = hex(&hmac(MessageDigest::sha256(), "k", "abcd"));
        let r = on("big").header("x-signature", &sig);
        let before = count("big", "too_large");
        match p.access(&r.info(), &mut c, &Consumers::default()) {
            Outcome::Reply(r) => assert_eq!(r.status, 413),
            Outcome::Continue => panic!("let through"),
        }
        assert_eq!(count("big", "too_large"), before + 1);
        // no body read (a GET): the signature of nothing
        let empty = hex(&hmac(MessageDigest::sha256(), "k", ""));
        let r = on("big").header("x-signature", &empty);
        let out = p.access(&r.info(), &mut PluginCtx::default(), &Consumers::default());
        assert!(matches!(out, Outcome::Continue));
    }

    #[test]
    fn refusals_answer_the_configured_status_and_message() {
        let p = plugin(json!({"secret": "k", "rejected_code": 403, "rejected_msg": "nope"}));
        match p.access(&on("msg").info(), &mut ctx("x"), &Consumers::default()) {
            Outcome::Reply(r) => {
                assert_eq!(r.status, 403);
                assert!(r.body.contains("nope"));
            }
            Outcome::Continue => panic!("let through"),
        }
    }

    #[test]
    fn a_body_buffered_for_a_larger_reader_still_meets_max_body_size() {
        let p = plugin(json!({"secret":"fixture","max_body_size":4}));
        let body = "a normal webhook";
        // A second reader with a larger limit requested a complete buffer.
        assert!(body.len() > p.request_body_limit().unwrap());
        assert_eq!(status(&p, &on("shared-body"), body), 413);
    }
}
