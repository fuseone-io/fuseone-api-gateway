// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `real-ip`: takes the client address from a variable (a header such as
//! X-Forwarded-For or X-Real-IP, an argument...) for later plugins and the
//! upstream request. With `trusted_addresses`, only connections from those
//! addresses may set it.

use crate::ipmatch::IpMatcher;
use crate::plugins::{parse, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo};
use crate::realip::parse_ip;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "real-ip";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    source: String,
    trusted_addresses: Option<Vec<String>>,
    #[serde(default)]
    recursive: bool,
}

#[derive(Debug)]
pub struct RealIp {
    source: String,
    trusted: Option<IpMatcher>,
    recursive: bool,
}

impl RealIp {
    pub fn from_conf(conf: &Value) -> Result<Self, crate::plugins::BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.source.is_empty() {
            return Err(crate::plugins::invalid(NAME, "source must not be empty"));
        }
        let trusted = match c.trusted_addresses {
            Some(list) if list.is_empty() => {
                return Err(crate::plugins::invalid(
                    NAME,
                    "trusted_addresses must not be empty",
                ))
            }
            Some(list) => {
                Some(IpMatcher::new(&list).map_err(|e| crate::plugins::invalid(NAME, e))?)
            }
            None => None,
        };
        Ok(RealIp {
            source: c.source,
            trusted,
            recursive: c.recursive,
        })
    }

    /// The address named by `source`, before validation.
    fn address(&self, req: &RequestInfo, ctx: &PluginCtx) -> Option<String> {
        if self.source != "http_x_forwarded_for" {
            return crate::vars::get(&self.source, req, ctx).map(|v| v.into_owned());
        }
        // The last X-Forwarded-For header, then its last address (or, with
        // `recursive`, the last one that is not a trusted proxy).
        let xff = req
            .headers
            .get_all("x-forwarded-for")
            .iter()
            .next_back()?
            .to_str()
            .ok()?;
        let Some(idx) = xff.rfind(',') else {
            return Some(xff.to_string());
        };
        if let (true, Some(trusted)) = (self.recursive, &self.trusted) {
            let addrs: Vec<&str> = xff.split(',').map(str::trim_start).collect();
            let untrusted = addrs[1..].iter().rev().find(|a| !trusted.matches(a));
            return Some(untrusted.unwrap_or(&addrs[0]).to_string());
        }
        Some(xff[idx + 1..].trim_start_matches(' ').to_string())
    }
}

impl Plugin for RealIp {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        23000
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if let Some(trusted) = &self.trusted {
            // the proxy the request came from: after --real-ip-header, the
            // connection's, not the client it named
            let peer = ctx.peer_ip.as_deref().unwrap_or(ctx.client_ip(req));
            if !trusted.matches(peer) {
                return Outcome::Continue;
            }
        }
        if let Some(ip) = self.address(req, ctx).as_deref().and_then(parse_ip) {
            ctx.client_ip = Some(ip.to_string());
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    #[test]
    fn trusted_addresses_are_checked_against_the_connection_after_the_listener() {
        // the listener took 203.0.113.9 from the ingress 10.0.0.5
        let p = RealIp::from_conf(&json!({"source": "http_x_real_ip",
            "trusted_addresses": ["10.0.0.0/8"]}))
        .unwrap();
        let mut req = Req::get("/").header("x-real-ip", "198.51.100.4");
        req.client_ip = "203.0.113.9".into();
        let mut ctx = PluginCtx {
            peer_ip: Some("10.0.0.5".into()),
            ..Default::default()
        };
        p.access(&req.info(), &mut ctx, &Consumers::default());
        assert_eq!(ctx.client_ip.as_deref(), Some("198.51.100.4"));
    }

    fn run(conf: Value, req: Req) -> Option<String> {
        let p = RealIp::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            p.access(&req.info(), &mut ctx, &Consumers::default()),
            Outcome::Continue
        );
        ctx.client_ip
    }

