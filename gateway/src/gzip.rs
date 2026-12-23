// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Response compression as nginx's gzip filter does it once the `gzip`
//! plugin turned it on for a response: which responses are compressed, what
//! happens to their headers, and a streaming encoder.

use bytes::Bytes;
use flate2::write::GzEncoder;
use flate2::Compression;
use http::HeaderMap;
use pingora::http::ResponseHeader;
use std::io::Write;

/// Whether `Accept-Encoding` asks for gzip (case-insensitive; `x-gzip` and
/// `q=0` do not count), as ngx_http_gzip_accept_encoding reads it.
pub fn accepts_gzip(headers: &HeaderMap) -> bool {
    headers
        .get_all("accept-encoding")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .any(|token| {
            let mut parts = token.split(';');
            if !parts
                .next()
                .unwrap_or("")
                .trim()
                .eq_ignore_ascii_case("gzip")
            {
                return false;
            }
            !parts.any(|p| {
                p.trim()
                    .strip_prefix("q=")
                    .and_then(|q| q.trim().parse::<f32>().ok())
                    .is_some_and(|q| q == 0.0)
            })
        })
}

/// Whether nginx compresses this response, once the plugin asked for it:
/// status 200, 403 or 404, not already encoded, a client that accepts gzip
/// over HTTP/1.1 or later, and no `Via` header (gzip_proxied off).
pub fn applies(req: &HeaderMap, http10: bool, resp: &ResponseHeader) -> bool {
    matches!(resp.status.as_u16(), 200 | 403 | 404)
        && resp
            .headers
            .get("content-encoding")
            .is_none_or(|v| v.is_empty())
        && !http10
        && !req.contains_key("via")
        && accepts_gzip(req)
}

/// The headers of a compressed response: encoding set, length unknown,
/// strong ETag made weak, no ranges.
pub fn prepare(resp: &mut ResponseHeader) {
    let _ = resp.insert_header("content-encoding", "gzip");
    resp.remove_header("content-length");
    resp.remove_header("accept-ranges");
    if let Some(etag) = resp.headers.get("etag").and_then(|v| v.to_str().ok()) {
        if etag.starts_with('"') {
            let weak = format!("W/{etag}");
            let _ = resp.insert_header("etag", weak);
        } else if !etag.starts_with("W/") {
            resp.remove_header("etag");
        }
    }
}

/// A streaming gzip encoder.
pub struct Gzip(GzEncoder<Vec<u8>>);

impl Gzip {
    pub fn new(level: u32) -> Self {
        Gzip(GzEncoder::new(Vec::new(), Compression::new(level)))
    }

    /// Compresses a chunk; returns the bytes ready so far (maybe none).
    pub fn push(&mut self, chunk: &[u8]) -> Bytes {
        let _ = self.0.write_all(chunk);
        Bytes::from(std::mem::take(self.0.get_mut()))
    }

    /// The last bytes of the stream.
    pub fn finish(self) -> Bytes {
        Bytes::from(self.0.finish().unwrap_or_default())
    }
}

/// A whole body, compressed.
pub fn compress(body: &[u8], level: u32) -> Vec<u8> {
    let mut g = Gzip::new(level);
    let mut out = g.push(body).to_vec();
    out.extend_from_slice(&g.finish());
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use flate2::read::GzDecoder;
    use std::io::Read;

    fn headers(pairs: &[(&'static str, &str)]) -> HeaderMap {
        let mut h = HeaderMap::new();
        for (k, v) in pairs {
            h.append(*k, v.parse().unwrap());
        }
        h
    }

    fn resp(status: u16, pairs: &[(&'static str, &str)]) -> ResponseHeader {
        let mut r = ResponseHeader::build(status, None).unwrap();
        for (k, v) in pairs {
            r.append_header(*k, *v).unwrap();
        }
        r
    }

    #[test]
    fn accept_encoding_is_read_like_nginx() {
        let ok = |v: &str| accepts_gzip(&headers(&[("accept-encoding", v)]));
        assert!(ok("gzip"));
        assert!(ok("GZIP"));
        assert!(ok("br, gzip;q=0.5"));
        assert!(ok("deflate, gzip"));
        assert!(!ok("gzip;q=0"));
        assert!(!ok("gzip; q=0.0"));
        assert!(!ok("x-gzip"));
        assert!(!ok("br"));
        assert!(!accepts_gzip(&HeaderMap::new()));
    }

    #[test]
    fn only_some_responses_are_compressed() {
        let req = headers(&[("accept-encoding", "gzip")]);
        assert!(applies(&req, false, &resp(200, &[])));
        assert!(applies(&req, false, &resp(403, &[])));
        assert!(applies(&req, false, &resp(404, &[])));
        assert!(!applies(&req, false, &resp(500, &[])));
        assert!(!applies(&req, false, &resp(401, &[])));
        assert!(!applies(
            &req,
            false,
            &resp(200, &[("content-encoding", "br")])
        ));
        assert!(!applies(&req, true, &resp(200, &[])));
        let via = headers(&[("accept-encoding", "gzip"), ("via", "1.1 p")]);
        assert!(!applies(&via, false, &resp(200, &[])));
        assert!(!applies(&HeaderMap::new(), false, &resp(200, &[])));
    }

    #[test]
    fn compressed_responses_lose_length_and_ranges_and_weaken_etags() {
        let mut r = resp(
            200,
            &[
                ("content-length", "99"),
                ("accept-ranges", "bytes"),
                ("etag", "\"abc\""),
            ],
        );
        prepare(&mut r);
        assert_eq!(r.headers["content-encoding"], "gzip");
        assert!(r.headers.get("content-length").is_none());
        assert!(r.headers.get("accept-ranges").is_none());
        assert_eq!(r.headers["etag"], "W/\"abc\"");

        let mut r = resp(200, &[("etag", "W/\"x\"")]);
        prepare(&mut r);
        assert_eq!(r.headers["etag"], "W/\"x\"");
        let mut r = resp(200, &[("etag", "odd")]);
        prepare(&mut r);
        assert!(r.headers.get("etag").is_none());
    }

    #[test]
    fn streamed_chunks_decode_to_the_body() {
        let mut g = Gzip::new(1);
        let mut out = Vec::new();
        for chunk in ["hello ", "streaming ", "world"] {
            out.extend_from_slice(&g.push(chunk.as_bytes()));
        }
        out.extend_from_slice(&g.finish());
        let mut text = String::new();
        GzDecoder::new(&out[..]).read_to_string(&mut text).unwrap();
        assert_eq!(text, "hello streaming world");

        let whole = compress(b"abc", 9);
        let mut text = String::new();
        GzDecoder::new(&whole[..])
            .read_to_string(&mut text)
            .unwrap();
        assert_eq!(text, "abc");
    }
}
