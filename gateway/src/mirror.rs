//! Sends the copies of requests picked by proxy-mirror, as nginx's `mirror`
//! does for APISIX: same method, the headers sent upstream (Host included),
//! the whole body; the answer is read and thrown away. Copies go out in the
//! background, never delaying the request they copy.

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
            body: body.map(<[u8]>::to_vec).unwrap_or_default(),
            complete: body.is_some() || no_body,
        }
    }

    /// Whether the body is still to be collected.
    pub fn collecting(&self) -> bool {
        !self.complete
    }

    /// The method and headers sent upstream.
    pub fn set_request(&mut self, method: &Method, headers: &HeaderMap) {
        if self.request.is_none() {
            let mut h = headers.clone();
            for name in DROPPED {
                h.remove(*name);
            }
            self.request = Some((method.clone(), h));
        }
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
    pub async fn deliver(self) {
        let Some((method, headers)) = self.request else {
            return;
        };
        let res = CLIENT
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
        p.set_request(&Method::PUT, &h);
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
