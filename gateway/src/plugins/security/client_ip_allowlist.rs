// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `client-ip-allowlist`: the source IPs each OAuth2 client may call from.
//!
//! ```text
//! client_id  ->  10.0.0.1, 200.10.0.0/24, 2001:db8::/32
//! ```
//!
//! The same client crosses the gateway twice, with its id in a different
//! place each time, so `client_id_source` picks where to read it:
//! - `oauth` (default): the client id oidc-jwt read from the token it
//!   validated (variable `ctx_oauth_client_id`);
//! - `consumer`: the consumer an auth plugin of the route identified;
//! - `var`: any variable (`client_id_var`), as an earlier plugin set it;
//! - `token_request`: the token request itself, on the route of an
//!   authorization server's token endpoint (Keycloak's `/token`). The id is
//!   read from `Authorization: Basic`, the form's `client_id` and the `iss`
//!   and `sub` of a `client_assertion`. Anything that could be read as
//!   another client by the server is refused (see [`token_request`]).
//!
//! The address is the client's as the gateway sees it (`remote_addr`, after
//! real-ip). An IPv4-mapped address (`::ffff:10.0.0.1`) matches IPv4 rules.

use crate::ipmatch::IpMatcher;
use crate::metrics::metrics;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::Engine;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::HashMap;

const NAME: &str = "client-ip-allowlist";

/// The variable oidc-jwt sets to the client id of the token it validated.
pub const OAUTH_CLIENT_ID_VAR: &str = "oauth_client_id";

#[derive(Debug, Clone, Copy, PartialEq, Deserialize, Serialize, JsonSchema)]
#[serde(rename_all = "snake_case")]
enum Source {
    Oauth,
    Consumer,
    Var,
    TokenRequest,
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(untagged)]
enum Ips {
    One(String),
    Many(Vec<String>),
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct RuleConf {
    client_id: String,
    ips: Ips,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct Conf {
    #[serde(default = "default_source")]
    client_id_source: Source,
    client_id_var: Option<String>,
    rules: Vec<RuleConf>,
    #[serde(default)]
    unknown_client_action: Unknown,
    rejected_code: Option<u16>,
    max_body_size: Option<usize>,
}

fn default_source() -> Source {
    Source::Oauth
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Deserialize, Serialize, JsonSchema)]
#[serde(rename_all = "snake_case")]
enum Unknown {
    #[default]
    Deny,
    Allow,
}

#[derive(Debug)]
pub struct ClientIpAllowlist {
    source: Source,
    var: String,
    rules: HashMap<String, IpMatcher>,
    unknown: Unknown,
    code: u16,
    max_body: usize,
}

/// Why a request was refused: its error key, status and metric outcome.
#[derive(Debug, Clone, Copy, PartialEq)]
pub(crate) enum Refusal {
    Forbidden,
    UnknownClient,
    Mismatch,
    NoClientId,
    UnsupportedGrant,
    InvalidRequest,
    TooLarge,
}

impl Refusal {
    fn key(self) -> &'static str {
        match self {
            Refusal::Forbidden => "CLIENT_IP_ALLOWLIST_FORBIDDEN",
            Refusal::UnknownClient => "CLIENT_IP_ALLOWLIST_UNKNOWN_CLIENT",
            Refusal::Mismatch => "CLIENT_IP_ALLOWLIST_CLIENT_ID_MISMATCH",
            Refusal::NoClientId => "CLIENT_IP_ALLOWLIST_NO_CLIENT_ID",
            Refusal::UnsupportedGrant => "CLIENT_IP_ALLOWLIST_UNSUPPORTED_GRANT",
            Refusal::InvalidRequest => "CLIENT_IP_ALLOWLIST_INVALID_REQUEST",
            Refusal::TooLarge => "CLIENT_IP_ALLOWLIST_BODY_TOO_LARGE",
        }
    }

    fn outcome(self) -> &'static str {
        match self {
            Refusal::Forbidden => "forbidden",
            Refusal::UnknownClient => "unknown_client",
            Refusal::Mismatch => "mismatch",
            Refusal::NoClientId => "no_client_id",
            Refusal::UnsupportedGrant => "unsupported_grant",
            Refusal::InvalidRequest => "invalid_request",
            Refusal::TooLarge => "too_large",
        }
    }

    fn message(self) -> &'static str {
        match self {
            Refusal::Forbidden => "Your IP address is not allowed for this client",
            Refusal::UnknownClient => "Unknown client",
            Refusal::Mismatch => "The request names more than one client",
            Refusal::NoClientId => "The client could not be identified",
            Refusal::UnsupportedGrant => "Unsupported grant_type",
            Refusal::InvalidRequest => "Invalid token request",
            Refusal::TooLarge => "Request body too large",
        }
    }

    fn status(self, code: u16) -> u16 {
        match self {
            Refusal::Forbidden | Refusal::UnknownClient | Refusal::Mismatch => code,
            Refusal::NoClientId => 401,
            Refusal::UnsupportedGrant | Refusal::InvalidRequest => 400,
            Refusal::TooLarge => 413,
        }
    }
}

