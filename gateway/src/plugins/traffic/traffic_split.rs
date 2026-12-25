// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `traffic-split`: sends a weighted share of the requests matching a rule
//! to other upstreams (canary, blue-green, A/B).

use crate::expr::Expr;
use crate::lb::Balancer;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
    Upstreams,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;

const NAME: &str = "traffic-split";

#[derive(Deserialize, JsonSchema)]
struct MatchConf {
    #[schemars(with = "Option<Vec<Value>>")]
    vars: Option<Value>,
}

fn default_weight() -> u32 {
    1
}

#[derive(Deserialize, JsonSchema)]
struct WeightedConf {
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    upstream_id: Option<Value>,
    #[schemars(with = "Option<serde_json::Map<String, Value>>")]
    upstream: Option<Value>,
    #[serde(default = "default_weight")]
    weight: u32,
}

#[derive(Deserialize, JsonSchema)]
struct RuleConf {
    #[serde(rename = "match")]
    matches: Option<Vec<MatchConf>>,
    weighted_upstreams: Option<Vec<WeightedConf>>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default)]
    rules: Vec<RuleConf>,
}

/// Where a share of the traffic goes.
#[derive(Debug)]
enum Target {
    /// The route's own upstream.
    Route,
    Upstream(Arc<Balancer>),
    /// An `upstream_id` that does not exist: requests reaching the rule
    /// answer 500, as in APISIX.
    Missing(String),
}

#[derive(Debug)]
struct Rule {
    /// Any expression holding selects the rule; `None` always does.
    matches: Option<Vec<Expr>>,
    targets: Vec<Target>,
    /// Target indexes repeated by weight, interleaved.
    ring: Vec<usize>,
    next: AtomicUsize,
}

#[derive(Debug)]
pub struct TrafficSplit {
    rules: Vec<Rule>,
}

fn gcd(a: u32, b: u32) -> u32 {
    if b == 0 {
        a
    } else {
        gcd(b, a % b)
    }
}

/// Indexes of `weights` repeated by weight (divided by their gcd), spread
/// out so that a heavy target is not picked in long bursts.
fn ring(weights: &[u32]) -> Vec<usize> {
    let g = weights.iter().fold(0, |acc, w| gcd(acc, *w));
    if g == 0 {
        return Vec::new();
    }
    let max = weights.iter().map(|w| w / g).max().unwrap_or(0);
    (0..max)
        .flat_map(|round| {
            weights
                .iter()
                .enumerate()
                .filter(move |(_, w)| round < *w / g)
                .map(|(i, _)| i)
        })
        .collect()
}

fn target(w: WeightedConf, upstreams: &Upstreams, stream: bool) -> Result<Target, BuildError> {
    let balancer = |up: &crate::config::Upstream| match stream {
        true => Balancer::new_stream(up),
        false => Balancer::new(up),
    };
    if let Some(id) = w.upstream_id {
        let id = match id {
            Value::String(s) => s,
            Value::Number(n) => n.to_string(),
            _ => return Err(invalid(NAME, "upstream_id must be a string or integer")),
        };
        return Ok(match upstreams.get(id.as_str()) {
            Some(up) => Target::Upstream(Arc::new(
                balancer(up).map_err(|e| invalid(NAME, format!("upstream {id}: {e}")))?,
            )),
            None => Target::Missing(id),
        });
    }
    match w.upstream {
        Some(up) => {
            if up.get("warm_up_conf").is_some() {
                return Err(invalid(
                    NAME,
                    "warm_up_conf is not supported by the upstream of the traffic-split plugin",
                ));
            }
            let up = serde_json::from_value(up)
                .map_err(|e| invalid(NAME, format!("invalid upstream: {e}")))?;
            let b = balancer(&up).map_err(|e| invalid(NAME, format!("invalid upstream: {e}")))?;
            Ok(Target::Upstream(Arc::new(b)))
        }
        None => Ok(Target::Route),
    }
}

