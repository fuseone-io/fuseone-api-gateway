// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Where things are in the bucket, and the times and ids in their names.
//!
//! ```text
//! {prefix}/logs/{environment}/{yyyy}/{mm}/{dd}/{hh}/
//!     {instance}-{first}-{end}.parquet        a log store writer's flush
//!     c-{id}.parquet                          a compactor's output
//!     _compacted.json                         what the compactor replaced
//!     _lease.json                             the compactor working on it
//! ```

use object_store::path::Path;

pub const HOUR_NS: i64 = 3_600_000_000_000;
pub const MANIFEST: &str = "_compacted.json";
pub const LEASE: &str = "_lease.json";
/// Name prefix of a compactor's output.
pub const COMPACTED: &str = "c-";

/// Whether `env` can name an environment's folder: 1 to 64 letters,
/// digits, `-` or `_`.
pub fn valid_environment(env: &str) -> bool {
    (1..=64).contains(&env.len())
        && env
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

/// `{prefix}/logs/{env}`.
pub fn environment(prefix: &Path, env: &str) -> Path {
    prefix.clone().join("logs").join(env)
}

/// `{prefix}/logs/{env}/{yyyy}/{mm}/{dd}/{hh}` of an hour (hours since the epoch).
pub fn hour(prefix: &Path, env: &str, hour: i64) -> Path {
    let (y, m, d) = civil(hour.div_euclid(24));
    let h = hour.rem_euclid(24);
    environment(prefix, env)
        .join(format!("{y:04}").as_str())
        .join(format!("{m:02}").as_str())
        .join(format!("{d:02}").as_str())
        .join(format!("{h:02}").as_str())
}

/// The last part of a path.
pub fn name(path: &Path) -> &str {
    path.filename().unwrap_or("")
}

/// A Parquet file of log records (not the manifest, nor the lease).
pub fn is_data(path: &Path) -> bool {
    let n = name(path);
    n.ends_with(".parquet") && !n.starts_with('_')
}

/// Days since 1970-01-01 to (year, month, day), proleptic Gregorian.
pub fn civil(days: i64) -> (i64, u32, u32) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    let y = yoe + era * 400 + i64::from(m <= 2);
    (y, m, d)
}

/// (year, month, day) to days since 1970-01-01.
pub fn days(y: i64, m: u32, d: u32) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400);
    let m = i64::from(m);
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + i64::from(d) - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// `2026-12-22T10:00:00.123456789Z`, trailing zeros of the fraction cut
/// to milliseconds at least.
pub fn rfc3339(ns: i64) -> String {
    let secs = ns.div_euclid(1_000_000_000);
    let frac = ns.rem_euclid(1_000_000_000);
    let (y, m, d) = civil(secs.div_euclid(86_400));
    let s = secs.rem_euclid(86_400);
    let mut f = format!("{frac:09}");
    while f.len() > 3 && f.ends_with('0') {
        f.pop();
    }
    format!(
        "{y:04}-{m:02}-{d:02}T{:02}:{:02}:{:02}.{f}Z",
        s / 3600,
        s / 60 % 60,
        s % 60
    )
}

/// A time given as RFC 3339 (`2026-12-22T10:00:00Z`, `...T10:00:00.5-03:00`),
/// a date (`2026-12-22`), or Unix milliseconds; in nanoseconds.
pub fn parse_time(v: &str) -> Option<i64> {
    let v = v.trim();
    if !v.is_empty() && v.bytes().all(|b| b.is_ascii_digit()) {
        return v.parse::<i64>().ok()?.checked_mul(1_000_000);
    }
    let num = |s: &str| -> Option<i64> {
        (!s.is_empty() && s.bytes().all(|b| b.is_ascii_digit()))
            .then(|| s.parse().ok())
            .flatten()
    };
    let (date, rest) = v.split_at(v.find(['T', 't', ' ']).unwrap_or(v.len()));
    let mut parts = date.split('-');
    let (y, m, d) = (
        num(parts.next()?)?,
        num(parts.next()?)?,
        num(parts.next()?)?,
    );
    if parts.next().is_some() || !(1..=12).contains(&m) || !(1..=31).contains(&d) {
        return None;
    }
    let mut ns = days(y, m as u32, d as u32) * 86_400 * 1_000_000_000;
    if rest.is_empty() {
        return Some(ns);
    }
    let rest = &rest[1..];
    let (clock, offset) = rest.split_at(rest.find(['Z', 'z', '+', '-'])?);
    let (hms, frac) = clock.split_once('.').unwrap_or((clock, ""));
    let mut t = hms.split(':');
    let (h, mi, s) = (num(t.next()?)?, num(t.next()?)?, num(t.next()?)?);
    if t.next().is_some() || h > 23 || mi > 59 || s > 60 {
        return None;
    }
    ns += (h * 3600 + mi * 60 + s) * 1_000_000_000;
    if !frac.is_empty() {
        let digits: String = frac.chars().take(9).collect();
        ns += num(&digits)? * 10i64.pow(9 - digits.len() as u32);
    }
    match offset {
        "Z" | "z" => {}
        o => {
            let sign = if o.starts_with('-') { 1 } else { -1 };
            let (oh, om) = o[1..].split_once(':')?;
            ns += sign * (num(oh)? * 3600 + num(om)? * 60) * 1_000_000_000;
        }
    }
    Some(ns)
}

