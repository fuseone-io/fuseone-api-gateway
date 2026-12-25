// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `grpc-web`: browsers call gRPC services. A gRPC-Web request (a POST of
//! `application/grpc-web[-text][+proto]`, its body base64 in the text
//! forms) is sent upstream as gRPC; the answer's messages come back in the
//! request's content type, and its trailers (`grpc-status`, `grpc-message`)
//! as a last frame of the body, since browsers cannot read HTTP trailers.
//!
//! The body is translated as it streams (server streams included): the
//! proxy calls [`State::chunk`] on each chunk and [`State::finish`] at the
//! end, after the plugins' body filters.

use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use base64::Engine;
use bytes::Bytes;
use pingora::http::ResponseHeader;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "grpc-web";

const DEFAULT_CORS_ALLOW_HEADERS: &str = "content-type,x-grpc-web,x-user-agent";
const CORS_EXPOSE_HEADERS: &str = "grpc-message,grpc-status";

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(default)]
struct Conf {
    max_req_body_size: u64,
    cors_allow_headers: String,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            max_req_body_size: 67108864,
            cors_allow_headers: DEFAULT_CORS_ALLOW_HEADERS.into(),
        }
    }
}

pub struct GrpcWeb {
    max_req_body_size: usize,
    cors_allow_headers: String,
}

impl GrpcWeb {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.max_req_body_size < 1 {
            return Err(crate::plugins::invalid(
                NAME,
                "property \"max_req_body_size\" validation failed: expected 0 to be at least 1",
            ));
        }
        Ok(GrpcWeb {
            max_req_body_size: usize::try_from(c.max_req_body_size).unwrap_or(usize::MAX),
            cors_allow_headers: c.cors_allow_headers,
        })
    }
}

/// Whether a gRPC-Web content type carries its body as base64.
fn text_encoded(mime: &str) -> Option<bool> {
    match mime {
        "application/grpc-web" | "application/grpc-web+proto" => Some(false),
        "application/grpc-web-text" | "application/grpc-web-text+proto" => Some(true),
        _ => None,
    }
}

/// What the plugin learned of the request, for the response.
#[derive(Debug, Default)]
pub struct State {
    /// The request's Content-Type, given back on the response.
    mime: Option<String>,
    /// The body is base64 (`grpc-web-text`).
    text: bool,
    /// The plugin answered itself (preflight, bad request): the response
    /// is left alone.
    skip: bool,
    /// The upstream sent its status in the headers (a trailers-only answer):
    /// no trailer frame is added.
    metadata_sent: bool,
    /// The upstream's trailers, once they came.
    status: Option<String>,
    message: Option<String>,
    /// The body is being translated.
    active: bool,
}

impl State {
    /// Whether the body goes through [`Self::chunk`] and [`Self::finish`].
    pub fn active(&self) -> bool {
        self.active
    }

    /// Notes the upstream's trailers.
    pub fn trailers(&mut self, trailers: &http::HeaderMap) {
        let get = |k: &str| {
            trailers
                .get(k)
                .map(|v| String::from_utf8_lossy(v.as_bytes()).into_owned())
        };
        self.status = get("grpc-status");
        self.message = get("grpc-message");
    }

    /// A body chunk as the client gets it.
    pub fn chunk(&self, chunk: &[u8]) -> Vec<u8> {
        if self.text {
            base64::engine::general_purpose::STANDARD
                .encode(chunk)
                .into_bytes()
        } else {
            chunk.to_vec()
        }
    }

    /// What ends the body: the trailer frame, unless the status came in the
    /// headers.
    pub fn finish(&self) -> Vec<u8> {
        if self.metadata_sent {
            return Vec::new();
        }
        let ok = self.status.as_deref().is_some_and(|s| !s.is_empty());
        let frame = if ok {
            trailer(
                self.status.as_deref().unwrap_or_default(),
                self.message.as_deref().unwrap_or_default(),
            )
        } else {
            trailer("2", "upstream grpc status not received")
        };
        self.chunk(&frame)
    }

    /// The whole body of an answer the gateway made (an error page).
    pub fn whole(&self, body: &[u8]) -> Vec<u8> {
        [self.chunk(body), self.finish()].concat()
    }
}

/// gRPC-Web's trailer frame: 0x80, the length, then the trailers as
/// HTTP/1 header lines.
fn trailer(status: &str, message: &str) -> Vec<u8> {
    let text = format!("grpc-status:{status}\r\ngrpc-message:{message}\r\n");
    let mut frame = Vec::with_capacity(5 + text.len());
    frame.push(0x80);
    frame.extend_from_slice(&(text.len() as u32).to_be_bytes());
    frame.extend_from_slice(text.as_bytes());
    frame
}

