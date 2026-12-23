// SPDX-License-Identifier: Apache-2.0 AND MIT
// Copyright 2026 FuseOne. Ported to Rust from Apache APISIX 3.21's grpc-transcode
// (apisix/plugins/grpc-transcode/), licensed to the Apache Software Foundation
// (ASF) under one or more contributor license agreements, Apache License 2.0
// (see NOTICE), and from the behavior of lua-protobuf (Copyright (c) 2018
// Xavier Wang, MIT) and lua-cjson (Copyright (c) 2010-2012 Mark Pulford, MIT);
// see THIRD-PARTY-NOTICES.txt. Changes: rewritten in Rust.

//! What APISIX's grpc-transcode does with lua-protobuf and cjson, ported:
//! request arguments become a Lua table, `util.map_message` picks the
//! input message's fields from it, `pb.encode` writes them; the answer is
//! `pb.decode`d with the route's `pb_option` and written by cjson. Every
//! coercion here (numbers in strings, Lua truthiness, field numbers as table
//! keys...) was measured against APISIX 3.21 on the bench.

use crate::lua::lua_number;
use prost_reflect::{FieldDescriptor, Kind, MessageDescriptor, Syntax, Value};

/// A Lua value, as cjson and ngx.req.get_uri_args make them.
#[derive(Debug, Clone, PartialEq)]
pub enum Lua {
    Nil,
    Bool(bool),
    /// `cjson.null`, a light userdata: truthy, of no other type.
    Null,
    Num(f64),
    Str(Vec<u8>),
    Table(Table),
    /// A function of the string library, which indexing a string gives.
    Func,
}

/// A Lua table: its array part (keys 1..n) and its string keys.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Table {
    pub arr: Vec<Lua>,
    pub hash: Vec<(String, Lua)>,
}

impl Table {
    fn get(&self, key: &str) -> Lua {
        self.hash
            .iter()
            .find(|(k, _)| k == key)
            .map_or(Lua::Nil, |(_, v)| v.clone())
    }

    fn set(&mut self, key: &str, v: Lua) {
        let at = self.hash.iter().position(|(k, _)| k == key);
        match (at, v) {
            (Some(i), Lua::Nil) => {
                self.hash.remove(i);
            }
            (None, Lua::Nil) => {}
            (Some(i), v) => self.hash[i].1 = v,
            (None, v) => self.hash.push((key.to_string(), v)),
        }
    }
}

fn truthy(v: &Lua) -> bool {
    !matches!(v, Lua::Nil | Lua::Bool(false))
}

/// Why a request cannot be encoded: a Lua error in `map_message` (500) or
/// an encoding failure (400).
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Fail {
    Internal,
    Encode,
}

/// `cjson.decode`'s value.
pub fn from_json(v: &serde_json::Value) -> Lua {
    use serde_json::Value as J;
    match v {
        J::Null => Lua::Null,
        J::Bool(b) => Lua::Bool(*b),
        J::Number(n) => Lua::Num(n.as_f64().unwrap_or(0.0)),
        J::String(s) => Lua::Str(s.as_bytes().to_vec()),
        J::Array(a) => Lua::Table(Table {
            arr: a.iter().map(from_json).collect(),
            hash: Vec::new(),
        }),
        J::Object(o) => Lua::Table(Table {
            arr: Vec::new(),
            hash: o.iter().map(|(k, v)| (k.clone(), from_json(v))).collect(),
        }),
    }
}

/// Arguments nginx parses at most.
const MAX_ARGS: usize = 100;

/// `ngx.req.get_uri_args` (and `get_post_args`) over decoded arguments: a
/// key without `=` is `true`, a repeated key a list.
pub fn from_args(args: Vec<(String, Option<String>)>) -> Lua {
    let mut t = Table::default();
    for (k, v) in args.into_iter().take(MAX_ARGS) {
        let v = v.map_or(Lua::Bool(true), |v| Lua::Str(v.into_bytes()));
        match t.get(&k) {
            Lua::Nil => t.set(&k, v),
            Lua::Table(mut list) => {
                list.arr.push(v);
                t.set(&k, Lua::Table(list));
            }
            first => t.set(
                &k,
                Lua::Table(Table {
                    arr: vec![first, v],
                    hash: Vec::new(),
                }),
            ),
        }
    }
    Lua::Table(t)
}

/// The string library: what indexing a string with these names gives.
const STRING_LIB: &[&str] = &[
    "byte", "char", "dump", "find", "format", "gmatch", "gsub", "len", "lower", "match", "rep",
    "reverse", "sub", "upper",
];

/// `t[name]`: a Lua error unless `t` is a table (or a string).
fn index(t: &Lua, name: &str) -> Result<Lua, Fail> {
    match t {
        Lua::Table(t) => Ok(t.get(name)),
        Lua::Str(_) if STRING_LIB.contains(&name) => Ok(Lua::Func),
        Lua::Str(_) => Ok(Lua::Nil),
        _ => Err(Fail::Internal),
    }
}

/// LuaJIT's `tonumber` of a string: surrounding spaces, a sign, decimal or
/// hexadecimal (with a binary exponent), `inf`, `infinity` and `nan`.
fn str2number(s: &[u8]) -> Option<f64> {
    let space = |c: &u8| matches!(c, b' ' | b'\t' | b'\n' | 0x0b | 0x0c | b'\r');
    let start = s.iter().position(|c| !space(c))?;
    let end = s.iter().rposition(|c| !space(c))? + 1;
    let s = std::str::from_utf8(&s[start..end]).ok()?;
    let (neg, s) = match s.as_bytes().first() {
        Some(b'-') => (true, &s[1..]),
        Some(b'+') => (false, &s[1..]),
        _ => (false, s),
    };
    let v = if ["inf", "infinity"]
        .iter()
        .any(|w| s.eq_ignore_ascii_case(w))
    {
        f64::INFINITY
    } else if s.eq_ignore_ascii_case("nan") {
        f64::NAN
    } else if let Some(h) = s.strip_prefix("0x").or_else(|| s.strip_prefix("0X")) {
        hex_number(h)?
    } else {
        let b = s.as_bytes();
        let mut i = 0;
        let digits = |i: &mut usize| {
            let from = *i;
            while *i < b.len() && b[*i].is_ascii_digit() {
                *i += 1;
            }
            *i - from
        };
        let mut n = digits(&mut i);
        if i < b.len() && b[i] == b'.' {
            i += 1;
            n += digits(&mut i);
        }
        if n == 0 {
            return None;
        }
        if i < b.len() && (b[i] == b'e' || b[i] == b'E') {
            i += 1;
            if i < b.len() && (b[i] == b'+' || b[i] == b'-') {
                i += 1;
            }
            if digits(&mut i) == 0 {
                return None;
            }
        }
        if i != b.len() {
            return None;
        }
        s.parse().ok()?
    };
    Some(if neg { -v } else { v })
}

fn hex_number(h: &str) -> Option<f64> {
    let (mant, exp) = match h.find(['p', 'P']) {
        Some(i) => (&h[..i], Some(&h[i + 1..])),
        None => (h, None),
    };
    let (int, frac) = mant.split_once('.').unwrap_or((mant, ""));
    if int.len() + frac.len() == 0 {
        return None;
    }
    let mut v = 0f64;
    for c in int.chars().chain(frac.chars()) {
        v = v * 16.0 + c.to_digit(16)? as f64;
    }
    let mut e = -4 * frac.len() as i32;
    if let Some(x) = exp {
        let digits = x.strip_prefix(['+', '-']).unwrap_or(x);
        if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
            return None;
        }
        e = e.saturating_add(x.parse::<i32>().unwrap_or(if x.starts_with('-') {
            i32::MIN
        } else {
            i32::MAX
        }));
    }
    Some(v * 2f64.powi(e))
}

