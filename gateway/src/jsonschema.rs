// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! JSON Schema validation with the semantics and error messages of
//! `lua-resty-jsonschema`, which APISIX's request-validation answers with.
//!
//! Lua quirks kept: an empty array is also an empty object; `default`s of
//! absent properties are written into the data; messages print numbers as
//! Lua does. Lua walks object keys in hash order: when several properties
//! fail, this validator may report a different one first.

use crate::lua::{lua_number, lua_quote};
use regex::bytes::{Regex, RegexBuilder};
use serde_json::{Map, Value};

const MAX_DEPTH: usize = 64;

#[derive(Debug)]
enum Node {
    Bool(bool),
    Schema(Box<Schema>),
}

#[derive(Debug)]
enum Types {
    One(String),
    Many(Vec<String>),
}

#[derive(Debug)]
enum Dependency {
    Props(Vec<String>),
    Schema(Node),
}

#[derive(Debug)]
struct Property {
    name: String,
    node: Node,
    default: Option<Value>,
}

#[derive(Debug, Default)]
struct Object {
    properties: Vec<Property>,
    required: Vec<String>,
    dependencies: Vec<(String, Dependency)>,
    patterns: Vec<(String, Regex, Node)>,
    /// `Some` when additionalProperties is set and not `true`: `None`
    /// inside forbids them, a node validates them.
    additional: Option<Option<Node>>,
    min_properties: Option<f64>,
    max_properties: Option<f64>,
}

#[derive(Debug)]
enum Items {
    All(Node),
    Tuple(Vec<Node>, Option<Option<Node>>),
}

#[derive(Debug, Default)]
struct Array {
    items: Option<Items>,
    min_items: Option<f64>,
    max_items: Option<f64>,
    unique: bool,
}

#[derive(Debug, Default)]
struct Strings {
    min_length: Option<f64>,
    max_length: Option<f64>,
    pattern: Option<(String, Regex)>,
}

#[derive(Debug, Default)]
struct Numbers {
    minimum: Option<f64>,
    exclusive_minimum: Option<f64>,
    maximum: Option<f64>,
    exclusive_maximum: Option<f64>,
    multiple_of: Option<f64>,
}

#[derive(Debug)]
enum Format {
    Pattern(Regex),
    Ipv4,
    Ipv6,
}

#[derive(Debug)]
enum Contains {
    Bool(bool),
    Schema(Node),
}

#[derive(Debug, Default)]
struct Schema {
    types: Option<Types>,
    object: Option<Object>,
    required_empty: bool,
    /// `items: true` / `items: false` end the validation early, as in Lua.
    items_bool: Option<bool>,
    array: Option<Array>,
    strings: Option<Strings>,
    numbers: Option<Numbers>,
    enumeration: Option<Vec<Value>>,
    all_of: Vec<Node>,
    any_of: Option<(Vec<Node>, String)>,
    one_of: Option<Vec<Node>>,
    if_then_else: Option<(Node, Option<Node>, Option<Node>)>,
    not: Option<Node>,
    property_names: Option<bool>,
    format: Option<(String, Format)>,
    constant: Option<Value>,
    contains: Option<Contains>,
}

#[derive(Debug)]
pub struct Validator {
    root: Node,
}

const FORMATS: &[(&str, &str)] = &[
    (
        "email",
        r"^([A-Za-z0-9_\-\.])+\@([A-Za-z0-9_\-\.])+\.([A-Za-z]{2,4})$",
    ),
    ("hostname", r"^[a-zA-Z0-9\-\.]+$"),
    (
        "uuid",
        r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$",
    ),
    ("date", r"^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])$"),
    (
        "date-time",
        r"^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])[Tt](?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:[Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)$",
    ),
    ("uri", r"^[a-zA-Z][a-zA-Z0-9+\-.]*:[^\s]*$"),
];

/// PCRE as `ngx.re.find(s, p, "jo")`: bytes, ASCII classes.
fn pcre(pattern: &str) -> Result<Regex, String> {
    RegexBuilder::new(pattern)
        .unicode(false)
        .build()
        .or_else(|_| RegexBuilder::new(pattern).build())
        .map_err(|e| format!("invalid pattern {pattern}: {e}"))
}

fn number(v: &Value, key: &str) -> Result<Option<f64>, String> {
    match v.get(key) {
        None => Ok(None),
        Some(n) => n
            .as_f64()
            .map(Some)
            .ok_or_else(|| format!("{key} must be a number")),
    }
}

/// cjson's encoding of a `required` list: `/` escaped, `[]` as `{}`.
fn cjson_list(v: &Value) -> Option<String> {
    let list = v.as_array()?;
    if list.is_empty() {
        return Some("{}".into());
    }
    Some(v.to_string().replace('/', "\\/"))
}

