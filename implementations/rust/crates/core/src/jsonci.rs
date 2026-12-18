//! Reading JSON with case-insensitive keys (common.md C-63).
//!
//! Where a spec lists the fields the program reads from a JSON object (hydrator metadata file and notes,
//! history-note trailers, SCM API responses, webhook payloads), a key matches a field name
//! case-insensitively; when several keys of one object match the same field, the last one in the object wins.
//!
//! The one shared implementation:
//! - [`parse`] / [`parse_slice`] decode JSON into a `serde_json::Value` while walking each object's entries in
//!   document order and collapsing keys that are equal ignoring case: the last such key wins (its spelling and
//!   its value are kept). After this, every object holds at most one key per case-folded name.
//! - [`CiGet::ci`] looks a field up case-insensitively (exact spelling first).
//! - [`canon_keys`] renames keys to known field names (case-insensitively) so that a value can be handed to a
//!   serde struct with fixed field names ([`from_str`]).
//!
//! Data handed on with its keys as written (for example a web request's response body given to an
//! expression) MUST NOT go through this module.

use serde::de::{self, DeserializeOwned, Deserializer, MapAccess, SeqAccess, Visitor};
use serde_json::{Map, Value};
use std::fmt;

/// Case-folding used for key comparison (Unicode lower case, like Go's `strings.EqualFold` for the
/// field names involved, which are ASCII).
fn fold(s: &str) -> String {
    s.to_lowercase()
}

/// A `Value` decoded with C-63 key collapsing.
struct CiValue(Value);

impl<'de> serde::Deserialize<'de> for CiValue {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        d.deserialize_any(CiVisitor)
    }
}

struct CiVisitor;

impl<'de> Visitor<'de> for CiVisitor {
    type Value = CiValue;

    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("any valid JSON value")
    }
    fn visit_bool<E: de::Error>(self, v: bool) -> Result<CiValue, E> {
        Ok(CiValue(Value::Bool(v)))
    }
    fn visit_i64<E: de::Error>(self, v: i64) -> Result<CiValue, E> {
        Ok(CiValue(Value::from(v)))
    }
    fn visit_u64<E: de::Error>(self, v: u64) -> Result<CiValue, E> {
        Ok(CiValue(Value::from(v)))
    }
    fn visit_f64<E: de::Error>(self, v: f64) -> Result<CiValue, E> {
        Ok(CiValue(serde_json::Number::from_f64(v).map(Value::Number).unwrap_or(Value::Null)))
    }
    fn visit_str<E: de::Error>(self, v: &str) -> Result<CiValue, E> {
        Ok(CiValue(Value::String(v.to_string())))
    }
    fn visit_string<E: de::Error>(self, v: String) -> Result<CiValue, E> {
        Ok(CiValue(Value::String(v)))
    }
    fn visit_none<E: de::Error>(self) -> Result<CiValue, E> {
        Ok(CiValue(Value::Null))
    }
    fn visit_unit<E: de::Error>(self) -> Result<CiValue, E> {
        Ok(CiValue(Value::Null))
    }
    fn visit_some<D: Deserializer<'de>>(self, d: D) -> Result<CiValue, D::Error> {
        serde::Deserialize::deserialize(d)
    }
    fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<CiValue, A::Error> {
        let mut out = Vec::new();
        while let Some(CiValue(v)) = seq.next_element::<CiValue>()? {
            out.push(v);
        }
        Ok(CiValue(Value::Array(out)))
    }
    fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<CiValue, A::Error> {
        let mut out = Map::new();
        while let Some(k) = map.next_key::<String>()? {
            let CiValue(v) = map.next_value::<CiValue>()?;
            let f = fold(&k);
            let dups: Vec<String> = out.keys().filter(|e| fold(e) == f).cloned().collect();
            for d in dups {
                out.remove(&d);
            }
            out.insert(k, v);
        }
        Ok(CiValue(Value::Object(out)))
    }
}

/// Parses JSON text; within each object, keys equal ignoring case collapse to the last one (C-63).
pub fn parse(text: &str) -> serde_json::Result<Value> {
    serde_json::from_str::<CiValue>(text).map(|v| v.0)
}

/// [`parse`] for bytes.
pub fn parse_slice(bytes: &[u8]) -> serde_json::Result<Value> {
    serde_json::from_slice::<CiValue>(bytes).map(|v| v.0)
}

/// Case-insensitive field lookup (C-63).
pub trait CiGet {
    /// The field `k`: the key spelled exactly `k` if present, else the key equal to `k` ignoring case
    /// (the last such key in iteration order).
    fn ci(&self, k: &str) -> Option<&Value>;
    /// Whether some key matches `k` ignoring case.
    fn ci_has(&self, k: &str) -> bool {
        self.ci(k).is_some()
    }
}

