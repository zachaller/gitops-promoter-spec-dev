//! The template language: Go `text/template` with the slim-sprig function set (commit-status.md Part 3,
//! TPL-1 .. TPL-10).
//!
//! ```ignore
//! let out = promoter_core::template::render("url", "{{ .Sha | trunc 7 }}", &data, &[])?;
//! ```
//! Errors are `failed to parse template: <cause>` / `failed to execute template: <cause>` (TPL-6); callers
//! add their own prefixes.

mod funcs;
mod parse;

use crate::errors::Error;
use crate::value::{Type, Value};
use parse::{Arg, Cmd, Node, Pipe};
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};

/// What a missing map key yields (TPL-4).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum MissingKey {
    /// `<no value>` (default / invalid).
    Default,
    /// The zero value of the map's value type.
    Zero,
    /// An execution error.
    Error,
}

/// A parsed template.
#[derive(Debug)]
pub struct Template {
    name: String,
    nodes: Vec<Node>,
}

impl Template {
    /// Parses `text`. Error: `failed to parse template: <cause>`.
    pub fn parse(name: &str, text: &str) -> Result<Template, Error> {
        parse::parse(text)
            .map(|nodes| Template { name: name.to_string(), nodes })
            .map_err(|e| Error::new(format!("failed to parse template: template: {name}: {e}")))
    }

    /// Executes with data root `data` and the options of TPL-4. Error: `failed to execute template: <cause>`.
    pub fn execute(&self, data: &Value, options: &[String]) -> Result<String, Error> {
        let mut missing = MissingKey::Default;
        for o in options {
            match o.as_str() {
                "missingkey=default" | "missingkey=invalid" => missing = MissingKey::Default,
                "missingkey=zero" => missing = MissingKey::Zero,
                "missingkey=error" => missing = MissingKey::Error,
                other => {
                    return Err(Error::new(format!("failed to execute template: unrecognized option: {other}")));
                }
            }
        }
        let mut st =
            State { root: data.clone(), vars: vec![("$".into(), data.clone())], missing, out: String::new(), steps: 0 };
        match st.walk_list(&self.nodes, data) {
            Ok(_) => Ok(st.out),
            Err(e) => Err(Error::new(format!(
                "failed to execute template: template: {}: executing \"{}\": {}",
                self.name,
                self.name,
                e.msg()
            ))),
        }
    }
}

/// Parses (with a small cache) and executes a template in one call.
pub fn render(name: &str, text: &str, data: &Value, options: &[String]) -> Result<String, Error> {
    static CACHE: OnceLock<Mutex<HashMap<String, Arc<Template>>>> = OnceLock::new();
    let cache = CACHE.get_or_init(Default::default);
    let cached = cache.lock().unwrap().get(text).cloned();
    let t = match cached {
        Some(t) => t,
        None => {
            let t = Arc::new(Template::parse(name, text)?);
            let mut g = cache.lock().unwrap();
            if g.len() > 512 {
                g.clear();
            }
            g.insert(text.to_string(), t.clone());
            t
        }
    };
    if t.name != name {
        // Same text under another name: re-wrap so error messages carry the right name.
        let t2 = Template { name: name.to_string(), nodes: t.nodes.clone() };
        return t2.execute(data, options);
    }
    t.execute(data, options)
}

enum Flow {
    Normal,
    Break,
    Continue,
}

pub(crate) struct ExecError(String);

impl ExecError {
    fn msg(&self) -> &str {
        &self.0
    }
}

pub(crate) fn err<T>(m: impl Into<String>) -> Result<T, ExecError> {
    Err(ExecError(m.into()))
}

struct State {
    root: Value,
    vars: Vec<(String, Value)>,
    missing: MissingKey,
    out: String,
    steps: u64,
}

impl State {
    fn walk_list(&mut self, nodes: &[Node], dot: &Value) -> Result<Flow, ExecError> {
        for n in nodes {
            match self.walk(n, dot)? {
                Flow::Normal => {}
                f => return Ok(f),
            }
        }
        Ok(Flow::Normal)
    }

