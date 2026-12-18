//! Built-in functions (TPL-1) and the slim-sprig generic function set (TPL-9).

use super::{err, ExecError};
use crate::names::go_quote;
use crate::value::{values_equal, Type, Value};
use base64::Engine;
use sha2::Digest;
use std::collections::BTreeMap;

type R = Result<Value, ExecError>;

const NAMES: &[&str] = &[
    // text/template built-ins
    "not",
    "eq",
    "ne",
    "lt",
    "le",
    "gt",
    "ge",
    "len",
    "index",
    "slice",
    "print",
    "printf",
    "println",
    "html",
    "js",
    "urlquery",
    "call",
    // sprig (subset of the generic map) + urlQueryEscape
    "trunc",
    "trimSuffix",
    "trimPrefix",
    "trimAll",
    "trim",
    "replace",
    "urlQueryEscape",
    "upper",
    "lower",
    "title",
    "untitle",
    "contains",
    "hasPrefix",
    "hasSuffix",
    "default",
    "empty",
    "coalesce",
    "ternary",
    "quote",
    "squote",
    "join",
    "toJson",
    "toPrettyJson",
    "toRawJson",
    "fromJson",
    "list",
    "dict",
    "split",
    "splitList",
    "splitn",
    "b64enc",
    "b64dec",
    "sha256sum",
    "sha1sum",
    "adler32sum",
    "now",
    "date",
    "has",
    "hasKey",
    "get",
    "set",
    "unset",
    "keys",
    "values",
    "pluck",
    "toString",
    "toStrings",
    "int",
    "int64",
    "float64",
    "atoi",
    "add",
    "add1",
    "sub",
    "mul",
    "div",
    "mod",
    "max",
    "min",
    "repeat",
    "substr",
    "nospace",
    "indent",
    "nindent",
    "first",
    "last",
    "rest",
    "initial",
    "append",
    "prepend",
    "concat",
    "uniq",
    "without",
    "reverse",
    "compact",
    "regexMatch",
    "regexFind",
    "regexFindAll",
    "regexReplaceAll",
    "regexReplaceAllLiteral",
    "regexSplit",
    "kindOf",
    "kindIs",
    "typeOf",
    "deepEqual",
    "abbrev",
    "abbrevboth",
    "wrap",
    "cat",
    "squote",
    "until",
    "untilStep",
    "seq",
    "toDate",
    "unixEpoch",
    "dateInZone",
    "date_in_zone",
    "duration",
    "durationRound",
    "fail",
    "base",
    "dir",
    "clean",
    "ext",
    "isAbs",
    "sortAlpha",
    "plural",
    "snakecase",
    "camelcase",
    "kebabcase",
    "swapcase",
    "shuffle",
    "randAlpha",
    "randNumeric",
    "randAlphaNum",
    "randAscii",
    "uuidv4",
    "merge",
    "mergeOverwrite",
    "pick",
    "omit",
    "dig",
    "mustToJson",
    "mustFromJson",
    "biggest",
    "floor",
    "ceil",
    "round",
    "htmlDate",
    "htmlDateInZone",
    "ago",
    "toDecimal",
    "trimall",
    "upper",
    "chunk",
    "mustAppend",
    "mustPrepend",
    "mustFirst",
    "mustLast",
    "mustRest",
    "mustInitial",
    "mustReverse",
    "mustUniq",
    "mustWithout",
    "mustHas",
    "mustCompact",
    "mustSlice",
    "mustChunk",
    "mustRegexMatch",
    "mustRegexFind",
    "mustRegexFindAll",
    "mustRegexReplaceAll",
    "mustRegexReplaceAllLiteral",
    "mustRegexSplit",
    "mustDateModify",
    "dateModify",
    "urlParse",
    "urlJoin",
    "semver",
    "semverCompare",
];

pub fn exists(name: &str) -> bool {
    NAMES.contains(&name)
}

fn want(name: &str, args: &[Value], n: usize) -> Result<(), ExecError> {
    if args.len() != n {
        return err(format!("wrong number of args for {name}: want {n} got {}", args.len()));
    }
    Ok(())
}

fn s_arg(v: &Value) -> Result<String, ExecError> {
    match v {
        Value::Str(s) => Ok(s.clone()),
        Value::Missing | Value::Nil => err("invalid value; expected string"),
        other => err(format!("wrong type for value; expected string; got {}", other.go_type())),
    }
}

fn i_arg(v: &Value) -> Result<i64, ExecError> {
    match v {
        Value::Int(i) => Ok(*i),
        Value::Missing | Value::Nil => err("invalid value; expected int"),
        other => err(format!("wrong type for value; expected int; got {}", other.go_type())),
    }
}

/// sprig `strval`.
pub fn strval(v: &Value) -> String {
    match v {
        Value::Str(s) => s.clone(),
        Value::Nil | Value::Missing => "<nil>".into(),
        other => other.print(),
    }
}

/// sprig `toInt64` (lenient numeric conversion).
fn to_i64(v: &Value) -> i64 {
    match v {
        Value::Int(i) => *i,
        Value::Float(f) => *f as i64,
        Value::Bool(b) => *b as i64,
        Value::Str(s) => s.trim().parse::<i64>().or_else(|_| s.trim().parse::<f64>().map(|f| f as i64)).unwrap_or(0),
        _ => 0,
    }
}

fn to_f64(v: &Value) -> f64 {
    match v {
        Value::Int(i) => *i as f64,
        Value::Float(f) => *f,
        Value::Bool(b) => *b as i64 as f64,
        Value::Str(s) => s.trim().parse::<f64>().unwrap_or(0.0),
        _ => 0.0,
    }
}

fn items(v: &Value) -> Result<Vec<Value>, ExecError> {
    match v {
        Value::List(l) => Ok(l.items.clone()),
        Value::Nil | Value::Missing => Ok(vec![]),
        other => err(format!("cannot use {} as a list", other.go_type())),
    }
}

fn str_list(v: &[String]) -> Value {
    Value::typed_list(v.iter().map(|s| Value::Str(s.clone())).collect(), Type::Str)
}

