// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `file-logger`: appends one JSON line per request to a file, as APISIX
//! 3.21's file-logger does. Writes go through one thread per file, never on
//! the request path; a file moved away (log rotation) is opened again.

use super::logger::Logger;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use log::error;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::path::PathBuf;
use std::sync::mpsc::{channel, Sender};
use std::sync::{LazyLock, Mutex};
use std::time::{Duration, Instant};

const NAME: &str = "file-logger";
/// How often a writer checks whether its file was moved away.
const ROTATION_CHECK: Duration = Duration::from_secs(1);

/// The configuration's JSON Schema: its own fields and the logger's.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::merged([
        crate::plugins::schema::of::<Conf>(),
        super::logger::schema(),
    ])
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    path: String,
    #[serde(rename = "match")]
    matches: Option<Vec<Value>>,
}

/// The writer of each file, shared by every logger writing to it.
static WRITERS: LazyLock<Mutex<HashMap<PathBuf, Sender<String>>>> = LazyLock::new(Default::default);

fn writer(path: PathBuf) -> Sender<String> {
    let mut writers = WRITERS.lock().unwrap_or_else(|e| e.into_inner());
    writers
        .entry(path.clone())
        .or_insert_with(|| {
            let (tx, rx) = channel::<String>();
            std::thread::Builder::new()
                .name("file-logger".into())
                .spawn(move || {
                    let mut file: Option<(File, u64)> = None;
                    let mut checked = Instant::now();
                    for line in rx {
                        if file.is_some() && checked.elapsed() >= ROTATION_CHECK {
                            checked = Instant::now();
                            let current = file.as_ref().map(|(_, ino)| *ino);
                            if inode(&path) != current {
                                file = None;
                            }
                        }
                        if file.is_none() {
                            match OpenOptions::new().create(true).append(true).open(&path) {
                                Ok(f) => file = Some((f, inode(&path).unwrap_or(0))),
                                Err(e) => {
                                    error!(
                                        "failed to open file: {}, error info: {e}",
                                        path.display()
                                    );
                                    continue;
                                }
                            }
                        }
                        if let Some((f, _)) = file.as_mut() {
                            if let Err(e) = f.write_all(line.as_bytes()) {
                                error!("failed to write file: {}, error info: {e}", path.display());
                                file = None;
                            }
                        }
                    }
                })
                .expect("file-logger thread");
            tx
        })
        .clone()
}

#[cfg(unix)]
fn inode(path: &PathBuf) -> Option<u64> {
    use std::os::unix::fs::MetadataExt;
    std::fs::metadata(path).ok().map(|m| m.ino())
}

#[cfg(not(unix))]
fn inode(path: &PathBuf) -> Option<u64> {
    std::fs::metadata(path).ok().map(|_| 0)
}

#[derive(Debug)]
pub struct FileLogger {
    logger: Logger,
    path: PathBuf,
    writer: Mutex<Sender<String>>,
}

impl FileLogger {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.matches.as_ref().is_some_and(|m| m.len() > 20) {
            return Err(invalid(NAME, "match holds at most 20 expressions"));
        }
        if c.path.is_empty() {
            return Err(invalid(NAME, "path must not be empty"));
        }
        let path = PathBuf::from(c.path);
        Ok(FileLogger {
            logger: Logger::from_conf(NAME, conf)?,
            writer: Mutex::new(writer(path.clone())),
            path,
        })
    }
}

impl Plugin for FileLogger {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        399
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        self.logger.access(req, ctx);
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        self.logger.header_filter(req, resp, ctx);
        None
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if let Some(entry) = self.logger.entry(req, ctx) {
            let line = format!("{entry}\n");
            let tx = self.writer.lock().unwrap_or_else(|e| e.into_inner());
            if tx.send(line).is_err() {
                error!("{NAME}: writer of {} is gone", self.path.display());
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn wait_lines(path: &std::path::Path, n: usize) -> Vec<Value> {
        for _ in 0..200 {
            if let Ok(text) = std::fs::read_to_string(path) {
                let lines: Vec<Value> = text
                    .lines()
                    .map(|l| serde_json::from_str(l).unwrap())
                    .collect();
                if lines.len() >= n {
                    return lines;
                }
            }
            std::thread::sleep(Duration::from_millis(10));
        }
        panic!("{} lines not written to {}", n, path.display());
    }

    #[test]
    fn appends_one_json_line_per_request_and_follows_rotation() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("access.log");
        let p = FileLogger::from_conf(&json!({"path": path, "log_format": {"u": "$uri"}})).unwrap();
        let mut ctx = PluginCtx::default();
        p.log(&Req::get("/a").info(), &mut ctx);
        p.log(&Req::get("/b").info(), &mut ctx);
        let lines = wait_lines(&path, 2);
        assert_eq!(lines[0], json!({"u": "/a", "route_id": "r1"}));
        assert_eq!(lines[1]["u"], "/b");

        // rotated away: the next lines go to a new file
        std::fs::rename(&path, dir.path().join("access.log.1")).unwrap();
        std::thread::sleep(ROTATION_CHECK + Duration::from_millis(50));
        p.log(&Req::get("/c").info(), &mut ctx);
        assert_eq!(wait_lines(&path, 1)[0]["u"], "/c");
    }

    #[test]
    fn match_leaves_requests_out() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("m.log");
        let p = FileLogger::from_conf(&json!({"path": path, "log_format": {"u": "$uri"},
            "match": [[["arg_log", "==", "1"]]]}))
        .unwrap();
        let mut ctx = PluginCtx::default();
        p.log(&Req::get("/no").info(), &mut ctx);
        p.log(&Req::get("/yes?log=1").info(), &mut ctx);
        let lines = wait_lines(&path, 1);
        assert_eq!(lines.len(), 1);
        assert_eq!(lines[0]["u"], "/yes");
    }

    #[test]
    fn configuration() {
        for bad in [
            json!({}),
            json!({"path": ""}),
            json!({"path": "/tmp/x", "match": vec![json!([]); 21]}),
        ] {
            assert!(FileLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
