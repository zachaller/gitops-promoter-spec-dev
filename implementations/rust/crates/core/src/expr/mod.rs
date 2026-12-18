//! The expression language: a subset of expr-lang `expr` v1.17 (commit-status.md Part 4, EXPR-1 .. EXPR-23).
//!
//! ```ignore
//! use promoter_core::expr::{compile, Env, TypeEnv};
//! let prog = compile("Commit.Subject startsWith 'feat:'", Some(&type_env), Some(&Type::Bool))?; // compile error
//! let v = prog.run(&env)?;                                                                       // run-time error
//! ```
//! Error values carry only the cause; callers add the prefixes their specs require
//! (e.g. `failed to compile expression: <cause>`).

mod builtins;
mod check;
pub mod parse;

use crate::errors::Error;
use crate::value::{values_equal, Type, Value};
use parse::Expr;
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::sync::{Arc, Mutex, OnceLock};

/// A native function made available as a variable of the environment (e.g. WRCS `urlValuesEncode`).
pub type NativeFn = Arc<dyn Fn(&[Value]) -> Result<Value, String> + Send + Sync>;

/// Run-time environment (EXPR-20).
#[derive(Clone, Default)]
pub struct Env {
    pub vars: BTreeMap<String, Value>,
    pub funcs: BTreeMap<String, NativeFn>,
}

impl Env {
    pub fn new() -> Env {
        Env::default()
    }
    pub fn with(mut self, name: &str, v: Value) -> Env {
        self.vars.insert(name.to_string(), v);
        self
    }
    pub fn set(&mut self, name: &str, v: Value) {
        self.vars.insert(name.to_string(), v);
    }
    pub fn func(mut self, name: &str, f: NativeFn) -> Env {
        self.funcs.insert(name.to_string(), f);
        self
    }
}

/// Declared types of a typed environment (EXPR-21).
#[derive(Clone, Debug, Default)]
pub struct TypeEnv {
    pub vars: BTreeMap<String, Type>,
    /// Names of native functions available (their results are untyped).
    pub funcs: BTreeSet<String>,
}

impl TypeEnv {
    pub fn new() -> TypeEnv {
        TypeEnv::default()
    }
    pub fn with(mut self, name: &str, t: Type) -> TypeEnv {
        self.vars.insert(name.to_string(), t);
        self
    }
}

/// A compiled expression.
#[derive(Debug)]
pub struct Program {
    pub source: String,
    ast: Expr,
}

/// Compiles an expression. With `typed`, unknown variables/fields are compile errors and the result must
/// be assignable to `expect` (EXPR-21). The error value is the cause only.
pub fn compile(src: &str, typed: Option<&TypeEnv>, expect: Option<&Type>) -> Result<Arc<Program>, Error> {
    let ast = parse::parse(src).map_err(Error::new)?;
    check::check(&ast, typed, expect).map_err(Error::new)?;
    Ok(Arc::new(Program { source: src.to_string(), ast }))
}

/// Like [`compile`], cached by (expression text, environment shape) (EXPR-22).
pub fn compile_cached(src: &str, typed: Option<&TypeEnv>, expect: Option<&Type>) -> Result<Arc<Program>, Error> {
    static CACHE: OnceLock<Mutex<HashMap<String, Arc<Program>>>> = OnceLock::new();
    let key = format!("{:?}\u{0}{:?}\u{0}{src}", typed.map(|t| t.vars.keys().cloned().collect::<Vec<_>>()), expect);
    let cache = CACHE.get_or_init(Default::default);
    if typed.is_none() {
        if let Some(p) = cache.lock().unwrap().get(&key) {
            return Ok(p.clone());
        }
    }
    let p = compile(src, typed, expect)?;
    if typed.is_none() {
        let mut g = cache.lock().unwrap();
        if g.len() > 1024 {
            g.clear();
        }
        g.insert(key, p.clone());
    }
    Ok(p)
}