/// The entries of `ips`: a list, or one string separated by commas,
/// semicolons or white space.
fn entries(ips: Ips) -> Vec<String> {
    let split = |s: &str| -> Vec<String> {
        s.split(|c: char| c == ',' || c == ';' || c.is_whitespace())
            .filter(|e| !e.is_empty())
            .map(str::to_string)
            .collect()
    };
    match ips {
        Ips::One(s) => split(&s),
        Ips::Many(list) => list.iter().flat_map(|s| split(s)).collect(),
    }
}

impl ClientIpAllowlist {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let var = match (c.client_id_source, c.client_id_var) {
            (Source::Var, Some(v)) if !v.trim().is_empty() => {
                v.trim().trim_start_matches('$').to_string()
            }
            (Source::Var, _) => {
                return Err(invalid(NAME, "client_id_source var needs client_id_var"))
            }
            (_, Some(_)) => {
                return Err(invalid(
                    NAME,
                    "client_id_var is only for client_id_source var",
                ))
            }
            (_, None) => String::new(),
        };
        if c.max_body_size.is_some() && c.client_id_source != Source::TokenRequest {
            return Err(invalid(
                NAME,
                "max_body_size is only for client_id_source token_request",
            ));
        }
        let max_body = c.max_body_size.unwrap_or(16 * 1024);
        if !(1..=1 << 20).contains(&max_body) {
            return Err(invalid(NAME, "max_body_size must be 1 to 1048576"));
        }
        let code = c.rejected_code.unwrap_or(403);
        if !(400..=599).contains(&code) {
            return Err(invalid(NAME, "rejected_code must be 400 to 599"));
        }
        // Repeated clients add up their addresses. A client with no address
        // is denied everything, never let through.
        let mut lists: HashMap<String, Vec<String>> = HashMap::new();
        for rule in c.rules {
            // Trimmed against copy and paste; requests are never trimmed.
            let id = rule.client_id.trim();
            if id.is_empty() {
                return Err(invalid(NAME, "rules: client_id must not be empty"));
            }
            lists
                .entry(id.to_string())
                .or_default()
                .extend(entries(rule.ips));
        }
        let mut rules = HashMap::with_capacity(lists.len());
        for (id, ips) in lists {
            let m = IpMatcher::new(&ips).map_err(|e| invalid(NAME, format!("rules: {id}: {e}")))?;
            rules.insert(id, m);
        }
        Ok(ClientIpAllowlist {
            source: c.client_id_source,
            var,
            rules,
            unknown: c.unknown_client_action,
            code,
            max_body,
        })
    }

    /// The client id of the request, or why there is none.
    fn client_id(&self, req: &RequestInfo, ctx: &PluginCtx) -> Result<String, (Refusal, String)> {
        let none = || (Refusal::NoClientId, "no client id".to_string());
        let found = match self.source {
            Source::Oauth => crate::vars::get(&format!("ctx_{OAUTH_CLIENT_ID_VAR}"), req, ctx),
            Source::Consumer => ctx.consumer_name().map(std::borrow::Cow::Borrowed),
            Source::Var => crate::vars::get(&self.var, req, ctx),
            Source::TokenRequest => {
                let body = match &ctx.request_body {
                    Some(b) if !b.complete || b.data.len() > self.max_body => {
                        return Err((Refusal::TooLarge, "body over max_body_size".into()))
                    }
                    Some(b) => &b.data[..],
                    None => &[][..],
                };
                return token_request(req, body);
            }
        };
        found
            .filter(|v| !v.is_empty())
            .map(|v| v.into_owned())
            .ok_or_else(none)
    }

    fn check(&self, req: &RequestInfo, ctx: &mut PluginCtx) -> Result<&'static str, Refusal> {
        let ip = ctx.client_ip(req).to_string();
        let id = match self.client_id(req, ctx) {
            Ok(id) => id,
            Err((refusal, reason)) => {
                log::warn!(target: "fuseone_gw::client_ip_allowlist",
                    "{}", serde_json::json!({"route": req.route_id, "error_key": refusal.key(),
                                             "reason": reason, "client_ip": ip}));
                return Err(refusal);
            }
        };
        ctx.vars
            .push(("client_ip_allowlist_client_id".into(), id.clone()));
        ctx.vars
            .push(("client_ip_allowlist_client_ip".into(), ip.clone()));
        let verdict = match self.rules.get(&id) {
            Some(m) if m.matches(&ip) => Ok("ok"),
            Some(_) => Err(Refusal::Forbidden),
            None if self.unknown == Unknown::Allow => Ok("unknown_allowed"),
            None => Err(Refusal::UnknownClient),
        };
        if let Err(refusal) = verdict {
            log::warn!(target: "fuseone_gw::client_ip_allowlist",
                "{}", serde_json::json!({"route": req.route_id, "error_key": refusal.key(),
                                         "client_id": id, "client_ip": ip}));
        }
        verdict
    }
}