/// sprig `strslice`.
fn strslice(v: &Value) -> Vec<String> {
    match v {
        Value::List(l) => l.items.iter().filter(|x| !matches!(x, Value::Nil | Value::Missing)).map(strval).collect(),
        Value::Nil | Value::Missing => vec![],
        other => vec![strval(other)],
    }
}

/// Go's `url.QueryEscape`.
pub fn query_escape(s: &str) -> String {
    let mut out = String::new();
    for &b in s.as_bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => out.push(b as char),
            b' ' => out.push('+'),
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
}

/// Go's `json.Marshal` escaping of `<`, `>`, `&`, U+2028, U+2029.
pub fn go_json(v: &serde_json::Value, pretty: bool, escape_html: bool) -> String {
    let s = if pretty {
        serde_json::to_string_pretty(v).unwrap_or_default()
    } else {
        serde_json::to_string(v).unwrap_or_default()
    };
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '<' if escape_html => out.push_str("\\u003c"),
            '>' if escape_html => out.push_str("\\u003e"),
            '&' if escape_html => out.push_str("\\u0026"),
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            c => out.push(c),
        }
    }
    out
}

fn html_escape(s: &str) -> String {
    let mut o = String::new();
    for c in s.chars() {
        match c {
            '<' => o.push_str("&lt;"),
            '>' => o.push_str("&gt;"),
            '&' => o.push_str("&amp;"),
            '\'' => o.push_str("&#39;"),
            '"' => o.push_str("&#34;"),
            '\0' => o.push('\u{FFFD}'),
            c => o.push(c),
        }
    }
    o
}

fn js_escape(s: &str) -> String {
    let mut o = String::new();
    for c in s.chars() {
        match c {
            '\\' => o.push_str("\\\\"),
            '\'' => o.push_str("\\'"),
            '"' => o.push_str("\\\""),
            '<' => o.push_str("\\u003C"),
            '>' => o.push_str("\\u003E"),
            '&' => o.push_str("\\u0026"),
            '=' => o.push_str("\\u003D"),
            '\n' => o.push_str("\\n"),
            '\r' => o.push_str("\\r"),
            '\t' => o.push_str("\\t"),
            c if (c as u32) < 0x20 => o.push_str(&format!("\\u{:04X}", c as u32)),
            c => o.push(c),
        }
    }
    o
}

/// Go `fmt.Sprint` of operands (spaces between operands when neither is a string).
pub fn sprint(args: &[Value]) -> String {
    let mut out = String::new();
    for (i, a) in args.iter().enumerate() {
        if i > 0 && !matches!(a, Value::Str(_)) && !matches!(args[i - 1], Value::Str(_)) {
            out.push(' ');
        }
        out.push_str(&fmt_v(a));
    }
    out
}

/// `%v` inside fmt functions (nil prints `<nil>`).
fn fmt_v(v: &Value) -> String {
    match v {
        Value::Nil | Value::Missing => "<nil>".into(),
        other => other.print(),
    }
}

/// Go `fmt.Sprintf` for the common verbs.
pub fn sprintf(format: &str, args: &[Value]) -> String {
    let mut out = String::new();
    let mut it = format.chars().peekable();
    let mut ai = 0;
    while let Some(c) = it.next() {
        if c != '%' {
            out.push(c);
            continue;
        }
        // flags
        let mut flags = String::new();
        while let Some(&f) = it.peek() {
            if "+-# 0".contains(f) {
                flags.push(f);
                it.next();
            } else {
                break;
            }
        }
        let mut width = String::new();
        while let Some(&d) = it.peek() {
            if d.is_ascii_digit() {
                width.push(d);
                it.next();
            } else {
                break;
            }
        }
        let mut prec: Option<usize> = None;
        if it.peek() == Some(&'.') {
            it.next();
            let mut p = String::new();
            while let Some(&d) = it.peek() {
                if d.is_ascii_digit() {
                    p.push(d);
                    it.next();
                } else {
                    break;
                }
            }
            prec = Some(p.parse().unwrap_or(0));
        }
        let Some(verb) = it.next() else {
            out.push_str("%!(NOVERB)");
            break;
        };
        if verb == '%' {
            out.push('%');
            continue;
        }
        if ai >= args.len() {
            out.push_str(&format!("%!{verb}(MISSING)"));
            continue;
        }
        let a = &args[ai];
        ai += 1;
        let s = match (verb, a) {
            ('v', _) => fmt_v(a),
            ('s', Value::Str(s)) => s.clone(),
            ('s', Value::Nil | Value::Missing) => "%!s(<nil>)".into(),
            ('s', Value::Int(_) | Value::Float(_) | Value::Bool(_)) => format!("%!s({}={})", a.go_type(), a.print()),
            ('s', _) => a.print(),
            ('d', Value::Int(i)) => {
                if flags.contains('+') && *i >= 0 {
                    format!("+{i}")
                } else {
                    i.to_string()
                }
            }
            ('d', _) => format!("%!d({}={})", a.go_type(), fmt_v(a)),
            ('q', Value::Str(s)) => go_quote(s),
            ('q', Value::Int(i)) => format!("'{}'", char::from_u32(*i as u32).unwrap_or('\u{FFFD}')),
            ('q', _) => format!("%!q({}={})", a.go_type(), fmt_v(a)),
            ('t', Value::Bool(b)) => b.to_string(),
            ('x', Value::Int(i)) => format!("{i:x}"),
            ('X', Value::Int(i)) => format!("{i:X}"),
            ('x', Value::Str(s)) => s.bytes().map(|b| format!("{b:02x}")).collect(),
            ('X', Value::Str(s)) => s.bytes().map(|b| format!("{b:02X}")).collect(),
            ('f' | 'F', Value::Float(_) | Value::Int(_)) => format!("{:.*}", prec.unwrap_or(6), to_f64(a)),
            ('e', Value::Float(_) | Value::Int(_)) => {
                let s = format!("{:.*e}", prec.unwrap_or(6), to_f64(a));
                fix_exp(&s)
            }
            ('g', Value::Float(f)) => crate::value::format_float(*f),
            ('c', Value::Int(i)) => char::from_u32(*i as u32).map(|c| c.to_string()).unwrap_or_default(),
            ('T', _) => a.go_type(),
            _ => format!("%!{verb}({}={})", a.go_type(), fmt_v(a)),
        };
        let w: usize = width.parse().unwrap_or(0);
        if s.chars().count() < w {
            let pad = w - s.chars().count();
            if flags.contains('-') {
                out.push_str(&s);
                out.push_str(&" ".repeat(pad));
            } else if flags.contains('0') && matches!(verb, 'd' | 'f' | 'x' | 'X' | 'e') {
                let (sign, digits) =
                    if s.starts_with('-') || s.starts_with('+') { s.split_at(1) } else { ("", s.as_str()) };
                out.push_str(sign);
                out.push_str(&"0".repeat(pad));
                out.push_str(digits);
            } else {
                out.push_str(&" ".repeat(pad));
                out.push_str(&s);
            }
        } else {
            out.push_str(&s);
        }
    }
    if ai < args.len() {
        out.push_str("%!(EXTRA ");
        let extra: Vec<String> = args[ai..].iter().map(|a| format!("{}={}", a.go_type(), fmt_v(a))).collect();
        out.push_str(&extra.join(", "));
        out.push(')');
    }
    out
}

