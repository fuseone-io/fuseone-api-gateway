// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `geoip-restriction`: who may call by where they are, from the GeoIP
//! database (`--geoip-database`). Rules name a country (ISO 3166 code), a
//! continent (`AF`, `AN`, `AS`, `EU`, `NA`, `OC`, `SA`) or a circle
//! (`latitude`, `longitude`, `distance` in meters). A client in a `deny`
//! rule is refused; with `allow` rules, a client in none of them is too.
//! Clients the database does not know (private addresses among them) are
//! refused, unless `fail_on_unknown` is false.

use crate::metrics::metrics;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "geoip-restriction";

#[derive(Debug, Default, Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct RuleConf {
    country: Option<String>,
    continent: Option<String>,
    latitude: Option<f64>,
    longitude: Option<f64>,
    distance: Option<f64>,
}

/// A rule, or a bare country code: what a country list (`$list://`) puts
/// in a rule list.
#[derive(Debug)]
struct RuleEntry(RuleConf);

impl<'de> Deserialize<'de> for RuleEntry {
    fn deserialize<D: serde::Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        match Value::deserialize(d)? {
            Value::String(country) => Ok(RuleEntry(RuleConf {
                country: Some(country),
                ..RuleConf::default()
            })),
            v => serde_json::from_value(v)
                .map(RuleEntry)
                .map_err(serde::de::Error::custom),
        }
    }
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

/// A bare string is a country code.
impl JsonSchema for RuleEntry {
    fn schema_name() -> std::borrow::Cow<'static, str> {
        "RuleEntry".into()
    }

    fn json_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
        schemars::json_schema!({"anyOf": [{"type": "string"}, g.subschema_for::<RuleConf>()]})
    }
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct Conf {
    allow: Option<Vec<RuleEntry>>,
    deny: Option<Vec<RuleEntry>>,
    #[serde(default = "yes")]
    fail_on_unknown: bool,
    rejected_code: Option<u16>,
    rejected_msg: Option<String>,
}

fn yes() -> bool {
    true
}

#[derive(Debug, Clone, PartialEq)]
enum Rule {
    Country(String),
    Continent(String),
    Near { lat: f64, lon: f64, meters: f64 },
}

const CONTINENTS: &[&str] = &["AF", "AN", "AS", "EU", "NA", "OC", "SA"];

impl Rule {
    fn parse(r: RuleConf) -> Result<Rule, String> {
        let circle = r.latitude.is_some() || r.longitude.is_some() || r.distance.is_some();
        match (r.country, r.continent, circle) {
            (Some(c), None, false) => {
                let c = c.trim().to_ascii_uppercase();
                if c.len() != 2 || !c.bytes().all(|b| b.is_ascii_uppercase()) {
                    return Err(format!("country {c:?} is not an ISO 3166 code"));
                }
                Ok(Rule::Country(c))
            }
            (None, Some(c), false) => {
                let c = c.trim().to_ascii_uppercase();
                if !CONTINENTS.contains(&c.as_str()) {
                    return Err(format!(
                        "continent {c:?} is not one of {}",
                        CONTINENTS.join(", ")
                    ));
                }
                Ok(Rule::Continent(c))
            }
            (None, None, true) => {
                let (Some(lat), Some(lon), Some(meters)) = (r.latitude, r.longitude, r.distance)
                else {
                    return Err("a distance rule needs latitude, longitude and distance".into());
                };
                if !(-90.0..=90.0).contains(&lat) || !(-180.0..=180.0).contains(&lon) {
                    return Err("latitude must be -90 to 90 and longitude -180 to 180".into());
                }
                if !(meters > 0.0 && meters.is_finite()) {
                    return Err("distance must be a positive number of meters".into());
                }
                Ok(Rule::Near { lat, lon, meters })
            }
            _ => {
                Err("a rule is a country, a continent, or latitude, longitude and distance".into())
            }
        }
    }

    fn matches(&self, geo: &crate::geoip::Geo) -> bool {
        match self {
            Rule::Country(c) => geo.country_code.as_deref() == Some(c),
            Rule::Continent(c) => geo.continent_code.as_deref() == Some(c),
            Rule::Near { lat, lon, meters } => match (geo.latitude, geo.longitude) {
                (Some(la), Some(lo)) => crate::geoip::distance(*lat, *lon, la, lo) < *meters,
                _ => false,
            },
        }
    }
}

