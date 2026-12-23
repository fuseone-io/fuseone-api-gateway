// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Web application firewall (spike): SecLang rules, such as the OWASP Core
//! Rule Set, run by the Rust Coraza engine on every request, after the route
//! is found and before any plugin.
//!
//! One rule file for the whole gateway (`--waf-rules`), in one of two modes:
//! `detect` logs the rules a request matched and lets it through, `block`
//! answers with the status of the rule that interrupted it. The request line
//! and headers are inspected first; the body, up to the rules' request body
//! limit, after them. Responses are inspected too, for detection only: their
//! headers have reached the client by the time their rules run.

use coraza::config::WafConfig;
use coraza::seclang::Parser;
use coraza::transaction::Transaction;
use coraza::RuleEngineStatus;
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, PoisonError};

/// What the gateway does with a request the rules interrupt.
#[derive(Debug, Clone, Copy, PartialEq, Eq, clap::ValueEnum)]
pub enum Mode {
    /// Log the rules it matched and let it through.
    Detect,
    /// Answer with the interrupting rule's status.
    Block,
}

/// How the WAF is loaded.
#[derive(Debug, Clone)]
pub struct Options {
    /// SecLang file; its `Include`s are read relative to the working directory.
    pub rules: PathBuf,
    pub mode: Mode,
    /// Where to write Coraza's error log lines (one per logged rule match),
    /// with the `X-CRS-Test` marker of each request before its lines, as the
    /// CRS test runner (go-ftw) reads them.
    pub error_log: Option<PathBuf>,
}

/// The rules, compiled once, shared by every request.
pub struct Waf {
    engine: coraza::Waf,
    mode: Mode,
    error_log: Option<Arc<Mutex<File>>>,
}

/// The request as it reached the gateway.
pub struct Request<'a> {
    pub method: &'a str,
    /// Path and query as the client sent them.
    pub uri: &'a str,
    pub version: http::Version,
    pub headers: &'a http::HeaderMap,
    pub client: Option<SocketAddr>,
    pub server: Option<SocketAddr>,
}

/// A request the WAF stops.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Block {
    pub rule_id: i32,
    /// The rule's status; 403 when it sets none.
    pub status: u16,
    /// The target of a `redirect`.
    pub location: Option<String>,
}

/// One request under inspection.
pub struct Inspection {
    tx: Transaction,
    mode: Mode,
    blocked: Option<Block>,
    /// The response body kept for the rules, up to their limit.
    response: Option<Vec<u8>>,
    response_limit: usize,
}

impl Waf {
    /// Compiles the rule file. Directives the engine does not support are
    /// skipped and logged, as with Coraza's own servers.
    pub fn load(options: &Options) -> Result<Self, String> {
        let mut parser = Parser::new();
        *parser.config_mut() = WafConfig {
            // the mode decides; a SecRuleEngine in the rules may still turn
            // them off
            rule_engine: match options.mode {
                Mode::Detect => RuleEngineStatus::DetectionOnly,
                Mode::Block => RuleEngineStatus::On,
            },
            request_body_access: true,
            web_app_id: "fuseone-gw".to_owned(),
            ..WafConfig::default()
        };
        parser.skip_failed_directives();
        let error_log = match &options.error_log {
            Some(path) => Some(Arc::new(Mutex::new(open_log(path)?))),
            None => None,
        };
        if let Some(file) = &error_log {
            let file = file.clone();
            parser.on_error_log(move |matched| {
                let mut f = file.lock().unwrap_or_else(PoisonError::into_inner);
                let _ = writeln!(f, "{}", matched.error_log());
            });
        }
        parser
            .from_file(&options.rules)
            .map_err(|e| format!("{}: {e}", options.rules.display()))?;
        for skipped in parser.skipped() {
            log::warn!("waf: skipped {skipped}");
        }
        let engine = parser.into_waf().map_err(|e| e.to_string())?;
        Ok(Waf {
            engine,
            mode: options.mode,
            error_log,
        })
    }

    pub fn mode(&self) -> Mode {
        self.mode
    }

    pub fn rule_count(&self) -> usize {
        self.engine.rule_count()
    }

    /// Inspects the request line and headers (phase 1).
    pub fn begin(&self, req: &Request<'_>) -> Inspection {
        if let Some(file) = &self.error_log {
            if let Some(marker) = req.headers.get("x-crs-test") {
                let marker = escape(&String::from_utf8_lossy(marker.as_bytes()));
                let mut f = file.lock().unwrap_or_else(PoisonError::into_inner);
                let _ = writeln!(f, "[X-CRS-Test \"{marker}\"]");
            }
        }
        let mut tx = self.engine.new_transaction();
        if let Some(a) = req.client {
            tx.set_remote_addr(a.ip().to_string());
            tx.set_remote_port(a.port());
        }
        if let Some(a) = req.server {
            tx.set_server_addr(a.ip().to_string());
            tx.set_server_port(a.port());
        }
        tx.process_uri(req.uri, req.method, protocol(req.version));
        if let Some(host) = req.headers.get("host") {
            tx.set_server_name(host.as_bytes());
        }
        for (name, value) in req.headers {
            tx.add_request_header(name.as_str(), value.as_bytes());
        }
        let interruption = tx.process_request_headers();
        let mut inspection = Inspection {
            tx,
            mode: self.mode,
            blocked: None,
            response: None,
            response_limit: 0,
        };
        inspection.note(interruption);
        inspection
    }
}