impl Program {
    /// Evaluates the program. The error value is the cause only.
    pub fn run(&self, env: &Env) -> Result<Value, Error> {
        let mut st = Run { env, scopes: Vec::new(), pointers: Vec::new(), steps: 0 };
        st.eval(&self.ast).map_err(Error::new)
    }
}

/// Compiles (untyped) and runs in one call; compile and run-time errors are not distinguished.
pub fn eval(src: &str, env: &Env) -> Result<Value, Error> {
    compile_cached(src, None, None)?.run(env)
}

pub(crate) type R = Result<Value, String>;

struct Run<'a> {
    env: &'a Env,
    scopes: Vec<(String, Value)>,
    pointers: Vec<Value>,
    steps: u64,
}

pub(crate) fn num(v: &Value) -> Option<f64> {
    match v {
        Value::Int(i) => Some(*i as f64),
        Value::Float(f) => Some(*f),
        _ => None,
    }
}

pub(crate) fn type_name(v: &Value) -> String {
    match v {
        Value::Nil | Value::Missing | Value::NilObject(_) => "<nil>".into(),
        other => other.go_type(),
    }
}

/// Equality of EXPR-13/14: numbers by value, different types are unequal.
pub(crate) fn expr_equal(a: &Value, b: &Value) -> bool {
    match (a.is_nil(), b.is_nil()) {
        (true, true) => true,
        (true, false) | (false, true) => false,
        _ => values_equal(a, b),
    }
}

/// Member access (EXPR-10).
pub(crate) fn member(obj: &Value, name: &str, optional: bool) -> R {
    match obj {
        Value::Map(m) => Ok(m.entries.get(name).cloned().unwrap_or_else(|| m.elem.zero())),
        Value::Object(o) => match o.get(name) {
            Some(v) => Ok(v.clone()),
            None => Err(format!("type {} has no field {name}", o.ty.name)),
        },
        Value::Nil | Value::Missing | Value::NilObject(_) => {
            if optional {
                Ok(Value::Nil)
            } else {
                Err(format!("cannot fetch {name} from <nil>"))
            }
        }
        other => Err(format!("cannot fetch {name} from {}", type_name(other))),
    }
}

pub(crate) fn to_index(v: &Value) -> Result<i64, String> {
    match v {
        Value::Int(i) => Ok(*i),
        Value::Float(f) if f.fract() == 0.0 => Ok(*f as i64),
        other => Err(format!("cannot use {} as index", type_name(other))),
    }
}

impl<'a> Run<'a> {
    fn lookup(&self, name: &str) -> Option<Value> {
        if let Some((_, v)) = self.scopes.iter().rev().find(|(n, _)| n == name) {
            return Some(v.clone());
        }
        self.env.vars.get(name).cloned()
    }

