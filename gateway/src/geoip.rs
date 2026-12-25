// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! GeoIP: where a client address is, from a MaxMind database (`.mmdb`:
//! GeoLite2 or GeoIP2, City or Country) given with `--geoip-database`.
//!
//! The file is read into memory at startup and read again when it changes
//! (`geoipupdate` replaces it every week), checked every minute; a file that
//! cannot be read keeps the database in use. The gateway ships no database:
//! MaxMind's licence is the operator's to accept.
//!
//! [`lookup`] serves the `geoip-restriction` plugin and the `geoip_*`
//! variables.

use arc_swap::ArcSwapOption;
use maxminddb::Reader;
use serde::Deserialize;
use std::net::IpAddr;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, SystemTime};

/// Where an address is. Fields the database lacks are empty (a Country
/// database has no city, region or location).
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Geo {
    pub country_code: Option<String>,
    pub country_name: Option<String>,
    pub continent_code: Option<String>,
    pub continent_name: Option<String>,
    pub region_code: Option<String>,
    pub region_name: Option<String>,
    pub city_name: Option<String>,
    pub postal_code: Option<String>,
    pub time_zone: Option<String>,
    pub latitude: Option<f64>,
    pub longitude: Option<f64>,
}

impl Geo {
    /// The value of variable `geoip_<name>`.
    pub fn var(&self, name: &str) -> Option<String> {
        let s = |v: &Option<String>| v.clone();
        match name {
            "country_code" => s(&self.country_code),
            "country_name" => s(&self.country_name),
            "continent_code" => s(&self.continent_code),
            "continent_name" => s(&self.continent_name),
            "region_code" => s(&self.region_code),
            "region_name" => s(&self.region_name),
            "city_name" => s(&self.city_name),
            "postal_code" => s(&self.postal_code),
            "time_zone" => s(&self.time_zone),
            "latitude" => self.latitude.map(|v| v.to_string()),
            "longitude" => self.longitude.map(|v| v.to_string()),
            _ => None,
        }
    }
}

#[derive(Deserialize, Default)]
struct Names<'a> {
    #[serde(borrow, default)]
    en: Option<&'a str>,
}

#[derive(Deserialize, Default)]
struct Place<'a> {
    #[serde(borrow, default)]
    iso_code: Option<&'a str>,
    #[serde(borrow, default)]
    code: Option<&'a str>,
    #[serde(borrow, default)]
    names: Names<'a>,
}

#[derive(Deserialize, Default)]
struct Location<'a> {
    #[serde(default)]
    latitude: Option<f64>,
    #[serde(default)]
    longitude: Option<f64>,
    #[serde(borrow, default)]
    time_zone: Option<&'a str>,
}

#[derive(Deserialize, Default)]
struct Postal<'a> {
    #[serde(borrow, default)]
    code: Option<&'a str>,
}

#[derive(Deserialize, Default)]
struct Record<'a> {
    #[serde(borrow, default)]
    country: Place<'a>,
    #[serde(borrow, default)]
    continent: Place<'a>,
    #[serde(borrow, default)]
    city: Place<'a>,
    #[serde(borrow, default)]
    subdivisions: Vec<Place<'a>>,
    #[serde(borrow, default)]
    location: Location<'a>,
    #[serde(borrow, default)]
    postal: Postal<'a>,
}

/// A database in memory.
pub struct Database {
    reader: Reader<Vec<u8>>,
    sha256: String,
}

/// What database is in use: its metadata's type and build time, and the
/// file's SHA-256 (hex). Data planes report it to the control plane.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InUse {
    pub database_type: String,
    pub build_epoch: u64,
    pub sha256: String,
}

impl Database {
    pub fn open(path: &Path) -> Result<Database, String> {
        let bytes = std::fs::read(path).map_err(|e| format!("{}: {e}", path.display()))?;
        Database::from_bytes(bytes).map_err(|e| format!("{}: {e}", path.display()))
    }

