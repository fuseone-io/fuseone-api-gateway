// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The GraphQL operation of a request, for the `graphql_operation`,
//! `graphql_name` and `graphql_root_fields` variables that route and flow
//! `vars` (and plugins) match on.
//!
//! The request is read as GraphQL over HTTP sends it: a GET's `query` and
//! `operationName` arguments, a POST's `application/json` body (`query`
//! and `operationName`) or its `application/graphql` body. The operation is
//! the one `operationName` names, else the document's only one.
//!
//! These variables let a route admit some operations only, so the gateway
//! must see the operation the server will run. The document is parsed as
//! the GraphQL spec reads it (strings, block strings, comments), and
//! anything a server could read another way leaves the variables unset:
//! several operations and no name, a repeated `query` or `operationName`,
//! a POST also carrying them in its URL, a batch, a document that does not
//! parse. Unset variables match no condition but negated ones, as a
//! missing header does. (graphql-proxy-cache keeps its own parser, the one
//! APISIX uses, to cache what APISIX caches.)

use crate::plugins::{RequestBody, RequestInfo};
use serde::de::{Deserialize, Deserializer, IgnoredAny, MapAccess, Visitor};
use serde_json::Value;
use std::collections::{HashMap, HashSet};

/// The largest query read: APISIX's `graphql.max_size` default.
pub const MAX_SIZE: usize = 1 << 20;

/// Nesting allowed for selection sets, lists, objects and list types:
/// deeper documents leave the variables unset.
pub const MAX_DEPTH: usize = 128;

/// The variables this module sets.
pub const VARS: [&str; 3] = ["graphql_operation", "graphql_name", "graphql_root_fields"];

/// The operation a request runs.
#[derive(Debug, Clone, PartialEq)]
pub struct Operation {
    /// `query`, `mutation` or `subscription`.
    pub kind: &'static str,
    /// Empty for an anonymous operation.
    pub name: String,
    /// The fields selected at the root, fragments expanded, by name (not
    /// alias), each once, in document order.
    pub root_fields: Vec<String>,
}

/// Whether a configuration value names one of the variables (in `vars`,
/// a template, a script), as a whole word: the body is then read for them.
pub fn mentions(v: &Value) -> bool {
    let word = |b: u8| b == b'_' || b.is_ascii_alphanumeric();
    let names = |s: &str| {
        VARS.iter().any(|n| {
            s.match_indices(n).any(|(i, _)| {
                let before = i.checked_sub(1).map(|j| s.as_bytes()[j]);
                let after = s.as_bytes().get(i + n.len()).copied();
                !before.is_some_and(word) && !after.is_some_and(word)
            })
        })
    };
    match v {
        Value::String(s) => names(s),
        Value::Array(l) => l.iter().any(mentions),
        Value::Object(o) => o.iter().any(|(k, v)| names(k) || mentions(v)),
        _ => false,
    }
}

/// Whether the operation is in the request's body: a POST with a GraphQL
/// media type (over HTTP/2 a body need not declare its length).
pub fn wants_body(req: &RequestInfo) -> bool {
    req.method == "POST" && media_type(req).is_some()
}

/// The operation of the request, given its body as read (`None` when it
/// was not).
pub fn from_request(req: &RequestInfo, body: Option<&RequestBody>) -> Option<Operation> {
    match req.method {
        "GET" => {
            // some servers read a GET's body too (over HTTP/2 it need not
            // declare its length, but has a media type)
            if has_body(req) || media_type(req).is_some() {
                return None;
            }
            let args = req.query.filter(|q| q.len() <= MAX_SIZE)?;
            let query = single_arg(args, "query").ok()??;
            let name = single_arg(args, "operationName").ok()?;
            operation(&query, name.as_deref())
        }
        "POST" => {
            // some servers prefer the URL's
            if let Some(args) = req.query {
                for name in ["query", "operationName"] {
                    if single_arg(args, name) != Ok(None) {
                        return None;
                    }
                }
            }
            let body = body.filter(|b| b.complete && b.data.len() <= MAX_SIZE)?;
            match media_type(req)? {
                Media::Json => {
                    let p: Params = serde_json::from_slice(&body.data).ok()?;
                    operation(&p.query, p.operation_name.as_deref())
                }
                Media::Graphql => operation(std::str::from_utf8(&body.data).ok()?, None),
            }
        }
        _ => None,
    }
}

