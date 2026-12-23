// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Response caching: the cache zones (APISIX's `apisix.proxy_cache` block)
//! and the plugins that keep upstream answers in them.
//!
//! A zone is either in memory (an LRU store bounded by `memory_size`, as
//! nginx's `lua_shared_dict`) or on disk (files under `disk_path`, bounded by
//! `disk_size`, as nginx's `proxy_cache_path`). The zones are configured once
//! per process, with APISIX's defaults when nothing is given.

pub mod disk;
pub mod graphql_parse;
pub mod graphql_proxy_cache;
pub mod memory;
pub mod proxy_cache;

use serde::Deserialize;
use std::collections::HashMap;
use std::sync::{Arc, OnceLock};

/// The `proxy_cache` block of APISIX's `config.yaml`.
#[derive(Deserialize, Debug, Clone)]
pub struct CacheConf {
    /// Validity of disk answers that say nothing of it (`proxy_cache_valid`).
    #[serde(default = "default_ttl")]
    pub cache_ttl: String,
    pub zones: Vec<ZoneConf>,
}

#[derive(Deserialize, Debug, Clone)]
pub struct ZoneConf {
    pub name: String,
    pub memory_size: String,
    pub disk_size: Option<String>,
    pub disk_path: Option<String>,
    pub cache_levels: Option<String>,
}

fn default_ttl() -> String {
    "10s".into()
}

impl Default for CacheConf {
    /// APISIX's defaults.
    fn default() -> Self {
        CacheConf {
            cache_ttl: default_ttl(),
            zones: vec![
                ZoneConf {
                    name: "disk_cache_one".into(),
                    memory_size: "50m".into(),
                    disk_size: Some("1G".into()),
                    disk_path: Some("/tmp/disk_cache_one".into()),
                    cache_levels: Some("1:2".into()),
                },
                ZoneConf {
                    name: "memory_cache".into(),
                    memory_size: "50m".into(),
                    disk_size: None,
                    disk_path: None,
                    cache_levels: None,
                },
            ],
        }
    }
}

#[derive(Clone)]
pub enum Zone {
    Memory(Arc<memory::Store>),
    Disk(Arc<disk::Store>),
}

pub struct Zones {
    by_name: HashMap<String, Zone>,
    /// Seconds a disk answer is kept when it says nothing of it.
    pub default_ttl: u64,
}

impl Zones {
    pub fn new(conf: &CacheConf) -> Result<Zones, String> {
        let default_ttl = parse_time(&conf.cache_ttl)
            .ok_or_else(|| format!("invalid cache_ttl {:?}", conf.cache_ttl))?;
        let mut by_name = HashMap::new();
        for z in &conf.zones {
            let memory = parse_size(&z.memory_size)
                .ok_or_else(|| format!("zone {}: invalid memory_size", z.name))?;
            // as APISIX's template: a disk zone needs all three
            let zone = match (&z.disk_path, &z.cache_levels, &z.disk_size) {
                (Some(path), Some(levels), Some(size)) => {
                    let size = parse_size(size)
                        .ok_or_else(|| format!("zone {}: invalid disk_size", z.name))?;
                    let levels = disk::parse_levels(levels)
                        .ok_or_else(|| format!("zone {}: invalid cache_levels", z.name))?;
                    Zone::Disk(Arc::new(disk::Store::new(
                        path.into(),
                        levels,
                        size,
                        memory,
                    )))
                }
                _ => Zone::Memory(Arc::new(memory::Store::new(memory))),
            };
            if by_name.insert(z.name.clone(), zone).is_some() {
                return Err(format!("zone {} is declared twice", z.name));
            }
        }
        Ok(Zones {
            by_name,
            default_ttl,
        })
    }

    pub fn get(&self, name: &str) -> Option<&Zone> {
        self.by_name.get(name)
    }
}

static ZONES: OnceLock<Zones> = OnceLock::new();

/// Sets the process's zones from a JSON or YAML-as-JSON `proxy_cache` block.
/// Call before the configuration is loaded; later calls fail.
pub fn configure(conf: &str) -> Result<(), String> {
    let conf: CacheConf = serde_json::from_str(conf).map_err(|e| e.to_string())?;
    let zones = Zones::new(&conf)?;
    ZONES
        .set(zones)
        .map_err(|_| "the cache zones are already set".to_string())
}

