// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! ai-rate-limiting's `cost_expr`: a Lua expression over the provider's
//! usage fields, evaluated as APISIX does in a sandbox with `math`, `abs`,
//! `ceil`, `floor`, `max` and `min` (names it does not know are 0).
//!
//! The expression is parsed once, here, into a tree: numbers, names
//! (`input_tokens`, `usage__cached`), calls, arithmetic (`+ - * / % ^`),
//! comparisons and `and`/`or`/`not`. No other Lua runs.

use serde_json::Value;
use std::collections::HashMap;

#[derive(Debug, Clone, PartialEq)]
enum Expr {
    Num(f64),
    Bool(bool),
    Nil,
    Name(String),
    /// `math.<name>`
    Field(String),
    Call(Box<Expr>, Vec<Expr>),
    Neg(Box<Expr>),
    Not(Box<Expr>),
    Bin(Op, Box<Expr>, Box<Expr>),
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Op {
    Add,
    Sub,
    Mul,
    Div,
    Mod,
    Pow,
    Lt,
    Le,
    Gt,
    Ge,
    Eq,
    Ne,
    And,
    Or,
}

#[derive(Debug, Clone, PartialEq)]
enum Tok {
    Num(f64),
    Name(String),
    Sym(&'static str),
}

const SYMS: &[&str] = &[
    "==", "~=", "<=", ">=", "<", ">", "+", "-", "*", "/", "%", "^", "(", ")", ",", ".",
];

fn lex(src: &str) -> Result<Vec<Tok>, String> {
    let mut toks = Vec::new();
    let b = src.as_bytes();
    let mut i = 0;
    while i < b.len() {
        let c = b[i];
        if c.is_ascii_whitespace() {
            i += 1;
        } else if c.is_ascii_digit() || (c == b'.' && b.get(i + 1).is_some_and(u8::is_ascii_digit))
        {
            let start = i;
            while i < b.len() && (b[i].is_ascii_alphanumeric() || b[i] == b'.') {
                if (b[i] == b'e' || b[i] == b'E') && matches!(b.get(i + 1), Some(b'+' | b'-')) {
                    i += 1;
                }
                i += 1;
            }
            let text = &src[start..i];
            let n = if let Some(hex) = text.strip_prefix("0x").or_else(|| text.strip_prefix("0X")) {
                i64::from_str_radix(hex, 16).map(|n| n as f64).ok()
            } else {
                text.parse::<f64>().ok()
            };
            toks.push(Tok::Num(
                n.ok_or_else(|| format!("malformed number near '{text}'"))?,
            ));
        } else if c.is_ascii_alphabetic() || c == b'_' {
            let start = i;
            while i < b.len() && (b[i].is_ascii_alphanumeric() || b[i] == b'_') {
                i += 1;
            }
            toks.push(Tok::Name(src[start..i].to_string()));
        } else if let Some(s) = SYMS.iter().find(|s| src[i..].starts_with(**s)) {
            toks.push(Tok::Sym(s));
            i += s.len();
        } else {
            return Err(format!("unexpected symbol near '{}'", c as char));
        }
    }
    Ok(toks)
}

struct Parser {
    toks: Vec<Tok>,
    at: usize,
}

const KEYWORDS: &[&str] = &[
    "and", "or", "not", "nil", "true", "false", "function", "end", "if", "then", "else", "local",
    "return", "while", "do", "for", "in", "repeat", "until", "break", "elseif", "goto",
];

impl Parser {
    fn peek(&self) -> Option<&Tok> {
        self.toks.get(self.at)
    }

    fn is_sym(&self, s: &str) -> bool {
        matches!(self.peek(), Some(Tok::Sym(t)) if *t == s)
    }

    fn is_word(&self, w: &str) -> bool {
        matches!(self.peek(), Some(Tok::Name(n)) if n == w)
    }

    fn expect(&mut self, s: &str) -> Result<(), String> {
        if self.is_sym(s) {
            self.at += 1;
            Ok(())
        } else {
            Err(format!("'{s}' expected"))
        }
    }