fn fix_exp(s: &str) -> String {
    // Rust: 1.500000e2 -> Go: 1.500000e+02
    match s.split_once('e') {
        Some((m, e)) => {
            let n: i32 = e.parse().unwrap_or(0);
            format!("{m}e{}{:02}", if n < 0 { '-' } else { '+' }, n.abs())
        }
        None => s.to_string(),
    }
}

#[derive(PartialEq, Eq, Clone, Copy, Debug)]
enum Basic {
    Bool,
    Int,
    Float,
    Str,
    Nil,
    Other,
}

fn basic(v: &Value) -> Basic {
    match v {
        Value::Bool(_) => Basic::Bool,
        Value::Int(_) => Basic::Int,
        Value::Float(_) => Basic::Float,
        Value::Str(_) => Basic::Str,
        Value::Nil | Value::Missing | Value::NilObject(_) => Basic::Nil,
        _ => Basic::Other,
    }
}

fn eq2(a: &Value, b: &Value) -> Result<bool, ExecError> {
    let (ka, kb) = (basic(a), basic(b));
    if ka != kb {
        if ka == Basic::Nil || kb == Basic::Nil {
            return Ok(false);
        }
        return err("incompatible types for comparison");
    }
    Ok(match ka {
        Basic::Other => values_equal(a, b),
        _ => values_equal(a, b),
    })
}

fn cmp2(a: &Value, b: &Value) -> Result<std::cmp::Ordering, ExecError> {
    use std::cmp::Ordering;
    let (ka, kb) = (basic(a), basic(b));
    if ka != kb {
        return err("incompatible types for comparison");
    }
    match (a, b) {
        (Value::Int(x), Value::Int(y)) => Ok(x.cmp(y)),
        (Value::Float(x), Value::Float(y)) => Ok(x.partial_cmp(y).unwrap_or(Ordering::Equal)),
        (Value::Str(x), Value::Str(y)) => Ok(x.cmp(y)),
        _ => err("invalid type for comparison"),
    }
}

fn length(v: &Value) -> Result<usize, ExecError> {
    match v {
        Value::Str(s) => Ok(s.len()),
        Value::List(l) => Ok(l.items.len()),
        Value::Map(m) => Ok(m.entries.len()),
        Value::Nil | Value::Missing => err("len of nil pointer"),
        other => err(format!("len of type {}", other.go_type())),
    }
}

fn index1(v: &Value, k: &Value) -> R {
    match v {
        Value::List(l) => {
            let i = match k {
                Value::Int(i) => *i,
                _ => return err(format!("cannot index slice/array with type {}", k.go_type())),
            };
            if i < 0 || i as usize >= l.items.len() {
                return err(format!("error calling index: index out of range: {i}"));
            }
            Ok(l.items[i as usize].clone())
        }
        Value::Str(s) => {
            let i = to_i64(k);
            if i < 0 || i as usize >= s.len() {
                return err(format!("error calling index: index out of range: {i}"));
            }
            Ok(Value::Int(s.as_bytes()[i as usize] as i64))
        }
        Value::Map(m) => {
            let key = match k {
                Value::Str(s) => s.clone(),
                other => return err(format!("value has type {}; should be string", other.go_type())),
            };
            Ok(m.entries.get(&key).cloned().unwrap_or_else(|| m.elem.zero()))
        }
        Value::Nil | Value::Missing | Value::NilObject(_) => err("error calling index: index of untyped nil"),
        other => err(format!("error calling index: can't index item of type {}", other.go_type())),
    }
}

fn dict_from(args: &[Value]) -> Value {
    let mut m = BTreeMap::new();
    let mut i = 0;
    while i < args.len() {
        let k = strval(&args[i]);
        let v = args.get(i + 1).cloned().unwrap_or(Value::Str(String::new()));
        m.insert(k, v);
        i += 2;
    }
    Value::map(m)
}

fn regex(p: &str) -> Result<regex::Regex, ExecError> {
    regex::Regex::new(p).map_err(|e| ExecError(format!("error parsing regexp: {e}")))
}

fn sha_hex<D: Digest>(s: &str) -> String {
    let mut h = D::new();
    h.update(s.as_bytes());
    h.finalize().iter().map(|b| format!("{b:02x}")).collect()
}

fn title(s: &str) -> String {
    let mut out = String::new();
    let mut prev_letter = false;
    for c in s.chars() {
        if !prev_letter && c.is_alphabetic() {
            out.extend(c.to_uppercase());
        } else {
            out.push(c);
        }
        prev_letter = c.is_alphanumeric() || c == '_' || c == '\'';
    }
    out
}

fn kind_of(v: &Value) -> &'static str {
    match v {
        Value::Str(_) => "string",
        Value::Int(_) => "int",
        Value::Float(_) => "float64",
        Value::Bool(_) => "bool",
        Value::List(_) => "slice",
        Value::Map(_) => "map",
        Value::Object(_) | Value::Time(_) => "struct",
        Value::NilObject(_) => "ptr",
        Value::Duration(_) => "int64",
        Value::Nil | Value::Missing => "invalid",
    }
}