impl TrafficSplit {
    pub fn from_conf(conf: &Value, upstreams: &Upstreams) -> Result<Self, BuildError> {
        Self::build(conf, upstreams, false)
    }

    /// The stream plugin: its upstreams are stream upstreams (TCP or UDP,
    /// `tls` for TLS), as the route's.
    pub fn for_stream(conf: &Value, upstreams: &Upstreams) -> Result<Self, BuildError> {
        Self::build(conf, upstreams, true)
    }

    fn build(conf: &Value, upstreams: &Upstreams, stream: bool) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let mut rules = Vec::new();
        for r in c.rules {
            let matches = r
                .matches
                .map(|list| {
                    list.into_iter()
                        .map(|m| {
                            Expr::compile(&m.vars.unwrap_or(Value::Array(Vec::new()))).map_err(
                                |e| {
                                    invalid(
                                        NAME,
                                        format!("failed to validate the 'vars' expression: {e}"),
                                    )
                                },
                            )
                        })
                        .collect::<Result<Vec<_>, _>>()
                })
                .transpose()?;
            let weighted = r.weighted_upstreams.unwrap_or_else(|| {
                vec![WeightedConf {
                    upstream_id: None,
                    upstream: None,
                    weight: 1,
                }]
            });
            if weighted.is_empty() || weighted.len() > 20 {
                return Err(invalid(NAME, "weighted_upstreams needs 1 to 20 items"));
            }
            let weights: Vec<u32> = weighted.iter().map(|w| w.weight).collect();
            let targets = weighted
                .into_iter()
                .map(|w| target(w, upstreams, stream))
                .collect::<Result<Vec<_>, _>>()?;
            rules.push(Rule {
                matches,
                targets,
                ring: ring(&weights),
                next: AtomicUsize::new(0),
            });
        }
        Ok(TrafficSplit { rules })
    }
}

impl Rule {
    fn pick(&self) -> &Target {
        if self.ring.is_empty() {
            return &Target::Route;
        }
        let i = self.next.fetch_add(1, Ordering::Relaxed);
        &self.targets[self.ring[i % self.ring.len()]]
    }
}

