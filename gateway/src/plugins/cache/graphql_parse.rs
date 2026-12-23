// SPDX-License-Identifier: Apache-2.0 AND MIT
// Copyright 2026 FuseOne. The grammar is ported from graphql-lua 0.0.2
// (https://github.com/bjornbytes/graphql-lua), Copyright (c) 2015 Bjorn
// Swenson, MIT; see THIRD-PARTY-NOTICES.txt. Changes: rewritten in Rust,
// keeping only what graphql-proxy-cache reads.

//! The GraphQL parser APISIX's graphql-proxy-cache uses (graphql-lua 0.0.2,
//! an LPeg grammar), ported rule by rule so the same queries parse and fail
//! on both gateways. It knows less than the GraphQL spec: no
//! `subscription`, no `null`, no block strings, comments cut by counting
//! quotes. Only what graphql-proxy-cache reads is kept: each definition's
//! kind.
//!
//! PEG semantics throughout: ordered choice commits to the first
//! alternative that matches, repetitions are greedy and never give back.

/// A top-level definition of a document.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Definition {
    Query,
    Mutation,
    Fragment,
}

/// LPeg's backtrack stack holds 400 entries; past them the match fails and
/// APISIX answers as for a syntax error. Nesting is charged against the
/// same budget with costs fitted to what APISIX 3.16 accepts (see
/// `nesting_limits_match_apisix`): 6 for the document, then per level 6 for
/// a selection set or an object, 4 for a list, 2 for arguments and 4 more
/// for a directive's. It also bounds recursion here.
const STACK: usize = 400;
const DOCUMENT: usize = 6;
const SELECTION_SET: usize = 6;
const OBJECT: usize = 6;
const LIST: usize = 4;
const ARGUMENTS: usize = 2;
const DIRECTIVE: usize = 4;

/// The document's definitions, or `None` when it does not parse.
pub fn parse(query: &str) -> Option<Vec<Definition>> {
    let src = strip_comments(query.as_bytes());
    let mut p = Parser {
        s: &src,
        stack: DOCUMENT,
        defs: Vec::new(),
    };
    let mut at = p.ws(0);
    while let Some(end) = p.definition(at) {
        at = p.sep(end);
    }
    (at == src.len()).then_some(p.defs)
}

/// graphql-lua's `stripComments`: a `#` starts a comment unless an odd
/// number of quotes (counted as its Lua pattern counts them) precede it on
/// its line.
fn strip_comments(src: &[u8]) -> Vec<u8> {
    let mut text = src.to_vec();
    text.push(b'\n');
    let mut out = Vec::with_capacity(text.len());
    for line in text.split_inclusive(|b| *b == b'\n') {
        let mut index = 0;
        let mut cut = None;
        while let Some(off) = line[index..].iter().position(|b| *b == b'#') {
            let pos = index + off;
            let chunk = &line[..pos];
            if quotes(chunk).is_multiple_of(2) {
                cut = Some(pos);
                break;
            }
            index = pos + 1;
        }
        match cut {
            Some(pos) => {
                out.extend_from_slice(&line[..pos]);
                out.push(b'\n');
            }
            None => out.extend_from_slice(line),
        }
    }
    out.pop();
    out
}

/// Matches of the Lua pattern `[^\\]"`, scanned left to right without
/// overlap.
fn quotes(chunk: &[u8]) -> usize {
    let (mut n, mut i) = (0, 0);
    while i + 1 < chunk.len() {
        if chunk[i] != b'\\' && chunk[i + 1] == b'"' {
            n += 1;
            i += 2;
        } else {
            i += 1;
        }
    }
    n
}

struct Parser<'a> {
    s: &'a [u8],
    stack: usize,
    defs: Vec<Definition>,
}

fn name_start(b: u8) -> bool {
    b == b'_' || b.is_ascii_alphabetic()
}

fn name_char(b: u8) -> bool {
    b == b'_' || b.is_ascii_alphanumeric()
}