fn to_time(v: &Value) -> chrono::DateTime<chrono::Utc> {
    match v {
        Value::Time(t) => *t,
        Value::Int(i) => chrono::DateTime::from_timestamp(*i, 0).unwrap_or_default(),
        Value::Float(f) => chrono::DateTime::from_timestamp(*f as i64, 0).unwrap_or_default(),
        _ => chrono::Utc::now(),
    }
}

/// Go reference-layout date formatting (subset).
fn go_date(layout: &str, t: chrono::DateTime<chrono::Utc>) -> String {
    let table = [
        ("2006", "%Y"),
        ("January", "%B"),
        ("Jan", "%b"),
        ("Monday", "%A"),
        ("Mon", "%a"),
        ("MST", "UTC"),
        ("-0700", "%z"),
        ("-07:00", "%:z"),
        ("Z07:00", "Z"),
        ("01", "%m"),
        ("02", "%d"),
        ("15", "%H"),
        ("03", "%I"),
        ("04", "%M"),
        ("05", "%S"),
        ("06", "%y"),
        ("PM", "%p"),
        ("_2", "%e"),
        (".000000000", "%.9f"),
        (".000000", "%.6f"),
        (".000", "%.3f"),
    ];
    let mut fmtstr = String::new();
    let mut rest = layout;
    'outer: while !rest.is_empty() {
        for (go, cf) in table.iter() {
            if let Some(r) = rest.strip_prefix(go) {
                fmtstr.push_str(cf);
                rest = r;
                continue 'outer;
            }
        }
        let c = rest.chars().next().unwrap();
        if c == '%' {
            fmtstr.push_str("%%");
        } else {
            fmtstr.push(c);
        }
        rest = &rest[c.len_utf8()..];
    }
    t.format(&fmtstr).to_string()
}