    pub(crate) fn eval(&mut self, e: &Expr) -> R {
        self.steps += 1;
        if self.steps > 50_000_000 {
            return Err("expression evaluation too long".into());
        }
        match e {
            Expr::Nil => Ok(Value::Nil),
            Expr::Bool(b) => Ok(Value::Bool(*b)),
            Expr::Int(i) => Ok(Value::Int(*i)),
            Expr::Float(f) => Ok(Value::Float(*f)),
            Expr::Str(s) => Ok(Value::Str(s.clone())),
            Expr::Ident(n) => Ok(self.lookup(n).unwrap_or(Value::Nil)),
            Expr::Pointer => self.pointers.last().cloned().ok_or_else(|| "pointer outside predicate".to_string()),
            Expr::Unary(op, x) => {
                let v = self.eval(x)?;
                match (op.as_str(), &v) {
                    ("!", Value::Bool(b)) => Ok(Value::Bool(!b)),
                    ("!", other) => Err(format!("invalid operation: ! {}", type_name(other))),
                    ("-", Value::Int(i)) => Ok(Value::Int(-i)),
                    ("-", Value::Float(f)) => Ok(Value::Float(-f)),
                    ("-", Value::Duration(d)) => Ok(Value::Duration(-d)),
                    ("+", Value::Int(_) | Value::Float(_)) => Ok(v.clone()),
                    (op, other) => Err(format!("invalid operation: {op} {}", type_name(other))),
                }
            }
            Expr::Binary(op, a, b) => self.binary(op, a, b),
            Expr::Ternary(c, a, b) => match self.eval(c)? {
                Value::Bool(true) => self.eval(a),
                Value::Bool(false) => self.eval(b),
                other => Err(format!("non-bool expression (type {}) used as condition", type_name(&other))),
            },
            Expr::Let(name, v, body) => {
                let v = self.eval(v)?;
                self.scopes.push((name.clone(), v));
                let r = self.eval(body);
                self.scopes.pop();
                r
            }
            Expr::Member { obj, name, optional } => {
                let o = self.eval(obj)?;
                member(&o, name, *optional)
            }
            Expr::Index { obj, idx, optional } => {
                let o = self.eval(obj)?;
                if *optional && o.is_nil() {
                    return Ok(Value::Nil);
                }
                let i = self.eval(idx)?;
                match (&o, &i) {
                    (Value::List(l), _) => {
                        let n = l.items.len() as i64;
                        let mut k = to_index(&i)?;
                        if k < 0 {
                            k += n;
                        }
                        if k < 0 || k >= n {
                            return Err(format!("index out of range: {} (array length is {n})", to_index(&i)?));
                        }
                        Ok(l.items[k as usize].clone())
                    }
                    (Value::Str(s), _) => {
                        let chars: Vec<char> = s.chars().collect();
                        let n = chars.len() as i64;
                        let mut k = to_index(&i)?;
                        if k < 0 {
                            k += n;
                        }
                        if k < 0 || k >= n {
                            return Err(format!("index out of range: {} (array length is {n})", to_index(&i)?));
                        }
                        Ok(Value::Str(chars[k as usize].to_string()))
                    }
                    (Value::Map(_) | Value::Object(_) | Value::Nil | Value::NilObject(_), Value::Str(k)) => {
                        member(&o, k, *optional)
                    }
                    (Value::Map(m), _) => Ok(m.entries.get(&i.print()).cloned().unwrap_or_else(|| m.elem.zero())),
                    _ => Err(format!("cannot index {} with {}", type_name(&o), type_name(&i))),
                }
            }
            Expr::Slice { obj, from, to } => {
                let o = self.eval(obj)?;
                let f = match from {
                    Some(x) => Some(to_index(&self.eval(x)?)?),
                    None => None,
                };
                let t = match to {
                    Some(x) => Some(to_index(&self.eval(x)?)?),
                    None => None,
                };
                let clamp = |n: i64| {
                    let mut i = f.unwrap_or(0);
                    let mut j = t.unwrap_or(n);
                    if i < 0 {
                        i += n;
                    }
                    if j < 0 {
                        j += n;
                    }
                    let i = i.clamp(0, n);
                    let j = j.clamp(0, n).max(i);
                    (i as usize, j as usize)
                };
                match &o {
                    Value::List(l) => {
                        let (i, j) = clamp(l.items.len() as i64);
                        Ok(Value::typed_list(l.items[i..j].to_vec(), l.elem.clone()))
                    }
                    Value::Str(s) => {
                        let (i, j) = clamp(s.len() as i64);
                        Ok(Value::Str(String::from_utf8_lossy(&s.as_bytes()[i..j]).into_owned()))
                    }
                    other => Err(format!("cannot slice {}", type_name(other))),
                }
            }
            Expr::Call { name, args } => self.call(name, args),
            Expr::Method { obj, name, args, optional } => {
                let o = self.eval(obj)?;
                if *optional && o.is_nil() {
                    return Ok(Value::Nil);
                }
                let mut vals = Vec::new();
                for a in args {
                    vals.push(self.eval(a)?);
                }
                builtins::method(&o, name, &vals)
            }
            Expr::List(items) => {
                let mut v = Vec::with_capacity(items.len());
                for x in items {
                    v.push(self.eval(x)?);
                }
                Ok(Value::list(v))
            }
            Expr::Map(entries) => {
                let mut m = BTreeMap::new();
                for (k, x) in entries {
                    m.insert(k.clone(), self.eval(x)?);
                }
                Ok(Value::map(m))
            }
            Expr::Closure(_) => Err("unexpected predicate".into()),
        }
    }