/// The operation `name` names in `query`, else its only one.
pub fn operation(query: &str, name: Option<&str>) -> Option<Operation> {
    let doc = Parser::new(query).document()?;
    let mut ops = doc.operations.iter();
    let op = match name {
        Some(name) => {
            let mut named = ops.filter(|o| o.name == Some(name));
            let op = named.next()?;
            named.next().is_none().then_some(op)?
        }
        None => {
            let op = ops.next()?;
            ops.next().is_none().then_some(op)?
        }
    };
    Some(Operation {
        kind: op.kind,
        name: op.name.unwrap_or_default().to_string(),
        root_fields: root_fields(&op.selections, &doc.fragments)?,
    })
}

/// The fields `selections` select, fragments expanded: each fragment once,
/// so cycles and repeated spreads cost nothing, without recursion.
fn root_fields<'a>(
    selections: &'a [Sel<'a>],
    fragments: &'a HashMap<&'a str, Vec<Sel<'a>>>,
) -> Option<Vec<String>> {
    let mut seen = HashSet::new();
    let mut merged = HashSet::new();
    let mut fields = Vec::new();
    let mut work: Vec<&Sel> = selections.iter().rev().collect();
    while let Some(sel) = work.pop() {
        match sel {
            Sel::Field(name) => {
                if seen.insert(*name) {
                    fields.push(name.to_string());
                }
            }
            Sel::Inline(inner) => work.extend(inner.iter().rev()),
            Sel::Spread(name) => {
                let inner = fragments.get(name)?;
                if merged.insert(*name) {
                    work.extend(inner.iter().rev());
                }
            }
        }
    }
    Some(fields)
}

#[derive(Clone, Copy)]
enum Media {
    Json,
    Graphql,
}

/// The request's GraphQL media type: one Content-Type header, parameters
/// and case ignored.
fn media_type(req: &RequestInfo) -> Option<Media> {
    let mut all = req.headers.get_all("content-type").iter();
    let ct = all.next()?.to_str().ok()?;
    if all.next().is_some() {
        return None;
    }
    let essence = ct.split(';').next().unwrap_or("").trim();
    if essence.eq_ignore_ascii_case("application/json") {
        Some(Media::Json)
    } else if essence.eq_ignore_ascii_case("application/graphql") {
        Some(Media::Graphql)
    } else {
        None
    }
}

/// The request declares a body.
fn has_body(req: &RequestInfo) -> bool {
    req.headers.contains_key("transfer-encoding")
        || req
            .headers
            .get("content-length")
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.trim().parse::<u64>().ok())
            .is_some_and(|n| n > 0)
}

/// The decoded value of the argument `name`, `Ok(None)` when absent, and
/// `Err` when it is given more than once.
fn single_arg(query: &str, name: &str) -> Result<Option<String>, ()> {
    let mut found = None;
    for pair in query.split('&') {
        let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
        if crate::plugins::cache::graphql_proxy_cache::decode(k) == name {
            if found.is_some() {
                return Err(());
            }
            found = Some(crate::plugins::cache::graphql_proxy_cache::decode(v));
        }
    }
    Ok(found)
}

/// A JSON body's `query` (a string) and `operationName` (a string or
/// null); a key given twice fails, as servers differ on which one wins.
struct Params {
    query: String,
    operation_name: Option<String>,
}

impl<'de> Deserialize<'de> for Params {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = Params;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("a GraphQL request object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Params, A::Error> {
                use serde::de::Error;
                let mut query: Option<String> = None;
                let mut name: Option<Option<String>> = None;
                while let Some(key) = map.next_key::<String>()? {
                    match key.as_str() {
                        "query" if query.is_some() => {
                            return Err(A::Error::duplicate_field("query"))
                        }
                        "query" => query = Some(map.next_value()?),
                        "operationName" if name.is_some() => {
                            return Err(A::Error::duplicate_field("operationName"))
                        }
                        "operationName" => name = Some(map.next_value()?),
                        _ => {
                            map.next_value::<IgnoredAny>()?;
                        }
                    }
                }
                Ok(Params {
                    query: query.ok_or_else(|| A::Error::missing_field("query"))?,
                    operation_name: name.flatten(),
                })
            }
        }
        d.deserialize_map(V)
    }
}