impl Inspection {
    /// How much of the body the rules read, if they read it and nothing
    /// stopped the request yet.
    pub fn body_limit(&self) -> Option<usize> {
        if self.blocked.is_some() {
            return None;
        }
        usize::try_from(self.tx.request_body_limit())
            .ok()
            .filter(|l| *l > 0)
    }

    /// Inspects the body (phase 2): what was read of it, the whole of it or
    /// its first bytes.
    pub fn body(&mut self, data: &[u8]) {
        if self.blocked.is_some() {
            return;
        }
        let interruption = self.tx.process_request_body(data);
        self.note(interruption);
    }

    /// Inspects the response headers (phase 3); true when the rules read
    /// the body, which is then given with [`Self::response_chunk`].
    pub fn response_headers(
        &mut self,
        status: u16,
        version: http::Version,
        headers: &http::HeaderMap,
    ) -> bool {
        if self.blocked.is_some() {
            return false;
        }
        for (name, value) in headers {
            self.tx.add_response_header(name.as_str(), value.as_bytes());
        }
        // logged only (see the module's notes)
        let _ = self.tx.process_response_headers(status, protocol(version));
        let reads = self.tx.response_body_access() && self.tx.is_response_body_processable();
        if reads {
            self.response_limit = usize::try_from(self.tx.response_body_limit()).unwrap_or(0);
            self.response = Some(Vec::new());
        }
        reads
    }

    /// A part of the response body, kept up to the rules' limit.
    pub fn response_chunk(&mut self, chunk: &[u8]) {
        if let Some(kept) = self.response.as_mut() {
            // one byte over tells the engine the body was cut
            let room = (self.response_limit + 1).saturating_sub(kept.len());
            kept.extend_from_slice(&chunk[..chunk.len().min(room)]);
        }
    }

    /// Inspects the response body kept (phase 4).
    pub fn response_end(&mut self) {
        if let Some(kept) = self.response.take() {
            let _ = self.tx.process_response_body(&kept);
        }
    }

    /// The answer the gateway sends instead of proxying, in block mode.
    pub fn blocked(&self) -> Option<&Block> {
        self.blocked.as_ref()
    }

    /// The logged rules the request matched, in the order they ran.
    pub fn matched(&self) -> Vec<i32> {
        self.tx
            .matched_rules()
            .iter()
            .filter(|m| m.rule.log())
            .map(|m| m.rule_id())
            .collect()
    }

    /// Runs the logging phase (phase 5).
    pub fn finish(mut self) {
        if let Err(e) = self.tx.process_logging() {
            log::warn!("waf: audit log: {e}");
        }
    }

    fn note(&mut self, interruption: Option<coraza::transaction::Interruption>) {
        let Some(i) = interruption else {
            return;
        };
        if self.mode == Mode::Detect {
            return;
        }
        let location = (300..400)
            .contains(&i.status)
            .then_some(i.data)
            .filter(|d| !d.is_empty());
        self.blocked = Some(Block {
            rule_id: i.rule_id,
            status: if i.status == 0 { 403 } else { i.status },
            location,
        });
    }
}

fn protocol(v: http::Version) -> &'static str {
    match v {
        http::Version::HTTP_09 => "HTTP/0.9",
        http::Version::HTTP_10 => "HTTP/1.0",
        http::Version::HTTP_2 => "HTTP/2.0",
        http::Version::HTTP_3 => "HTTP/3.0",
        _ => "HTTP/1.1",
    }
}

fn open_log(path: &Path) -> Result<File, String> {
    OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .map_err(|e| format!("{}: {e}", path.display()))
}

/// The marker on one line, quoted as go-ftw unquotes it.
fn escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\r' => out.push_str("\\r"),
            '\n' => out.push_str("\\n"),
            c if c.is_control() => out.push_str(&format!("\\u{{{:x}}}", c as u32)),
            c => out.push(c),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    const RULES: &str = r#"
