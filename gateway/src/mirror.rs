// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Sends the copies of requests picked by proxy-mirror, as nginx's `mirror`
//! does for APISIX: same method, the headers sent upstream (Host included),
//! the whole body; the answer is read and thrown away. Copies go out in the
//! background, never delaying the request they copy.
//!
//! Copies of gRPC requests (routes with a `grpc` or `grpcs` upstream) go to
//! `grpc://` and `grpcs://` hosts over HTTP/2, to the path of the gRPC call,
//! as APISIX's `grpc_pass` mirror location: its `:authority` is the mirror's
//! host. An HTTP request cannot be copied to a gRPC host, nor a gRPC request
//! to an HTTP host (nginx's proxy_pass and grpc_pass refuse those URLs).

use bytes::Bytes;
use http::{HeaderMap, Method};
use log::warn;
use std::sync::LazyLock;
use std::time::Duration;
use tokio::sync::Semaphore;

/// Largest body copied; bigger requests are not mirrored (nginx buffers
/// the whole body, to disk if need be).
pub const BODY_LIMIT: usize = 1 << 20;
/// Copies in flight at most; more are dropped rather than queued.
const IN_FLIGHT: usize = 1024;
/// nginx's proxy timeouts (APISIX sets none for the mirror by default).
const TIMEOUT: Duration = Duration::from_secs(60);

static CLIENT: LazyLock<reqwest::Client> = LazyLock::new(|| {
    reqwest::Client::builder()
        .connect_timeout(TIMEOUT)
        .read_timeout(TIMEOUT)
        .redirect(reqwest::redirect::Policy::none())
        .no_proxy()
        .build()
        .expect("mirror client")
});
/// gRPC copies: HTTP/2 from the first byte, with or without TLS.
static H2_CLIENT: LazyLock<reqwest::Client> = LazyLock::new(|| {
    reqwest::Client::builder()
        .connect_timeout(TIMEOUT)
        .read_timeout(TIMEOUT)
        .redirect(reqwest::redirect::Policy::none())
        .no_proxy()
        .http2_prior_knowledge()
        .build()
        .expect("gRPC mirror client")
});
static SLOTS: Semaphore = Semaphore::const_new(IN_FLIGHT);

/// Hop-by-hop and framing headers, set again for the copy.
const DROPPED: &[&str] = &[
    "connection",
    "keep-alive",
    "proxy-connection",
    "transfer-encoding",
    "content-length",
    "te",
    "upgrade",
];

/// A copy being put together: its URL first, then the request line and
/// headers once known, and the body as it streams.
#[derive(Debug)]
pub struct Pending {
    url: String,
    request: Option<(Method, HeaderMap)>,
    /// The copy goes over HTTP/2 (a gRPC call).
    h2: bool,
    body: Vec<u8>,
    complete: bool,
}

impl Pending {
    /// `body`: the whole body when already read; `no_body`: the request
    /// has none.
    pub fn new(url: String, body: Option<&[u8]>, no_body: bool) -> Self {
        Pending {
            url,
            request: None,
            h2: false,
            body: body.map(<[u8]>::to_vec).unwrap_or_default(),
            complete: body.is_some() || no_body,
        }
    }

    /// Whether the body is still to be collected.
    pub fn collecting(&self) -> bool {
        !self.complete
    }

    /// The method and headers sent upstream; `grpc`: the path of the gRPC
    /// call, for a gRPC route. False when the copy cannot be sent.
    pub fn set_request(
        &mut self,
        method: &Method,
        headers: &HeaderMap,
        grpc: Option<&str>,
    ) -> bool {
        if self.request.is_some() {
            return true;
        }
        let (scheme, rest) = self.url.split_once("://").unwrap_or(("", ""));
        let grpc_host = matches!(scheme, "grpc" | "grpcs");
        let mut h = headers.clone();
        for name in DROPPED {
            h.remove(*name);
        }
        match grpc {
            Some(path) if grpc_host => {
                let authority = rest.split('/').next().unwrap_or_default();
                let tls = if scheme == "grpcs" { "https" } else { "http" };
                self.url = format!("{tls}://{authority}{path}");
                self.h2 = true;
                // the mirror's address is the :authority
                h.remove("host");
            }
            None if !grpc_host => {}
            _ => {
                warn!(
                    "proxy-mirror: cannot copy a{} request to {}",
                    if grpc.is_some() { " gRPC" } else { "n HTTP" },
                    self.url
                );
                return false;
            }
        }
        self.request = Some((method.clone(), h));
        true
    }

    /// Adds a body chunk; false once the body is too large to copy.
    pub fn push(&mut self, chunk: &[u8]) -> bool {
        if self.body.len() + chunk.len() > BODY_LIMIT {
            return false;
        }
        self.body.extend_from_slice(chunk);
        true
    }

    pub fn finish_body(&mut self) {
        self.complete = true;
    }

    /// Request and body are both known.
    pub fn ready(&self) -> bool {
        self.complete && self.request.is_some()
    }

    /// Sends the copy in the background, unless too many are in flight.
    pub fn send(self) {
        match SLOTS.try_acquire() {
            Ok(slot) => {
                tokio::spawn(async move {
                    let _slot = slot;
                    self.deliver().await;
                });
            }
            Err(_) => warn!("proxy-mirror: {IN_FLIGHT} copies in flight, dropping one"),
        }
    }

