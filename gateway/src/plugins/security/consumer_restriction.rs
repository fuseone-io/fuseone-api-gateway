// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `consumer-restriction`: allows or denies by consumer name, consumer group,
//! route or service. Compatible with the APISIX 3.21 plugin.

use crate::plugins::{BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo};
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;

#[derive(Debug, Clone, Copy, Default, Deserialize, Serialize, PartialEq, JsonSchema)]
#[serde(rename_all = "snake_case")]
enum Kind {
    #[default]
    ConsumerName,
    ServiceId,
    RouteId,
    ConsumerGroupId,
}

#[derive(Debug, Deserialize, JsonSchema)]
struct MethodRule {
    #[serde(default)]
    user: Option<String>,
    methods: Vec<String>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    #[serde(default, rename = "type")]
    kind: Kind,
    blacklist: Option<Vec<String>>,
    whitelist: Option<Vec<String>>,
    allowed_by_methods: Option<Vec<MethodRule>>,
    #[serde(default = "default_code")]
    rejected_code: u16,
    rejected_msg: Option<String>,
}

fn default_code() -> u16 {
    403
}

#[derive(Debug)]
pub struct ConsumerRestriction {
    conf: Conf,
}

const METHODS: &[&str] = &[
    "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "CONNECT", "TRACE", "PURGE",
];

impl ConsumerRestriction {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let invalid = |why: String| BuildError::Invalid(format!("consumer-restriction: {why}"));
        let c: Conf = serde_json::from_value(conf.clone()).map_err(|e| invalid(e.to_string()))?;
        if c.blacklist.is_none() && c.whitelist.is_none() && c.allowed_by_methods.is_none() {
            return Err(invalid(
                "needs blacklist, whitelist or allowed_by_methods".into(),
            ));
        }
        if [&c.blacklist, &c.whitelist]
            .iter()
            .any(|l| l.as_ref().is_some_and(Vec::is_empty))
        {
            return Err(invalid("lists need at least one item".into()));
        }
        for rule in c.allowed_by_methods.iter().flatten() {
            if rule.methods.is_empty()
                || !rule.methods.iter().all(|m| METHODS.contains(&m.as_str()))
            {
                return Err(invalid("allowed_by_methods needs valid methods".into()));
            }
        }
        if c.rejected_code < 200 {
            return Err(invalid("rejected_code must be at least 200".into()));
        }
        Ok(ConsumerRestriction { conf: c })
    }

    fn type_name(&self) -> &'static str {
        match self.conf.kind {
            Kind::ConsumerName => "consumer_name",
            Kind::ServiceId => "service_id",
            Kind::RouteId => "route_id",
            Kind::ConsumerGroupId => "consumer_group_id",
        }
    }

    fn reject(&self) -> Outcome {
        let msg = match &self.conf.rejected_msg {
            Some(m) => m.clone(),
            None => format!("The {} is forbidden.", self.type_name()),
        };
        Outcome::Reply(Reply::message(self.conf.rejected_code, &msg))
    }
}