impl Plugin for GrpcWeb {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        505
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max_req_body_size)
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let mime = req.header("content-type").map(str::to_string);
        let state = ctx.grpc_web.insert(Box::new(State {
            mime: mime.clone(),
            ..State::default()
        }));
        let exit = |state: &mut State, status: u16| {
            state.skip = true;
            Outcome::Reply(Reply::status_page(status))
        };
        if req.method == "OPTIONS" {
            return exit(state, 204);
        }
        if req.method != "POST" {
            log::error!("{NAME}: request method: `{}` invalid", req.method);
            return exit(state, 405);
        }
        let Some(text) = mime.as_deref().and_then(text_encoded) else {
            log::error!(
                "{NAME}: request Content-Type: `{}` invalid",
                mime.as_deref().unwrap_or("nil")
            );
            return exit(state, 400);
        };
        state.text = text;
        let body = match ctx.body(self.max_req_body_size) {
            Ok(Some(b)) => b,
            Ok(None) => {
                log::error!("{NAME}: failed to read request body, err: nil");
                return exit(ctx.grpc_web.as_mut().expect("set above"), 400);
            }
            Err(e) => {
                log::error!("{NAME}: failed to read request body, err: {e}");
                return exit(ctx.grpc_web.as_mut().expect("set above"), 400);
            }
        };
        let body = if text {
            match crate::lua::decode_base64(&String::from_utf8_lossy(body)) {
                Some(b) => b,
                None => {
                    log::error!("{NAME}: failed to decode request body");
                    return exit(ctx.grpc_web.as_mut().expect("set above"), 400);
                }
            }
        } else {
            body.to_vec()
        };
        if let Some((_, ext)) = ctx.uri_params.iter().find(|(k, _)| k == ":ext") {
            if !ext.is_empty() {
                let path = if ext.starts_with('/') {
                    ext.clone()
                } else {
                    format!("/{ext}")
                };
                // ngx.req.set_uri keeps the query
                ctx.upstream_uri = Some(match req.query {
                    Some(q) => format!("{path}?{q}"),
                    None => path,
                });
            }
        }
        ctx.set_request_header("Content-Type", &["application/grpc".to_string()]);
        ctx.upstream_body = Some(Bytes::from(body));
        Outcome::Continue
    }

    fn on_response(&self) -> bool {
        true
    }

    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if req.method == "OPTIONS" {
            let _ = resp.insert_header("Access-Control-Allow-Methods", "POST");
            let _ = resp.insert_header("Access-Control-Allow-Headers", &self.cors_allow_headers);
        }
        if !ctx.cors_allow_origins {
            let _ = resp.insert_header("Access-Control-Allow-Origin", "*");
        }
        let _ = resp.insert_header("Access-Control-Expose-Headers", CORS_EXPOSE_HEADERS);
        let metadata_sent = resp.headers.contains_key("grpc-status");
        let state = ctx.grpc_web.get_or_insert_with(Box::default);
        if !state.skip {
            match &state.mime {
                Some(m) => {
                    let _ = resp.insert_header("Content-Type", m);
                }
                None => {
                    resp.remove_header("Content-Type");
                }
            }
            resp.remove_header("Content-Length");
            state.active = state.mime.is_some();
        }
        state.metadata_sent = metadata_sent;
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn configuration_is_checked() {
        let p = GrpcWeb::from_conf(&json!({})).unwrap();
        assert_eq!(p.max_req_body_size, 67108864);
        assert_eq!(p.cors_allow_headers, DEFAULT_CORS_ALLOW_HEADERS);
        assert!(GrpcWeb::from_conf(&json!({"max_req_body_size": 0})).is_err());
        assert!(GrpcWeb::from_conf(&json!({"cors_allow_headers": 1})).is_err());
        let p = GrpcWeb::from_conf(&json!({"max_req_body_size": 10, "cors_allow_headers": "a,b"}))
            .unwrap();
        assert_eq!(
            (p.max_req_body_size, p.cors_allow_headers.as_str()),
            (10, "a,b")
        );
    }

    #[test]
    fn content_types_are_matched_exactly() {
        assert_eq!(text_encoded("application/grpc-web"), Some(false));
        assert_eq!(text_encoded("application/grpc-web+proto"), Some(false));
        assert_eq!(text_encoded("application/grpc-web-text"), Some(true));
        assert_eq!(text_encoded("application/grpc-web-text+proto"), Some(true));
        assert_eq!(text_encoded("application/grpc-web; charset=utf-8"), None);
        assert_eq!(text_encoded("application/grpc"), None);
        assert_eq!(text_encoded("Application/grpc-web"), None);
    }

    #[test]
    fn the_trailer_frame_is_envoys() {
        let t = trailer("0", "");
        assert_eq!(t[0], 0x80);
        assert_eq!(&t[1..5], &(t.len() as u32 - 5).to_be_bytes());
        assert_eq!(&t[5..], b"grpc-status:0\r\ngrpc-message:\r\n");
    }

    #[test]
    fn the_body_ends_with_the_upstream_status() {
        let mut s = State {
            mime: Some("application/grpc-web".into()),
            active: true,
            ..State::default()
        };
        let mut trailers = http::HeaderMap::new();
        trailers.insert("grpc-status", "3".parse().unwrap());
        trailers.insert("grpc-message", "bad".parse().unwrap());
        s.trailers(&trailers);
        assert_eq!(s.chunk(b"\0\0\0\0\x01x"), b"\0\0\0\0\x01x");
        assert_eq!(s.finish(), trailer("3", "bad"));

        // no status: UNKNOWN
        let s = State::default();
        assert_eq!(
            s.finish(),
            trailer("2", "upstream grpc status not received")
        );
        // the status came in the headers: nothing more
        let s = State {
            metadata_sent: true,
            ..State::default()
        };
        assert!(s.finish().is_empty());
    }

    #[test]
    fn text_bodies_are_base64_chunk_by_chunk() {
        let s = State {
            text: true,
            status: Some("0".into()),
            ..State::default()
        };
        assert_eq!(s.chunk(b"ab"), b"YWI=");
        let b64 = |b: &[u8]| {
            base64::engine::general_purpose::STANDARD
                .encode(b)
                .into_bytes()
        };
        assert_eq!(s.finish(), b64(&trailer("0", "")));
        assert_eq!(
            s.whole(b"ab"),
            [b"YWI=".to_vec(), b64(&trailer("0", ""))].concat()
        );
    }
}
