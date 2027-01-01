// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Native plugins. Each plugin is built once per configuration revision from
//! its APISIX-compatible JSON configuration, so the request path does no
//! parsing. Plugins run in descending priority, as in APISIX.

pub mod ai;
pub mod auth;
pub mod cache;
pub mod graphql;
pub mod integration;
pub mod meta_filter;
pub mod observability;
pub mod schema;
pub mod security;
pub mod tls_trust;
pub mod traffic;
pub mod transform;

// Plugins live in a folder per category; the registry below addresses them
// by name only.
pub use auth::{
    authz_keycloak, basic_auth, forward_auth, hmac_auth, jwt_auth, key_auth, ldap_auth, oidc_jwt,
    opa, openid_connect,
};
pub use security::{
    consumer_restriction, cors, csrf, request_validation, restrictions, threat_protection,
};
pub use traffic::{
    api_breaker, client_control, limit_conn, limit_count, limit_req, proxy_mirror, state,
    traffic_split,
};
pub use transform::{
    fault_injection, gzip, mocking, proxy_rewrite, real_ip, redirect, request_id, response_rewrite,
};

use http::HeaderMap;
pub use pingora::http::ResponseHeader;
use serde_json::Value;
use std::any::Any;
use std::collections::HashMap;
use std::fmt;
use std::sync::Arc;
use std::time::Duration;

/// The APISIX phase a plugin runs in. All rewrite-phase plugins run before
/// any access-phase plugin, whatever their priorities; consumer plugins are
/// merged in between, once an auth plugin has identified the consumer.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    Rewrite,
    Access,
}

/// Read-only view of the downstream request.
pub struct RequestInfo<'a> {
    pub method: &'a str,
    pub path: &'a str,
    pub query: Option<&'a str>,
    pub host: &'a str,
    pub headers: &'a HeaderMap,
    pub client_ip: &'a str,
    /// The downstream connection is TLS.
    pub https: bool,
    /// The request is HTTP/1.0 (or older).
    pub http10: bool,
    pub route_id: &'a str,
    pub service_id: Option<&'a str>,
}

impl RequestInfo<'_> {
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|v| v.to_str().ok())
    }

    /// Value of a cookie from the Cookie header(s).
    pub fn cookie(&self, name: &str) -> Option<&str> {
        self.headers
            .get_all("cookie")
            .iter()
            .filter_map(|v| v.to_str().ok())
            .flat_map(|v| v.split(';'))
            .find_map(|pair| {
                let (k, v) = pair.trim().split_once('=')?;
                (k == name).then_some(v)
            })
    }

    pub fn query_param(&self, name: &str) -> Option<&str> {
        self.query?.split('&').find_map(|pair| {
            let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
            (k == name).then_some(v)
        })
    }
}

/// A consumer, with the plugins of its group and its own (its own win),
/// compiled once per configuration revision. Credentials of auth plugins are
/// not in `plugins`: they live in the [`Consumers`] indexes.
pub struct Consumer {
    pub username: String,
    pub group_id: Option<String>,
    pub custom_id: Option<String>,
    pub plugins: Vec<PluginRef>,
    /// Set when those plugins cannot be built: requests by this consumer
    /// answer 503 rather than run without them.
    pub error: Option<String>,
    /// The consumer as written (opa's `with_consumer`).
    pub raw: Option<Arc<Value>>,
    /// The service it is bound to (its [`SERVICE_LABEL`] label): it is let
    /// through only on that service's routes, whatever their plugins.
    pub service: Option<String>,
}

/// The consumer label that binds it to a service: a credential issued for
/// one API is refused on every route of another, or of no service.
pub const SERVICE_LABEL: &str = "_fuseone_service";

/// The label of the developer portal subscription that manages a consumer.
pub const SUBSCRIPTION_LABEL: &str = "_fuseone_subscription";

/// What this data plane tells the control plane it enforces, by exact name:
/// [`SERVICE_BINDING_CAPABILITY`] means [`Consumer::serves`] holds the
/// [`SERVICE_LABEL`] binding.
pub const SERVICE_BINDING_CAPABILITY: &str = "consumer-service-binding";
pub const CAPABILITIES: &[&str] = &[SERVICE_BINDING_CAPABILITY];

impl Consumer {
    pub fn new(username: &str) -> Self {
        Consumer {
            username: username.to_string(),
            group_id: None,
            custom_id: None,
            plugins: Vec::new(),
            error: None,
            raw: None,
            service: None,
        }
    }

    /// Whether it may be served on a route of `service`.
    pub fn serves(&self, service: Option<&str>) -> bool {
        match self.service.as_deref() {
            None => true,
            Some(bound) => service == Some(bound),
        }
    }
}

impl fmt::Debug for Consumer {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Consumer")
            .field("username", &self.username)
            .field("group_id", &self.group_id)
            .finish_non_exhaustive()
    }
}

impl PartialEq for Consumer {
    fn eq(&self, other: &Self) -> bool {
        self.username == other.username
    }
}

/// The request body, read before the plugins run when one of them needs it
/// (see [`Plugin::request_body_limit`]).
#[derive(Debug, Clone, PartialEq)]
pub struct RequestBody {
    pub data: bytes::Bytes,
    /// False when reading stopped at the gateway's limit.
    pub complete: bool,
    /// The Content-Length sent by the client.
    pub declared: Option<u64>,
}

