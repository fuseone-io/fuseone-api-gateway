// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `grpc-transcode`: a JSON, form or query request becomes a call to a
//! unary gRPC method, and the method's answer JSON again. The method's
//! messages come from a `protos` resource (a `.proto` file or a compiled
//! descriptor set), compiled when the configuration loads.

pub mod luapb;
pub mod proto;

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use base64::Engine;
use bytes::Bytes;
use luapb::{Fail, Lua, Options};
use pingora::http::ResponseHeader;
use prost_reflect::MessageDescriptor;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::{Arc, LazyLock};

const NAME: &str = "grpc-transcode";

/// Request bodies read for transcoding.
const BODY_LIMIT: usize = 64 << 20;

/// APISIX's defaults.
const DEFAULT_OPTIONS: &[&str] = &[
    "enum_as_name",
    "int64_as_number",
    "auto_default_values",
    "disable_hooks",
];

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    proto_id: Value,
    service: String,
    method: String,
    #[serde(default)]
    deadline: f64,
    pb_option: Option<Vec<String>>,
    #[serde(default)]
    show_status_in_body: bool,
    status_detail_type: Option<String>,
    max_resp_body_size: Option<i64>,
}

pub struct GrpcTranscode {
    proto_id: String,
    service: String,
    method: String,
    deadline: f64,
    options: Options,
    show_status_in_body: bool,
    status_detail_type: Option<String>,
    max_resp_body_size: usize,
}

/// What the request phase hands the response phases.
pub struct State {
    output: MessageDescriptor,
    proto: Arc<Result<proto::Proto, String>>,
    /// The client asked for grpc-web: the answer is not framed.
    grpc_web: bool,
    /// Status after the header filter, and the error details it saw.
    status: u16,
    details: Option<String>,
}

/// An id: a string or a positive integer.
fn id(v: &Value) -> Option<String> {
    match v {
        Value::String(s)
            if (1..=64).contains(&s.len())
                && s.bytes()
                    .all(|c| c.is_ascii_alphanumeric() || b"-_.".contains(&c)) =>
        {
            Some(s.clone())
        }
        Value::Number(n) if n.as_u64().is_some_and(|n| n >= 1) => Some(n.to_string()),
        _ => None,
    }
}

impl GrpcTranscode {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let proto_id = id(&c.proto_id).ok_or_else(|| invalid(NAME, "invalid proto_id"))?;
        let list = match c.pb_option {
            Some(list) if list.is_empty() => {
                return Err(invalid(NAME, "pb_option: expect at least 1 item"))
            }
            Some(list) => list,
            None => DEFAULT_OPTIONS.iter().map(|s| s.to_string()).collect(),
        };
        if let Some(bad) = list.iter().find(|o| !luapb::OPTIONS.contains(&o.as_str())) {
            return Err(invalid(NAME, format!("pb_option: unknown option {bad}")));
        }
        let max = match c.max_resp_body_size {
            None => 67108864,
            Some(n) if n >= 1 => n as usize,
            Some(_) => return Err(invalid(NAME, "max_resp_body_size must be 1 or more")),
        };
        Ok(GrpcTranscode {
            proto_id,
            service: c.service,
            method: c.method,
            deadline: c.deadline,
            options: Options::new(&list),
            show_status_in_body: c.show_status_in_body,
            status_detail_type: c.status_detail_type,
            max_resp_body_size: max,
        })
    }

    /// `get_request_table`: a JSON body, else a POST body read as a form,
    /// else the query.
    fn request_table(&self, req: &RequestInfo, ctx: &PluginCtx) -> Lua {
        let content_type = req.header("content-type").unwrap_or_default();
        let body = ctx
            .request_body
            .as_ref()
            .map(|b| &b.data[..])
            .unwrap_or_default();
        if content_type.contains("application/json")
            && matches!(req.method, "POST" | "PUT" | "PATCH")
            && !body.is_empty()
        {
            if let Some(v) = crate::lua::cjson_decode(body) {
                if v != Value::Bool(false) {
                    return luapb::from_json(&v);
                }
            }
        }
        let args = |q: &str| luapb::from_args(crate::plugins::ai::provider::decode_args(q));
        // ngx.req.get_post_args reads any body as a form
        if req.method == "POST" {
            return args(&String::from_utf8_lossy(body));
        }
        args(req.query.unwrap_or_default())
    }
}

