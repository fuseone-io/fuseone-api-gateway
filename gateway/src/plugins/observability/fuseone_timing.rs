// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `fuseone-timing` (FuseOne's own, wave 2), ported from `custom-plugins/`:
//! times the request's phases and each plugin, for the span opentelemetry
//! sends (`fuseone.*` attributes, read by the backend's trace view).
//!
//! The Lua plugin wraps every plugin's rewrite, access and header_filter;
//! here the pipeline times the plugins of a request whose chain holds
//! fuseone-timing. Times as in the Lua plugin:
//! - `rewrite_ms`: from this plugin's rewrite to its access;
//! - `access_plus_upstream_ms`: from its access to its header filter;
//! - `header_filter_ms`: 0 (the Lua plugin measures up to the first body
//!   chunk, well under a millisecond, or 0 without a body);
//! - per plugin, µs since this plugin's rewrite and µs taken, for those
//!   that took at least 1 µs: `[{"n":"key-auth","o":5,"d":8}]`.

use crate::plugins::{
    invalid, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use serde_json::Value;
use std::time::Instant;

pub const NAME: &str = "fuseone-timing";

/// When the phases started, and how long each plugin took.
#[derive(Debug, Default)]
pub struct Timing {
    pub t0: Option<Instant>,
    pub t1: Option<Instant>,
    pub t2: Option<Instant>,
    /// (plugin, start, end), in the order they ended.
    plugins: Vec<(&'static str, Instant, Instant)>,
}

/// The `fuseone.*` span attributes.
#[derive(Debug, PartialEq)]
pub struct Times {
    pub rewrite_ms: u64,
    pub access_plus_upstream_ms: u64,
    pub header_filter_ms: u64,
    pub plugin_timing: Option<String>,
}

impl Timing {
    pub fn record(&mut self, plugin: &'static str, start: Instant, end: Instant) {
        self.plugins.push((plugin, start, end));
    }

    /// The plugins timed, in order.
    #[cfg(test)]
    pub fn timed_plugins(&self) -> Vec<&'static str> {
        self.plugins.iter().map(|p| p.0).collect()
    }

    /// The times, once this plugin's rewrite has run.
    pub fn times(&self) -> Option<Times> {
        let t0 = self.t0?;
        // ngx.now()-based in Lua: whole milliseconds, rounded
        let ms = |from: Instant, to: Instant| {
            (to.saturating_duration_since(from).as_micros() as u64 + 500) / 1000
        };
        let rewrite_ms = self.t1.map_or(0, |t1| ms(t0, t1));
        let access_plus_upstream_ms = match (self.t1, self.t2) {
            (Some(t1), Some(t2)) => ms(t1, t2),
            _ => 0,
        };
        let parts: Vec<String> = self
            .plugins
            .iter()
            .filter_map(|(name, start, end)| {
                let d = end.saturating_duration_since(*start).as_micros();
                let o = start.saturating_duration_since(t0).as_micros();
                (d > 0).then(|| format!(r#"{{"n":"{name}","o":{o},"d":{d}}}"#))
            })
            .collect();
        Some(Times {
            rewrite_ms,
            access_plus_upstream_ms,
            header_filter_ms: 0,
            plugin_timing: (!parts.is_empty()).then(|| format!("[{}]", parts.join(","))),
        })
    }
}

/// The configuration's JSON Schema: it takes no field.
pub(crate) fn schema() -> Value {
    serde_json::json!({"type": "object", "properties": {}, "additionalProperties": false})
}

pub struct FuseOneTiming;

impl FuseOneTiming {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let Some(conf) = conf.as_object() else {
            return Err(invalid(NAME, "the configuration must be an object"));
        };
        if let Some(k) = conf.keys().find(|k| *k != "_meta") {
            return Err(invalid(NAME, format!("unknown property {k:?}")));
        }
        Ok(FuseOneTiming)
    }
}

impl Plugin for FuseOneTiming {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        15000
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, _: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        ctx.timing.get_or_insert_with(Box::default).t0 = Some(Instant::now());
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        _: &RequestInfo,
        _: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if let Some(t) = ctx.timing.as_mut() {
            t.t2 = Some(Instant::now());
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::time::Duration;

    #[test]
    fn times_as_the_lua_plugin_reports_them() {
        let t0 = Instant::now();
        let ms = |n: u64| Duration::from_millis(n);
        let us = |n: u64| Duration::from_micros(n);
        let mut t = Timing {
            t0: Some(t0),
            t1: Some(t0 + ms(3)),
            t2: Some(t0 + ms(13) + us(600)),
            ..Timing::default()
        };
        t.record("key-auth", t0 + ms(1), t0 + ms(1) + us(500));
        t.record("cors", t0 + ms(2), t0 + ms(2));
        t.record("proxy-rewrite", t0 + ms(2), t0 + ms(2) + us(7));
        assert_eq!(
            t.times(),
            Some(Times {
                rewrite_ms: 3,
                access_plus_upstream_ms: 11,
                header_filter_ms: 0,
                plugin_timing: Some(
                    r#"[{"n":"key-auth","o":1000,"d":500},{"n":"proxy-rewrite","o":2000,"d":7}]"#
                        .into()
                ),
            })
        );
        // answered in the rewrite phase: no access, no plugin took 1 µs
        let mut t = Timing {
            t0: Some(t0),
            t2: Some(t0 + ms(1)),
            ..Timing::default()
        };
        t.record("key-auth", t0, t0);
        let times = t.times().unwrap();
        assert_eq!((times.rewrite_ms, times.access_plus_upstream_ms), (0, 0));
        assert_eq!(times.plugin_timing, None);
        // a plugin that ran before this one starts at offset 0
        let mut t = Timing::default();
        t.record("real-ip", t0, t0 + us(2));
        t.t0 = Some(t0 + us(5));
        assert_eq!(
            t.times().unwrap().plugin_timing.as_deref(),
            Some(r#"[{"n":"real-ip","o":0,"d":2}]"#)
        );
        assert_eq!(Timing::default().times(), None);
    }

    #[test]
    fn the_plugin_marks_its_phases() {
        let p = FuseOneTiming::from_conf(&json!({})).unwrap();
        let mut ctx = PluginCtx::default();
        let req = crate::plugins::testutil::Req::get("/");
        p.access(&req.info(), &mut ctx, &Consumers::default());
        assert!(ctx.timing.as_ref().unwrap().t0.is_some());
        let mut resp = ResponseHeader::build(200, None).unwrap();
        assert_eq!(p.header_filter(&req.info(), &mut resp, &mut ctx), None);
        assert!(ctx.timing.as_ref().unwrap().t2.is_some());
    }

    #[test]
    fn configurations_are_checked() {
        assert!(FuseOneTiming::from_conf(&json!({})).is_ok());
        assert!(FuseOneTiming::from_conf(&json!({"_meta": {"disable": false}})).is_ok());
        assert!(FuseOneTiming::from_conf(&json!({"x": 1})).is_err());
        assert!(FuseOneTiming::from_conf(&json!([])).is_err());
    }
}