    pub fn from_bytes(bytes: Vec<u8>) -> Result<Database, String> {
        let sha256 = hex_sha256(&bytes);
        let reader = Reader::from_source(bytes).map_err(|e| e.to_string())?;
        Ok(Database { reader, sha256 })
    }

    /// The file's SHA-256 (hex).
    pub fn sha256(&self) -> &str {
        &self.sha256
    }

    pub fn in_use(&self) -> InUse {
        InUse {
            database_type: self.kind().to_string(),
            build_epoch: self.reader.metadata().build_epoch,
            sha256: self.sha256.clone(),
        }
    }

    /// The kind of database (`GeoLite2-City`).
    pub fn kind(&self) -> &str {
        &self.reader.metadata().database_type
    }

    /// Where `ip` is, or `None` when the database has no record of it.
    pub fn lookup(&self, ip: IpAddr) -> Option<Geo> {
        // An IPv4-mapped client (::ffff:10.0.0.1) is its IPv4 address.
        let ip = match ip {
            IpAddr::V6(v6) => v6.to_ipv4_mapped().map_or(ip, IpAddr::V4),
            v4 => v4,
        };
        let found = self.reader.lookup(ip).ok()?;
        let r: Record = found.decode().ok()??;
        let own = |s: Option<&str>| s.filter(|s| !s.is_empty()).map(str::to_string);
        let region = r.subdivisions.last();
        Some(Geo {
            country_code: own(r.country.iso_code),
            country_name: own(r.country.names.en),
            continent_code: own(r.continent.code),
            continent_name: own(r.continent.names.en),
            region_code: own(region.and_then(|p| p.iso_code)),
            region_name: own(region.and_then(|p| p.names.en)),
            city_name: own(r.city.names.en),
            postal_code: own(r.postal.code),
            time_zone: own(r.location.time_zone),
            latitude: r.location.latitude,
            longitude: r.location.longitude,
        })
    }
}

static DB: ArcSwapOption<Database> = ArcSwapOption::const_empty();

#[cfg(test)]
thread_local! {
    static THREAD_DB: std::cell::RefCell<Option<Option<Arc<Database>>>> =
        const { std::cell::RefCell::new(None) };
}

/// Tests: the sample database ([`testdb::sample`]) for this thread only.
#[cfg(test)]
pub(crate) fn use_sample() {
    let db = Database::from_bytes(testdb::sample()).expect("sample database");
    THREAD_DB.with(|d| *d.borrow_mut() = Some(Some(Arc::new(db))));
}

/// Tests: no database for this thread.
#[cfg(test)]
pub(crate) fn use_none() {
    THREAD_DB.with(|d| *d.borrow_mut() = Some(None));
}

fn current() -> Option<Arc<Database>> {
    #[cfg(test)]
    if let Some(db) = THREAD_DB.with(|d| d.borrow().clone()) {
        return db;
    }
    DB.load_full()
}

/// Makes `db` the database lookups use.
pub fn install(db: Database) {
    DB.store(Some(Arc::new(db)));
}

/// The database in use, if any.
pub fn in_use() -> Option<InUse> {
    current().map(|db| db.in_use())
}

