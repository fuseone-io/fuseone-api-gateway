// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `basic-auth`: HTTP Basic authentication against consumer credentials.
//! Compatible with the APISIX 3.21 plugin.

use crate::plugins::auth;
use crate::plugins::{
    BuildError, Consumer, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo,
};
use base64::alphabet;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::Engine;
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::{Arc, OnceLock};

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Default, Deserialize, JsonSchema)]
#[serde(default)]
struct Conf {
    hide_credentials: bool,
    realm: Option<String>,
    anonymous_consumer: Option<String>,
}

#[derive(Debug)]
pub struct BasicAuth {
    hide_credentials: bool,
    realm: String,
    anonymous_consumer: Option<String>,
}

impl BasicAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = serde_json::from_value(conf.clone())
            .map_err(|e| BuildError::Invalid(format!("basic-auth: {e}")))?;
        Ok(BasicAuth {
            hide_credentials: c.hide_credentials,
            realm: auth::realm("basic-auth", c.realm, "basic")?,
            anonymous_consumer: c.anonymous_consumer,
        })
    }
}

/// Indexes a consumer's `{"username": ..., "password": ...}` credential.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let field = |name: &str| conf.get(name).and_then(Value::as_str);
    let (Some(user), Some(pass)) = (field("username"), field("password")) else {
        return Err("basic-auth credential needs username and password".into());
    };
    if pass.is_empty() {
        return Err("basic-auth credential with an empty password".into());
    }
    let prev = idx
        .by_basic_user
        .insert(user.to_string(), (consumer.clone(), pass.to_string()));
    match prev {
        Some((other, _)) => Err(format!(
            "consumers {} and {} share the basic-auth username {user}",
            other.username, consumer.username
        )),
        None => Ok(()),
    }
}

/// Username and password from `Authorization: Basic ...`, with whitespace
/// removed, as APISIX does.
fn credentials(header: &str) -> Option<(String, String)> {
    static RE: OnceLock<Regex> = OnceLock::new();
    let re = RE.get_or_init(|| Regex::new(r"(?i:basic)\s(.+)").expect("valid regex"));
    let encoded = re.captures(header)?.get(1)?.as_str();
    let decoded = BASE64.decode(encoded).ok()?;
    let decoded = String::from_utf8(decoded).ok()?;
    let (user, pass) = decoded.split_once(':')?;
    let strip = |s: &str| s.chars().filter(|c| !c.is_whitespace()).collect::<String>();
    Some((strip(user), strip(pass)))
}

/// Compares secrets without returning early on the first difference.
pub(super) fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0u8, |acc, (x, y)| acc | (x ^ y)) == 0
}

pub(super) const BASE64: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

impl Plugin for BasicAuth {
    fn name(&self) -> &'static str {
        "basic-auth"
    }
    fn priority(&self) -> i32 {
        2520
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn is_auth(&self) -> bool {
        true
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        ctx.redact_authorization |= self.hide_credentials;
        let found = match req.header("authorization") {
            None => Err("Missing authorization in request"),
            Some(h) => match credentials(h) {
                None => Err("Invalid authorization in request"),
                Some((user, pass)) => match consumers.by_basic_user.get(&user) {
                    Some((c, expected))
                        if constant_time_eq(expected.as_bytes(), pass.as_bytes()) =>
                    {
                        Ok(c.clone())
                    }
                    _ => Err("Invalid user authorization"),
                },
            },
        };
        match found {
            Ok(consumer) => {
                ctx.identify_consumer(consumer);
                if self.hide_credentials {
                    ctx.remove_headers.push("authorization".into());
                }
                Outcome::Continue
            }
            Err(message) => auth::fail(
                self.anonymous_consumer.as_deref(),
                consumers,
                ctx,
                "Basic",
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
    use base64::Engine;
    use serde_json::json;

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let ann = c.add("ann");
        index(
            &json!({"username": "ann-user", "password": "p:ss"}),
            &ann,
            &mut c,
        )
        .unwrap();
        c.add("guest");
        c
    }

    fn basic(user_pass: &str) -> String {
        format!(
            "Basic {}",
            base64::engine::general_purpose::STANDARD.encode(user_pass)
        )
    }

    fn call(p: &BasicAuth, req: Req) -> (Outcome, PluginCtx) {
        let mut ctx = PluginCtx::default();
        let out = p.access(&req.info(), &mut ctx, &consumers());
        (out, ctx)
    }

    fn reply(out: Outcome) -> Reply {
        match out {
            Outcome::Reply(r) => r,
            Outcome::Continue => panic!("expected a reply"),
        }
    }

    fn default() -> BasicAuth {
        BasicAuth::from_conf(&json!({})).unwrap()
    }

    #[test]
    fn missing_header() {
        let r = reply(call(&default(), Req::get("/")).0);
        assert_eq!(r.status, 401);
        assert_eq!(
            r.body,
            r#"{"message":"Missing authorization in request"}"#.to_owned() + "\n"
        );
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "Basic realm=\"basic\"".into())));
    }

    #[test]
    fn malformed_header() {
        for bad in ["Bearer abc", "Basic !!!", &basic("no-colon")] {
            let r = reply(call(&default(), Req::get("/").header("authorization", bad)).0);
            assert_eq!(
                r.body,
                r#"{"message":"Invalid authorization in request"}"#.to_owned() + "\n",
                "{bad}"
            );
        }
    }

    #[test]
    fn unknown_user_or_wrong_password() {
        for creds in ["bob:x", "ann-user:wrong"] {
            let req = Req::get("/").header("authorization", &basic(creds));
            let r = reply(call(&default(), req).0);
            assert_eq!(
                r.body,
                r#"{"message":"Invalid user authorization"}"#.to_owned() + "\n",
                "{creds}"
            );
        }
    }

    #[test]
    fn valid_credentials_split_on_first_colon_and_ignore_whitespace() {
        // APISIX strips whitespace from the credentials sent, not the stored ones
        let req = Req::get("/").header("authorization", &basic("ann-user:p: ss"));
        let (out, ctx) = call(&default(), req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("ann"));
        assert!(ctx.remove_headers.is_empty());
    }

    #[test]
    fn lowercase_scheme_and_hidden_credentials() {
        let p = BasicAuth::from_conf(&json!({"hide_credentials": true})).unwrap();
        let auth = basic("ann-user:p:ss").replace("Basic", "basic");
        let (out, ctx) = call(&p, Req::get("/").header("authorization", &auth));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.remove_headers, vec!["authorization".to_string()]);
    }

    #[test]
    fn anonymous_consumer_and_custom_realm() {
        let p = BasicAuth::from_conf(&json!({"anonymous_consumer": "guest"})).unwrap();
        let (out, ctx) = call(&p, Req::get("/"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer_name(), Some("guest"));

        let p = BasicAuth::from_conf(&json!({"realm": "corp"})).unwrap();
        let r = reply(call(&p, Req::get("/")).0);
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "Basic realm=\"corp\"".into())));
    }

    #[test]
    fn credential_validation() {
        let mut c = Consumers::default();
        let x = c.add("x");
        assert!(index(&json!({"username": "u"}), &x, &mut c).is_err());
        assert!(index(&json!({"username": "u", "password": ""}), &x, &mut c).is_err());
        assert!(index(&json!({"username": "u", "password": "p"}), &x, &mut c).is_ok());
        let y = c.add("y");
        assert!(
            index(&json!({"username": "u", "password": "q"}), &y, &mut c).is_err(),
            "duplicate username"
        );
    }
}
