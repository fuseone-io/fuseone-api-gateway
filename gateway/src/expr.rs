// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `vars` expressions, as lua-resty-expr v1 (used by route `vars`,
//! fault-injection and others): a list of `[var, op, value]` conditions
//! (all must hold), or `["AND" | "OR" | "!AND" | "!OR", expr, expr, ...]`.
//! A condition can be negated as `[var, "!", op, value]`; `[var, value]`
//! means `==`. Operators: `==`, `~=`, `>`, `>=`, `<`, `<=`, `~~` (regex),
//! `~*` (case-insensitive regex), `in`, `has`, `ipmatch` (an address or
//! network, or a list of them).
//!
//! Most variables are strings. A list variable (`graphql_root_fields`)
//! takes `has` (the list holds the value) and `in` (every element is in
//! the operand, and there is one); to the other operators it is missing.

use crate::ipmatch::IpMatcher;
use regex::Regex;
use serde_json::Value;

#[derive(Debug, Clone)]
enum Op {
    Eq(Value),
    Ne(Value),
    Gt(Value),
    Ge(Value),
    Lt(Value),
    Le(Value),
    Regex(Regex),
    In(Vec<Value>),
    /// The variable is an address in one of the networks.
    IpMatch(IpMatcher),
    /// The variable is a list containing the value: never for a string
    /// variable (as in APISIX).
    Has(Value),
}

#[derive(Debug, Clone)]
struct Cond {
    var: String,
    op: Op,
    negate: bool,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Logic {
    And,
    Or,
    NotAnd,
    NotOr,
}

#[derive(Debug, Clone)]
enum Node {
    Cond(Cond),
    Group(Logic, Vec<Node>),
}

/// A compiled expression. The empty expression (`[]`) always holds.
#[derive(Debug, Clone)]
pub struct Expr {
    root: Option<Node>,
}

impl Expr {
    pub fn compile(rule: &Value) -> Result<Expr, String> {
        let list = rule.as_array().ok_or("vars must be an array")?;
        if list.is_empty() {
            return Ok(Expr { root: None });
        }
        if !list[0].is_array() && logic(&list[0]).is_none() {
            return Err(format!("vars must be a list of conditions: {rule}"));
        }
        Ok(Expr {
            root: Some(node(list)?),
        })
    }

    /// With string variables only.
    pub fn eval(&self, var: &dyn Fn(&str) -> Option<String>) -> bool {
        self.eval_lists(var, &|_| None)
    }

    /// With string variables (`var`) and list ones (`list`).
    pub fn eval_lists<'a>(
        &self,
        var: &dyn Fn(&str) -> Option<String>,
        list: &dyn Fn(&str) -> Option<&'a [String]>,
    ) -> bool {
        self.root
            .as_ref()
            .is_none_or(|n| eval(n, &Vars { var, list }))
    }
}

/// The variables an expression is evaluated with.
struct Vars<'v, 'a> {
    var: &'v dyn Fn(&str) -> Option<String>,
    list: &'v dyn Fn(&str) -> Option<&'a [String]>,
}

fn logic(v: &Value) -> Option<Logic> {
    match v.as_str()?.to_ascii_uppercase().as_str() {
        "AND" => Some(Logic::And),
        "OR" => Some(Logic::Or),
        "!AND" => Some(Logic::NotAnd),
        "!OR" => Some(Logic::NotOr),
        _ => None,
    }
}

fn node(list: &[Value]) -> Result<Node, String> {
    if list.is_empty() {
        return Err("rule too short".into());
    }
    if list[0].is_array() {
        let nodes = list.iter().map(sub).collect::<Result<_, _>>()?;
        return Ok(Node::Group(Logic::And, nodes));
    }
    if let Some(l) = logic(&list[0]) {
        if list.len() <= 2 {
            return Err("rule too short".into());
        }
        let nodes = list[1..].iter().map(sub).collect::<Result<_, _>>()?;
        return Ok(Node::Group(l, nodes));
    }
    cond(list).map(Node::Cond)
}

fn sub(v: &Value) -> Result<Node, String> {
    node(
        v.as_array()
            .ok_or_else(|| format!("invalid expression: {v}"))?,
    )
}