    /// Applies a predicate closure to one element.
    pub(crate) fn apply(&mut self, closure: &Expr, elem: Value) -> R {
        let body = match closure {
            Expr::Closure(b) => b,
            other => other,
        };
        self.pointers.push(elem);
        let r = self.eval(body);
        self.pointers.pop();
        r
    }

    fn call(&mut self, name: &str, args: &[Expr]) -> R {
        if let Some(f) = self.env.funcs.get(name).cloned() {
            let mut vals = Vec::new();
            for a in args {
                vals.push(self.eval(a)?);
            }
            return f(&vals);
        }
        if let Some(Value::Nil) | None = self.lookup(name).map(|v| if v.is_nil() { Value::Nil } else { v }) {
            return builtins::call(self, name, args);
        }
        Err(format!("{name} is not a function"))
    }

    fn binary(&mut self, op: &str, a: &Expr, b: &Expr) -> R {
        match op {
            "and" | "or" => {
                let l = self.eval(a)?;
                let lb = match l {
                    Value::Bool(x) => x,
                    other => return Err(format!("invalid operation: {op} on {}", type_name(&other))),
                };
                if (op == "and" && !lb) || (op == "or" && lb) {
                    return Ok(Value::Bool(lb));
                }
                match self.eval(b)? {
                    Value::Bool(x) => Ok(Value::Bool(x)),
                    other => Err(format!("invalid operation: {op} on {}", type_name(&other))),
                }
            }
            "??" => {
                let l = self.eval(a)?;
                if l.is_nil() {
                    self.eval(b)
                } else {
                    Ok(l)
                }
            }
            "?:" => {
                let l = self.eval(a)?;
                if l.is_nil() || !l.truthy() {
                    self.eval(b)
                } else {
                    Ok(l)
                }
            }
            _ => {
                let l = self.eval(a)?;
                let r = self.eval(b)?;
                binop(op, &l, &r)
            }
        }
    }
}

fn mismatch(op: &str, l: &Value, r: &Value) -> String {
    format!(
        "invalid operation: {} {op} {} (mismatched types {} and {})",
        l.print(),
        r.print(),
        type_name(l),
        type_name(r)
    )
}

