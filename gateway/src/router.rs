// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Route matching with APISIX semantics (lua-resty-radixtree): exact URIs,
//! prefixes (`/foo*`), parameters (`/users/:id`, `/files/*path`); optional
//! hosts (with `*.example.com` wildcards), methods and priority. Exact URIs
//! win over the others; then the longest prefix (the URI up to its first `:`
//! or `*`) wins, and higher priority breaks ties. A URI with parameters must
//! match its pattern as a whole: `:name` is one segment, `*name` (or a `*`
//! that does not end the URI) anything; the captures are `uri_param_<name>`.

use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

static URI_PARAMS: AtomicBool = AtomicBool::new(false);

/// Whether `:name` segments are parameters (APISIX's router
/// `radixtree_uri_with_parameter`); set once at startup.
pub fn set_uri_params(on: bool) {
    URI_PARAMS.store(on, Ordering::Relaxed);
}

/// Whether `:name` segments are parameters, as routers are built now.
pub fn uri_params() -> bool {
    URI_PARAMS.load(Ordering::Relaxed)
}

/// How a router looks a URI up: a path that is exactly it, or one that
/// starts with its part before its first `:` when parameters are on (even
/// one after a `*`), else before its first `*` (its parameters then
/// decide).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UriKey<'a> {
    Exact(&'a str),
    Prefix(&'a str),
}

/// A URI's key; `params`: whether `:name` segments are parameters.
pub fn uri_key(uri: &str, params: bool) -> UriKey<'_> {
    match uri.find(':').filter(|_| params).or_else(|| uri.find('*')) {
        Some(pos) => UriKey::Prefix(&uri[..pos]),
        None => UriKey::Exact(uri),
    }
}

/// What the router needs to know about a route.
#[derive(Debug, Clone, Default)]
pub struct RouteSpec {
    pub index: usize,
    pub uris: Vec<String>,
    pub hosts: Vec<String>,
    pub methods: Vec<String>,
    pub priority: i64,
}

#[derive(Debug, Clone)]
struct Entry {
    index: usize,
    /// The route URI this entry stands for.
    uri: Arc<str>,
    hosts: Vec<HostPattern>,
    methods: Vec<String>,
    priority: i64,
}

#[derive(Debug, Clone, PartialEq)]
enum HostPattern {
    Exact(String),
    /// `*.example.com`, stored as `.example.com`
    Suffix(String),
}

impl HostPattern {
    fn parse(h: &str) -> Self {
        let h = h.to_ascii_lowercase();
        match h.strip_prefix('*') {
            Some(rest) => HostPattern::Suffix(rest.to_string()),
            None => HostPattern::Exact(h),
        }
    }

    fn matches(&self, host: &str) -> bool {
        match self {
            HostPattern::Exact(h) => h == host,
            HostPattern::Suffix(s) => host.len() > s.len() && host.ends_with(s.as_str()),
        }
    }
}

impl Entry {
    fn matches(&self, host: &str, method: &str) -> bool {
        (self.hosts.is_empty() || self.hosts.iter().any(|h| h.matches(host)))
            && (self.methods.is_empty() || self.methods.iter().any(|m| m == method))
    }
}

/// A URI with parameters: its pattern, and the names of its captures.
#[derive(Debug, Clone)]
struct Params {
    pattern: Option<regex::Regex>,
    names: Vec<String>,
    /// A URI ending in a `/*` segment, with no other capture: the path past
    /// this many bytes is its `:ext` (what the pattern would capture).
    rest: Option<usize>,
}

impl Params {
    /// lua-resty-radixtree's fetch_pat: segments starting with `:` or `*`
    /// become captures; the others are kept as they are (as regex).
    fn parse(uri: &str) -> Self {
        let mut items: Vec<&str> = uri.split('/').collect();
        while items.len() > 1 && items.last() == Some(&"") {
            items.pop();
        }
        let mut names = Vec::new();
        let parts: Vec<String> = items
            .iter()
            .map(|item| {
                if let Some(name) = item.strip_prefix(':') {
                    names.push(name.to_string());
                    "([^/]+)".to_string()
                } else if let Some(name) = item.strip_prefix('*') {
                    names.push(if name.is_empty() { ":ext" } else { name }.to_string());
                    // as in Lua, with its inner group (it takes a name's place)
                    r"((.|\n)*)".to_string()
                } else {
                    item.to_string()
                }
            })
            .collect();
        let mut pat = parts.join("/");
        if uri.ends_with('/') && uri.len() > 1 {
            pat.push('/');
        }
        let pattern = if names.is_empty() {
            None
        } else {
            match regex::Regex::new(&pat) {
                Ok(r) => Some(r),
                Err(e) => {
                    log::warn!("route uri {uri}: invalid pattern {pat}: {e}");
                    Some(regex::Regex::new("[^\\s\\S]").expect("never matches"))
                }
            }
        };
        Params {
            pattern,
            names,
            rest: None,
        }
    }