fn tonumber(v: &Lua) -> Option<f64> {
    match v {
        Lua::Num(n) => Some(*n),
        Lua::Str(s) => str2number(s),
        _ => None,
    }
}

/// `util.get_from_request`: an int32 goes through `tonumber`.
fn get_from_request(t: &Lua, name: &str, f: &FieldDescriptor) -> Result<Lua, Fail> {
    let v = index(t, name)?;
    if truthy(&v) && f.kind() == Kind::Int32 {
        return Ok(tonumber(&v).map_or(Lua::Nil, Lua::Num));
    }
    Ok(v)
}

/// lua-protobuf lists a type's fields by number.
fn fields(m: &MessageDescriptor) -> Vec<FieldDescriptor> {
    let mut f: Vec<_> = m.fields().collect();
    f.sort_by_key(|f| f.number());
    f
}

/// `util.map_message`: the input message's fields picked from the request
/// table. (APISIX's `sub` outlives each field, so a map field can add its
/// entries to the table of the field lua-protobuf listed before it; that
/// order is its hash table's, and the leak is not reproduced: each field
/// is mapped on its own.)
fn map_message(m: &MessageDescriptor, t: &Lua, real_key: Option<&str>) -> Result<Table, Fail> {
    let mut request = Table::default();
    for f in fields(m) {
        let name = f.name();
        let Kind::Message(ty) = f.kind() else {
            let name = real_key.unwrap_or(name);
            match get_from_request(t, name, &f)? {
                // `get_from_request(...) or default_values[name]`
                Lua::Bool(false) => request.set(name, Lua::Nil),
                v => request.set(name, v),
            }
            continue;
        };
        let v = index(t, name)?;
        let sub = match &v {
            Lua::Nil => Lua::Nil,
            Lua::Table(list) if list.hash.is_empty() => {
                let mut arr = Vec::with_capacity(list.arr.len());
                for value in &list.arr {
                    arr.push(match value {
                        Lua::Table(_) => Lua::Table(map_message(&ty, value, None)?),
                        v => v.clone(),
                    });
                }
                Lua::Table(Table {
                    arr,
                    hash: Vec::new(),
                })
            }
            Lua::Table(obj) if f.is_map() => {
                let mut map = Table::default();
                for (k, _) in &obj.hash {
                    let entry = map_message(&ty, &v, Some(k))?;
                    map.set(k, entry.get(k));
                }
                Lua::Table(map)
            }
            Lua::Table(_) => Lua::Table(map_message(&ty, &v, None)?),
            // table.isarray on anything else
            _ => return Err(Fail::Internal),
        };
        request.set(name, sub);
    }
    Ok(request)
}

/// The protobuf body of the input message built from the request table.
pub fn request(input: &MessageDescriptor, req: &Lua) -> Result<Vec<u8>, Fail> {
    let table = map_message(input, req, None)?;
    let mut out = Vec::new();
    encode_message(input, &table, &mut out).map_err(|_| Fail::Encode)?;
    Ok(out)
}

struct Bad;

