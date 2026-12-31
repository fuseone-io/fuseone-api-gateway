// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `--control-plane-cache-start`: closed values, and `refuse` only with the
//! control plane as the configuration source.

use std::process::{Command, Output, Stdio};
use std::time::{Duration, Instant};

/// Runs the gateway; one still running after 10 s is stopped (and fails).
fn gw(args: &[&str], env: &[(&str, &str)]) -> Output {
    let mut c = Command::new(env!("CARGO_BIN_EXE_fuseone-gw"));
    c.args(args)
        .args(["--listen", "127.0.0.1:0", "--metrics-listen", "127.0.0.1:0"])
        .env_remove("FUSEONE_GW_CONTROL_PLANE_CACHE_START")
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    for (k, v) in env {
        c.env(k, v);
    }
    let mut child = c.spawn().unwrap();
    let deadline = Instant::now() + Duration::from_secs(10);
    while child.try_wait().unwrap().is_none() {
        if Instant::now() > deadline {
            child.kill().unwrap();
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    child.wait_with_output().unwrap()
}

fn config() -> tempfile::NamedTempFile {
    let f = tempfile::NamedTempFile::new().unwrap();
    std::fs::write(f.path(), "{}").unwrap();
    f
}

#[test]
fn an_unknown_value_is_refused() {
    let out = gw(&["--control-plane-cache-start=maybe", "--version"], &[]);
    assert_eq!(out.status.code(), Some(2));
    // --version ends the parsing before the environment is read.
    let f = config();
    let out = gw(
        &["--config", f.path().to_str().unwrap()],
        &[("FUSEONE_GW_CONTROL_PLANE_CACHE_START", "maybe")],
    );
    assert_eq!(out.status.code(), Some(2));
}

#[test]
fn both_values_are_known() {
    for v in ["serve", "refuse"] {
        let out = gw(
            &[&format!("--control-plane-cache-start={v}"), "--version"],
            &[],
        );
        assert_eq!(out.status.code(), Some(0), "{v}");
    }
}

#[test]
fn refuse_needs_the_control_plane() {
    let f = config();
    let path = f.path().to_str().unwrap();
    for (args, env) in [
        (
            vec!["--config", path, "--control-plane-cache-start=refuse"],
            vec![],
        ),
        (
            vec!["--config", path],
            vec![("FUSEONE_GW_CONTROL_PLANE_CACHE_START", "refuse")],
        ),
    ] {
        let out = gw(&args, &env);
        assert_eq!(out.status.code(), Some(2), "{args:?} {env:?}");
        let err = String::from_utf8_lossy(&out.stderr);
        assert!(err.contains("--control-plane-cache-start=refuse"), "{err}");
    }
}
