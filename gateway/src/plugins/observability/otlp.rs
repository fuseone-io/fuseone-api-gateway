// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! OTLP/HTTP trace export: spans encoded as an `ExportTraceServiceRequest`
//! (protobuf) and posted to the collector's `/v1/traces`, in batches.

use serde_json::Value;

/// A span attribute's value, as opentelemetry-lua builds them; `Empty` is
/// what it sends for an unset string (`attr.string(k, nil)`).
#[derive(Debug, Clone, PartialEq)]
pub enum AttrValue {
    Empty,
    Str(String),
    Int(i64),
    Double(f64),
    Bool(bool),
}

pub type Attr = (String, AttrValue);

/// An attribute as kept in a queued span (JSON).
pub fn attr_json(key: &str, value: &AttrValue) -> Value {
    let mut m = serde_json::Map::new();
    m.insert("k".into(), Value::from(key));
    match value {
        AttrValue::Empty => {}
        AttrValue::Str(s) => {
            m.insert("s".into(), Value::from(s.as_str()));
        }
        AttrValue::Int(i) => {
            m.insert("i".into(), Value::from(*i));
        }
        AttrValue::Double(d) => {
            m.insert("d".into(), Value::from(*d));
        }
        AttrValue::Bool(b) => {
            m.insert("b".into(), Value::from(*b));
        }
    }
    Value::Object(m)
}

fn attr_from_json(v: &Value) -> Attr {
    let key = v["k"].as_str().unwrap_or_default().to_string();
    let value = if let Some(s) = v.get("s").and_then(Value::as_str) {
        AttrValue::Str(s.to_string())
    } else if let Some(i) = v.get("i").and_then(Value::as_i64) {
        AttrValue::Int(i)
    } else if let Some(d) = v.get("d").and_then(Value::as_f64) {
        AttrValue::Double(d)
    } else if let Some(b) = v.get("b").and_then(Value::as_bool) {
        AttrValue::Bool(b)
    } else {
        AttrValue::Empty
    };
    (key, value)
}

fn varint(out: &mut Vec<u8>, mut n: u64) {
    while n >= 0x80 {
        out.push((n as u8) | 0x80);
        n >>= 7;
    }
    out.push(n as u8);
}

fn tag(out: &mut Vec<u8>, field: u64, wire: u64) {
    varint(out, field << 3 | wire);
}

fn bytes(out: &mut Vec<u8>, field: u64, data: &[u8]) {
    tag(out, field, 2);
    varint(out, data.len() as u64);
    out.extend_from_slice(data);
}

/// A field holding a message, built by `build`.
fn message(out: &mut Vec<u8>, field: u64, build: impl FnOnce(&mut Vec<u8>)) {
    let mut inner = Vec::new();
    build(&mut inner);
    bytes(out, field, &inner);
}

fn key_value(out: &mut Vec<u8>, field: u64, (key, value): &Attr) {
    message(out, field, |kv| {
        bytes(kv, 1, key.as_bytes());
        message(kv, 2, |any| match value {
            AttrValue::Empty => {}
            AttrValue::Str(s) => bytes(any, 1, s.as_bytes()),
            AttrValue::Bool(b) => {
                tag(any, 2, 0);
                varint(any, u64::from(*b));
            }
            AttrValue::Int(i) => {
                tag(any, 3, 0);
                varint(any, *i as u64);
            }
            AttrValue::Double(d) => {
                tag(any, 4, 1);
                any.extend_from_slice(&d.to_le_bytes());
            }
        });
    });
}

fn hex(s: &str) -> Vec<u8> {
    (0..s.len() / 2)
        .filter_map(|i| u8::from_str_radix(s.get(2 * i..2 * i + 2)?, 16).ok())
        .collect()
}

fn span(out: &mut Vec<u8>, s: &Value) {
    let text = |k: &str| s[k].as_str().unwrap_or_default();
    message(out, 2, |sp| {
        bytes(sp, 1, &hex(text("trace_id")));
        bytes(sp, 2, &hex(text("span_id")));
        if !text("trace_state").is_empty() {
            bytes(sp, 3, text("trace_state").as_bytes());
        }
        if !text("parent_span_id").is_empty() {
            bytes(sp, 4, &hex(text("parent_span_id")));
        }
        bytes(sp, 5, text("name").as_bytes());
        tag(sp, 6, 0);
        varint(sp, s["kind"].as_u64().unwrap_or(1));
        for (field, key) in [(7, "start"), (8, "end")] {
            tag(sp, field, 1);
            sp.extend_from_slice(&s[key].as_u64().unwrap_or_default().to_le_bytes());
        }
        for a in s["attributes"].as_array().into_iter().flatten() {
            key_value(sp, 9, &attr_from_json(a));
        }
        if let Some(status) = s.get("status").filter(|v| v.is_object()) {
            message(sp, 15, |st| {
                let msg = status["message"].as_str().unwrap_or_default();
                if !msg.is_empty() {
                    bytes(st, 2, msg.as_bytes());
                }
                let code = status["code"].as_u64().unwrap_or_default();
                if code != 0 {
                    tag(st, 3, 0);
                    varint(st, code);
                }
            });
        }
    });
}