fn varint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push(v as u8 | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

fn tag(out: &mut Vec<u8>, number: u32, wire: u8) {
    varint(out, (u64::from(number) << 3) | u64::from(wire));
}

fn bytes_field(out: &mut Vec<u8>, number: u32, b: &[u8]) {
    tag(out, number, 2);
    varint(out, b.len() as u64);
    out.extend_from_slice(b);
}

/// 2^63 and 2^64.
const TWO_63: f64 = 9_223_372_036_854_775_808.0;
const TWO_64: f64 = 18_446_744_073_709_551_616.0;

/// `(int64_t)n` on x86: out of range and NaN give INT64_MIN.
fn x86_i64(n: f64) -> i64 {
    if n.is_nan() || n >= TWO_63 || n < -TWO_63 {
        i64::MIN
    } else {
        n as i64
    }
}

/// lua-protobuf's number to integer: `[-2^63, 2^64)`, toward zero.
fn num_to_int(n: f64) -> Result<u64, Bad> {
    if n < -TWO_63 || n >= TWO_64 {
        return Err(Bad);
    }
    Ok(if n >= TWO_63 {
        n as u64
    } else {
        x86_i64(n) as u64
    })
}

/// lua-protobuf's integer of a value: a number, a string Lua reads as one,
/// or `#`, `+` and `-` signs before hexadecimal or decimal digits.
fn to_int(v: &Lua) -> Result<u64, Bad> {
    match v {
        Lua::Num(n) => num_to_int(*n),
        Lua::Str(s) => {
            if let Some(n) = str2number(s) {
                return num_to_int(n);
            }
            let mut s = &s[..];
            let mut neg = false;
            while let Some((c, rest)) = s.split_first() {
                match c {
                    b'#' | b'+' => {}
                    b'-' => neg = !neg,
                    _ => break,
                }
                s = rest;
            }
            let mut n = 0u64;
            if let Some(h) = s.strip_prefix(b"0x").or_else(|| s.strip_prefix(b"0X")) {
                for c in h {
                    n = n
                        .wrapping_mul(16)
                        .wrapping_add((*c as char).to_digit(16).ok_or(Bad)? as u64);
                }
            } else {
                for c in s {
                    n = n
                        .wrapping_mul(10)
                        .wrapping_add((*c as char).to_digit(10).ok_or(Bad)? as u64);
                }
            }
            Ok(if neg { n.wrapping_neg() } else { n })
        }
        _ => Err(Bad),
    }
}

fn to_float(v: &Lua) -> Result<f64, Bad> {
    tonumber(v)
        .filter(|_| matches!(v, Lua::Num(_) | Lua::Str(_)))
        .ok_or(Bad)
}

/// A scalar's encoding: its wire type, its bytes, and whether it is the
/// type's zero (which proto3 leaves out).
fn scalar(kind: &Kind, v: &Lua) -> Result<(u8, Vec<u8>, bool), Bad> {
    let mut b = Vec::new();
    let w = match kind {
        Kind::String | Kind::Bytes => {
            let Lua::Str(s) = v else { return Err(Bad) };
            varint(&mut b, s.len() as u64);
            b.extend_from_slice(s);
            return Ok((2, b, s.is_empty()));
        }
        Kind::Bool => {
            let t = truthy(v);
            b.push(t as u8);
            return Ok((0, b, !t));
        }
        Kind::Double => {
            let n = to_float(v)?;
            b.extend_from_slice(&n.to_le_bytes());
            return Ok((1, b, n == 0.0));
        }
        Kind::Float => {
            let n = to_float(v)? as f32;
            b.extend_from_slice(&n.to_le_bytes());
            return Ok((5, b, n == 0.0));
        }
        Kind::Enum(e) => {
            let n = match v {
                Lua::Num(n) => x86_i64(*n),
                Lua::Str(s) => match std::str::from_utf8(s)
                    .ok()
                    .and_then(|s| e.get_value_by_name(s))
                {
                    Some(value) => i64::from(value.number()),
                    None => to_int(v)? as i64,
                },
                _ => return Err(Bad),
            };
            let n = n as i32;
            varint(&mut b, n as i64 as u64);
            return Ok((0, b, n == 0));
        }
        _ => to_int(v)?,
    };
    match kind {
        Kind::Int32 => varint(&mut b, w as i32 as i64 as u64),
        Kind::Uint32 => varint(&mut b, u64::from(w as u32)),
        Kind::Sint32 => {
            let n = w as i32;
            varint(&mut b, u64::from(((n << 1) ^ (n >> 31)) as u32))
        }
        Kind::Sint64 => {
            let n = w as i64;
            varint(&mut b, ((n << 1) ^ (n >> 63)) as u64)
        }
        Kind::Fixed32 | Kind::Sfixed32 => {
            b.extend_from_slice(&(w as u32).to_le_bytes());
            return Ok((5, b, w as u32 == 0));
        }
        Kind::Fixed64 | Kind::Sfixed64 => {
            b.extend_from_slice(&w.to_le_bytes());
            return Ok((1, b, w == 0));
        }
        // int64, uint64
        _ => varint(&mut b, w),
    }
    let zero = match kind {
        Kind::Int32 | Kind::Uint32 | Kind::Sint32 => w as u32 == 0,
        _ => w == 0,
    };
    Ok((0, b, zero))
}

/// One value of a field, with its tag.
fn value(
    f: &FieldDescriptor,
    kind: &Kind,
    v: &Lua,
    skip_zero: bool,
    out: &mut Vec<u8>,
) -> Result<(), Bad> {
    if let Kind::Message(m) = kind {
        let Lua::Table(t) = v else { return Err(Bad) };
        let mut body = Vec::new();
        encode_message(m, t, &mut body)?;
        bytes_field(out, f.number(), &body);
        return Ok(());
    }
    let (wire, b, zero) = scalar(kind, v)?;
    if !(skip_zero && zero) {
        tag(out, f.number(), wire);
        out.extend_from_slice(&b);
    }
    Ok(())
}

fn encode_field(f: &FieldDescriptor, v: &Lua, out: &mut Vec<u8>) -> Result<(), Bad> {
    if *v == Lua::Bool(false) {
        return Ok(());
    }
    let kind = f.kind();
    if f.is_map() {
        let (Lua::Table(t), Kind::Message(entry)) = (v, &kind) else {
            return Err(Bad);
        };
        let (kf, vf) = (entry.map_entry_key_field(), entry.map_entry_value_field());
        let keys = (1..=t.arr.len())
            .map(|i| Lua::Num(i as f64))
            .chain(t.hash.iter().map(|(k, _)| Lua::Str(k.as_bytes().to_vec())));
        let values = t.arr.iter().chain(t.hash.iter().map(|(_, v)| v));
        for (k, v) in keys.zip(values) {
            let mut e = Vec::new();
            value(&kf, &kf.kind(), &k, false, &mut e)?;
            value(&vf, &vf.kind(), v, false, &mut e)?;
            bytes_field(out, f.number(), &e);
        }
        return Ok(());
    }
    if f.is_list() {
        let Lua::Table(t) = v else { return Err(Bad) };
        if f.is_packed() {
            let mut body = Vec::new();
            for v in &t.arr {
                body.extend_from_slice(&scalar(&kind, v)?.1);
            }
            if !body.is_empty() {
                bytes_field(out, f.number(), &body);
            }
        } else {
            for v in &t.arr {
                value(f, &kind, v, false, out)?;
            }
        }
        return Ok(());
    }
    let proto3 = f.parent_file().syntax() == Syntax::Proto3;
    value(f, &kind, v, proto3 && !f.supports_presence(), out)
}

/// `pb.encode`: string keys name fields, unknown names are ignored; a
/// table with an array part is refused.
fn encode_message(m: &MessageDescriptor, t: &Table, out: &mut Vec<u8>) -> Result<(), Bad> {
    if !t.arr.is_empty() {
        return Err(Bad);
    }
    for (k, v) in &t.hash {
        if let Some(f) = m.get_field_by_name(k) {
            encode_field(&f, v, out)?;
        }
    }
    Ok(())
}

/// `pb_option`, applied in sorted order over APISIX's defaults.
#[derive(Debug, Clone, PartialEq)]
pub struct Options {
    pub enum_as_name: bool,
    pub int64: Int64,
    pub defaults: Defaults,
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Int64 {
    Number,
    String,
    HexString,
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Defaults {
    Auto,
    Use,
    Metatable,
    None,
}

/// The options `pb_option` takes.
pub const OPTIONS: &[&str] = &[
    "enum_as_name",
    "enum_as_value",
    "int64_as_number",
    "int64_as_string",
    "int64_as_hexstring",
    "auto_default_values",
    "no_default_values",
    "use_default_values",
    "use_default_metatable",
    "enable_hooks",
    "disable_hooks",
];

impl Options {
    pub fn new(list: &[String]) -> Options {
        let mut o = Options {
            enum_as_name: true,
            int64: Int64::Number,
            defaults: Defaults::Auto,
        };
        let mut list = list.to_vec();
        list.sort();
        for opt in &list {
            match opt.as_str() {
                "enum_as_name" => o.enum_as_name = true,
                "enum_as_value" => o.enum_as_name = false,
                "int64_as_number" => o.int64 = Int64::Number,
                "int64_as_string" => o.int64 = Int64::String,
                "int64_as_hexstring" => o.int64 = Int64::HexString,
                "auto_default_values" => o.defaults = Defaults::Auto,
                "no_default_values" => o.defaults = Defaults::None,
                "use_default_values" => o.defaults = Defaults::Use,
                "use_default_metatable" => o.defaults = Defaults::Metatable,
                _ => {}
            }
        }
        o
    }
}

/// A decoded value, as the Lua table cjson then writes.
#[derive(Debug, Clone, PartialEq)]
enum Out {
    Bool(bool),
    Num(f64),
    Str(Vec<u8>),
    /// A table with the array metatable: a list.
    List(Vec<Out>),
    /// A message: field names to values.
    Message(Vec<(String, Out)>),
    /// A map: any keys.
    Map(Vec<(Out, Out)>),
}

struct Reader<'a> {
    b: &'a [u8],
}

impl<'a> Reader<'a> {
    fn varint(&mut self) -> Result<u64, Bad> {
        let mut v = 0u64;
        for i in 0..10 {
            let (&c, rest) = self.b.split_first().ok_or(Bad)?;
            self.b = rest;
            v |= u64::from(c & 0x7f) << (7 * i);
            if c < 0x80 {
                return Ok(v);
            }
        }
        Err(Bad)
    }

    fn take(&mut self, n: usize) -> Result<&'a [u8], Bad> {
        if n > self.b.len() {
            return Err(Bad);
        }
        let (a, rest) = self.b.split_at(n);
        self.b = rest;
        Ok(a)
    }

    fn skip(&mut self, wire: u8, number: u32) -> Result<(), Bad> {
        match wire {
            0 => self.varint().map(drop),
            1 => self.take(8).map(drop),
            2 => {
                let n = self.varint()? as usize;
                self.take(n).map(drop)
            }
            3 => loop {
                let key = self.varint()?;
                let (n, w) = ((key >> 3) as u32, (key & 7) as u8);
                if w == 4 {
                    return if n == number { Ok(()) } else { Err(Bad) };
                }
                self.skip(w, n)?;
            },
            5 => self.take(4).map(drop),
            _ => Err(Bad),
        }
    }
}

fn wire_of(kind: &Kind) -> u8 {
    match kind {
        Kind::Double | Kind::Fixed64 | Kind::Sfixed64 => 1,
        Kind::Float | Kind::Fixed32 | Kind::Sfixed32 => 5,
        Kind::String | Kind::Bytes | Kind::Message(_) => 2,
        _ => 0,
    }
}

/// How lua-protobuf pushes a 64-bit integer.
fn int64(n: i64, unsigned: bool, mode: Int64) -> Out {
    if mode == Int64::Number
        || !((unsigned && n < 0) || n < i64::from(i32::MIN) || n > i64::from(u32::MAX))
    {
        return Out::Num(n as f64);
    }
    let neg = !unsigned && n < 0;
    let u = if neg { n.unsigned_abs() } else { n as u64 };
    let digits = if mode == Int64::String {
        u.to_string()
    } else {
        format!("0x{u:X}")
    };
    Out::Str(format!("#{}{digits}", if neg { "-" } else { "" }).into_bytes())
}

fn enum_out(e: &prost_reflect::EnumDescriptor, n: i32, opts: &Options) -> Out {
    match e.get_value(n) {
        Some(v) if opts.enum_as_name => Out::Str(v.name().as_bytes().to_vec()),
        _ => Out::Num(f64::from(n)),
    }
}

/// One scalar of the wire.
fn read_scalar(kind: &Kind, r: &mut Reader, opts: &Options) -> Result<Out, Bad> {
    Ok(match kind {
        Kind::Double => Out::Num(f64::from_le_bytes(r.take(8)?.try_into().map_err(|_| Bad)?)),
        Kind::Float => Out::Num(f64::from(f32::from_le_bytes(
            r.take(4)?.try_into().map_err(|_| Bad)?,
        ))),
        Kind::Fixed32 => Out::Num(f64::from(u32::from_le_bytes(
            r.take(4)?.try_into().map_err(|_| Bad)?,
        ))),
        Kind::Sfixed32 => Out::Num(f64::from(i32::from_le_bytes(
            r.take(4)?.try_into().map_err(|_| Bad)?,
        ))),
        Kind::Fixed64 => int64(
            i64::from_le_bytes(r.take(8)?.try_into().map_err(|_| Bad)?),
            true,
            opts.int64,
        ),
        Kind::Sfixed64 => int64(
            i64::from_le_bytes(r.take(8)?.try_into().map_err(|_| Bad)?),
            false,
            opts.int64,
        ),
        Kind::String | Kind::Bytes => {
            let n = r.varint()? as usize;
            Out::Str(r.take(n)?.to_vec())
        }
        Kind::Message(_) => return Err(Bad),
        _ => {
            let v = r.varint()?;
            match kind {
                Kind::Bool => Out::Bool(v != 0),
                Kind::Int32 => Out::Num(f64::from(v as i32)),
                Kind::Uint32 => Out::Num(f64::from(v as u32)),
                Kind::Sint32 => {
                    let v = v as u32;
                    Out::Num(f64::from((v >> 1) as i32 ^ -((v & 1) as i32)))
                }
                Kind::Int64 => int64(v as i64, false, opts.int64),
                Kind::Uint64 => int64(v as i64, true, opts.int64),
                Kind::Sint64 => int64((v >> 1) as i64 ^ -((v & 1) as i64), false, opts.int64),
                Kind::Enum(e) => enum_out(e, v as i32, opts),
                _ => return Err(Bad),
            }
        }
    })
}

enum Slot {
    One(Out),
    /// A message's bytes: occurrences merge.
    Message(Vec<u8>),
    List(Vec<Out>),
    Map(Vec<(Out, Out)>),
}

fn default_of(f: &FieldDescriptor, opts: &Options) -> Option<Out> {
    Some(match f.default_value() {
        Value::Bool(b) => Out::Bool(b),
        Value::I32(n) => Out::Num(f64::from(n)),
        Value::U32(n) => Out::Num(f64::from(n)),
        Value::I64(n) => int64(n, false, opts.int64),
        Value::U64(n) => int64(n as i64, true, opts.int64),
        Value::F32(n) => Out::Num(f64::from(n)),
        Value::F64(n) => Out::Num(n),
        Value::String(s) => Out::Str(s.into_bytes()),
        Value::Bytes(b) => Out::Str(b.to_vec()),
        Value::EnumNumber(n) => match f.kind() {
            Kind::Enum(e) => enum_out(&e, n, opts),
            _ => return None,
        },
        _ => return None,
    })
}

fn decode_message(
    m: &MessageDescriptor,
    bytes: &[u8],
    opts: &Options,
    depth: usize,
) -> Result<Out, Bad> {
    if depth > 100 {
        return Err(Bad);
    }
    let mut slots: Vec<(FieldDescriptor, Slot)> = Vec::new();
    let mut r = Reader { b: bytes };
    while !r.b.is_empty() {
        let key = r.varint()?;
        let (number, wire) = ((key >> 3) as u32, (key & 7) as u8);
        let Some(f) = m.get_field(number) else {
            // lua-protobuf's pb_skipvalue: when the value cannot be skipped
            // (a group without its end, a length past the end), reading goes
            // on right after the tag
            let mut probe = Reader { b: r.b };
            if probe.skip(wire, number).is_ok() {
                r.b = probe.b;
            }
            continue;
        };
        let at = match slots.iter().position(|(g, _)| g.number() == number) {
            Some(i) => i,
            None => {
                let slot = if f.is_map() {
                    Slot::Map(Vec::new())
                } else if f.is_list() {
                    Slot::List(Vec::new())
                } else if matches!(f.kind(), Kind::Message(_)) {
                    Slot::Message(Vec::new())
                } else {
                    Slot::One(Out::Bool(false))
                };
                slots.push((f.clone(), slot));
                slots.len() - 1
            }
        };
        let kind = f.kind();
        match &mut slots[at].1 {
            Slot::Map(entries) => {
                if wire != 2 {
                    return Err(Bad);
                }
                let n = r.varint()? as usize;
                let Kind::Message(entry) = &kind else {
                    return Err(Bad);
                };
                let (k, v) = map_entry(entry, r.take(n)?, opts, depth + 1)?;
                entries.retain(|(old, _)| !lua_key_eq(old, &k));
                entries.push((k, v));
            }
            Slot::List(items) => match &kind {
                Kind::Message(sub) => {
                    if wire != 2 {
                        return Err(Bad);
                    }
                    let n = r.varint()? as usize;
                    items.push(decode_message(sub, r.take(n)?, opts, depth + 1)?);
                }
                _ if wire == 2 && wire_of(&kind) != 2 => {
                    let n = r.varint()? as usize;
                    let mut packed = Reader { b: r.take(n)? };
                    while !packed.b.is_empty() {
                        items.push(read_scalar(&kind, &mut packed, opts)?);
                    }
                }
                _ if wire == wire_of(&kind) => items.push(read_scalar(&kind, &mut r, opts)?),
                _ => return Err(Bad),
            },
            Slot::Message(acc) => {
                if wire != 2 {
                    return Err(Bad);
                }
                let n = r.varint()? as usize;
                acc.extend_from_slice(r.take(n)?);
            }
            Slot::One(v) => {
                if wire != wire_of(&kind) {
                    return Err(Bad);
                }
                *v = read_scalar(&kind, &mut r, opts)?;
            }
        }
    }
    let proto3 = m.parent_file().syntax() == Syntax::Proto3;
    let defaults = match opts.defaults {
        Defaults::Auto if proto3 => Defaults::Use,
        Defaults::Auto => Defaults::None,
        d => d,
    };
    let mut out = Vec::new();
    for f in fields(m) {
        let value = match slots.iter().position(|(g, _)| g.number() == f.number()) {
            Some(i) => Some(
                match std::mem::replace(&mut slots[i].1, Slot::List(Vec::new())) {
                    Slot::One(v) => v,
                    Slot::List(items) => Out::List(items),
                    Slot::Map(entries) => Out::Map(entries),
                    Slot::Message(bytes) => match f.kind() {
                        Kind::Message(sub) => decode_message(&sub, &bytes, opts, depth + 1)?,
                        _ => return Err(Bad),
                    },
                },
            ),
            None => match defaults {
                Defaults::None => None,
                _ if f.is_map() => Some(Out::Map(Vec::new())),
                _ if f.is_list() => Some(Out::List(Vec::new())),
                Defaults::Metatable => None,
                _ if matches!(f.kind(), Kind::Message(_)) || f.containing_oneof().is_some() => None,
                _ => default_of(&f, opts),
            },
        };
        if let Some(v) = value {
            out.push((f.name().to_string(), v));
        }
    }
    Ok(Out::Message(out))
}

/// A map entry's key and value; a missing one is its type's default.
fn map_entry(
    entry: &MessageDescriptor,
    bytes: &[u8],
    opts: &Options,
    depth: usize,
) -> Result<(Out, Out), Bad> {
    let (kf, vf) = (entry.map_entry_key_field(), entry.map_entry_value_field());
    let (mut k, mut v, mut sub) = (None, None, None::<Vec<u8>>);
    let mut r = Reader { b: bytes };
    while !r.b.is_empty() {
        let key = r.varint()?;
        let (number, wire) = ((key >> 3) as u32, (key & 7) as u8);
        let f = match number {
            1 => &kf,
            2 => &vf,
            _ => {
                r.skip(wire, number)?;
                continue;
            }
        };
        let kind = f.kind();
        if wire != wire_of(&kind) {
            return Err(Bad);
        }
        if let Kind::Message(_) = kind {
            let n = r.varint()? as usize;
            sub.get_or_insert_with(Vec::new)
                .extend_from_slice(r.take(n)?);
        } else if number == 1 {
            k = Some(read_scalar(&kind, &mut r, opts)?);
        } else {
            v = Some(read_scalar(&kind, &mut r, opts)?);
        }
    }
    if let Kind::Message(m) = vf.kind() {
        v = Some(decode_message(
            &m,
            sub.as_deref().unwrap_or_default(),
            opts,
            depth,
        )?);
    }
    let k = k.or_else(|| default_of(&kf, opts)).ok_or(Bad)?;
    let v = v.or_else(|| default_of(&vf, opts)).ok_or(Bad)?;
    Ok((k, v))
}

fn lua_key_eq(a: &Out, b: &Out) -> bool {
    match (a, b) {
        (Out::Num(x), Out::Num(y)) => x == y,
        (Out::Str(x), Out::Str(y)) => x == y,
        (Out::Bool(x), Out::Bool(y)) => x == y,
        _ => false,
    }
}

/// cjson's string: `/` left as is (APISIX turns its escaping off).
fn json_string(s: &[u8], out: &mut Vec<u8>) {
    out.push(b'"');
    for &c in s {
        match c {
            b'"' => out.extend_from_slice(b"\\\""),
            b'\\' => out.extend_from_slice(b"\\\\"),
            b'\n' => out.extend_from_slice(b"\\n"),
            b'\t' => out.extend_from_slice(b"\\t"),
            b'\r' => out.extend_from_slice(b"\\r"),
            0x08 => out.extend_from_slice(b"\\b"),
            0x0c => out.extend_from_slice(b"\\f"),
            c if c < 0x20 || c == 0x7f => out.extend_from_slice(format!("\\u{c:04x}").as_bytes()),
            c => out.push(c),
        }
    }
    out.push(b'"');
}

fn json_number(n: f64, out: &mut Vec<u8>) -> Result<(), Bad> {
    if !n.is_finite() {
        return Err(Bad);
    }
    out.extend_from_slice(lua_number(n).as_bytes());
    Ok(())
}

/// `cjson.encode`, with its rules for tables: one whose keys are all
/// positive integers is an array (holes are `null`, an excessively sparse
/// one an error), an empty one an object.
fn json(v: &Out, out: &mut Vec<u8>) -> Result<(), Bad> {
    match v {
        Out::Bool(b) => out.extend_from_slice(if *b { b"true" } else { b"false" }),
        Out::Num(n) => json_number(*n, out)?,
        Out::Str(s) => json_string(s, out),
        Out::List(items) => {
            out.push(b'[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    out.push(b',');
                }
                json(item, out)?;
            }
            out.push(b']');
        }
        Out::Message(fields) => {
            out.push(b'{');
            for (i, (k, v)) in fields.iter().enumerate() {
                if i > 0 {
                    out.push(b',');
                }
                json_string(k.as_bytes(), out);
                out.push(b':');
                json(v, out)?;
            }
            out.push(b'}');
        }
        Out::Map(entries) => {
            let index = |k: &Out| match k {
                Out::Num(n) if *n >= 1.0 && n.fract() == 0.0 => Some(*n),
                _ => None,
            };
            let max = entries
                .iter()
                .map(|(k, _)| index(k))
                .try_fold(0f64, |m, i| i.map(|i| m.max(i)));
            match max {
                Some(max) if !entries.is_empty() => {
                    if max > 10.0 && max > entries.len() as f64 * 2.0 {
                        return Err(Bad);
                    }
                    out.push(b'[');
                    for i in 1..=max as usize {
                        if i > 1 {
                            out.push(b',');
                        }
                        match entries.iter().find(|(k, _)| index(k) == Some(i as f64)) {
                            Some((_, v)) => json(v, out)?,
                            None => out.extend_from_slice(b"null"),
                        }
                    }
                    out.push(b']');
                }
                _ => {
                    out.push(b'{');
                    for (i, (k, v)) in entries.iter().enumerate() {
                        if i > 0 {
                            out.push(b',');
                        }
                        match k {
                            Out::Str(s) => json_string(s, out),
                            Out::Num(n) => {
                                if !n.is_finite() {
                                    return Err(Bad);
                                }
                                json_string(lua_number(*n).as_bytes(), out)
                            }
                            _ => return Err(Bad),
                        }
                        out.push(b':');
                        json(v, out)?;
                    }
                    out.push(b'}');
                }
            }
        }
    }
    Ok(())
}

