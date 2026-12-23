// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! How Lua (LuaJIT) prints values, for messages and signatures that must be
//! byte-for-byte what APISIX produces.

/// `tostring` of a number (`%.14g`).
pub fn lua_number(x: f64) -> String {
    if x == 0.0 {
        return if x.is_sign_negative() { "-0" } else { "0" }.into();
    }
    if !x.is_finite() {
        return if x.is_nan() {
            "nan".into()
        } else if x > 0.0 {
            "inf".into()
        } else {
            "-inf".into()
        };
    }
    let sci = format!("{x:.13e}");
    let (mantissa, exp) = sci.split_once('e').expect("exponent");
    let exp: i32 = exp.parse().expect("exponent");
    let trim = |s: &str| {
        if s.contains('.') {
            s.trim_end_matches('0').trim_end_matches('.').to_string()
        } else {
            s.to_string()
        }
    };
    if !(-4..14).contains(&exp) {
        let sign = if exp < 0 { '-' } else { '+' };
        format!("{}e{sign}{:02}", trim(mantissa), exp.abs())
    } else {
        trim(&format!("{x:.*}", (13 - exp) as usize))
    }
}

/// `string.format("%q", s)`, as LuaJIT writes it: control characters as
/// decimal escapes (three digits before a digit), a newline as a backslash
/// and a newline.
pub fn lua_quote(s: &str) -> String {
    let mut quoted = String::with_capacity(s.len() + 2);
    quoted.push('"');
    for (i, c) in s.char_indices() {
        match c {
            '"' => quoted.push_str("\\\""),
            '\\' => quoted.push_str("\\\\"),
            '\n' => quoted.push_str("\\\n"),
            c if (c as u32) < 32 || c as u32 == 127 => {
                let next_digit = s[i + 1..].starts_with(|n: char| n.is_ascii_digit());
                if next_digit {
                    quoted.push_str(&format!("\\{:03}", c as u32));
                } else {
                    quoted.push_str(&format!("\\{}", c as u32));
                }
            }
            c => quoted.push(c),
        }
    }
    quoted.push('"');
    quoted
}

/// The deepest nesting cjson decodes.
pub(crate) const CJSON_MAX_DEPTH: usize = 1000;

/// `cjson.encode` as APISIX sets cjson up (`patch.lua`): numbers as
/// `%.14g`, `/` not escaped, a decoded array kept an array even when empty
/// (a new empty Lua table, written `{}`, is an empty object here).
pub fn cjson_encode(v: &serde_json::Value) -> String {
    let mut out = String::new();
    encode_into(v, &mut out);
    out
}

fn encode_into(v: &serde_json::Value, out: &mut String) {
    use serde_json::Value;
    match v {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => out.push_str(&lua_number(n.as_f64().unwrap_or_default())),
        Value::String(s) => encode_string(s, out),
        Value::Array(a) => {
            out.push('[');
            for (i, item) in a.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                encode_into(item, out);
            }
            out.push(']');
        }
        Value::Object(m) => {
            out.push('{');
            for (i, (k, item)) in m.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                encode_string(k, out);
                out.push(':');
                encode_into(item, out);
            }
            out.push('}');
        }
    }
}