    /// Binary operators by Lua precedence (lowest first).
    fn binary(&mut self, level: usize) -> Result<Expr, String> {
        const LEVELS: &[&[(&str, Op)]] = &[
            &[("or", Op::Or)],
            &[("and", Op::And)],
            &[
                ("<", Op::Lt),
                (">", Op::Gt),
                ("<=", Op::Le),
                (">=", Op::Ge),
                ("~=", Op::Ne),
                ("==", Op::Eq),
            ],
            &[("+", Op::Add), ("-", Op::Sub)],
            &[("*", Op::Mul), ("/", Op::Div), ("%", Op::Mod)],
        ];
        if level == LEVELS.len() {
            return self.unary();
        }
        let mut left = self.binary(level + 1)?;
        loop {
            let op = LEVELS[level]
                .iter()
                .find(|(s, _)| self.is_sym(s) || self.is_word(s));
            let Some((_, op)) = op else {
                return Ok(left);
            };
            self.at += 1;
            let right = self.binary(level + 1)?;
            left = Expr::Bin(*op, Box::new(left), Box::new(right));
        }
    }

    fn unary(&mut self) -> Result<Expr, String> {
        if self.is_sym("-") {
            self.at += 1;
            return Ok(Expr::Neg(Box::new(self.unary()?)));
        }
        if self.is_word("not") {
            self.at += 1;
            return Ok(Expr::Not(Box::new(self.unary()?)));
        }
        self.power()
    }

    /// `^` binds tighter than unary minus on its left, and is right
    /// associative.
    fn power(&mut self) -> Result<Expr, String> {
        let base = self.primary()?;
        if self.is_sym("^") {
            self.at += 1;
            let exp = self.unary()?;
            return Ok(Expr::Bin(Op::Pow, Box::new(base), Box::new(exp)));
        }
        Ok(base)
    }

    fn primary(&mut self) -> Result<Expr, String> {
        let mut e = match self.toks.get(self.at).cloned() {
            Some(Tok::Num(n)) => {
                self.at += 1;
                Expr::Num(n)
            }
            Some(Tok::Sym("(")) => {
                self.at += 1;
                let e = self.binary(0)?;
                self.expect(")")?;
                e
            }
            Some(Tok::Name(n)) => {
                self.at += 1;
                match n.as_str() {
                    "nil" => Expr::Nil,
                    "true" => Expr::Bool(true),
                    "false" => Expr::Bool(false),
                    k if KEYWORDS.contains(&k) => {
                        return Err(format!("unexpected symbol near '{k}'"))
                    }
                    _ => Expr::Name(n),
                }
            }
            Some(Tok::Sym(s)) => return Err(format!("unexpected symbol near '{s}'")),
            None => return Err("unexpected symbol near <eof>".into()),
        };
        loop {
            if self.is_sym(".") {
                self.at += 1;
                let Some(Tok::Name(field)) = self.toks.get(self.at).cloned() else {
                    return Err("<name> expected".into());
                };
                self.at += 1;
                e = match e {
                    Expr::Name(m) if m == "math" => Expr::Field(field),
                    // any other table access reads a number: an error when run
                    _ => Expr::Call(Box::new(Expr::Nil), vec![]),
                };
            } else if self.is_sym("(") {
                self.at += 1;
                let mut args = Vec::new();
                if !self.is_sym(")") {
                    args.push(self.binary(0)?);
                    while self.is_sym(",") {
                        self.at += 1;
                        args.push(self.binary(0)?);
                    }
                }
                self.expect(")")?;
                e = Expr::Call(Box::new(e), args);
            } else {
                return Ok(e);
            }
        }
    }
}

/// A compiled cost expression.
#[derive(Debug, Clone)]
pub struct CostExpr(Expr);

#[derive(Debug, Clone, PartialEq)]
enum Val {
    Num(f64),
    Bool(bool),
    Nil,
}

impl Val {
    fn truthy(&self) -> bool {
        !matches!(self, Val::Nil | Val::Bool(false))
    }
}

fn math(name: &str, args: &[f64]) -> Result<f64, String> {
    let a = |i: usize| {
        args.get(i).copied().ok_or_else(|| {
            format!(
                "bad argument #{} to '{name}' (number expected, got no value)",
                i + 1
            )
        })
    };
    Ok(match name {
        "abs" => a(0)?.abs(),
        "ceil" => a(0)?.ceil(),
        "floor" => a(0)?.floor(),
        "sqrt" => a(0)?.sqrt(),
        "exp" => a(0)?.exp(),
        "log" => match args.get(1) {
            Some(base) => a(0)?.ln() / base.ln(),
            None => a(0)?.ln(),
        },
        "fmod" => a(0)? % a(1)?,
        "pow" => a(0)?.powf(a(1)?),
        "max" | "min" => {
            let mut v = a(0)?;
            for x in &args[1..] {
                v = if name == "max" { v.max(*x) } else { v.min(*x) };
            }
            v
        }
        other => return Err(format!("attempt to call a nil value (field '{other}')")),
    })
}

impl CostExpr {
    /// Compiles `return <expr>`; the error is Lua's `load` message.
    pub fn parse(src: &str) -> Result<CostExpr, String> {
        let mut p = Parser {
            toks: lex(src)?,
            at: 0,
        };
        let e = p.binary(0)?;
        if p.at != p.toks.len() {
            return Err("'<eof>' expected".into());
        }
        Ok(CostExpr(e))
    }

