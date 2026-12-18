//! Built-in functions (EXPR-17) and methods on time values.

use super::parse::Expr;
use super::{expr_equal, num, type_name, Run, R};
use crate::value::{Type, Value};
use chrono::{DateTime, Datelike, Timelike, Utc};
use std::collections::BTreeMap;

/// Every built-in function name (used by the type checker).
pub const NAMES: &[&str] = &[
    "len",
    "string",
    "int",
    "float",
    "trim",
    "trimPrefix",
    "trimSuffix",
    "upper",
    "lower",
    "split",
    "splitAfter",
    "join",
    "replace",
    "repeat",
    "indexOf",
    "lastIndexOf",
    "hasPrefix",
    "hasSuffix",
    "find",
    "findIndex",
    "findLast",
    "findLastIndex",
    "filter",
    "map",
    "all",
    "any",
    "none",
    "one",
    "count",
    "sum",
    "first",
    "last",
    "keys",
    "values",
    "flatten",
    "uniq",
    "concat",
    "toJSON",
    "fromJSON",
    "toBase64",
    "fromBase64",
    "now",
    "duration",
    "date",
    "abs",
    "max",
    "min",
    "ceil",
    "floor",
    "round",
    "mean",
    "median",
    "toPairs",
    "fromPairs",
    "sort",
    "sortBy",
    "reverse",
    "groupBy",
    "get",
    "type",
    "reduce",
    "timezone",
];

fn n_args(name: &str, args: &[Value], min: usize, max: usize) -> Result<(), String> {
    if args.len() < min {
        return Err(format!("not enough arguments to call {name}"));
    }
    if args.len() > max {
        return Err(format!("too many arguments to call {name}"));
    }
    Ok(())
}

fn s(name: &str, v: &Value) -> Result<String, String> {
    match v {
        Value::Str(s) => Ok(s.clone()),
        other => Err(format!("invalid argument for {name} (type {})", type_name(other))),
    }
}

fn list(name: &str, v: &Value) -> Result<Vec<Value>, String> {
    match v {
        Value::List(l) => Ok(l.items.clone()),
        other => Err(format!("invalid argument for {name} (type {})", type_name(other))),
    }
}

fn pred_bool(run: &mut Run, f: &Expr, x: Value) -> Result<bool, String> {
    match run.apply(f, x)? {
        Value::Bool(b) => Ok(b),
        other => Err(format!("predicate should return boolean (got {})", type_name(&other))),
    }
}

/// `%v` formatting as expr's `string()` (Go `fmt.Sprintf("%v")`).
pub fn to_string(v: &Value) -> String {
    match v {
        Value::Nil | Value::Missing | Value::NilObject(_) => "<nil>".into(),
        other => other.print(),
    }
}

fn flatten_into(out: &mut Vec<Value>, v: &Value) {
    match v {
        Value::List(l) => {
            for x in &l.items {
                flatten_into(out, x);
            }
        }
        other => out.push(other.clone()),
    }
}

fn cmp_values(a: &Value, b: &Value) -> std::cmp::Ordering {
    match (a, b) {
        (Value::Str(x), Value::Str(y)) => x.cmp(y),
        _ => match (num(a), num(b)) {
            (Some(x), Some(y)) => x.partial_cmp(&y).unwrap_or(std::cmp::Ordering::Equal),
            _ => std::cmp::Ordering::Equal,
        },
    }
}