fn encode_string(s: &str, out: &mut String) {
    out.push('"');
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\t' => out.push_str("\\t"),
            '\r' => out.push_str("\\r"),
            '\u{8}' => out.push_str("\\b"),
            '\u{c}' => out.push_str("\\f"),
            c if (c as u32) < 0x20 || c as u32 == 0x7f => {
                out.push_str(&format!("\\u{:04x}", c as u32))
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

/// `cjson.decode` (cjson.safe): raw control characters in strings are
/// accepted and documents nest at most 1000 levels.
pub fn cjson_decode(text: &[u8]) -> Option<serde_json::Value> {
    if nesting(text) > CJSON_MAX_DEPTH {
        return None;
    }
    let text = escape_controls(text);
    let mut de = serde_json::Deserializer::from_slice(&text);
    de.disable_recursion_limit();
    let v: serde_json::Value = serde::Deserialize::deserialize(&mut de).ok()?;
    de.end().ok()?;
    Some(v)
}

/// The body with control characters inside strings escaped: cjson accepts
/// them raw, serde_json does not.
pub(crate) fn escape_controls(body: &[u8]) -> std::borrow::Cow<'_, [u8]> {
    if !body.iter().any(|b| *b < 0x20) {
        return body.into();
    }
    let mut out = Vec::with_capacity(body.len() + 16);
    let (mut in_string, mut escaped) = (false, false);
    for &b in body {
        if in_string {
            if escaped {
                escaped = false;
            } else if b == b'\\' {
                escaped = true;
            } else if b == b'"' {
                in_string = false;
            } else if b < 0x20 {
                out.extend_from_slice(format!("\\u{b:04x}").as_bytes());
                continue;
            }
        } else if b == b'"' {
            in_string = true;
        }
        out.push(b);
    }
    out.into()
}

/// The deepest nesting of arrays and objects in a JSON text (strings
/// skipped), counted to decide whether cjson would decode it.
pub(crate) fn nesting(data: &[u8]) -> usize {
    let (mut depth, mut max, mut in_string, mut escaped) = (0usize, 0usize, false, false);
    for &b in data {
        if in_string {
            match b {
                _ if escaped => escaped = false,
                b'\\' => escaped = true,
                b'"' => in_string = false,
                _ => {}
            }
            continue;
        }
        match b {
            b'"' => in_string = true,
            b'[' | b'{' => {
                depth += 1;
                max = max.max(depth);
            }
            b']' | b'}' => depth = depth.saturating_sub(1),
            _ => {}
        }
    }
    max
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numbers_have_14_significant_digits() {
        assert_eq!(lua_number(0.5), "0.5");
        assert_eq!(lua_number(0.123_456_789_012_345_67), "0.12345678901235");
        assert_eq!(lua_number(1734700000.0), "1734700000");
        assert_eq!(lua_number(0.00001234), "1.234e-05");
        assert_eq!(lua_number(1e15), "1e+15");
        assert_eq!(lua_number(-2.5), "-2.5");
        assert_eq!(lua_number(0.0), "0");
    }

    #[test]
    fn quoting() {
        assert_eq!(lua_quote(r"^\d+$"), r#""^\\d+$""#);
        assert_eq!(lua_quote("a\"b\nc\td1\u{1}x"), "\"a\\\"b\\\nc\\9d1\\1x\"");
        assert_eq!(lua_quote("\u{1}2"), "\"\\0012\"");
        assert_eq!(lua_quote("ação"), "\"ação\"");
        assert_eq!(lua_quote("\r\u{7f}"), "\"\\13\\127\"");
    }

    #[test]
    fn cjson_writes_as_lua_cjson() {
        use serde_json::json;
        assert_eq!(
            cjson_encode(
                &json!({"a/b": [1, 0.5, 1e15, -0.0, true, null], "e": [], "o": {},
                "s": "q\"\\\n\t\u{1}\u{7f}ç</"})
            ),
            r#"{"a/b":[1,0.5,1e+15,-0,true,null],"e":[],"o":{},"s":"q\"\\\n\t\u0001\u007fç</"}"#
        );
        assert_eq!(
            cjson_encode(&json!(12345678901234567u64)),
            "1.2345678901235e+16"
        );
        assert_eq!(cjson_encode(&json!("x")), r#""x""#);
    }

    #[test]
    fn cjson_reads_as_lua_cjson() {
        use serde_json::json;
        assert_eq!(
            cjson_decode(b"{\"a\":\"t\tb\"}"),
            Some(json!({"a": "t\tb"}))
        );
        assert_eq!(cjson_decode(b" 5 "), Some(json!(5)));
        assert_eq!(cjson_decode(b"nope"), None);
        assert_eq!(cjson_decode(b""), None);
        let deep = |n: usize| format!("{}{}", "[".repeat(n), "]".repeat(n));
        assert!(cjson_decode(deep(1000).as_bytes()).is_some());
        assert!(cjson_decode(deep(1001).as_bytes()).is_none());
    }
}

/// `ngx.decode_base64`: the standard alphabet, padding optional, trailing
/// bits ignored (nginx's decoder does not check them).
pub fn decode_base64(s: &str) -> Option<Vec<u8>> {
    use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
    use base64::Engine;
    const NGX: GeneralPurpose = GeneralPurpose::new(
        &base64::alphabet::STANDARD,
        GeneralPurposeConfig::new()
            .with_decode_padding_mode(DecodePaddingMode::Indifferent)
            .with_decode_allow_trailing_bits(true),
    );
    NGX.decode(s).ok()
}

#[cfg(test)]
mod base64_tests {
    #[test]
    fn decode_base64_is_ngx_decode_base64() {
        use super::decode_base64 as d;
        assert_eq!(d("YWI="), Some(b"ab".to_vec()));
        assert_eq!(d("YWI"), Some(b"ab".to_vec()));
        assert_eq!(d("YWJ="), Some(b"ab".to_vec()));
        assert_eq!(d(""), Some(Vec::new()));
        assert_eq!(d("YW I="), None);
        assert_eq!(d("YWI=YWI="), None);
        assert_eq!(d("Y"), None);
    }
}