/// gRPC status codes as HTTP statuses.
fn http_status(grpc: &str) -> u16 {
    match grpc {
        "1" => 499,
        "2" => 500,
        "3" => 400,
        "4" => 504,
        "5" => 404,
        "6" => 409,
        "7" => 403,
        "8" => 429,
        "9" => 400,
        "10" => 409,
        "11" => 400,
        "12" => 501,
        "13" => 500,
        "14" => 503,
        "15" => 500,
        "16" => 401,
        _ => 599,
    }
}

/// `google.rpc.Status`, as APISIX names it.
static ERROR_STATUS: LazyLock<MessageDescriptor> = LazyLock::new(|| {
    proto::compile(
        "syntax = \"proto3\"; package grpc_status;
         message Any { string type_url = 1; bytes value = 2; }
         message ErrorStatus { int32 code = 1; string message = 2; repeated Any details = 3; }",
    )
    .ok()
    .and_then(|p| p.message("grpc_status.ErrorStatus"))
    .expect("ErrorStatus compiles")
});

impl Plugin for GrpcTranscode {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        506
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(BODY_LIMIT)
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let compiled = ctx
            .config
            .as_ref()
            .and_then(|c| c.protos.get(&self.proto_id).cloned());
        let proto = match compiled.as_deref() {
            Some(Ok(_)) => compiled.clone().expect("checked"),
            Some(Err(e)) => {
                log::error!("{NAME}: proto {} does not compile: {e}", self.proto_id);
                return Outcome::Continue;
            }
            None => {
                log::error!("{NAME}: proto {} not found", self.proto_id);
                return Outcome::Continue;
            }
        };
        let Some(m) = Result::as_ref(&proto)
            .ok()
            .and_then(|p| p.method(&self.service, &self.method))
            .cloned()
        else {
            log::error!(
                "{NAME}: undefined service method: {}/{}",
                self.service,
                self.method
            );
            return Outcome::Reply(Reply::status_page(503));
        };
        let table = self.request_table(req, ctx);
        let message = match luapb::request(&m.input(), &table) {
            Ok(m) => m,
            Err(Fail::Internal) => return Outcome::Reply(Reply::status_page(500)),
            Err(Fail::Encode) => {
                log::error!("{NAME}: failed to encode request data to protobuf");
                return Outcome::Reply(Reply::status_page(400));
            }
        };
        let mut frame = Vec::with_capacity(5 + message.len());
        frame.push(0);
        frame.extend_from_slice(&(message.len() as u32).to_be_bytes());
        frame.extend_from_slice(&message);
        ctx.upstream_method = Some("POST".into());
        ctx.upstream_uri = Some(format!("/{}/{}", self.service, self.method));
        ctx.upstream_body = Some(Bytes::from(frame));
        if self.deadline > 0.0 {
            let timeout = format!("{}m", crate::lua::lua_number(self.deadline));
            ctx.set_headers.push(("grpc-timeout".into(), timeout));
        }
        ctx.grpc_transcode = Some(Box::new(State {
            output: m.output(),
            proto,
            grpc_web: req.headers.contains_key("x-grpc-web"),
            status: 0,
            details: None,
        }));
        Outcome::Continue
    }

    fn on_response(&self) -> bool {
        true
    }

    fn header_filter(
        &self,
        _req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if resp.status.as_u16() < 300 {
            let _ = resp.insert_header("content-type", "application/json");
            resp.remove_header("content-length");
            let grpc_status = resp
                .headers
                .get("grpc-status")
                .map(|v| String::from_utf8_lossy(v.as_bytes()).into_owned());
            match grpc_status.filter(|s| s != "0") {
                Some(s) => {
                    let _ = resp.set_status(http_status(&s));
                }
                None => {
                    let _ = resp.append_header("trailer", "grpc-status");
                    let _ = resp.append_header("trailer", "grpc-message");
                }
            }
        }
        let state = ctx.grpc_transcode.as_mut()?;
        state.status = resp.status.as_u16();
        state.details = resp
            .headers
            .get("grpc-status-details-bin")
            .map(|v| String::from_utf8_lossy(v.as_bytes()).into_owned());
        (state.status < 300 || self.show_status_in_body).then_some(self.max_resp_body_size)
    }

    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        let Some(state) = ctx.grpc_transcode.as_ref() else {
            return;
        };
        if state.status >= 300 {
            if !self.show_status_in_body {
                return;
            }
            if let Some(details) = &state.details {
                *body = self.error_body(details, state);
            }
            return;
        }
        let message = if state.grpc_web {
            &body[..]
        } else {
            body.get(5..).unwrap_or_default()
        };
        *body = match luapb::response(&state.output, message, &self.options) {
            Ok(json) => json,
            Err(e) => {
                log::error!("{NAME}: transform response error: {e}");
                e.as_bytes().to_vec()
            }
        };
    }
}