    /// Sends the copy and reads its answer to the end.
    pub async fn deliver(mut self) {
        let Some((method, headers)) = self.request.take() else {
            return;
        };
        if self.h2 {
            // APISIX resolves a gRPC mirror's name: the copy's :authority
            // is the address
            self.url = resolved(&self.url).await;
        }
        let client = if self.h2 { &*H2_CLIENT } else { &*CLIENT };
        let res = client
            .request(method, &self.url)
            .headers(headers)
            .body(Bytes::from(self.body))
            .send()
            .await;
        match res {
            Ok(r) => {
                let _ = r.bytes().await;
            }
            Err(e) => warn!("proxy-mirror: copy to {} failed: {e}", self.url),
        }
    }
}

/// `url` with its host name replaced by the first address it resolves to.
async fn resolved(url: &str) -> String {
    let Some((scheme, rest)) = url.split_once("://") else {
        return url.to_string();
    };
    let (authority, path) = rest.split_at(rest.find('/').unwrap_or(rest.len()));
    let host = authority.rsplit_once(':').map_or(authority, |(h, _)| h);
    if host.starts_with('[') || host.parse::<std::net::IpAddr>().is_ok() {
        return url.to_string();
    }
    let port = authority
        .rsplit_once(':')
        .map_or(if scheme == "https" { "443" } else { "80" }, |(_, p)| p);
    match tokio::net::lookup_host(format!("{host}:{port}")).await {
        Ok(mut addrs) => match addrs.next() {
            Some(a) => format!("{scheme}://{a}{path}"),
            None => url.to_string(),
        },
        Err(e) => {
            warn!("proxy-mirror: cannot resolve {host}: {e}, using the name");
            url.to_string()
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server};

    #[test]
    fn a_copy_carries_method_headers_and_body() {
        let (addr, seen) = http_server(|_| http_response(500, &[], "ignored"));
        let mut p = Pending::new(format!("http://{addr}/copy?x=1"), None, false);
        assert!(p.collecting());
        let mut h = HeaderMap::new();
        h.insert("host", "api.example.com".parse().unwrap());
        h.insert("x-user", "ann".parse().unwrap());
        h.insert("transfer-encoding", "chunked".parse().unwrap());
        h.insert("connection", "keep-alive".parse().unwrap());
        assert!(p.set_request(&Method::PUT, &h, None));
        assert!(!p.ready());
        assert!(p.push(b"hello "));
        assert!(p.push(b"mirror"));
        p.finish_body();
        assert!(p.ready());
        block_on(p.deliver());

        let raw = seen.lock().unwrap()[0].clone();
        let lower = raw.to_ascii_lowercase();
        assert!(lower.starts_with("put /copy?x=1 http/1.1\r\n"), "{raw}");
        assert!(lower.contains("\r\nhost: api.example.com\r\n"));
        assert!(lower.contains("\r\nx-user: ann\r\n"));
        assert!(lower.contains("\r\ncontent-length: 12\r\n"));
        assert!(!lower.contains("chunked"));
        assert!(raw.ends_with("\r\n\r\nhello mirror"));
    }

    #[test]
    fn grpc_copies_need_grpc_hosts() {
        let h = HeaderMap::new();
        let mut p = Pending::new("grpc://shadow:50051/ignored".into(), Some(b"x"), false);
        assert!(p.set_request(&Method::POST, &h, Some("/pkg.Svc/Call")));
        assert_eq!(
            (p.url.as_str(), p.h2),
            ("http://shadow:50051/pkg.Svc/Call", true)
        );
        let mut p = Pending::new("grpcs://[::1]:9/x".into(), Some(b"x"), false);
        assert!(p.set_request(&Method::POST, &h, Some("/a/b")));
        assert_eq!(p.url, "https://[::1]:9/a/b");
        // a gRPC host for an HTTP route, an HTTP host for a gRPC route
        let mut p = Pending::new("grpc://shadow/a".into(), None, true);
        assert!(!p.set_request(&Method::GET, &h, None));
        let mut p = Pending::new("http://shadow/a".into(), None, true);
        assert!(!p.set_request(&Method::POST, &h, Some("/a/b")));
        assert!(!p.ready());
    }

    #[test]
    fn grpc_mirror_names_resolve_to_addresses() {
        assert_eq!(
            block_on(resolved("http://127.0.0.1:9/a")),
            "http://127.0.0.1:9/a"
        );
        assert_eq!(block_on(resolved("http://[::1]:9/a")), "http://[::1]:9/a");
        assert_eq!(
            block_on(resolved("http://localhost:9/a/b?x"))
                .split(':')
                .next(),
            Some("http")
        );
        assert!(!block_on(resolved("http://localhost:9/a")).contains("localhost"));
    }

    #[test]
    fn bodies_read_before_or_absent_are_complete() {
        assert!(!Pending::new("http://a/".into(), Some(b"x"), false).collecting());
        assert!(!Pending::new("http://a/".into(), None, true).collecting());
    }

    #[test]
    fn large_bodies_are_not_copied() {
        let mut p = Pending::new("http://a/".into(), None, false);
        assert!(p.push(&vec![0; BODY_LIMIT]));
        assert!(!p.push(b"x"));
    }
}