pub(crate) fn binop(op: &str, l: &Value, r: &Value) -> R {
    use std::cmp::Ordering;
    match op {
        "==" => Ok(Value::Bool(expr_equal(l, r))),
        "!=" => Ok(Value::Bool(!expr_equal(l, r))),
        "<" | ">" | "<=" | ">=" => {
            let ord = match (l, r) {
                (Value::Int(x), Value::Int(y)) => x.cmp(y),
                (Value::Str(x), Value::Str(y)) => x.cmp(y),
                (Value::Time(x), Value::Time(y)) => x.cmp(y),
                (Value::Duration(x), Value::Duration(y)) => x.cmp(y),
                _ => match (num(l), num(r)) {
                    (Some(x), Some(y)) => x.partial_cmp(&y).unwrap_or(Ordering::Equal),
                    _ => return Err(mismatch(op, l, r)),
                },
            };
            Ok(Value::Bool(match op {
                "<" => ord == Ordering::Less,
                ">" => ord == Ordering::Greater,
                "<=" => ord != Ordering::Greater,
                _ => ord != Ordering::Less,
            }))
        }
        "+" => match (l, r) {
            (Value::Int(x), Value::Int(y)) => Ok(Value::Int(x.wrapping_add(*y))),
            (Value::Str(x), Value::Str(y)) => Ok(Value::Str(format!("{x}{y}"))),
            (Value::Time(t), Value::Duration(d)) | (Value::Duration(d), Value::Time(t)) => {
                Ok(Value::Time(*t + chrono::Duration::nanoseconds(*d)))
            }
            (Value::Duration(x), Value::Duration(y)) => Ok(Value::Duration(x + y)),
            (Value::List(x), Value::List(y)) => {
                let mut v = x.items.clone();
                v.extend(y.items.iter().cloned());
                Ok(Value::list(v))
            }
            _ => match (num(l), num(r)) {
                (Some(x), Some(y)) => Ok(Value::Float(x + y)),
                _ => Err(mismatch(op, l, r)),
            },
        },
        "-" => match (l, r) {
            (Value::Int(x), Value::Int(y)) => Ok(Value::Int(x.wrapping_sub(*y))),
            (Value::Time(x), Value::Time(y)) => Ok(Value::Duration((*x - *y).num_nanoseconds().unwrap_or(i64::MAX))),
            (Value::Time(t), Value::Duration(d)) => Ok(Value::Time(*t - chrono::Duration::nanoseconds(*d))),
            (Value::Duration(x), Value::Duration(y)) => Ok(Value::Duration(x - y)),
            _ => match (num(l), num(r)) {
                (Some(x), Some(y)) => Ok(Value::Float(x - y)),
                _ => Err(mismatch(op, l, r)),
            },
        },
        "*" => match (l, r) {
            (Value::Int(x), Value::Int(y)) => Ok(Value::Int(x.wrapping_mul(*y))),
            (Value::Duration(d), Value::Int(i)) | (Value::Int(i), Value::Duration(d)) => Ok(Value::Duration(d * i)),
            _ => match (num(l), num(r)) {
                (Some(x), Some(y)) => Ok(Value::Float(x * y)),
                _ => Err(mismatch(op, l, r)),
            },
        },
        "/" => match (num(l), num(r)) {
            (Some(x), Some(y)) => Ok(Value::Float(x / y)),
            _ => Err(mismatch(op, l, r)),
        },
        "%" => match (l, r) {
            (Value::Int(_), Value::Int(0)) => Err("integer divide by zero".into()),
            (Value::Int(x), Value::Int(y)) => Ok(Value::Int(x % y)),
            _ => Err(mismatch(op, l, r)),
        },
        "**" => match (num(l), num(r)) {
            (Some(x), Some(y)) => Ok(Value::Float(x.powf(y))),
            _ => Err(mismatch(op, l, r)),
        },
        ".." => match (l, r) {
            (Value::Int(x), Value::Int(y)) => Ok(Value::typed_list((*x..=*y).map(Value::Int).collect(), Type::Int)),
            _ => Err(mismatch(op, l, r)),
        },
        "in" | "not in" => {
            let found = match r {
                Value::List(list) => list.items.iter().any(|x| expr_equal(x, l)),
                Value::Map(m) => match l {
                    Value::Str(k) => m.entries.contains_key(k),
                    _ => false,
                },
                Value::Object(o) => match l {
                    Value::Str(k) => o.get(k).is_some(),
                    _ => false,
                },
                Value::Nil | Value::Missing | Value::NilObject(_) => false,
                other => return Err(format!("operator \"in\" not defined on {}", type_name(other))),
            };
            Ok(Value::Bool(if op == "in" { found } else { !found }))
        }
        "matches" | "contains" | "startsWith" | "endsWith" => {
            let (x, y) = match (l, r) {
                (Value::Str(x), Value::Str(y)) => (x, y),
                _ => return Err(mismatch(op, l, r)),
            };
            Ok(Value::Bool(match op {
                "contains" => x.contains(y.as_str()),
                "startsWith" => x.starts_with(y.as_str()),
                "endsWith" => x.ends_with(y.as_str()),
                _ => regex::Regex::new(y).map_err(|e| e.to_string())?.is_match(x),
            }))
        }
        _ => Err(format!("unknown operator {op}")),
    }
}

#[cfg(test)]
mod tests;
