//! The Pingora proxy: maps each request phase onto routing, the plugin chain
//! and the selected upstream.

use crate::config::Node;
use crate::dns::DnsCache;
use crate::engine::Compiled;
use crate::lb::PassHost;
use crate::metrics::metrics;
use crate::pipeline;
use crate::plugins::{PluginCtx, Reply, RequestInfo};
use crate::provider::Store;
use crate::router::normalize_host;
use async_trait::async_trait;
use bytes::Bytes;
use log::warn;
use pingora::http::{RequestHeader, ResponseHeader};
use pingora::prelude::*;
use std::sync::Arc;
use std::time::Instant;

pub const SERVER: &str = "fuseone-gw";

const CONSUMER_HEADERS: [&str; 3] = [
    "x-consumer-username",
    "x-credential-identifier",
    "x-consumer-custom-id",
];

/// `uri` without the query arguments named in `drop`.
fn without_query_args(uri: &str, drop: &[String]) -> String {
    let Some((path, query)) = uri.split_once('?') else {
        return uri.to_string();
    };
    if drop.is_empty() {
        return uri.to_string();
    }
    let kept: Vec<&str> = query
        .split('&')
        .filter(|pair| {
            let name = pair.split_once('=').map_or(*pair, |(k, _)| k);
            !drop.iter().any(|d| d == name)
        })
        .collect();
    if kept.is_empty() {
        path.to_string()
    } else {
        format!("{path}?{}", kept.join("&"))
    }
}

pub struct Gateway {
    pub store: Store,
    pub dns: Arc<DnsCache>,
}

pub struct Ctx {
    cfg: Arc<Compiled>,
    route: Option<usize>,
    plugin: PluginCtx,
    node: Option<Node>,
    host: String,
    client_ip: String,
    /// The downstream connection is TLS.
    https: bool,
    started: Instant,
}

impl Ctx {
    fn route_label(&self) -> &str {
        self.route
            .map(|i| self.cfg.routes[i].id.as_str())
            .unwrap_or("")
    }
}

/// Plugin header changes, in APISIX order: set, then add, then defaults.
fn apply_response_headers(h: &mut ResponseHeader, p: &PluginCtx) -> Result<()> {
    for (k, v) in &p.response_headers {
        h.insert_header(k.clone(), v.as_str())?;
    }
    for (k, v) in &p.response_add_headers {
        h.append_header(k.clone(), v.as_str())?;
    }
    for (k, v) in &p.response_default_headers {
        if h.headers.get(k.as_str()).is_none_or(|v| v.is_empty()) {
            h.insert_header(k.clone(), v.as_str())?;
        }
    }
    Ok(())
}

async fn send_reply(session: &mut Session, reply: Reply, plugin: &PluginCtx) -> Result<()> {
    let mut h = ResponseHeader::build(reply.status, Some(reply.headers.len() + 4))?;
    for (k, v) in &reply.headers {
        h.append_header(k.clone(), v.as_str())?;
    }
    apply_response_headers(&mut h, plugin)?;
    h.insert_header("server", SERVER)?;
    h.insert_header("content-length", reply.body.len().to_string())?;
    let empty = reply.body.is_empty();
    session.write_response_header(Box::new(h), empty).await?;
    if !empty {
        session
            .write_response_body(Some(Bytes::from(reply.body)), true)
            .await?;
    }
    Ok(())
}

#[async_trait]
impl ProxyHttp for Gateway {
    type CTX = Ctx;

    fn new_ctx(&self) -> Ctx {
        Ctx {
            cfg: self.store.load_full(),
            route: None,
            plugin: PluginCtx::default(),
            node: None,
            host: String::new(),
            client_ip: String::new(),
            https: false,
            started: Instant::now(),
        }
    }

    async fn request_filter(&self, session: &mut Session, ctx: &mut Ctx) -> Result<bool> {
        let req = session.req_header();
        let host_header = req
            .headers
            .get("host")
            .and_then(|h| h.to_str().ok())
            .or_else(|| req.uri.host())
            .unwrap_or_default();
        ctx.host = host_header.to_string();
        ctx.client_ip = session
            .client_addr()
            .and_then(|a| a.as_inet())
            .map(|a| a.ip().to_string())
            .unwrap_or_default();
        ctx.https = session.digest().is_some_and(|d| d.ssl_digest.is_some());
        let host = normalize_host(host_header);
        let req = session.req_header();
        let method = req.method.as_str();
        let path = req.uri.path();

        let cfg = ctx.cfg.clone();
        let routing = RequestInfo {
            method,
            path,
            query: req.uri.query(),
            host: &host,
            headers: &req.headers,
            client_ip: &ctx.client_ip,
            https: ctx.https,
            route_id: "",
            service_id: None,
        };
        let found = cfg.router.find_where(&host, path, method, |i| {
            cfg.routes[i].accepts(&routing, &ctx.plugin)
        });
        let Some(index) = found else {
            send_reply(
                session,
                Reply::error(404, "404 Route Not Found"),
                &ctx.plugin,
            )
            .await?;
            return Ok(true);
        };
        ctx.route = Some(index);
        let route = &cfg.routes[index];
        let info = RequestInfo {
            route_id: &route.id,
            service_id: route.service_id.as_deref(),
            ..routing
        };
        let outcome = pipeline::run(&cfg, route, &info, &mut ctx.plugin);
        if let Some(ip) = &ctx.plugin.client_ip {
            ctx.client_ip = ip.clone();
        }
        if !ctx.plugin.delay.is_zero() {
            tokio::time::sleep(ctx.plugin.delay).await;
        }
        if let Err(reply) = outcome {
            send_reply(session, reply, &ctx.plugin).await?;
            return Ok(true);
        }
        Ok(false)
    }