    fn walk(&mut self, n: &Node, dot: &Value) -> Result<Flow, ExecError> {
        self.steps += 1;
        if self.steps > 10_000_000 {
            return err("template execution too long");
        }
        match n {
            Node::Text(t) => self.out.push_str(t),
            Node::Action(p) => {
                let v = self.eval_pipe(p, dot)?;
                if p.decls.is_empty() {
                    self.out.push_str(&print_top(&v));
                }
            }
            Node::If { pipe, list, else_list } => {
                let mark = self.vars.len();
                let v = self.eval_pipe(pipe, dot)?;
                let r = if v.truthy() { self.walk_list(list, dot) } else { self.walk_list(else_list, dot) };
                self.vars.truncate(mark);
                return r;
            }
            Node::With { pipe, list, else_list } => {
                let mark = self.vars.len();
                let v = self.eval_pipe(pipe, dot)?;
                let r = if v.truthy() { self.walk_list(list, &v) } else { self.walk_list(else_list, dot) };
                self.vars.truncate(mark);
                return r;
            }
            Node::Range { pipe, list, else_list } => {
                let mark = self.vars.len();
                // The pipeline's declarations are the loop variables, not assigned from the pipeline.
                let inner = Pipe { decls: vec![], assign: false, cmds: pipe.cmds.clone() };
                let v = self.eval_pipe(&inner, dot)?;
                let items: Vec<(Value, Value)> = match &v {
                    Value::List(l) => {
                        l.items.iter().enumerate().map(|(i, x)| (Value::Int(i as i64), x.clone())).collect()
                    }
                    Value::Map(m) => m.entries.iter().map(|(k, x)| (Value::Str(k.clone()), x.clone())).collect(),
                    Value::Int(n) => (0..*n).map(|i| (Value::Int(i), Value::Int(i))).collect(),
                    Value::Nil | Value::Missing | Value::NilObject(_) => vec![],
                    other => return err(format!("range can't iterate over {}", other.print())),
                };
                if items.is_empty() {
                    let r = self.walk_list(else_list, dot);
                    self.vars.truncate(mark);
                    return r;
                }
                for (k, x) in items {
                    let m2 = self.vars.len();
                    match pipe.decls.len() {
                        0 => {}
                        1 => self.vars.push((pipe.decls[0].clone(), x.clone())),
                        _ => {
                            self.vars.push((pipe.decls[0].clone(), k));
                            self.vars.push((pipe.decls[1].clone(), x.clone()));
                        }
                    }
                    let f = self.walk_list(list, &x)?;
                    self.vars.truncate(m2);
                    if let Flow::Break = f {
                        break;
                    }
                }
                self.vars.truncate(mark);
            }
            Node::Break => return Ok(Flow::Break),
            Node::Continue => return Ok(Flow::Continue),
        }
        Ok(Flow::Normal)
    }

    fn eval_pipe(&mut self, p: &Pipe, dot: &Value) -> Result<Value, ExecError> {
        let mut val: Option<Value> = None;
        for c in &p.cmds {
            val = Some(self.eval_cmd(c, dot, val)?);
        }
        let v = val.unwrap_or(Value::Missing);
        if !p.decls.is_empty() {
            if p.assign {
                let name = &p.decls[0];
                match self.vars.iter_mut().rev().find(|(n, _)| n == name) {
                    Some(slot) => slot.1 = v.clone(),
                    None => return err(format!("undefined variable: {name}")),
                }
            } else {
                for d in &p.decls {
                    self.vars.push((d.clone(), v.clone()));
                }
            }
        }
        Ok(v)
    }

    fn eval_cmd(&mut self, c: &Cmd, dot: &Value, fin: Option<Value>) -> Result<Value, ExecError> {
        let first = &c.args[0];
        if let Arg::Ident(name) = first {
            return self.call(name, &c.args[1..], dot, fin);
        }
        if c.args.len() > 1 || fin.is_some() {
            if let Arg::Field(..) | Arg::Chain(..) = first {
                return err(format!("{} has arguments but cannot be invoked as function", first.text()));
            }
            return err(format!("can't give argument to non-function {}", first.text()));
        }
        self.eval_arg(first, dot)
    }

