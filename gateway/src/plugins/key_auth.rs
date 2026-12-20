//! `key-auth`: authenticates a consumer by API key, from a header or a query
//! parameter. Compatible with the APISIX plugin configuration.

use super::{BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo};
use serde::Deserialize;
use serde_json::Value;

#[derive(Debug, Deserialize)]
#[serde(default)]
struct Conf {
    header: String,
    query: String,
    hide_credentials: bool,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            header: "apikey".into(),
            query: "apikey".into(),
            hide_credentials: false,
        }
    }
}

#[derive(Debug)]
pub struct KeyAuth {
    header: String,
    query: String,
    hide_credentials: bool,
}

impl KeyAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = serde_json::from_value(conf.clone())
            .map_err(|e| BuildError::Invalid(format!("key-auth: {e}")))?;
        Ok(KeyAuth {
            header: c.header.to_ascii_lowercase(),
            query: c.query,
            hide_credentials: c.hide_credentials,
        })
    }
}

impl Plugin for KeyAuth {
    fn name(&self) -> &'static str {
        "key-auth"
    }

    fn priority(&self) -> i32 {
        2500
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome {
        let (key, from_header) = match req.header(&self.header) {
            Some(k) => (k, true),
            None => match req.query_param(&self.query) {
                Some(k) => (k, false),
                None => return Outcome::Reply(Reply::message(401, "Missing API key in request")),
            },
        };
        let Some(consumer) = consumers.by_api_key.get(key) else {
            return Outcome::Reply(Reply::message(401, "Invalid API key in request"));
        };
        ctx.consumer = Some(consumer.clone());
        if self.hide_credentials && from_header {
            ctx.remove_headers.push(self.header.clone());
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn consumers() -> Consumers {
        let mut c = Consumers::default();
        c.by_api_key.insert("secret-1".into(), "alice".into());
        c
    }

    #[test]
    fn missing_key_is_rejected_with_401() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(&Req::get("/x").info(), &mut ctx, &consumers());
        assert_eq!(
            out,
            Outcome::Reply(Reply::message(401, "Missing API key in request"))
        );
    }

    #[test]
    fn invalid_key_is_rejected_with_401() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(
            &Req::get("/x").header("apikey", "nope").info(),
            &mut ctx,
            &consumers(),
        );
        assert_eq!(
            out,
            Outcome::Reply(Reply::message(401, "Invalid API key in request"))
        );
    }

    #[test]
    fn valid_header_key_identifies_the_consumer() {
        let p = KeyAuth::from_conf(&json!({})).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(
            &Req::get("/x").header("apikey", "secret-1").info(),
            &mut ctx,
            &consumers(),
        );
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.consumer.as_deref(), Some("alice"));
        assert!(ctx.remove_headers.is_empty());
    }

    #[test]
    fn custom_query_parameter_and_hidden_credentials() {
        let p =
            KeyAuth::from_conf(&json!({"header": "x-key", "query": "k", "hide_credentials": true}))
                .unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            p.access(&Req::get("/x?k=secret-1").info(), &mut ctx, &consumers()),
            Outcome::Continue
        );

        let mut ctx = PluginCtx::default();
        let req = Req::get("/x").header("x-key", "secret-1");
        assert_eq!(
            p.access(&req.info(), &mut ctx, &consumers()),
            Outcome::Continue
        );
        assert_eq!(ctx.remove_headers, vec!["x-key".to_string()]);
    }

    #[test]
    fn rejects_invalid_configuration() {
        assert!(matches!(
            KeyAuth::from_conf(&json!({"header": 1})),
            Err(BuildError::Invalid(_))
        ));
    }
}
