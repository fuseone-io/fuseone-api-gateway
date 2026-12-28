// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A single decoding decision for response-rewrite, script and data-masking.
//! Header filters all run before body filters. Removing Content-Encoding
//! must not hide the pending decoder from a later masking rule.
use crate::metrics::metrics;
use crate::plugins::{PluginCtx, ResponseHeader};
use std::io::Read;

/// The largest body a filter that needs it whole may take: response-rewrite's
/// default, and the most data-masking and xml-json accept.
pub(crate) const MASK_LIMIT: usize = 64 << 20;

/// Why a response body was discarded, as `fuseone_gw_response_body_discarded_total`
/// labels it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Discard {
    /// An encoding the gateway does not decode.
    UnsupportedEncoding,
    /// More bytes came than the filters' limit.
    TooLarge,
    /// The decoded body would pass the limit.
    DecodedTooLarge,
    /// The body does not decode (truncated or corrupt).
    Undecodable,
}

impl Discard {
    pub fn label(self) -> &'static str {
        match self {
            Discard::UnsupportedEncoding => "unsupported_encoding",
            Discard::TooLarge => "too_large",
            Discard::DecodedTooLarge => "decoded_too_large",
            Discard::Undecodable => "undecodable",
        }
    }
}

/// Discards the response body: later filters get nothing. Counted and
/// logged once, by reason; the content is never logged.
pub(crate) fn discard(ctx: &mut PluginCtx, why: Discard) {
    if ctx.response_body_discarded.is_none() {
        ctx.response_body_discarded = Some(why);
        metrics()
            .response_body_discarded
            .with_label_values(&[why.label()])
            .inc();
        log::warn!("response body discarded: {}", why.label());
    }
}

pub(super) fn remember(resp: &ResponseHeader, ctx: &mut PluginCtx) {
    let mut values = resp.headers.get_all("content-encoding").iter();
    let Some(first) = values.next() else { return };
    // A list of codings, including repeated header fields, requires
    // multiple decoders. Treat it as unsupported, never as its first value.
    let name = if values.next().is_none() && ctx.response_encoding.is_none() {
        first
            .to_str()
            .unwrap_or_default()
            .trim()
            .to_ascii_lowercase()
    } else {
        String::new()
    };
    ctx.response_encoding = Some(name);
}

pub(super) fn supported(ctx: &PluginCtx) -> bool {
    matches!(
        ctx.response_encoding.as_deref(),
        None | Some("identity" | "gzip" | "x-gzip" | "deflate" | "br")
    )
}

fn bounded(mut reader: impl Read, limit: usize) -> Result<Vec<u8>, Discard> {
    let mut out = Vec::new();
    reader
        .by_ref()
        .take(limit as u64)
        .read_to_end(&mut out)
        .map_err(|_| Discard::Undecodable)?;
    // Check the end marker without growing a full buffer by one byte.
    if out.len() == limit {
        match reader.read(&mut [0]) {
            Ok(0) => {}
            Ok(_) => return Err(Discard::DecodedTooLarge),
            Err(_) => return Err(Discard::Undecodable),
        }
    }
    Ok(out)
}

// The Read adapters can report EOF on a truncated deflate stream. Require
// an actual end marker and keep the decompressed output within the limit.
fn inflate(input: &[u8], zlib: bool, limit: usize) -> Result<Vec<u8>, Discard> {
    use flate2::{Decompress, FlushDecompress, Status};
    let mut decoder = Decompress::new(zlib);
    let mut chunk = [0; 8192];
    let mut out = Vec::new();
    loop {
        let offset = decoder.total_in() as usize;
        let room = chunk.len().min((limit - out.len()).saturating_add(1));
        let status =
            match decoder.decompress(&input[offset..], &mut chunk[..room], FlushDecompress::None) {
                Ok(status) => status,
                // Some servers omit the zlib wrapper. Retry only on a format error,
                // never on overflow or after decoding part of the wrapped stream.
                Err(_) if zlib && decoder.total_out() == 0 => return inflate(input, false, limit),
                Err(_) => return Err(Discard::Undecodable),
            };
        let produced = decoder.total_out() as usize - out.len();
        if produced > limit - out.len() {
            return Err(Discard::DecodedTooLarge);
        }
        out.extend_from_slice(&chunk[..produced]);
        if status == Status::StreamEnd {
            if decoder.total_in() as usize == input.len() {
                return Ok(out);
            }
            return Err(Discard::Undecodable);
        }
        if produced == 0 && decoder.total_in() as usize == offset {
            return Err(Discard::Undecodable);
        }
    }
}

pub(super) fn decode_once(body: &mut Vec<u8>, ctx: &mut PluginCtx, max: usize) -> bool {
    if ctx.response_body_discarded.is_some() {
        body.clear();
        return false;
    }
    let Some(encoding) = ctx.response_encoding.take() else {
        return true;
    };
    let limit = ctx.response_mask_limit.map_or(max, |bound| max.min(bound));
    let input = body.as_slice();
    let result = match encoding.as_str() {
        // nothing to decode, nothing to count as decoded
        "identity" if input.len() <= limit => return true,
        "identity" => Err(Discard::TooLarge),
        "gzip" | "x-gzip" => bounded(flate2::read::MultiGzDecoder::new(input), limit),
        "br" => bounded(brotli::Decompressor::new(input, 4096), limit),
        "deflate" => inflate(input, true, limit),
        _ => Err(Discard::UnsupportedEncoding),
    };
    match result {
        Ok(plain) => {
            *body = plain;
            metrics()
                .response_body_size
                .with_label_values(&["decoded"])
                .observe(body.len() as f64);
            true
        }
        Err(why) => {
            discard(ctx, why);
            body.clear();
            false
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use flate2::{
        write::{DeflateEncoder, GzEncoder, ZlibEncoder},
        Compression,
    };
    use std::io::Write;

    #[test]
    fn decoded_limit_includes_exact_fit_and_rejects_one_byte_more() {
        let plain = [b'a'; 64];
        let mut gz = GzEncoder::new(Vec::new(), Compression::default());
        let mut z = ZlibEncoder::new(Vec::new(), Compression::default());
        let mut raw = DeflateEncoder::new(Vec::new(), Compression::default());
        let mut br = brotli::CompressorWriter::new(Vec::new(), 4096, 5, 22);
        gz.write_all(&plain).unwrap();
        z.write_all(&plain).unwrap();
        raw.write_all(&plain).unwrap();
        br.write_all(&plain).unwrap();
        let gzip = gz.finish().unwrap();
        for (name, input) in [
            ("gzip", gzip.clone()),
            ("x-gzip", gzip),
            ("br", br.into_inner()),
            ("deflate", z.finish().unwrap()),
            ("deflate", raw.finish().unwrap()),
            ("identity", plain.to_vec()),
        ] {
            for (max, mask_limit, ok) in
                [(64, None, true), (63, None, false), (128, Some(63), false)]
            {
                let mut ctx = PluginCtx {
                    response_encoding: Some(name.into()),
                    response_mask_limit: mask_limit,
                    ..PluginCtx::default()
                };
                let mut out = input.clone();
                assert_eq!(decode_once(&mut out, &mut ctx, max), ok, "{name}");
                assert_eq!(ctx.response_body_discarded.is_some(), !ok);
                if ok {
                    assert_eq!(out, plain);
                } else {
                    assert!(out.is_empty());
                }
            }
        }
    }
}