    fn eval_arg(&mut self, a: &Arg, dot: &Value) -> Result<Value, ExecError> {
        match a {
            Arg::Dot => Ok(dot.clone()),
            Arg::Nil => err("nil is not a command"),
            Arg::Bool(b) => Ok(Value::Bool(*b)),
            Arg::Int(i) => Ok(Value::Int(*i)),
            Arg::Float(f) => Ok(Value::Float(*f)),
            Arg::Str(s) => Ok(Value::Str(s.clone())),
            Arg::Field(fields) => self.fields(dot.clone(), fields),
            Arg::Var(name, fields) => {
                let v = match self.vars.iter().rev().find(|(n, _)| n == name) {
                    Some((_, v)) => v.clone(),
                    None => return err(format!("undefined variable: {name}")),
                };
                self.fields(v, fields)
            }
            Arg::Chain(inner, fields) => {
                let v = self.eval_arg(inner, dot)?;
                self.fields(v, fields)
            }
            Arg::Pipe(p) => {
                let mark = self.vars.len();
                let v = self.eval_pipe(p, dot);
                self.vars.truncate(mark);
                v
            }
            Arg::Ident(name) => self.call(name, &[], dot, None),
        }
    }

    fn fields(&mut self, mut v: Value, fields: &[String]) -> Result<Value, ExecError> {
        for f in fields {
            v = self.field(&v, f)?;
        }
        Ok(v)
    }

    fn field(&mut self, v: &Value, name: &str) -> Result<Value, ExecError> {
        match v {
            Value::Map(m) => match m.entries.get(name) {
                Some(x) => Ok(x.clone()),
                None => match self.missing {
                    MissingKey::Default => Ok(Value::Missing),
                    MissingKey::Zero => Ok(match m.elem {
                        Type::Any => Value::Missing,
                        ref t => t.zero(),
                    }),
                    MissingKey::Error => err(format!("map has no entry for key \"{name}\"")),
                },
            },
            Value::Missing | Value::Nil => Ok(Value::Missing),
            Value::NilObject(t) => err(format!("nil pointer evaluating *{}.{name}", t.name)),
            Value::Object(o) => match o.get(name) {
                Some(x) => Ok(x.clone()),
                None => err(format!("can't evaluate field {name} in type {}", o.ty.name)),
            },
            other => err(format!("can't evaluate field {name} in type {}", other.go_type())),
        }
    }

    fn call(&mut self, name: &str, args: &[Arg], dot: &Value, fin: Option<Value>) -> Result<Value, ExecError> {
        // Short-circuit built-ins.
        if name == "and" || name == "or" {
            let n = args.len() + usize::from(fin.is_some());
            if n == 0 {
                return err(format!("wrong number of args for {name}: want at least 1 got 0"));
            }
            let mut last = Value::Missing;
            for a in args {
                last = self.eval_arg(a, dot)?;
                if (name == "and") != last.truthy() {
                    return Ok(last);
                }
            }
            if let Some(f) = fin {
                last = f;
            }
            return Ok(last);
        }
        if !funcs::exists(name) {
            return err(format!("function \"{name}\" not defined"));
        }
        let mut vals = Vec::with_capacity(args.len() + 1);
        for a in args {
            vals.push(self.eval_arg(a, dot)?);
        }
        if let Some(f) = fin {
            vals.push(f);
        }
        let _ = &self.root;
        funcs::call(name, vals)
    }
}

/// Printing of an action's value (TPL-5): nil interface / missing values print `<no value>`.
fn print_top(v: &Value) -> String {
    match v {
        Value::Nil | Value::Missing => "<no value>".into(),
        other => other.print(),
    }
}

/// Whether a function name exists (for parse-time checks).
pub(crate) fn func_exists(name: &str) -> bool {
    name == "and" || name == "or" || funcs::exists(name)
}

#[cfg(test)]
mod tests;

/// JSON text as Go's `encoding/json` writes it (HTML characters escaped); `pretty` indents by two spaces.
pub fn json_string(v: &serde_json::Value, pretty: bool) -> String {
    funcs::go_json(v, pretty, true)
}