struct Compiler<'a> {
    root: &'a Value,
}

impl Compiler<'_> {
    fn resolve<'v>(&'v self, reference: &str) -> Result<&'v Value, String> {
        let pointer = reference
            .strip_prefix('#')
            .ok_or_else(|| format!("unsupported $ref {reference}: only local references"))?;
        let pointer = pointer.replace("~1", "/").replace("~0", "~");
        self.root
            .pointer(&pointer)
            .ok_or_else(|| format!("unresolved $ref {reference}"))
    }

    fn node(&self, v: &Value, depth: usize) -> Result<Node, String> {
        if depth > MAX_DEPTH {
            return Err("schema too deep (recursive $ref?)".into());
        }
        let v = match v.get("$ref") {
            Some(Value::String(r)) => self.resolve(r)?,
            Some(_) => return Err("$ref must be a string".into()),
            None => v,
        };
        match v {
            Value::Bool(b) => Ok(Node::Bool(*b)),
            Value::Object(_) => Ok(Node::Schema(Box::new(self.schema(v, depth + 1)?))),
            _ => Err(format!("a schema must be an object or a boolean, got {v}")),
        }
    }

    fn nodes(&self, v: &Value, key: &str, depth: usize) -> Result<Vec<Node>, String> {
        let list = v
            .as_array()
            .ok_or_else(|| format!("{key} must be an array"))?;
        list.iter().map(|s| self.node(s, depth)).collect()
    }

    fn schema(&self, v: &Value, depth: usize) -> Result<Schema, String> {
        let mut s = Schema::default();
        let check_type = |t: &str| match t {
            "object" | "array" | "table" | "integer" | "string" | "boolean" | "number" | "null"
            | "function" => Ok(t.to_string()),
            other => Err(format!("invalid JSON type: {other}")),
        };
        s.types = match v.get("type") {
            None => None,
            Some(Value::String(t)) => Some(Types::One(check_type(t)?)),
            Some(Value::Array(list)) => Some(Types::Many(
                list.iter()
                    .map(|t| {
                        t.as_str()
                            .ok_or("invalid JSON type".to_string())
                            .and_then(check_type)
                    })
                    .collect::<Result<_, _>>()?,
            )),
            Some(other) => return Err(format!("invalid \"type\" type: got {other}")),
        };

        let has = |k: &str| v.get(k).is_some();
        if [
            "properties",
            "additionalProperties",
            "patternProperties",
            "minProperties",
            "maxProperties",
            "dependencies",
            "required",
        ]
        .iter()
        .any(|k| has(k))
        {
            let mut o = Object::default();
            if let Some(props) = v.get("properties") {
                let props = props.as_object().ok_or("properties must be an object")?;
                for (name, sub) in props {
                    let default = sub.get("default").filter(|d| !d.is_null()).cloned();
                    o.properties.push(Property {
                        name: name.clone(),
                        node: self.node(sub, depth)?,
                        default,
                    });
                }
            }
            if let Some(req) = v.get("required") {
                let req = req.as_array().ok_or("required must be an array")?;
                s.required_empty = req.is_empty();
                for r in req {
                    o.required
                        .push(r.as_str().ok_or("required must hold strings")?.to_string());
                }
            }
            if let Some(deps) = v.get("dependencies") {
                let deps = deps.as_object().ok_or("dependencies must be an object")?;
                for (name, d) in deps {
                    let dep = match d {
                        Value::Array(list) if !list.is_empty() => Dependency::Props(
                            list.iter()
                                .map(|p| {
                                    p.as_str()
                                        .map(str::to_string)
                                        .ok_or("dependencies must hold strings")
                                })
                                .collect::<Result<_, _>>()?,
                        ),
                        Value::Array(_) => Dependency::Schema(Node::Bool(true)),
                        other => Dependency::Schema(self.node(other, depth)?),
                    };
                    o.dependencies.push((name.clone(), dep));
                }
            }
            if let Some(pp) = v.get("patternProperties") {
                let pp = pp
                    .as_object()
                    .ok_or("patternProperties must be an object")?;
                for (pattern, sub) in pp {
                    o.patterns
                        .push((pattern.clone(), pcre(pattern)?, self.node(sub, depth)?));
                }
            }
            o.additional = match v.get("additionalProperties") {
                None | Some(Value::Bool(true)) => None,
                Some(Value::Bool(false)) => Some(None),
                Some(sub) => Some(Some(self.node(sub, depth)?)),
            };
            o.min_properties = number(v, "minProperties")?;
            o.max_properties = number(v, "maxProperties")?;
            s.object = Some(o);
        }

        if has("items")
            || has("minItems")
            || has("maxItems")
            || v.get("uniqueItems").is_some_and(|u| u == true)
        {
            let mut a = Array {
                min_items: number(v, "minItems")?,
                max_items: number(v, "maxItems")?,
                unique: v.get("uniqueItems") == Some(&Value::Bool(true)),
                ..Default::default()
            };
            match v.get("items") {
                None => {}
                Some(Value::Bool(b)) => s.items_bool = Some(*b),
                Some(Value::Array(list)) if !list.is_empty() => {
                    let tuple = list
                        .iter()
                        .map(|i| self.node(i, depth))
                        .collect::<Result<_, _>>()?;
                    let extra = match v.get("additionalItems") {
                        Some(Value::Bool(false)) => Some(None),
                        Some(Value::Object(_)) => {
                            Some(Some(self.node(&v["additionalItems"], depth)?))
                        }
                        _ => None,
                    };
                    a.items = Some(Items::Tuple(tuple, extra));
                }
                Some(Value::Array(_)) => a.items = Some(Items::All(Node::Bool(true))),
                Some(other) => a.items = Some(Items::All(self.node(other, depth)?)),
            }
            s.array = Some(a);
        }

        if has("minLength") || has("maxLength") || has("pattern") {
            let pattern = match v.get("pattern") {
                None => None,
                Some(Value::String(p)) => Some((p.clone(), pcre(p)?)),
                Some(_) => return Err("pattern must be a string".into()),
            };
            s.strings = Some(Strings {
                min_length: number(v, "minLength")?,
                max_length: number(v, "maxLength")?,
                pattern,
            });
        }

        if [
            "minimum",
            "maximum",
            "multipleOf",
            "exclusiveMinimum",
            "exclusiveMaximum",
        ]
        .iter()
        .any(|k| has(k))
        {
            s.numbers = Some(Numbers {
                minimum: number(v, "minimum")?,
                exclusive_minimum: number(v, "exclusiveMinimum")?,
                maximum: number(v, "maximum")?,
                exclusive_maximum: number(v, "exclusiveMaximum")?,
                multiple_of: number(v, "multipleOf")?,
            });
        }

        if let Some(e) = v.get("enum") {
            let list = e.as_array().ok_or("enum must be an array")?;
            if list.iter().any(Value::is_null) {
                return Err("unsupported enum type: null".into());
            }
            s.enumeration = Some(list.clone());
        }
        if let Some(all) = v.get("allOf") {
            s.all_of = self.nodes(all, "allOf", depth)?;
        }
        if let Some(any) = v.get("anyOf") {
            let nodes = self.nodes(any, "anyOf", depth)?;
            let requires: Vec<String> = any
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(|sub| sub.get("required").and_then(cjson_list))
                .collect();
            let suffix = if requires.is_empty() {
                String::new()
            } else {
                format!(": {}", requires.join(" or "))
            };
            s.any_of = Some((nodes, suffix));
        }
        if let Some(one) = v.get("oneOf") {
            s.one_of = Some(self.nodes(one, "oneOf", depth)?);
        }
        if let Some(cond) = v.get("if") {
            let then = v.get("then").map(|t| self.node(t, depth)).transpose()?;
            let other = v.get("else").map(|e| self.node(e, depth)).transpose()?;
            s.if_then_else = Some((self.node(cond, depth)?, then, other));
        }
        if let Some(n) = v.get("not") {
            s.not = Some(self.node(n, depth)?);
        }
        s.property_names = v.get("propertyNames").and_then(Value::as_bool);
        if let Some(Value::String(f)) = v.get("format") {
            let format = match f.as_str() {
                "ipv4" => Some(Format::Ipv4),
                "ipv6" => Some(Format::Ipv6),
                other => FORMATS
                    .iter()
                    .find(|(name, _)| *name == other)
                    .map(|(_, re)| pcre(re).map(Format::Pattern))
                    .transpose()?,
            };
            s.format = format.map(|fmt| (f.clone(), fmt));
        }
        s.constant = v.get("const").cloned();
        s.contains = match v.get("contains") {
            None => None,
            Some(Value::Bool(b)) => Some(Contains::Bool(*b)),
            Some(sub) => Some(Contains::Schema(self.node(sub, depth)?)),
        };
        Ok(s)
    }
}