/// A selection at the root of an operation or fragment.
enum Sel<'a> {
    Field(&'a str),
    Spread(&'a str),
    Inline(Vec<Sel<'a>>),
}

struct Op<'a> {
    kind: &'static str,
    name: Option<&'a str>,
    selections: Vec<Sel<'a>>,
}

struct Document<'a> {
    operations: Vec<Op<'a>>,
    fragments: HashMap<&'a str, Vec<Sel<'a>>>,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Tok<'a> {
    /// One of `! $ & ( ) : = @ [ ] { | }`.
    Punct(u8),
    Spread,
    Name(&'a str),
    /// A number or a string.
    Scalar,
    End,
}

/// A recursive descent parser of executable documents (GraphQL spec,
/// September 2025), keeping only the root selections. Fails on what the
/// spec's grammar refuses, and past [`MAX_DEPTH`].
struct Parser<'a> {
    src: &'a str,
    pos: usize,
    tok: Tok<'a>,
    depth: usize,
}

type Res<T> = Option<T>;

fn name_start(b: u8) -> bool {
    b == b'_' || b.is_ascii_alphabetic()
}

fn name_char(b: u8) -> bool {
    b == b'_' || b.is_ascii_alphanumeric()
}

impl<'a> Parser<'a> {
    fn new(src: &'a str) -> Self {
        Parser {
            src,
            pos: 0,
            tok: Tok::End,
            depth: 0,
        }
    }

    fn byte(&self, i: usize) -> Option<u8> {
        self.src.as_bytes().get(i).copied()
    }

    /// Reads the next token into `tok`.
    fn advance(&mut self) -> Res<()> {
        let s = self.src.as_bytes();
        let mut i = self.pos;
        // ignored tokens: white space, line terminators, commas, comments, BOM
        loop {
            match s.get(i) {
                Some(b' ' | b'\t' | b'\n' | b'\r' | b',') => i += 1,
                Some(0xEF) if s[i..].starts_with("\u{feff}".as_bytes()) => i += 3,
                Some(b'#') => {
                    while !matches!(s.get(i), None | Some(b'\n' | b'\r')) {
                        i += 1;
                    }
                }
                _ => break,
            }
        }
        let Some(&b) = s.get(i) else {
            self.pos = i;
            self.tok = Tok::End;
            return Some(());
        };
        let (tok, end) = match b {
            b'!' | b'$' | b'&' | b'(' | b')' | b':' | b'=' | b'@' | b'[' | b']' | b'{' | b'|'
            | b'}' => (Tok::Punct(b), i + 1),
            b'.' => {
                if !s[i..].starts_with(b"...") {
                    return None;
                }
                (Tok::Spread, i + 3)
            }
            b'"' => (Tok::Scalar, self.string(i)?),
            b'-' | b'0'..=b'9' => (Tok::Scalar, self.number(i)?),
            b if name_start(b) => {
                let mut j = i + 1;
                while s.get(j).copied().is_some_and(name_char) {
                    j += 1;
                }
                (Tok::Name(&self.src[i..j]), j)
            }
            _ => return None,
        };
        self.tok = tok;
        self.pos = end;
        Some(())
    }