#[derive(Debug)]
pub struct GeoipRestriction {
    allow: Option<Vec<Rule>>,
    deny: Vec<Rule>,
    fail_on_unknown: bool,
    code: u16,
    message: String,
}

fn rules(list: Option<Vec<RuleEntry>>, key: &str) -> Result<Option<Vec<Rule>>, BuildError> {
    let Some(list) = list else { return Ok(None) };
    if list.is_empty() {
        return Err(invalid(NAME, format!("{key} must not be empty")));
    }
    list.into_iter()
        .enumerate()
        .map(|(i, r)| Rule::parse(r.0).map_err(|e| invalid(NAME, format!("{key}[{i}]: {e}"))))
        .collect::<Result<Vec<_>, _>>()
        .map(Some)
}

impl GeoipRestriction {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let allow = rules(c.allow, "allow")?;
        let deny = rules(c.deny, "deny")?;
        if allow.is_none() && deny.is_none() {
            return Err(invalid(NAME, "needs allow or deny rules"));
        }
        if !crate::geoip::installed() {
            return Err(invalid(
                NAME,
                "no GeoIP database: start the gateway with --geoip-database",
            ));
        }
        let code = c.rejected_code.unwrap_or(403);
        if !(400..=599).contains(&code) {
            return Err(invalid(NAME, "rejected_code must be 400 to 599"));
        }
        let message = c
            .rejected_msg
            .unwrap_or_else(|| "You're not allowed to access this resource".into());
        if message.is_empty() || message.len() > 1024 {
            return Err(invalid(NAME, "rejected_msg must be 1 to 1024 characters"));
        }
        Ok(GeoipRestriction {
            allow,
            deny: deny.unwrap_or_default(),
            fail_on_unknown: c.fail_on_unknown,
            code,
            message,
        })
    }

    /// The metric outcome, and the error key when refused.
    fn check(&self, req: &RequestInfo, ctx: &PluginCtx) -> (&'static str, Option<&'static str>) {
        let Some(geo) = ctx.geo(req) else {
            return if self.fail_on_unknown {
                ("unknown", Some("GEOIP_FILTERING_UNKNOWN"))
            } else {
                ("unknown_allowed", None)
            };
        };
        let denied = self.deny.iter().any(|r| r.matches(&geo))
            || self
                .allow
                .as_ref()
                .is_some_and(|a| !a.iter().any(|r| r.matches(&geo)));
        if denied {
            ("denied", Some("GEOIP_FILTERING_INVALID"))
        } else {
            ("ok", None)
        }
    }
}

