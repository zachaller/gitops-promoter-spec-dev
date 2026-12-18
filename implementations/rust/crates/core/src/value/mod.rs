//! The dynamic value model shared by the template language (commit-status.md Part 3) and the expression
//! language (Part 4).
//!
//! Kubernetes objects become [`Value::Object`]s with Go field names (TPL-7) through
//! [`object_from_json`] / [`object_from_resource`], driven by the CRD schemas embedded from
//! `crates/core/schemas`. JSON documents (HTTP bodies, stored outputs) become untyped maps with
//! [`from_json`] (numbers are floats, EXPR-13).

pub mod schema;

use chrono::{DateTime, Datelike, Timelike, Utc};
use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::sync::Arc;

pub use schema::{kind_type, object_from_json, object_from_resource};

/// A static type, used for zero values (missing map keys, absent fields) and typed expression
/// environments (EXPR-21).
#[derive(Clone, Debug, PartialEq)]
pub enum Type {
    /// Untyped (`interface{}`): zero value nil.
    Any,
    Bool,
    Int,
    Float,
    Str,
    Time,
    Duration,
    List(Box<Type>),
    Map(Box<Type>),
    Object(Arc<ObjType>),
}

/// A field of a structured object type.
#[derive(Clone, Debug, PartialEq)]
pub struct Field {
    /// Go field name (TPL-7).
    pub name: String,
    /// JSON path of the field relative to the parent object (usually one element; metadata fields are
    /// hoisted, e.g. `["metadata","name"]`).
    pub json: Vec<String>,
    pub ty: Type,
    /// An absent value is a nil reference (TPL-7) rather than an empty object.
    pub nilable: bool,
}

/// A structured object type (a Go struct).
#[derive(Debug, PartialEq)]
pub struct ObjType {
    /// Go type name, for messages (e.g. `v1alpha1.ChangeTransferPolicy`).
    pub name: String,
    pub fields: Vec<Field>,
}

impl ObjType {
    pub fn new(name: impl Into<String>, fields: Vec<Field>) -> Arc<ObjType> {
        Arc::new(ObjType { name: name.into(), fields })
    }
    pub fn field(&self, name: &str) -> Option<&Field> {
        self.fields.iter().find(|f| f.name == name)
    }
}

impl Field {
    /// A plain field (`json` = the Go name with a lower-case first letter).
    pub fn new(name: &str, ty: Type) -> Field {
        let mut c = name.chars();
        let json = match c.next() {
            Some(f) => f.to_lowercase().collect::<String>() + c.as_str(),
            None => String::new(),
        };
        Field { name: name.to_string(), json: vec![json], ty, nilable: false }
    }
    pub fn nilable(mut self) -> Field {
        self.nilable = true;
        self
    }
    pub fn json(mut self, path: &[&str]) -> Field {
        self.json = path.iter().map(|s| s.to_string()).collect();
        self
    }
}

impl Type {
    pub fn list(t: Type) -> Type {
        Type::List(Box::new(t))
    }
    pub fn map(t: Type) -> Type {
        Type::Map(Box::new(t))
    }

    /// The zero value of the type (Go semantics). Objects are empty objects (never nil).
    pub fn zero(&self) -> Value {
        match self {
            Type::Any => Value::Nil,
            Type::Bool => Value::Bool(false),
            Type::Int => Value::Int(0),
            Type::Float => Value::Float(0.0),
            Type::Str => Value::Str(String::new()),
            Type::Time => Value::Time(zero_time()),
            Type::Duration => Value::Duration(0),
            Type::List(e) => Value::List(Arc::new(ListValue { items: vec![], elem: (**e).clone() })),
            Type::Map(e) => {
                Value::Map(Arc::new(MapValue { entries: BTreeMap::new(), elem: (**e).clone(), nil: false }))
            }
            Type::Object(o) => Value::Object(Arc::new(ObjectValue::zero(o.clone()))),
        }
    }