SecRequestBodyAccess On
SecRule ARGS:q "@contains attack" "id:1001,phase:1,deny,status:403,log,msg:'attack in q'"
SecRule REQUEST_HEADERS:User-Agent "@contains scanner" "id:1002,phase:1,deny,status:418,log"
SecRule REQUEST_BODY "@contains evil" "id:1003,phase:2,deny,status:403,log"
SecRule ARGS:go "@streq away" "id:1004,phase:1,redirect:https://example.com/,log"
SecRule ARGS:q "@contains quiet" "id:1005,phase:1,pass,nolog"
SecResponseBodyAccess On
SecResponseBodyMimeType text/plain
SecRule RESPONSE_STATUS "@streq 500" "id:1006,phase:3,pass,log"
SecRule RESPONSE_BODY "@contains secret" "id:1007,phase:4,deny,log"
"#;

    fn load(mode: Mode, error_log: Option<PathBuf>) -> (Waf, tempfile::TempDir) {
        let dir = tempfile::tempdir().unwrap();
        let rules = dir.path().join("rules.conf");
        std::fs::write(&rules, RULES).unwrap();
        let waf = Waf::load(&Options {
            rules,
            mode,
            error_log,
        })
        .unwrap();
        (waf, dir)
    }

    fn headers(pairs: &[(&'static str, &str)]) -> http::HeaderMap {
        let mut h = http::HeaderMap::new();
        h.insert("host", "api.example.com".parse().unwrap());
        for (k, v) in pairs {
            h.insert(*k, v.parse().unwrap());
        }
        h
    }

    fn get<'a>(uri: &'a str, headers: &'a http::HeaderMap) -> Request<'a> {
        Request {
            method: "GET",
            uri,
            version: http::Version::HTTP_11,
            headers,
            client: Some("10.0.0.1:5000".parse().unwrap()),
            server: Some("10.0.0.2:80".parse().unwrap()),
        }
    }

    #[test]
    fn loads_the_rules() {
        let (waf, _dir) = load(Mode::Detect, None);
        assert_eq!(waf.rule_count(), 7);
        assert!(Waf::load(&Options {
            rules: "/nonexistent/rules.conf".into(),
            mode: Mode::Detect,
            error_log: None,
        })
        .is_err());
    }

    #[test]
    fn detect_records_the_rules_and_lets_the_request_through() {
        let (waf, _dir) = load(Mode::Detect, None);
        let h = headers(&[("user-agent", "scanner/1.0")]);
        let i = waf.begin(&get("/search?q=an+attack", &h));
        assert_eq!(i.blocked(), None);
        assert_eq!(i.matched(), vec![1001, 1002]);
        i.finish();
    }

    #[test]
    fn block_answers_with_the_rules_status() {
        let (waf, _dir) = load(Mode::Block, None);
        let h = headers(&[("user-agent", "scanner/1.0")]);
        let i = waf.begin(&get("/search", &h));
        assert_eq!(
            i.blocked().map(|b| (b.rule_id, b.status)),
            Some((1002, 418))
        );
        assert_eq!(i.body_limit(), None, "a stopped request's body is not read");

        let h = headers(&[]);
        let i = waf.begin(&get("/x?go=away", &h));
        let b = i.blocked().unwrap();
        assert_eq!(b.status, 302);
        assert_eq!(b.location.as_deref(), Some("https://example.com/"));
    }

    #[test]
    fn a_clean_request_matches_nothing() {
        let (waf, _dir) = load(Mode::Block, None);
        let h = headers(&[]);
        let mut i = waf.begin(&get("/search?q=quiet+please", &h));
        assert!(i.body_limit().is_some());
        i.body(b"hello");
        assert_eq!(i.blocked(), None);
        assert!(i.matched().is_empty(), "nolog rules are left out");
    }

    #[test]
    fn the_body_is_inspected() {
        let (waf, _dir) = load(Mode::Block, None);
        // as in ModSecurity, REQUEST_BODY needs a body processor: a form
        let h = headers(&[("content-type", "application/x-www-form-urlencoded")]);
        let req = Request {
            method: "POST",
            ..get("/upload", &h)
        };
        let mut i = waf.begin(&req);
        assert_eq!(i.blocked(), None);
        i.body(b"note=some+evil+payload");
        assert_eq!(i.blocked().map(|b| b.rule_id), Some(1003));
    }

    #[test]
    fn the_response_is_inspected_and_only_logged() {
        let (waf, _dir) = load(Mode::Block, None);
        let h = headers(&[]);
        let mut i = waf.begin(&get("/", &h));
        i.body(b"");
        let mut rh = http::HeaderMap::new();
        rh.insert("content-type", "text/plain".parse().unwrap());
        assert!(i.response_headers(500, http::Version::HTTP_11, &rh));
        i.response_chunk(b"the sec");
        i.response_chunk(b"ret is out");
        i.response_end();
        assert_eq!(i.matched(), vec![1006, 1007]);
        assert_eq!(i.blocked(), None, "the answer is already on its way");

        // a body of a type the rules do not read is not kept
        let mut i = waf.begin(&get("/", &h));
        i.body(b"");
        rh.insert("content-type", "image/png".parse().unwrap());
        assert!(!i.response_headers(200, http::Version::HTTP_11, &rh));
    }

    #[test]
    fn the_error_log_has_each_requests_marker_then_its_matches() {
        let dir = tempfile::tempdir().unwrap();
        let log = dir.path().join("error.log");
        let (waf, _rules) = load(Mode::Detect, Some(log.clone()));
        let h = headers(&[("x-crs-test", "test-1 \"quoted\"")]);
        waf.begin(&get("/search?q=attack", &h)).finish();
        let text = std::fs::read_to_string(&log).unwrap();
        let mut lines = text.lines();
        assert_eq!(lines.next(), Some(r#"[X-CRS-Test "test-1 \"quoted\""]"#));
        let line = lines.next().unwrap();
        assert!(line.contains(r#"[id "1001"]"#), "{line}");
        assert!(line.contains("attack in q"), "{line}");
    }
}