impl Plugin for GeoipRestriction {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // right after ip-restriction (3000) and ua-restriction (2999)
        2995
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let (outcome, key) = self.check(req, ctx);
        metrics()
            .geoip
            .with_label_values(&[req.route_id, outcome])
            .inc();
        let Some(key) = key else {
            return Outcome::Continue;
        };
        let geo = ctx.geo(req);
        let country = geo.as_ref().and_then(|g| g.country_code.clone());
        log::warn!(target: "fuseone_gw::geoip_restriction",
            "{}", serde_json::json!({"route": req.route_id, "error_key": key,
                                     "client_ip": ctx.client_ip(req), "country": country}));
        let body = serde_json::json!({"message": self.message, "error_key": key});
        Outcome::Reply(Reply {
            status: self.code,
            headers: vec![("content-type".into(), "application/json".into())],
            body: format!("{body}\n"),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn plugin(conf: Value) -> GeoipRestriction {
        crate::geoip::use_sample();
        GeoipRestriction::from_conf(&conf).unwrap()
    }

    fn err(conf: Value) -> String {
        crate::geoip::use_sample();
        match GeoipRestriction::from_conf(&conf) {
            Err(BuildError::Invalid(e)) => e,
            other => panic!("expected an invalid config, got {other:?}"),
        }
    }

    fn on(route: &str, ip: &str) -> Req {
        let mut r = Req::get("/").with_ip(ip);
        r.route_id = route.into();
        r
    }

    /// The status and error key, or (0, "") when the request went on.
    fn run(p: &GeoipRestriction, req: &Req) -> (u16, String) {
        run_ctx(p, req, &mut PluginCtx::default())
    }

    fn run_ctx(p: &GeoipRestriction, req: &Req, ctx: &mut PluginCtx) -> (u16, String) {
        match p.access(&req.info(), ctx, &Consumers::default()) {
            Outcome::Continue => (0, String::new()),
            Outcome::Reply(r) => {
                let v: Value = serde_json::from_str(&r.body).unwrap();
                (r.status, v["error_key"].as_str().unwrap().to_string())
            }
        }
    }

    fn count(route: &str, outcome: &str) -> u64 {
        metrics().geoip.with_label_values(&[route, outcome]).get()
    }

    #[test]
    fn config_checks() {
        let p = plugin(json!({"allow": [{"country": "br"}, {"continent": "eu"},
            {"latitude": -23.5, "longitude": -46.6, "distance": 50000}]}));
        assert_eq!(
            p.allow.as_deref().unwrap(),
            [
                Rule::Country("BR".into()),
                Rule::Continent("EU".into()),
                Rule::Near {
                    lat: -23.5,
                    lon: -46.6,
                    meters: 50000.0
                }
            ]
        );
        assert!(p.fail_on_unknown);
        assert_eq!(
            (p.code, p.message.as_str()),
            (403, "You're not allowed to access this resource")
        );
        assert!(err(json!({})).contains("needs allow or deny"));
        assert!(err(json!({"allow": []})).contains("allow must not be empty"));
        assert!(err(json!({"deny": [{"country": "BRA"}]})).contains("deny[0]: country \"BRA\""));
        assert!(err(json!({"deny": [{"country": "B1"}]})).contains("ISO 3166"));
        assert!(err(json!({"deny": [{"continent": "XX"}]})).contains("continent \"XX\""));
        assert!(err(json!({"allow": [{"latitude": 1.0, "longitude": 2.0}]}))
            .contains("needs latitude, longitude and distance"));
        assert!(
            err(json!({"allow": [{"latitude": 91.0, "longitude": 2.0, "distance": 1}]}))
                .contains("latitude must be")
        );
        assert!(
            err(json!({"allow": [{"latitude": 1.0, "longitude": 181.0, "distance": 1}]}))
                .contains("longitude")
        );
        assert!(
            err(json!({"allow": [{"latitude": 1.0, "longitude": 2.0, "distance": 0}]}))
                .contains("positive")
        );
        assert!(
            err(json!({"allow": [{"country": "BR", "continent": "SA"}]})).contains("a rule is")
        );
        assert!(err(json!({"allow": [{"country": "BR", "distance": 5}]})).contains("a rule is"));
        assert!(err(json!({"allow": [{}]})).contains("a rule is"));
        assert!(
            err(json!({"allow": [{"country": "BR"}], "rejected_code": 302}))
                .contains("rejected_code")
        );
        assert!(
            err(json!({"allow": [{"country": "BR"}], "rejected_msg": ""})).contains("rejected_msg")
        );
        assert!(
            err(json!({"allow": [{"country": "BR"}], "whitelistRules": []}))
                .contains("whitelistRules")
        );
        crate::geoip::use_none();
        match GeoipRestriction::from_conf(&json!({"allow": [{"country": "BR"}]})) {
            Err(BuildError::Invalid(e)) => assert!(e.contains("--geoip-database"), "{e}"),
            other => panic!("{other:?}"),
        }
    }

    #[test]
    fn country_codes_stand_for_country_rules() {
        // a country list's values, as $list:// puts them
        let p = plugin(json!({"allow": ["BR", {"continent": "AS"}], "deny": ["PT"]}));
        assert_eq!(run(&p, &on("geo-codes", "200.1.2.3")).0, 0, "Brazil");
        assert_eq!(run(&p, &on("geo-codes", "85.1.1.1")).0, 403, "Portugal");
        assert!(err(json!({"allow": ["BRA"]})).contains("allow[0]: country \"BRA\""));
        assert!(err(json!({"allow": [{"country": "BR", "town": "x"}]})).contains("town"));
    }

    #[test]
    fn allow_rules_let_in_only_who_is_inside() {
        let p = plugin(json!({"allow": [{"country": "BR"}, {"continent": "AS"}]}));
        let r = "geo-allow";
        assert_eq!(run(&p, &on(r, "200.1.2.3")), (0, "".into()), "Brazil");
        assert_eq!(run(&p, &on(r, "2001:db8::7")), (0, "".into()), "Asia");
        assert_eq!(run(&p, &on(r, "::ffff:200.1.2.3")).0, 0, "IPv4-mapped");
        let invalid = (403, "GEOIP_FILTERING_INVALID".to_string());
        assert_eq!(run(&p, &on(r, "85.1.1.1")), invalid, "Portugal");
        assert_eq!(run(&p, &on(r, "5.1.1.1")), invalid, "Germany");
        let unknown = (403, "GEOIP_FILTERING_UNKNOWN".to_string());
        assert_eq!(run(&p, &on(r, "8.8.8.8")), unknown, "not in the database");
        assert_eq!(run(&p, &on(r, "10.0.0.1")), unknown, "private");
        assert_eq!(run(&p, &on(r, "garbage")), unknown);
        assert_eq!(
            (count(r, "ok"), count(r, "denied"), count(r, "unknown")),
            (3, 2, 3)
        );
    }

    #[test]
    fn deny_rules_and_unknown_clients() {
        let p = plugin(
            json!({"deny": [{"country": "PT"}], "fail_on_unknown": false,
            "rejected_code": 451, "rejected_msg": "Not here"}),
        );
        let r = "geo-deny";
        assert_eq!(run(&p, &on(r, "200.1.2.3")).0, 0);
        assert_eq!(run(&p, &on(r, "8.8.8.8")).0, 0, "unknown passes");
        match p.access(
            &on(r, "85.1.1.1").info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        ) {
            Outcome::Reply(rep) => {
                assert_eq!(rep.status, 451);
                assert_eq!(
                    rep.body,
                    "{\"error_key\":\"GEOIP_FILTERING_INVALID\",\"message\":\"Not here\"}\n"
                );
            }
            other => panic!("{other:?}"),
        }
        assert_eq!(count(r, "unknown_allowed"), 1);
        // deny wins over allow
        let p = plugin(json!({"allow": [{"continent": "SA"}], "deny": [{"country": "BR"}]}));
        assert_eq!(run(&p, &on(r, "200.1.2.3")).0, 403);
    }

    #[test]
    fn distance_rules() {
        // 50 km around São Paulo: Campinas (~84 km) is out, 100 km is in
        let near = |km: f64| {
            plugin(
                json!({"allow": [{"latitude": -23.55, "longitude": -46.63, "distance": km * 1000.0}]}),
            )
        };
        assert_eq!(run(&near(50.0), &on("geo-near", "200.1.1.1")).0, 0);
        assert_eq!(run(&near(50.0), &on("geo-near", "177.1.1.1")).0, 403);
        assert_eq!(run(&near(100.0), &on("geo-near", "177.1.1.1")).0, 0);
        // a record without a location is never near
        assert_eq!(run(&near(20_000.0), &on("geo-near", "5.1.1.1")).0, 403);
    }

    #[test]
    fn the_address_is_the_one_real_ip_set_and_variables_read_it() {
        let p = plugin(json!({"allow": [{"country": "BR"}]}));
        let req = on("geo-real", "85.1.1.1");
        let mut ctx = PluginCtx {
            client_ip: Some("200.9.9.9".into()),
            ..Default::default()
        };
        assert_eq!(run_ctx(&p, &req, &mut ctx).0, 0);
        let info = req.info();
        let var = |n: &str| crate::vars::get(n, &info, &ctx).map(|v| v.into_owned());
        assert_eq!(var("geoip_country_code").as_deref(), Some("BR"));
        assert_eq!(var("geoip_city_name").as_deref(), Some("Sao Paulo"));
        assert_eq!(var("geoip_region_code").as_deref(), Some("SP"));
        assert_eq!(var("geoip_continent_code").as_deref(), Some("SA"));
        assert_eq!(var("geoip_latitude").as_deref(), Some("-23.55"));
        assert_eq!(var("geoip_nope"), None);
        // the address changed after the lookup: looked up again
        ctx.client_ip = Some("85.1.1.1".into());
        let info = req.info();
        assert_eq!(
            crate::vars::get("geoip_country_code", &info, &ctx).as_deref(),
            Some("PT")
        );
        // the variables without the plugin, and without a record
        let ctx = PluginCtx::default();
        let unknown = on("geo-real", "8.8.8.8");
        assert_eq!(
            crate::vars::get("geoip_country_code", &unknown.info(), &ctx),
            None
        );
    }
}