    /// The Go type name (`string`, `float64`, `[]interface {}`, `map[string]string`, ...).
    pub fn go_name(&self) -> String {
        match self {
            Type::Any => "interface {}".into(),
            Type::Bool => "bool".into(),
            Type::Int => "int".into(),
            Type::Float => "float64".into(),
            Type::Str => "string".into(),
            Type::Time => "time.Time".into(),
            Type::Duration => "time.Duration".into(),
            Type::List(e) => format!("[]{}", e.go_name()),
            Type::Map(e) => format!("map[string]{}", e.go_name()),
            Type::Object(o) => o.name.clone(),
        }
    }
}

/// Go's zero `time.Time` (0001-01-01 00:00:00 UTC).
pub fn zero_time() -> DateTime<Utc> {
    DateTime::<Utc>::from_timestamp(-62135596800, 0).unwrap()
}

#[derive(Clone, Debug)]
pub struct ListValue {
    pub items: Vec<Value>,
    /// Element type (for messages and typed checks).
    pub elem: Type,
}

#[derive(Clone, Debug)]
pub struct MapValue {
    pub entries: BTreeMap<String, Value>,
    /// Value type: a missing key gives its zero value (EXPR-10, TPL-4 `missingkey=zero`).
    pub elem: Type,
    /// A Go nil map (typed nil): equals nil, but indexing it gives the zero value instead of an error
    /// (WRCS-46 `TriggerOutput["k"]` when there is no previous output). Added by M4.
    pub nil: bool,
}

#[derive(Clone, Debug)]
pub struct ObjectValue {
    pub ty: Arc<ObjType>,
    /// Values in the order of `ty.fields`.
    pub values: Vec<Value>,
}

impl ObjectValue {
    pub fn zero(ty: Arc<ObjType>) -> ObjectValue {
        let values =
            ty.fields.iter().map(|f| if f.nilable { Value::NilObject(nil_type(&f.ty)) } else { f.ty.zero() }).collect();
        ObjectValue { ty, values }
    }
    pub fn get(&self, name: &str) -> Option<&Value> {
        self.ty.fields.iter().position(|f| f.name == name).map(|i| &self.values[i])
    }
}

fn nil_type(t: &Type) -> Arc<ObjType> {
    match t {
        Type::Object(o) => o.clone(),
        other => ObjType::new(other.go_name(), vec![]),
    }
}

/// A dynamic value.
#[derive(Clone, Debug)]
pub enum Value {
    /// Untyped nil (`interface{}(nil)`, JSON `null`, expr `nil`).
    Nil,
    /// The template "missing value" of TPL-3/TPL-4 (prints `<no value>`).
    Missing,
    Bool(bool),
    Int(i64),
    Float(f64),
    Str(String),
    Time(DateTime<Utc>),
    /// Nanoseconds.
    Duration(i64),
    List(Arc<ListValue>),
    Map(Arc<MapValue>),
    Object(Arc<ObjectValue>),
    /// A nil reference to an object of this type (TPL-3).
    NilObject(Arc<ObjType>),
}

impl From<&str> for Value {
    fn from(s: &str) -> Value {
        Value::Str(s.to_string())
    }
}
impl From<String> for Value {
    fn from(s: String) -> Value {
        Value::Str(s)
    }
}
impl From<bool> for Value {
    fn from(b: bool) -> Value {
        Value::Bool(b)
    }
}
impl From<i64> for Value {
    fn from(i: i64) -> Value {
        Value::Int(i)
    }
}
impl From<f64> for Value {
    fn from(f: f64) -> Value {
        Value::Float(f)
    }
}
impl From<DateTime<Utc>> for Value {
    fn from(t: DateTime<Utc>) -> Value {
        Value::Time(t)
    }
}