    /// `IntValue` or `FloatValue` at `i`, not followed by `.`, a digit or
    /// a name start; the end.
    fn number(&self, mut i: usize) -> Res<usize> {
        let digit = |i: usize| self.byte(i).is_some_and(|b| b.is_ascii_digit());
        let digits = |mut i: usize| {
            let start = i;
            while digit(i) {
                i += 1;
            }
            (i > start).then_some(i)
        };
        if self.byte(i) == Some(b'-') {
            i += 1;
        }
        match self.byte(i)? {
            b'0' => i += 1,
            b'1'..=b'9' => i = digits(i)?,
            _ => return None,
        }
        if self.byte(i) == Some(b'.') {
            i = digits(i + 1)?;
        }
        if matches!(self.byte(i), Some(b'e' | b'E')) {
            i += 1;
            if matches!(self.byte(i), Some(b'+' | b'-')) {
                i += 1;
            }
            i = digits(i)?;
        }
        match self.byte(i) {
            Some(b) if b == b'.' || b.is_ascii_digit() || name_start(b) => None,
            _ => Some(i),
        }
    }

    /// `StringValue` (quoted or block) starting at `i`; the end.
    fn string(&self, i: usize) -> Res<usize> {
        let s = self.src.as_bytes();
        // a source character: no control character but tab and line terminators
        let allowed = |b: u8| b >= 0x20 || matches!(b, b'\t' | b'\n' | b'\r');
        if s[i..].starts_with(b"\"\"\"") {
            let mut j = i + 3;
            loop {
                let rest = s.get(j..)?;
                if rest.starts_with(b"\\\"\"\"") {
                    j += 4;
                } else if rest.starts_with(b"\"\"\"") {
                    return Some(j + 3);
                } else if allowed(*rest.first()?) {
                    j += 1;
                } else {
                    return None;
                }
            }
        }
        let hex = |b: u8| b.is_ascii_hexdigit();
        let mut j = i + 1;
        loop {
            match *s.get(j)? {
                b'"' => return Some(j + 1),
                b'\n' | b'\r' => return None,
                b'\\' => match *s.get(j + 1)? {
                    b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => j += 2,
                    b'u' if s.get(j + 2) == Some(&b'{') => {
                        let mut k = j + 3;
                        while s.get(k).copied().is_some_and(hex) {
                            k += 1;
                        }
                        if k == j + 3 || s.get(k) != Some(&b'}') {
                            return None;
                        }
                        j = k + 1;
                    }
                    b'u' => {
                        if !s.get(j + 2..j + 6)?.iter().all(|b| hex(*b)) {
                            return None;
                        }
                        j += 6;
                    }
                    _ => return None,
                },
                b if allowed(b) => j += 1,
                _ => return None,
            }
        }
    }

    fn punct(&self, p: u8) -> bool {
        self.tok == Tok::Punct(p)
    }

    fn expect(&mut self, p: u8) -> Res<()> {
        if !self.punct(p) {
            return None;
        }
        self.advance()
    }

