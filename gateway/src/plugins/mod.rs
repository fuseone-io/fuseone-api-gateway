//! Native plugins. Each plugin is built once per configuration revision from
//! its APISIX-compatible JSON configuration, so the request path does no
//! parsing. Plugins run in descending priority, as in APISIX.

pub mod key_auth;
pub mod limit_count;
pub mod proxy_rewrite;

use http::HeaderMap;
use serde_json::Value;
use std::collections::HashMap;

/// Read-only view of the downstream request.
pub struct RequestInfo<'a> {
    pub method: &'a str,
    pub path: &'a str,
    pub query: Option<&'a str>,
    pub host: &'a str,
    pub headers: &'a HeaderMap,
    pub client_ip: &'a str,
}

impl RequestInfo<'_> {
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|v| v.to_str().ok())
    }

    pub fn query_param(&self, name: &str) -> Option<&str> {
        self.query?.split('&').find_map(|pair| {
            let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
            (k == name).then_some(v)
        })
    }
}

/// State that plugins hand to later phases of the same request.
#[derive(Debug, Default, Clone, PartialEq)]
pub struct PluginCtx {
    pub consumer: Option<String>,
    /// Path and query sent upstream, when a plugin rewrites it.
    pub upstream_uri: Option<String>,
    pub upstream_host: Option<String>,
    pub upstream_method: Option<String>,
    pub set_headers: Vec<(String, String)>,
    pub add_headers: Vec<(String, String)>,
    pub remove_headers: Vec<String>,
    /// Headers added to the response sent downstream.
    pub response_headers: Vec<(String, String)>,
}

/// A response produced by a plugin instead of proxying.
#[derive(Debug, Clone, PartialEq)]
pub struct Reply {
    pub status: u16,
    pub headers: Vec<(String, String)>,
    pub body: String,
}

impl Reply {
    /// JSON body `{"message": ...}`, as APISIX plugins answer.
    pub fn message(status: u16, message: &str) -> Self {
        Reply {
            status,
            headers: vec![("content-type".into(), "application/json".into())],
            body: serde_json::json!({ "message": message }).to_string(),
        }
    }
}

#[derive(Debug, PartialEq)]
pub enum Outcome {
    Continue,
    Reply(Reply),
}

/// Consumers indexed by credential, shared by the auth plugins.
#[derive(Debug, Default)]
pub struct Consumers {
    /// key-auth key -> consumer username
    pub by_api_key: HashMap<String, String>,
}

pub trait Plugin: Send + Sync {
    fn name(&self) -> &'static str;
    fn priority(&self) -> i32;
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome;
}

#[derive(Debug, PartialEq)]
pub enum BuildError {
    /// The plugin is not implemented by this gateway yet.
    Unsupported(String),
    /// The plugin is implemented but its configuration is invalid.
    Invalid(String),
}

/// Plugins that only observe traffic. A route that lists them is served
/// without them, because skipping them cannot weaken its security.
pub const OBSERVABILITY_ONLY: &[&str] = &[
    "prometheus",
    "opentelemetry",
    "fuseone-timing",
    "zipkin",
    "http-logger",
    "file-logger",
];

/// Builds a plugin from its name and configuration. Returns `Ok(None)` for
/// observability-only plugins, which this gateway replaces with its own
/// metrics.
pub fn build(name: &str, conf: &Value) -> Result<Option<Box<dyn Plugin>>, BuildError> {
    match name {
        "key-auth" => Ok(Some(Box::new(key_auth::KeyAuth::from_conf(conf)?))),
        "limit-count" => Ok(Some(Box::new(limit_count::LimitCount::from_conf(conf)?))),
        "proxy-rewrite" => Ok(Some(Box::new(proxy_rewrite::ProxyRewrite::from_conf(
            conf,
        )?))),
        n if OBSERVABILITY_ONLY.contains(&n) => Ok(None),
        other => Err(BuildError::Unsupported(other.to_string())),
    }
}

#[cfg(test)]
pub(crate) mod testutil {
    use super::*;

    pub struct Req {
        pub method: String,
        pub path: String,
        pub query: Option<String>,
        pub host: String,
        pub headers: HeaderMap,
        pub client_ip: String,
    }

    impl Req {
        pub fn get(path_and_query: &str) -> Self {
            let (path, query) = match path_and_query.split_once('?') {
                Some((p, q)) => (p.to_string(), Some(q.to_string())),
                None => (path_and_query.to_string(), None),
            };
            Req {
                method: "GET".into(),
                path,
                query,
                host: "api.example.com".into(),
                headers: HeaderMap::new(),
                client_ip: "10.0.0.1".into(),
            }
        }

        pub fn header(mut self, k: &'static str, v: &str) -> Self {
            self.headers.insert(k, v.parse().unwrap());
            self
        }

        pub fn with_ip(mut self, ip: &str) -> Self {
            self.client_ip = ip.into();
            self
        }

        pub fn info(&self) -> RequestInfo<'_> {
            RequestInfo {
                method: &self.method,
                path: &self.path,
                query: self.query.as_deref(),
                host: &self.host,
                headers: &self.headers,
                client_ip: &self.client_ip,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn unknown_plugins_are_reported_as_unsupported() {
        let err = build("authz-keycloak", &json!({})).err().unwrap();
        assert_eq!(err, BuildError::Unsupported("authz-keycloak".into()));
    }

    #[test]
    fn observability_plugins_are_skipped() {
        assert!(build("prometheus", &json!({})).unwrap().is_none());
    }

    #[test]
    fn query_param_lookup() {
        let r = testutil::Req::get("/x?a=1&apikey=k&b");
        assert_eq!(r.info().query_param("apikey"), Some("k"));
        assert_eq!(r.info().query_param("b"), Some(""));
        assert_eq!(r.info().query_param("zz"), None);
    }
}
