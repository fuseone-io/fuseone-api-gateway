// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! AWS event stream framing, as Bedrock's ConverseStream sends it
//! (APISIX's `ai-transport/aws-eventstream.lua`): binary frames of
//! `total length, headers length, prelude CRC, headers, payload, CRC`,
//! all big-endian, the CRCs being CRC-32 (IEEE).

use std::collections::HashMap;

/// A frame larger than this is not a frame (APISIX's 16 MiB).
pub const MAX_FRAME: usize = 16 * 1024 * 1024;

/// A header value. Strings and byte arrays keep their bytes; numbers of
/// up to four bytes are read; longer ones, timestamps and UUIDs keep their
/// raw bytes.
#[derive(Debug, Clone, PartialEq)]
pub enum HeaderValue {
    Bool(bool),
    Int(u32),
    Bytes(Vec<u8>),
}

impl HeaderValue {
    pub fn as_str(&self) -> Option<&str> {
        match self {
            HeaderValue::Bytes(b) => std::str::from_utf8(b).ok(),
            _ => None,
        }
    }
}

/// One decoded frame.
#[derive(Debug, Clone, PartialEq)]
pub struct Frame {
    pub headers: HashMap<String, HeaderValue>,
    pub payload: Vec<u8>,
}

impl Frame {
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(HeaderValue::as_str)
    }
}

fn u32_at(b: &[u8], at: usize) -> Option<u32> {
    b.get(at..at + 4)
        .map(|s| u32::from_be_bytes([s[0], s[1], s[2], s[3]]))
}

/// The length of the complete frames at the start of `buf` (each with a
/// sane length and a good prelude CRC).
pub fn complete_len(buf: &[u8]) -> usize {
    let mut pos = 0;
    while pos + 12 <= buf.len() {
        let Some(total) = u32_at(buf, pos).map(|t| t as usize) else {
            break;
        };
        if !(16..=MAX_FRAME).contains(&total) || pos + total > buf.len() {
            break;
        }
        if u32_at(buf, pos + 8) != Some(crc32fast::hash(&buf[pos..pos + 8])) {
            break;
        }
        pos += total;
    }
    pos
}

fn parse_headers(b: &[u8]) -> Result<HashMap<String, HeaderValue>, String> {
    let mut out = HashMap::new();
    let mut pos = 0;
    let take = |pos: &mut usize, n: usize, what: &str| -> Result<&[u8], String> {
        let s = b
            .get(*pos..*pos + n)
            .ok_or_else(|| format!("truncated {what}"))?;
        *pos += n;
        Ok(s)
    };
    while pos < b.len() {
        let name_len = take(&mut pos, 1, "header entry")?[0] as usize;
        let name = String::from_utf8_lossy(take(&mut pos, name_len, "header name")?).into_owned();
        let kind = take(&mut pos, 1, "header value type")?[0];
        let value = match kind {
            0 => HeaderValue::Bool(true),
            1 => HeaderValue::Bool(false),
            2 => HeaderValue::Int(take(&mut pos, 1, "header byte value")?[0] as u32),
            3 => {
                let s = take(&mut pos, 2, "header short value")?;
                HeaderValue::Int(u16::from_be_bytes([s[0], s[1]]) as u32)
            }
            4 => {
                let s = take(&mut pos, 4, "header integer value")?;
                HeaderValue::Int(u32::from_be_bytes([s[0], s[1], s[2], s[3]]))
            }
            5 | 8 => HeaderValue::Bytes(take(&mut pos, 8, "header long value")?.to_vec()),
            9 => HeaderValue::Bytes(take(&mut pos, 16, "header uuid value")?.to_vec()),
            6 | 7 => {
                let l = take(&mut pos, 2, "header value length")?;
                let len = u16::from_be_bytes([l[0], l[1]]) as usize;
                HeaderValue::Bytes(take(&mut pos, len, "header value")?.to_vec())
            }
            other => return Err(format!("unknown header value type: {other}")),
        };
        out.insert(name, value);
    }
    Ok(out)
}

/// The frames in `buf` (complete frames, as [`complete_len`] measures).
/// Decoding stops at the first bad frame, as APISIX's does.
pub fn decode(buf: &[u8]) -> Vec<Frame> {
    let mut frames = Vec::new();
    let mut pos = 0;
    while pos < buf.len() {
        let (Some(total), Some(hlen)) = (u32_at(buf, pos), u32_at(buf, pos + 4)) else {
            log::warn!("aws-eventstream: truncated prelude at offset {pos}");
            break;
        };
        let (total, hlen) = (total as usize, hlen as usize);
        if !(16..=MAX_FRAME).contains(&total) || hlen > total - 16 || pos + total > buf.len() {
            log::warn!("aws-eventstream: invalid frame at offset {pos}");
            break;
        }
        let frame = &buf[pos..pos + total];
        if u32_at(frame, 8) != Some(crc32fast::hash(&frame[..8]))
            || u32_at(frame, total - 4) != Some(crc32fast::hash(&frame[..total - 4]))
        {
            log::warn!("aws-eventstream: CRC mismatch at offset {pos}");
            break;
        }
        let headers = match parse_headers(&frame[12..12 + hlen]) {
            Ok(h) => h,
            Err(e) => {
                log::warn!("aws-eventstream: failed to parse headers: {e}");
                break;
            }
        };
        frames.push(Frame {
            headers,
            payload: frame[12 + hlen..total - 4].to_vec(),
        });
        pos += total;
    }
    frames
}

