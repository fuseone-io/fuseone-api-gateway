// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Request path normalization, as nginx parses a "complex" URI (with
//! `merge_slashes on`) and APISIX 3.21 then uses it:
//!
//! - routes are matched, and `$uri` read, on the normalized path: `%XX`
//!   decoded, `.` and `..` segments resolved, repeated slashes merged;
//! - the upstream gets the path the client sent, unless normalizing did more
//!   than decode and merge slashes (a dot segment resolved): then it gets the
//!   normalized path, escaped as nginx's proxy_pass escapes it;
//! - a path that cannot be normalized (bad `%` escape, `%00`, `..` above the
//!   root) is a 400.
//!
//! Without this, `/public/../admin` would match a `/public/*` route and
//! reach `/admin` upstream past the plugins of `/admin`'s route.
//! Matching stays case-sensitive: `/HEALTH` is not `/health`.

/// A normalized request path.
#[derive(Debug, Clone, PartialEq)]
pub struct Path {
    /// Decoded and resolved (nginx's `$uri`); bytes that are not UTF-8 are
    /// replaced.
    pub uri: String,
    /// What to send upstream instead of the client's path, when it differs.
    pub forward: Option<String>,
}

#[derive(Clone, Copy, PartialEq)]
enum State {
    Usual,
    Slash,
    Dot,
    DotDot,
}

/// Goes back over `/..` (the last 3 bytes of `out`) and the segment before
/// it; `None` above the root.
fn up(out: &mut Vec<u8>) -> Option<()> {
    let mut u = out.len().checked_sub(4)?;
    loop {
        if out[u] == b'/' {
            out.truncate(u + 1);
            return Some(());
        }
        u = u.checked_sub(1)?;
    }
}

fn hex(c: u8) -> Option<u8> {
    match c {
        b'0'..=b'9' => Some(c - b'0'),
        b'a'..=b'f' => Some(c - b'a' + 10),
        b'A'..=b'F' => Some(c - b'A' + 10),
        _ => None,
    }
}

/// nginx's `$uri` of a path (no query): `None` for a bad request.
fn parse(raw: &str) -> Option<Vec<u8>> {
    let raw = raw.as_bytes();
    let mut out: Vec<u8> = Vec::with_capacity(raw.len());
    let mut state = State::Usual;
    let mut i = 0;
    while i < raw.len() {
        let mut ch = raw[i];
        i += 1;
        if ch == b'%' {
            let h = hex(*raw.get(i)?)?;
            let l = hex(*raw.get(i + 1)?)?;
            i += 2;
            ch = (h << 4) | l;
            match ch {
                0 => return None,
                // literal, never structural
                b'%' | b'#' | b'?' => {
                    out.push(ch);
                    state = State::Usual;
                    continue;
                }
                _ => {}
            }
        } else if ch == b'#' {
            break;
        }
        state = match (state, ch) {
            (State::Slash, b'/') => State::Slash,
            (State::Dot, b'/') => {
                out.pop();
                State::Slash
            }
            (State::DotDot, b'/') => {
                up(&mut out)?;
                State::Slash
            }
            (_, b'/') => {
                out.push(b'/');
                State::Slash
            }
            (State::Slash, b'.') => {
                out.push(b'.');
                State::Dot
            }
            (State::Dot, b'.') => {
                out.push(b'.');
                State::DotDot
            }
            (_, c) => {
                out.push(c);
                State::Usual
            }
        };
    }
    match state {
        State::Dot => {
            out.pop();
        }
        State::DotDot => up(&mut out)?,
        _ => {}
    }
    Some(out)
}

/// `%XX` decoded, nothing else (APISIX's check of what nginx did).
fn decode(raw: &str) -> Vec<u8> {
    let raw = raw.as_bytes();
    let mut out = Vec::with_capacity(raw.len());
    let mut i = 0;
    while i < raw.len() {
        if raw[i] == b'%' {
            if let (Some(h), Some(l)) = (
                raw.get(i + 1).copied().and_then(hex),
                raw.get(i + 2).copied().and_then(hex),
            ) {
                out.push((h << 4) | l);
                i += 3;
                continue;
            }
        }
        out.push(raw[i]);
        i += 1;
    }
    out
}

fn merge_slashes(b: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(b.len());
    for &c in b {
        if !(c == b'/' && out.last() == Some(&b'/')) {
            out.push(c);
        }
    }
    out
}