impl CiGet for Map<String, Value> {
    fn ci(&self, k: &str) -> Option<&Value> {
        if let Some(v) = self.get(k) {
            return Some(v);
        }
        let f = fold(k);
        self.iter().filter(|(key, _)| fold(key) == f).map(|(_, v)| v).last()
    }
}

impl CiGet for Value {
    fn ci(&self, k: &str) -> Option<&Value> {
        match self {
            Value::Object(m) => m.ci(k),
            _ => None,
        }
    }
}

/// Renames, recursively, every object key that equals one of `names` ignoring case to that name. Expects
/// a value from [`parse`] (at most one key per case-folded name); otherwise the last match in iteration
/// order wins.
pub fn canon_keys(v: &mut Value, names: &[&str]) {
    match v {
        Value::Object(m) => {
            let old = std::mem::take(m);
            for (k, mut val) in old {
                canon_keys(&mut val, names);
                let f = fold(&k);
                let key = names.iter().find(|n| fold(n) == f).map(|n| n.to_string()).unwrap_or(k);
                m.insert(key, val);
            }
        }
        Value::Array(a) => a.iter_mut().for_each(|x| canon_keys(x, names)),
        _ => {}
    }
}

/// Decodes JSON text into `T` whose (serialized) field names are `names`, matching keys case-insensitively
/// with the last match winning (C-63). Syntax errors are serde_json's (with position); type errors come
/// from `serde_json::from_value`.
pub fn from_str<T: DeserializeOwned>(text: &str, names: &[&str]) -> serde_json::Result<T> {
    let mut v = parse(text)?;
    canon_keys(&mut v, names);
    serde_json::from_value(v)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde::Deserialize;

    #[derive(Deserialize, Debug, Default)]
    struct Meta {
        #[serde(rename = "drySha", default)]
        dry_sha: Option<String>,
        #[serde(default)]
        references: Option<Vec<Ref>>,
    }
    #[derive(Deserialize, Debug, Default)]
    struct Ref {
        #[serde(default)]
        commit: Option<Commit>,
    }
    #[derive(Deserialize, Debug, Default)]
    struct Commit {
        #[serde(rename = "repoURL", default)]
        repo_url: Option<String>,
    }
    const NAMES: &[&str] = &["drySha", "references", "commit", "repoURL"];

    #[test]
    fn dry_sha_upper() {
        let m: Meta = from_str(r#"{"drySHA":"x"}"#, NAMES).unwrap();
        assert_eq!(m.dry_sha.as_deref(), Some("x"));
        let m: Meta = from_str(r#"{"drysha":"y"}"#, NAMES).unwrap();
        assert_eq!(m.dry_sha.as_deref(), Some("y"));
    }

    #[test]
    fn last_match_wins() {
        let m: Meta = from_str(r#"{"drySha":"a","DRYSHA":"b"}"#, NAMES).unwrap();
        assert_eq!(m.dry_sha.as_deref(), Some("b"));
        let m: Meta = from_str(r#"{"DRYSHA":"b","drySha":"a"}"#, NAMES).unwrap();
        assert_eq!(m.dry_sha.as_deref(), Some("a"));
        // exact duplicates: last wins too
        let v = parse(r#"{"a":1,"A":2,"a":3}"#).unwrap();
        assert_eq!(v.ci("a"), Some(&Value::from(3)));
        assert_eq!(v.as_object().unwrap().len(), 1);
    }

    #[test]
    fn nested_and_unknown() {
        let m: Meta = from_str(r#"{"References":[{"COMMIT":{"repourl":"u","other":1}}],"zzz":true}"#, NAMES).unwrap();
        assert_eq!(m.references.unwrap()[0].commit.as_ref().unwrap().repo_url.as_deref(), Some("u"));
    }

    #[test]
    fn note_lookup() {
        let v = parse(r#"{"DrySha":"x"}"#).unwrap();
        assert_eq!(v.ci("drySha").and_then(|s| s.as_str()), Some("x"));
        assert!(v.ci("nope").is_none());
        assert!(Value::Null.ci("a").is_none());
    }

    #[test]
    fn scalars_and_errors() {
        assert_eq!(parse("[1, 2.5, null, true, \"s\"]").unwrap(), serde_json::json!([1, 2.5, null, true, "s"]));
        assert!(parse("{").is_err());
        assert!(parse_slice(b"{\"x\": }").is_err());
    }
}