/// State that plugins hand to later phases of the same request.
#[derive(Default)]
pub struct PluginCtx {
    /// Where the client is (the address it was looked up for, and what the
    /// GeoIP database said), once a plugin or variable asked.
    pub geo: std::sync::OnceLock<(String, Option<Arc<crate::geoip::Geo>>)>,
    /// The request's GraphQL operation, read once its body was (see
    /// [`Self::graphql`]).
    pub graphql: std::sync::OnceLock<Option<crate::graphql::Operation>>,
    /// Answers in place of the upstream, when a plugin takes the request over.
    pub origin: Option<Arc<dyn Origin>>,
    /// What the AI plugins learned of the request (instance, tokens).
    pub ai: Option<Box<ai::AiCtx>>,
    /// What proxy-cache learned of the request, for its response phases.
    pub proxy_cache: Option<Box<cache::proxy_cache::State>>,
    /// What grpc-transcode learned of the request, for its response phases.
    pub grpc_transcode: Option<Box<transform::grpc_transcode::State>>,
    /// What grpc-web learned of the request; the proxy translates the
    /// response body with it as it streams.
    pub grpc_web: Option<Box<transform::grpc_web::State>>,
    /// cors allowed the request's origin (APISIX's `ctx.cors_allow_origins`):
    /// grpc-web then leaves Access-Control-Allow-Origin to it.
    pub cors_allow_origins: bool,
    /// Body of a plugin's reply when it is not text (a cached answer):
    /// sent in place of [`Reply::body`].
    pub reply_body: Option<bytes::Bytes>,
    /// The response did not reach the client whole (the proxy failed or the
    /// client left); set before the log phase.
    pub response_failed: bool,
    /// The configuration the request is served with (public-api's purge
    /// looks routes up in it). Set by the proxy.
    pub config: Option<Arc<crate::engine::Compiled>>,
    /// The parameters the route's URI captured (`uri_param_<name>`).
    pub uri_params: Vec<(String, String)>,
    /// The route URI that matched (`/users/:id`), for traces.
    pub route_uri: Option<Arc<str>>,
    /// The effective consumer, including the anonymous fallback if any.
    pub consumer: Option<Arc<Consumer>>,
    /// Only a verified identity takes precedence over a later fallback.
    pub consumer_is_anonymous: bool,
    /// The plan a call to an adhered API was admitted under: its flows run
    /// after the route's own plugins.
    pub plan: Option<crate::plans::call::Selection>,
    /// Path and query sent upstream, when a plugin rewrites it.
    pub upstream_uri: Option<String>,
    pub upstream_host: Option<String>,
    pub upstream_method: Option<String>,
    pub set_headers: Vec<(String, String)>,
    pub add_headers: Vec<(String, String)>,
    pub remove_headers: Vec<String>,
    /// Query arguments dropped before proxying (hide_credentials).
    pub remove_query_args: Vec<String>,
    /// Log-only redaction also covers refused credentials. The upstream
    /// header policy of anonymous fallbacks is independent.
    pub redact_authorization: bool,
    /// jwt-auth can hide one cookie without removing the whole header.
    pub redact_cookies: Vec<String>,
    /// Headers set on the response sent downstream, proxied or not.
    pub response_headers: Vec<(String, String)>,
    /// Headers appended to the response (several values allowed).
    pub response_add_headers: Vec<(String, String)>,
    /// Headers set on the response only when it does not have them.
    pub response_default_headers: Vec<(String, String)>,
    /// Request headers the response varies on, merged into its `Vary`.
    pub response_vary: Vec<String>,
    /// Client address set by real-ip, replacing the connection's address for
    /// later plugins and the upstream request.
    pub client_ip: Option<String>,
    /// The connection's address, when the listener took the client's from
    /// a trusted proxy's header (`--real-ip-header`): `realip_remote_addr`.
    pub peer_ip: Option<String>,
    /// Time to wait before answering or proxying (limit-req, limit-conn,
    /// fault-injection, mocking).
    pub delay: Duration,
    /// Released when the request ends (limit-conn's connection counts).
    pub guards: Vec<Box<dyn Any + Send + Sync>>,
    /// Plugins with a response phase, in the order they run there: global
    /// rules first, then the request's chain (merged with the consumer's
    /// once it is known). Set by the pipeline.
    pub responders: Vec<PluginRef>,
    /// Status answered by the upstream, once proxied.
    pub upstream_status: Option<u16>,
    /// The request body, when a plugin of the route needs it.
    pub request_body: Option<RequestBody>,
    /// Body sent upstream instead of the client's (request-validation sends
    /// the JSON it validated).
    pub upstream_body: Option<bytes::Bytes>,
    /// Query string sent upstream in place of the request's, on whatever
    /// path is sent (degraphql's GET arguments): empty sends none.
    pub upstream_args: Option<String>,
    /// Largest request body allowed (client-control); checked as it streams.
    pub client_max_body_size: Option<u64>,
    /// The client id of a stream connection's MQTT CONNECT packet
    /// (`mqtt-proxy`), the variable `mqtt_client_id`.
    pub mqtt_client_id: Option<String>,
    /// Upstream chosen by a plugin (traffic-split) instead of the route's.
    pub upstream: Option<Arc<crate::lb::Balancer>>,
    /// Content encoding of a response whose body a plugin rewrites (the
    /// header is removed; the body filter decodes the body).
    pub response_encoding: Option<String>,
    /// A masking filter requires the complete response, never a prefix.
    pub response_mask_limit: Option<usize>,
    /// Why the response body was discarded, if it was: later filters
    /// neither recover nor replace it.
    pub response_body_discarded: Option<crate::plugins::transform::response_body::Discard>,
    /// Compression level asked by the gzip plugin for the response; the
    /// proxy compresses when nginx's gzip filter would.
    pub gzip: Option<u32>,
    /// URL the request is copied to (proxy-mirror); the proxy sends the copy.
    pub mirror: Option<String>,
    /// The request as served, set by the proxy before the log phase.
    pub served: Option<Box<observability::Served>>,
    /// Request and response body bytes the loggers want a copy of (0:
    /// none), and the copies kept by the proxy as the bodies stream.
    pub capture_request_body: usize,
    pub captured_request_body: Vec<u8>,
    pub capture_response_body: usize,
    pub captured_response_body: Vec<u8>,
    /// Content encoding of the kept response body (before the gateway's
    /// own compression).
    pub captured_response_encoding: Option<String>,
    /// Plugin metadata by plugin name (set by the pipeline).
    pub plugin_metadata: Arc<HashMap<String, Value>>,
    /// The matched route's labels (set by the pipeline).
    pub route_meta: Option<Arc<crate::engine::RouteMeta>>,
    /// The listening address the request came in on (nginx's `server_addr`
    /// and `server_port`), and the client's port (`remote_port`).
    pub server_addr: Option<std::net::SocketAddr>,
    pub remote_port: Option<u16>,
    /// Phase and plugin times, when fuseone-timing runs for the request.
    pub timing: Option<Box<observability::fuseone_timing::Timing>>,
    /// The request's span, once opentelemetry started it.
    pub span: Option<Box<observability::opentelemetry::ActiveSpan>>,
    /// `_meta.filter` decisions made for this request, by plugin instance.
    pub meta_filter: Vec<(usize, bool)>,
    /// Variables plugins set for the plugins after them (http-callout's
    /// `variables`), read as `$ctx_<name>`.
    pub vars: Vec<(String, String)>,
    /// The TLS connection's server name and client certificate.
    pub tls: Option<crate::tls::ClientTls>,
    /// What this request's http-callout calls did, for its log record.
    pub callouts: Vec<integration::http_callout::CalloutEvent>,
    /// The body an http-callout of the response phase answers with in
    /// place of the upstream's, once it refused the response.
    pub callout_reply: Option<String>,
    /// What script plugins' body phases need, by script.
    pub script: Vec<(u64, Box<transform::script::Pending>)>,
    /// Scripts that answered in the request phase: their response phases
    /// do not run on their own answer.
    pub script_answered: Vec<u64>,
}

impl fmt::Debug for PluginCtx {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PluginCtx")
            .field("consumer", &self.consumer)
            .field("upstream_uri", &self.upstream_uri)
            .field("client_ip", &self.client_ip)
            .field("delay", &self.delay)
            .finish_non_exhaustive()
    }
}

impl PluginCtx {
    /// A successful authentication supersedes a prior fallback even when
    /// the selected consumer happens to be the same.
    pub(crate) fn identify_consumer(&mut self, consumer: Arc<Consumer>) {
        self.consumer = Some(consumer);
        self.consumer_is_anonymous = false;
    }

    pub fn consumer_name(&self) -> Option<&str> {
        self.consumer.as_deref().map(|c| c.username.as_str())
    }