/// nginx's `ngx_escape_uri` (`NGX_ESCAPE_URI`), as proxy_pass escapes a
/// changed URI: control characters, space, `#`, `%`, `?`, DEL and non-ASCII
/// bytes.
pub fn escape_uri(s: &str) -> String {
    escape(s.as_bytes())
}

fn escape(b: &[u8]) -> String {
    let mut out = String::with_capacity(b.len());
    for &c in b {
        if c <= 0x20 || c >= 0x7f || matches!(c, b'#' | b'%' | b'?') {
            out.push_str(&format!("%{c:02X}"));
        } else {
            out.push(c as char);
        }
    }
    out
}

/// Normalizes a request path (without its query); `None` for a bad request.
pub fn normalize(raw: &str) -> Option<Path> {
    // the common case: nothing to decode, resolve or merge
    let simple = raw.starts_with('/')
        && !raw.contains(['%', '#'])
        && !raw.contains("//")
        && !raw.contains("/.");
    if simple {
        return Some(Path {
            uri: raw.to_string(),
            forward: None,
        });
    }
    let uri = parse(raw)?;
    let decoded = decode(raw);
    let forward = (decoded != uri && merge_slashes(&decoded) != uri).then(|| escape(&uri));
    Some(Path {
        uri: String::from_utf8_lossy(&uri).into_owned(),
        forward,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn n(raw: &str) -> Option<(String, Option<String>)> {
        normalize(raw).map(|p| (p.uri, p.forward))
    }

    fn same(raw: &str, uri: &str) {
        assert_eq!(n(raw), Some((uri.to_string(), None)), "{raw}");
    }

    fn resolved(raw: &str, uri: &str, forward: &str) {
        assert_eq!(
            n(raw),
            Some((uri.to_string(), Some(forward.to_string()))),
            "{raw}"
        );
    }

    #[test]
    fn plain_paths_are_kept() {
        same("/", "/");
        same("/api/users", "/api/users");
        same("/HEALTH", "/HEALTH");
        same("/a/b.json", "/a/b.json");
        same("/a/..b/c.", "/a/..b/c.");
        same("/a;x", "/a;x");
    }

    #[test]
    fn decoding_and_merging_keep_the_client_path_upstream() {
        same("/a%2Fb", "/a/b");
        same("/%61dmin", "/admin");
        same("/probe//public/x", "/probe/public/x");
        same("/%7Euser/a+b", "/~user/a+b");
        same("/a%20b", "/a b");
    }

    #[test]
    fn dot_segments_are_resolved_and_forwarded() {
        // measured against APISIX 3.21 (bench/conformance.py has them too)
        resolved("/probe/public/../admin", "/probe/admin", "/probe/admin");
        resolved("/probe/public/%2e%2e/admin", "/probe/admin", "/probe/admin");
        resolved(
            "/probe/public/%2E%2E%2Fadmin",
            "/probe/admin",
            "/probe/admin",
        );
        resolved("/probe/public/..%2fadmin", "/probe/admin", "/probe/admin");
        resolved("/probe/x/..//a", "/probe/a", "/probe/a");
        resolved("/probe/./a", "/probe/a", "/probe/a");
        resolved("/probe/a/.", "/probe/a/", "/probe/a/");
        resolved("/probe/a/..", "/probe/", "/probe/");
        resolved("/probe/%2e/a", "/probe/a", "/probe/a");
        resolved("/probe/a%2F..%2Fb", "/probe/b", "/probe/b");
        resolved("/probe/a/%2E%2e", "/probe/", "/probe/");
        resolved("/probe//a/./b", "/probe/a/b", "/probe/a/b");
    }

    #[test]
    fn resolved_paths_are_escaped_as_proxy_pass_does() {
        resolved(
            "/probe/x/../a%20b%3Fc%25d%23e%2Bf",
            "/probe/a b?c%d#e+f",
            "/probe/a%20b%3Fc%25d%23e+f",
        );
        resolved(
            "/probe/x/../%C3%A9%01",
            "/probe/\u{e9}\u{1}",
            "/probe/%C3%A9%01",
        );
    }

    #[test]
    fn decoded_percent_hash_and_question_mark_are_not_structural() {
        same("/a%3F/b", "/a?/b");
        same("/a%25%32%65", "/a%2e");
        same("/a%23b", "/a#b");
    }

    #[test]
    fn bad_requests() {
        for raw in [
            "/..",
            "/a/../..",
            "/x/../../y",
            "/%2e%2e",
            "/a/%zz",
            "/a/%00",
            "/a/%2",
            "/a%",
        ] {
            assert_eq!(n(raw), None, "{raw}");
        }
    }
}