/// The process's zones (APISIX's defaults unless [`configure`]d).
pub fn zones() -> &'static Zones {
    ZONES.get_or_init(|| Zones::new(&CacheConf::default()).expect("default zones are valid"))
}

/// nginx size: bytes, or a number with k, m or g.
pub fn parse_size(s: &str) -> Option<u64> {
    let s = s.trim();
    let (num, mult) = match s.chars().last()? {
        'k' | 'K' => (&s[..s.len() - 1], 1u64 << 10),
        'm' | 'M' => (&s[..s.len() - 1], 1 << 20),
        'g' | 'G' => (&s[..s.len() - 1], 1 << 30),
        _ => (s, 1),
    };
    num.parse::<u64>().ok()?.checked_mul(mult)
}

/// nginx time: seconds, or a number with ms, s, m, h or d (whole seconds).
pub fn parse_time(s: &str) -> Option<u64> {
    let s = s.trim();
    let split = s.find(|c: char| !c.is_ascii_digit()).unwrap_or(s.len());
    let n: u64 = s[..split].parse().ok()?;
    let mult = match &s[split..] {
        "" | "s" => 1,
        "m" => 60,
        "h" => 3600,
        "d" => 86400,
        _ => return None,
    };
    n.checked_mul(mult)
}

/// Unix time in seconds, with milliseconds (`ngx.now()`).
pub fn now() -> f64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0.0, |d| (d.as_millis() as f64) / 1000.0)
}

/// A cached answer.
#[derive(Debug, Clone, PartialEq)]
pub struct Entry {
    pub status: u16,
    /// Lowercase names, in the order they were sent.
    pub headers: Vec<(String, String)>,
    pub body: bytes::Bytes,
    /// Seconds it is fresh for, from `timestamp` (unix seconds).
    pub ttl: f64,
    pub timestamp: f64,
}

impl Entry {
    /// Bytes it takes, roughly.
    pub fn size(&self) -> usize {
        self.body.len()
            + self
                .headers
                .iter()
                .map(|(k, v)| k.len() + v.len() + 16)
                .sum::<usize>()
            + 64
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sizes_and_times_read_as_nginx_does() {
        assert_eq!(parse_size("50m"), Some(50 << 20));
        assert_eq!(parse_size("1G"), Some(1 << 30));
        assert_eq!(parse_size("512k"), Some(512 << 10));
        assert_eq!(parse_size("100"), Some(100));
        assert_eq!(parse_size("m"), None);
        assert_eq!(parse_time("10s"), Some(10));
        assert_eq!(parse_time("2m"), Some(120));
        assert_eq!(parse_time("1d"), Some(86400));
        assert_eq!(parse_time("30"), Some(30));
        assert_eq!(parse_time("1w"), None);
    }

    #[test]
    fn default_zones_are_apisix_ones() {
        let z = Zones::new(&CacheConf::default()).unwrap();
        assert!(matches!(z.get("disk_cache_one"), Some(Zone::Disk(_))));
        assert!(matches!(z.get("memory_cache"), Some(Zone::Memory(_))));
        assert!(z.get("other").is_none());
        assert_eq!(z.default_ttl, 10);
    }

    #[test]
    fn a_zone_is_on_disk_only_with_path_levels_and_size() {
        let conf: CacheConf = serde_json::from_value(serde_json::json!({
            "zones": [
                {"name": "half", "memory_size": "1m", "disk_path": "/tmp/x"},
                {"name": "twice", "memory_size": "1m"},
            ]
        }))
        .unwrap();
        let z = Zones::new(&conf).unwrap();
        assert!(matches!(z.get("half"), Some(Zone::Memory(_))));
        let dup: CacheConf = serde_json::from_value(serde_json::json!({
            "zones": [{"name": "a", "memory_size": "1m"}, {"name": "a", "memory_size": "2m"}]
        }))
        .unwrap();
        assert!(Zones::new(&dup).is_err());
    }
}