impl Plugin for ClientIpAllowlist {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // in the access phase, so after the auth plugins (rewrite) named
        // the client; before consumer-restriction (2400)
        2410
    }
    fn request_body_limit(&self) -> Option<usize> {
        (self.source == Source::TokenRequest).then_some(self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        // A CORS preflight carries no client and the server issues nothing.
        if self.source == Source::TokenRequest && req.method == "OPTIONS" {
            metrics()
                .client_ip_allowlist
                .with_label_values(&[req.route_id, "preflight"])
                .inc();
            return Outcome::Continue;
        }
        let result = self.check(req, ctx);
        let outcome = match result {
            Ok(o) => o,
            Err(r) => r.outcome(),
        };
        metrics()
            .client_ip_allowlist
            .with_label_values(&[req.route_id, outcome])
            .inc();
        match result {
            Ok(_) => Outcome::Continue,
            Err(r) => {
                let status = r.status(self.code);
                let body = serde_json::json!({"message": r.message(), "error_key": r.key()});
                Outcome::Reply(Reply {
                    status,
                    headers: vec![("content-type".into(), "application/json".into())],
                    body: format!("{body}\n"),
                })
            }
        }
    }
}

// ---- token_request ----

/// The grants in which the client is named by its client authentication,
/// which is what this plugin reads. Others are refused: with Keycloak's
/// `uma-ticket` the client is the Bearer's, and a form `client_id` of
/// another client would pass that client's rule.
const SUPPORTED_GRANTS: &[&str] = &[
    "client_credentials",
    "authorization_code",
    "refresh_token",
    "password",
    "urn:ietf:params:oauth:grant-type:token-exchange",
    "urn:ietf:params:oauth:grant-type:device_code",
    "urn:openid:params:grant-type:ciba",
];

/// Parameters that make a request ambiguous when sent in the query string.
const CLIENT_PARAMS: &[&str] = &[
    "client_id",
    "client_secret",
    "client_assertion",
    "client_assertion_type",
    "grant_type",
];

fn lenient(alphabet: &base64::alphabet::Alphabet) -> GeneralPurpose {
    GeneralPurpose::new(
        alphabet,
        GeneralPurposeConfig::new()
            .with_decode_padding_mode(DecodePaddingMode::Indifferent)
            .with_decode_allow_trailing_bits(true),
    )
}

/// application/x-www-form-urlencoded decoding: `+` is a space, `%` must
/// start two hex digits, and the result must be UTF-8.
fn form_decode(s: &[u8]) -> Option<String> {
    let mut out = Vec::with_capacity(s.len());
    let mut i = 0;
    while i < s.len() {
        match s[i] {
            b'+' => out.push(b' '),
            b'%' => {
                let hex = |c: Option<&u8>| c.and_then(|c| (*c as char).to_digit(16));
                let (h, l) = (hex(s.get(i + 1))?, hex(s.get(i + 2))?);
                out.push((h * 16 + l) as u8);
                i += 2;
            }
            c => out.push(c),
        }
        i += 1;
    }
    String::from_utf8(out).ok()
}

/// The `key=value` pairs of a form or query string, decoded.
fn pairs(s: &[u8]) -> Result<Vec<(String, String)>, String> {
    let mut out = Vec::new();
    for pair in s.split(|b| *b == b'&').filter(|p| !p.is_empty()) {
        let (k, v) = match pair.iter().position(|b| *b == b'=') {
            Some(eq) => (&pair[..eq], &pair[eq + 1..]),
            None => (pair, &b""[..]),
        };
        match (form_decode(k), form_decode(v)) {
            (Some(k), Some(v)) => out.push((k, v)),
            _ => return Err("invalid % escape".into()),
        }
    }
    Ok(out)
}