    /// The body as APISIX's `core.request.get_body(max)` returns it: `None`
    /// when empty or not read, an error when larger than `max`.
    pub fn body(&self, max: usize) -> Result<Option<&[u8]>, String> {
        let Some(b) = &self.request_body else {
            return Ok(None);
        };
        let too_large = |size: u64| {
            format!("request size {size} is greater than the maximum size {max} allowed")
        };
        if let Some(declared) = b.declared.filter(|d| *d > max as u64) {
            return Err(too_large(declared));
        }
        if !b.complete || b.data.len() > max {
            return Err(too_large(b.data.len() as u64));
        }
        Ok((!b.data.is_empty()).then_some(&b.data[..]))
    }

    /// Sets a request header sent upstream to `values` (removes it when
    /// empty), replacing what earlier plugins set or added, as
    /// core.request.set_header does.
    pub fn set_request_header(&mut self, name: &str, values: &[String]) {
        self.set_headers
            .retain(|(k, _)| !k.eq_ignore_ascii_case(name));
        self.add_headers
            .retain(|(k, _)| !k.eq_ignore_ascii_case(name));
        match values.split_first() {
            None => self.remove_headers.push(name.to_string()),
            Some((first, rest)) => {
                self.set_headers.push((name.to_string(), first.clone()));
                for v in rest {
                    self.add_headers.push((name.to_string(), v.clone()));
                }
            }
        }
    }

    /// The client address: real-ip's when set, else the connection's.
    pub fn client_ip<'a>(&'a self, req: &'a RequestInfo) -> &'a str {
        self.client_ip.as_deref().unwrap_or(req.client_ip)
    }

    /// The request's GraphQL operation, read on first use. The gateway
    /// reads the body before anything asks, when the operation is in it.
    pub fn graphql(&self, req: &RequestInfo) -> Option<&crate::graphql::Operation> {
        self.graphql
            .get_or_init(|| crate::graphql::from_request(req, self.request_body.as_ref()))
            .as_ref()
    }

    /// Where the client is, from the GeoIP database: looked up once per
    /// request (again if real-ip changed the address since).
    pub fn geo(&self, req: &RequestInfo) -> Option<Arc<crate::geoip::Geo>> {
        let ip = self.client_ip(req);
        match self.geo.get() {
            Some((seen, geo)) if seen == ip => geo.clone(),
            Some(_) => crate::geoip::lookup(ip).map(Arc::new),
            None => {
                let geo = crate::geoip::lookup(ip).map(Arc::new);
                let _ = self.geo.set((ip.to_string(), geo.clone()));
                geo
            }
        }
    }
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
            body: format!("{}\n", serde_json::json!({ "message": message })),
        }
    }

    /// Configured headers replace defaults regardless of case. Keep the
    /// last Content-Type and preserve repeatable fields such as Set-Cookie.
    pub fn set_headers(&mut self, headers: impl IntoIterator<Item = (String, String)>) {
        let given: Vec<(String, String)> = headers.into_iter().collect();
        self.headers
            .retain(|(k, _)| !given.iter().any(|(g, _)| g.eq_ignore_ascii_case(k)));
        let last_type = given
            .iter()
            .rposition(|(k, _)| k.eq_ignore_ascii_case("content-type"));
        for (i, (name, value)) in given.into_iter().enumerate() {
            if Some(i) == last_type || !name.eq_ignore_ascii_case("content-type") {
                self.headers.push((name, value));
            }
        }
    }

    /// JSON body `{"error_msg": ...}`, as APISIX answers its own errors.
    pub fn error(status: u16, message: &str) -> Self {
        Reply {
            status,
            headers: vec![("content-type".into(), "application/json".into())],
            body: format!("{}\n", serde_json::json!({ "error_msg": message })),
        }
    }

    /// The page answered when a plugin rejects with a status only, shaped
    /// like nginx's default error page (APISIX answers that page).
    pub fn status_page(status: u16) -> Self {
        if status == 204 {
            // nginx sends a 204 bare: no page, no Content-Type
            return Reply {
                status,
                headers: Vec::new(),
                body: String::new(),
            };
        }
        // nginx's titles, where they differ from the standard reasons
        let nginx = match status {
            401 => Some("Authorization Required"),
            405 => Some("Not Allowed"),
            408 => Some("Request Time-out"),
            413 => Some("Request Entity Too Large"),
            414 => Some("Request-URI Too Large"),
            416 => Some("Requested Range Not Satisfiable"),
            503 => Some("Service Temporarily Unavailable"),
            504 => Some("Gateway Time-out"),
            _ => None,
        };
        let reason = nginx
            .or_else(|| {
                http::StatusCode::from_u16(status)
                    .ok()
                    .and_then(|s| s.canonical_reason())
            })
            .unwrap_or("");
        let line = format!("{status} {reason}");
        Reply {
            status,
            headers: vec![("content-type".into(), "text/html; charset=utf-8".into())],
            body: format!(
                "<html>\r\n<head><title>{line}</title></head>\r\n<body>\r\n\
                 <center><h1>{line}</h1></center>\r\n<hr><center>fuseone-gw</center>\r\n\
                 </body>\r\n</html>\r\n"
            ),
        }
    }

    pub fn with_header(mut self, name: &str, value: impl Into<String>) -> Self {
        self.headers.push((name.to_string(), value.into()));
        self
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
    pub by_name: HashMap<String, Arc<Consumer>>,
    /// key-auth key
    pub by_api_key: HashMap<String, Arc<Consumer>>,
    /// basic-auth username -> consumer and password
    pub by_basic_user: HashMap<String, (Arc<Consumer>, String)>,
    /// jwt-auth key -> consumer and verification settings
    pub by_jwt_key: HashMap<String, (Arc<Consumer>, Arc<jwt_auth::Credential>)>,
    /// hmac-auth key_id -> consumer and secret key
    pub by_hmac_key: HashMap<String, (Arc<Consumer>, String)>,
    /// ldap-auth user_dn -> consumer
    pub by_ldap_dn: HashMap<String, Arc<Consumer>>,
    /// oidc-jwt client_id -> consumer
    pub by_oidc_client: HashMap<String, Arc<Consumer>>,
}

impl Consumers {
    /// Test and setup helper: a consumer without plugins.
    pub fn add(&mut self, username: &str) -> Arc<Consumer> {
        let c = Arc::new(Consumer::new(username));
        self.by_name.insert(username.to_string(), c.clone());
        c
    }
}

/// A built plugin, shared by the configuration and the requests using it.
pub type PluginRef = Arc<dyn Plugin>;

/// The future of [`Plugin::access_io`].
pub type IoFuture<'a> = std::pin::Pin<Box<dyn std::future::Future<Output = Outcome> + Send + 'a>>;

/// What [`Plugin::header_filter_io`] returns: the body bytes it wants.
pub type ResponseFuture<'a> =
    std::pin::Pin<Box<dyn std::future::Future<Output = Option<usize>> + Send + 'a>>;