/// Lua's `type()` of a decoded JSON value.
fn lua_type(v: &Value) -> &'static str {
    match v {
        Value::Null => "userdata",
        Value::Bool(_) => "boolean",
        Value::Number(_) => "number",
        Value::String(_) => "string",
        Value::Array(_) | Value::Object(_) => "table",
    }
}

/// `tablekind`: 0 for an object, 1 for an empty table, 2 for an array.
fn kind(v: &Value) -> Option<u8> {
    match v {
        Value::Object(m) if m.is_empty() => Some(1),
        Value::Array(a) if a.is_empty() => Some(1),
        Value::Object(_) => Some(0),
        Value::Array(_) => Some(2),
        _ => None,
    }
}

fn is_type(t: &str, v: &Value) -> bool {
    match t {
        "object" => kind(v).is_some_and(|k| k <= 1),
        "array" => kind(v).is_some_and(|k| k >= 1),
        "table" => kind(v).is_some(),
        "integer" => v.as_f64().is_some_and(|n| n % 1.0 == 0.0),
        "string" => v.is_string(),
        "boolean" => v.is_boolean(),
        "number" => v.is_number(),
        "null" => v.is_null(),
        _ => false,
    }
}

/// `lib.utf8_len`: characters of valid UTF-8, other bytes one each.
fn utf8_len(s: &str) -> f64 {
    s.chars().count() as f64
}