pub(crate) fn call(run: &mut Run, name: &str, args: &[Expr]) -> R {
    // Predicate functions: evaluate the collection, apply the closure.
    if super::parse::PREDICATE_FUNCS.contains(&name) {
        if args.is_empty() {
            return Err(format!("not enough arguments to call {name}"));
        }
        let coll = run.eval(&args[0])?;
        let items = match &coll {
            Value::List(l) => l.items.clone(),
            Value::Nil if matches!(name, "all" | "any" | "none" | "one" | "count" | "filter" | "map") => vec![],
            Value::Map(m) if name == "map" || name == "filter" => m.entries.values().cloned().collect(),
            other => return Err(format!("cannot iterate over {}", type_name(other))),
        };
        let f = args.get(1);
        return match name {
            "all" | "any" | "none" | "one" | "count" | "find" | "findIndex" | "findLast" | "findLastIndex"
            | "filter" => {
                let Some(f) = f else {
                    if name == "count" {
                        // count(list) counts true values
                        return Ok(Value::Int(items.iter().filter(|x| matches!(x, Value::Bool(true))).count() as i64));
                    }
                    return Err(format!("not enough arguments to call {name}"));
                };
                match name {
                    "all" => {
                        for x in items {
                            if !pred_bool(run, f, x)? {
                                return Ok(Value::Bool(false));
                            }
                        }
                        Ok(Value::Bool(true))
                    }
                    "any" => {
                        for x in items {
                            if pred_bool(run, f, x)? {
                                return Ok(Value::Bool(true));
                            }
                        }
                        Ok(Value::Bool(false))
                    }
                    "none" => {
                        for x in items {
                            if pred_bool(run, f, x)? {
                                return Ok(Value::Bool(false));
                            }
                        }
                        Ok(Value::Bool(true))
                    }
                    "one" | "count" => {
                        let mut n = 0;
                        for x in items {
                            if pred_bool(run, f, x)? {
                                n += 1;
                            }
                        }
                        Ok(if name == "one" { Value::Bool(n == 1) } else { Value::Int(n) })
                    }
                    "find" | "findIndex" => {
                        for (i, x) in items.into_iter().enumerate() {
                            if pred_bool(run, f, x.clone())? {
                                return Ok(if name == "find" { x } else { Value::Int(i as i64) });
                            }
                        }
                        Ok(if name == "find" { Value::Nil } else { Value::Int(-1) })
                    }
                    "findLast" | "findLastIndex" => {
                        for (i, x) in items.into_iter().enumerate().rev() {
                            if pred_bool(run, f, x.clone())? {
                                return Ok(if name == "findLast" { x } else { Value::Int(i as i64) });
                            }
                        }
                        Ok(if name == "findLast" { Value::Nil } else { Value::Int(-1) })
                    }
                    _ => {
                        let elem = match &coll {
                            Value::List(l) => l.elem.clone(),
                            _ => Type::Any,
                        };
                        let mut out = Vec::new();
                        for x in items {
                            if pred_bool(run, f, x.clone())? {
                                out.push(x);
                            }
                        }
                        Ok(Value::typed_list(out, elem))
                    }
                }
            }
            "map" => {
                let f = f.ok_or("not enough arguments to call map")?;
                let mut out = Vec::new();
                for x in items {
                    out.push(run.apply(f, x)?);
                }
                Ok(Value::list(out))
            }
            "sum" => {
                let mut vals = Vec::new();
                for x in items {
                    vals.push(match f {
                        Some(f) => run.apply(f, x)?,
                        None => x,
                    });
                }
                let mut ints = true;
                let (mut si, mut sf) = (0i64, 0f64);
                for v in vals {
                    match v {
                        Value::Int(i) => {
                            si += i;
                            sf += i as f64;
                        }
                        Value::Float(x) => {
                            ints = false;
                            sf += x;
                        }
                        other => return Err(format!("invalid argument for sum (type {})", type_name(&other))),
                    }
                }
                Ok(if ints { Value::Int(si) } else { Value::Float(sf) })
            }
            "groupBy" => {
                let f = f.ok_or("not enough arguments to call groupBy")?;
                let mut m: BTreeMap<String, Vec<Value>> = BTreeMap::new();
                for x in items {
                    let k = to_string(&run.apply(f, x.clone())?);
                    m.entry(k).or_default().push(x);
                }
                Ok(Value::map(m.into_iter().map(|(k, v)| (k, Value::list(v))).collect()))
            }
            "sortBy" => {
                let f = f.ok_or("not enough arguments to call sortBy")?;
                let mut keyed = Vec::new();
                for x in items {
                    keyed.push((run.apply(f, x.clone())?, x));
                }
                keyed.sort_by(|a, b| cmp_values(&a.0, &b.0));
                let desc = match args.get(2) {
                    Some(e) => matches!(run.eval(e)?, Value::Str(ref s) if s == "desc"),
                    None => false,
                };
                if desc {
                    keyed.reverse();
                }
                Ok(Value::list(keyed.into_iter().map(|(_, x)| x).collect()))
            }
            "reduce" => {
                let f = f.ok_or("not enough arguments to call reduce")?;
                let mut acc = match args.get(2) {
                    Some(e) => run.eval(e)?,
                    None => items.first().cloned().unwrap_or(Value::Nil),
                };
                let skip = usize::from(args.get(2).is_none());
                for x in items.into_iter().skip(skip) {
                    run.scopes.push(("#acc".into(), acc.clone()));
                    let r = run.apply(f, x);
                    run.scopes.pop();
                    acc = r?;
                }
                Ok(acc)
            }
            _ => Err(format!("unknown function {name}")),
        };
    }
    let mut a = Vec::with_capacity(args.len());
    for x in args {
        a.push(run.eval(x)?);
    }
    call_values(name, &a)
}