/// Answers in place of the upstream once every plugin's access phase has run
/// (APISIX's `before_proxy`, which ai-proxy uses to call the model itself).
/// A plugin sets it in [`PluginCtx::origin`] during its access phase.
pub trait Origin: Send + Sync {
    fn respond<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<Streamed, Reply>> + Send + 'a>>;
}

/// The future of [`BodySource::next`].
pub type PartFuture<'a> = std::pin::Pin<
    Box<dyn std::future::Future<Output = Option<Result<bytes::Bytes, String>>> + Send + 'a>,
>;

/// A response sent as it is produced (an [`Origin`]'s).
pub struct Streamed {
    pub status: u16,
    pub headers: Vec<(String, String)>,
    pub body: Box<dyn BodySource>,
}

/// The parts of a [`Streamed`] body, in order.
pub trait BodySource: Send {
    /// The next part; `None` at the end. `ctx` is there for what the source
    /// learns while it reads (token counts, for instance).
    fn next<'a>(&'a mut self, ctx: &'a mut PluginCtx) -> PartFuture<'a>;
}

pub trait Plugin: Send + Sync {
    fn name(&self) -> &'static str;
    fn priority(&self) -> i32;
    fn phase(&self) -> Phase {
        Phase::Access
    }
    /// Auth plugins identify the consumer. They are never re-run from a
    /// consumer's own plugin list.
    fn is_auth(&self) -> bool {
        false
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, consumers: &Consumers) -> Outcome;
    /// Whether the APISIX plugin has a request phase (rewrite or access).
    /// A plugin with response phases only (response-rewrite...) has a no-op
    /// [`Self::access`], and its `_meta.filter` is first evaluated in its
    /// first response phase.
    fn request_phase(&self) -> bool {
        true
    }

    /// Plugins that wait on the network (forward-auth) run through
    /// [`Self::access_io`], awaited by the pipeline, instead of `access`.
    fn is_io(&self) -> bool {
        false
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move { self.access(req, ctx, consumers) })
    }

    /// How many request body bytes the plugin reads, if it reads the body.
    /// The body is then read before any plugin runs.
    fn request_body_limit(&self) -> Option<usize> {
        None
    }

    /// Whether the plugin has a response phase ([`Self::header_filter`],
    /// [`Self::body_filter`] or [`Self::log`]).
    fn on_response(&self) -> bool {
        false
    }
    /// APISIX's header_filter: runs on every response of a request whose
    /// chain holds the plugin, proxied or answered by a plugin. Returns how
    /// many body bytes [`Self::body_filter`] wants, if it wants the body.
    fn header_filter(
        &self,
        _req: &RequestInfo,
        _resp: &mut ResponseHeader,
        _ctx: &mut PluginCtx,
    ) -> Option<usize> {
        None
    }
    /// Plugins that wait on the network in the response header phase
    /// (http-callout's `response` phase) run through
    /// [`Self::header_filter_io`], awaited by the proxy, instead of
    /// `header_filter`.
    fn is_response_io(&self) -> bool {
        false
    }
    fn header_filter_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        resp: &'a mut ResponseHeader,
        ctx: &'a mut PluginCtx,
    ) -> ResponseFuture<'a> {
        Box::pin(async move { self.header_filter(req, resp, ctx) })
    }
    /// APISIX's body_filter, called once with the whole body (truncated to
    /// the size asked by [`Self::header_filter`]).
    fn body_filter(&self, _body: &mut Vec<u8>, _ctx: &mut PluginCtx) {}
    /// APISIX's log phase: after the response is sent.
    fn log(&self, _req: &RequestInfo, _ctx: &mut PluginCtx) {}

    /// State other plugins of the route read (ai-proxy-multi reads
    /// ai-rate-limiting's budgets).
    fn state(&self) -> Option<Arc<dyn Any + Send + Sync>> {
        None
    }
}

/// Auth plugins whose consumer configuration holds credentials rather than
/// a plugin to run.
pub const AUTH_PLUGINS: &[&str] = &[
    "key-auth",
    "basic-auth",
    "jwt-auth",
    "hmac-auth",
    "ldap-auth",
    "oidc-jwt",
    "wolf-rbac",
    "multi-auth",
    "jwe-decrypt",
];

/// Adds a consumer's credential for `plugin` to the indexes.
pub fn index_credential(
    plugin: &str,
    conf: &Value,
    consumer: &Arc<Consumer>,
    index: &mut Consumers,
) -> Result<(), String> {
    match plugin {
        "key-auth" => key_auth::index(conf, consumer, index),
        "basic-auth" => basic_auth::index(conf, consumer, index),
        "jwt-auth" => jwt_auth::index(conf, consumer, index),
        "hmac-auth" => hmac_auth::index(conf, consumer, index),
        "ldap-auth" => ldap_auth::index(conf, consumer, index),
        "oidc-jwt" => oidc_jwt::index(conf, consumer, index),
        // Credentials of auth plugins this gateway does not run yet: routes
        // that use those plugins already fail closed.
        _ => Ok(()),
    }
}

/// Parses a plugin configuration; errors name the plugin.
pub(crate) fn parse<T: serde::de::DeserializeOwned>(
    plugin: &str,
    conf: &Value,
) -> Result<T, BuildError> {
    // `_meta` is the engine's (disable, filter, priority...), never the
    // plugin's: configurations that refuse unknown fields would refuse it
    let mut conf = conf.clone();
    if let Some(o) = conf.as_object_mut() {
        o.remove("_meta");
    }
    serde_json::from_value(conf).map_err(|e| BuildError::Invalid(format!("{plugin}: {e}")))
}

pub(crate) fn invalid(plugin: &str, why: impl fmt::Display) -> BuildError {
    BuildError::Invalid(format!("{plugin}: {why}"))
}

/// Compiles PCRE-style patterns as APISIX plugins write them. Patterns the
/// Rust engine cannot compile (look-around, backreferences) are rejected, so
/// the route fails closed instead of matching differently.
pub(crate) fn regex(plugin: &str, pattern: &str) -> Result<regex::Regex, BuildError> {
    regex::Regex::new(pattern).map_err(|e| invalid(plugin, format!("invalid regex {pattern}: {e}")))
}

