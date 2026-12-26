// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Behaviour shared by the auth plugins, as in APISIX 3.21: the realm in
//! `WWW-Authenticate`, and the fallback to an `anonymous_consumer`. The auth plugins live here too.

pub mod authz_keycloak;
pub mod basic_auth;
pub mod client_cert;
pub mod forward_auth;
pub mod hmac_auth;
pub mod hmac_signature;
pub mod jwt_auth;
pub mod key_auth;
pub mod ldap_auth;
pub mod oidc_jwt;
pub mod opa;
pub mod openid_connect;

use super::{BuildError, Consumers, Outcome, PluginCtx, Reply};

/// Validates a `realm` (printable ASCII without `"` or `\`, 1-128 chars).
pub fn realm(plugin: &str, value: Option<String>, default: &str) -> Result<String, BuildError> {
    let realm = value.unwrap_or_else(|| default.to_string());
    let ok = (1..=128).contains(&realm.len())
        && realm
            .bytes()
            .all(|b| (0x20..=0x7e).contains(&b) && b != b'"' && b != b'\\');
    if ok {
        Ok(realm)
    } else {
        Err(BuildError::Invalid(format!("{plugin}: invalid realm")))
    }
}

pub fn unauthorized(scheme: &str, realm: &str, message: &str) -> Outcome {
    Outcome::Reply(
        Reply::message(401, message)
            .with_header("www-authenticate", format!("{scheme} realm=\"{realm}\"")),
    )
}

/// Called when authentication failed with `message`: attaches the anonymous
/// consumer when one is configured, otherwise answers 401. A consumer an
/// earlier auth plugin of the chain identified is kept: the anonymous
/// fallback only lets the request go on, it never replaces who the caller
/// was proven to be.
pub fn fail(
    anonymous: Option<&str>,
    consumers: &Consumers,
    ctx: &mut PluginCtx,
    scheme: &str,
    realm: &str,
    message: &str,
) -> Outcome {
    let Some(name) = anonymous else {
        return unauthorized(scheme, realm, message);
    };
    match consumers.by_name.get(name) {
        Some(c) => {
            // A previous fallback is not proof of identity. Keep the
            // existing order among fallbacks and always validate the name.
            if ctx.consumer.is_none() || ctx.consumer_is_anonymous {
                ctx.consumer = Some(c.clone());
                ctx.consumer_is_anonymous = true;
            }
            Outcome::Continue
        }
        None => {
            log::error!("anonymous consumer {name} not found");
            unauthorized(scheme, realm, "Invalid user authorization")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn realm_validation() {
        assert_eq!(realm("p", None, "key").unwrap(), "key");
        assert!(realm("p", Some("a\"b".into()), "key").is_err());
        assert!(realm("p", Some(String::new()), "key").is_err());
        assert!(realm("p", Some("x".repeat(129)), "key").is_err());
    }

    #[test]
    fn anonymous_fallback() {
        let mut consumers = Consumers::default();
        consumers.add("guest");
        let mut ctx = PluginCtx::default();
        assert_eq!(
            fail(Some("guest"), &consumers, &mut ctx, "apikey", "key", "x"),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("guest"));

        let mut ctx = PluginCtx::default();
        let Outcome::Reply(r) = fail(Some("ghost"), &consumers, &mut ctx, "apikey", "key", "x")
        else {
            panic!("expected 401")
        };
        assert_eq!(r.status, 401);
        assert!(r.body.contains("Invalid user authorization"));

        let Outcome::Reply(r) = fail(None, &consumers, &mut ctx, "Basic", "basic", "Missing")
        else {
            panic!("expected 401")
        };
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "Basic realm=\"basic\"".into())));
    }

    #[test]
    fn review_keep_identified_consumer() {
        let mut consumers = Consumers::default();
        consumers.add("guest");
        let mut ctx = PluginCtx {
            consumer: Some(consumers.add("member")),
            ..Default::default()
        };
        assert_eq!(
            fail(
                Some("guest"),
                &consumers,
                &mut ctx,
                "apikey",
                "key",
                "missing"
            ),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("member"));
    }

    #[test]
    fn a_required_plugin_still_refuses_an_identified_caller() {
        let mut consumers = Consumers::default();
        let mut ctx = PluginCtx {
            consumer: Some(consumers.add("member")),
            ..Default::default()
        };
        let Outcome::Reply(r) = fail(None, &consumers, &mut ctx, "Basic", "basic", "Missing")
        else {
            panic!("a plugin without anonymous_consumer must answer 401")
        };
        assert_eq!(r.status, 401);
    }

    #[test]
    fn a_fallback_is_not_a_verified_identity() {
        use crate::plugins::testutil::Req;
        use crate::plugins::Plugin;
        use serde_json::json;

        let mut consumers = Consumers::default();
        consumers.add("public");
        consumers.add("guest");
        let mut ctx = PluginCtx::default();
        let req = Req::get("/");
        let first =
            basic_auth::BasicAuth::from_conf(&json!({"anonymous_consumer":"public"})).unwrap();
        let second = key_auth::KeyAuth::from_conf(&json!({"anonymous_consumer":"guest"})).unwrap();
        assert_eq!(
            first.access(&req.info(), &mut ctx, &consumers),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("public"));
        assert_eq!(
            second.access(&req.info(), &mut ctx, &consumers),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("guest"));
    }

    #[test]
    fn a_missing_fallback_still_refuses_the_chain() {
        let mut consumers = Consumers::default();
        consumers.add("guest");
        let mut ctx = PluginCtx::default();
        assert_eq!(
            fail(
                Some("guest"),
                &consumers,
                &mut ctx,
                "Basic",
                "basic",
                "missing"
            ),
            Outcome::Continue
        );
        let result = fail(
            Some("absent"),
            &consumers,
            &mut ctx,
            "apikey",
            "key",
            "missing",
        );
        assert!(matches!(result, Outcome::Reply(r) if r.status == 401));
    }

    #[test]
    fn authentication_after_a_fallback_wins_even_for_the_same_name() {
        use crate::plugins::testutil::Req;
        use crate::plugins::Plugin;
        use serde_json::json;

        let mut consumers = Consumers::default();
        let member = consumers.add("member");
        consumers.add("guest");
        key_auth::index(&json!({"key":"test-value"}), &member, &mut consumers).unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            fail(
                Some("member"),
                &consumers,
                &mut ctx,
                "Basic",
                "basic",
                "missing"
            ),
            Outcome::Continue
        );
        let verified = key_auth::KeyAuth::from_conf(&json!({})).unwrap();
        let req = Req::get("/").header("apikey", "test-value");
        assert_eq!(
            verified.access(&req.info(), &mut ctx, &consumers),
            Outcome::Continue
        );
        assert_eq!(
            fail(
                Some("guest"),
                &consumers,
                &mut ctx,
                "Bearer",
                "jwt",
                "missing"
            ),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("member"));
    }
}
