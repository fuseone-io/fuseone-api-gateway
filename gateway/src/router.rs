//! Route matching with APISIX semantics: exact or prefix (`/foo*`) URIs,
//! optional hosts (with `*.example.com` wildcards), optional methods and
//! priority. Exact URIs win over prefixes, longer prefixes over shorter ones,
//! and higher priority breaks ties.

use std::collections::HashMap;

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

#[derive(Debug, Default)]
pub struct Router {
    exact: HashMap<String, Vec<Entry>>,
    /// (prefix, entry), longest prefix first, then highest priority.
    prefixes: Vec<(String, Entry)>,
}

impl Router {
    pub fn new(routes: &[RouteSpec]) -> Self {
        let mut router = Router::default();
        for r in routes {
            let entry = Entry {
                index: r.index,
                hosts: r.hosts.iter().map(|h| HostPattern::parse(h)).collect(),
                methods: r.methods.iter().map(|m| m.to_ascii_uppercase()).collect(),
                priority: r.priority,
            };
            for uri in &r.uris {
                match uri.strip_suffix('*') {
                    Some(prefix) => router.prefixes.push((prefix.to_string(), entry.clone())),
                    None => router
                        .exact
                        .entry(uri.clone())
                        .or_default()
                        .push(entry.clone()),
                }
            }
        }
        for entries in router.exact.values_mut() {
            entries.sort_by(|a, b| b.priority.cmp(&a.priority).then(a.index.cmp(&b.index)));
        }
        router.prefixes.sort_by(|(pa, a), (pb, b)| {
            pb.len()
                .cmp(&pa.len())
                .then(b.priority.cmp(&a.priority))
                .then(a.index.cmp(&b.index))
        });
        router
    }

    /// Like [`Router::find`], skipping candidates `accept` refuses (routes
    /// whose `vars` or `remote_addrs` do not match).
    pub fn find_where(
        &self,
        host: &str,
        path: &str,
        method: &str,
        accept: impl Fn(usize) -> bool,
    ) -> Option<usize> {
        let ok = |e: &Entry| e.matches(host, method) && accept(e.index);
        if let Some(e) = self
            .exact
            .get(path)
            .and_then(|es| es.iter().find(|e| ok(e)))
        {
            return Some(e.index);
        }
        self.prefixes
            .iter()
            .find(|(prefix, e)| path.starts_with(prefix.as_str()) && ok(e))
            .map(|(_, e)| e.index)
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