    async fn upstream_peer(&self, _session: &mut Session, ctx: &mut Ctx) -> Result<Box<HttpPeer>> {
        let route = &ctx.cfg.routes[ctx.route.expect("routed")];
        let balancer = route.balancer.as_ref().expect("checked in request_filter");
        let node = balancer.pick().clone();
        // Resolve here, never inside HttpPeer::new: that would block the thread.
        let addr = match self.dns.resolve(&node.host, node.port).await {
            Ok(addr) => addr,
            Err(e) => {
                warn!("route {}: cannot resolve {}: {e}", route.id, node.host);
                return Err(Error::explain(
                    ErrorType::HTTPStatus(503),
                    "upstream name resolution failed",
                ));
            }
        };
        let mut peer = HttpPeer::new(addr, balancer.tls, node.host.clone());
        peer.options.verify_cert = balancer.verify;
        peer.options.verify_hostname = balancer.verify;
        peer.options.connection_timeout = balancer.timeouts.connect;
        peer.options.write_timeout = balancer.timeouts.send;
        peer.options.read_timeout = balancer.timeouts.read;
        ctx.node = Some(node);
        Ok(Box::new(peer))
    }

    async fn upstream_request_filter(
        &self,
        _session: &mut Session,
        up: &mut RequestHeader,
        ctx: &mut Ctx,
    ) -> Result<()> {
        let route = &ctx.cfg.routes[ctx.route.expect("routed")];
        let balancer = route.balancer.as_ref().expect("checked in request_filter");
        let p = &ctx.plugin;

        if let Some(m) = &p.upstream_method {
            if let Ok(method) = m.parse() {
                up.set_method(method);
            }
        }
        if p.upstream_uri.is_some() || !p.remove_query_args.is_empty() {
            let current = up.uri.to_string();
            let uri = p.upstream_uri.as_deref().unwrap_or(&current);
            let uri = without_query_args(uri, &p.remove_query_args);
            match uri.parse() {
                Ok(u) => up.set_uri(u),
                Err(e) => warn!("route {}: invalid rewritten uri {uri}: {e}", route.id),
            }
        }

        let host = match (&p.upstream_host, &balancer.pass_host, &ctx.node) {
            (Some(h), _, _) => Some(h.clone()),
            (None, PassHost::Pass, _) => None,
            (None, PassHost::Node, Some(n)) => Some(match n.port {
                80 | 443 => n.host.clone(),
                port => format!("{}:{port}", n.host),
            }),
            (None, PassHost::Rewrite(h), _) => Some(h.clone()),
            (None, PassHost::Node, None) => None,
        };
        if let Some(h) = host {
            up.insert_header("host", h)?;
        }

        let xff = match up
            .headers
            .get("x-forwarded-for")
            .and_then(|v| v.to_str().ok())
        {
            Some(prev) if !prev.is_empty() => format!("{prev}, {}", ctx.client_ip),
            _ => ctx.client_ip.clone(),
        };
        up.insert_header("x-forwarded-for", xff)?;
        up.insert_header("x-real-ip", ctx.client_ip.as_str())?;
        up.insert_header(
            "x-forwarded-proto",
            if ctx.https { "https" } else { "http" },
        )?;
        if !ctx.host.is_empty() {
            up.insert_header("x-forwarded-host", ctx.host.as_str())?;
        }

        // Never trust a consumer identity sent by the client. (APISIX only
        // clears these on routes with an auth plugin.)
        for h in CONSUMER_HEADERS {
            up.remove_header(h);
        }
        if let Some(c) = &p.consumer {
            up.insert_header(CONSUMER_HEADERS[0], c.username.as_str())?;
            if let Some(id) = &c.custom_id {
                up.insert_header(CONSUMER_HEADERS[2], id.as_str())?;
            }
        }
        for name in &p.remove_headers {
            up.remove_header(name.as_str());
        }
        for (k, v) in &p.set_headers {
            up.insert_header(k.clone(), v.as_str())?;
        }
        for (k, v) in &p.add_headers {
            up.append_header(k.clone(), v.as_str())?;
        }
        Ok(())
    }

    async fn response_filter(
        &self,
        _session: &mut Session,
        resp: &mut ResponseHeader,
        ctx: &mut Ctx,
    ) -> Result<()> {
        resp.insert_header("server", SERVER)?;
        apply_response_headers(resp, &ctx.plugin)
    }

    async fn logging(&self, session: &mut Session, _e: Option<&pingora::Error>, ctx: &mut Ctx) {
        let status = session.response_written().map_or(0, |r| r.status.as_u16());
        let route = ctx.route_label();
        let m = metrics();
        m.requests
            .with_label_values(&[route, &status.to_string()])
            .inc();
        m.latency
            .with_label_values(&[route])
            .observe(ctx.started.elapsed().as_secs_f64());
    }
}

#[cfg(test)]
mod tests {
    use super::without_query_args;

    #[test]
    fn drops_named_query_args() {
        let drop = vec!["apikey".to_string()];
        assert_eq!(without_query_args("/a?apikey=k&x=1", &drop), "/a?x=1");
        assert_eq!(without_query_args("/a?apikey=k", &drop), "/a");
        assert_eq!(without_query_args("/a?apikeyx=1", &drop), "/a?apikeyx=1");
        assert_eq!(without_query_args("/a", &drop), "/a");
    }
}