    fn name(&mut self) -> Res<&'a str> {
        let Tok::Name(n) = self.tok else {
            return None;
        };
        self.advance()?;
        Some(n)
    }

    /// Runs `f` one level deeper, failing past [`MAX_DEPTH`].
    fn nested<T>(&mut self, f: impl FnOnce(&mut Self) -> Res<T>) -> Res<T> {
        if self.depth == MAX_DEPTH {
            return None;
        }
        self.depth += 1;
        let r = f(self);
        self.depth -= 1;
        r
    }

    fn document(mut self) -> Res<Document<'a>> {
        self.advance()?;
        let mut doc = Document {
            operations: Vec::new(),
            fragments: HashMap::new(),
        };
        loop {
            match self.tok {
                Tok::End if !doc.operations.is_empty() || !doc.fragments.is_empty() => break,
                Tok::Punct(b'{') => {
                    let selections = self.selection_set(true)?;
                    doc.operations.push(Op {
                        kind: "query",
                        name: None,
                        selections,
                    });
                }
                Tok::Name(kw @ ("query" | "mutation" | "subscription")) => {
                    self.advance()?;
                    let kind = match kw {
                        "query" => "query",
                        "mutation" => "mutation",
                        _ => "subscription",
                    };
                    let name = match self.tok {
                        Tok::Name(_) => Some(self.name()?),
                        _ => None,
                    };
                    if self.punct(b'(') {
                        self.variable_definitions()?;
                    }
                    self.directives()?;
                    let selections = self.selection_set(true)?;
                    doc.operations.push(Op {
                        kind,
                        name,
                        selections,
                    });
                }
                Tok::Name("fragment") => {
                    self.advance()?;
                    let name = self.fragment_name()?;
                    self.type_condition()?;
                    self.directives()?;
                    let selections = self.selection_set(true)?;
                    // fragment names are unique in a valid document
                    if doc.fragments.insert(name, selections).is_some() {
                        return None;
                    }
                }
                _ => return None,
            }
        }
        Some(doc)
    }

    fn fragment_name(&mut self) -> Res<&'a str> {
        match self.tok {
            Tok::Name("on") => None,
            _ => self.name(),
        }
    }

    fn type_condition(&mut self) -> Res<()> {
        if self.tok != Tok::Name("on") {
            return None;
        }
        self.advance()?;
        self.name().map(drop)
    }

    /// `{ Selection+ }`; the selections when `keep` (at the root).
    fn selection_set(&mut self, keep: bool) -> Res<Vec<Sel<'a>>> {
        self.nested(|p| {
            p.expect(b'{')?;
            let mut out = Vec::new();
            loop {
                let sel = p.selection(keep)?;
                if keep {
                    out.push(sel);
                }
                if p.punct(b'}') {
                    p.advance()?;
                    return Some(out);
                }
            }
        })
    }

    fn selection(&mut self, keep: bool) -> Res<Sel<'a>> {
        if self.tok == Tok::Spread {
            self.advance()?;
            return match self.tok {
                Tok::Name(n) if n != "on" => {
                    self.advance()?;
                    self.directives()?;
                    Some(Sel::Spread(n))
                }
                _ => {
                    if self.tok == Tok::Name("on") {
                        self.type_condition()?;
                    }
                    self.directives()?;
                    Some(Sel::Inline(self.selection_set(keep)?))
                }
            };
        }
        let mut name = self.name()?;
        if self.punct(b':') {
            self.advance()?;
            name = self.name()?;
        }
        if self.punct(b'(') {
            self.arguments()?;
        }
        self.directives()?;
        if self.punct(b'{') {
            self.selection_set(false)?;
        }
        Some(Sel::Field(name))
    }

    /// `( Argument+ )`
    fn arguments(&mut self) -> Res<()> {
        self.expect(b'(')?;
        loop {
            self.name()?;
            self.expect(b':')?;
            self.value()?;
            if self.punct(b')') {
                return self.advance();
            }
        }
    }

    fn directives(&mut self) -> Res<()> {
        while self.punct(b'@') {
            self.advance()?;
            self.name()?;
            if self.punct(b'(') {
                self.arguments()?;
            }
        }
        Some(())
    }

    /// `( VariableDefinition+ )`
    fn variable_definitions(&mut self) -> Res<()> {
        self.expect(b'(')?;
        loop {
            self.expect(b'$')?;
            self.name()?;
            self.expect(b':')?;
            self.ty()?;
            if self.punct(b'=') {
                self.advance()?;
                self.value()?;
            }
            self.directives()?;
            if self.punct(b')') {
                return self.advance();
            }
        }
    }

    fn ty(&mut self) -> Res<()> {
        if self.punct(b'[') {
            self.nested(|p| {
                p.advance()?;
                p.ty()?;
                p.expect(b']')
            })?;
        } else {
            self.name()?;
        }
        if self.punct(b'!') {
            self.advance()?;
        }
        Some(())
    }

    fn value(&mut self) -> Res<()> {
        match self.tok {
            Tok::Punct(b'$') => {
                self.advance()?;
                self.name().map(drop)
            }
            Tok::Scalar | Tok::Name(_) => self.advance(),
            Tok::Punct(b'[') => self.nested(|p| {
                p.advance()?;
                while !p.punct(b']') {
                    p.value()?;
                }
                p.advance()
            }),
            Tok::Punct(b'{') => self.nested(|p| {
                p.advance()?;
                while !p.punct(b'}') {
                    p.name()?;
                    p.expect(b':')?;
                    p.value()?;
                }
                p.advance()
            }),
            _ => None,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn op(query: &str, name: Option<&str>) -> Option<(&'static str, String, Vec<String>)> {
        operation(query, name).map(|o| (o.kind, o.name, o.root_fields))
    }

    fn fields(list: &[&str]) -> Vec<String> {
        list.iter().map(|s| s.to_string()).collect()
    }

    #[test]
    fn reads_the_kind_name_and_root_fields() {
        assert_eq!(
            op("{ users { id } me }", None),
            Some(("query", String::new(), fields(&["users", "me"])))
        );
        assert_eq!(
            op(
                "query List($n: Int = 3) @cached { users(first: $n) { id } }",
                None
            ),
            Some(("query", "List".into(), fields(&["users"])))
        );
        assert_eq!(
            op("mutation Add { addUser(name: \"x\") { id } }", None),
            Some(("mutation", "Add".into(), fields(&["addUser"])))
        );
        assert_eq!(
            op("subscription OnUser { userAdded { id } }", None),
            Some(("subscription", "OnUser".into(), fields(&["userAdded"])))
        );
    }

    #[test]
    fn root_fields_are_names_not_aliases_once_each() {
        assert_eq!(
            op("{ a: secret b: secret public __typename }", None)
                .unwrap()
                .2,
            fields(&["secret", "public", "__typename"])
        );
    }

    #[test]
    fn fragments_at_the_root_count_as_their_fields() {
        let q = "query Q { ...F ... on Query { inline } ... @include(if: true) { bare } }
                 fragment F on Query { viaF ...G }
                 fragment G on Query { viaG viaF }";
        assert_eq!(
            op(q, None).unwrap().2,
            fields(&["viaF", "viaG", "inline", "bare"])
        );
        // a fragment spread twice, or in a cycle, is merged once
        let q = "{ ...F ...F } fragment F on Query { a ...H } fragment H on Query { b ...F }";
        assert_eq!(op(q, None).unwrap().2, fields(&["a", "b"]));
        // nested selections are not root fields
        assert_eq!(
            op("{ a { ...F } } fragment F on A { b }", None).unwrap().2,
            fields(&["a"])
        );
    }

    #[test]
    fn unknown_or_repeated_fragments_leave_no_operation() {
        assert_eq!(op("{ ...Missing }", None), None);
        let q = "{ ...F } fragment F on Query { a } fragment F on Query { b }";
        assert_eq!(op(q, None), None);
    }

    #[test]
    fn the_operation_is_chosen_by_name_or_alone() {
        let q = "query A { a } mutation B { b } fragment F on Query { f }";
        assert_eq!(op(q, Some("B")).unwrap().0, "mutation");
        assert_eq!(op(q, Some("A")).unwrap().2, fields(&["a"]));
        // several operations and no name: the server would refuse it, and
        // which one it runs is not for the gateway to guess
        assert_eq!(op(q, None), None);
        assert_eq!(op(q, Some("C")), None);
        assert_eq!(op(q, Some("")), None);
        // the name must be unique
        assert_eq!(op("query A { a } query A { b }", Some("A")), None);
        // a lone operation, named or not
        assert_eq!(op("query A { a }", None).unwrap().1, "A");
        assert_eq!(op("{ a }", Some("A")), None);
    }

    #[test]
    fn strings_and_comments_are_read_as_the_spec_says() {
        // an escaped backslash ends the string: `b` is a root field
        assert_eq!(
            op(r#"{ a(x: "\\") b }"#, None).unwrap().2,
            fields(&["a", "b"])
        );
        // `#` inside a string is no comment, outside one it is
        assert_eq!(
            op("{ a(x: \"#\") b # c\n d }", None).unwrap().2,
            fields(&["a", "b", "d"])
        );
        // block strings may hold quotes, braces and newlines
        let q = "{ a(x: \"\"\" } \\\"\"\" \" \n { \"\"\") b }";
        assert_eq!(op(q, None).unwrap().2, fields(&["a", "b"]));
        // escapes, null, lists, objects, numbers
        let q =
            r#"{ a(s: "\u00e9\u{1F600}\n\"", n: null, l: [1, -2.5e3, true, E], o: {k: {j: $v}}) }"#;
        assert_eq!(op(q, None).unwrap().2, fields(&["a"]));
        // commas and a byte order mark are ignored
        assert_eq!(op("\u{feff}{a,,b,}", None).unwrap().2, fields(&["a", "b"]));
    }

    #[test]
    fn what_a_server_would_refuse_leaves_no_operation() {
        for bad in [
            "",
            "{}",
            "{ a",
            "{ a } }",
            "query",
            r#"{ a(x: "\q") }"#, // unknown escape
            "{ a(x: \"line\nbreak\") }",
            "{ a(x: \"\"\" never closed }",
            "{ a(x: 01) }", // leading zero
            "{ a(x: 1.) }",
            "{ a(x: 1e) }",
            "{ a(x: 12abc) }", // a name right after a number
            "{ a(x: .5) }",
            "{ a(x:) }",
            "{ a() }",
            "{ ...on }", // `on` is no fragment name
            "fragment on on Q { a }",
            "type Query { a: Int }", // not an executable definition
            "{ a } garbage",
            "{ a é }",
            "{ a(x: \"\u{1}\") }", // a control character
            "{ a .. b }",
        ] {
            assert_eq!(op(bad, None), None, "{bad:?}");
        }
    }

    #[test]
    fn deep_documents_leave_no_operation_without_overflowing() {
        let deep = |n: usize| format!("{}{}", "{ a ".repeat(n), "}".repeat(n));
        assert!(op(&deep(MAX_DEPTH), None).is_some());
        assert_eq!(op(&deep(MAX_DEPTH + 1), None), None);
        let list = format!("{{ a(x: {}{}) }}", "[".repeat(100_000), "]".repeat(100_000));
        assert_eq!(op(&list, None), None);
        // a long chain of fragments is followed without recursion
        let mut q = String::from("{ ...F0 }");
        for i in 0..20_000 {
            q.push_str(&format!(" fragment F{i} on Q {{ f{i} ...F{} }}", i + 1));
        }
        q.push_str(" fragment F20000 on Q { last }");
        assert_eq!(op(&q, None).unwrap().2.len(), 20_001);
    }

    fn body(data: &str) -> RequestBody {
        RequestBody {
            data: data.to_string().into(),
            complete: true,
            declared: Some(data.len() as u64),
        }
    }

    fn post(ct: &str) -> Req {
        Req::get("/graphql")
            .method("POST")
            .header("content-type", ct)
            .header("content-length", "10")
    }

    fn from(req: &Req, b: Option<&RequestBody>) -> Option<(&'static str, String, Vec<String>)> {
        from_request(&req.info(), b).map(|o| (o.kind, o.name, o.root_fields))
    }

    #[test]
    fn a_get_request_reads_its_arguments() {
        let r = Req::get("/graphql?query=query+A%7Ba%7Dquery+B%7Bb%7D&operationName=B");
        assert_eq!(from(&r, None), Some(("query", "B".into(), fields(&["b"]))));
        let r = Req::get("/graphql?query=%7Bme%7D");
        assert_eq!(from(&r, None).unwrap().2, fields(&["me"]));
        // repeated arguments: servers differ on which one they take
        for q in [
            "query=%7Ba%7D&query=%7Bb%7D",
            "query=%7Ba%7D&operationName=A&operationName=B",
            "operationName=A",
            "",
        ] {
            let r = Req::get(&format!("/graphql?{q}"));
            assert_eq!(from(&r, None), None, "{q}");
        }
        // a GET with a body: some servers read it
        let r = Req::get("/graphql?query=%7Ba%7D").header("content-length", "5");
        assert_eq!(from(&r, None), None);
        let r = Req::get("/graphql?query=%7Ba%7D").header("content-type", "application/json");
        assert_eq!(from(&r, None), None);
    }

    #[test]
    fn a_post_request_reads_its_json_or_graphql_body() {
        let json =
            r#"{"query":"query A { a } query B { b }","operationName":"A","variables":{"x":[1]}}"#;
        let r = post("application/json");
        assert_eq!(
            from(&r, Some(&body(json))),
            Some(("query", "A".into(), fields(&["a"])))
        );
        let r = post("Application/JSON; charset=utf-8");
        let b = body(r#"{"operationName":null,"query":"{ me }"}"#);
        assert_eq!(from(&r, Some(&b)).unwrap().2, fields(&["me"]));
        // keys may be escaped, as JSON allows
        let b = body(r#"{"\u0071uery":"{ me }"}"#);
        assert_eq!(from(&r, Some(&b)).unwrap().2, fields(&["me"]));
        let r = post("application/graphql");
        assert_eq!(
            from(&r, Some(&body("mutation { m }"))).unwrap().0,
            "mutation"
        );
    }

    #[test]
    fn ambiguous_or_unreadable_posts_leave_no_operation() {
        let r = post("application/json");
        for b in [
            r#"{"query":"{ a }","query":"{ b }"}"#,
            r#"{"query":"{ a }","operationName":"A","operationName":"B"}"#,
            r#"[{"query":"{ a }"}]"#, // a batch
            r#"{"query":null}"#,
            r#"{"query":7}"#,
            r#"{"operationName":"A"}"#,
            r#"{"query":"{ a }","operationName":7}"#,
            r#"{"query":"{ a }"} x"#,
            "{",
        ] {
            assert_eq!(from(&r, Some(&body(b))), None, "{b}");
        }
        let ok = body(r#"{"query":"{ a }"}"#);
        // the query also in the URL: some servers take that one
        let mut r = post("application/json");
        r.query = Some("query=%7Bb%7D".into());
        assert_eq!(from(&r, Some(&ok)), None);
        let mut r = post("application/json");
        r.query = Some("operationName=B".into());
        assert_eq!(from(&r, Some(&ok)), None);
        // other media types, two Content-Types, none
        for ct in ["text/plain", "application/jsonx", "multipart/form-data"] {
            assert_eq!(from(&post(ct), Some(&ok)), None, "{ct}");
        }
        let r = post("application/json").header("content-type", "application/graphql");
        assert_eq!(from(&r, Some(&ok)), None);
        // no body read, an incomplete one, or one over the limit
        assert_eq!(from(&post("application/json"), None), None);
        let mut part = body(r#"{"query":"{ a }"}"#);
        part.complete = false;
        assert_eq!(from(&post("application/json"), Some(&part)), None);
        let big = format!(r#"{{"query":"{{ a }}","pad":"{}"}}"#, "x".repeat(MAX_SIZE));
        assert_eq!(from(&post("application/json"), Some(&body(&big))), None);
        // other methods
        let r = post("application/json").method("PUT");
        assert_eq!(from(&r, Some(&ok)), None);
    }

    #[test]
    fn only_posts_with_a_graphql_media_type_want_the_body_read() {
        assert!(wants_body(&post("application/json").info()));
        assert!(wants_body(
            &post("application/graphql; charset=utf-8").info()
        ));
        let chunked = Req::get("/g")
            .method("POST")
            .header("content-type", "application/json")
            .header("transfer-encoding", "chunked");
        assert!(wants_body(&chunked.info()));
        assert!(!wants_body(&post("text/plain").info()));
        assert!(!wants_body(&post("application/json").method("PUT").info()));
        // no declared length: over HTTP/2 there may still be a body
        let h2 = Req::get("/g")
            .method("POST")
            .header("content-type", "application/json");
        assert!(wants_body(&h2.info()));
        assert!(!wants_body(&Req::get("/g?query=%7Ba%7D").info()));
    }

    #[test]
    fn configurations_mentioning_the_variables_are_found() {
        assert!(mentions(&json!([["graphql_operation", "==", "query"]])));
        assert!(mentions(&json!({"log_format": {"op": "${graphql_name}"}})));
        assert!(mentions(
            &json!({"rules": [{"match": [{"vars": [["graphql_root_fields", "has", "a"]]}]}]})
        ));
        assert!(mentions(
            &json!({"source": "return ctx.var.graphql_root_fields;"})
        ));
        assert!(!mentions(&json!([["http_x_graphql_name", "==", "1"]])));
        assert!(!mentions(&json!([["graphql_names", "==", "1"]])));
        assert!(!mentions(&json!({"graphql": {"query": "{ a }"}})));
    }
}