const CROCKFORD: &[u8; 32] = b"0123456789ABCDEFGHJKMNPQRSTVWXYZ";

/// A record id as a 26-character ULID.
pub fn ulid(id: u128) -> String {
    (0..26)
        .map(|i| CROCKFORD[((id >> (125 - i * 5)) & 31) as usize] as char)
        .collect()
}

/// The id of a 26-character ULID.
pub fn parse_ulid(s: &str) -> Option<u128> {
    if s.len() != 26 {
        return None;
    }
    let mut id: u128 = 0;
    for (i, c) in s.bytes().enumerate() {
        let c = c.to_ascii_uppercase();
        let v = CROCKFORD.iter().position(|&x| x == c)? as u128;
        if i == 0 && v > 7 {
            return None;
        }
        id = (id << 5) | v;
    }
    Some(id)
}

#[cfg(test)]
mod tests {
    use super::*;

    const T0: i64 = 1_797_933_600 * 1_000_000_000; // 2026-12-22T10:00:00Z

    #[test]
    fn dates() {
        assert_eq!(civil(0), (1970, 1, 1));
        assert_eq!(civil(T0 / HOUR_NS / 24), (2026, 12, 22));
        assert_eq!(civil(-1), (1969, 12, 31));
        assert_eq!(civil(11_016), (2000, 2, 29));
        for d in [-800_000, -1, 0, 11_016, 20_809, 2_000_000] {
            let (y, m, dd) = civil(d);
            assert_eq!(days(y, m, dd), d);
        }
    }

    #[test]
    fn paths() {
        let p = Path::from("gw");
        assert_eq!(
            hour(&p, "prod", T0 / HOUR_NS + 1).as_ref(),
            "gw/logs/prod/2026/12/22/11"
        );
        assert_eq!(
            hour(&Path::default(), "prod", 0).as_ref(),
            "logs/prod/1970/01/01/00"
        );
        assert!(is_data(&Path::from("a/x-1-2.parquet")));
        assert!(is_data(&Path::from("a/c-x.parquet")));
        assert!(!is_data(&Path::from("a/_compacted.json")));
        assert!(!is_data(&Path::from("a/_x.parquet")));
    }

    #[test]
    fn times() {
        assert_eq!(rfc3339(T0), "2026-12-22T10:00:00.000Z");
        assert_eq!(rfc3339(T0 + 1_500), "2026-12-22T10:00:00.0000015Z");
        assert_eq!(parse_time("2026-12-22T10:00:00Z"), Some(T0));
        assert_eq!(
            parse_time("2026-12-22t10:00:00.25z"),
            Some(T0 + 250_000_000)
        );
        assert_eq!(parse_time("2026-12-22T07:00:00-03:00"), Some(T0));
        assert_eq!(parse_time("2026-12-22T11:30:00+01:30"), Some(T0));
        assert_eq!(parse_time("2026-12-22"), Some(T0 - 10 * HOUR_NS));
        assert_eq!(parse_time("1797933600000"), Some(T0));
        assert_eq!(parse_time(&rfc3339(T0 + 123)), Some(T0 + 123));
        for bad in [
            "",
            "2026-13-01",
            "2026-12-22T10:00",
            "2026-12-22T10:00:00",
            "x",
        ] {
            assert_eq!(parse_time(bad), None, "{bad}");
        }
    }

    #[test]
    fn ulids() {
        let id = crate::logstore::Record::new_id(T0);
        let s = ulid(id);
        assert_eq!(s.len(), 26);
        assert_eq!(parse_ulid(&s), Some(id));
        assert_eq!(parse_ulid(&s.to_lowercase()), Some(id));
        assert_eq!(ulid(u128::MAX), "7ZZZZZZZZZZZZZZZZZZZZZZZZZ");
        assert_eq!(parse_ulid("8ZZZZZZZZZZZZZZZZZZZZZZZZZ"), None);
        assert_eq!(parse_ulid("short"), None);
        // Sorted as text as by time.
        assert!(ulid(crate::logstore::Record::new_id(T0 + 1_000_000)) > s);
    }
}