/// Cuts a byte stream at frame boundaries.
#[derive(Debug, Default)]
pub struct Splitter {
    rest: Vec<u8>,
}

impl Splitter {
    /// Adds a chunk; returns the frames it completes.
    pub fn push(&mut self, chunk: &[u8]) -> Vec<Frame> {
        self.rest.extend_from_slice(chunk);
        let n = complete_len(&self.rest);
        let tail = self.rest.split_off(n);
        let complete = std::mem::replace(&mut self.rest, tail);
        if self.rest.len() > MAX_FRAME {
            log::warn!("aws-eventstream: dropping a partial frame over 16 MiB");
            self.rest.clear();
        }
        decode(&complete)
    }

    pub fn leftover(&self) -> &[u8] {
        &self.rest
    }
}

/// Encodes a frame with string headers (for tests and stand-ins).
pub fn encode(headers: &[(&str, &str)], payload: &[u8]) -> Vec<u8> {
    let mut h = Vec::new();
    for (k, v) in headers {
        h.push(k.len() as u8);
        h.extend_from_slice(k.as_bytes());
        h.push(7);
        h.extend_from_slice(&(v.len() as u16).to_be_bytes());
        h.extend_from_slice(v.as_bytes());
    }
    let total = 16 + h.len() + payload.len();
    let mut out = Vec::with_capacity(total);
    out.extend_from_slice(&(total as u32).to_be_bytes());
    out.extend_from_slice(&(h.len() as u32).to_be_bytes());
    let crc = crc32fast::hash(&out);
    out.extend_from_slice(&crc.to_be_bytes());
    out.extend_from_slice(&h);
    out.extend_from_slice(payload);
    let crc = crc32fast::hash(&out);
    out.extend_from_slice(&crc.to_be_bytes());
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn event(kind: &str, payload: &str) -> Vec<u8> {
        encode(
            &[
                (":event-type", kind),
                (":content-type", "application/json"),
                (":message-type", "event"),
            ],
            payload.as_bytes(),
        )
    }

    #[test]
    fn frames_round_trip_and_split_anywhere() {
        let mut all = event("contentBlockDelta", r#"{"delta":{"text":"Hi"}}"#);
        all.extend(event("messageStop", r#"{"stopReason":"end_turn"}"#));
        // every cut point gives the same two frames
        for cut in 0..all.len() {
            let mut s = Splitter::default();
            let mut frames = s.push(&all[..cut]);
            frames.extend(s.push(&all[cut..]));
            assert_eq!(frames.len(), 2, "cut at {cut}");
            assert_eq!(frames[0].header(":event-type"), Some("contentBlockDelta"));
            assert_eq!(frames[0].payload, br#"{"delta":{"text":"Hi"}}"#);
            assert_eq!(frames[1].header(":event-type"), Some("messageStop"));
            assert!(s.leftover().is_empty());
        }
    }

    #[test]
    fn a_bad_crc_stops_decoding() {
        let mut a = event("contentBlockDelta", "{}");
        let b = event("messageStop", "{}");
        let n = a.len();
        a[n - 1] ^= 1;
        let mut buf = a.clone();
        buf.extend(&b);
        assert!(decode(&buf).is_empty());
        // a bad prelude is not a complete frame
        let mut c = b.clone();
        c[9] ^= 1;
        assert_eq!(complete_len(&c), 0);
    }

    #[test]
    fn typed_headers() {
        // name "n", type 4 (integer) 7; "b", type 0 (true); "s", type 3 (short) 2
        let h: Vec<u8> = [
            &[1, b'n', 4, 0, 0, 0, 7][..],
            &[1, b'b', 0][..],
            &[1, b's', 3, 0, 2][..],
        ]
        .concat();
        let parsed = parse_headers(&h).unwrap();
        assert_eq!(parsed["n"], HeaderValue::Int(7));
        assert_eq!(parsed["b"], HeaderValue::Bool(true));
        assert_eq!(parsed["s"], HeaderValue::Int(2));
        assert!(parse_headers(&[1, b'x', 42]).is_err());
        assert!(parse_headers(&[1, b'x', 7, 0, 9, b'a']).is_err());
    }
}