    /// The captures when the pattern matches the whole path (its leftmost
    /// match must be the path, as compare_param checks).
    fn captures(&self, path: &str) -> Option<Vec<(String, String)>> {
        let Some(re) = &self.pattern else {
            return Some(match self.rest {
                Some(at) => vec![(":ext".to_string(), path[at..].to_string())],
                None => Vec::new(),
            });
        };
        let caps = re.captures(path)?;
        let all = caps.get(0)?;
        if all.start() != 0 || all.end() != path.len() {
            return None;
        }
        // names take the groups in order, as in Lua (a `*`'s inner group
        // included)
        let out = (1..)
            .zip(&self.names)
            .filter_map(|(group, name)| {
                caps.get(group)
                    .map(|m| (name.clone(), m.as_str().to_string()))
            })
            .collect();
        Some(out)
    }
}

/// The route serving a request.
#[derive(Debug, Clone, PartialEq)]
pub struct Match {
    pub index: usize,
    /// The route URI that matched, as APISIX's matched `_path`: `/users/:id`,
    /// `/files/*`.
    pub uri: Arc<str>,
    /// What its parameters captured (`uri_param_<name>`).
    pub params: Vec<(String, String)>,
}

#[derive(Debug, Default)]
pub struct Router {
    exact: HashMap<String, Vec<Entry>>,
    /// (prefix, parameters, entry), longest prefix first, then highest
    /// priority.
    prefixes: Vec<(String, Params, Entry)>,
}

impl Router {
    pub fn new(routes: &[RouteSpec]) -> Self {
        Self::with_params(routes, URI_PARAMS.load(Ordering::Relaxed))
    }

    /// `params`: whether `:name` segments are parameters.
    pub fn with_params(routes: &[RouteSpec], params: bool) -> Self {
        let mut router = Router::default();
        for r in routes {
            let entry = Entry {
                index: r.index,
                uri: Arc::from(""),
                hosts: r.hosts.iter().map(|h| HostPattern::parse(h)).collect(),
                methods: r.methods.iter().map(|m| m.to_ascii_uppercase()).collect(),
                priority: r.priority,
            };
            for uri in &r.uris {
                let entry = Entry {
                    uri: Arc::from(uri.as_str()),
                    ..entry.clone()
                };
                match uri_key(uri, params) {
                    UriKey::Prefix(prefix) => {
                        let pos = prefix.len();
                        let params = if uri.as_bytes()[pos] == b'*' && pos + 1 == uri.len() {
                            // a `*` segment captures `:ext` (grpc-web reads
                            // it); `/files*` captures nothing
                            Params {
                                pattern: None,
                                names: Vec::new(),
                                rest: prefix.ends_with('/').then_some(pos),
                            }
                        } else {
                            Params::parse(uri)
                        };
                        router
                            .prefixes
                            .push((prefix.to_string(), params, entry.clone()));
                    }
                    UriKey::Exact(_) => {
                        router
                            .exact
                            .entry(uri.clone())
                            .or_default()
                            .push(entry.clone());
                    }
                }
            }
        }
        for entries in router.exact.values_mut() {
            entries.sort_by(|a, b| b.priority.cmp(&a.priority).then(a.index.cmp(&b.index)));
        }
        router.prefixes.sort_by(|(pa, _, a), (pb, _, b)| {
            pb.len()
                .cmp(&pa.len())
                .then(b.priority.cmp(&a.priority))
                .then(a.index.cmp(&b.index))
        });
        router
    }

    /// The route serving a request, skipping candidates `accept` refuses
    /// (routes whose `vars` or `remote_addrs` do not match).
    pub fn match_where(
        &self,
        host: &str,
        path: &str,
        method: &str,
        accept: impl Fn(usize) -> bool,
    ) -> Option<Match> {
        let ok = |e: &Entry| e.matches(host, method) && accept(e.index);
        if let Some(e) = self
            .exact
            .get(path)
            .and_then(|es| es.iter().find(|e| ok(e)))
        {
            return Some(Match {
                index: e.index,
                uri: e.uri.clone(),
                params: Vec::new(),
            });
        }
        self.prefixes.iter().find_map(|(prefix, params, e)| {
            if !path.starts_with(prefix.as_str()) || !ok(e) {
                return None;
            }
            params.captures(path).map(|params| Match {
                index: e.index,
                uri: e.uri.clone(),
                params,
            })
        })
    }