impl Value {
    /// A list of untyped values.
    pub fn list(items: Vec<Value>) -> Value {
        Value::List(Arc::new(ListValue { items, elem: Type::Any }))
    }
    /// A list with a declared element type.
    pub fn typed_list(items: Vec<Value>, elem: Type) -> Value {
        Value::List(Arc::new(ListValue { items, elem }))
    }
    /// An untyped map (`map[string]interface{}`).
    pub fn map(entries: BTreeMap<String, Value>) -> Value {
        Value::Map(Arc::new(MapValue { entries, elem: Type::Any, nil: false }))
    }
    /// A map with a declared value type.
    pub fn typed_map(entries: BTreeMap<String, Value>, elem: Type) -> Value {
        Value::Map(Arc::new(MapValue { entries, elem, nil: false }))
    }
    /// A Go nil map of the given value type (see [`MapValue::nil`]).
    pub fn nil_map(elem: Type) -> Value {
        Value::Map(Arc::new(MapValue { entries: BTreeMap::new(), elem, nil: true }))
    }
    /// A `map[string]string`.
    pub fn string_map(m: &BTreeMap<String, String>) -> Value {
        Value::typed_map(m.iter().map(|(k, v)| (k.clone(), Value::Str(v.clone()))).collect(), Type::Str)
    }
    /// A `map[string][]string` (e.g. git trailers).
    pub fn string_list_map(m: &BTreeMap<String, Vec<String>>) -> Value {
        Value::typed_map(
            m.iter()
                .map(|(k, v)| {
                    (k.clone(), Value::typed_list(v.iter().map(|s| Value::Str(s.clone())).collect(), Type::Str))
                })
                .collect(),
            Type::list(Type::Str),
        )
    }
    /// An object of type `ty`; `values` are by Go field name, missing ones are zero.
    pub fn object(ty: &Arc<ObjType>, mut values: BTreeMap<String, Value>) -> Value {
        let mut o = ObjectValue::zero(ty.clone());
        for (i, f) in ty.fields.iter().enumerate() {
            if let Some(v) = values.remove(&f.name) {
                o.values[i] = v;
            }
        }
        Value::Object(Arc::new(o))
    }

    pub fn is_nil(&self) -> bool {
        match self {
            Value::Nil | Value::NilObject(_) | Value::Missing => true,
            Value::Map(m) => m.nil,
            _ => false,
        }
    }

    pub fn as_str(&self) -> Option<&str> {
        match self {
            Value::Str(s) => Some(s),
            _ => None,
        }
    }

    /// Truth (TPL-1): false, 0, nil, missing, "", empty list/map are false.
    pub fn truthy(&self) -> bool {
        match self {
            Value::Nil | Value::Missing | Value::NilObject(_) => false,
            Value::Bool(b) => *b,
            Value::Int(i) => *i != 0,
            Value::Float(f) => *f != 0.0,
            Value::Str(s) => !s.is_empty(),
            Value::Time(_) => true,
            Value::Duration(d) => *d != 0,
            Value::List(l) => !l.items.is_empty(),
            Value::Map(m) => !m.entries.is_empty(),
            Value::Object(_) => true,
        }
    }

    /// The Go type name of the value (`<nil>` for nil), as in CTP-L2 messages.
    pub fn go_type(&self) -> String {
        match self {
            Value::Nil | Value::Missing => "<nil>".into(),
            Value::Bool(_) => "bool".into(),
            Value::Int(_) => "int".into(),
            Value::Float(_) => "float64".into(),
            Value::Str(_) => "string".into(),
            Value::Time(_) => "time.Time".into(),
            Value::Duration(_) => "time.Duration".into(),
            Value::List(l) => format!("[]{}", l.elem.go_name()),
            Value::Map(m) => format!("map[string]{}", m.elem.go_name()),
            Value::Object(o) => o.ty.name.clone(),
            Value::NilObject(t) => format!("*{}", t.name),
        }
    }