pub const DECODE_FAILED: &str = "failed to decode response data by protobuf";
pub const ENCODE_FAILED: &str = "failed to json_encode response body";

/// The answer's message as cjson writes it, or the error text APISIX puts in
/// the body instead.
pub fn response(
    output: &MessageDescriptor,
    bytes: &[u8],
    opts: &Options,
) -> Result<Vec<u8>, &'static str> {
    let decoded = decode_message(output, bytes, opts, 0).map_err(|_| DECODE_FAILED)?;
    let mut out = Vec::new();
    json(&decoded, &mut out).map_err(|_| ENCODE_FAILED)?;
    Ok(out)
}

/// The body `show_status_in_body` makes of a `grpc-status-details-bin`
/// header: `{"error": <the status>}`, its details decoded as `detail` when
/// a type is given (then a list with no items is written `{}`, a Lua table
/// with no array metatable).
pub fn error_status(
    status: &MessageDescriptor,
    bytes: &[u8],
    detail: Option<&MessageDescriptor>,
    opts: &Options,
) -> Result<Vec<u8>, &'static str> {
    // the status has a pb state of its own, with lua-protobuf's defaults
    let Ok(Out::Message(mut fields)) = decode_message(status, bytes, &Options::new(&[]), 0) else {
        return Err("failed to call pb.decode to decode grpc-status-details-bin");
    };
    if let Some(d) = detail {
        if let Some((_, details)) = fields.iter_mut().find(|(k, _)| k == "details") {
            let Out::List(items) = details else {
                return Err(DECODE_FAILED);
            };
            let mut decoded = Vec::with_capacity(items.len());
            for (i, item) in items.iter().enumerate() {
                let value = match item {
                    Out::Message(f) => f.iter().find(|(k, _)| k == "value").map(|(_, v)| v.clone()),
                    _ => None,
                };
                let bytes = match value {
                    Some(Out::Str(b)) => b,
                    _ => Vec::new(),
                };
                let v = decode_message(d, &bytes, opts, 0).map_err(|_| {
                    "failed to call pb.decode to decode details in grpc-status-details-bin"
                })?;
                decoded.push((Out::Num((i + 1) as f64), v));
            }
            *details = Out::Map(decoded);
        }
    }
    let mut out = Vec::new();
    json(
        &Out::Message(vec![("error".into(), Out::Message(fields))]),
        &mut out,
    )
    .map_err(|_| ENCODE_FAILED)?;
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    fn dummy() -> MessageDescriptor {
        let p = super::super::proto::grpcbin();
        p.method("grpcbin.GRPCBin", "DummyUnary").unwrap().input()
    }

    fn opts(list: &[&str]) -> Options {
        Options::new(&list.iter().map(|s| s.to_string()).collect::<Vec<_>>())
    }

    fn default_opts() -> Options {
        opts(&[
            "enum_as_name",
            "int64_as_number",
            "auto_default_values",
            "disable_hooks",
        ])
    }

    /// The bench's grpcbin echoes DummyUnary: what APISIX answers for a JSON body.
    fn echo_with(body: Value, o: &Options) -> Result<Value, u16> {
        let req = request(&dummy(), &from_json(&body)).map_err(|f| match f {
            Fail::Internal => 500u16,
            Fail::Encode => 400,
        })?;
        let out = response(&dummy(), &req, o).map_err(|_| 200u16)?;
        Ok(serde_json::from_slice(&out).unwrap())
    }

    fn echo(body: Value) -> Result<Value, u16> {
        echo_with(body, &default_opts())
    }

    fn field(body: Value, name: &str) -> Result<Value, u16> {
        echo(body).map(|v| v.get(name).cloned().unwrap_or(json!("<absent>")))
    }

    #[test]
    fn proto3_defaults_appear_and_unset_messages_do_not() {
        let v = echo(json!({})).unwrap();
        assert_eq!(
            v,
            json!({"f_string": "", "f_strings": [], "f_int32": 0, "f_int32s": [], "f_enum": "ENUM_0",
                   "f_enums": [], "f_subs": [], "f_bool": false, "f_bools": [], "f_int64": 0,
                   "f_int64s": [], "f_bytes": "", "f_bytess": [], "f_float": 0, "f_floats": []})
        );
        assert_eq!(
            field(json!({"f_sub": {}}), "f_sub"),
            Ok(json!({"f_string": ""}))
        );
        assert_eq!(
            field(json!({"f_sub": {"f_string": "a", "zz": 1}}), "f_sub"),
            Ok(json!({"f_string": "a"}))
        );
        assert_eq!(field(json!({"zz": 1}), "f_string"), Ok(json!("")));
    }

    #[test]
    fn strings_take_strings_only() {
        assert_eq!(field(json!({"f_string": "5"}), "f_string"), Ok(json!("5")));
        assert_eq!(field(json!({"f_string": false}), "f_string"), Ok(json!("")));
        for bad in [
            json!(5),
            json!(true),
            json!(null),
            json!([]),
            json!({}),
            json!(["a"]),
        ] {
            assert_eq!(
                field(json!({"f_string": bad}), "f_string"),
                Err(400),
                "{bad}"
            );
            assert_eq!(field(json!({"f_bytes": bad}), "f_bytes"), Err(400), "{bad}");
        }
    }

    #[test]
    fn int32_goes_through_tonumber_first() {
        let cases = [
            (json!(5), json!(5)),
            (json!(5.5), json!(5)),
            (json!(-1), json!(-1)),
            (json!(2147483648u64), json!(-2147483648)),
            (json!(9007199254740993u64), json!(0)),
            (json!("5"), json!(5)),
            (json!("5.5"), json!(5)),
            (json!("abc"), json!(0)),
            (json!(""), json!(0)),
            (json!("0x10"), json!(16)),
            (json!(" 7"), json!(7)),
            (json!("1e3"), json!(1000)),
            (json!("5abc"), json!(0)),
            (json!(true), json!(0)),
            (json!(null), json!(0)),
            (json!([1]), json!(0)),
            (json!({}), json!(0)),
        ];
        for (input, want) in cases {
            assert_eq!(
                field(json!({"f_int32": input}), "f_int32"),
                Ok(want),
                "{input}"
            );
        }
        assert_eq!(field(json!({"f_int32": 1e20}), "f_int32"), Err(400));
        // a list never survives tonumber
        assert_eq!(
            field(json!({"f_int32s": [1, 2]}), "f_int32s"),
            Ok(json!([]))
        );
        assert_eq!(field(json!({"f_int32s": "abc"}), "f_int32s"), Ok(json!([])));
        assert_eq!(field(json!({"f_int32s": 5}), "f_int32s"), Err(400));
        assert_eq!(field(json!({"f_int32s": "0x10"}), "f_int32s"), Err(400));
    }

    #[test]
    fn int64_parses_strings_as_lua_and_lua_protobuf_do() {
        let cases = [
            (json!(5.5), json!(5)),
            (json!(2147483648u64), json!(2147483648u64)),
            (json!("5.5"), json!(5)),
            (json!(""), json!(0)),
            (json!("0x10"), json!(16)),
            (json!(" 7"), json!(7)),
            (json!("#5"), json!(5)),
            (json!("-0x10"), json!(-16)),
            (json!("+-5"), json!(-5)),
            (json!("1e3"), json!(1000)),
            (json!(false), json!(0)),
        ];
        for (input, want) in cases {
            assert_eq!(
                field(json!({"f_int64": input}), "f_int64"),
                Ok(want),
                "{input}"
            );
        }
        for bad in [
            json!(1e20),
            json!(-9.3e18),
            json!("abc"),
            json!("5abc"),
            json!("ENUM_1"),
            json!(true),
            json!(null),
            json!([]),
            json!({}),
            json!("18446744073709551615"),
        ] {
            assert_eq!(field(json!({"f_int64": bad}), "f_int64"), Err(400), "{bad}");
        }
        // through a double: precision lost, 2^63 wraps
        assert_eq!(
            echo(json!({"f_int64": "9007199254740993"})).unwrap()["f_int64"].as_f64(),
            Some(9.007199254741e15)
        );
        assert_eq!(
            echo(json!({"f_int64": "9223372036854775807"})).unwrap()["f_int64"].as_f64(),
            Some(-9.2233720368548e18)
        );
        assert_eq!(
            field(json!({"f_int64s": ["5", 1]}), "f_int64s"),
            Ok(json!([5, 1]))
        );
        assert_eq!(field(json!({"f_int64s": [null]}), "f_int64s"), Err(400));
        assert_eq!(field(json!({"f_int64s": [false]}), "f_int64s"), Err(400));
    }

    #[test]
    fn luajit_tonumber_reads_inf_nan_and_hex_floats() {
        let ok = |f: &str, v: &str, want: Value| {
            assert_eq!(field(json!({f: v}), f), Ok(want), "{f} {v:?}")
        };
        let bad = |f: &str, v: &str| assert_eq!(field(json!({f: v}), f), Err(400), "{f} {v:?}");
        for (v, want) in [
            ("nan", 0),
            ("1e3", 1000),
            ("+5", 5),
            ("0x1p4", 16),
            (" 5 ", 5),
            ("\t5", 5),
            ("0X10", 16),
            ("1.", 1),
            ("0x", 0),
            ("1e", 0),
            ("-0x10", -16),
        ] {
            ok("f_int32", v, json!(want));
        }
        for v in ["inf", "infinity", "-inf"] {
            bad("f_int32", v);
            bad("f_int64", v);
        }
        assert_eq!(
            echo(json!({"f_int64": "nan"})).unwrap()["f_int64"].as_f64(),
            Some(-9.2233720368548e18)
        );
        for (v, want) in [
            (" 5 ", 5),
            ("#-5", -5),
            ("--5", 5),
            ("0x", 0),
            ("#0x10", 16),
            ("-#5", -5),
        ] {
            ok("f_int64", v, json!(want));
        }
        bad("f_int64", "0xg");
        bad("f_int64", " #5");
        for v in ["inf", "infinity", "nan", "-inf", "INF", "nAn"] {
            assert_eq!(echo(json!({"f_float": v})), Err(200), "{v}");
        }
        for (v, want) in [
            (" 5", json!(5)),
            ("5 ", json!(5)),
            ("1.", json!(1)),
            (".5", json!(0.5)),
            ("0x1p4", json!(16)),
            ("+5", json!(5)),
        ] {
            ok("f_float", v, want);
        }
        bad("f_float", "5abc");
        bad("f_float", "1e");
        // an enum's string is range checked, its number is not
        bad("f_enum", "1e20");
        bad("f_enum", "inf");
        ok("f_enum", "#-1", json!(-1));
        ok("f_enum", "nan", json!("ENUM_0"));
    }

    #[test]
    fn maps_take_their_entries_by_key() {
        let p = super::super::proto::compile(
            "syntax = \"proto3\"; package m;
             message Sub { string f_string = 1; }
             message M { map<string, string> m = 2; Sub s = 7; map<int32, string> mi = 8;
                         map<string, Sub> ms = 14; map<string, int32> n = 3; map<string, bool> b = 4; }
             service S { rpc Call(M) returns (M); }",
        )
        .unwrap();
        let m = p.method("m.S", "Call").unwrap().input();
        let echo_with = |body: Value, o: &Options| -> Result<Value, u16> {
            let req = request(&m, &from_json(&body)).map_err(|f| {
                if f == Fail::Internal {
                    500u16
                } else {
                    400
                }
            })?;
            let out = response(&m, &req, o).map_err(|_| 200u16)?;
            Ok(serde_json::from_slice(&out).unwrap())
        };
        let echo = |body: Value| echo_with(body, &default_opts());
        let empty = json!({"m": {}, "mi": {}, "ms": {}, "n": {}, "b": {}});
        assert_eq!(echo(json!({})), Ok(empty.clone()));
        assert_eq!(
            echo_with(json!({}), &opts(&["use_default_metatable"])),
            Ok(empty.clone())
        );
        assert_eq!(
            echo_with(json!({}), &opts(&["no_default_values"])),
            Ok(json!({}))
        );
        let pick = |body: Value, k: &str| echo(body).map(|v| v[k].clone());
        assert_eq!(
            pick(json!({"m": {"a": "x", "b": "y"}}), "m"),
            Ok(json!({"a": "x", "b": "y"}))
        );
        assert_eq!(pick(json!({"m": []}), "m"), Ok(json!({})));
        assert_eq!(pick(json!({"m": {"a": false}}), "m"), Ok(json!({})));
        assert_eq!(pick(json!({"m": {"a": 5}}), "m"), Err(400));
        assert_eq!(pick(json!({"m": {"a": null}}), "m"), Err(400));
        assert_eq!(pick(json!({"m": "x"}), "m"), Err(500));
        assert_eq!(pick(json!({"mi": {"a": "x"}}), "mi"), Err(400));
        assert_eq!(
            pick(json!({"ms": {"a": {"f_string": "q"}}}), "ms"),
            Ok(json!({"a": {"f_string": "q"}}))
        );
        // a message value is taken as is, not mapped
        assert_eq!(pick(json!({"ms": {"a": {"f_string": 5}}}), "ms"), Err(400));
        assert_eq!(
            pick(json!({"ms": {"a": {}}}), "ms"),
            Ok(json!({"a": {"f_string": ""}}))
        );
        assert_eq!(pick(json!({"ms": {"a": "x"}}), "ms"), Err(400));
        // a scalar value goes through the value's kind: int32 through tonumber
        assert_eq!(pick(json!({"n": {"a": "abc"}}), "n"), Ok(json!({})));
        assert_eq!(pick(json!({"n": {"a": "5.5"}}), "n"), Ok(json!({"a": 5})));
        assert_eq!(pick(json!({"n": {"a": true}}), "n"), Ok(json!({})));
        assert_eq!(pick(json!({"n": {"a": "0x10"}}), "n"), Ok(json!({"a": 16})));
        assert_eq!(
            pick(json!({"b": {"a": "x", "c": 0}}), "b"),
            Ok(json!({"a": true, "c": true}))
        );
        // no leak between fields
        assert_eq!(
            echo(json!({"s": {"f_string": "z"}, "ms": {"k": {"f_string": "v"}}}))
                .map(|v| (v["s"].clone(), v["ms"].clone())),
            Ok((json!({"f_string": "z"}), json!({"k": {"f_string": "v"}})))
        );
        // cjson writes a table of positive integer keys as an array
        assert_eq!(
            pick(json!({"mi": {"1": "x", "2": "y"}}), "mi"),
            Ok(json!(["x", "y"]))
        );
        assert_eq!(
            pick(json!({"mi": {"5": "x"}}), "mi"),
            Ok(json!([null, null, null, null, "x"]))
        );
        assert_eq!(
            pick(json!({"mi": {"-1": "x"}}), "mi"),
            Ok(json!({"-1": "x"}))
        );
        assert_eq!(
            pick(json!({"mi": {"0": "x", "1": "y"}}), "mi"),
            Ok(json!({"0": "x", "1": "y"}))
        );
        // an excessively sparse one cannot be written
        assert_eq!(pick(json!({"mi": {"20": "x"}}), "mi"), Err(200));
    }

    #[test]
    fn field_number_zero_is_skipped_as_unknown() {
        // a grpc-web answer is not unframed: lua-protobuf reads the frame's
        // zero bytes as field 0 values, then 0x03 as a group that never
        // ends, skipped by going on after its tag
        let mut framed = vec![0, 0, 0, 0, 3];
        framed.extend_from_slice(&[0x0a, 1, b'w']);
        let out = response(&dummy(), &framed, &opts(&["no_default_values"])).unwrap();
        assert_eq!(out, br#"{"f_string":"w"}"#);
    }

    #[test]
    fn bool_is_lua_truthiness() {
        for truthy in [
            json!(0),
            json!(""),
            json!("false"),
            json!(null),
            json!([]),
            json!({}),
        ] {
            assert_eq!(
                field(json!({"f_bool": truthy}), "f_bool"),
                Ok(json!(true)),
                "{truthy}"
            );
        }
        assert_eq!(field(json!({"f_bool": false}), "f_bool"), Ok(json!(false)));
        assert_eq!(
            field(json!({"f_bools": [false, null, 1, "a"]}), "f_bools"),
            Ok(json!([false, true, true, true]))
        );
        assert_eq!(field(json!({"f_bools": true}), "f_bools"), Err(400));
    }

    #[test]
    fn floats_and_enums() {
        assert_eq!(
            field(json!({"f_float": 1e20}), "f_float").unwrap().as_f64(),
            Some(1.0000000200409e20)
        );
        assert_eq!(field(json!({"f_float": "0x10"}), "f_float"), Ok(json!(16)));
        assert_eq!(field(json!({"f_float": 1e-50}), "f_float"), Ok(json!(0)));
        assert_eq!(
            field(json!({"f_floats": [0.1]}), "f_floats").unwrap()[0].as_f64(),
            Some(0.10000000149012)
        );
        for bad in [json!("abc"), json!(""), json!(true), json!(null), json!([])] {
            assert_eq!(field(json!({"f_float": bad}), "f_float"), Err(400), "{bad}");
        }
        // cjson cannot write inf or nan
        assert_eq!(echo(json!({"f_float": "inf"})), Err(200));
        assert_eq!(echo(json!({"f_float": 1e39})), Err(200));
        let cases = [
            (json!(5), json!(5)),
            (json!(5.5), json!(5)),
            (json!(2147483648u64), json!(-2147483648)),
            (json!(1e20), json!("ENUM_0")),
            (json!("ENUM_1"), json!("ENUM_1")),
            (json!("5"), json!(5)),
            (json!(""), json!("ENUM_0")),
            (json!("#1"), json!("ENUM_1")),
            (json!("0x10"), json!(16)),
        ];
        for (input, want) in cases {
            assert_eq!(
                field(json!({"f_enum": input}), "f_enum"),
                Ok(want),
                "{input}"
            );
        }
        for bad in [
            json!("abc"),
            json!("ENUM_1 "),
            json!(true),
            json!(null),
            json!({}),
        ] {
            assert_eq!(field(json!({"f_enum": bad}), "f_enum"), Err(400), "{bad}");
        }
        assert_eq!(
            field(json!({"f_enums": [1, "ENUM_2"]}), "f_enums"),
            Ok(json!(["ENUM_1", "ENUM_2"]))
        );
    }

    #[test]
    fn repeated_fields_and_messages() {
        assert_eq!(
            field(json!({"f_strings": ["a"]}), "f_strings"),
            Ok(json!(["a"]))
        );
        assert_eq!(field(json!({"f_strings": {}}), "f_strings"), Ok(json!([])));
        assert_eq!(
            field(json!({"f_strings": false}), "f_strings"),
            Ok(json!([]))
        );
        for bad in [
            json!("x"),
            json!(5),
            json!(null),
            json!([1]),
            json!([false]),
            json!(["a", null]),
        ] {
            assert_eq!(
                field(json!({"f_strings": bad}), "f_strings"),
                Err(400),
                "{bad}"
            );
        }
        assert_eq!(
            field(json!({"f_subs": [{"f_string": "a"}, {}]}), "f_subs"),
            Ok(json!([{"f_string": "a"}, {"f_string": ""}]))
        );
        assert_eq!(
            field(json!({"f_subs": {"f_string": "x"}}), "f_subs"),
            Ok(json!([]))
        );
        assert_eq!(field(json!({"f_subs": [1]}), "f_subs"), Err(400));
        assert_eq!(field(json!({"f_subs": [false]}), "f_subs"), Err(400));
        assert_eq!(
            field(json!({"f_subs": [{"f_string": 5}]}), "f_subs"),
            Err(400)
        );
        // map_message's table.isarray on a value that is no table: a Lua error
        for bad in [json!("x"), json!(5), json!(false), json!(null), json!(true)] {
            assert_eq!(field(json!({"f_subs": bad}), "f_subs"), Err(500), "{bad}");
            assert_eq!(field(json!({"f_sub": bad}), "f_sub"), Err(500), "{bad}");
        }
        // an array where a message goes: empty it is an empty message, else
        // lua-protobuf refuses it; nested in a list, it maps by name
        assert_eq!(
            field(json!({"f_sub": []}), "f_sub"),
            Ok(json!({"f_string": ""}))
        );
        for bad in [
            json!(["a"]),
            json!(["a", "b"]),
            json!([{}]),
            json!([null]),
            json!([false]),
        ] {
            assert_eq!(field(json!({"f_sub": bad}), "f_sub"), Err(400), "{bad}");
        }
        assert_eq!(
            field(json!({"f_subs": [["a"]]}), "f_subs"),
            Ok(json!([{"f_string": ""}]))
        );
        assert_eq!(
            field(json!({"f_sub": {"f_string": "z", "1": "q"}}), "f_sub"),
            Ok(json!({"f_string": "z"}))
        );
    }

    #[test]
    fn the_body_itself() {
        let d = dummy();
        // JSON that is no table: indexing it is a Lua error, a string gives nil
        for bad in [json!(5), json!(null), json!(true)] {
            assert_eq!(request(&d, &from_json(&bad)), Err(Fail::Internal), "{bad}");
        }
        assert!(request(&d, &from_json(&json!("str"))).is_ok());
        assert!(request(&d, &from_json(&json!([1]))).is_ok());
    }

    #[test]
    fn query_arguments() {
        let args = |q: &str| from_args(crate::plugins::ai::provider::decode_args(q));
        let d = dummy();
        let out = |q: &str| {
            request(&d, &args(q)).map(|b| {
                serde_json::from_slice::<Value>(&response(&d, &b, &default_opts()).unwrap())
                    .unwrap()
            })
        };
        let v = out(
            "f_string=a&f_int32=5&f_bool=true&f_float=1.5&f_enum=ENUM_1&f_strings=x&f_strings=y",
        )
        .unwrap();
        assert_eq!(
            (&v["f_string"], &v["f_int32"], &v["f_bool"]),
            (&json!("a"), &json!(5), &json!(true))
        );
        assert_eq!(
            (&v["f_float"], &v["f_enum"], &v["f_strings"]),
            (&json!(1.5), &json!("ENUM_1"), &json!(["x", "y"]))
        );
        assert_eq!(out("f_bool=false").unwrap()["f_bool"], json!(true));
        // a bare key is `true`
        assert_eq!(out("f_bool").unwrap()["f_bool"], json!(true));
        assert_eq!(out("f_string"), Err(Fail::Encode));
        assert_eq!(out("f_int32=7.9&f_float=abc"), Err(Fail::Encode));
        assert_eq!(out("f_int32=abc").unwrap()["f_int32"], json!(0));
        assert_eq!(out("f_enum=NOPE"), Err(Fail::Encode));
    }

    #[test]
    fn options_change_the_answer() {
        let b = request(
            &dummy(),
            &from_json(&json!({"f_int64": "42", "f_enum": "ENUM_2", "f_string": "s"})),
        )
        .unwrap();
        let o = opts(&["enum_as_value", "int64_as_string", "no_default_values"]);
        let v: Value = serde_json::from_slice(&response(&dummy(), &b, &o).unwrap()).unwrap();
        assert_eq!(v, json!({"f_int64": 42, "f_enum": 2, "f_string": "s"}));
        let big = |n: &str, o: &Options| {
            let b = request(&dummy(), &from_json(&json!({"f_int64": n}))).unwrap();
            serde_json::from_slice::<Value>(&response(&dummy(), &b, o).unwrap()).unwrap()["f_int64"]
                .clone()
        };
        // a number from -2^31 to 2^32 - 1, else a string
        assert_eq!(big("4294967295", &o), json!(4294967295u64));
        assert_eq!(big("4294967296", &o), json!("#4294967296"));
        assert_eq!(big("-2147483648", &o), json!(-2147483648i64));
        assert_eq!(big("-2147483649", &o), json!("#-2147483649"));
        assert_eq!(big("9007199254740993", &o), json!("#9007199254740992"));
        let hex = opts(&["int64_as_hexstring", "use_default_metatable"]);
        assert_eq!(big("9007199254740993", &hex), json!("#0x20000000000000"));
        assert_eq!(big("-9007199254740993", &hex), json!("#-0x20000000000000"));
        assert_eq!(big("255", &hex), json!(255));
        // the metatable's defaults are not written; lists are
        let v = echo_with(json!({"f_int64": "255"}), &hex).unwrap();
        assert_eq!(
            v,
            json!({"f_strings": [], "f_int32s": [], "f_enums": [], "f_subs": [], "f_bools": [],
                   "f_int64": 255, "f_int64s": [], "f_bytess": [], "f_floats": []})
        );
    }

    #[test]
    fn cjson_writes_strings_and_numbers() {
        let b = request(&dummy(), &from_json(&json!({"f_string": "a\u{1}b\"c\\d/e\u{7f}é\u{2028}", "f_int64": 12345678901234567u64}))).unwrap();
        let out = response(&dummy(), &b, &opts(&["no_default_values"])).unwrap();
        let text = String::from_utf8(out).unwrap();
        assert!(
            text.contains(r#""f_string":"a\u0001b\"c\\d/e\u007fé"#),
            "{text}"
        );
        assert!(text.contains(r#""f_int64":1.2345678901235e+16"#), "{text}");
    }
}