impl Plugin for ConsumerRestriction {
    fn name(&self) -> &'static str {
        "consumer-restriction"
    }
    fn priority(&self) -> i32 {
        2400
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let value = match self.conf.kind {
            Kind::ConsumerName => ctx.consumer_name(),
            Kind::ConsumerGroupId => ctx.consumer.as_deref().and_then(|c| c.group_id.as_deref()),
            Kind::RouteId => Some(req.route_id),
            Kind::ServiceId => req.service_id,
        };
        let Some(value) = value else {
            return Outcome::Reply(Reply::message(
                401,
                &format!(
                    "The request is rejected, please check the {} for this request",
                    self.type_name()
                ),
            ));
        };
        let has = |list: &Option<Vec<String>>| {
            list.as_ref().is_some_and(|l| l.iter().any(|v| v == value))
        };
        if has(&self.conf.blacklist) {
            return self.reject();
        }
        let whitelisted = has(&self.conf.whitelist);
        let mut block = self.conf.whitelist.is_some() && !whitelisted;
        if let Some(rules) = &self.conf.allowed_by_methods {
            if !whitelisted {
                // the first rule for this value decides; no rule means allowed
                let allowed = rules
                    .iter()
                    .find(|r| r.user.as_deref() == Some(value))
                    .is_none_or(|r| r.methods.iter().any(|m| m == req.method));
                block |= !allowed;
            }
        }
        if block {
            self.reject()
        } else {
            Outcome::Continue
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::Consumer;
    use serde_json::json;
    use std::sync::Arc;

    fn ctx_for(name: &str, group: Option<&str>) -> PluginCtx {
        let mut c = Consumer::new(name);
        c.group_id = group.map(str::to_string);
        PluginCtx {
            consumer: Some(Arc::new(c)),
            ..Default::default()
        }
    }

    fn body(message: &str) -> String {
        format!("{}\n", json!({ "message": message }))
    }

    fn check(conf: Value, req: Req, mut ctx: PluginCtx) -> Result<(), (u16, String)> {
        let p = ConsumerRestriction::from_conf(&conf).unwrap();
        match p.access(&req.info(), &mut ctx, &Consumers::default()) {
            Outcome::Continue => Ok(()),
            Outcome::Reply(r) => Err((r.status, r.body)),
        }
    }

    #[test]
    fn whitelist_by_consumer_name() {
        let conf = json!({"whitelist": ["ann"]});
        assert!(check(conf.clone(), Req::get("/"), ctx_for("ann", None)).is_ok());
        assert_eq!(
            check(conf.clone(), Req::get("/"), ctx_for("bob", None)),
            Err((403, body("The consumer_name is forbidden.")))
        );
        assert_eq!(
            check(conf, Req::get("/"), PluginCtx::default()),
            Err((
                401,
                body("The request is rejected, please check the consumer_name for this request")
            ))
        );
    }

    #[test]
    fn blacklist_with_custom_rejection() {
        let conf = json!({"blacklist": ["bob"], "rejected_code": 451, "rejected_msg": "no"});
        assert!(check(conf.clone(), Req::get("/"), ctx_for("ann", None)).is_ok());
        assert_eq!(
            check(conf, Req::get("/"), ctx_for("bob", None)),
            Err((451, body("no")))
        );
    }

    #[test]
    fn by_route_service_and_group() {
        let mut req = Req::get("/");
        req.route_id = "r9".into();
        assert!(check(
            json!({"type": "route_id", "whitelist": ["r9"]}),
            req,
            PluginCtx::default()
        )
        .is_ok());

        let mut req = Req::get("/");
        req.service_id = Some("s1".into());
        assert!(check(
            json!({"type": "service_id", "blacklist": ["s1"]}),
            req,
            PluginCtx::default()
        )
        .is_err());

        let conf = json!({"type": "consumer_group_id", "whitelist": ["gold"]});
        assert!(check(conf.clone(), Req::get("/"), ctx_for("ann", Some("gold"))).is_ok());
        assert_eq!(
            check(conf, Req::get("/"), ctx_for("bob", None))
                .unwrap_err()
                .0,
            401,
            "no group"
        );
    }

    #[test]
    fn allowed_by_methods() {
        let conf = json!({"allowed_by_methods": [{"user": "ann", "methods": ["GET"]}]});
        assert!(check(conf.clone(), Req::get("/"), ctx_for("ann", None)).is_ok());
        assert!(check(
            conf.clone(),
            Req::get("/").method("POST"),
            ctx_for("ann", None)
        )
        .is_err());
        assert!(
            check(
                conf.clone(),
                Req::get("/").method("POST"),
                ctx_for("bob", None)
            )
            .is_ok(),
            "users without a rule are not restricted"
        );
        // a whitelisted consumer skips the method rules
        let conf = json!({"whitelist": ["ann"], "allowed_by_methods": [{"user": "ann", "methods": ["GET"]}]});
        assert!(check(conf, Req::get("/").method("DELETE"), ctx_for("ann", None)).is_ok());
    }

    #[test]
    fn configuration_needs_a_list() {
        for conf in [
            json!({}),
            json!({"whitelist": []}),
            json!({"type": "nope", "whitelist": ["a"]}),
            json!({"whitelist": ["a"], "rejected_code": 199}),
        ] {
            assert!(ConsumerRestriction::from_conf(&conf).is_err(), "{conf}");
        }
    }
}