    /// Short kind name for error messages.
    pub fn kind_name(&self) -> &'static str {
        match self {
            Value::Nil | Value::Missing | Value::NilObject(_) => "nil",
            Value::Bool(_) => "bool",
            Value::Int(_) => "int",
            Value::Float(_) => "float64",
            Value::Str(_) => "string",
            Value::Time(_) => "time",
            Value::Duration(_) => "duration",
            Value::List(_) => "slice",
            Value::Map(_) => "map",
            Value::Object(_) => "struct",
        }
    }

    /// Converts to JSON (`toJson`, `toJSON`): objects use their JSON field names.
    pub fn to_json(&self) -> serde_json::Value {
        use serde_json::Value as J;
        match self {
            Value::Nil | Value::Missing | Value::NilObject(_) => J::Null,
            Value::Bool(b) => J::Bool(*b),
            Value::Int(i) => J::from(*i),
            Value::Float(f) => serde_json::Number::from_f64(*f).map(J::Number).unwrap_or(J::Null),
            Value::Str(s) => J::String(s.clone()),
            Value::Time(t) => J::String(crate::time::format_k8s(*t)),
            Value::Duration(d) => J::from(*d),
            Value::List(l) => J::Array(l.items.iter().map(|v| v.to_json()).collect()),
            Value::Map(m) if m.nil => J::Null,
            Value::Map(m) => J::Object(m.entries.iter().map(|(k, v)| (k.clone(), v.to_json())).collect()),
            Value::Object(o) => {
                let mut root = serde_json::Map::new();
                for (f, v) in o.ty.fields.iter().zip(o.values.iter()) {
                    let j = v.to_json();
                    if j.is_null() {
                        continue;
                    }
                    let mut cur = &mut root;
                    for (i, seg) in f.json.iter().enumerate() {
                        if i + 1 == f.json.len() {
                            cur.insert(seg.clone(), j.clone());
                        } else {
                            let e = cur.entry(seg.clone()).or_insert_with(|| J::Object(Default::default()));
                            cur = e.as_object_mut().unwrap();
                        }
                    }
                }
                J::Object(root)
            }
        }
    }

    /// Prints the value as Go's `fmt` `%v` does (TPL-5).
    pub fn print(&self) -> String {
        let mut s = String::new();
        print_into(&mut s, self, true);
        s
    }
}

