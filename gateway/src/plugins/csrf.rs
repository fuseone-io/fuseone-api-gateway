//! `csrf`: double-submit cookie. Every response sets a signed token cookie;
//! unsafe methods must echo it in a header. Tokens are compatible with
//! APISIX's, both ways.

use super::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
    ResponseHeader,
};
use base64::engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig};
use base64::engine::DecodePaddingMode;
use base64::Engine;
use log::warn;
use serde::Deserialize;
use serde_json::Value;
use std::time::{SystemTime, UNIX_EPOCH};

const NAME: &str = "csrf";
const SAFE_METHODS: [&str; 3] = ["GET", "HEAD", "OPTIONS"];

/// `ngx.decode_base64`: padding optional.
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &base64::alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

fn default_expires() -> i64 {
    7200
}
fn default_name() -> String {
    "apisix-csrf-token".into()
}

#[derive(Deserialize)]
struct Conf {
    key: String,
    #[serde(default = "default_expires")]
    expires: i64,
    #[serde(default = "default_name")]
    name: String,
}

#[derive(Debug)]
pub struct Csrf {
    key: String,
    expires: i64,
    name: String,
}

pub(crate) fn now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs())
}

/// Lua's `tostring` of a number (`%.14g`), which APISIX signs.
fn lua_number(x: f64) -> String {
    if x == 0.0 {
        return "0".into();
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

/// nginx's `ngx.cookie_time`: two-digit years up to 2037.
fn cookie_time(secs: u64) -> String {
    const DAYS: [&str; 7] = ["Thu", "Fri", "Sat", "Sun", "Mon", "Tue", "Wed"];
    const MONTHS: [&str; 12] = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ];
    let days = secs / 86400;
    let rem = secs % 86400;
    // civil-from-days (Howard Hinnant)
    let z = days as i64 + 719468;
    let era = z.div_euclid(146097);
    let doe = z - era * 146097;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = yoe + era * 400 + i64::from(month <= 2);
    let year = if year > 2037 {
        year.to_string()
    } else {
        format!("{:02}", year % 100)
    };
    format!(
        "{}, {:02}-{}-{} {:02}:{:02}:{:02} GMT",
        DAYS[(days % 7) as usize],
        day,
        MONTHS[(month - 1) as usize],
        year,
        rem / 3600,
        rem % 3600 / 60,
        rem % 60
    )
}

fn sha256_hex(s: &str) -> String {
    openssl::sha::sha256(s.as_bytes())
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

/// A token field as Lua's `tostring` prints it in the signature.
fn lua_field(v: &Value) -> Option<String> {
    match v {
        Value::Number(n) => n.as_f64().map(lua_number),
        Value::String(s) => Some(s.clone()),
        _ => None,
    }
}

impl Csrf {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.name.is_empty() {
            return Err(invalid(NAME, "name must not be empty"));
        }
        Ok(Csrf {
            key: c.key,
            expires: c.expires,
            name: c.name,
        })
    }

    fn sign(&self, random: &str, expires: &str) -> String {
        sha256_hex(&format!(
            "{{expires:{expires},random:{random},key:{}}}",
            self.key
        ))
    }

    fn token(&self, random: f64, expires: u64) -> String {
        let random = lua_number(random);
        let expires = expires.to_string();
        let sign = self.sign(&random, &expires);
        BASE64.encode(format!(
            r#"{{"random":{random},"expires":{expires},"sign":"{sign}"}}"#
        ))
    }

    fn verify(&self, token: &str, now: u64) -> bool {
        let Some(t) = BASE64
            .decode(token)
            .ok()
            .and_then(|b| serde_json::from_slice::<Value>(&b).ok())
            .filter(Value::is_object)
        else {
            return false;
        };
        let Some(random) = lua_field(&t["random"]) else {
            return false;
        };
        // tonumber(): a number, or a string holding one
        let expires = match &t["expires"] {
            Value::Number(n) => n.as_f64(),
            Value::String(s) => s.trim().parse::<f64>().ok(),
            _ => None,
        };
        let Some(expires) = expires.filter(|e| e.is_finite()) else {
            return false;
        };
        if self.expires > 0 && now as f64 - expires > self.expires as f64 {
            return false;
        }
        let sign = self.sign(&random, &lua_number(expires));
        t["sign"].as_str() == Some(sign.as_str())
    }
}

impl Plugin for Csrf {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2980
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if SAFE_METHODS.contains(&req.method) {
            return Outcome::Continue;
        }
        let reject = |msg| Outcome::Reply(Reply::error(401, msg));
        let header = match req.header(&self.name) {
            Some(h) if !h.is_empty() => h,
            _ => return reject("no csrf token in headers"),
        };
        let cookie_var = format!("cookie_{}", self.name);
        let Some(cookie) = crate::vars::get(&cookie_var, req, ctx) else {
            return reject("no csrf cookie");
        };
        if header != cookie {
            return reject("csrf token mismatch");
        }
        if !self.verify(&cookie, now()) {
            return reject("Failed to verify the csrf token signature");
        }
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        _: &RequestInfo,
        resp: &mut ResponseHeader,
        _: &mut PluginCtx,
    ) -> Option<usize> {
        let now = now();
        let token = self.token(rand::random::<f64>(), now);
        let expires = cookie_time(now.saturating_add_signed(self.expires));
        let cookie = format!(
            "{}={token};path=/;SameSite=Lax;Expires={expires}",
            self.name
        );
        if let Err(e) = resp.append_header("set-cookie", cookie) {
            warn!("{NAME}: cannot set the token cookie: {e}");
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::ResponseHeader;
    use base64::Engine;
    use serde_json::json;

    fn csrf() -> Csrf {
        Csrf::from_conf(&json!({"key": "secret", "expires": 100, "name": "tok"})).unwrap()
    }

    fn b64(s: &str) -> String {
        base64::engine::general_purpose::STANDARD.encode(s)
    }

    fn check(p: &Csrf, req: Req) -> Result<(), (u16, String)> {
        match p.access(
            &req.info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        ) {
            Outcome::Continue => Ok(()),
            Outcome::Reply(r) => Err((r.status, r.body)),
        }
    }

    fn post(token_header: Option<&str>, cookie: Option<&str>) -> Req {
        let mut r = Req::get("/").method("POST");
        if let Some(t) = token_header {
            r = r.header("tok", t);
        }
        if let Some(c) = cookie {
            r = r.header("cookie", &format!("other=1; tok={c}"));
        }
        r
    }

    #[test]
    fn lua_formats_numbers_with_14_significant_digits() {
        assert_eq!(lua_number(0.5), "0.5");
        assert_eq!(lua_number(0.123_456_789_012_345_67), "0.12345678901235");
        assert_eq!(lua_number(1734700000.0), "1734700000");
        assert_eq!(lua_number(0.00001234), "1.234e-05");
        assert_eq!(lua_number(1e15), "1e+15");
        assert_eq!(lua_number(0.0), "0");
    }

    #[test]
    fn nginx_cookie_time() {
        assert_eq!(cookie_time(0), "Thu, 01-Jan-70 00:00:00 GMT");
        assert_eq!(cookie_time(1797724800), "Sun, 20-Dec-26 00:00:00 GMT");
        // after 2037 the year has four digits
        assert_eq!(cookie_time(2240611200), "Tue, 01-Jan-2041 00:00:00 GMT");
    }

    #[test]
    fn safe_methods_need_no_token() {
        for m in ["GET", "HEAD", "OPTIONS"] {
            assert_eq!(check(&csrf(), Req::get("/").method(m)), Ok(()));
        }
    }

    #[test]
    fn unsafe_methods_need_matching_signed_tokens() {
        let p = csrf();
        let good = p.token(0.25, now());
        let err = |msg: &str| Err((401, format!("{{\"error_msg\":\"{msg}\"}}\n")));
        assert_eq!(
            check(&p, post(None, Some(&good))),
            err("no csrf token in headers")
        );
        assert_eq!(
            check(&p, post(Some(""), Some(&good))),
            err("no csrf token in headers")
        );
        assert_eq!(check(&p, post(Some(&good), None)), err("no csrf cookie"));
        assert_eq!(
            check(&p, post(Some("x"), Some(&good))),
            err("csrf token mismatch")
        );
        assert_eq!(check(&p, post(Some(&good), Some(&good))), Ok(()));

        let forged = b64(r#"{"random":0.25,"expires":1,"sign":"00"}"#);
        assert_eq!(
            check(&p, post(Some(&forged), Some(&forged))),
            err("Failed to verify the csrf token signature")
        );
    }

    #[test]
    fn accepts_tokens_signed_by_apisix() {
        // APISIX signs tostring() of the decoded numbers
        let p = csrf();
        let now = 1797724800;
        let sign = sha256_hex(&format!(
            "{{expires:{now},random:0.12345678901235,key:secret}}"
        ));
        let token = b64(&format!(
            r#"{{"sign":"{sign}","expires":{now},"random":0.12345678901235}}"#
        ));
        assert!(p.verify(&token, now + 100));
        assert!(!p.verify(&token, now + 101), "expired");
        // a string random is signed as is
        let sign = sha256_hex(&format!("{{expires:{now},random:abc,key:secret}}"));
        let token = b64(&format!(
            r#"{{"random":"abc","expires":"{now}","sign":"{sign}"}}"#
        ));
        assert!(p.verify(&token, now));
        assert!(!p.verify("%%%", now));
        assert!(!p.verify(&b64("[1]"), now));
    }

    #[test]
    fn expires_zero_never_expires() {
        let p = Csrf::from_conf(&json!({"key": "k", "expires": 0})).unwrap();
        assert!(p.verify(&p.token(0.5, 1), 1 << 40));
    }

    #[test]
    fn every_response_sets_a_fresh_token_cookie() {
        let p = csrf();
        assert!(p.on_response());
        let mut resp = ResponseHeader::build(401, None).unwrap();
        resp.append_header("set-cookie", "a=1").unwrap();
        let none = p.header_filter(&Req::get("/").info(), &mut resp, &mut PluginCtx::default());
        assert_eq!(none, None);
        let cookies: Vec<_> = resp
            .headers
            .get_all("set-cookie")
            .iter()
            .map(|v| v.to_str().unwrap().to_string())
            .collect();
        assert_eq!(cookies[0], "a=1");
        let (token, attrs) = cookies[1]
            .strip_prefix("tok=")
            .unwrap()
            .split_once(';')
            .unwrap();
        assert!(attrs.starts_with("path=/;SameSite=Lax;Expires="));
        assert!(attrs.ends_with(" GMT"));
        assert!(p.verify(token, now()));
    }

    #[test]
    fn invalid_configurations() {
        assert!(Csrf::from_conf(&json!({})).is_err());
        assert!(Csrf::from_conf(&json!({"key": "k", "expires": "x"})).is_err());
        let p = Csrf::from_conf(&json!({"key": "k"})).unwrap();
        assert_eq!((p.name.as_str(), p.expires), ("apisix-csrf-token", 7200));
    }
}