    #[test]
    fn takes_the_address_from_a_header() {
        let req = Req::get("/").header("x-real-ip", "203.0.113.7");
        assert_eq!(
            run(json!({"source": "http_x_real_ip"}), req).as_deref(),
            Some("203.0.113.7")
        );
        let req = Req::get("/").header("x-real-ip", "203.0.113.7:8080");
        assert_eq!(
            run(json!({"source": "http_x_real_ip"}), req).as_deref(),
            Some("203.0.113.7")
        );
        let req = Req::get("/").header("x-real-ip", "[2001:db8::1]:443");
        assert_eq!(
            run(json!({"source": "http_x_real_ip"}), req).as_deref(),
            Some("2001:db8::1")
        );
        let req = Req::get("/").header("x-real-ip", "2001:db8::2");
        assert_eq!(
            run(json!({"source": "http_x_real_ip"}), req).as_deref(),
            Some("2001:db8::2")
        );
        let req = Req::get("/?ip=198.51.100.1");
        assert_eq!(
            run(json!({"source": "arg_ip"}), req).as_deref(),
            Some("198.51.100.1")
        );
    }

    #[test]
    fn ignores_missing_and_bad_addresses() {
        assert_eq!(
            run(json!({"source": "http_x_real_ip"}), Req::get("/")),
            None
        );
        for bad in [
            "example.com",
            "10.0.0.1:0",
            "10.0.0.1:70000",
            "[::1",
            "1.2.3",
        ] {
            let req = Req::get("/").header("x-real-ip", bad);
            assert_eq!(run(json!({"source": "http_x_real_ip"}), req), None, "{bad}");
        }
    }

    #[test]
    fn x_forwarded_for_uses_the_last_address() {
        let conf = json!({"source": "http_x_forwarded_for"});
        let req = Req::get("/").header("x-forwarded-for", "1.1.1.1, 2.2.2.2,  3.3.3.3");
        assert_eq!(run(conf.clone(), req).as_deref(), Some("3.3.3.3"));
        // several headers: the last one
        let req = Req::get("/")
            .header("x-forwarded-for", "1.1.1.1")
            .header("x-forwarded-for", "4.4.4.4, 5.5.5.5");
        assert_eq!(run(conf, req).as_deref(), Some("5.5.5.5"));
    }

    #[test]
    fn recursive_skips_trusted_proxies() {
        let conf = json!({"source": "http_x_forwarded_for", "recursive": true,
            "trusted_addresses": ["10.0.0.0/8"]});
        let req = Req::get("/")
            .with_ip("10.0.0.2")
            .header("x-forwarded-for", "6.6.6.6, 7.7.7.7, 10.1.1.1, 10.2.2.2");
        assert_eq!(run(conf.clone(), req).as_deref(), Some("7.7.7.7"));
        // all trusted: the first address
        let req = Req::get("/")
            .with_ip("10.0.0.2")
            .header("x-forwarded-for", "10.9.9.9, 10.1.1.1");
        assert_eq!(run(conf, req).as_deref(), Some("10.9.9.9"));
    }

    #[test]
    fn untrusted_peers_cannot_set_the_address() {
        let conf = json!({"source": "http_x_real_ip", "trusted_addresses": ["10.0.0.0/8"]});
        let spoofed = Req::get("/")
            .with_ip("192.0.2.1")
            .header("x-real-ip", "1.2.3.4");
        assert_eq!(run(conf.clone(), spoofed), None);
        let proxied = Req::get("/")
            .with_ip("10.0.0.5")
            .header("x-real-ip", "1.2.3.4");
        assert_eq!(run(conf, proxied).as_deref(), Some("1.2.3.4"));
    }

    #[test]
    fn validates_configuration() {
        assert!(RealIp::from_conf(&json!({})).is_err());
        assert!(RealIp::from_conf(&json!({"source": ""})).is_err());
        assert!(RealIp::from_conf(&json!({"source": "x", "trusted_addresses": ["nope"]})).is_err());
        assert!(RealIp::from_conf(&json!({"source": "x", "trusted_addresses": []})).is_err());
    }
}
