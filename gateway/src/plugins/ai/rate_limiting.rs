// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-rate-limiting`: token budgets per AI instance, as APISIX 3.21's.
//!
//! Before the call (access phase) the budget is checked without spending
//! it: a request is refused once the window's budget is used up. After the
//! answer (log phase) the tokens it used are charged: the request that
//! crosses the limit is served, the next one is refused. Counters are
//! limit-count's (fixed window, in memory or in Redis).
//!
//! Limits apply per instance (`instances`, or the top-level `limit` shared
//! by all of the route's instances) or per `rules` keyed by variables.
//! ai-proxy-multi skips instances whose budget is spent when its
//! `fallback_strategy` includes rate limiting.

use super::cost_expr::CostExpr;
use crate::plugins::limit_count::LimitCount;
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::any::Any;
use std::collections::HashMap;
use std::sync::Arc;

pub const NAME: &str = "ai-rate-limiting";
const GLOBAL_KEY: &str = "ai-rate-limiting#global";
const REDIS_PREFIX: &str = "plugin-ai-rate-limiting";

#[derive(Deserialize, JsonSchema)]
struct InstanceLimit {
    name: String,
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    limit: Value,
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    time_window: Value,
}

fn total_tokens() -> String {
    "total_tokens".into()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    limit: Option<Value>,
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    time_window: Option<Value>,
    #[serde(default = "total_tokens")]
    #[schemars(extend("enum" = ["total_tokens", "prompt_tokens", "completion_tokens", "expression"]))]
    limit_strategy: String,
    cost_expr: Option<String>,
    instances: Option<Vec<InstanceLimit>>,
    rules: Option<Vec<Value>>,
}

/// The counters of one plugin configuration.
pub struct Limits {
    rules: Option<LimitCount>,
    instances: HashMap<String, LimitCount>,
    global: Option<LimitCount>,
    strategy: String,
    cost: Option<CostExpr>,
}

fn header_names(instance: Option<&str>) -> [String; 3] {
    let suffix = instance.map(|n| format!("-{n}")).unwrap_or_default();
    [
        format!("X-AI-RateLimit-Limit{suffix}"),
        format!("X-AI-RateLimit-Remaining{suffix}"),
        format!("X-AI-RateLimit-Reset{suffix}"),
    ]
}

/// A limit-count configuration from ours: the policy, Redis and answer
/// fields as they are, with the counter's own fields.
fn counter(conf: &Value, own: Value, state_key: &str) -> Result<LimitCount, BuildError> {
    let mut c: Map<String, Value> = conf.as_object().cloned().unwrap_or_default();
    for k in [
        "limit",
        "time_window",
        "instances",
        "rules",
        "limit_strategy",
        "cost_expr",
        "_meta",
    ] {
        c.remove(k);
    }
    if let Value::Object(own) = own {
        c.extend(own);
    }
    let lc = LimitCount::from_conf(&Value::Object(c)).map_err(|e| match e {
        BuildError::Invalid(m) => BuildError::Invalid(m.replacen("limit-count", NAME, 1)),
        other => other,
    })?;
    Ok(lc.with_redis_prefix(REDIS_PREFIX).shared(state_key))
}

impl Limits {
    fn from_conf(conf: &Value, state_key: &str) -> Result<Limits, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        if c.limit.is_some() != c.time_window.is_some() {
            return Err(invalid(NAME, "limit and time_window go together"));
        }
        let simple = c.limit.is_some() || c.instances.is_some();
        match (&c.rules, simple) {
            (Some(_), true) => {
                return Err(invalid(
                    NAME,
                    "rules cannot be combined with limit or instances",
                ))
            }
            (None, false) => {
                return Err(invalid(
                    NAME,
                    "set limit and time_window, instances, or rules",
                ))
            }
            _ => {}
        }
        if c.instances.as_ref().is_some_and(Vec::is_empty)
            || c.rules.as_ref().is_some_and(Vec::is_empty)
        {
            return Err(invalid(NAME, "instances and rules need at least 1 item"));
        }
        let strategies = [
            "total_tokens",
            "prompt_tokens",
            "completion_tokens",
            "expression",
        ];
        if !strategies.contains(&c.limit_strategy.as_str()) {
            return Err(invalid(
                NAME,
                format!("unknown limit_strategy {}", c.limit_strategy),
            ));
        }
        let cost = if c.limit_strategy == "expression" {
            let expr = c
                .cost_expr
                .as_deref()
                .filter(|e| !e.is_empty())
                .ok_or_else(|| {
                    invalid(
                        NAME,
                        "cost_expr is required when limit_strategy is 'expression'",
                    )
                })?;
            Some(
                CostExpr::parse(expr)
                    .map_err(|e| invalid(NAME, format!("invalid cost_expr: {e}")))?,
            )
        } else {
            None
        };
        let rules = match &c.rules {
            Some(rules) => Some(
                counter(conf, json!({"rules": rules}), state_key)?.with_headers(header_names(None)),
            ),
            None => None,
        };
        let mut instances = HashMap::new();
        for i in c.instances.iter().flatten() {
            let own = json!({"count": i.limit, "time_window": i.time_window,
                             "key_type": "constant", "key": i.name});
            let lc = counter(conf, own, state_key)?.with_headers(header_names(Some(&i.name)));
            instances.insert(i.name.clone(), lc);
        }
        let global = match (&c.limit, &c.time_window) {
            (Some(l), Some(w)) => Some(counter(
                conf,
                json!({"count": l, "time_window": w, "key_type": "constant", "key": GLOBAL_KEY}),
                state_key,
            )?),
            _ => None,
        };
        Ok(Limits {
            rules,
            instances,
            global,
            strategy: c.limit_strategy,
            cost,
        })
    }

    /// The counter for an instance (rules count for every instance), and
    /// the header names when they are the instance's.
    fn counter(
        &self,
        instance: &str,
        with_rules: bool,
    ) -> Option<(&LimitCount, Option<[String; 3]>)> {
        if with_rules {
            if let Some(r) = &self.rules {
                return Some((r, None));
            }
        }
        if let Some(lc) = self.instances.get(instance) {
            return Some((lc, None));
        }
        self.global
            .as_ref()
            .map(|g| (g, Some(header_names(Some(instance)))))
    }

    /// The dry run: refuses when the budget is spent.
    async fn check(
        &self,
        instance: &str,
        with_rules: bool,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Outcome {
        match self.counter(instance, with_rules) {
            None => Outcome::Continue,
            Some((lc, headers)) => lc.check(req, ctx, 1, true, headers.as_ref()).await,
        }
    }
}