impl Parser<'_> {
    fn at(&self, i: usize) -> Option<u8> {
        self.s.get(i).copied()
    }

    fn lit(&self, i: usize, l: &str) -> Option<usize> {
        self.s[i.min(self.s.len())..]
            .starts_with(l.as_bytes())
            .then_some(i + l.len())
    }

    fn ws(&self, mut i: usize) -> usize {
        while matches!(self.at(i), Some(b' ' | b'\t' | b'\r' | b'\n')) {
            i += 1;
        }
        i
    }

    /// `ws * comma * ws`, after each item of a `list`.
    fn sep(&self, i: usize) -> usize {
        let mut i = self.ws(i);
        while self.at(i) == Some(b',') {
            i += 1;
        }
        self.ws(i)
    }

    /// `list(item, min)`: items each followed by `sep`.
    fn list(
        &mut self,
        mut i: usize,
        min: usize,
        item: fn(&mut Self, usize) -> Option<usize>,
    ) -> Option<usize> {
        let mut n = 0;
        while let Some(end) = item(self, i) {
            i = self.sep(end);
            n += 1;
        }
        (n >= min).then_some(i)
    }

    /// Runs `f` with `cost` more of the stack in use, failing as LPeg does
    /// when that overflows it.
    fn nested<T>(&mut self, cost: usize, f: impl FnOnce(&mut Self) -> Option<T>) -> Option<T> {
        if self.stack + cost > STACK {
            return None;
        }
        self.stack += cost;
        let r = f(self);
        self.stack -= cost;
        r
    }

    fn raw_name(&self, i: usize) -> Option<usize> {
        if !name_start(self.at(i)?) {
            return None;
        }
        let mut j = i + 1;
        while self.at(j).is_some_and(name_char) {
            j += 1;
        }
        Some(j)
    }

    /// `rawName - ('on' * -rawName)`
    fn fragment_name(&self, i: usize) -> Option<usize> {
        if let Some(j) = self.lit(i, "on") {
            self.raw_name(j)?;
        }
        self.raw_name(i)
    }

    fn definition(&mut self, i: usize) -> Option<usize> {
        if let Some((end, kind)) = self.operation(i) {
            self.defs.push(kind);
            return Some(end);
        }
        let end = self.fragment_definition(i)?;
        self.defs.push(Definition::Fragment);
        Some(end)
    }

    fn operation(&mut self, i: usize) -> Option<(usize, Definition)> {
        let typed = (|| {
            let (j, kind) = match self.lit(i, "query") {
                Some(j) => (j, Definition::Query),
                None => (self.lit(i, "mutation")?, Definition::Mutation),
            };
            let mut j = self.ws(j);
            j = self.raw_name(j).unwrap_or(j);
            j = self.variable_definitions(j).unwrap_or(j);
            j = self.directives(j).unwrap_or(j);
            Some((self.selection_set(j)?, kind))
        })();
        typed.or_else(|| Some((self.selection_set(i)?, Definition::Query)))
    }

    fn fragment_definition(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(i, "fragment")?;
        let j = self.fragment_name(self.ws(j))?;
        let j = self.type_condition(self.ws(j))?;
        self.selection_set(self.ws(j))
    }

    fn selection_set(&mut self, i: usize) -> Option<usize> {
        self.nested(SELECTION_SET, |p| {
            let j = p.lit(p.ws(i), "{")?;
            let j = p.list(p.ws(j), 0, Self::selection)?;
            p.lit(p.ws(j), "}")
        })
    }

    fn selection(&mut self, i: usize) -> Option<usize> {
        let i = self.ws(i);
        self.field(i)
            .or_else(|| self.fragment_spread(i))
            .or_else(|| self.inline_fragment(i))
    }

    fn alias(&self, i: usize) -> Option<usize> {
        let j = self.raw_name(self.ws(i))?;
        Some(self.ws(self.lit(j, ":")?))
    }

    fn field(&mut self, i: usize) -> Option<usize> {
        let mut j = self.ws(i);
        j = self.alias(j).unwrap_or(j);
        j = self.raw_name(j)?;
        j = self.arguments(j).unwrap_or(j);
        j = self.directives(j).unwrap_or(j);
        Some(self.selection_set(j).unwrap_or(j))
    }

    fn fragment_spread(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(self.ws(i), "...")?;
        let j = self.fragment_name(self.ws(j))?;
        Some(self.directives(j).unwrap_or(j))
    }

    fn inline_fragment(&mut self, i: usize) -> Option<usize> {
        let mut j = self.ws(self.lit(self.ws(i), "...")?);
        j = self.type_condition(j).unwrap_or(j);
        j = self.directives(j).unwrap_or(j);
        self.selection_set(j)
    }

    fn type_condition(&self, i: usize) -> Option<usize> {
        let j = self.lit(i, "on")?;
        self.raw_name(self.ws(j))
    }

    fn argument(&mut self, i: usize) -> Option<usize> {
        let j = self.raw_name(self.ws(i))?;
        let j = self.lit(j, ":")?;
        self.value(j)
    }

    fn arguments(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(i, "(")?;
        let j = self.nested(ARGUMENTS, |p| p.list(j, 1, Self::argument))?;
        self.lit(j, ")")
    }

    fn directive(&mut self, i: usize) -> Option<usize> {
        let j = self.raw_name(self.lit(i, "@")?)?;
        let args = self.nested(DIRECTIVE, |p| p.arguments(j));
        Some(args.unwrap_or(j))
    }

    fn directives(&mut self, i: usize) -> Option<usize> {
        let j = self.list(self.ws(i), 1, Self::directive)?;
        Some(self.ws(j))
    }

    fn variable(&self, i: usize) -> Option<usize> {
        let j = self.lit(self.ws(i), "$")?;
        self.raw_name(j)
    }

    fn variable_definition(&mut self, i: usize) -> Option<usize> {
        let j = self.variable(self.ws(i))?;
        let j = self.lit(self.ws(j), ":")?;
        let mut j = self.ty(self.ws(j))?;
        let default = self.lit(self.ws(j), "=").and_then(|k| self.value(k));
        j = default.unwrap_or(j);
        while self.at(j) == Some(b',') {
            j += 1;
        }
        Some(self.ws(j))
    }

    fn variable_definitions(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(self.ws(i), "(")?;
        let j = self.list(j, 1, Self::variable_definition)?;
        self.lit(j, ")")
    }

    /// `(name + listType) * '!' + listType + name`. graphql-lua matches
    /// `listType` twice at the same place, exponential in the nesting; it
    /// is matched once here, to the same end.
    fn ty(&mut self, i: usize) -> Option<usize> {
        let list = self.list_type(i);
        let name = self.raw_name(i);
        if let Some(k) = name.or(list).and_then(|j| self.lit(j, "!")) {
            return Some(k);
        }
        list.or(name)
    }

    fn list_type(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(i, "[")?;
        self.nested(LIST, |p| {
            let j = p.ty(p.ws(j))?;
            p.lit(p.ws(j), "]")
        })
    }

    fn value(&mut self, i: usize) -> Option<usize> {
        let i = self.ws(i);
        self.variable(i)
            .or_else(|| self.object_value(i))
            .or_else(|| self.list_value(i))
            .or_else(|| self.enum_value(i))
            .or_else(|| self.string_value(i))
            .or_else(|| self.boolean_value(i))
            .or_else(|| self.float_value(i))
            .or_else(|| self.int_part(i))
    }

    fn list_value(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(i, "[")?;
        let j = self.nested(LIST, |p| p.list(j, 0, Self::value))?;
        self.lit(j, "]")
    }

    fn object_field(&mut self, i: usize) -> Option<usize> {
        let j = self.raw_name(self.ws(i))?;
        let j = self.lit(self.ws(j), ":")?;
        let mut j = self.value(self.ws(j))?;
        while self.at(j) == Some(b',') {
            j += 1;
        }
        Some(j)
    }

    fn object_value(&mut self, i: usize) -> Option<usize> {
        let j = self.lit(i, "{")?;
        let j = self.nested(OBJECT, |p| p.list(p.ws(j), 0, Self::object_field))?;
        self.lit(self.ws(j), "}")
    }

    /// `rawName - 'true' - 'false' - 'null'`: prefixes refused.
    fn enum_value(&self, i: usize) -> Option<usize> {
        if ["true", "false", "null"]
            .iter()
            .any(|w| self.lit(i, w).is_some())
        {
            return None;
        }
        self.raw_name(i)
    }

    fn string_value(&self, i: usize) -> Option<usize> {
        let mut j = self.lit(i, "\"")?;
        loop {
            match self.at(j)? {
                b'"' => return Some(j + 1),
                b'\n' => return None,
                b'\\' if self.at(j + 1) == Some(b'"') => j += 2,
                _ => j += 1,
            }
        }
    }

    fn boolean_value(&self, i: usize) -> Option<usize> {
        self.lit(i, "true").or_else(|| self.lit(i, "false"))
    }

    fn int_part(&self, i: usize) -> Option<usize> {
        let j = self.lit(i, "-").unwrap_or(i);
        match self.at(j)? {
            b'0' => Some(j + 1),
            b'1'..=b'9' => {
                let mut k = j + 1;
                while self.at(k).is_some_and(|b| b.is_ascii_digit()) {
                    k += 1;
                }
                Some(k)
            }
            _ => None,
        }
    }

    fn digits(&self, i: usize) -> Option<usize> {
        let mut j = i;
        while self.at(j).is_some_and(|b| b.is_ascii_digit()) {
            j += 1;
        }
        (j > i).then_some(j)
    }

    fn fraction(&self, i: usize) -> Option<usize> {
        self.digits(self.lit(i, ".")?)
    }

    fn exponent(&self, i: usize) -> Option<usize> {
        if !matches!(self.at(i)?, b'e' | b'E') {
            return None;
        }
        let j = i + 1;
        let j = if matches!(self.at(j), Some(b'+' | b'-')) {
            j + 1
        } else {
            j
        };
        self.digits(j)
    }

    fn float_value(&self, i: usize) -> Option<usize> {
        let j = self.int_part(i)?;
        if let Some(k) = self.fraction(j) {
            return Some(self.exponent(k).unwrap_or(k));
        }
        self.exponent(j)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use Definition::*;

    #[test]
    fn queries_mutations_and_fragments() {
        assert_eq!(parse("{ a }"), Some(vec![Query]));
        assert_eq!(parse("query Q { a b { c } }"), Some(vec![Query]));
        assert_eq!(
            parse("mutation M($x: Int!) { set(v: $x) { ok } }"),
            Some(vec![Mutation])
        );
        assert_eq!(
            parse("query { ...F } fragment F on T { a }"),
            Some(vec![Query, Fragment])
        );
        assert_eq!(parse("{ a } mutation { b }"), Some(vec![Query, Mutation]));
        assert_eq!(
            parse("{ x: a(b: 1, c: \"s\", d: [1, 2.5e3], e: {f: g}) @skip(if: true) }"),
            Some(vec![Query])
        );
        assert_eq!(
            parse("{ ... on T { a } ... @include(if: $v) { b } }"),
            Some(vec![Query])
        );
        assert_eq!(parse("query ($a: [Int!]! = [1]) { a }"), Some(vec![Query]));
    }

    #[test]
    fn empty_documents_parse_with_no_definitions() {
        assert_eq!(parse(""), Some(vec![]));
        assert_eq!(parse("  \n "), Some(vec![]));
        assert_eq!(parse("# only a comment"), Some(vec![]));
    }

    #[test]
    fn what_graphql_lua_does_not_know_fails() {
        assert_eq!(parse("subscription { a }"), None);
        assert_eq!(parse("{ a(x: null) }"), None);
        assert_eq!(parse("{ a(x: \"\"\"block\"\"\") }"), None);
        assert_eq!(
            parse("{ a(x: trueish) }"),
            None,
            "true is refused as a prefix of enums"
        );
        assert_eq!(parse("{ a "), None);
        assert_eq!(parse("{ a } }"), None);
        assert_eq!(parse("fragment on on T { a }"), None);
        assert_eq!(parse("{ a(x: \"line\nbreak\") }"), None);
        assert_eq!(
            parse("{ a(b : 1) }"),
            None,
            "no space before the colon of an argument"
        );
    }

    #[test]
    fn comments_are_cut_by_counting_quotes() {
        assert_eq!(parse("{ a # comment }\n }"), Some(vec![Query]));
        // the # inside the string is not a comment
        assert_eq!(parse("{ a(s: \"x#y\") }"), Some(vec![Query]));
        assert_eq!(quotes(b"a\"b\"c"), 2);
        assert_eq!(
            quotes(b"\"x"),
            0,
            "a quote at the line start is not counted"
        );
        assert_eq!(quotes(b"a\\\"b"), 0);
    }

    #[test]
    fn deep_nesting_fails_instead_of_overflowing() {
        let deep = "{a".repeat(10_000) + &"}".repeat(10_000);
        assert_eq!(parse(&deep), None);
        let fine = "{a".repeat(20) + &"}".repeat(20);
        assert_eq!(parse(&fine), Some(vec![Query]));
    }

    /// The deepest of each shape APISIX 3.16 still parses (LPeg's 400-entry
    /// backtrack stack), measured on the bench; one level more fails.
    #[test]
    fn nesting_limits_match_apisix() {
        fn rep(s: &str, n: usize) -> String {
            s.repeat(n)
        }
        type Shape = Box<dyn Fn(usize) -> String>;
        let shapes: Vec<(&str, usize, Shape)> = vec![
            ("selections", 65, Box::new(|n| rep("{a", n) + &rep("}", n))),
            ("aliases", 65, Box::new(|n| rep("{x: a", n) + &rep("}", n))),
            (
                "arguments",
                65,
                Box::new(|n| rep("{a(b: 1)", n) + &rep("}", n)),
            ),
            (
                "directives",
                65,
                Box::new(|n| rep("{a @d", n) + &rep("}", n)),
            ),
            (
                "inline fragments",
                64,
                Box::new(|n| rep("{ ... on T ", n) + "{a" + &rep("}", n + 1)),
            ),
            (
                "fragment",
                65,
                Box::new(|n| "fragment F on T ".to_string() + &rep("{a", n) + &rep("}", n)),
            ),
            (
                "mutation",
                65,
                Box::new(|n| "mutation ".to_string() + &rep("{a", n) + &rep("}", n)),
            ),
            (
                "lists",
                96,
                Box::new(|n| "{ a(x: ".to_string() + &rep("[", n) + &rep("]", n) + ") }"),
            ),
            (
                "list values",
                96,
                Box::new(|n| "{ a(x: ".to_string() + &rep("[1, ", n) + &rep("]", n) + ") }"),
            ),
            (
                "objects",
                64,
                Box::new(|n| "{ a(x: ".to_string() + &rep("{b: ", n) + "1" + &rep("}", n) + ") }"),
            ),
            (
                "objects of lists",
                38,
                Box::new(|n| {
                    "{ a(x: ".to_string() + &rep("{b: [", n) + "1" + &rep("]}", n) + ") }"
                }),
            ),
            (
                "directive lists",
                95,
                Box::new(|n| "{ a @d(x: ".to_string() + &rep("[", n) + &rep("]", n) + ") }"),
            ),
            (
                "default lists",
                98,
                Box::new(|n| {
                    "query Q($v: Int = ".to_string() + &rep("[", n) + &rep("]", n) + ") { a }"
                }),
            ),
            (
                "default objects",
                65,
                Box::new(|n| {
                    "query Q($v: Int = ".to_string()
                        + &rep("{b: ", n)
                        + "1"
                        + &rep("}", n)
                        + ") { a }"
                }),
            ),
        ];
        for (name, max, shape) in shapes {
            assert!(parse(&shape(max)).is_some(), "{name}: {max} levels parse");
            assert_eq!(
                parse(&shape(max + 1)),
                None,
                "{name}: {} levels fail",
                max + 1
            );
        }
    }

    /// graphql-lua tries `listType` twice per level of a variable's type, so
    /// APISIX takes exponential time on `[[[...Int]]]` (0.7s at 20 levels);
    /// here it stays linear.
    #[test]
    fn nested_list_types_parse_in_linear_time() {
        let q =
            |n| "query Q($v: ".to_string() + &"[".repeat(n) + "Int!" + &"]!".repeat(n) + ") { a }";
        let started = std::time::Instant::now();
        assert!(parse(&q(60)).is_some());
        assert_eq!(parse(&q(10_000)), None);
        assert!(started.elapsed() < std::time::Duration::from_secs(1));
    }
}
