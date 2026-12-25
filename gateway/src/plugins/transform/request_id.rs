// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `request-id`: gives every request an ID header (kept when the client
//! sent one), passed upstream and, by default, returned in the response.

use crate::plugins::{parse, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo};
use rand::Rng;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "request-id";
const RANGE_CHARS: &str = "abcdefghijklmnopqrstuvwxyzABCDEFGHIGKLMNOPQRSTUVWXYZ0123456789";

fn default_header() -> String {
    "X-Request-Id".into()
}
fn default_true() -> bool {
    true
}
fn default_algorithm() -> String {
    "uuid".into()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct RangeConf {
    #[serde(default = "default_length")]
    length: usize,
    #[serde(default = "default_chars")]
    char_set: String,
}
fn default_length() -> usize {
    16
}
fn default_chars() -> String {
    RANGE_CHARS.into()
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "default_header")]
    header_name: String,
    #[serde(default = "default_true")]
    include_in_response: bool,
    #[serde(default = "default_algorithm")]
    #[schemars(extend("enum" = ["uuid", "uuidv7", "nanoid", "ksuid", "range_id"]))]
    algorithm: String,
    range_id: Option<RangeConf>,
}

#[derive(Debug, Clone, PartialEq)]
enum Algorithm {
    Uuid,
    UuidV7,
    Nanoid,
    Ksuid,
    Range { length: usize, chars: Vec<u8> },
}

#[derive(Debug)]
pub struct RequestId {
    header: String,
    include_in_response: bool,
    algorithm: Algorithm,
}

impl RequestId {
    pub fn from_conf(conf: &Value) -> Result<Self, crate::plugins::BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let algorithm = match c.algorithm.as_str() {
            "uuid" => Algorithm::Uuid,
            "uuidv7" => Algorithm::UuidV7,
            "nanoid" => Algorithm::Nanoid,
            "ksuid" => Algorithm::Ksuid,
            "range_id" => {
                let r = c.range_id.unwrap_or(RangeConf {
                    length: default_length(),
                    char_set: default_chars(),
                });
                if r.length < 6 || r.char_set.len() < 6 {
                    return Err(crate::plugins::invalid(
                        NAME,
                        "range_id needs length and char_set of 6 or more",
                    ));
                }
                Algorithm::Range {
                    length: r.length,
                    chars: r.char_set.into_bytes(),
                }
            }
            other => {
                return Err(crate::plugins::invalid(
                    NAME,
                    format!("unknown algorithm {other}"),
                ))
            }
        };
        Ok(RequestId {
            header: c.header_name,
            include_in_response: c.include_in_response,
            algorithm,
        })
    }

    fn generate(&self) -> String {
        let mut rng = rand::thread_rng();
        match &self.algorithm {
            Algorithm::Uuid => {
                let mut b: [u8; 16] = rng.gen();
                b[6] = (b[6] & 0x0f) | 0x40;
                b[8] = (b[8] & 0x3f) | 0x80;
                uuid_text(&b)
            }
            Algorithm::UuidV7 => {
                let ms = unix_millis();
                let mut b: [u8; 16] = rng.gen();
                b[..6].copy_from_slice(&ms.to_be_bytes()[2..]);
                b[6] = (b[6] & 0x0f) | 0x70;
                b[8] = (b[8] & 0x3f) | 0x80;
                uuid_text(&b)
            }
            Algorithm::Nanoid => {
                const ALPHABET: &[u8] =
                    b"-_0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ";
                (0..21)
                    .map(|_| ALPHABET[(rng.gen::<u8>() & 63) as usize] as char)
                    .collect()
            }
            Algorithm::Ksuid => {
                // 4-byte timestamp from the KSUID epoch + 16 random bytes, base62
                let ts = (unix_millis() / 1000).saturating_sub(1_400_000_000) as u32;
                let mut b = [0u8; 20];
                b[..4].copy_from_slice(&ts.to_be_bytes());
                rng.fill(&mut b[4..]);
                base62_27(&b)
            }
            Algorithm::Range { length, chars } => (0..*length)
                .map(|_| chars[rng.gen_range(0..chars.len())] as char)
                .collect(),
        }
    }
}

fn unix_millis() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| d.as_millis() as u64)
}

/// A random (version 4) UUID, as resty.jit-uuid's `generate_v4`.
pub fn uuid_v4() -> String {
    let mut b: [u8; 16] = rand::random();
    b[6] = (b[6] & 0x0f) | 0x40;
    b[8] = (b[8] & 0x3f) | 0x80;
    uuid_text(&b)
}

