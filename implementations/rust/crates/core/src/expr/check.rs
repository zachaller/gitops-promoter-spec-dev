//! Compile-time checks: unknown functions always; with a typed environment (EXPR-21) also unknown
//! variables, unknown fields and the result type.

use super::builtins::NAMES;
use super::parse::{Expr, PREDICATE_FUNCS};
use super::TypeEnv;
use crate::value::Type;

struct C<'a> {
    env: Option<&'a TypeEnv>,
    scopes: Vec<(String, Type)>,
    pointers: Vec<Type>,
}

pub fn check(e: &Expr, typed: Option<&TypeEnv>, expect: Option<&Type>) -> Result<(), String> {
    let mut c = C { env: typed, scopes: vec![], pointers: vec![] };
    let t = c.infer(e)?;
    if typed.is_some() {
        if let Some(want) = expect {
            if !assignable(want, &t) {
                return Err(format!("expected {}, but got {}", want.go_name(), t.go_name()));
            }
        }
    }
    Ok(())
}

fn assignable(want: &Type, got: &Type) -> bool {
    match (want, got) {
        (Type::Any, _) | (_, Type::Any) => true,
        (Type::Int | Type::Float, Type::Int | Type::Float) => {
            std::mem::discriminant(want) == std::mem::discriminant(got)
        }
        (Type::List(a), Type::List(b)) => assignable(a, b),
        (Type::Map(a), Type::Map(b)) => assignable(a, b),
        _ => want == got,
    }
}

fn elem(t: &Type) -> Type {
    match t {
        Type::List(e) => (**e).clone(),
        Type::Map(e) => (**e).clone(),
        _ => Type::Any,
    }
}

impl<'a> C<'a> {
    fn typed(&self) -> bool {
        self.env.is_some()
    }

    fn field(&self, t: &Type, name: &str) -> Result<Type, String> {
        match t {
            Type::Any => Ok(Type::Any),
            Type::Map(e) => Ok((**e).clone()),
            Type::Object(o) => match o.field(name) {
                Some(f) => Ok(f.ty.clone()),
                None if self.typed() => Err(format!("type {} has no field {name}", o.name)),
                None => Ok(Type::Any),
            },
            other if self.typed() => Err(format!("type {} has no field {name}", other.go_name())),
            _ => Ok(Type::Any),
        }
    }