fn num(v: &Value) -> String {
    v.as_f64().map_or_else(|| v.to_string(), lua_number)
}

/// `lib.deepeq` over decoded values (numbers compare as doubles; an empty
/// object equals an empty array).
fn deep_eq(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Number(x), Value::Number(y)) => x.as_f64() == y.as_f64(),
        (Value::Array(x), Value::Array(y)) => {
            x.len() == y.len() && x.iter().zip(y).all(|(p, q)| deep_eq(p, q))
        }
        (Value::Object(x), Value::Object(y)) => {
            x.len() == y.len()
                && x.iter()
                    .all(|(k, p)| y.get(k).is_some_and(|q| deep_eq(p, q)))
        }
        (Value::Array(x), Value::Object(y)) | (Value::Object(y), Value::Array(x)) => {
            x.is_empty() && y.is_empty()
        }
        _ => a == b,
    }
}

/// The object view of a table: an empty array becomes an empty object.
fn as_object(v: &mut Value) -> Option<&mut Map<String, Value>> {
    if matches!(v, Value::Array(a) if a.is_empty()) {
        *v = Value::Object(Map::new());
    }
    v.as_object_mut()
}

impl Node {
    fn check(&self, v: &mut Value) -> Result<(), String> {
        match self {
            Node::Bool(true) => Ok(()),
            Node::Bool(false) => Err("expect false always".into()),
            Node::Schema(s) => s.check(v),
        }
    }

    fn holds(&self, v: &Value) -> bool {
        // defaults written by a probe must not leak into the data
        self.check(&mut v.clone()).is_ok()
    }
}

impl Object {
    fn check(&self, data: &mut Value) -> Result<(), String> {
        for p in &self.properties {
            let present = data.get(&p.name).is_some();
            if present {
                let value = data.get_mut(&p.name).expect("present");
                p.node
                    .check(value)
                    .map_err(|e| format!("property \"{}\" validation failed: {e}", p.name))?;
                for (name, dep) in self.dependencies.iter().filter(|(n, _)| *n == p.name) {
                    match dep {
                        Dependency::Props(list) => {
                            for d in list {
                                if data.get(d).is_none() {
                                    return Err(format!(
                                        "property \"{d}\" is required when \"{name}\" is set"
                                    ));
                                }
                            }
                        }
                        Dependency::Schema(node) => node.check(data).map_err(|e| {
                            format!("failed to validate dependent schema for \"{name}\": {e}")
                        })?,
                    }
                }
            } else if self.required.contains(&p.name) {
                return Err(format!("property \"{}\" is required", p.name));
            }
            if !present {
                if let Some(d) = &p.default {
                    if let Some(map) = as_object(data) {
                        map.insert(p.name.clone(), d.clone());
                    }
                }
            }
        }
        for r in &self.required {
            if !self.properties.iter().any(|p| p.name == *r) && data.get(r).is_none() {
                return Err(format!("property \"{r}\" is required"));
            }
        }
        for (name, dep) in &self.dependencies {
            if self.properties.iter().any(|p| p.name == *name) || data.get(name).is_none() {
                continue;
            }
            match dep {
                Dependency::Props(list) => {
                    for d in list {
                        if data.get(d).is_none() {
                            return Err(format!(
                                "property \"{d}\" is required when \"{name}\" is set"
                            ));
                        }
                    }
                }
                Dependency::Schema(node) => node.check(data).map_err(|e| {
                    format!("failed to validate dependent schema for \"{name}\": {e}")
                })?,
            }
        }
        let mut count = 0f64;
        if let Value::Object(map) = data {
            for (prop, value) in map.iter_mut() {
                let mut matched = false;
                for (pattern, re, node) in &self.patterns {
                    if re.is_match(prop.as_bytes()) {
                        node.check(value).map_err(|e| {
                            format!("failed to validate {prop} (matching \"{pattern}\"): {e}")
                        })?;
                        matched = true;
                    }
                }
                if let Some(additional) = &self.additional {
                    let declared = self.properties.iter().any(|p| p.name == *prop);
                    if !declared && !matched {
                        match additional {
                            Some(node) => node.check(value).map_err(|e| {
                                format!("failed to validate additional property {prop}: {e}")
                            })?,
                            None => {
                                return Err(format!(
                                    "additional properties forbidden, found {prop}"
                                ))
                            }
                        }
                    }
                }
                count += 1.0;
            }
        }
        if let Some(min) = self.min_properties {
            if count < min {
                return Err(format!(
                    "expect object to have at least {} properties",
                    lua_number(min)
                ));
            }
        }
        if let Some(max) = self.max_properties {
            if count > max {
                return Err(format!(
                    "expect object to have at most {} properties",
                    lua_number(max)
                ));
            }
        }
        Ok(())
    }
}