    /// The tokens charged for a provider's raw usage object, or why none.
    pub fn eval(&self, raw: &Value) -> Result<u64, String> {
        let env = flatten(raw);
        let result =
            eval(&self.0, &env).map_err(|e| format!("failed to evaluate cost_expr: {e}"))?;
        let Val::Num(n) = result else {
            let t = if matches!(result, Val::Bool(_)) {
                "boolean"
            } else {
                "nil"
            };
            return Err(format!("cost_expr must return a number, got: {t}"));
        };
        if !n.is_finite() {
            return Err("cost_expr returned non-finite value".into());
        }
        Ok((n.max(0.0) + 0.5).floor() as u64)
    }
}

/// Numeric fields of the usage, nested ones as `parent__child`; shallower
/// keys win.
fn flatten(raw: &Value) -> HashMap<String, f64> {
    let mut env = HashMap::new();
    let mut level: Vec<(&Value, Option<String>)> = vec![(raw, None)];
    while !level.is_empty() {
        let mut next = Vec::new();
        for (v, prefix) in level {
            let Some(o) = v.as_object() else { continue };
            for (k, v) in o {
                let path = match &prefix {
                    Some(p) => format!("{p}__{k}"),
                    None => k.clone(),
                };
                match v {
                    Value::Number(n) => {
                        let safe =
                            ["math", "abs", "ceil", "floor", "max", "min"].contains(&path.as_str());
                        if !safe {
                            env.entry(path).or_insert(n.as_f64().unwrap_or_default());
                        }
                    }
                    Value::Object(_) => next.push((v, Some(path))),
                    _ => {}
                }
            }
        }
        level = next;
    }
    env
}

fn num(v: Val, what: &str) -> Result<f64, String> {
    match v {
        Val::Num(n) => Ok(n),
        Val::Bool(_) => Err(format!(
            "attempt to perform arithmetic on a boolean value{what}"
        )),
        Val::Nil => Err(format!(
            "attempt to perform arithmetic on a nil value{what}"
        )),
    }
}

fn eval(e: &Expr, env: &HashMap<String, f64>) -> Result<Val, String> {
    Ok(match e {
        Expr::Num(n) => Val::Num(*n),
        Expr::Bool(b) => Val::Bool(*b),
        Expr::Nil => Val::Nil,
        Expr::Name(n) => match n.as_str() {
            // functions are only callable
            "math" | "abs" | "ceil" | "floor" | "max" | "min" => {
                return Err(format!("attempt to use function '{n}' as a value"))
            }
            _ => Val::Num(env.get(n).copied().unwrap_or(0.0)),
        },
        Expr::Field(f) => return Err(format!("attempt to use math.{f} as a value")),
        Expr::Call(f, args) => {
            let name = match f.as_ref() {
                Expr::Name(n) if ["abs", "ceil", "floor", "max", "min"].contains(&n.as_str()) => n,
                Expr::Field(n) => n,
                _ => return Err("attempt to call a number value".into()),
            };
            let args = args
                .iter()
                .map(|a| eval(a, env).and_then(|v| num(v, "")))
                .collect::<Result<Vec<_>, _>>()?;
            Val::Num(math(name, &args)?)
        }
        Expr::Neg(x) => Val::Num(-num(eval(x, env)?, "")?),
        Expr::Not(x) => Val::Bool(!eval(x, env)?.truthy()),
        Expr::Bin(Op::And, l, r) => {
            let l = eval(l, env)?;
            if l.truthy() {
                eval(r, env)?
            } else {
                l
            }
        }
        Expr::Bin(Op::Or, l, r) => {
            let l = eval(l, env)?;
            if l.truthy() {
                l
            } else {
                eval(r, env)?
            }
        }
        Expr::Bin(op, l, r) => {
            let (l, r) = (eval(l, env)?, eval(r, env)?);
            if matches!(op, Op::Eq | Op::Ne) {
                let eq = l == r;
                return Ok(Val::Bool(if *op == Op::Eq { eq } else { !eq }));
            }
            let (a, b) = (num(l, "")?, num(r, "")?);
            match op {
                Op::Add => Val::Num(a + b),
                Op::Sub => Val::Num(a - b),
                Op::Mul => Val::Num(a * b),
                Op::Div => Val::Num(a / b),
                // Lua's modulo: a - floor(a/b)*b
                Op::Mod => Val::Num(a - (a / b).floor() * b),
                Op::Pow => Val::Num(a.powf(b)),
                Op::Lt => Val::Bool(a < b),
                Op::Le => Val::Bool(a <= b),
                Op::Gt => Val::Bool(a > b),
                Op::Ge => Val::Bool(a >= b),
                Op::Eq | Op::Ne | Op::And | Op::Or => unreachable!("handled above"),
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn cost(expr: &str, raw: Value) -> Result<u64, String> {
        CostExpr::parse(expr).unwrap().eval(&raw)
    }

    #[test]
    fn weighs_usage_fields() {
        let raw = json!({"input_tokens": 10, "output_tokens": 4, "cache_read_input_tokens": 6,
            "prompt_tokens_details": {"cached_tokens": 3}});
        assert_eq!(
            cost("input_tokens + output_tokens * 3", raw.clone()),
            Ok(22)
        );
        assert_eq!(
            cost("input_tokens - cache_read_input_tokens * 0.9", raw.clone()),
            Ok(5)
        );
        assert_eq!(
            cost(
                "prompt_tokens_details__cached_tokens + missing",
                raw.clone()
            ),
            Ok(3)
        );
        assert_eq!(
            cost(
                "max(input_tokens, 50) + math.floor(1.7) + ceil(0.2)",
                raw.clone()
            ),
            Ok(52)
        );
        assert_eq!(cost("-2^2 + 10 % 3", raw.clone()), Ok(0));
        assert_eq!(
            cost("(input_tokens > 5 and 100 or 1)", raw.clone()),
            Ok(100)
        );
        assert_eq!(cost("input_tokens / 4", raw), Ok(3));
    }

    #[test]
    fn rejects_bad_syntax_and_bad_results() {
        assert!(CostExpr::parse("input_tokens +").is_err());
        assert!(CostExpr::parse("1 1").is_err());
        assert!(CostExpr::parse("os.exit()").is_ok());
        assert!(CostExpr::parse("function() end").is_err());
        assert!(cost("os.exit()", json!({})).is_err());
        assert!(cost("1/0", json!({})).is_err());
        assert!(cost("1 > 0", json!({})).is_err());
        assert_eq!(cost("-5", json!({})), Ok(0));
    }
}