/// Whether ai-rate-limiting on the request's route leaves budget for
/// `instance` (ai-proxy-multi's `check_instance_status`). Sets the
/// instance's quota headers.
pub async fn instance_available(
    req: &RequestInfo<'_>,
    ctx: &mut PluginCtx,
    instance: &str,
) -> bool {
    let limits = ctx
        .responders
        .iter()
        .filter(|p| p.name() == NAME)
        .filter_map(|p| p.state())
        .filter_map(|s| s.downcast::<Limits>().ok())
        .next_back();
    match limits {
        None => true,
        Some(l) => matches!(l.check(instance, false, req, ctx).await, Outcome::Continue),
    }
}

pub struct AiRateLimiting {
    limits: Arc<Limits>,
}

/// The configuration's JSON Schema: its own fields, limit-count's rules,
/// and the limit-count fields it passes on (all but the single limit's).
pub(crate) fn schema() -> Value {
    let lc = crate::plugins::limit_count::schema();
    let mut own = crate::plugins::schema::of::<Conf>();
    own["properties"]["rules"] = lc["properties"]["rules"].clone();
    let mut passed = lc;
    if let Some(Value::Object(p)) = passed.get_mut("properties") {
        for k in ["count", "time_window", "rules", "key", "key_type", "group"] {
            p.remove(k);
        }
    }
    crate::plugins::schema::merged([own, passed])
}

impl AiRateLimiting {
    pub fn from_conf(conf: &Value, state_key: &str) -> Result<Self, BuildError> {
        Ok(AiRateLimiting {
            limits: Arc::new(Limits::from_conf(conf, state_key)?),
        })
    }
}

