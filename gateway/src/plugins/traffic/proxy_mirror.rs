// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `proxy-mirror`: copies a share of the requests to another host and
//! ignores its answers (shadow traffic), as APISIX 3.21 does with nginx's
//! `mirror`. The plugin picks the requests and the mirror URL; the proxy
//! sends the copy ([`crate::mirror`]).

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::LazyLock;

const NAME: &str = "proxy-mirror";

static HOST: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(https?|grpcs?)://([\da-zA-Z.-]+|\[[\da-fA-F:]+\])(:\d+)?$").unwrap()
});
static PATH: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^/[^?&]+$").unwrap());

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    host: String,
    path: Option<String>,
    #[schemars(extend("enum" = ["replace", "prefix"], "default" = "replace"))]
    path_concat_mode: Option<String>,
    sample_ratio: Option<f64>,
}

#[derive(Debug)]
pub struct ProxyMirror {
    host: String,
    path: Option<String>,
    prefix: bool,
    sample_ratio: f64,
}

impl ProxyMirror {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if !HOST.is_match(&c.host) {
            return Err(invalid(
                NAME,
                format!("host {:?} is not scheme://host[:port]", c.host),
            ));
        }
        if let Some(p) = &c.path {
            if !PATH.is_match(p) {
                return Err(invalid(
                    NAME,
                    format!("path {p:?} must start with / and hold no ? or &"),
                ));
            }
        }
        let prefix = match c.path_concat_mode.as_deref() {
            None | Some("replace") => false,
            Some("prefix") => true,
            Some(m) => {
                return Err(invalid(
                    NAME,
                    format!("path_concat_mode {m:?} is not replace or prefix"),
                ))
            }
        };
        let sample_ratio = c.sample_ratio.unwrap_or(1.0);
        if !(0.00001..=1.0).contains(&sample_ratio) {
            return Err(invalid(NAME, "sample_ratio must be between 0.00001 and 1"));
        }
        Ok(ProxyMirror {
            host: c.host,
            path: c.path,
            prefix,
            sample_ratio,
        })
    }

    /// The mirror URL: the host, then the request's path and query (the
    /// upstream's, if already rewritten), replaced or prefixed by `path`.
    fn url(&self, req: &RequestInfo, ctx: &PluginCtx) -> String {
        let args = req.query.map(|q| format!("?{q}")).unwrap_or_default();
        let uri = match &ctx.upstream_uri {
            Some(u) => u.clone(),
            None => format!("{}{args}", req.path),
        };
        let uri = match &self.path {
            Some(p) if self.prefix => format!("{p}{uri}"),
            Some(p) => format!("{p}{args}"),
            None => uri,
        };
        format!("{}{uri}", self.host)
    }
}

impl Plugin for ProxyMirror {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1010
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if self.sample_ratio >= 1.0 || rand::random::<f64>() < self.sample_ratio {
            ctx.mirror = Some(self.url(req, ctx));
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn mirror(conf: Value, req: Req, ctx: &mut PluginCtx) -> Option<String> {
        let p = ProxyMirror::from_conf(&conf).unwrap();
        assert!(matches!(
            p.access(&req.info(), ctx, &Consumers::default()),
            Outcome::Continue
        ));
        ctx.mirror.take()
    }

    #[test]
    fn mirrors_to_the_host_with_the_request_uri() {
        let mut ctx = PluginCtx::default();
        let host = json!({"host": "http://shadow:8080"});
        assert_eq!(
            mirror(host.clone(), Req::get("/a/b?x=1"), &mut ctx).as_deref(),
            Some("http://shadow:8080/a/b?x=1")
        );
        ctx.upstream_uri = Some("/rewritten?y=2".into());
        assert_eq!(
            mirror(host, Req::get("/a/b?x=1"), &mut ctx).as_deref(),
            Some("http://shadow:8080/rewritten?y=2")
        );
    }

    #[test]
    fn a_path_replaces_or_prefixes_the_uri() {
        let mut ctx = PluginCtx::default();
        let conf = json!({"host": "https://[::1]", "path": "/copy"});
        assert_eq!(
            mirror(conf.clone(), Req::get("/a?x=1"), &mut ctx).as_deref(),
            Some("https://[::1]/copy?x=1")
        );
        assert_eq!(
            mirror(conf.clone(), Req::get("/a"), &mut ctx).as_deref(),
            Some("https://[::1]/copy")
        );
        let mut conf = conf;
        conf["path_concat_mode"] = json!("prefix");
        assert_eq!(
            mirror(conf, Req::get("/a?x=1"), &mut ctx).as_deref(),
            Some("https://[::1]/copy/a?x=1")
        );
    }

    #[test]
    fn sample_ratio_mirrors_a_share() {
        let mut ctx = PluginCtx::default();
        let conf = json!({"host": "http://s", "sample_ratio": 0.5});
        let hits = (0..2000)
            .filter(|_| mirror(conf.clone(), Req::get("/"), &mut ctx).is_some())
            .count();
        assert!((800..1200).contains(&hits), "{hits}");
    }

    #[test]
    fn bad_configurations_are_refused() {
        for conf in [
            json!({}),
            json!({"host": "http://s/"}),
            json!({"host": "http://s/path"}),
            json!({"host": "ftp://s"}),
            json!({"host": "http://s", "path": "nope"}),
            json!({"host": "http://s", "path": "/a?b"}),
            json!({"host": "http://s", "path_concat_mode": "append"}),
            json!({"host": "http://s", "sample_ratio": 0}),
            json!({"host": "http://s", "sample_ratio": 1.5}),
        ] {
            assert!(
                matches!(ProxyMirror::from_conf(&conf), Err(BuildError::Invalid(_))),
                "{conf}"
            );
        }
        // gRPC hosts mirror gRPC routes
        assert!(ProxyMirror::from_conf(&json!({"host": "grpc://s:50051"})).is_ok());
        assert!(ProxyMirror::from_conf(&json!({"host": "grpcs://[::1]"})).is_ok());
    }
}