fn cond(c: &[Value]) -> Result<Cond, String> {
    let invalid = || format!("invalid expression: {}", Value::Array(c.to_vec()));
    let var = c[0].as_str().ok_or_else(invalid)?.to_string();
    let (negate, op, value) = match c.len() {
        4 if c[1] == "!" => (true, &c[2], c[3].clone()),
        4 => return Err("bad 'not' expression".into()),
        3 => (false, &c[1], c[2].clone()),
        // [var, value] means ==
        2 => {
            return Ok(Cond {
                var,
                op: Op::Eq(c[1].clone()),
                negate: false,
            })
        }
        _ => return Err(invalid()),
    };
    let op = op.as_str().ok_or_else(invalid)?.to_ascii_lowercase();
    let pattern = |ci: bool| -> Result<Op, String> {
        let p = match &value {
            Value::String(s) => s.clone(),
            Value::Number(n) => n.to_string(),
            _ => return Err(invalid()),
        };
        let p = if ci { format!("(?i){p}") } else { p };
        Regex::new(&p)
            .map(Op::Regex)
            .map_err(|e| format!("invalid regex in vars: {e}"))
    };
    let op = match op.as_str() {
        "==" => Op::Eq(value),
        "~=" => Op::Ne(value),
        ">" => Op::Gt(value),
        ">=" => Op::Ge(value),
        "<" => Op::Lt(value),
        "<=" => Op::Le(value),
        "~~" => pattern(false)?,
        "~*" => pattern(true)?,
        "in" => Op::In(value.as_array().cloned().unwrap_or_default()),
        "has" => Op::Has(value),
        "ipmatch" => {
            // one address or network, or a list of them; none is an error
            let entries: Vec<&str> = match &value {
                Value::String(s) if !s.is_empty() => vec![s.as_str()],
                Value::Array(l) if !l.is_empty() => l
                    .iter()
                    .map(|v| v.as_str().ok_or_else(|| "invalid ip address".to_string()))
                    .collect::<Result<_, _>>()?,
                _ => return Err("invalid ip address".into()),
            };
            Op::IpMatch(IpMatcher::new(&entries)?)
        }
        other => return Err(format!("invalid operator '{other}'")),
    };
    Ok(Cond { var, op, negate })
}

/// Lua's tonumber for strings (surrounding spaces allowed).
fn number(s: &str) -> Option<f64> {
    s.trim().parse().ok()
}

fn value_number(v: &Value) -> Option<f64> {
    match v {
        Value::Number(n) => n.as_f64(),
        Value::String(s) => number(s),
        _ => None,
    }
}

/// Lua equality between a variable (string or nil) and a JSON operand.
fn equals(l: Option<&str>, r: &Value) -> bool {
    match (l, r) {
        (None, Value::Null) => true,
        (Some(l), Value::String(r)) => l == r,
        (Some(l), Value::Number(r)) => number(l).is_some_and(|l| Some(l) == r.as_f64()),
        _ => false,
    }
}

fn holds(c: &Cond, vars: &Vars) -> bool {
    if let Op::Has(_) | Op::In(_) = &c.op {
        if let Some(items) = (vars.list)(&c.var) {
            let result = match &c.op {
                Op::Has(r) => items.iter().any(|i| r.as_str() == Some(i)),
                Op::In(r) => {
                    !items.is_empty()
                        && items
                            .iter()
                            .all(|i| r.iter().any(|v| v.as_str() == Some(i)))
                }
                _ => unreachable!(),
            };
            return result != c.negate;
        }
    }
    let l = (vars.var)(&c.var);
    let l = l.as_deref();
    let ord = |r: &Value, f: fn(f64, f64) -> bool| match (l.and_then(number), value_number(r)) {
        (Some(l), Some(r)) => f(l, r),
        _ => false,
    };
    let result = match &c.op {
        Op::Eq(r) => equals(l, r),
        Op::Ne(r) => !equals(l, r),
        Op::Gt(r) => ord(r, |a, b| a > b),
        Op::Ge(r) => ord(r, |a, b| a >= b),
        Op::Lt(r) => ord(r, |a, b| a < b),
        Op::Le(r) => ord(r, |a, b| a <= b),
        Op::Regex(re) => l.is_some_and(|l| re.is_match(l)),
        Op::In(list) => l.is_some_and(|l| list.iter().any(|v| v.as_str() == Some(l))),
        Op::IpMatch(m) => l.is_some_and(|l| m.matches(l)),
        Op::Has(_) => false,
    };
    result != c.negate
}