fn call_values(name: &str, a: &[Value]) -> R {
    match name {
        "len" => {
            n_args(name, a, 1, 1)?;
            Ok(Value::Int(match &a[0] {
                Value::Str(s) => s.chars().count(),
                Value::List(l) => l.items.len(),
                Value::Map(m) => m.entries.len(),
                other => return Err(format!("invalid argument for len (type {})", type_name(other))),
            } as i64))
        }
        "string" => {
            n_args(name, a, 1, 1)?;
            Ok(Value::Str(to_string(&a[0])))
        }
        "int" => {
            n_args(name, a, 1, 1)?;
            match &a[0] {
                Value::Int(i) => Ok(Value::Int(*i)),
                Value::Float(f) => Ok(Value::Int(*f as i64)),
                Value::Duration(d) => Ok(Value::Int(*d)),
                Value::Str(s) => s
                    .trim()
                    .parse::<i64>()
                    .map(Value::Int)
                    .map_err(|_| format!("strconv.Atoi: parsing {}: invalid syntax", crate::names::go_quote(s))),
                other => Err(format!("invalid operation: int({})", type_name(other))),
            }
        }
        "float" => {
            n_args(name, a, 1, 1)?;
            match &a[0] {
                Value::Int(i) => Ok(Value::Float(*i as f64)),
                Value::Float(f) => Ok(Value::Float(*f)),
                Value::Str(s) => {
                    s.trim().parse::<f64>().map(Value::Float).map_err(|_| {
                        format!("strconv.ParseFloat: parsing {}: invalid syntax", crate::names::go_quote(s))
                    })
                }
                other => Err(format!("invalid operation: float({})", type_name(other))),
            }
        }
        "trim" | "trimPrefix" | "trimSuffix" => {
            n_args(name, a, 1, 2)?;
            let x = s(name, &a[0])?;
            let cut = a.get(1).map(|v| s(name, v)).transpose()?;
            Ok(Value::Str(match (name, cut) {
                ("trim", None) => x.trim().to_string(),
                ("trim", Some(c)) => x.trim_matches(|ch| c.contains(ch)).to_string(),
                ("trimPrefix", None) => x.trim_start().to_string(),
                ("trimPrefix", Some(c)) => x.strip_prefix(c.as_str()).unwrap_or(&x).to_string(),
                ("trimSuffix", None) => x.trim_end().to_string(),
                (_, Some(c)) => x.strip_suffix(c.as_str()).unwrap_or(&x).to_string(),
                _ => unreachable!(),
            }))
        }
        "upper" => {
            n_args(name, a, 1, 1)?;
            Ok(Value::Str(s(name, &a[0])?.to_uppercase()))
        }
        "lower" => {
            n_args(name, a, 1, 1)?;
            Ok(Value::Str(s(name, &a[0])?.to_lowercase()))
        }
        "split" | "splitAfter" => {
            n_args(name, a, 2, 3)?;
            let x = s(name, &a[0])?;
            let sep = s(name, &a[1])?;
            let n = a.get(2).map(super::to_index).transpose()?.unwrap_or(-1);
            let mut parts: Vec<String> = if sep.is_empty() {
                x.chars().map(|c| c.to_string()).collect()
            } else if n < 0 {
                x.split(sep.as_str()).map(String::from).collect()
            } else {
                x.splitn(n as usize, sep.as_str()).map(String::from).collect()
            };
            if name == "splitAfter" && !sep.is_empty() {
                let last = parts.len().saturating_sub(1);
                for (i, p) in parts.iter_mut().enumerate() {
                    if i < last {
                        p.push_str(&sep);
                    }
                }
            }
            Ok(Value::typed_list(parts.into_iter().map(Value::Str).collect(), Type::Str))
        }
        "join" => {
            n_args(name, a, 1, 2)?;
            let items = list(name, &a[0])?;
            let sep = a.get(1).map(|v| s(name, v)).transpose()?.unwrap_or_default();
            let parts: Result<Vec<String>, String> = items.iter().map(|x| s(name, x)).collect();
            Ok(Value::Str(parts?.join(&sep)))
        }
        "replace" => {
            n_args(name, a, 3, 3)?;
            Ok(Value::Str(s(name, &a[0])?.replace(&s(name, &a[1])?, &s(name, &a[2])?)))
        }
        "repeat" => {
            n_args(name, a, 2, 2)?;
            let n = super::to_index(&a[1])?;
            if n < 0 {
                return Err("invalid argument for repeat".into());
            }
            Ok(Value::Str(s(name, &a[0])?.repeat(n as usize)))
        }
        "indexOf" | "lastIndexOf" => {
            n_args(name, a, 2, 2)?;
            let (x, y) = (s(name, &a[0])?, s(name, &a[1])?);
            let pos = if name == "indexOf" { x.find(&y) } else { x.rfind(&y) };
            Ok(Value::Int(pos.map(|p| x[..p].chars().count() as i64).unwrap_or(-1)))
        }
        "hasPrefix" | "hasSuffix" => {
            n_args(name, a, 2, 2)?;
            let (x, y) = (s(name, &a[0])?, s(name, &a[1])?);
            Ok(Value::Bool(if name == "hasPrefix" { x.starts_with(&y) } else { x.ends_with(&y) }))
        }
        "first" | "last" => {
            n_args(name, a, 1, 1)?;
            let items = match &a[0] {
                Value::List(l) => l.items.clone(),
                Value::Nil => return Ok(Value::Nil),
                other => return Err(format!("invalid argument for {name} (type {})", type_name(other))),
            };
            Ok(if name == "first" { items.first() } else { items.last() }.cloned().unwrap_or(Value::Nil))
        }
        "keys" | "values" => {
            n_args(name, a, 1, 1)?;
            match &a[0] {
                Value::Map(m) => Ok(if name == "keys" {
                    Value::typed_list(m.entries.keys().map(|k| Value::Str(k.clone())).collect(), Type::Str)
                } else {
                    Value::list(m.entries.values().cloned().collect())
                }),
                other => Err(format!("invalid argument for {name} (type {})", type_name(other))),
            }
        }
        "flatten" => {
            n_args(name, a, 1, 1)?;
            let mut out = Vec::new();
            for x in list(name, &a[0])? {
                flatten_into(&mut out, &x);
            }
            Ok(Value::list(out))
        }
        "uniq" => {
            n_args(name, a, 1, 1)?;
            let mut out: Vec<Value> = Vec::new();
            for x in list(name, &a[0])? {
                if !out.iter().any(|y| expr_equal(y, &x)) {
                    out.push(x);
                }
            }
            Ok(Value::list(out))
        }
        "concat" => {
            let mut out = Vec::new();
            for x in a {
                out.extend(list(name, x)?);
            }
            Ok(Value::list(out))
        }
        "reverse" => {
            n_args(name, a, 1, 1)?;
            let mut l = list(name, &a[0])?;
            l.reverse();
            Ok(Value::list(l))
        }
        "sort" => {
            n_args(name, a, 1, 2)?;
            let mut l = list(name, &a[0])?;
            l.sort_by(cmp_values);
            if matches!(a.get(1), Some(Value::Str(s)) if s == "desc") {
                l.reverse();
            }
            Ok(Value::list(l))
        }
        "toJSON" => {
            n_args(name, a, 1, 1)?;
            let j = a[0].to_json();
            Ok(Value::Str(crate::template::json_string(&j, true)))
        }
        "fromJSON" => {
            n_args(name, a, 1, 1)?;
            let j: serde_json::Value = serde_json::from_str(&s(name, &a[0])?).map_err(|e| e.to_string())?;
            Ok(crate::value::from_json(&j))
        }
        "toBase64" => {
            use base64::Engine;
            n_args(name, a, 1, 1)?;
            Ok(Value::Str(base64::engine::general_purpose::STANDARD.encode(s(name, &a[0])?)))
        }
        "fromBase64" => {
            use base64::Engine;
            n_args(name, a, 1, 1)?;
            let b = base64::engine::general_purpose::STANDARD.decode(s(name, &a[0])?).map_err(|e| e.to_string())?;
            Ok(Value::Str(String::from_utf8_lossy(&b).into_owned()))
        }
        "now" => {
            n_args(name, a, 0, 0)?;
            Ok(Value::Time(Utc::now()))
        }
        "duration" => {
            n_args(name, a, 1, 1)?;
            crate::duration::parse_go_duration(&s(name, &a[0])?).map(Value::Duration)
        }
        "date" => {
            n_args(name, a, 1, 3)?;
            match &a[0] {
                Value::Time(t) => Ok(Value::Time(*t)),
                Value::Str(x) => {
                    if let Some(t) = crate::time::parse(x) {
                        return Ok(Value::Time(t));
                    }
                    for f in ["%Y-%m-%d %H:%M:%S", "%Y-%m-%dT%H:%M:%S"] {
                        if let Ok(t) = chrono::NaiveDateTime::parse_from_str(x, f) {
                            return Ok(Value::Time(t.and_utc()));
                        }
                    }
                    if let Ok(d) = chrono::NaiveDate::parse_from_str(x, "%Y-%m-%d") {
                        return Ok(Value::Time(d.and_hms_opt(0, 0, 0).unwrap().and_utc()));
                    }
                    Err(format!("cannot parse {x} as date"))
                }
                other => Err(format!("invalid argument for date (type {})", type_name(other))),
            }
        }
        "abs" => {
            n_args(name, a, 1, 1)?;
            match &a[0] {
                Value::Int(i) => Ok(Value::Int(i.abs())),
                Value::Float(f) => Ok(Value::Float(f.abs())),
                other => Err(format!("invalid argument for abs (type {})", type_name(other))),
            }
        }
        "ceil" | "floor" | "round" => {
            n_args(name, a, 1, 1)?;
            let f = num(&a[0]).ok_or_else(|| format!("invalid argument for {name} (type {})", type_name(&a[0])))?;
            Ok(Value::Float(match name {
                "ceil" => f.ceil(),
                "floor" => f.floor(),
                _ => f.round(),
            }))
        }
        "max" | "min" => {
            let items: Vec<Value> = if a.len() == 1 {
                match &a[0] {
                    Value::List(l) => l.items.clone(),
                    x => vec![x.clone()],
                }
            } else {
                a.to_vec()
            };
            if items.is_empty() {
                return Err(format!("not enough arguments to call {name}"));
            }
            let mut best = items[0].clone();
            for x in &items[1..] {
                if num(x).is_none() {
                    return Err(format!("invalid argument for {name} (type {})", type_name(x)));
                }
                let o = cmp_values(x, &best);
                if (name == "max" && o == std::cmp::Ordering::Greater)
                    || (name == "min" && o == std::cmp::Ordering::Less)
                {
                    best = x.clone();
                }
            }
            if num(&best).is_none() {
                return Err(format!("invalid argument for {name} (type {})", type_name(&best)));
            }
            Ok(best)
        }
        "mean" | "median" => {
            n_args(name, a, 1, 1)?;
            let mut v: Vec<f64> = Vec::new();
            for x in list(name, &a[0])? {
                v.push(num(&x).ok_or_else(|| format!("invalid argument for {name}"))?);
            }
            if v.is_empty() {
                return Ok(Value::Float(0.0));
            }
            if name == "mean" {
                return Ok(Value::Float(v.iter().sum::<f64>() / v.len() as f64));
            }
            v.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
            let n = v.len();
            Ok(Value::Float(if n % 2 == 1 { v[n / 2] } else { (v[n / 2 - 1] + v[n / 2]) / 2.0 }))
        }
        "toPairs" => {
            n_args(name, a, 1, 1)?;
            match &a[0] {
                Value::Map(m) => Ok(Value::list(
                    m.entries.iter().map(|(k, v)| Value::list(vec![Value::Str(k.clone()), v.clone()])).collect(),
                )),
                other => Err(format!("invalid argument for toPairs (type {})", type_name(other))),
            }
        }
        "fromPairs" => {
            n_args(name, a, 1, 1)?;
            let mut m = BTreeMap::new();
            for p in list(name, &a[0])? {
                let pair = list(name, &p)?;
                if pair.len() != 2 {
                    return Err("invalid pair".into());
                }
                m.insert(to_string(&pair[0]), pair[1].clone());
            }
            Ok(Value::map(m))
        }
        "get" => {
            n_args(name, a, 2, 2)?;
            match (&a[0], &a[1]) {
                (Value::Map(m), k) => Ok(m.entries.get(&to_string(k)).cloned().unwrap_or(Value::Nil)),
                (Value::List(l), k) => {
                    let mut i = super::to_index(k)?;
                    if i < 0 {
                        i += l.items.len() as i64;
                    }
                    Ok(l.items.get(i as usize).cloned().unwrap_or(Value::Nil))
                }
                (Value::Object(o), Value::Str(k)) => Ok(o.get(k).cloned().unwrap_or(Value::Nil)),
                _ => Ok(Value::Nil),
            }
        }
        "type" => {
            n_args(name, a, 1, 1)?;
            Ok(Value::Str(
                match &a[0] {
                    Value::Nil | Value::Missing | Value::NilObject(_) => "nil",
                    Value::Bool(_) => "bool",
                    Value::Int(_) => "int",
                    Value::Float(_) => "float",
                    Value::Str(_) => "string",
                    Value::List(_) => "array",
                    Value::Map(_) => "map",
                    Value::Time(_) => "time.Time",
                    Value::Duration(_) => "time.Duration",
                    Value::Object(_) => "struct",
                }
                .to_string(),
            ))
        }
        "timezone" => Err("timezone is not supported".into()),
        _ => Err(format!("unknown func {name}")),
    }
}