    fn infer(&mut self, e: &Expr) -> Result<Type, String> {
        Ok(match e {
            Expr::Nil => Type::Any,
            Expr::Bool(_) => Type::Bool,
            Expr::Int(_) => Type::Int,
            Expr::Float(_) => Type::Float,
            Expr::Str(_) => Type::Str,
            Expr::Ident(n) => {
                if let Some((_, t)) = self.scopes.iter().rev().find(|(k, _)| k == n) {
                    t.clone()
                } else if let Some(env) = self.env {
                    match env.vars.get(n) {
                        Some(t) => t.clone(),
                        None if env.funcs.contains(n) => Type::Any,
                        None => return Err(format!("unknown name {n}")),
                    }
                } else {
                    Type::Any
                }
            }
            Expr::Pointer => self.pointers.last().cloned().unwrap_or(Type::Any),
            Expr::Unary(op, x) => {
                let t = self.infer(x)?;
                if op == "!" {
                    if self.typed() && !assignable(&Type::Bool, &t) {
                        return Err(format!("invalid operation: ! ({})", t.go_name()));
                    }
                    Type::Bool
                } else {
                    t
                }
            }
            Expr::Binary(op, a, b) => {
                let ta = self.infer(a)?;
                let tb = self.infer(b)?;
                match op.as_str() {
                    "==" | "!=" | "<" | ">" | "<=" | ">=" | "in" | "not in" | "matches" | "contains" | "startsWith"
                    | "endsWith" | "and" | "or" => Type::Bool,
                    ".." => Type::list(Type::Int),
                    "/" | "**" => Type::Float,
                    "+" => match (&ta, &tb) {
                        (Type::Str, Type::Str) => Type::Str,
                        (Type::Int, Type::Int) => Type::Int,
                        (Type::Float, Type::Int | Type::Float) | (Type::Int, Type::Float) => Type::Float,
                        _ => Type::Any,
                    },
                    "-" | "*" | "%" => match (&ta, &tb) {
                        (Type::Int, Type::Int) => Type::Int,
                        (Type::Float, Type::Int | Type::Float) | (Type::Int, Type::Float) => Type::Float,
                        _ => Type::Any,
                    },
                    "??" | "?:" => {
                        if ta == Type::Any {
                            tb
                        } else {
                            ta
                        }
                    }
                    _ => Type::Any,
                }
            }
            Expr::Ternary(c, a, b) => {
                self.infer(c)?;
                let ta = self.infer(a)?;
                let tb = self.infer(b)?;
                if ta == tb {
                    ta
                } else {
                    Type::Any
                }
            }
            Expr::Let(n, v, body) => {
                let t = self.infer(v)?;
                self.scopes.push((n.clone(), t));
                let r = self.infer(body);
                self.scopes.pop();
                r?
            }
            Expr::Member { obj, name, .. } => {
                let t = self.infer(obj)?;
                self.field(&t, name)?
            }
            Expr::Index { obj, idx, .. } => {
                let t = self.infer(obj)?;
                self.infer(idx)?;
                match t {
                    Type::Str => Type::Str,
                    Type::List(e) | Type::Map(e) => *e,
                    _ => Type::Any,
                }
            }
            Expr::Slice { obj, from, to } => {
                if let Some(f) = from {
                    self.infer(f)?;
                }
                if let Some(t) = to {
                    self.infer(t)?;
                }
                self.infer(obj)?
            }
            Expr::Method { obj, name, args, .. } => {
                let t = self.infer(obj)?;
                for a in args {
                    self.infer(a)?;
                }
                match (&t, name.as_str()) {
                    (
                        Type::Time,
                        "Unix" | "UnixMilli" | "UnixMicro" | "UnixNano" | "Year" | "Month" | "Day" | "Hour" | "Minute"
                        | "Second" | "Weekday" | "YearDay",
                    ) => Type::Int,
                    (Type::Time, "Before" | "After" | "Equal" | "IsZero") => Type::Bool,
                    (Type::Time, "Add" | "UTC" | "Local") => Type::Time,
                    (Type::Time, "Sub") => Type::Duration,
                    (Type::Time | Type::Duration, "String" | "Format") => Type::Str,
                    (Type::Duration, "Seconds" | "Minutes" | "Hours") => Type::Float,
                    (Type::Duration, _) => Type::Int,
                    (Type::Any, _) => Type::Any,
                    (other, _) if self.typed() => return Err(format!("type {} has no method {name}", other.go_name())),
                    _ => Type::Any,
                }
            }
            Expr::Call { name, args } => {
                let env_func = self.env.map(|e| e.funcs.contains(name)).unwrap_or(false);
                let is_var_func = !self.typed(); // untyped env may hold native functions
                if !NAMES.contains(&name.as_str()) && !env_func && !is_var_func {
                    return Err(format!("unknown func {name}"));
                }
                if PREDICATE_FUNCS.contains(&name.as_str()) && !args.is_empty() {
                    let coll = self.infer(&args[0])?;
                    let et = elem(&coll);
                    let mut ct = Type::Any;
                    if let Some(Expr::Closure(body)) = args.get(1) {
                        self.pointers.push(et.clone());
                        let r = self.infer(body);
                        self.pointers.pop();
                        ct = r?;
                    }
                    for a in args.iter().skip(2) {
                        self.infer(a)?;
                    }
                    return Ok(match name.as_str() {
                        "all" | "any" | "none" | "one" => Type::Bool,
                        "count" | "findIndex" | "findLastIndex" => Type::Int,
                        "find" | "findLast" => et,
                        "filter" | "sortBy" => Type::list(et),
                        "map" => Type::list(ct),
                        _ => Type::Any,
                    });
                }
                let mut ts = Vec::new();
                for a in args {
                    ts.push(self.infer(a)?);
                }
                match name.as_str() {
                    "len" | "int" | "indexOf" | "lastIndexOf" => Type::Int,
                    "float" | "mean" | "median" | "ceil" | "floor" | "round" => Type::Float,
                    "string" | "trim" | "trimPrefix" | "trimSuffix" | "upper" | "lower" | "join" | "replace"
                    | "repeat" | "toJSON" | "toBase64" | "fromBase64" | "type" => Type::Str,
                    "hasPrefix" | "hasSuffix" => Type::Bool,
                    "split" | "splitAfter" | "keys" => Type::list(Type::Str),
                    "first" | "last" => ts.first().map(elem).unwrap_or(Type::Any),
                    "now" | "date" => Type::Time,
                    "duration" => Type::Duration,
                    "flatten" | "uniq" | "concat" | "reverse" | "sort" | "values" | "toPairs" => Type::list(Type::Any),
                    "abs" => ts.first().cloned().unwrap_or(Type::Any),
                    _ => Type::Any,
                }
            }
            Expr::List(items) => {
                for i in items {
                    self.infer(i)?;
                }
                Type::list(Type::Any)
            }
            Expr::Map(entries) => {
                for (_, v) in entries {
                    self.infer(v)?;
                }
                Type::map(Type::Any)
            }
            Expr::Closure(b) => self.infer(b)?,
        })
    }
}