fn eval(n: &Node, var: &Vars) -> bool {
    match n {
        Node::Cond(c) => holds(c, var),
        Node::Group(logic, nodes) => {
            let any = || nodes.iter().any(|n| eval(n, var));
            let all = || nodes.iter().all(|n| eval(n, var));
            match logic {
                Logic::And => all(),
                Logic::Or => any(),
                Logic::NotAnd => !all(),
                Logic::NotOr => !any(),
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn eval(rule: Value, vars: &[(&str, &str)]) -> bool {
        let e = Expr::compile(&rule).unwrap();
        e.eval(&|name| {
            vars.iter()
                .find(|(k, _)| *k == name)
                .map(|(_, v)| v.to_string())
        })
    }

    #[test]
    fn conditions_are_anded() {
        let rule = json!([["arg_name", "==", "jack"], ["http_x_v", "~=", "2"]]);
        assert!(eval(
            rule.clone(),
            &[("arg_name", "jack"), ("http_x_v", "1")]
        ));
        assert!(!eval(
            rule.clone(),
            &[("arg_name", "jack"), ("http_x_v", "2")]
        ));
        assert!(!eval(rule, &[("http_x_v", "1")]));
    }

    #[test]
    fn empty_expression_holds() {
        assert!(eval(json!([]), &[]));
    }

    #[test]
    fn equality_and_numbers() {
        // a numeric operand compares numerically
        assert!(eval(json!([["arg_n", "==", 10]]), &[("arg_n", "10.0")]));
        assert!(!eval(json!([["arg_n", "==", 10]]), &[("arg_n", "x")]));
        assert!(eval(json!([["arg_n", "~=", 10]]), &[("arg_n", "x")]));
        assert!(!eval(json!([["arg_n", "==", "10"]]), &[("arg_n", "10.0")]));
        // missing variables
        assert!(!eval(json!([["arg_n", "==", "x"]]), &[]));
        assert!(eval(json!([["arg_n", "~=", "x"]]), &[]));
        assert!(eval(json!([["arg_n", "==", null]]), &[]));
        assert!(!eval(json!([["arg_n", "==", null]]), &[("arg_n", "")]));
        // short form: [var, value]
        assert!(eval(json!([["arg_n", "v"]]), &[("arg_n", "v")]));
    }

    #[test]
    fn ordering_is_numeric() {
        assert!(eval(json!([["arg_a", ">", 9]]), &[("arg_a", "10")]));
        assert!(eval(json!([["arg_a", ">", "9"]]), &[("arg_a", "10")]));
        assert!(eval(json!([["arg_a", ">=", 10]]), &[("arg_a", "10")]));
        assert!(eval(json!([["arg_a", "<", 10]]), &[("arg_a", " 9 ")]));
        assert!(eval(json!([["arg_a", "<=", 1e3]]), &[("arg_a", "1e3")]));
        assert!(!eval(json!([["arg_a", ">", 1]]), &[("arg_a", "abc")]));
        assert!(!eval(json!([["arg_a", "<", 1]]), &[]));
    }

    #[test]
    fn regex_in_and_has() {
        assert!(eval(
            json!([["uri", "~~", "^/api/v[0-9]+"]]),
            &[("uri", "/api/v2/x")]
        ));
        assert!(!eval(json!([["uri", "~~", "^/API"]]), &[("uri", "/api")]));
        assert!(eval(json!([["uri", "~*", "^/API"]]), &[("uri", "/api")]));
        assert!(!eval(json!([["uri", "~~", "x"]]), &[]));
        assert!(eval(
            json!([["arg_c", "in", ["a", "b"]]]),
            &[("arg_c", "b")]
        ));
        assert!(!eval(json!([["arg_c", "in", ["a", 1]]]), &[("arg_c", "1")]));
        assert!(!eval(json!([["arg_c", "has", "a"]]), &[("arg_c", "a")]));
        // as APISIX: `in` without an array never holds, a numeric pattern is text
        assert!(!eval(json!([["arg_c", "in", "x"]]), &[("arg_c", "x")]));
        assert!(eval(json!([["arg_c", "~~", 12]]), &[("arg_c", "a12")]));
    }

    #[test]
    fn list_variables_take_has_and_in() {
        let fields = vec!["users".to_string(), "me".to_string()];
        let none: Vec<String> = Vec::new();
        let run = |rule: Value, items: &[String]| {
            Expr::compile(&rule).unwrap().eval_lists(
                &|name| (name == "arg_a").then(|| "users".to_string()),
                &|name| (name == "graphql_root_fields").then_some(items),
            )
        };
        let has = |v: &str| json!([["graphql_root_fields", "has", v]]);
        assert!(run(has("me"), &fields));
        assert!(!run(has("other"), &fields));
        assert!(!run(json!([["graphql_root_fields", "has", 1]]), &fields));
        assert!(run(
            json!([["graphql_root_fields", "!", "has", "other"]]),
            &fields
        ));
        // `in`: every root field is allowed
        let within = |l: Value| json!([["graphql_root_fields", "in", l]]);
        assert!(run(within(json!(["me", "users", "posts"])), &fields));
        assert!(!run(within(json!(["users"])), &fields));
        assert!(!run(within(json!(["users", "me"])), &none));
        assert!(run(
            json!([["graphql_root_fields", "!", "in", ["users"]]]),
            &fields
        ));
        // a string variable keeps its meaning; to other operators the list is missing
        assert!(run(json!([["arg_a", "in", ["users"]]]), &fields));
        assert!(!run(json!([["arg_a", "has", "users"]]), &fields));
        assert!(!run(
            json!([["graphql_root_fields", "==", "users"]]),
            &fields
        ));
        assert!(run(
            json!([["graphql_root_fields", "~=", "users"]]),
            &fields
        ));
        // without list variables (`eval`), nothing is a list
        let e = Expr::compile(&has("me")).unwrap();
        assert!(!e.eval(&|_| None));
    }

    #[test]
    fn negation_and_operator_case() {
        assert!(eval(json!([["arg_a", "!", "==", "x"]]), &[("arg_a", "y")]));
        assert!(!eval(
            json!([["arg_a", "!", "~~", "^y"]]),
            &[("arg_a", "y")]
        ));
        assert!(eval(json!([["arg_a", "IN", ["y"]]]), &[("arg_a", "y")]));
    }

    #[test]
    fn logical_groups() {
        let or = json!(["OR", ["arg_a", "==", "1"], ["arg_b", "==", "1"]]);
        assert!(eval(or.clone(), &[("arg_b", "1")]));
        assert!(!eval(or, &[]));
        let nested = json!([
            "AND",
            ["arg_a", "==", "1"],
            ["!OR", ["arg_b", "==", "1"], ["arg_c", "==", "1"]]
        ]);
        assert!(eval(nested.clone(), &[("arg_a", "1")]));
        assert!(!eval(nested, &[("arg_a", "1"), ("arg_c", "1")]));
        let not_and = json!(["!AND", ["arg_a", "==", "1"], ["arg_b", "==", "1"]]);
        assert!(eval(not_and.clone(), &[("arg_a", "1")]));
        assert!(!eval(not_and, &[("arg_a", "1"), ("arg_b", "1")]));
        // a list of groups is anded
        let list = json!([
            ["OR", ["arg_a", "==", "1"], ["arg_a", "==", "2"]],
            ["arg_b", "==", "x"]
        ]);
        assert!(eval(list, &[("arg_a", "2"), ("arg_b", "x")]));
    }

    #[test]
    fn invalid_expressions_are_rejected() {
        for bad in [
            json!(["arg_a", "==", "1"]),        // a bare condition, not a list
            json!([["arg_a", "=~", "1"]]),      // unknown operator
            json!([["arg_a", "~~", "("]]),      // bad regex
            json!([["arg_a", "?", "==", "x"]]), // bad 'not'
            json!([["arg_a"]]),
            json!(["OR", ["arg_a", "==", "1"]]), // group too short
            json!("arg_a"),
        ] {
            assert!(Expr::compile(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn ipmatch_takes_an_address_a_network_or_a_list() {
        let ip = |rule: Value, addr: &str| eval(rule, &[("remote_addr", addr)]);
        assert!(ip(
            json!([["remote_addr", "ipmatch", "10.0.0.0/8"]]),
            "10.1.2.3"
        ));
        assert!(!ip(
            json!([["remote_addr", "ipmatch", "10.0.0.0/8"]]),
            "11.1.2.3"
        ));
        assert!(ip(
            json!([["remote_addr", "ipmatch", "127.0.0.1"]]),
            "127.0.0.1"
        ));
        let list = json!([[
            "remote_addr",
            "ipmatch",
            ["192.168.0.0/16", "::1", "2001:db8::/32"]
        ]]);
        assert!(ip(list.clone(), "192.168.7.9"));
        assert!(ip(list.clone(), "::1"));
        assert!(ip(list.clone(), "2001:db8::5"));
        assert!(!ip(list.clone(), "10.0.0.1"));
        // not an address, or missing: no match
        assert!(!ip(list.clone(), "localhost"));
        assert!(!eval(list, &[]));
        // negated, and the operator in any case (as the others)
        assert!(ip(
            json!([["remote_addr", "!", "ipmatch", "10.0.0.0/8"]]),
            "11.0.0.1"
        ));
        assert!(ip(
            json!([["remote_addr", "IPMATCH", "10.0.0.0/8"]]),
            "10.0.0.1"
        ));
        // a bad address or value is refused when the route is loaded
        for bad in [
            json!("10.0.0.0/33"),
            json!("nope"),
            json!(["10.0.0.1", "x"]),
            json!(7),
            json!([]),
        ] {
            let rule = json!([["remote_addr", "ipmatch", bad]]);
            assert!(Expr::compile(&rule).is_err(), "{rule}");
        }
    }
}