/// `ngx.re.sub`: replaces the first match of `re` in `subject` with
/// `template`, where `$N` and `${N}` are capture groups and `$$` a dollar.
/// `None` when nothing matches.
pub(crate) fn ngx_sub(re: &regex::Regex, subject: &str, template: &str) -> Option<String> {
    let caps = re.captures(subject)?;
    let whole = caps.get(0)?;
    let mut out = String::with_capacity(subject.len() + template.len());
    out.push_str(&subject[..whole.start()]);
    let group = |n: &str, out: &mut String| {
        if let Some(m) = n.parse().ok().and_then(|i: usize| caps.get(i)) {
            out.push_str(m.as_str());
        }
    };
    let mut rest = template;
    while let Some(i) = rest.find('$') {
        out.push_str(&rest[..i]);
        let after = &rest[i + 1..];
        let digits = after.len() - after.trim_start_matches(|c: char| c.is_ascii_digit()).len();
        if let Some(stripped) = after.strip_prefix('$') {
            out.push('$');
            rest = stripped;
        } else if digits > 0 {
            group(&after[..digits], &mut out);
            rest = &after[digits..];
        } else if let Some((n, tail)) = after
            .strip_prefix('{')
            .and_then(|b| b.split_once('}'))
            .filter(|(n, _)| !n.is_empty() && n.bytes().all(|c| c.is_ascii_digit()))
        {
            group(n, &mut out);
            rest = tail;
        } else {
            out.push('$');
            rest = after;
        }
    }
    out.push_str(rest);
    out.push_str(&subject[whole.end()..]);
    Some(out)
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
pub const OBSERVABILITY_ONLY: &[&str] = &["prometheus", "zipkin"];

/// Upstreams by id, for plugins that send requests to other upstreams.
pub type Upstreams<'a> = HashMap<&'a str, &'a crate::config::Upstream>;

/// Key of a plugin's state in [`state`]: who configured it, and how.
pub fn state_key(owner: &str, name: &str, conf: &Value) -> String {
    format!("{owner}|{name}|{conf}")
}

/// Builds a plugin from its name and configuration. `owner` names the object
/// that configures it (`route:1`, `service:s`, `consumer:jack`...): plugins
/// with state share it per owner and configuration, across revisions.
/// Returns `Ok(None)` for observability-only plugins, which this gateway
/// replaces with its own metrics.
pub fn build(
    name: &str,
    conf: &Value,
    owner: &str,
    upstreams: &Upstreams,
) -> Result<Option<Box<dyn Plugin>>, BuildError> {
    let key = state_key(owner, name, conf);
    match name {
        "key-auth" => Ok(Some(Box::new(key_auth::KeyAuth::from_conf(conf)?))),
        "basic-auth" => Ok(Some(Box::new(basic_auth::BasicAuth::from_conf(conf)?))),
        "jwt-auth" => Ok(Some(Box::new(jwt_auth::JwtAuth::from_conf(conf)?))),
        "consumer-restriction" => Ok(Some(Box::new(
            consumer_restriction::ConsumerRestriction::from_conf(conf)?,
        ))),
        "limit-count" => Ok(Some(Box::new(
            limit_count::LimitCount::from_conf(conf)?.shared(&key),
        ))),
        "proxy-rewrite" => Ok(Some(Box::new(proxy_rewrite::ProxyRewrite::from_conf(
            conf,
        )?))),
        "cors" => Ok(Some(Box::new(cors::Cors::from_conf(conf)?))),
        "limit-req" => Ok(Some(Box::new(
            limit_req::LimitReq::from_conf(conf)?.shared(&key),
        ))),
        "limit-conn" => Ok(Some(Box::new(
            limit_conn::LimitConn::from_conf(conf)?.shared(&key),
        ))),
        "mocking" => Ok(Some(Box::new(mocking::Mocking::from_conf(conf)?))),
        "redirect" => Ok(Some(Box::new(redirect::Redirect::from_conf(conf)?))),
        "fault-injection" => Ok(Some(Box::new(fault_injection::FaultInjection::from_conf(
            conf,
        )?))),
        "real-ip" => Ok(Some(Box::new(real_ip::RealIp::from_conf(conf)?))),
        "request-id" => Ok(Some(Box::new(request_id::RequestId::from_conf(conf)?))),
        "geoip-restriction" => Ok(Some(Box::new(
            security::geoip_restriction::GeoipRestriction::from_conf(conf)?,
        ))),
        "client-ip-allowlist" => Ok(Some(Box::new(
            security::client_ip_allowlist::ClientIpAllowlist::from_conf(conf)?,
        ))),
        "ip-restriction" => Ok(Some(Box::new(restrictions::IpRestriction::from_conf(
            conf,
        )?))),
        "ua-restriction" => Ok(Some(Box::new(restrictions::UaRestriction::from_conf(
            conf,
        )?))),
        "referer-restriction" => Ok(Some(Box::new(restrictions::RefererRestriction::from_conf(
            conf,
        )?))),
        "api-breaker" => Ok(Some(Box::new(api_breaker::ApiBreaker::from_conf(conf)?))),
        "csrf" => Ok(Some(Box::new(csrf::Csrf::from_conf(conf)?))),
        "traffic-split" => Ok(Some(Box::new(traffic_split::TrafficSplit::from_conf(
            conf, upstreams,
        )?))),
        "client-cert" => Ok(Some(Box::new(
            auth::client_cert::ClientCert::from_conf(conf).map_err(BuildError::Invalid)?,
        ))),
        "client-control" => Ok(Some(Box::new(client_control::ClientControl::from_conf(
            conf,
        )?))),
        "request-validation" => Ok(Some(Box::new(
            request_validation::RequestValidation::from_conf(conf)?,
        ))),
        "hmac-auth" => Ok(Some(Box::new(hmac_auth::HmacAuth::from_conf(conf)?))),
        "grpc-web" => Ok(Some(Box::new(transform::grpc_web::GrpcWeb::from_conf(
            conf,
        )?))),
        "grpc-transcode" => Ok(Some(Box::new(
            transform::grpc_transcode::GrpcTranscode::from_conf(conf)?,
        ))),
        "response-rewrite" => Ok(Some(Box::new(
            response_rewrite::ResponseRewrite::from_conf(conf)?,
        ))),
        "forward-auth" => Ok(Some(Box::new(forward_auth::ForwardAuth::from_conf(conf)?))),
        "opa" => Ok(Some(Box::new(opa::Opa::from_conf(conf)?))),
        "ldap-auth" => Ok(Some(Box::new(ldap_auth::LdapAuth::from_conf(conf)?))),
        "oidc-jwt" => Ok(Some(Box::new(oidc_jwt::OidcJwt::from_conf(conf)?))),
        "hmac-signature" => Ok(Some(Box::new(
            auth::hmac_signature::HmacSignature::from_conf(conf).map_err(BuildError::Invalid)?,
        ))),
        "authz-keycloak" => Ok(Some(Box::new(authz_keycloak::AuthzKeycloak::from_conf(
            conf,
        )?))),
        "openid-connect" => Ok(Some(Box::new(openid_connect::OpenidConnect::from_conf(
            conf,
        )?))),
        "proxy-mirror" => Ok(Some(Box::new(proxy_mirror::ProxyMirror::from_conf(conf)?))),
        "tcp-logger" => Ok(Some(Box::new(
            observability::tcp_logger::TcpLogger::from_conf(conf)?,
        ))),
        "udp-logger" => Ok(Some(Box::new(
            observability::udp_logger::UdpLogger::from_conf(conf)?,
        ))),
        "syslog" => Ok(Some(Box::new(observability::syslog::Syslog::from_conf(
            conf, &key,
        )?))),
        "file-logger" => Ok(Some(Box::new(
            observability::file_logger::FileLogger::from_conf(conf)?,
        ))),
        "elasticsearch-logger" => Ok(Some(Box::new(
            observability::elasticsearch_logger::ElasticsearchLogger::from_conf(conf)?,
        ))),
        "clickhouse-logger" => Ok(Some(Box::new(
            observability::clickhouse_logger::ClickhouseLogger::from_conf(conf)?,
        ))),
        "http-logger" => Ok(Some(Box::new(
            observability::http_logger::HttpLogger::from_conf(conf)?,
        ))),
        "kafka-logger" => Ok(Some(Box::new(
            observability::kafka_logger::KafkaLogger::from_conf(conf)?,
        ))),
        "rocketmq-logger" => Ok(Some(Box::new(
            observability::rocketmq_logger::RocketmqLogger::from_conf(conf)?,
        ))),
        "sls-logger" => Ok(Some(Box::new(
            observability::sls_logger::SlsLogger::from_conf(conf)?,
        ))),
        "skywalking-logger" => Ok(Some(Box::new(
            observability::skywalking_logger::SkywalkingLogger::from_conf(conf)?,
        ))),
        "gzip" => Ok(Some(Box::new(gzip::Gzip::from_conf(conf)?))),
        "fuseone-timing" => Ok(Some(Box::new(
            observability::fuseone_timing::FuseOneTiming::from_conf(conf)?,
        ))),
        "opentelemetry" => Ok(Some(Box::new(
            observability::opentelemetry::OpenTelemetry::from_conf(conf)?,
        ))),
        "api-composition" => Ok(Some(Box::new(
            integration::api_composition::ApiComposition::from_conf(conf)?,
        ))),
        "http-callout" => Ok(Some(Box::new(
            integration::http_callout::HttpCallout::from_conf(conf)?,
        ))),
        "script" => Ok(Some(Box::new(transform::script::Script::from_conf(conf)?))),
        "data-masking" => Ok(Some(Box::new(
            transform::data_masking::DataMasking::from_conf(conf)?,
        ))),
        "threat-protection" => Ok(Some(Box::new(
            threat_protection::ThreatProtection::from_conf(conf)?,
        ))),
        "degraphql" => Ok(Some(Box::new(transform::degraphql::Degraphql::from_conf(
            conf,
        )?))),
        "rest-to-soap" => Ok(Some(Box::new(
            transform::rest_to_soap::RestToSoap::from_conf(conf)?,
        ))),
        "xml-json" => Ok(Some(Box::new(transform::xml_json::XmlJson::from_conf(
            conf,
        )?))),
        "graphql-allowlist" => Ok(Some(Box::new(graphql::allowlist::Allowlist::from_conf(
            conf,
        )?))),
        "graphql-depth-limit" => Ok(Some(Box::new(graphql::depth_limit::DepthLimit::from_conf(
            conf,
        )?))),
        "graphql-complexity" => Ok(Some(Box::new(graphql::complexity::Complexity::from_conf(
            conf,
        )?))),
        "graphql-introspection-guard" => Ok(Some(Box::new(
            graphql::introspection_guard::IntrospectionGuard::from_conf(conf)?,
        ))),
        "uri-blocker" => Ok(Some(Box::new(restrictions::UriBlocker::from_conf(conf)?))),
        "ai-proxy" => Ok(Some(Box::new(ai::proxy::AiProxy::from_conf(conf)?))),
        "ai-proxy-multi" => Ok(Some(Box::new(ai::proxy::AiProxyMulti::from_conf(
            conf, owner,
        )?))),
        "ai-rate-limiting" => Ok(Some(Box::new(
            ai::rate_limiting::AiRateLimiting::from_conf(conf, &key)?,
        ))),
        "ai-prompt-guard" => Ok(Some(Box::new(ai::prompt::PromptGuard::from_conf(conf)?))),
        "ai-request-rewrite" => Ok(Some(Box::new(ai::rewrite::RequestRewrite::from_conf(
            conf,
        )?))),
        "ai-lakera-guard" => Ok(Some(Box::new(ai::lakera::LakeraGuard::from_conf(conf)?))),
        "ai-rag" => Ok(Some(Box::new(ai::rag::AiRag::from_conf(conf)?))),
        "ai-cache" => Ok(Some(Box::new(ai::cache::AiCache::from_conf(conf)?))),
        "proxy-cache" => Ok(Some(Box::new(cache::proxy_cache::ProxyCache::from_conf(
            conf,
        )?))),
        "graphql-proxy-cache" => Ok(Some(Box::new(
            cache::graphql_proxy_cache::GraphqlProxyCache::from_conf(conf, &key)?,
        ))),
        "public-api" => Ok(Some(Box::new(
            integration::public_api::PublicApi::from_conf(conf)?,
        ))),
        "ai-aws-content-moderation" => Ok(Some(Box::new(
            ai::moderation::AwsModeration::from_conf(conf)?,
        ))),
        "ai-aliyun-content-moderation" => Ok(Some(Box::new(
            ai::moderation::AliyunModeration::from_conf(conf)?,
        ))),
        "ai-prompt-decorator" => Ok(Some(Box::new(ai::prompt::PromptDecorator::from_conf(
            conf,
        )?))),
        "ai-prompt-template" => Ok(Some(Box::new(ai::prompt::PromptTemplate::from_conf(conf)?))),
        n if OBSERVABILITY_ONLY.contains(&n) => Ok(None),
        #[cfg(test)]
        "test-recorder" => Ok(Some(Box::new(testutil::Recorder::from_conf(
            "test-recorder",
            conf,
        )))),
        #[cfg(test)]
        "test-recorder-b" => Ok(Some(Box::new(testutil::Recorder::from_conf(
            "test-recorder-b",
            conf,
        )))),
        #[cfg(test)]
        "test-recorder-c" => Ok(Some(Box::new(testutil::Recorder::from_conf(
            "test-recorder-c",
            conf,
        )))),
        other => Err(BuildError::Unsupported(other.to_string())),
    }
}

/// Runs script plugins the way the proxy does, for its benchmark.
#[doc(hidden)]
pub mod testutil_bench {
    use super::*;

    fn info(headers: &HeaderMap) -> RequestInfo<'_> {
        RequestInfo {
            method: "GET",
            path: "/orders",
            query: Some("id=7"),
            host: "api.example.com",
            headers,
            client_ip: "10.0.0.1",
            https: false,
            http10: false,
            route_id: "bench",
            service_id: None,
        }
    }

    /// A call of a script's request function, on a request with
    /// `x-tenant: acme`.
    pub fn request_once(source: &str) -> impl FnMut() {
        let p = transform::script::Script::from_conf(&serde_json::json!({"source": source}))
            .expect("a valid script");
        let mut headers = HeaderMap::new();
        headers.insert("x-tenant", "acme".parse().unwrap());
        move || {
            let mut ctx = PluginCtx::default();
            std::hint::black_box(p.access(&info(&headers), &mut ctx, &Consumers::default()));
        }
    }

    /// A call of a script's body function on `body`.
    pub fn body_once(source: &str, body: &str) -> impl FnMut() {
        let p = transform::script::Script::from_conf(&serde_json::json!({"source": source}))
            .expect("a valid script");
        let headers = HeaderMap::new();
        let body = body.as_bytes().to_vec();
        move || {
            let mut ctx = PluginCtx::default();
            let mut resp = ResponseHeader::build(200, None).unwrap();
            p.header_filter(&info(&headers), &mut resp, &mut ctx);
            let mut b = body.clone();
            p.body_filter(&mut b, &mut ctx);
            std::hint::black_box(b);
        }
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
        pub https: bool,
        pub http10: bool,
        pub route_id: String,
        pub service_id: Option<String>,
    }

    /// Test plugin: appends its tag to the `x-order` upstream header, and
    /// answers 418 when `reject` is set.
    pub struct Recorder {
        name: &'static str,
        tag: String,
        priority: i32,
        phase: Phase,
        reject: bool,
        /// Runs in the response phases.
        response: bool,
        /// Body bytes wanted by the body filter.
        body: Option<usize>,
        /// Request body bytes read.
        request_body: Option<usize>,
        /// Runs through access_io, yielding to the runtime first.
        io: bool,
        /// Has no request phase (its access only records, as a no-op would).
        response_only: bool,
    }

    impl Recorder {
        pub fn from_conf(name: &'static str, conf: &Value) -> Self {
            Recorder {
                name,
                tag: conf["tag"].as_str().unwrap_or("?").to_string(),
                priority: conf["priority"].as_i64().unwrap_or(0) as i32,
                phase: if conf["phase"] == "rewrite" {
                    Phase::Rewrite
                } else {
                    Phase::Access
                },
                reject: conf["reject"].as_bool().unwrap_or(false),
                response: conf["response"].as_bool().unwrap_or(false),
                body: conf["body"].as_u64().map(|n| n as usize),
                request_body: conf["request_body"].as_u64().map(|n| n as usize),
                io: conf["io"].as_bool().unwrap_or(false),
                response_only: conf["response_only"].as_bool().unwrap_or(false),
            }
        }
    }

    impl Plugin for Recorder {
        fn name(&self) -> &'static str {
            self.name
        }
        fn priority(&self) -> i32 {
            self.priority
        }
        fn phase(&self) -> Phase {
            self.phase
        }
        fn access(&self, _: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
            ctx.add_headers.push(("x-order".into(), self.tag.clone()));
            if self.reject {
                return Outcome::Reply(Reply::message(418, &self.tag));
            }
            Outcome::Continue
        }
        fn is_io(&self) -> bool {
            self.io
        }
        fn request_phase(&self) -> bool {
            !self.response_only
        }
        fn access_io<'a>(
            &'a self,
            req: &'a RequestInfo<'a>,
            ctx: &'a mut PluginCtx,
            consumers: &'a Consumers,
        ) -> IoFuture<'a> {
            Box::pin(async move {
                tokio::task::yield_now().await;
                ctx.add_headers.push(("x-io".into(), self.tag.clone()));
                self.access(req, ctx, consumers)
            })
        }
        fn on_response(&self) -> bool {
            self.response
        }
        fn request_body_limit(&self) -> Option<usize> {
            self.request_body
        }
        fn header_filter(
            &self,
            _: &RequestInfo,
            resp: &mut ResponseHeader,
            _: &mut PluginCtx,
        ) -> Option<usize> {
            resp.append_header("x-resp", self.tag.as_str()).unwrap();
            self.body
        }
        fn body_filter(&self, body: &mut Vec<u8>, _: &mut PluginCtx) {
            body.extend_from_slice(format!("[{}]", self.tag).as_bytes());
        }
        fn log(&self, _: &RequestInfo, ctx: &mut PluginCtx) {
            ctx.add_headers.push(("x-log".into(), self.tag.clone()));
        }
    }

    /// A raw HTTP/1.1 response that closes the connection.
    pub fn http_response(status: u16, headers: &[(&str, &str)], body: &str) -> String {
        let mut out = format!("HTTP/1.1 {status} X\r\nconnection: close\r\n");
        for (k, v) in headers {
            out.push_str(&format!("{k}: {v}\r\n"));
        }
        out.push_str(&format!("content-length: {}\r\n\r\n{body}", body.len()));
        out
    }

    /// Requests seen by an [`http_server`], raw (head and body).
    pub type Seen = std::sync::Arc<std::sync::Mutex<Vec<String>>>;

    /// An HTTP server on 127.0.0.1, one request per connection: `answer`
    /// turns the raw request into the raw response. Returns its address.
    pub fn http_server(answer: impl Fn(&str) -> String + Send + 'static) -> (String, Seen) {
        use std::io::{Read, Write};
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let seen = Seen::default();
        let kept = seen.clone();
        std::thread::spawn(move || {
            for conn in listener.incoming() {
                let Ok(mut conn) = conn else { continue };
                let mut buf = Vec::new();
                let mut chunk = [0u8; 4096];
                loop {
                    let n = conn.read(&mut chunk).unwrap_or(0);
                    if n == 0 {
                        break;
                    }
                    buf.extend_from_slice(&chunk[..n]);
                    let text = String::from_utf8_lossy(&buf);
                    if let Some(end) = text.find("\r\n\r\n") {
                        let len = text[..end]
                            .lines()
                            .find_map(|l| {
                                let (k, v) = l.split_once(':')?;
                                k.eq_ignore_ascii_case("content-length")
                                    .then(|| v.trim().parse::<usize>().ok())?
                            })
                            .unwrap_or(0);
                        if buf.len() >= end + 4 + len {
                            break;
                        }
                    }
                }
                let req = String::from_utf8_lossy(&buf).into_owned();
                let resp = answer(&req);
                kept.lock().unwrap().push(req);
                let _ = conn.write_all(resp.as_bytes());
            }
        });
        (addr, seen)
    }

    /// Runs a future to completion on a current-thread runtime.
    pub fn block_on<F: std::future::Future>(f: F) -> F::Output {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(f)
    }

    /// Tags recorded by [`Recorder`] plugins, in execution order.
    pub fn order(ctx: &PluginCtx) -> Vec<&str> {
        ctx.add_headers
            .iter()
            .filter(|(k, _)| k == "x-order")
            .map(|(_, v)| v.as_str())
            .collect()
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
                https: false,
                http10: false,
                route_id: "r1".into(),
                service_id: None,
            }
        }

        pub fn header(mut self, k: &'static str, v: &str) -> Self {
            self.headers.append(k, v.parse().unwrap());
            self
        }

        pub fn method(mut self, m: &str) -> Self {
            self.method = m.into();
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
                https: self.https,
                http10: self.http10,
                route_id: &self.route_id,
                service_id: self.service_id.as_deref(),
            }
        }
    }
}