/// The claims of a JWT, its signature not checked: the server checks it
/// right after; here only the client it names matters.
fn jwt_claims(jwt: &str) -> Option<serde_json::Map<String, Value>> {
    let mut parts = jwt.splitn(3, '.');
    let (_, payload, _) = (parts.next()?, parts.next()?, parts.next()?);
    let raw = lenient(&base64::alphabet::URL_SAFE).decode(payload).ok()?;
    match serde_json::from_slice(&raw).ok()? {
        Value::Object(m) => Some(m),
        _ => None,
    }
}

/// The client id of a token request, refused when the server could read
/// the request as coming from another client:
/// - a client parameter in the query string, more than one Authorization
///   header, an unreadable Basic or `client_assertion`, a repeated
///   `client_id`, `client_assertion` or `grant_type`, or a bad `%` escape:
///   invalid request (400);
/// - a Basic client id with `%` or `+`: some Keycloak versions decode it
///   and some do not (13.0.1 does not), so the same header names two
///   clients;
/// - a grant outside [`SUPPORTED_GRANTS`], or none: unsupported grant
///   (400);
/// - Basic, form and assertion naming different clients: mismatch.
///
/// Values are compared exactly as sent: `" app-a "` is another client.
pub(crate) fn token_request(req: &RequestInfo, body: &[u8]) -> Result<String, (Refusal, String)> {
    let bad = |why: &str| (Refusal::InvalidRequest, why.to_string());
    if let Some(q) = req.query {
        let params = pairs(q.as_bytes()).map_err(|e| bad(&format!("query: {e}")))?;
        if let Some((k, _)) = params
            .iter()
            .find(|(k, _)| CLIENT_PARAMS.contains(&k.as_str()))
        {
            return Err(bad(&format!("parameter {k} in the query string")));
        }
    }
    let mut auths = req.headers.get_all("authorization").iter();
    let auth = auths.next();
    if auths.next().is_some() {
        return Err(bad("more than one Authorization header"));
    }
    let mut found: Vec<String> = Vec::with_capacity(2);
    let mut add = |v: Option<&str>| {
        if let Some(v) = v.filter(|v| !v.is_empty()) {
            if !found.iter().any(|f| f == v) {
                found.push(v.to_string());
            }
        }
    };
    if let Some(auth) = auth {
        let auth = auth.as_bytes();
        if auth.len() >= 6 && auth[..6].eq_ignore_ascii_case(b"basic ") {
            let decoded = lenient(&base64::alphabet::STANDARD)
                .decode(auth[6..].trim_ascii())
                .ok()
                .and_then(|d| String::from_utf8(d).ok())
                .ok_or_else(|| bad("Authorization Basic is not base64"))?;
            let (id, _) = decoded
                .split_once(':')
                .ok_or_else(|| bad("Authorization Basic without ':'"))?;
            if id.contains(['%', '+']) {
                return Err(bad("Basic client id with '%' or '+'"));
            }
            add(Some(id));
        }
    }
    let form = req
        .header("content-type")
        .map(|c| {
            c.trim()
                .to_ascii_lowercase()
                .starts_with("application/x-www-form-urlencoded")
        })
        .unwrap_or(false);
    let mut grant = None;
    if form && !body.is_empty() {
        let (mut id, mut assertion) = (None, None);
        for (k, v) in pairs(body).map_err(|e| bad(&format!("form: {e}")))? {
            let slot = match k.as_str() {
                "client_id" => &mut id,
                "client_assertion" => &mut assertion,
                "grant_type" => &mut grant,
                _ => continue,
            };
            if slot.is_some() {
                return Err(bad(&format!("{k} repeated in the form")));
            }
            *slot = Some(v);
        }
        add(id.as_deref());
        if let Some(a) = assertion.filter(|a| !a.is_empty()) {
            let claims = jwt_claims(&a).ok_or_else(|| bad("client_assertion is not a JWT"))?;
            add(claims.get("iss").and_then(Value::as_str));
            add(claims.get("sub").and_then(Value::as_str));
        }
    }
    match grant.as_deref() {
        Some(g) if SUPPORTED_GRANTS.contains(&g) => {}
        g => {
            return Err((
                Refusal::UnsupportedGrant,
                format!("grant_type not supported: {}", g.unwrap_or("none")),
            ))
        }
    }
    match found.len() {
        0 => Err((Refusal::NoClientId, "no client id".into())),
        1 => Ok(found.pop().unwrap_or_default()),
        _ => Err((
            Refusal::Mismatch,
            "Basic, form and assertion disagree".into(),
        )),
    }
}

#[cfg(test)]
#[path = "client_ip_allowlist_tests.rs"]
mod tests;