impl Plugin for AiRateLimiting {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1030
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // runs through access_io
        Outcome::Continue
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            let Some(instance) = ctx
                .ai
                .as_deref()
                .map(|a| a.instance.clone())
                .filter(|i| !i.is_empty())
            else {
                return Outcome::Continue;
            };
            let outcome = self.limits.check(&instance, true, req, ctx).await;
            if matches!(outcome, Outcome::Reply(_)) {
                if let Some(a) = ctx.ai.as_deref_mut() {
                    a.rate_limited = true;
                }
            }
            outcome
        })
    }
    fn on_response(&self) -> bool {
        true
    }
    fn state(&self) -> Option<Arc<dyn Any + Send + Sync>> {
        Some(self.limits.clone())
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        let Some(a) = ctx.ai.as_deref() else { return };
        if a.instance.is_empty() || a.rate_limited {
            return;
        }
        let tokens = match &self.limits.cost {
            Some(expr) => match a.raw_usage.as_ref().map(|raw| expr.eval(raw)) {
                Some(Ok(n)) => n,
                Some(Err(e)) => {
                    log::error!("{NAME}: {e}");
                    return;
                }
                None => return,
            },
            None => match a.usage {
                Some(u) => u.get(&self.limits.strategy),
                None => {
                    log::warn!("{NAME}: failed to get token usage for llm service");
                    return;
                }
            },
        };
        if tokens == 0 {
            return;
        }
        if let Some((lc, _)) = self.limits.counter(&a.instance, true) {
            lc.commit(req, ctx, tokens);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::ai::{AiCtx, Usage};
    use crate::plugins::testutil::{block_on, Req};

    fn plugin(conf: Value) -> AiRateLimiting {
        let key = format!("test|{NAME}|{conf}|{}", rand::random::<u64>());
        AiRateLimiting::from_conf(&conf, &key).unwrap()
    }

    fn ctx_for(instance: &str) -> PluginCtx {
        PluginCtx {
            ai: Some(Box::new(AiCtx {
                instance: instance.into(),
                ..Default::default()
            })),
            ..Default::default()
        }
    }

    fn header<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
        ctx.response_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    }

    /// One request: the access outcome; `tokens` are then charged.
    fn request(p: &AiRateLimiting, instance: &str, tokens: u64) -> (u16, PluginCtx) {
        let req = Req::get("/chat");
        let mut ctx = ctx_for(instance);
        let o = block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
        let status = match o {
            Outcome::Reply(r) => r.status,
            Outcome::Continue => 200,
        };
        if status == 200 {
            ctx.ai.as_deref_mut().unwrap().usage = Some(Usage {
                prompt: tokens - 1,
                completion: 1,
                total: tokens,
                ..Default::default()
            });
        }
        p.log(&req.info(), &mut ctx);
        (status, ctx)
    }

    #[test]
    fn the_request_crossing_the_limit_passes_the_next_is_refused() {
        let p = plugin(json!({"limit": 6, "time_window": 60, "rejected_msg": "too many"}));
        let (s, ctx) = request(&p, "ai-proxy-openai", 5);
        assert_eq!(s, 200);
        assert_eq!(
            header(&ctx, "X-AI-RateLimit-Limit-ai-proxy-openai"),
            Some("6")
        );
        assert_eq!(
            header(&ctx, "X-AI-RateLimit-Remaining-ai-proxy-openai"),
            Some("6")
        );
        let (s, ctx) = request(&p, "ai-proxy-openai", 5);
        assert_eq!(s, 200);
        assert_eq!(
            header(&ctx, "X-AI-RateLimit-Remaining-ai-proxy-openai"),
            Some("1")
        );
        let (s, ctx) = request(&p, "ai-proxy-openai", 5);
        assert_eq!(s, 503);
        assert_eq!(
            header(&ctx, "X-AI-RateLimit-Remaining-ai-proxy-openai"),
            Some("0")
        );
        assert!(ctx.ai.unwrap().rate_limited);
    }

    #[test]
    fn instances_have_their_own_budgets() {
        let p = plugin(
            json!({"instances": [{"name": "a", "limit": 3, "time_window": 60}],
                              "limit_strategy": "prompt_tokens"}),
        );
        assert_eq!(request(&p, "a", 4).0, 200);
        assert_eq!(request(&p, "a", 4).0, 503);
        // no limit for other instances
        let (s, ctx) = request(&p, "b", 4);
        assert_eq!(s, 200);
        assert!(ctx.response_headers.is_empty());
    }

    #[test]
    fn rules_key_by_variables_with_prefixed_headers() {
        let p = plugin(
            json!({"rules": [{"count": 10, "time_window": 60, "key": "$remote_addr"},
                                         {"count": 10, "time_window": 60, "key": "$http_x_team", "header_prefix": "team"}]}),
        );
        let (s, ctx) = request(&p, "a", 4);
        assert_eq!(s, 200);
        assert_eq!(header(&ctx, "X-AI-1-RateLimit-Limit"), Some("10"));
        assert_eq!(header(&ctx, "X-AI-team-RateLimit-Limit"), None);
    }

    #[test]
    fn expression_costs_use_the_raw_usage() {
        let p = plugin(
            json!({"limit": 100, "time_window": 60, "limit_strategy": "expression",
                              "cost_expr": "input_tokens + output_tokens * 10"}),
        );
        let req = Req::get("/chat");
        let mut ctx = ctx_for("x");
        block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
        ctx.ai.as_deref_mut().unwrap().raw_usage =
            Some(json!({"input_tokens": 5, "output_tokens": 5}));
        p.log(&req.info(), &mut ctx);
        let (_, ctx) = request(&p, "x", 1);
        assert_eq!(header(&ctx, "X-AI-RateLimit-Remaining-x"), Some("45"));
    }

    #[test]
    fn nothing_without_an_ai_instance() {
        let p = plugin(json!({"limit": 1, "time_window": 60}));
        let mut ctx = PluginCtx::default();
        let o = block_on(p.access_io(&Req::get("/").info(), &mut ctx, &Consumers::default()));
        assert_eq!(o, Outcome::Continue);
    }

    #[test]
    fn configuration_errors() {
        let bad = |c: Value| AiRateLimiting::from_conf(&c, "k").is_err();
        assert!(bad(json!({"limit": 1})));
        assert!(bad(json!({})));
        assert!(bad(
            json!({"limit": 1, "time_window": 1, "rules": [{"count": 1, "time_window": 1, "key": "$remote_addr"}]})
        ));
        assert!(bad(
            json!({"limit": 1, "time_window": 1, "limit_strategy": "expression"})
        ));
        assert!(bad(
            json!({"limit": 1, "time_window": 1, "limit_strategy": "expression", "cost_expr": "1 +"})
        ));
        assert!(bad(json!({"limit": 0, "time_window": 1})));
        assert!(bad(
            json!({"limit": 1, "time_window": 1, "policy": "redis"})
        ));
    }
}
