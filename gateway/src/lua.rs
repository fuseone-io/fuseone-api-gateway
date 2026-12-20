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
}