fn uuid_text(b: &[u8; 16]) -> String {
    let hex: String = b.iter().map(|x| format!("{x:02x}")).collect();
    format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    )
}

/// 160-bit big-endian number in base62, left-padded to 27 characters.
fn base62_27(bytes: &[u8; 20]) -> String {
    const DIGITS: &[u8] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let mut n: Vec<u32> = bytes.iter().map(|&b| b as u32).collect();
    let mut out = Vec::with_capacity(27);
    while n.iter().any(|&d| d != 0) {
        // divide the base-256 number by 62, keep the remainder
        let mut rem = 0u32;
        for d in n.iter_mut() {
            let acc = rem * 256 + *d;
            *d = acc / 62;
            rem = acc % 62;
        }
        out.push(DIGITS[rem as usize]);
    }
    while out.len() < 27 {
        out.push(b'0');
    }
    out.reverse();
    String::from_utf8(out).unwrap_or_default()
}

impl Plugin for RequestId {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        12015
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let id = match req.header(&self.header) {
            Some(v) if !v.is_empty() => v.to_string(),
            _ => {
                let id = self.generate();
                ctx.set_headers.push((self.header.clone(), id.clone()));
                id
            }
        };
        if self.include_in_response {
            ctx.response_default_headers.push((self.header.clone(), id));
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(conf: Value, req: Req) -> PluginCtx {
        let p = RequestId::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            p.access(&req.info(), &mut ctx, &Consumers::default()),
            Outcome::Continue
        );
        ctx
    }

    fn id(conf: Value) -> String {
        let ctx = run(conf, Req::get("/"));
        assert_eq!(ctx.set_headers.len(), 1);
        ctx.set_headers[0].1.clone()
    }

    #[test]
    fn generates_an_id_for_upstream_and_response() {
        let ctx = run(json!({}), Req::get("/"));
        let (name, value) = &ctx.set_headers[0];
        assert_eq!(name, "X-Request-Id");
        assert_eq!(
            ctx.response_default_headers,
            vec![(name.clone(), value.clone())]
        );
        // uuid v4: 8-4-4-4-12 hex, version 4, variant 10xx
        let parts: Vec<&str> = value.split('-').collect();
        assert_eq!(
            parts.iter().map(|p| p.len()).collect::<Vec<_>>(),
            [8, 4, 4, 4, 12]
        );
        assert!(value.chars().all(|c| c == '-' || c.is_ascii_hexdigit()));
        assert!(parts[2].starts_with('4'));
        assert!(matches!(&parts[3][..1], "8" | "9" | "a" | "b"));
        assert_ne!(id(json!({})), id(json!({})));
    }

    #[test]
    fn keeps_the_client_id() {
        let ctx = run(json!({}), Req::get("/").header("x-request-id", "abc"));
        assert!(ctx.set_headers.is_empty());
        assert_eq!(
            ctx.response_default_headers,
            vec![("X-Request-Id".into(), "abc".into())]
        );
        // an empty one is replaced
        let ctx = run(json!({}), Req::get("/").header("x-request-id", ""));
        assert_eq!(ctx.set_headers.len(), 1);
    }

    #[test]
    fn custom_header_and_no_response_header() {
        let ctx = run(
            json!({"header_name": "X-Trace", "include_in_response": false}),
            Req::get("/"),
        );
        assert_eq!(ctx.set_headers[0].0, "X-Trace");
        assert!(ctx.response_default_headers.is_empty());
    }

    #[test]
    fn other_algorithms() {
        let v7 = id(json!({"algorithm": "uuidv7"}));
        assert_eq!(v7.len(), 36);
        assert_eq!(&v7[14..15], "7");

        let nano = id(json!({"algorithm": "nanoid"}));
        assert_eq!(nano.len(), 21);
        assert!(nano
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));

        let ksuid = id(json!({"algorithm": "ksuid"}));
        assert_eq!(ksuid.len(), 27);
        assert!(ksuid.chars().all(|c| c.is_ascii_alphanumeric()));

        let range =
            id(json!({"algorithm": "range_id", "range_id": {"length": 10, "char_set": "abcdef"}}));
        assert_eq!(range.len(), 10);
        assert!(range.chars().all(|c| "abcdef".contains(c)));
        assert_eq!(id(json!({"algorithm": "range_id"})).len(), 16);
    }

    #[test]
    fn validates_configuration() {
        assert!(RequestId::from_conf(&json!({"algorithm": "snowflake"})).is_err());
        assert!(
            RequestId::from_conf(&json!({"algorithm": "range_id", "range_id": {"length": 3}}))
                .is_err()
        );
    }
}