    /// Like [`Router::match_where`], the route's index only.
    pub fn find_where(
        &self,
        host: &str,
        path: &str,
        method: &str,
        accept: impl Fn(usize) -> bool,
    ) -> Option<usize> {
        self.match_where(host, path, method, accept)
            .map(|m| m.index)
    }

    /// Returns the index of the matching route.
    pub fn find(&self, host: &str, path: &str, method: &str) -> Option<usize> {
        self.find_where(host, path, method, |_| true)
    }
}

/// Lowercases the host and strips the port.
pub fn normalize_host(host: &str) -> String {
    let host = host.trim();
    let without_port = if host.starts_with('[') {
        host.split(']')
            .next()
            .map(|h| format!("{h}]"))
            .unwrap_or_default()
    } else {
        host.split(':').next().unwrap_or_default().to_string()
    };
    without_port.to_ascii_lowercase()
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The parameters the route serving `path` captured.
    fn params(r: &Router, path: &str) -> Vec<(String, String)> {
        r.match_where("h", path, "GET", |_| true).unwrap().params
    }

    #[test]
    fn a_match_carries_the_winning_uri_and_its_captures() {
        let r = Router::with_params(
            &[
                spec(0, &["/users/me", "/users/:id"], &[], &[], 0),
                spec(1, &["/files/*"], &[], &[], 0),
            ],
            true,
        );
        // the exact URI wins: nothing captured, even though /users/:id
        // of the same route would capture "me"
        let m = r.match_where("h", "/users/me", "GET", |_| true).unwrap();
        assert_eq!((m.index, &*m.uri, m.params), (0, "/users/me", vec![]));
        let m = r.match_where("h", "/users/7", "GET", |_| true).unwrap();
        assert_eq!(
            (m.index, &*m.uri, m.params),
            (0, "/users/:id", vec![("id".to_string(), "7".to_string())])
        );
        let m = r.match_where("h", "/files/a", "GET", |_| true).unwrap();
        assert_eq!((m.index, &*m.uri), (1, "/files/*"));
    }

    #[test]
    fn a_trailing_star_segment_is_ext() {
        // lua-resty-radixtree's fetch_pat names a bare `*` segment `:ext`
        let r = Router::with_params(
            &[
                spec(0, &["/web/*"], &[], &[], 0),
                spec(1, &["/files*"], &[], &[], 0),
            ],
            false,
        );
        assert_eq!(
            params(&r, "/web/pkg.Svc/Method"),
            vec![(":ext".to_string(), "pkg.Svc/Method".to_string())]
        );
        assert_eq!(
            params(&r, "/web/"),
            vec![(":ext".to_string(), String::new())]
        );
        assert_eq!(params(&r, "/files/a"), vec![]);
    }

    #[test]
    fn colons_are_plain_without_uri_params() {
        // APISIX's default router: `:` is a character; `*` patterns still work
        let r = Router::with_params(
            &[
                spec(0, &["/users/:id"], &[], &[], 0),
                spec(1, &["/files/*path"], &[], &[], 0),
            ],
            false,
        );
        assert_eq!(r.find("h", "/users/7", "GET"), None);
        assert_eq!(r.find("h", "/users/:id", "GET"), Some(0));
        assert_eq!(r.find("h", "/files/a/b", "GET"), Some(1));
        assert_eq!(params(&r, "/files/a/b")[0], ("path".into(), "a/b".into()));
    }

    #[test]
    fn parameters() {
        let r = Router::with_params(
            &[
                spec(0, &["/users/:id"], &[], &[], 0),
                spec(1, &["/users/:id/orders/:order"], &[], &[], 0),
                spec(2, &["/files/*path"], &[], &[], 0),
                spec(3, &["/users/me"], &[], &[], 0),
                spec(4, &["/a/*/b"], &[], &[], 0),
                spec(5, &["/users/*"], &[], &[], 0),
            ],
            true,
        );
        assert_eq!(r.find("h", "/users/7", "GET"), Some(0));
        assert_eq!(
            params(&r, "/users/7"),
            vec![("id".to_string(), "7".to_string())]
        );
        // exact first; a parameter is one whole segment
        assert_eq!(r.find("h", "/users/me", "GET"), Some(3));
        assert_eq!(r.find("h", "/users/7/x", "GET"), Some(5));
        assert_eq!(r.find("h", "/users/7/orders/9", "GET"), Some(1));
        assert_eq!(
            params(&r, "/users/7/orders/9"),
            vec![("id".into(), "7".into()), ("order".into(), "9".into())]
        );
        assert_eq!(r.find("h", "/files/a/b.txt", "GET"), Some(2));
        assert_eq!(
            params(&r, "/files/a/b.txt")[0],
            ("path".into(), "a/b.txt".into())
        );
        assert_eq!(r.find("h", "/a/x/y/b", "GET"), Some(4));
        assert_eq!(r.find("h", "/a/x/y/c", "GET"), None);
        // case-sensitive
        assert_eq!(r.find("h", "/USERS/7", "GET"), None);
    }

    fn spec(
        index: usize,
        uris: &[&str],
        hosts: &[&str],
        methods: &[&str],
        priority: i64,
    ) -> RouteSpec {
        RouteSpec {
            index,
            uris: uris.iter().map(|s| s.to_string()).collect(),
            hosts: hosts.iter().map(|s| s.to_string()).collect(),
            methods: methods.iter().map(|s| s.to_string()).collect(),
            priority,
        }
    }

    #[test]
    fn rejected_candidates_fall_through_to_the_next() {
        let r = Router::new(&[
            spec(0, &["/a"], &[], &[], 10),
            spec(1, &["/a"], &[], &[], 0),
            spec(2, &["/*"], &[], &[], 0),
        ]);
        assert_eq!(r.find_where("h", "/a", "GET", |_| true), Some(0));
        assert_eq!(r.find_where("h", "/a", "GET", |i| i != 0), Some(1));
        assert_eq!(r.find_where("h", "/a", "GET", |i| i == 2), Some(2));
        assert_eq!(r.find_where("h", "/a", "GET", |_| false), None);
    }

    #[test]
    fn exact_uri_matches_only_that_path() {
        let r = Router::new(&[spec(0, &["/get"], &[], &[], 0)]);
        assert_eq!(r.find("any", "/get", "GET"), Some(0));
        assert_eq!(r.find("any", "/get/x", "GET"), None);
        assert_eq!(r.find("any", "/ge", "GET"), None);
    }

    #[test]
    fn prefix_uri_matches_path_and_children() {
        let r = Router::new(&[spec(0, &["/api*"], &[], &[], 0)]);
        assert_eq!(r.find("h", "/api", "GET"), Some(0));
        assert_eq!(r.find("h", "/api/v1/users", "GET"), Some(0));
        assert_eq!(r.find("h", "/apix", "GET"), Some(0));
        assert_eq!(r.find("h", "/other", "GET"), None);
    }

    #[test]
    fn exact_beats_prefix_and_longer_prefix_beats_shorter() {
        let r = Router::new(&[
            spec(0, &["/*"], &[], &[], 100),
            spec(1, &["/api/*"], &[], &[], 0),
            spec(2, &["/api/health"], &[], &[], 0),
        ]);
        assert_eq!(r.find("h", "/api/health", "GET"), Some(2));
        assert_eq!(r.find("h", "/api/users", "GET"), Some(1));
        assert_eq!(r.find("h", "/index.html", "GET"), Some(0));
    }

    #[test]
    fn priority_breaks_ties_on_the_same_uri() {
        let r = Router::new(&[
            spec(0, &["/same"], &[], &[], 1),
            spec(1, &["/same"], &[], &[], 10),
        ]);
        assert_eq!(r.find("h", "/same", "GET"), Some(1));
    }

    #[test]
    fn methods_and_hosts_filter_candidates() {
        let r = Router::new(&[
            spec(0, &["/x"], &["api.example.com"], &["POST"], 0),
            spec(1, &["/x"], &["*.example.com"], &[], 0),
            spec(2, &["/x"], &[], &["GET"], 0),
        ]);
        assert_eq!(r.find("api.example.com", "/x", "POST"), Some(0));
        assert_eq!(r.find("api.example.com", "/x", "GET"), Some(1));
        assert_eq!(r.find("example.com", "/x", "GET"), Some(2));
        assert_eq!(r.find("example.com", "/x", "DELETE"), None);
    }

    #[test]
    fn normalizes_host_header() {
        assert_eq!(normalize_host("API.Example.com:9080"), "api.example.com");
        assert_eq!(normalize_host("[::1]:80"), "[::1]");
    }
}