/// The SHA-256 of `bytes`, in hex.
pub fn hex_sha256(bytes: &[u8]) -> String {
    openssl::sha::sha256(bytes)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

/// A database is installed.
pub fn installed() -> bool {
    current().is_some()
}

/// Where the client at `ip` is: `None` without a database, for what is not
/// an address, and for addresses the database does not know.
pub fn lookup(ip: &str) -> Option<Geo> {
    let ip: IpAddr = ip.parse().ok()?;
    current()?.lookup(ip)
}

/// What tells a new file apart: a copy put in place with the old one's
/// mtime still has its own inode and change time, which no one can set.
#[derive(PartialEq, Eq, Clone, Copy, Debug)]
struct Stamp {
    modified: SystemTime,
    len: u64,
    #[cfg(unix)]
    inode: (u64, u64, i64, i64),
}

fn modified(path: &Path) -> Option<Stamp> {
    let m = std::fs::metadata(path).ok()?;
    #[cfg(unix)]
    use std::os::unix::fs::MetadataExt;
    Some(Stamp {
        modified: m.modified().ok()?,
        len: m.len(),
        #[cfg(unix)]
        inode: (m.dev(), m.ino(), m.ctime(), m.ctime_nsec()),
    })
}

/// Opens `path`, installs it, and reads it again each `every` it changed.
pub fn watch(path: PathBuf, every: Duration) -> Result<(), String> {
    let mut seen = modified(&path);
    let db = Database::open(&path)?;
    log::info!("geoip: {} ({})", path.display(), db.kind());
    install(db);
    std::thread::Builder::new()
        .name("geoip-reload".into())
        .spawn(move || loop {
            std::thread::sleep(every);
            let now = modified(&path);
            if now.is_none() || now == seen {
                continue;
            }
            let outcome = match Database::open(&path) {
                Ok(db) => {
                    log::info!("geoip: reloaded {} ({})", path.display(), db.kind());
                    install(db);
                    seen = now;
                    "ok"
                }
                Err(e) => {
                    log::error!("geoip: {e}; the database in use stays");
                    "failed"
                }
            };
            crate::metrics::metrics()
                .geoip_reloads
                .with_label_values(&[outcome])
                .inc();
        })
        .map_err(|e| e.to_string())?;
    Ok(())
}

/// The distance in meters between two points (haversine, on a sphere of
/// the Earth's mean radius).
pub fn distance(lat1: f64, lon1: f64, lat2: f64, lon2: f64) -> f64 {
    let (p1, p2) = (lat1.to_radians(), lat2.to_radians());
    let dp = p2 - p1;
    let dl = (lon2 - lon1).to_radians();
    let a = (dp / 2.0).sin().powi(2) + p1.cos() * p2.cos() * (dl / 2.0).sin().powi(2);
    2.0 * a.sqrt().min(1.0).asin() * 6_371_000.0
}

/// A small MaxMind DB writer, for tests (this crate's and the gateway's
/// integration tests): IPv6 trees with 24-bit records, IPv4 networks in the
/// `::/96` subtree as MaxMind's readers expect them.
#[doc(hidden)]
pub mod testdb {
    use std::net::IpAddr;

    /// A data section value.
    pub enum V {
        S(String),
        F(f64),
        U16(u16),
        U(u32),
        U64(u64),
        Map(Vec<(String, V)>),
        Arr(Vec<V>),
    }

    pub fn s(v: &str) -> V {
        V::S(v.into())
    }

    pub fn map(entries: Vec<(&str, V)>) -> V {
        V::Map(entries.into_iter().map(|(k, v)| (k.into(), v)).collect())
    }

    fn control(out: &mut Vec<u8>, kind: u8, size: usize) {
        let (low, extra): (u8, Vec<u8>) = match size {
            0..=28 => (size as u8, vec![]),
            29..=284 => (29, vec![(size - 29) as u8]),
            285..=65820 => (30, ((size - 285) as u16).to_be_bytes().to_vec()),
            _ => (31, ((size - 65821) as u32).to_be_bytes()[1..].to_vec()),
        };
        if kind <= 7 {
            out.push((kind << 5) | low);
        } else {
            out.push(low);
            out.push(kind - 7);
        }
        out.extend(extra);
    }

    fn encode(out: &mut Vec<u8>, v: &V) {
        match v {
            V::S(s) => {
                control(out, 2, s.len());
                out.extend(s.as_bytes());
            }
            V::F(f) => {
                control(out, 3, 8);
                out.extend(f.to_be_bytes());
            }
            V::U16(u) => {
                let b = u.to_be_bytes();
                let skip = b.iter().take_while(|x| **x == 0).count();
                control(out, 5, 2 - skip);
                out.extend(&b[skip..]);
            }
            V::U(u) => {
                let b = u.to_be_bytes();
                let skip = b.iter().take_while(|x| **x == 0).count();
                control(out, 6, 4 - skip);
                out.extend(&b[skip..]);
            }
            V::U64(u) => {
                let b = u.to_be_bytes();
                let skip = b.iter().take_while(|x| **x == 0).count();
                control(out, 9, 8 - skip);
                out.extend(&b[skip..]);
            }
            V::Map(m) => {
                control(out, 7, m.len());
                for (k, v) in m {
                    encode(out, &V::S(k.clone()));
                    encode(out, v);
                }
            }
            V::Arr(a) => {
                control(out, 11, a.len());
                for v in a {
                    encode(out, v);
                }
            }
        }
    }

    enum Node {
        Leaf(Option<usize>),
        Inner(Box<Node>, Box<Node>),
    }

    fn insert(node: &mut Node, bits: u128, len: u32, depth: u32, data: usize) {
        if depth == len {
            *node = Node::Leaf(Some(data));
            return;
        }
        if let Node::Leaf(d) = node {
            let d = *d;
            *node = Node::Inner(Box::new(Node::Leaf(d)), Box::new(Node::Leaf(d)));
        }
        if let Node::Inner(l, r) = node {
            let bit = (bits >> (127 - depth)) & 1;
            insert(if bit == 0 { l } else { r }, bits, len, depth + 1, data);
        }
    }

    /// A database with `records` (`"10.0.0.0/8"`, `"2001:db8::/32"`) of type
    /// `kind`. Later networks win over the earlier ones they overlap.
    pub fn build(kind: &str, records: Vec<(&str, V)>) -> Vec<u8> {
        let mut root = Node::Inner(Box::new(Node::Leaf(None)), Box::new(Node::Leaf(None)));
        let mut data = Vec::new();
        let mut offsets = Vec::new();
        for (net, value) in &records {
            let (addr, len) = net.split_once('/').unwrap_or((net, ""));
            let addr: IpAddr = addr.parse().expect("network address");
            let (bits, max, base) = match addr {
                IpAddr::V4(v4) => (u32::from(v4) as u128, 32, 96),
                IpAddr::V6(v6) => (u128::from(v6), 128, 0),
            };
            let len: u32 = if len.is_empty() {
                max
            } else {
                len.parse().expect("prefix")
            };
            offsets.push(data.len());
            encode(&mut data, value);
            insert(&mut root, bits, base + len, 0, offsets.len() - 1);
        }
        // number the inner nodes depth first, root 0
        let mut order: Vec<&Node> = Vec::new();
        fn walk<'a>(n: &'a Node, order: &mut Vec<&'a Node>) {
            if let Node::Inner(l, r) = n {
                order.push(n);
                walk(l, order);
                walk(r, order);
            }
        }
        walk(&root, &mut order);
        let index = |n: &Node| order.iter().position(|o| std::ptr::eq(*o, n));
        let count = order.len();
        let record = |n: &Node| -> u32 {
            match n {
                Node::Inner(..) => index(n).unwrap_or(0) as u32,
                Node::Leaf(None) => count as u32,
                Node::Leaf(Some(d)) => (count + 16 + offsets[*d]) as u32,
            }
        };
        let mut out = Vec::new();
        for n in &order {
            if let Node::Inner(l, r) = n {
                out.extend(&record(l).to_be_bytes()[1..]);
                out.extend(&record(r).to_be_bytes()[1..]);
            }
        }
        out.extend([0u8; 16]);
        out.extend(data);
        out.extend(b"\xAB\xCD\xEFMaxMind.com");
        let meta = map(vec![
            ("binary_format_major_version", V::U16(2)),
            ("binary_format_minor_version", V::U16(0)),
            ("build_epoch", V::U64(1_767_225_600)),
            ("database_type", s(kind)),
            (
                "description",
                map(vec![("en", s("fuseone-gw test database"))]),
            ),
            ("ip_version", V::U16(6)),
            ("languages", V::Arr(vec![s("en")])),
            ("node_count", V::U(count as u32)),
            ("record_size", V::U16(24)),
        ]);
        encode(&mut out, &meta);
        out
    }

    /// A City record.
    pub fn city(country: &str, continent: &str, region: &str, city: &str, lat: f64, lon: f64) -> V {
        map(vec![
            ("city", map(vec![("names", map(vec![("en", s(city))]))])),
            (
                "continent",
                map(vec![
                    ("code", s(continent)),
                    ("names", map(vec![("en", s(continent))])),
                ]),
            ),
            (
                "country",
                map(vec![
                    ("iso_code", s(country)),
                    ("names", map(vec![("en", s(country))])),
                ]),
            ),
            (
                "location",
                map(vec![
                    ("latitude", V::F(lat)),
                    ("longitude", V::F(lon)),
                    ("time_zone", s("America/Sao_Paulo")),
                ]),
            ),
            ("postal", map(vec![("code", s("01000"))])),
            (
                "subdivisions",
                V::Arr(vec![map(vec![
                    ("iso_code", s(region)),
                    ("names", map(vec![("en", s(region))])),
                ])]),
            ),
        ])
    }

    /// The database the tests share: São Paulo (`200.0.0.0/8` and
    /// loopback), Lisbon (`85.0.0.0/8`), Campinas (`177.0.0.0/8`, ~84 km
    /// from São Paulo), a country-only record (`5.0.0.0/8`, DE) and
    /// `2001:db8::/32` in Tokyo.
    pub fn sample() -> Vec<u8> {
        build(
            "FuseOne-Test-City",
            vec![
                (
                    "127.0.0.0/8",
                    city("BR", "SA", "SP", "Sao Paulo", -23.55, -46.63),
                ),
                (
                    "200.0.0.0/8",
                    city("BR", "SA", "SP", "Sao Paulo", -23.55, -46.63),
                ),
                (
                    "177.0.0.0/8",
                    city("BR", "SA", "SP", "Campinas", -22.91, -47.06),
                ),
                ("85.0.0.0/8", city("PT", "EU", "11", "Lisbon", 38.72, -9.14)),
                (
                    "5.0.0.0/8",
                    map(vec![
                        ("continent", map(vec![("code", s("EU"))])),
                        ("country", map(vec![("iso_code", s("DE"))])),
                    ]),
                ),
                (
                    "2001:db8::/32",
                    city("JP", "AS", "13", "Tokyo", 35.68, 139.69),
                ),
            ],
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn records_of_the_written_database_are_read() {
        let db = Database::from_bytes(testdb::sample()).unwrap();
        assert_eq!(db.kind(), "FuseOne-Test-City");
        let sp = db.lookup("200.10.20.30".parse().unwrap()).unwrap();
        assert_eq!(sp.country_code.as_deref(), Some("BR"));
        assert_eq!(sp.continent_code.as_deref(), Some("SA"));
        assert_eq!(sp.region_code.as_deref(), Some("SP"));
        assert_eq!(sp.city_name.as_deref(), Some("Sao Paulo"));
        assert_eq!(sp.postal_code.as_deref(), Some("01000"));
        assert_eq!(sp.time_zone.as_deref(), Some("America/Sao_Paulo"));
        assert_eq!((sp.latitude, sp.longitude), (Some(-23.55), Some(-46.63)));
        assert_eq!(sp.var("country_code").as_deref(), Some("BR"));
        assert_eq!(sp.var("latitude").as_deref(), Some("-23.55"));
        assert_eq!(sp.var("nope"), None);
        let mapped = db.lookup("::ffff:85.1.2.3".parse().unwrap()).unwrap();
        assert_eq!(mapped.city_name.as_deref(), Some("Lisbon"));
        let tokyo = db.lookup("2001:db8:1::1".parse().unwrap()).unwrap();
        assert_eq!(tokyo.country_code.as_deref(), Some("JP"));
        // a Country record: no city, no location
        let de = db.lookup("5.6.7.8".parse().unwrap()).unwrap();
        assert_eq!(de.country_code.as_deref(), Some("DE"));
        assert_eq!((de.city_name, de.latitude), (None, None));
        // unknown addresses
        assert_eq!(db.lookup("8.8.8.8".parse().unwrap()), None);
        assert_eq!(db.lookup("2001:db9::1".parse().unwrap()), None);
        assert!(Database::from_bytes(b"not a database".to_vec()).is_err());
    }

    #[test]
    fn distances_in_meters() {
        assert_eq!(distance(-23.55, -46.63, -23.55, -46.63), 0.0);
        let sp_campinas = distance(-23.55, -46.63, -22.91, -47.06);
        assert!((80_000.0..90_000.0).contains(&sp_campinas), "{sp_campinas}");
        let sp_lisbon = distance(-23.55, -46.63, 38.72, -9.14);
        assert!(
            (7_900_000.0..8_000_000.0).contains(&sp_lisbon),
            "{sp_lisbon}"
        );
        // antipodes: half the circumference
        let half = distance(0.0, 0.0, 0.0, 180.0);
        assert!((half - 20_015_086.8).abs() < 1.0, "{half}");
    }

    #[test]
    fn a_changed_file_is_read_again_and_a_broken_one_ignored() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("geo.mmdb");
        let one = |country: &str| {
            testdb::build(
                "T",
                vec![(
                    "198.51.100.0/24",
                    testdb::city(country, "SA", "SP", "X", 0.0, 0.0),
                )],
            )
        };
        std::fs::write(&path, one("AR")).unwrap();
        watch(path.clone(), Duration::from_millis(20)).unwrap();
        let country = || lookup("198.51.100.1").and_then(|g| g.country_code);
        assert_eq!(country().as_deref(), Some("AR"));
        assert_eq!(lookup("not-an-ip"), None);
        let wait = |want: &str| {
            let deadline = std::time::Instant::now() + Duration::from_secs(5);
            while country().as_deref() != Some(want) {
                assert!(
                    std::time::Instant::now() < deadline,
                    "not reloaded to {want}"
                );
                std::thread::sleep(Duration::from_millis(10));
            }
        };
        // a new modification time: mtime granularity can hide a fast rewrite
        let bump = |n: u64| {
            let f = std::fs::File::options().write(true).open(&path).unwrap();
            f.set_modified(SystemTime::UNIX_EPOCH + Duration::from_secs(n))
                .unwrap();
        };
        std::fs::write(&path, one("CL")).unwrap();
        bump(1_000);
        wait("CL");
        let replace = |bytes: &[u8]| {
            let tmp = dir.path().join("staged");
            std::fs::write(&tmp, bytes).unwrap();
            let f = std::fs::File::options().write(true).open(&tmp).unwrap();
            f.set_modified(SystemTime::UNIX_EPOCH + Duration::from_secs(2_000))
                .unwrap();
            drop(f);
            std::fs::rename(&tmp, &path).unwrap();
        };
        let failures = crate::metrics::metrics()
            .geoip_reloads
            .with_label_values(&["failed"]);
        let before = failures.get();
        replace(b"broken");
        let deadline = std::time::Instant::now() + Duration::from_secs(5);
        while failures.get() == before {
            assert!(std::time::Instant::now() < deadline);
            std::thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(
            country().as_deref(),
            Some("CL"),
            "the broken file is not used"
        );
        // a corrected copy may keep the timestamp of the broken one, and so
        // may the copy after it
        replace(&one("BR"));
        wait("BR");
        replace(&one("AR"));
        wait("AR");
        assert!(watch(dir.path().join("missing.mmdb"), Duration::from_secs(60)).is_err());
    }
}