impl GrpcTranscode {
    /// The body APISIX answers with `show_status_in_body`: the decoded
    /// `grpc-status-details-bin` header, or why it could not be decoded.
    fn error_body(&self, details: &str, state: &State) -> Vec<u8> {
        let Some(bin) = decode_base64(details) else {
            return b"grpc-status-details-bin is not base64 format".to_vec();
        };
        let detail = match &self.status_detail_type {
            None => None,
            Some(t) => match Result::as_ref(&state.proto).ok().and_then(|p| p.message(t)) {
                Some(m) => Some(m),
                None => {
                    return b"failed to call pb.decode to decode details in grpc-status-details-bin"
                        .to_vec()
                }
            },
        };
        match luapb::error_status(&ERROR_STATUS, &bin, detail.as_ref(), &self.options) {
            Ok(json) => json,
            Err(e) => e.as_bytes().to_vec(),
        }
    }
}

/// `ngx.decode_base64`: the standard alphabet, padding optional.
fn decode_base64(s: &str) -> Option<Vec<u8>> {
    let trimmed = s.trim_end_matches('=');
    base64::engine::general_purpose::STANDARD_NO_PAD
        .decode(trimmed)
        .ok()
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn configuration_is_checked() {
        let ok = |c: Value| GrpcTranscode::from_conf(&c).is_ok();
        assert!(ok(json!({"proto_id": "1", "service": "s", "method": "m"})));
        assert!(ok(
            json!({"proto_id": 1, "service": "s", "method": "m", "deadline": 1.5})
        ));
        assert!(!ok(json!({"proto_id": 0, "service": "s", "method": "m"})));
        assert!(!ok(
            json!({"proto_id": "a b", "service": "s", "method": "m"})
        ));
        assert!(!ok(json!({"service": "s", "method": "m"})));
        assert!(!ok(json!({"proto_id": "1", "method": "m"})));
        assert!(!ok(
            json!({"proto_id": "1", "service": "s", "method": "m", "pb_option": []})
        ));
        assert!(!ok(
            json!({"proto_id": "1", "service": "s", "method": "m", "pb_option": ["x"]})
        ));
        assert!(!ok(
            json!({"proto_id": "1", "service": "s", "method": "m", "max_resp_body_size": 0})
        ));
    }

    #[test]
    fn grpc_statuses_map_to_http() {
        assert_eq!(http_status("5"), 404);
        assert_eq!(http_status("16"), 401);
        assert_eq!(http_status("17"), 599);
        assert_eq!(http_status("abc"), 599);
    }
}