impl Array {
    fn check(&self, data: &mut Value) -> Result<(), String> {
        let len = data.as_array().map_or(0, Vec::len) as f64;
        if let Some(min) = self.min_items {
            if len < min {
                return Err(format!(
                    "expect array to have at least {} items",
                    lua_number(min)
                ));
            }
        }
        if let Some(max) = self.max_items {
            if len > max {
                return Err(format!(
                    "expect array to have at most {} items",
                    lua_number(max)
                ));
            }
        }
        let items: &mut [Value] = match data {
            Value::Array(a) => a,
            _ => &mut [],
        };
        match &self.items {
            Some(Items::Tuple(tuple, extra)) => {
                let mut complete = true;
                for (i, node) in tuple.iter().enumerate() {
                    let Some(item) = items.get_mut(i) else {
                        complete = false;
                        break;
                    };
                    node.check(item)
                        .map_err(|e| format!("failed to validate item {}: {e}", i + 1))?;
                }
                if complete {
                    match extra {
                        Some(None) if items.len() > tuple.len() => {
                            return Err("found unexpected extra items in array".into())
                        }
                        Some(Some(node)) => {
                            for (i, item) in items.iter_mut().enumerate().skip(tuple.len()) {
                                node.check(item).map_err(|e| {
                                    format!("failed to validate additional item {}: {e}", i + 1)
                                })?;
                            }
                        }
                        _ => {}
                    }
                }
            }
            Some(Items::All(node)) => {
                for (i, item) in items.iter_mut().enumerate() {
                    node.check(item)
                        .map_err(|e| format!("failed to validate item {}: {e}", i + 1))?;
                }
            }
            None => {}
        }
        if self.unique {
            // scalars are found while walking, tables compared afterwards
            for (j, b) in items.iter().enumerate() {
                if kind(b).is_some() {
                    continue;
                }
                if let Some(i) = items[..j]
                    .iter()
                    .position(|a| kind(a).is_none() && deep_eq(a, b))
                {
                    return Err(format!(
                        "expected unique items but items {} and {} are equal",
                        i + 1,
                        j + 1
                    ));
                }
            }
            let tables: Vec<usize> = (0..items.len())
                .filter(|&i| kind(&items[i]).is_some())
                .collect();
            for (n, &i) in tables.iter().enumerate() {
                for &j in &tables[n + 1..] {
                    if deep_eq(&items[i], &items[j]) {
                        return Err(format!(
                            "expected unique items but items {} and {} are equal",
                            i + 1,
                            j + 1
                        ));
                    }
                }
            }
        }
        Ok(())
    }
}