impl Plugin for TrafficSplit {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        966
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        for rule in &self.rules {
            if let Some(Target::Missing(id)) = rule
                .targets
                .iter()
                .find(|t| matches!(t, Target::Missing(_)))
            {
                return Outcome::Reply(Reply {
                    status: 500,
                    headers: vec![("content-type".into(), "text/plain".into())],
                    body: format!("failed to fetch upstream info by upstream id: {id}"),
                });
            }
            let selected = match &rule.matches {
                None => true,
                Some(list) => {
                    let lookup =
                        |name: &str| crate::vars::get(name, req, ctx).map(|v| v.into_owned());
                    list.iter().any(|e| e.eval(&lookup))
                }
            };
            if selected {
                if let Target::Upstream(b) = rule.pick() {
                    ctx.upstream = Some(b.clone());
                }
                return Outcome::Continue;
            }
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::Upstream;
    use crate::plugins::testutil::Req;
    use serde_json::json;
    use std::collections::HashMap;

    fn upstream(host: &str) -> Upstream {
        serde_json::from_value(json!({"nodes": {format!("{host}:80"): 1}})).unwrap()
    }

    fn split(conf: Value) -> TrafficSplit {
        let canary = upstream("canary");
        let ups: Upstreams = HashMap::from([("canary", &canary)]);
        TrafficSplit::from_conf(&conf, &ups).unwrap()
    }

    /// Host of the upstream chosen for `req` ("route" for the route's own).
    fn pick(p: &TrafficSplit, req: &Req) -> Result<String, u16> {
        let mut ctx = PluginCtx::default();
        match p.access(&req.info(), &mut ctx, &Consumers::default()) {
            Outcome::Reply(r) => Err(r.status),
            Outcome::Continue => Ok(ctx
                .upstream
                .map_or("route".into(), |b| b.pick(&[]).unwrap().host)),
        }
    }

    #[test]
    fn weights_split_the_traffic() {
        let p = split(json!({"rules": [{"weighted_upstreams": [
            {"upstream_id": "canary", "weight": 1},
            {"weight": 3}
        ]}]}));
        let picks: Vec<_> = (0..8).map(|_| pick(&p, &Req::get("/")).unwrap()).collect();
        assert_eq!(picks.iter().filter(|h| *h == "canary").count(), 2);
        assert_eq!(picks.iter().filter(|h| *h == "route").count(), 6);
    }

    #[test]
    fn inline_upstreams_and_zero_weights() {
        let p = split(json!({"rules": [{"weighted_upstreams": [
            {"upstream": {"nodes": {"blue:8080": 1}}, "weight": 2},
            {"upstream_id": "canary", "weight": 0}
        ]}]}));
        for _ in 0..4 {
            assert_eq!(pick(&p, &Req::get("/")).unwrap(), "blue");
        }
    }

    #[test]
    fn the_first_matching_rule_wins_and_no_match_keeps_the_route_upstream() {
        let p = split(json!({"rules": [
            {"match": [{"vars": [["http_x_beta", "==", "1"]]}, {"vars": [["arg_beta", "==", "1"]]}],
             "weighted_upstreams": [{"upstream_id": "canary"}]},
            {"match": [{"vars": [["http_x_blue", "==", "1"]]}],
             "weighted_upstreams": [{"upstream": {"nodes": {"blue:80": 1}}}]}
        ]}));
        assert_eq!(
            pick(&p, &Req::get("/").header("x-beta", "1")).unwrap(),
            "canary"
        );
        assert_eq!(
            pick(&p, &Req::get("/?beta=1")).unwrap(),
            "canary",
            "any match of a rule"
        );
        assert_eq!(
            pick(&p, &Req::get("/").header("x-blue", "1")).unwrap(),
            "blue"
        );
        assert_eq!(pick(&p, &Req::get("/")).unwrap(), "route");
    }

    #[test]
    fn an_unknown_upstream_id_fails_requests_that_reach_its_rule() {
        let p = split(json!({"rules": [
            {"match": [{"vars": [["http_x_beta", "==", "1"]]}],
             "weighted_upstreams": [{"upstream_id": "canary"}]},
            {"weighted_upstreams": [{"upstream_id": "gone"}]}
        ]}));
        assert_eq!(
            pick(&p, &Req::get("/").header("x-beta", "1")).unwrap(),
            "canary"
        );
        assert_eq!(pick(&p, &Req::get("/")), Err(500));
    }

    #[test]
    fn stream_upstreams_speak_tls_by_their_scheme() {
        let conf = json!({"rules": [{"weighted_upstreams": [
            {"upstream": {"scheme": "tls", "nodes": {"db:5432": 1}}}
        ]}]});
        let ups = Upstreams::new();
        let p = TrafficSplit::for_stream(&conf, &ups).unwrap();
        let mut ctx = PluginCtx::default();
        p.access(&Req::get("/").info(), &mut ctx, &Consumers::default());
        assert!(ctx.upstream.unwrap().tls);
        // on HTTP routes, tls is not a scheme
        assert!(TrafficSplit::from_conf(&conf, &ups).is_err());
    }

    #[test]
    fn no_rules_change_nothing() {
        assert_eq!(pick(&split(json!({})), &Req::get("/")).unwrap(), "route");
    }

    #[test]
    fn invalid_configurations() {
        let ups = Upstreams::new();
        for conf in [
            json!({"rules": [{"match": [{"vars": ["x"]}]}]}),
            json!({"rules": [{"weighted_upstreams": []}]}),
            json!({"rules": [{"weighted_upstreams": [{"weight": -1}]}]}),
            json!({"rules": [{"weighted_upstreams": [{"upstream": {"nodes": {}}}]}]}),
            json!({"rules": [{"weighted_upstreams": [{"upstream": {"nodes": {"a:80": 1},
                "warm_up_conf": {}}}]}]}),
        ] {
            assert!(TrafficSplit::from_conf(&conf, &ups).is_err(), "{conf}");
        }
    }
}