#[cfg(test)]
mod reply_tests {
    use super::Reply;

    #[test]
    fn review151_one_media_type_keeps_repeated_cookies() {
        let mut r = Reply::message(503, "no");
        r.set_headers([
            ("Content-Type".into(), "text/plain".into()),
            ("Set-Cookie".into(), "a=1".into()),
            ("CONTENT-TYPE".into(), "application/json".into()),
            ("set-cookie".into(), "b=2".into()),
        ]);
        let values = |name: &str| {
            r.headers
                .iter()
                .filter(|(n, _)| n.eq_ignore_ascii_case(name))
                .map(|(_, v)| v.as_str())
                .collect::<Vec<_>>()
        };
        assert_eq!(values("set-cookie"), ["a=1", "b=2"]);
        assert_eq!(values("content-type"), ["application/json"]);
    }

    #[test]
    fn configured_headers_replace_the_reply_ones_of_their_name() {
        let mut r = Reply::message(503, "no");
        r.set_headers([
            (
                "Content-Type".to_string(),
                "application/problem+json".to_string(),
            ),
            ("set-cookie".to_string(), "a=1".to_string()),
            ("set-cookie".to_string(), "b=2".to_string()),
        ]);
        assert_eq!(
            r.headers,
            [
                ("Content-Type", "application/problem+json"),
                ("set-cookie", "a=1"),
                ("set-cookie", "b=2"),
            ]
            .map(|(k, v)| (k.to_string(), v.to_string()))
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn unknown_plugins_are_reported_as_unsupported() {
        let err = build("wolf-rbac", &json!({}), "route:1", &Upstreams::new())
            .err()
            .unwrap();
        assert_eq!(err, BuildError::Unsupported("wolf-rbac".into()));
    }

    #[test]
    fn observability_plugins_are_skipped() {
        assert!(
            build("prometheus", &json!({}), "route:1", &Upstreams::new())
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn replies_match_apisix_bodies() {
        let r = Reply::message(401, "Missing API key in request");
        assert_eq!(r.body, "{\"message\":\"Missing API key in request\"}\n");
        assert_eq!(
            Reply::error(404, "404 Route Not Found").body,
            "{\"error_msg\":\"404 Route Not Found\"}\n"
        );

        // nginx's own titles where they differ from the standard reasons
        for (code, title) in [
            (503, "503 Service Temporarily Unavailable"),
            (504, "504 Gateway Time-out"),
            (401, "401 Authorization Required"),
            (405, "405 Not Allowed"),
            (413, "413 Request Entity Too Large"),
            (502, "502 Bad Gateway"),
        ] {
            assert!(
                Reply::status_page(code)
                    .body
                    .contains(&format!("<title>{title}</title>")),
                "{code}"
            );
        }

        let page = Reply::status_page(429);
        assert_eq!(page.status, 429);
        assert!(page.body.contains("<title>429 Too Many Requests</title>"));
        assert!(page.body.contains("<h1>429 Too Many Requests</h1>"));
        assert!(!page.body.contains("APISIX") && !page.body.contains("openresty"));
        assert!(page
            .headers
            .contains(&("content-type".into(), "text/html; charset=utf-8".into())));
    }

    #[test]
    fn ngx_style_substitution() {
        let re = regex::Regex::new("^/api/(v[0-9])/(.*)").unwrap();
        let sub = |t: &str| ngx_sub(&re, "/api/v2/users/7", t);
        assert_eq!(sub("/$2/$1").as_deref(), Some("/users/7/v2"));
        // $1a is capture 1 then "a" (the Rust regex crate would read group "1a")
        assert_eq!(sub("/$1a").as_deref(), Some("/v2a"));
        assert_eq!(sub("/${2}x").as_deref(), Some("/users/7x"));
        assert_eq!(sub("$0!").as_deref(), Some("/api/v2/users/7!"));
        assert_eq!(sub("/$$1").as_deref(), Some("/$1"));
        assert_eq!(sub("/$9|$x").as_deref(), Some("/|$x"));
        assert_eq!(ngx_sub(&re, "/other", "/x"), None);
        // only the first match is replaced, the rest of the subject is kept
        let re = regex::Regex::new("o").unwrap();
        assert_eq!(ngx_sub(&re, "foo", "0").as_deref(), Some("f0o"));
    }

    #[test]
    fn request_body_like_core_request_get_body() {
        let with = |data: &'static [u8], complete: bool, declared: Option<u64>| PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::from_static(data),
                complete,
                declared,
            }),
            ..Default::default()
        };
        assert_eq!(PluginCtx::default().body(10), Ok(None), "not read: no body");
        assert_eq!(
            with(b"", true, Some(0)).body(10),
            Ok(None),
            "empty: no body"
        );
        assert_eq!(with(b"abc", true, None).body(10), Ok(Some(&b"abc"[..])));
        let too_large = "request size 11 is greater than the maximum size 10 allowed";
        assert_eq!(
            with(b"", false, Some(11)).body(10),
            Err(too_large.to_string())
        );
        assert_eq!(
            with(b"0123456789x", true, None).body(10),
            Err(too_large.to_string())
        );
        // read until the gateway's own limit: the size is at least what was read
        assert_eq!(
            with(b"0123456789xy", false, None).body(10),
            Err("request size 12 is greater than the maximum size 10 allowed".to_string())
        );
    }

    #[test]
    fn cookie_lookup() {
        let r = testutil::Req::get("/")
            .header("cookie", "a=1; jwt=tok.en")
            .header("cookie", "b=2");
        assert_eq!(r.info().cookie("jwt"), Some("tok.en"));
        assert_eq!(r.info().cookie("b"), Some("2"));
        assert_eq!(r.info().cookie("zz"), None);
    }

    #[test]
    fn query_param_lookup() {
        let r = testutil::Req::get("/x?a=1&apikey=k&b");
        assert_eq!(r.info().query_param("apikey"), Some("k"));
        assert_eq!(r.info().query_param("b"), Some(""));
        assert_eq!(r.info().query_param("zz"), None);
    }
}

/// `_meta` (disable, filter, priority...) is common to every plugin: the
/// configurations that refuse unknown fields accept it too, and still
/// refuse any other unknown field.
#[test]
fn strict_configurations_accept_the_common_meta() {
    crate::geoip::use_sample();
    let build = |name: &str, c: &Value| build(name, c, "route:r", &Default::default());
    for (name, conf) in [
        (
            "client-ip-allowlist",
            serde_json::json!({"rules": [{"client_id": "a", "ips": ["192.0.2.1"]}]}),
        ),
        ("geoip-restriction", serde_json::json!({"allow": ["BR"]})),
        (
            "oidc-jwt",
            serde_json::json!({"issuer": "https://idp.example.com/realms/r"}),
        ),
    ] {
        assert!(build(name, &conf).is_ok(), "{name}: control");
        let mut with_meta = conf.clone();
        with_meta["_meta"] = serde_json::json!({"disable": false, "priority": 10});
        if let Err(e) = build(name, &with_meta) {
            panic!("{name} with _meta: {e:?}");
        }
        let mut unknown = with_meta.clone();
        unknown["no_such_field"] = serde_json::json!(1);
        assert!(build(name, &unknown).is_err(), "{name}: unknown field");
        // the published schema says the same
        let schema = &schema::all()[name];
        if schema["additionalProperties"] == Value::Bool(false) {
            assert!(schema["properties"]["_meta"].is_object(), "{name} schema");
        }
    }
}
