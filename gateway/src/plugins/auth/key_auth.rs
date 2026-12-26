// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `key-auth`: authenticates a consumer by API key, from a header or a query
//! parameter. Compatible with the APISIX 3.21 plugin.

use crate::plugins::auth;
use crate::plugins::{
    BuildError, Consumer, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::Arc;

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(default)]
struct Conf {
    header: String,
    query: String,
    hide_credentials: bool,
    realm: Option<String>,
    anonymous_consumer: Option<String>,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            header: "apikey".into(),
            query: "apikey".into(),
            hide_credentials: false,
            realm: None,
            anonymous_consumer: None,
        }
    }
}

#[derive(Debug)]
pub struct KeyAuth {
    header: String,
    query: String,
    hide_credentials: bool,
    realm: String,
    anonymous_consumer: Option<String>,
}

impl KeyAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = serde_json::from_value(conf.clone())
            .map_err(|e| BuildError::Invalid(format!("key-auth: {e}")))?;
        Ok(KeyAuth {
            header: c.header.to_ascii_lowercase(),
            query: c.query,
            hide_credentials: c.hide_credentials,
            realm: auth::realm("key-auth", c.realm, "key")?,
            anonymous_consumer: c.anonymous_consumer,
        })
    }

    fn hide(&self, ctx: &mut PluginCtx) {
        ctx.remove_headers.push(self.header.clone());
        ctx.remove_query_args.push(self.query.clone());
    }
}

/// Indexes a consumer's `{"key": ...}` credential.
pub fn index(conf: &Value, consumer: &Arc<Consumer>, idx: &mut Consumers) -> Result<(), String> {
    let key = conf
        .get("key")
        .and_then(Value::as_str)
        .ok_or("key-auth credential without key")?;
    if let Some(prev) = idx.by_api_key.insert(key.to_string(), consumer.clone()) {
        return Err(format!(
            "consumers {} and {} share a key-auth key",
            prev.username, consumer.username
        ));
    }
    Ok(())
}

impl Plugin for KeyAuth {
    fn name(&self) -> &'static str {
        "key-auth"
    }

    fn priority(&self) -> i32 {
        2500
    }

    fn phase(&self) -> Phase {
        Phase::Rewrite
    }

    fn is_auth(&self) -> bool {
        true
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        let key = req
            .header(&self.header)
            .or_else(|| req.query_param(&self.query));
        let found = match key {
            None => Err("Missing API key in request"),
            Some(k) => consumers
                .by_api_key
                .get(k)
                .ok_or("Invalid API key in request"),
        };
        match found {
            Ok(consumer) => {
                ctx.identify_consumer(consumer.clone());
                if self.hide_credentials {
                    self.hide(ctx);
                }
                Outcome::Continue
            }
            Err(message) => {
                if self.hide_credentials && self.anonymous_consumer.is_some() {
                    self.hide(ctx);
                }
                auth::fail(
                    self.anonymous_consumer.as_deref(),
                    consumers,
                    ctx,
                    "apikey",
                    &self.realm,
                    message,
                )
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::Reply;
    use serde_json::json;

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        let alice = c.add("alice");
        index(&json!({"key": "secret-1"}), &alice, &mut c).unwrap();
        c.add("guest");
        c
    }

    fn reply(out: Outcome) -> Reply {
        match out {
            Outcome::Reply(r) => r,
            Outcome::Continue => panic!("expected a reply"),
        }
    }

    #[test]
    fn missing_key_is_rejected_with_401_and_realm() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let r = reply(p.access(
            &Req::get("/x").info(),
            &mut PluginCtx::default(),
            &consumers(),
        ));
        assert_eq!(r.status, 401);
        assert_eq!(
            r.body,
            r#"{"message":"Missing API key in request"}"#.to_owned() + "\n"
        );
        assert!(r
            .headers
            .contains(&("www-authenticate".into(), "apikey realm=\"key\"".into())));
    }

    #[test]
    fn invalid_key_is_rejected_with_401() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let req = Req::get("/x").header("apikey", "nope");
        let r = reply(p.access(&req.info(), &mut PluginCtx::default(), &consumers()));
        assert_eq!(
            r.body,
            r#"{"message":"Invalid API key in request"}"#.to_owned() + "\n"
        );
    }

    #[test]
    fn valid_header_key_identifies_the_consumer() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let mut ctx = PluginCtx::default();
        let req = Req::get("/x").header("apikey", "secret-1");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &consumers()),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("alice"));
        assert!(ctx.remove_headers.is_empty());
        assert!(ctx.remove_query_args.is_empty());
    }

    #[test]
    fn custom_names_and_hidden_credentials() {
        let p =
            KeyAuth::from_conf(&json!({"header": "X-Key", "query": "k", "hide_credentials": true}))
                .unwrap();
        let mut ctx = PluginCtx::default();
        let req = Req::get("/x?k=secret-1");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &consumers()),
            Outcome::Continue
        );
        assert_eq!(ctx.remove_query_args, vec!["k".to_string()]);

        let mut ctx = PluginCtx::default();
        let req = Req::get("/x").header("x-key", "secret-1");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &consumers()),
            Outcome::Continue
        );
        assert_eq!(ctx.remove_headers, vec!["x-key".to_string()]);
    }

    #[test]
    fn anonymous_consumer_on_failure() {
        let p = KeyAuth::from_conf(&json!({"anonymous_consumer": "guest"})).unwrap();
        let mut ctx = PluginCtx::default();
        let req = Req::get("/x").header("apikey", "wrong");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &consumers()),
            Outcome::Continue
        );
        assert_eq!(ctx.consumer_name(), Some("guest"));
    }

    #[test]
    fn duplicate_keys_are_reported() {
        let mut c = consumers();
        let bob = c.add("bob");
        assert!(index(&json!({"key": "secret-1"}), &bob, &mut c).is_err());
    }

    #[test]
    fn rejects_invalid_configuration() {
        for conf in [json!({"header": 1}), json!({"realm": "a\"b"})] {
            assert!(matches!(
                KeyAuth::from_conf(&conf),
                Err(BuildError::Invalid(_))
            ));
        }
    }
}
