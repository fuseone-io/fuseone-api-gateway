//! The Pingora proxy: maps each request phase onto routing, the plugin chain
//! and the selected upstream.

use crate::config::Node;
use crate::dns::DnsCache;
use crate::engine::Compiled;
use crate::lb::PassHost;
use crate::metrics::metrics;
use crate::plugins::{Outcome, PluginCtx, Reply, RequestInfo};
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
    started: Instant,
}

impl Ctx {
    fn route_label(&self) -> &str {
        self.route
            .map(|i| self.cfg.routes[i].id.as_str())
            .unwrap_or("")
    }
}

fn json_error(status: u16, msg: &str) -> Reply {
    Reply {
        status,
        headers: vec![("content-type".into(), "application/json".into())],
        body: serde_json::json!({ "error_msg": msg }).to_string(),
    }
}

async fn send_reply(session: &mut Session, reply: Reply, extra: &[(String, String)]) -> Result<()> {
    let mut h = ResponseHeader::build(reply.status, Some(reply.headers.len() + extra.len() + 2))?;
    for (k, v) in reply.headers.iter().chain(extra) {
        h.insert_header(k.clone(), v.as_str())?;
    }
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
        let host = normalize_host(host_header);
        let req = session.req_header();
        let method = req.method.as_str();
        let path = req.uri.path();

        let Some(index) = ctx.cfg.router.find(&host, path, method) else {
            send_reply(session, json_error(404, "404 Route Not Found"), &[]).await?;
            return Ok(true);
        };
        ctx.route = Some(index);
        let cfg = ctx.cfg.clone();
        let route = &cfg.routes[index];
        if let Some(err) = &route.error {
            warn!("route {} refused: {err}", route.id);
            send_reply(session, json_error(503, "503 Service Unavailable"), &[]).await?;
            return Ok(true);
        }

        let info = RequestInfo {
            method,
            path,
            query: req.uri.query(),
            host: &host,
            headers: &req.headers,
            client_ip: &ctx.client_ip,
        };
        let mut outcome = Outcome::Continue;
        for plugin in &route.plugins {
            outcome = plugin.access(&info, &mut ctx.plugin, &cfg.consumers);
            if outcome != Outcome::Continue {
                break;
            }
        }
        if let Outcome::Reply(reply) = outcome {
            send_reply(session, reply, &[]).await?;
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
        if let Some(uri) = &p.upstream_uri {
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
        up.insert_header("x-forwarded-proto", "http")?;
        if !ctx.host.is_empty() {
            up.insert_header("x-forwarded-host", ctx.host.as_str())?;
        }

        // Never trust a consumer identity sent by the client.
        up.remove_header("x-consumer-username");
        if let Some(c) = &p.consumer {
            up.insert_header("x-consumer-username", c.as_str())?;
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
        for (k, v) in &ctx.plugin.response_headers {
            resp.insert_header(k.clone(), v.as_str())?;
        }
        Ok(())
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