impl Schema {
    fn check(&self, v: &mut Value) -> Result<(), String> {
        match &self.types {
            Some(Types::One(t)) if !is_type(t, v) => {
                return Err(format!("wrong type: expected {t}, got {}", lua_type(v)))
            }
            Some(Types::Many(ts)) if !ts.iter().any(|t| is_type(t, v)) => {
                return Err(format!(
                    "wrong type: expected one of {}, got {}",
                    ts.join(", "),
                    lua_type(v)
                ))
            }
            _ => {}
        }
        if let Some(o) = &self.object {
            if kind(v).is_some_and(|k| k <= 1) {
                o.check(v)?;
            }
            if self.required_empty && kind(v) != Some(1) {
                return Err("the input data should be an empty table".into());
            }
        }
        if let Some(b) = self.items_bool {
            return match (b, kind(v)) {
                (true, _) | (false, Some(1)) => Ok(()),
                (false, _) => Err("expect false always".into()),
            };
        }
        if let Some(a) = &self.array {
            if kind(v).is_some_and(|k| k >= 1) {
                a.check(v)?;
            }
        }
        if let (Some(st), Value::String(text)) = (&self.strings, &*v) {
            let len = utf8_len(text);
            if let Some(min) = st.min_length {
                if len < min {
                    return Err(format!(
                        "string too short, expected at least {}, got {}",
                        lua_number(min),
                        lua_number(len)
                    ));
                }
            }
            if let Some(max) = st.max_length {
                if len > max {
                    return Err(format!(
                        "string too long, expected at most {}, got {}",
                        lua_number(max),
                        lua_number(len)
                    ));
                }
            }
            if let Some((pattern, re)) = &st.pattern {
                if !re.is_match(text.as_bytes()) {
                    return Err(format!(
                        "failed to match pattern {} with {}",
                        lua_quote(pattern),
                        lua_quote(text)
                    ));
                }
            }
        }
        if let (Some(n), Some(x)) = (&self.numbers, v.as_f64()) {
            let range = |bad: bool, msg: &str, reference: f64| {
                if bad {
                    Err(format!(
                        "expected {} to be {msg} {}",
                        num(v),
                        lua_number(reference)
                    ))
                } else {
                    Ok(())
                }
            };
            if let Some(r) = n.minimum {
                range(x < r, "at least", r)?;
            }
            if let Some(r) = n.exclusive_minimum {
                range(x <= r, "greater than", r)?;
            }
            if let Some(r) = n.maximum {
                range(x > r, "at most", r)?;
            }
            if let Some(r) = n.exclusive_maximum {
                range(x >= r, "smaller than", r)?;
            }
            if let Some(m) = n.multiple_of {
                let bad = if m.fract() == 0.0 {
                    // Lua's floored modulo
                    x - (x / m).floor() * m != 0.0
                } else {
                    let q = x / m;
                    let rounded = (q + 0.5).floor();
                    let tol = 1e-12 * if rounded == 0.0 { 1.0 } else { rounded.abs() };
                    (q - rounded).abs() > tol
                };
                if bad {
                    return Err(format!(
                        "expected {} to be a multiple of {}",
                        num(v),
                        lua_number(m)
                    ));
                }
            }
        }
        if let Some(values) = &self.enumeration {
            if !values.iter().any(|e| deep_eq(e, v)) {
                return Err("matches none of the enum values".into());
            }
        }
        for (i, node) in self.all_of.iter().enumerate() {
            node.check(v)
                .map_err(|e| format!("allOf {} failed: {e}", i + 1))?;
        }
        if let Some((nodes, suffix)) = &self.any_of {
            if !nodes.iter().any(|n| n.holds(v)) {
                return Err(format!("object matches none of the required{suffix}"));
            }
        }
        if let Some(nodes) = &self.one_of {
            let mut matched: Option<usize> = None;
            for (i, n) in nodes.iter().enumerate() {
                if n.holds(v) {
                    if let Some(first) = matched {
                        return Err(format!(
                            "value should match only one schema, but matches both schemas {} and {}",
                            first + 1,
                            i + 1
                        ));
                    }
                    matched = Some(i);
                }
            }
            if matched.is_none() {
                return Err("value should match only one schema, but matches none".into());
            }
        }
        if let Some((cond, then, other)) = &self.if_then_else {
            let matched = cond.holds(v);
            if matched && then.as_ref().is_some_and(|t| !t.holds(v)) {
                return Err("then clause did not match".into());
            }
            if !matched && other.as_ref().is_some_and(|e| !e.holds(v)) {
                return Err("else clause did not match".into());
            }
        }
        if let Some(n) = &self.not {
            if n.holds(v) {
                return Err("value wasn't supposed to match schema".into());
            }
        }
        match self.property_names {
            Some(true) => return Ok(()),
            Some(false) if kind(v) == Some(1) => return Ok(()),
            Some(false) => return Err("expect false always".into()),
            None => {}
        }
        if let (Some((name, format)), Value::String(text)) = (&self.format, &*v) {
            let ok = match format {
                Format::Pattern(re) => re.is_match(text.as_bytes()),
                Format::Ipv4 => text.parse::<std::net::Ipv4Addr>().is_ok(),
                Format::Ipv6 => text.parse::<std::net::Ipv6Addr>().is_ok(),
            };
            if !ok {
                return Err(format!("expect valid {name} format but got: {text}"));
            }
        }
        if let Some(c) = &self.constant {
            if !deep_eq(c, v) {
                return Err("failed to check const value".into());
            }
        }
        match &self.contains {
            Some(Contains::Bool(true)) => {
                return if kind(v) == Some(2) {
                    Ok(())
                } else {
                    Err("check contains: expect array table".into())
                }
            }
            Some(Contains::Bool(false)) => {
                return if kind(v).is_none() {
                    Ok(())
                } else {
                    Err("check contains: expect table".into())
                }
            }
            Some(Contains::Schema(node)) => {
                if kind(v) == Some(1) {
                    return Err("check contains: empty array is invalid".into());
                }
                if let Value::Array(items) = v {
                    if !items.is_empty() && !items.iter().any(|i| node.holds(i)) {
                        return Err("failed to check contains".into());
                    }
                }
            }
            None => {}
        }
        Ok(())
    }
}