pub fn call(name: &str, a: Vec<Value>) -> R {
    match name {
        "not" => {
            want(name, &a, 1)?;
            Ok(Value::Bool(!a[0].truthy()))
        }
        "eq" => {
            if a.len() < 2 {
                return err("missing argument for comparison");
            }
            for b in &a[1..] {
                if eq2(&a[0], b)? {
                    return Ok(Value::Bool(true));
                }
            }
            Ok(Value::Bool(false))
        }
        "ne" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(!eq2(&a[0], &a[1])?))
        }
        "lt" | "le" | "gt" | "ge" => {
            want(name, &a, 2)?;
            use std::cmp::Ordering::*;
            let o = cmp2(&a[0], &a[1])?;
            Ok(Value::Bool(match name {
                "lt" => o == Less,
                "le" => o != Greater,
                "gt" => o == Greater,
                _ => o != Less,
            }))
        }
        "len" => {
            want(name, &a, 1)?;
            Ok(Value::Int(length(&a[0])? as i64))
        }
        "index" => {
            if a.is_empty() {
                return err("wrong number of args for index: want at least 1 got 0");
            }
            let mut v = a[0].clone();
            for k in &a[1..] {
                v = index1(&v, k)?;
            }
            Ok(v)
        }
        "slice" | "mustSlice" => {
            if a.is_empty() {
                return err("wrong number of args for slice");
            }
            let n = match &a[0] {
                Value::Str(s) => s.len(),
                Value::List(l) => l.items.len(),
                other => return err(format!("can't slice item of type {}", other.go_type())),
            };
            let i = a.get(1).map(i_arg).transpose()?.unwrap_or(0);
            let j = a.get(2).map(i_arg).transpose()?.unwrap_or(n as i64);
            if i < 0 || j < i || j as usize > n {
                return err(format!("error calling slice: index out of range: {}", if i < 0 { i } else { j }));
            }
            match &a[0] {
                Value::Str(s) => {
                    Ok(Value::Str(String::from_utf8_lossy(&s.as_bytes()[i as usize..j as usize]).into_owned()))
                }
                Value::List(l) => Ok(Value::typed_list(l.items[i as usize..j as usize].to_vec(), l.elem.clone())),
                _ => unreachable!(),
            }
        }
        "print" => Ok(Value::Str(sprint(&a))),
        "println" => {
            let s: Vec<String> = a.iter().map(fmt_v).collect();
            Ok(Value::Str(s.join(" ") + "\n"))
        }
        "printf" => {
            if a.is_empty() {
                return err("wrong number of args for printf: want at least 1 got 0");
            }
            let f = s_arg(&a[0])?;
            Ok(Value::Str(sprintf(&f, &a[1..])))
        }
        "html" => Ok(Value::Str(html_escape(&sprint(&a)))),
        "js" => Ok(Value::Str(js_escape(&sprint(&a)))),
        "urlquery" => Ok(Value::Str(query_escape(&sprint(&a)))),
        "call" => err("call is not supported"),
        "urlQueryEscape" => {
            want(name, &a, 1)?;
            Ok(Value::Str(query_escape(&s_arg(&a[0])?)))
        }
        "trunc" => {
            want(name, &a, 2)?;
            let c = i_arg(&a[0])?;
            let s = s_arg(&a[1])?;
            let b = s.as_bytes();
            let n = b.len() as i64;
            let r = if c < 0 && n + c > 0 {
                &b[(n + c) as usize..]
            } else if c >= 0 && n > c {
                &b[..c as usize]
            } else {
                b
            };
            Ok(Value::Str(String::from_utf8_lossy(r).into_owned()))
        }
        "trimSuffix" => {
            want(name, &a, 2)?;
            let (suf, s) = (s_arg(&a[0])?, s_arg(&a[1])?);
            Ok(Value::Str(s.strip_suffix(suf.as_str()).unwrap_or(&s).to_string()))
        }
        "trimPrefix" => {
            want(name, &a, 2)?;
            let (pre, s) = (s_arg(&a[0])?, s_arg(&a[1])?);
            Ok(Value::Str(s.strip_prefix(pre.as_str()).unwrap_or(&s).to_string()))
        }
        "trimAll" | "trimall" => {
            want(name, &a, 2)?;
            let (cut, s) = (s_arg(&a[0])?, s_arg(&a[1])?);
            Ok(Value::Str(s.trim_matches(|c| cut.contains(c)).to_string()))
        }
        "trim" => {
            want(name, &a, 1)?;
            Ok(Value::Str(s_arg(&a[0])?.trim().to_string()))
        }
        "nospace" => {
            want(name, &a, 1)?;
            Ok(Value::Str(s_arg(&a[0])?.chars().filter(|c| !c.is_whitespace()).collect()))
        }
        "replace" => {
            want(name, &a, 3)?;
            let (old, new, s) = (s_arg(&a[0])?, s_arg(&a[1])?, s_arg(&a[2])?);
            if old.is_empty() {
                // Go strings.Replace with empty old inserts `new` between every rune.
                let mut out = new.clone();
                for c in s.chars() {
                    out.push(c);
                    out.push_str(&new);
                }
                return Ok(Value::Str(out));
            }
            Ok(Value::Str(s.replace(&old, &new)))
        }
        "upper" => {
            want(name, &a, 1)?;
            Ok(Value::Str(s_arg(&a[0])?.to_uppercase()))
        }
        "lower" => {
            want(name, &a, 1)?;
            Ok(Value::Str(s_arg(&a[0])?.to_lowercase()))
        }
        "title" => {
            want(name, &a, 1)?;
            Ok(Value::Str(title(&s_arg(&a[0])?)))
        }
        "untitle" => {
            want(name, &a, 1)?;
            let s = s_arg(&a[0])?;
            let mut out = String::new();
            let mut prev = false;
            for c in s.chars() {
                if !prev && c.is_alphabetic() {
                    out.extend(c.to_lowercase());
                } else {
                    out.push(c);
                }
                prev = c.is_alphanumeric();
            }
            Ok(Value::Str(out))
        }
        "swapcase" => {
            want(name, &a, 1)?;
            Ok(Value::Str(
                s_arg(&a[0])?
                    .chars()
                    .map(|c| {
                        if c.is_uppercase() {
                            c.to_lowercase().next().unwrap()
                        } else {
                            c.to_uppercase().next().unwrap()
                        }
                    })
                    .collect(),
            ))
        }
        "snakecase" | "kebabcase" | "camelcase" => {
            want(name, &a, 1)?;
            let s = s_arg(&a[0])?;
            let words: Vec<String> = split_words(&s);
            Ok(Value::Str(match name {
                "snakecase" => words.iter().map(|w| w.to_lowercase()).collect::<Vec<_>>().join("_"),
                "kebabcase" => words.iter().map(|w| w.to_lowercase()).collect::<Vec<_>>().join("-"),
                _ => words.iter().map(|w| title(&w.to_lowercase())).collect::<String>(),
            }))
        }
        "contains" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(s_arg(&a[1])?.contains(&s_arg(&a[0])?)))
        }
        "hasPrefix" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(s_arg(&a[1])?.starts_with(&s_arg(&a[0])?)))
        }
        "hasSuffix" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(s_arg(&a[1])?.ends_with(&s_arg(&a[0])?)))
        }
        "repeat" => {
            want(name, &a, 2)?;
            Ok(Value::Str(s_arg(&a[1])?.repeat(i_arg(&a[0])?.max(0) as usize)))
        }
        "substr" => {
            want(name, &a, 3)?;
            let (st, en, s) = (i_arg(&a[0])?, i_arg(&a[1])?, s_arg(&a[2])?);
            let b = s.as_bytes();
            let n = b.len() as i64;
            let r = if st < 0 {
                &b[..en.clamp(0, n) as usize]
            } else if en < 0 || en > n {
                &b[st.min(n) as usize..]
            } else {
                &b[st.min(en) as usize..en as usize]
            };
            Ok(Value::Str(String::from_utf8_lossy(r).into_owned()))
        }
        "indent" | "nindent" => {
            want(name, &a, 2)?;
            let n = i_arg(&a[0])?.max(0) as usize;
            let s = s_arg(&a[1])?;
            let pad = " ".repeat(n);
            let body = format!("{pad}{}", s.replace('\n', &format!("\n{pad}")));
            Ok(Value::Str(if name == "nindent" { format!("\n{body}") } else { body }))
        }
        "abbrev" => {
            want(name, &a, 2)?;
            let w = i_arg(&a[0])?;
            let s = s_arg(&a[1])?;
            if w < 4 || s.chars().count() as i64 <= w {
                return Ok(Value::Str(s));
            }
            Ok(Value::Str(s.chars().take((w - 3) as usize).collect::<String>() + "..."))
        }
        "wrap" | "abbrevboth" => err(format!("{name} is not supported")),
        "cat" => {
            let parts: Vec<String> = a.iter().filter(|v| !v.is_nil()).map(strval).collect();
            Ok(Value::Str(parts.join(" ")))
        }
        "plural" => {
            want(name, &a, 3)?;
            Ok(if i_arg(&a[2])? == 1 { a[0].clone() } else { a[1].clone() })
        }
        "default" => {
            if a.is_empty() {
                return err("wrong number of args for default: want at least 1 got 0");
            }
            if a.len() == 1 {
                return Ok(a[0].clone());
            }
            Ok(if a[1].truthy() { a[1].clone() } else { a[0].clone() })
        }
        "empty" => {
            want(name, &a, 1)?;
            Ok(Value::Bool(!a[0].truthy()))
        }
        "coalesce" => Ok(a.iter().find(|v| v.truthy()).cloned().unwrap_or(Value::Nil)),
        "ternary" => {
            want(name, &a, 3)?;
            Ok(if a[2].truthy() { a[0].clone() } else { a[1].clone() })
        }
        "quote" => {
            let parts: Vec<String> =
                a.iter().filter(|v| !matches!(v, Value::Nil | Value::Missing)).map(|v| go_quote(&strval(v))).collect();
            Ok(Value::Str(parts.join(" ")))
        }
        "squote" => {
            let parts: Vec<String> = a
                .iter()
                .filter(|v| !matches!(v, Value::Nil | Value::Missing))
                .map(|v| format!("'{}'", strval(v)))
                .collect();
            Ok(Value::Str(parts.join(" ")))
        }
        "join" => {
            want(name, &a, 2)?;
            let sep = s_arg(&a[0])?;
            Ok(Value::Str(strslice(&a[1]).join(&sep)))
        }
        "toJson" | "mustToJson" | "toPrettyJson" | "toRawJson" => {
            want(name, &a, 1)?;
            let j = a[0].to_json();
            Ok(Value::Str(go_json(&j, name == "toPrettyJson", name != "toRawJson")))
        }
        "fromJson" | "mustFromJson" => {
            want(name, &a, 1)?;
            match serde_json::from_str::<serde_json::Value>(&s_arg(&a[0])?) {
                Ok(j) => Ok(crate::value::from_json(&j)),
                Err(e) if name == "mustFromJson" => err(e.to_string()),
                Err(_) => Ok(Value::map(BTreeMap::new())),
            }
        }
        "list" => Ok(Value::list(a)),
        "dict" => Ok(dict_from(&a)),
        "split" => {
            want(name, &a, 2)?;
            let (sep, s) = (s_arg(&a[0])?, s_arg(&a[1])?);
            let parts = go_split(&s, &sep);
            Ok(Value::typed_map(
                parts.into_iter().enumerate().map(|(i, p)| (format!("_{i}"), Value::Str(p))).collect(),
                Type::Str,
            ))
        }
        "splitList" => {
            want(name, &a, 2)?;
            let (sep, s) = (s_arg(&a[0])?, s_arg(&a[1])?);
            Ok(str_list(&go_split(&s, &sep)))
        }
        "splitn" => {
            want(name, &a, 3)?;
            let (sep, n, s) = (s_arg(&a[0])?, i_arg(&a[1])?, s_arg(&a[2])?);
            let parts: Vec<String> =
                if n < 0 { go_split(&s, &sep) } else { s.splitn(n as usize, &sep).map(String::from).collect() };
            Ok(Value::typed_map(
                parts.into_iter().enumerate().map(|(i, p)| (format!("_{i}"), Value::Str(p))).collect(),
                Type::Str,
            ))
        }
        "b64enc" => {
            want(name, &a, 1)?;
            Ok(Value::Str(base64::engine::general_purpose::STANDARD.encode(s_arg(&a[0])?.as_bytes())))
        }
        "b64dec" => {
            want(name, &a, 1)?;
            Ok(Value::Str(match base64::engine::general_purpose::STANDARD.decode(s_arg(&a[0])?.as_bytes()) {
                Ok(b) => String::from_utf8_lossy(&b).into_owned(),
                Err(e) => e.to_string(),
            }))
        }
        "sha256sum" => {
            want(name, &a, 1)?;
            Ok(Value::Str(sha_hex::<sha2::Sha256>(&s_arg(&a[0])?)))
        }
        "sha1sum" | "adler32sum" => err(format!("{name} is not supported")),
        "now" => Ok(Value::Time(chrono::Utc::now())),
        "unixEpoch" => {
            want(name, &a, 1)?;
            Ok(Value::Str(to_time(&a[0]).timestamp().to_string()))
        }
        "date" | "dateInZone" | "date_in_zone" | "htmlDate" | "htmlDateInZone" => {
            let (layout, t) = match name {
                "date" => {
                    want(name, &a, 2)?;
                    (s_arg(&a[0])?, to_time(&a[1]))
                }
                "htmlDate" => {
                    want(name, &a, 1)?;
                    ("2006-01-02".to_string(), to_time(&a[0]))
                }
                "htmlDateInZone" => {
                    want(name, &a, 2)?;
                    ("2006-01-02".to_string(), to_time(&a[0]))
                }
                _ => {
                    want(name, &a, 3)?;
                    (s_arg(&a[0])?, to_time(&a[1]))
                }
            };
            Ok(Value::Str(go_date(&layout, t)))
        }
        "toDate" => {
            want(name, &a, 2)?;
            let s = s_arg(&a[1])?;
            Ok(crate::time::parse(&s).map(Value::Time).unwrap_or(Value::Time(crate::value::zero_time())))
        }
        "duration" => {
            want(name, &a, 1)?;
            let secs = to_i64(&a[0]);
            Ok(Value::Str(crate::duration::format_go_duration(secs.saturating_mul(1_000_000_000))))
        }
        "ago" | "durationRound" | "dateModify" | "mustDateModify" => err(format!("{name} is not supported")),
        "has" | "mustHas" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(items(&a[1])?.iter().any(|x| values_equal(x, &a[0]))))
        }
        "hasKey" => {
            want(name, &a, 2)?;
            let k = s_arg(&a[1])?;
            match &a[0] {
                Value::Map(m) => Ok(Value::Bool(m.entries.contains_key(&k))),
                _ => Ok(Value::Bool(false)),
            }
        }
        "get" => {
            want(name, &a, 2)?;
            let k = s_arg(&a[1])?;
            match &a[0] {
                Value::Map(m) => Ok(m.entries.get(&k).cloned().unwrap_or(Value::Str(String::new()))),
                _ => Ok(Value::Str(String::new())),
            }
        }
        "set" | "unset" => {
            let k = s_arg(a.get(1).unwrap_or(&Value::Nil))?;
            match &a[0] {
                Value::Map(m) => {
                    let mut e = m.entries.clone();
                    if name == "set" {
                        e.insert(k, a.get(2).cloned().unwrap_or(Value::Nil));
                    } else {
                        e.remove(&k);
                    }
                    Ok(Value::typed_map(e, m.elem.clone()))
                }
                _ => err(format!("{name} needs a map")),
            }
        }
        "keys" => {
            let mut ks = Vec::new();
            for m in &a {
                if let Value::Map(m) = m {
                    ks.extend(m.entries.keys().cloned());
                }
            }
            Ok(str_list(&ks))
        }
        "values" => {
            want(name, &a, 1)?;
            match &a[0] {
                Value::Map(m) => Ok(Value::list(m.entries.values().cloned().collect())),
                _ => Ok(Value::list(vec![])),
            }
        }
        "pluck" => {
            if a.is_empty() {
                return err("wrong number of args for pluck");
            }
            let k = s_arg(&a[0])?;
            Ok(Value::list(
                a[1..]
                    .iter()
                    .filter_map(|m| if let Value::Map(m) = m { m.entries.get(&k).cloned() } else { None })
                    .collect(),
            ))
        }
        "pick" | "omit" => {
            let Some(Value::Map(m)) = a.first() else { return err(format!("{name} needs a map")) };
            let keys: Vec<String> = a[1..].iter().map(strval).collect();
            let e = m
                .entries
                .iter()
                .filter(|(k, _)| keys.contains(k) == (name == "pick"))
                .map(|(k, v)| (k.clone(), v.clone()))
                .collect();
            Ok(Value::typed_map(e, m.elem.clone()))
        }
        "merge" | "mergeOverwrite" => {
            let mut e = BTreeMap::new();
            let it: Box<dyn Iterator<Item = &Value>> =
                if name == "merge" { Box::new(a.iter().rev()) } else { Box::new(a.iter()) };
            for m in it {
                if let Value::Map(m) = m {
                    for (k, v) in &m.entries {
                        e.insert(k.clone(), v.clone());
                    }
                }
            }
            Ok(Value::map(e))
        }
        "dig" => {
            if a.len() < 3 {
                return err("wrong number of args for dig");
            }
            let n = a.len();
            let default = a[n - 2].clone();
            let mut cur = a[n - 1].clone();
            for k in &a[..n - 2] {
                let k = strval(k);
                cur = match &cur {
                    Value::Map(m) => match m.entries.get(&k) {
                        Some(v) => v.clone(),
                        None => return Ok(default),
                    },
                    _ => return Ok(default),
                };
            }
            Ok(cur)
        }
        "toString" => {
            want(name, &a, 1)?;
            Ok(Value::Str(strval(&a[0])))
        }
        "toStrings" => {
            want(name, &a, 1)?;
            Ok(str_list(&items(&a[0])?.iter().map(strval).collect::<Vec<_>>()))
        }
        "toDecimal" => {
            want(name, &a, 1)?;
            Ok(Value::Int(i64::from_str_radix(&strval(&a[0]), 8).unwrap_or(0)))
        }
        "int" | "int64" | "atoi" => {
            want(name, &a, 1)?;
            Ok(Value::Int(to_i64(&a[0])))
        }
        "float64" => {
            want(name, &a, 1)?;
            Ok(Value::Float(to_f64(&a[0])))
        }
        "add" => Ok(Value::Int(a.iter().map(to_i64).sum())),
        "add1" => {
            want(name, &a, 1)?;
            Ok(Value::Int(to_i64(&a[0]) + 1))
        }
        "sub" | "mul" | "div" | "mod" => {
            if name == "mul" {
                return Ok(Value::Int(a.iter().map(to_i64).product()));
            }
            want(name, &a, 2)?;
            let (x, y) = (to_i64(&a[0]), to_i64(&a[1]));
            match name {
                "sub" => Ok(Value::Int(x - y)),
                _ if y == 0 => err("integer divide by zero"),
                "div" => Ok(Value::Int(x / y)),
                _ => Ok(Value::Int(x % y)),
            }
        }
        "max" | "biggest" => Ok(Value::Int(a.iter().map(to_i64).max().unwrap_or(0))),
        "min" => Ok(Value::Int(a.iter().map(to_i64).min().unwrap_or(0))),
        "floor" | "ceil" => {
            want(name, &a, 1)?;
            let f = to_f64(&a[0]);
            Ok(Value::Float(if name == "floor" { f.floor() } else { f.ceil() }))
        }
        "round" => {
            if a.len() < 2 {
                return err("wrong number of args for round");
            }
            let p = to_i64(&a[1]);
            let m = 10f64.powi(p as i32);
            Ok(Value::Float((to_f64(&a[0]) * m).round() / m))
        }
        "until" | "seq" | "untilStep" => {
            let (start, stop, step) = match (name, a.len()) {
                ("until", 1) => (0, to_i64(&a[0]), 1),
                ("untilStep", 3) => (to_i64(&a[0]), to_i64(&a[1]), to_i64(&a[2])),
                ("seq", 1) => (1, to_i64(&a[0]) + 1, 1),
                ("seq", 2) => (to_i64(&a[0]), to_i64(&a[1]) + 1, 1),
                ("seq", 3) => (to_i64(&a[0]), to_i64(&a[2]) + 1, to_i64(&a[1])),
                _ => return err(format!("wrong number of args for {name}")),
            };
            let mut v = Vec::new();
            if step > 0 {
                let mut i = start;
                while i < stop && v.len() < 100_000 {
                    v.push(Value::Int(i));
                    i += step;
                }
            }
            if name == "seq" {
                return Ok(Value::Str(v.iter().map(|x| x.print()).collect::<Vec<_>>().join(" ")));
            }
            Ok(Value::typed_list(v, Type::Int))
        }
        "first" | "mustFirst" | "last" | "mustLast" => {
            want(name, &a, 1)?;
            let l = items(&a[0])?;
            Ok(if name.ends_with("irst") { l.first() } else { l.last() }.cloned().unwrap_or(Value::Nil))
        }
        "rest" | "mustRest" | "initial" | "mustInitial" => {
            want(name, &a, 1)?;
            let l = items(&a[0])?;
            if l.is_empty() {
                return Ok(Value::list(vec![]));
            }
            Ok(Value::list(if name.ends_with("est") { l[1..].to_vec() } else { l[..l.len() - 1].to_vec() }))
        }
        "append" | "mustAppend" | "push" => {
            want(name, &a, 2)?;
            let mut l = items(&a[0])?;
            l.push(a[1].clone());
            Ok(Value::list(l))
        }
        "prepend" | "mustPrepend" => {
            want(name, &a, 2)?;
            let mut l = items(&a[0])?;
            l.insert(0, a[1].clone());
            Ok(Value::list(l))
        }
        "concat" => {
            let mut l = Vec::new();
            for x in &a {
                l.extend(items(x)?);
            }
            Ok(Value::list(l))
        }
        "uniq" | "mustUniq" => {
            want(name, &a, 1)?;
            let mut out: Vec<Value> = Vec::new();
            for x in items(&a[0])? {
                if !out.iter().any(|y| values_equal(y, &x)) {
                    out.push(x);
                }
            }
            Ok(Value::list(out))
        }
        "without" | "mustWithout" => {
            if a.is_empty() {
                return err("wrong number of args for without");
            }
            let l = items(&a[0])?;
            Ok(Value::list(l.into_iter().filter(|x| !a[1..].iter().any(|y| values_equal(x, y))).collect()))
        }
        "reverse" | "mustReverse" => {
            want(name, &a, 1)?;
            let mut l = items(&a[0])?;
            l.reverse();
            Ok(Value::list(l))
        }
        "compact" | "mustCompact" => {
            want(name, &a, 1)?;
            Ok(Value::list(items(&a[0])?.into_iter().filter(|x| x.truthy()).collect()))
        }
        "chunk" | "mustChunk" => {
            want(name, &a, 2)?;
            let n = to_i64(&a[0]).max(1) as usize;
            let l = items(&a[1])?;
            Ok(Value::list(l.chunks(n).map(|c| Value::list(c.to_vec())).collect()))
        }
        "sortAlpha" => {
            want(name, &a, 1)?;
            let mut l = strslice(&a[0]);
            l.sort();
            Ok(str_list(&l))
        }
        "regexMatch" | "mustRegexMatch" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(regex(&s_arg(&a[0])?)?.is_match(&s_arg(&a[1])?)))
        }
        "regexFind" | "mustRegexFind" => {
            want(name, &a, 2)?;
            let s = s_arg(&a[1])?;
            Ok(Value::Str(regex(&s_arg(&a[0])?)?.find(&s).map(|m| m.as_str().to_string()).unwrap_or_default()))
        }
        "regexFindAll" | "mustRegexFindAll" => {
            want(name, &a, 3)?;
            let s = s_arg(&a[1])?;
            let n = i_arg(&a[2])?;
            let re = regex(&s_arg(&a[0])?)?;
            let mut v: Vec<String> = re.find_iter(&s).map(|m| m.as_str().to_string()).collect();
            if n >= 0 {
                v.truncate(n as usize);
            }
            Ok(str_list(&v))
        }
        "regexReplaceAll" | "mustRegexReplaceAll" => {
            want(name, &a, 3)?;
            let re = regex(&s_arg(&a[0])?)?;
            let s = s_arg(&a[1])?;
            let repl = s_arg(&a[2])?;
            Ok(Value::Str(re.replace_all(&s, repl.as_str()).into_owned()))
        }
        "regexReplaceAllLiteral" | "mustRegexReplaceAllLiteral" => {
            want(name, &a, 3)?;
            let re = regex(&s_arg(&a[0])?)?;
            let s = s_arg(&a[1])?;
            let repl = s_arg(&a[2])?;
            Ok(Value::Str(re.replace_all(&s, regex::NoExpand(&repl)).into_owned()))
        }
        "regexSplit" | "mustRegexSplit" => {
            want(name, &a, 3)?;
            let re = regex(&s_arg(&a[0])?)?;
            let s = s_arg(&a[1])?;
            let n = i_arg(&a[2])?;
            let mut v: Vec<String> = re.split(&s).map(String::from).collect();
            if n >= 0 {
                v.truncate(n as usize);
            }
            Ok(str_list(&v))
        }
        "kindOf" => {
            want(name, &a, 1)?;
            Ok(Value::Str(kind_of(&a[0]).into()))
        }
        "kindIs" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(s_arg(&a[0])? == kind_of(&a[1])))
        }
        "typeOf" => {
            want(name, &a, 1)?;
            Ok(Value::Str(a[0].go_type()))
        }
        "deepEqual" => {
            want(name, &a, 2)?;
            Ok(Value::Bool(values_equal(&a[0], &a[1])))
        }
        "fail" => {
            want(name, &a, 1)?;
            err(s_arg(&a[0])?)
        }
        "base" | "dir" | "clean" | "ext" | "isAbs" => {
            want(name, &a, 1)?;
            let p = s_arg(&a[0])?;
            Ok(match name {
                "base" => Value::Str(
                    p.trim_end_matches('/')
                        .rsplit('/')
                        .next()
                        .filter(|s| !s.is_empty())
                        .unwrap_or(if p.starts_with('/') { "/" } else { "." })
                        .to_string(),
                ),
                "dir" => {
                    let c = crate::names::clean_path(&p);
                    Value::Str(match c.rfind('/') {
                        Some(0) => "/".into(),
                        Some(i) => c[..i].to_string(),
                        None => ".".into(),
                    })
                }
                "clean" => Value::Str(crate::names::clean_path(&p)),
                "ext" => {
                    let b = p.rsplit('/').next().unwrap_or("");
                    Value::Str(b.rfind('.').map(|i| b[i..].to_string()).unwrap_or_default())
                }
                _ => Value::Bool(p.starts_with('/')),
            })
        }
        "shuffle" | "randAlpha" | "randNumeric" | "randAlphaNum" | "randAscii" | "uuidv4" | "urlParse" | "urlJoin"
        | "semver" | "semverCompare" => err(format!("{name} is not supported")),
        _ => err(format!("function \"{name}\" not defined")),
    }
}

/// Go `strings.Split` semantics (empty separator splits into UTF-8 characters).
fn go_split(s: &str, sep: &str) -> Vec<String> {
    if sep.is_empty() {
        return s.chars().map(|c| c.to_string()).collect();
    }
    s.split(sep).map(String::from).collect()
}

fn split_words(s: &str) -> Vec<String> {
    let mut words = Vec::new();
    let mut cur = String::new();
    let mut prev_lower = false;
    for c in s.chars() {
        if !c.is_alphanumeric() {
            if !cur.is_empty() {
                words.push(std::mem::take(&mut cur));
            }
            prev_lower = false;
            continue;
        }
        if c.is_uppercase() && prev_lower && !cur.is_empty() {
            words.push(std::mem::take(&mut cur));
        }
        prev_lower = c.is_lowercase() || c.is_ascii_digit();
        cur.push(c);
    }
    if !cur.is_empty() {
        words.push(cur);
    }
    words
}