/// The request posted to the collector: one resource, one scope, `spans`
/// (as queued, see [`super::opentelemetry::ActiveSpan`]).
pub fn encode(resource: &[Attr], scope: (&str, &str), spans: &[Value]) -> Vec<u8> {
    let mut out = Vec::new();
    message(&mut out, 1, |rs| {
        message(rs, 1, |r| {
            for a in resource {
                key_value(r, 1, a);
            }
        });
        message(rs, 2, |ss| {
            message(ss, 1, |sc| {
                bytes(sc, 1, scope.0.as_bytes());
                bytes(sc, 2, scope.1.as_bytes());
            });
            for s in spans {
                span(ss, s);
            }
        });
    });
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// Fields of a protobuf message: (number, wire type, bytes or varint).
    fn fields(mut b: &[u8]) -> Vec<(u64, u8, Vec<u8>)> {
        fn varint(b: &mut &[u8]) -> u64 {
            let mut n = 0u64;
            for shift in (0..).step_by(7) {
                let byte = b[0];
                *b = &b[1..];
                n |= u64::from(byte & 0x7f) << shift;
                if byte < 0x80 {
                    break;
                }
            }
            n
        }
        let mut out = Vec::new();
        while !b.is_empty() {
            let key = varint(&mut b);
            let (num, wt) = (key >> 3, (key & 7) as u8);
            let data = match wt {
                0 => varint(&mut b).to_le_bytes().to_vec(),
                1 => {
                    let (d, rest) = b.split_at(8);
                    b = rest;
                    d.to_vec()
                }
                2 => {
                    let len = varint(&mut b) as usize;
                    let (d, rest) = b.split_at(len);
                    b = rest;
                    d.to_vec()
                }
                _ => panic!("wire type {wt}"),
            };
            out.push((num, wt, data));
        }
        out
    }

    fn get(f: &[(u64, u8, Vec<u8>)], num: u64) -> Vec<Vec<u8>> {
        f.iter()
            .filter(|x| x.0 == num)
            .map(|x| x.2.clone())
            .collect()
    }

    #[test]
    fn attributes_encode_as_key_values() {
        let span = json!({"trace_id": "0af7651916cd43dd8448eb211c80319c",
            "span_id": "b7ad6b7169203331", "parent_span_id": "", "trace_state": "a=1",
            "name": "GET /x", "kind": 2, "start": 1_000_000_000u64, "end": 1_500_000_000u64,
            "attributes": [attr_json("s", &AttrValue::Str("v".into())),
                attr_json("e", &AttrValue::Empty), attr_json("i", &AttrValue::Int(-5)),
                attr_json("d", &AttrValue::Double(0.5)), attr_json("b", &AttrValue::Bool(true))],
            "status": {"code": 2, "message": "upstream error: 502"}});
        let body = encode(
            &[("host".into(), AttrValue::Str("h".into()))],
            ("gw", "1"),
            &[span],
        );
        let rs = fields(&get(&fields(&body), 1)[0]);
        let resource = fields(&get(&rs, 1)[0]);
        assert_eq!(
            get(&resource, 1),
            vec![b"\x0a\x04host\x12\x03\x0a\x01h".to_vec()]
        );
        let ss = fields(&get(&rs, 2)[0]);
        assert_eq!(get(&ss, 1), vec![b"\x0a\x02gw\x12\x011".to_vec()]);
        let span = fields(&get(&ss, 2)[0]);
        assert_eq!(get(&span, 1)[0], hex("0af7651916cd43dd8448eb211c80319c"));
        assert_eq!(get(&span, 2)[0], hex("b7ad6b7169203331"));
        assert_eq!(get(&span, 3), vec![b"a=1".to_vec()]);
        assert!(get(&span, 4).is_empty(), "no parent: field left out");
        assert_eq!(get(&span, 5), vec![b"GET /x".to_vec()]);
        assert_eq!(get(&span, 6)[0][0], 2);
        assert_eq!(get(&span, 7), vec![1_000_000_000u64.to_le_bytes().to_vec()]);
        assert_eq!(get(&span, 8), vec![1_500_000_000u64.to_le_bytes().to_vec()]);
        assert_eq!(
            get(&span, 9),
            vec![
                b"\x0a\x01s\x12\x03\x0a\x01v".to_vec(),
                b"\x0a\x01e\x12\x00".to_vec(),
                [
                    b"\x0a\x01i\x12\x0b\x18".as_slice(),
                    &(-5i64 as u64).to_le_bytes()[..0]
                ]
                .concat()
                .into_iter()
                .chain(varint_bytes(-5i64 as u64))
                .collect(),
                [b"\x0a\x01d\x12\x09\x21".as_slice(), &0.5f64.to_le_bytes()].concat(),
                b"\x0a\x01b\x12\x02\x10\x01".to_vec(),
            ]
        );
        let status = fields(&get(&span, 15)[0]);
        assert_eq!(get(&status, 2), vec![b"upstream error: 502".to_vec()]);
        assert_eq!(get(&status, 3)[0][0], 2);
    }

    fn hex(s: &str) -> Vec<u8> {
        (0..s.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&s[i..i + 2], 16).unwrap())
            .collect()
    }

    fn varint_bytes(mut n: u64) -> Vec<u8> {
        let mut out = Vec::new();
        loop {
            let b = (n & 0x7f) as u8;
            n >>= 7;
            if n == 0 {
                out.push(b);
                return out;
            }
            out.push(b | 0x80);
        }
    }
}