impl Validator {
    pub fn compile(schema: &Value) -> Result<Validator, String> {
        let compiler = Compiler { root: schema };
        Ok(Validator {
            root: compiler.node(schema, 0)?,
        })
    }

    /// Checks `data`, filling in the `default` of absent properties as the
    /// Lua validator does. Returns the first problem found.
    pub fn validate(&self, data: &mut Value) -> Result<(), String> {
        self.root.check(data)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn check(schema: Value, mut data: Value) -> Result<Value, String> {
        let v = Validator::compile(&schema).unwrap();
        v.validate(&mut data).map(|_| data)
    }

    fn err(schema: Value, data: Value) -> String {
        check(schema, data).unwrap_err()
    }

    #[test]
    fn types() {
        assert_eq!(
            err(json!({"type": "string"}), json!(5)),
            "wrong type: expected string, got number"
        );
        assert_eq!(
            err(json!({"type": "object"}), json!([1])),
            "wrong type: expected object, got table"
        );
        assert_eq!(
            err(json!({"type": "integer"}), json!(1.5)),
            "wrong type: expected integer, got number"
        );
        assert!(check(json!({"type": "integer"}), json!(2.0)).is_ok());
        assert_eq!(
            err(json!({"type": "string"}), json!(null)),
            "wrong type: expected string, got userdata"
        );
        assert_eq!(
            err(json!({"type": ["string", "null"]}), json!(true)),
            "wrong type: expected one of string, null, got boolean"
        );
        // an empty array is also an empty object, and the other way round
        assert!(check(json!({"type": "object"}), json!([])).is_ok());
        assert!(check(json!({"type": "array"}), json!({})).is_ok());
    }

    #[test]
    fn properties_required_and_nesting() {
        let s = json!({"type": "object", "required": ["name"], "properties": {
            "name": {"type": "string", "minLength": 2},
            "address": {"type": "object", "properties": {"zip": {"type": "string", "pattern": "^\\d{5}$"}}}
        }});
        assert_eq!(err(s.clone(), json!({})), "property \"name\" is required");
        assert_eq!(
            err(s.clone(), json!({"name": "a"})),
            "property \"name\" validation failed: string too short, expected at least 2, got 1"
        );
        assert_eq!(
            err(s.clone(), json!({"name": "ab", "address": {"zip": "12a"}})),
            "property \"address\" validation failed: property \"zip\" validation failed: \
             failed to match pattern \"^\\\\d{5}$\" with \"12a\""
        );
        assert!(check(s, json!({"name": "ab", "address": {"zip": "12345"}})).is_ok());
        // required outside properties
        assert_eq!(
            err(json!({"required": ["id"]}), json!({"x": 1})),
            "property \"id\" is required"
        );
        assert_eq!(
            err(json!({"required": []}), json!({"x": 1})),
            "the input data should be an empty table"
        );
    }

    #[test]
    fn defaults_are_filled_in() {
        let s = json!({"type": "object", "properties": {
            "page": {"type": "integer", "default": 1},
            "tags": {"type": "array", "default": ["a"]}
        }});
        assert_eq!(
            check(s, json!({"x": true})).unwrap(),
            json!({"x": true, "page": 1, "tags": ["a"]})
        );
    }

    #[test]
    fn numbers_print_like_lua() {
        assert_eq!(
            err(json!({"maximum": 100}), json!(150)),
            "expected 150 to be at most 100"
        );
        assert_eq!(
            err(json!({"minimum": 0.5}), json!(0.25)),
            "expected 0.25 to be at least 0.5"
        );
        assert_eq!(
            err(json!({"exclusiveMaximum": 10}), json!(10)),
            "expected 10 to be smaller than 10"
        );
        assert_eq!(
            err(json!({"exclusiveMinimum": 10}), json!(10)),
            "expected 10 to be greater than 10"
        );
        assert_eq!(
            err(json!({"multipleOf": 3}), json!(7)),
            "expected 7 to be a multiple of 3"
        );
        assert!(check(json!({"multipleOf": 0.01}), json!(1.13)).is_ok());
        // limits apply to numbers only
        assert!(check(json!({"maximum": 1}), json!("999")).is_ok());
    }

    #[test]
    fn strings() {
        assert_eq!(
            err(json!({"maxLength": 2}), json!("ação")),
            "string too long, expected at most 2, got 4"
        );
        assert_eq!(
            err(json!({"format": "email"}), json!("nope")),
            "expect valid email format but got: nope"
        );
        assert!(check(json!({"format": "ipv4"}), json!("10.0.0.1")).is_ok());
        assert_eq!(
            err(json!({"format": "ipv4"}), json!("10.0.0")),
            "expect valid ipv4 format but got: 10.0.0"
        );
        // an unknown format is not checked
        assert!(check(json!({"format": "phone"}), json!("x")).is_ok());
    }

    #[test]
    fn arrays() {
        let s = json!({"type": "array", "minItems": 1, "maxItems": 3, "uniqueItems": true,
                       "items": {"type": "integer"}});
        assert_eq!(
            err(s.clone(), json!([])),
            "expect array to have at least 1 items"
        );
        assert_eq!(
            err(s.clone(), json!([1, 2, 3, 4])),
            "expect array to have at most 3 items"
        );
        assert_eq!(
            err(s.clone(), json!([1, "x"])),
            "failed to validate item 2: wrong type: expected integer, got string"
        );
        assert_eq!(
            err(s, json!([1, 2, 1])),
            "expected unique items but items 1 and 3 are equal"
        );
        let tuple =
            json!({"items": [{"type": "string"}, {"type": "number"}], "additionalItems": false});
        assert_eq!(
            err(tuple.clone(), json!(["a", "b"])),
            "failed to validate item 2: wrong type: expected number, got string"
        );
        assert_eq!(
            err(tuple.clone(), json!(["a", 1, 2])),
            "found unexpected extra items in array"
        );
        assert!(check(tuple, json!(["a"])).is_ok());
    }

    #[test]
    fn object_keywords() {
        assert_eq!(
            err(
                json!({"properties": {"a": {}}, "additionalProperties": false}),
                json!({"a": 1, "b": 2})
            ),
            "additional properties forbidden, found b"
        );
        assert_eq!(
            err(
                json!({"additionalProperties": {"type": "string"}}),
                json!({"b": 2})
            ),
            "failed to validate additional property b: wrong type: expected string, got number"
        );
        assert_eq!(
            err(
                json!({"patternProperties": {"^x-": {"type": "string"}}}),
                json!({"x-a": 1})
            ),
            "failed to validate x-a (matching \"^x-\"): wrong type: expected string, got number"
        );
        assert_eq!(
            err(json!({"minProperties": 2}), json!({"a": 1})),
            "expect object to have at least 2 properties"
        );
        assert_eq!(
            err(json!({"maxProperties": 1}), json!({"a": 1, "b": 2})),
            "expect object to have at most 1 properties"
        );
        assert_eq!(
            err(
                json!({"dependencies": {"card": ["cvv"]}}),
                json!({"card": 1})
            ),
            "property \"cvv\" is required when \"card\" is set"
        );
    }

    #[test]
    fn combinators() {
        assert_eq!(
            err(
                json!({"anyOf": [{"required": ["a"]}, {"required": ["b"]}]}),
                json!({"c": 1})
            ),
            "object matches none of the required: [\"a\"] or [\"b\"]"
        );
        assert_eq!(
            err(
                json!({"anyOf": [{"type": "string"}, {"type": "number"}]}),
                json!(true)
            ),
            "object matches none of the required"
        );
        assert_eq!(
            err(
                json!({"oneOf": [{"type": "number"}, {"minimum": 0}]}),
                json!(5)
            ),
            "value should match only one schema, but matches both schemas 1 and 2"
        );
        assert_eq!(
            err(json!({"oneOf": [{"type": "string"}]}), json!(5)),
            "value should match only one schema, but matches none"
        );
        assert_eq!(
            err(
                json!({"allOf": [{"type": "number"}, {"maximum": 1}]}),
                json!(5)
            ),
            "allOf 2 failed: expected 5 to be at most 1"
        );
        assert_eq!(
            err(json!({"not": {"type": "number"}}), json!(5)),
            "value wasn't supposed to match schema"
        );
        assert_eq!(
            err(json!({"enum": ["a", 1]}), json!("b")),
            "matches none of the enum values"
        );
        assert!(check(json!({"enum": [{"a": [1]}]}), json!({"a": [1]})).is_ok());
        assert_eq!(
            err(json!({"const": "x"}), json!("y")),
            "failed to check const value"
        );
        assert_eq!(
            err(
                json!({"if": {"type": "string"}, "then": {"minLength": 3}}),
                json!("ab")
            ),
            "then clause did not match"
        );
    }

    #[test]
    fn local_refs() {
        let s = json!({"definitions": {"id": {"type": "integer"}},
                       "properties": {"id": {"$ref": "#/definitions/id"}}});
        assert_eq!(
            err(s, json!({"id": "x"})),
            "property \"id\" validation failed: wrong type: expected integer, got string"
        );
    }

    #[test]
    fn invalid_schemas_are_refused() {
        for s in [
            json!({"type": "strng"}),
            json!({"type": 5}),
            json!({"pattern": "("}),
            json!({"$ref": "http://example.com/s.json"}),
            json!({"$ref": "#/definitions/missing"}),
        ] {
            assert!(Validator::compile(&s).is_err(), "{s}");
        }
    }
}