fn want_t(name: &str, a: &[Value]) -> Result<DateTime<Utc>, String> {
    match a.first() {
        Some(Value::Time(t)) => Ok(*t),
        _ => Err(format!("invalid argument for method {name}")),
    }
}

/// Methods of time and duration values (`now().Unix()`, ...).
pub(crate) fn method(obj: &Value, name: &str, a: &[Value]) -> R {
    match obj {
        Value::Time(t) => Ok(match name {
            "Unix" => Value::Int(t.timestamp()),
            "UnixMilli" => Value::Int(t.timestamp_millis()),
            "UnixMicro" => Value::Int(t.timestamp_micros()),
            "UnixNano" => Value::Int(t.timestamp_nanos_opt().unwrap_or(0)),
            "Year" => Value::Int(t.year() as i64),
            "Month" => Value::Int(t.month() as i64),
            "Day" => Value::Int(t.day() as i64),
            "Hour" => Value::Int(t.hour() as i64),
            "Minute" => Value::Int(t.minute() as i64),
            "Second" => Value::Int(t.second() as i64),
            "Weekday" => Value::Int(t.weekday().num_days_from_sunday() as i64),
            "YearDay" => Value::Int(t.ordinal() as i64),
            "IsZero" => Value::Bool(*t == crate::value::zero_time()),
            "UTC" | "Local" => Value::Time(*t),
            "String" => Value::Str(crate::value::format_go_time(t)),
            "Format" => Value::Str(crate::time::format_k8s(*t)),
            "Add" => match a.first() {
                Some(Value::Duration(d)) => Value::Time(*t + chrono::Duration::nanoseconds(*d)),
                _ => return Err("invalid argument for method Add".into()),
            },
            "Sub" => Value::Duration((*t - want_t(name, a)?).num_nanoseconds().unwrap_or(i64::MAX)),
            "Before" => Value::Bool(*t < want_t(name, a)?),
            "After" => Value::Bool(*t > want_t(name, a)?),
            "Equal" => Value::Bool(*t == want_t(name, a)?),
            _ => return Err(format!("type time.Time has no method {name}")),
        }),
        Value::Duration(d) => Ok(match name {
            "Seconds" => Value::Float(*d as f64 / 1e9),
            "Minutes" => Value::Float(*d as f64 / 6e10),
            "Hours" => Value::Float(*d as f64 / 3.6e12),
            "Milliseconds" => Value::Int(d / 1_000_000),
            "Microseconds" => Value::Int(d / 1_000),
            "Nanoseconds" => Value::Int(*d),
            "String" => Value::Str(crate::duration::format_go_duration(*d)),
            "Abs" => Value::Duration(d.abs()),
            _ => return Err(format!("type time.Duration has no method {name}")),
        }),
        Value::Nil | Value::Missing | Value::NilObject(_) => Err(format!("cannot call method {name} on <nil>")),
        other => Err(format!("type {} has no method {name}", type_name(other))),
    }
}
