// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! public-api: exposes a plugin's API on a route, as APISIX's plugin of the
//! same name. The one API this gateway has is graphql-proxy-cache's purge
//! (`PURGE /apisix/plugin/graphql-proxy-cache/<strategy>/<route_id>/<key>`);
//! any other request answers 404, as APISIX does when no API matches.

use crate::plugins::cache::graphql_proxy_cache::{purge, PURGE_PREFIX};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;

pub const NAME: &str = "public-api";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> serde_json::Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, Default, JsonSchema)]
#[serde(default)]
struct Conf {
    /// The API's URI, when it differs from the route's.
    uri: Option<String>,
}

pub struct PublicApi {
    uri: Option<String>,
}

impl PublicApi {
    pub fn from_conf(v: &serde_json::Value) -> Result<Self, BuildError> {
        let conf: Conf = serde_json::from_value(v.clone()).map_err(|e| invalid(NAME, e))?;
        Ok(PublicApi { uri: conf.uri })
    }
}

impl Plugin for PublicApi {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        501
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Reply(Reply::status_page(404))
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            let uri = self.uri.as_deref().unwrap_or(req.path);
            let api = req.method == "PURGE"
                && uri.starts_with(PURGE_PREFIX)
                && uri.len() > PURGE_PREFIX.len();
            match (api, ctx.config.clone()) {
                (true, Some(cfg)) => Outcome::Reply(purge(uri, &cfg).await),
                _ => Outcome::Reply(Reply::status_page(404)),
            }
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use serde_json::json;

    fn status(p: &PublicApi, req: &Req) -> u16 {
        let mut ctx = PluginCtx::default();
        match block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default())) {
            Outcome::Reply(r) => r.status,
            Outcome::Continue => 0,
        }
    }

    #[test]
    fn only_the_graphql_purge_api_is_known() {
        let p = PublicApi::from_conf(&json!({})).unwrap();
        // not PURGE, or another API: 404
        assert_eq!(
            status(
                &p,
                &Req::get("/apisix/plugin/graphql-proxy-cache/memory/r/k")
            ),
            404
        );
        let mut jwt = Req::get("/apisix/plugin/jwt/sign");
        jwt.method = "PURGE".into();
        assert_eq!(status(&p, &jwt), 404);
        assert!(PublicApi::from_conf(&json!({"other": 1})).is_ok());
    }
}