fn print_into(out: &mut String, v: &Value, top: bool) {
    match v {
        Value::Nil => out.push_str("<nil>"),
        Value::Missing => out.push_str("<no value>"),
        Value::NilObject(_) => out.push_str("<nil>"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Int(i) => {
            let _ = write!(out, "{i}");
        }
        Value::Float(f) => out.push_str(&format_float(*f)),
        Value::Str(s) => out.push_str(s),
        Value::Time(t) => out.push_str(&format_go_time(t)),
        Value::Duration(d) => out.push_str(&crate::duration::format_go_duration(*d)),
        Value::List(l) => {
            out.push('[');
            for (i, x) in l.items.iter().enumerate() {
                if i > 0 {
                    out.push(' ');
                }
                print_into(out, x, false);
            }
            out.push(']');
        }
        Value::Map(m) => {
            out.push_str("map[");
            for (i, (k, x)) in m.entries.iter().enumerate() {
                if i > 0 {
                    out.push(' ');
                }
                out.push_str(k);
                out.push(':');
                print_into(out, x, false);
            }
            out.push(']');
        }
        Value::Object(o) => {
            // Kubernetes Time fields are structs in Go but print as times; everything else as `{a b c}`.
            out.push('{');
            for (i, x) in o.values.iter().enumerate() {
                if i > 0 {
                    out.push(' ');
                }
                print_into(out, x, false);
            }
            out.push('}');
        }
    }
    let _ = top;
}

/// `YYYY-MM-DD HH:MM:SS[.fffffffff] +0000 UTC` (TPL-5).
pub fn format_go_time(t: &DateTime<Utc>) -> String {
    let mut s =
        format!("{:04}-{:02}-{:02} {:02}:{:02}:{:02}", t.year(), t.month(), t.day(), t.hour(), t.minute(), t.second());
    let ns = t.nanosecond() % 1_000_000_000;
    if ns != 0 {
        let frac = format!("{ns:09}");
        s.push('.');
        s.push_str(frac.trim_end_matches('0'));
    }
    s.push_str(" +0000 UTC");
    s
}

/// Go `%v` of a float64: strconv 'g' with the shortest precision (exponent when exp < -4 or >= 6, as
/// Go's strconv does for the shortest precision; 1e+21 in TPL-5 is consistent with this).
pub fn format_float(f: f64) -> String {
    if f.is_nan() {
        return "NaN".into();
    }
    if f.is_infinite() {
        return if f > 0.0 { "+Inf".into() } else { "-Inf".into() };
    }
    if f == 0.0 {
        return if f.is_sign_negative() { "-0".into() } else { "0".into() };
    }
    // Shortest round-trip digits via Rust's `{:e}` formatting.
    let e = format!("{:e}", f); // e.g. "1.5e0", "-1.2345e-7"
    let (mant, exp) = e.split_once('e').unwrap();
    let exp: i32 = exp.parse().unwrap();
    let neg = mant.starts_with('-');
    let digits: String = mant.chars().filter(|c| c.is_ascii_digit()).collect();
    if exp < -4 || exp >= 6 {
        let mut s = String::new();
        if neg {
            s.push('-');
        }
        s.push_str(&digits[..1]);
        if digits.len() > 1 {
            s.push('.');
            s.push_str(&digits[1..]);
        }
        let _ = write!(s, "e{}{:02}", if exp < 0 { '-' } else { '+' }, exp.abs());
        s
    } else {
        let mut s = String::new();
        if neg {
            s.push('-');
        }
        if exp < 0 {
            s.push_str("0.");
            for _ in 0..(-exp - 1) {
                s.push('0');
            }
            s.push_str(&digits);
        } else {
            let int_len = (exp + 1) as usize;
            if digits.len() <= int_len {
                s.push_str(&digits);
                for _ in 0..(int_len - digits.len()) {
                    s.push('0');
                }
            } else {
                s.push_str(&digits[..int_len]);
                s.push('.');
                s.push_str(&digits[int_len..]);
            }
        }
        s
    }
}

/// Untyped conversion of a JSON document: objects are `map[string]interface{}`, numbers float64.
pub fn from_json(j: &serde_json::Value) -> Value {
    use serde_json::Value as J;
    match j {
        J::Null => Value::Nil,
        J::Bool(b) => Value::Bool(*b),
        J::Number(n) => Value::Float(n.as_f64().unwrap_or(0.0)),
        J::String(s) => Value::Str(s.clone()),
        J::Array(a) => Value::list(a.iter().map(from_json).collect()),
        J::Object(o) => Value::map(o.iter().map(|(k, v)| (k.clone(), from_json(v))).collect()),
    }
}

/// Structural equality as Go's `==` / reflect.DeepEqual-ish: numbers compare by value.
pub fn values_equal(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Int(x), Value::Int(y)) => x == y,
        (Value::Int(x), Value::Float(y)) | (Value::Float(y), Value::Int(x)) => (*x as f64) == *y,
        (Value::Float(x), Value::Float(y)) => x == y,
        (Value::Str(x), Value::Str(y)) => x == y,
        (Value::Bool(x), Value::Bool(y)) => x == y,
        (Value::Time(x), Value::Time(y)) => x == y,
        (Value::Duration(x), Value::Duration(y)) => x == y,
        (Value::Nil | Value::Missing | Value::NilObject(_), Value::Nil | Value::Missing | Value::NilObject(_)) => true,
        (Value::List(x), Value::List(y)) => {
            x.items.len() == y.items.len() && x.items.iter().zip(y.items.iter()).all(|(a, b)| values_equal(a, b))
        }
        (Value::Map(x), Value::Map(y)) => {
            x.entries.len() == y.entries.len()
                && x.entries.iter().all(|(k, v)| y.entries.get(k).map(|w| values_equal(v, w)).unwrap_or(false))
        }
        (Value::Object(x), Value::Object(y)) => {
            Arc::ptr_eq(&x.ty, &y.ty) && x.values.iter().zip(y.values.iter()).all(|(a, b)| values_equal(a, b))
        }
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn floats() {
        assert_eq!(format_float(42.0), "42");
        assert_eq!(format_float(1.5), "1.5");
        assert_eq!(format_float(1e21), "1e+21");
        assert_eq!(format_float(123456789.0), "1.23456789e+08");
        assert_eq!(format_float(100000.0), "100000");
        assert_eq!(format_float(1000000.0), "1e+06");
        assert_eq!(format_float(0.0001), "0.0001");
        assert_eq!(format_float(0.00001), "1e-05");
    }

    #[test]
    fn time_print() {
        let t = DateTime::parse_from_rfc3339("2026-01-02T03:04:05Z").unwrap().with_timezone(&Utc);
        assert_eq!(format_go_time(&t), "2026-01-02 03:04:05 +0000 UTC");
    }
}
