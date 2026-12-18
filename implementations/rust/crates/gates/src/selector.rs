//! Kubernetes label selectors (`matchLabels` + `matchExpressions`), as `metav1.LabelSelectorAsSelector`
//! builds them: validation, matching and the string form (`k=v,k2 in (a,b)`).

use promoter_core::types::LabelSelector;
use std::collections::BTreeMap;

#[derive(Clone, Debug, PartialEq)]
enum Op {
    Equals,
    In,
    NotIn,
    Exists,
    DoesNotExist,
}

#[derive(Clone, Debug, PartialEq)]
struct Req {
    key: String,
    op: Op,
    values: Vec<String>,
}

#[derive(Clone, Debug, PartialEq)]
pub struct Selector {
    reqs: Vec<Req>,
}

fn valid_name_part(s: &str) -> bool {
    let b = s.as_bytes();
    !b.is_empty()
        && b.len() <= 63
        && b[0].is_ascii_alphanumeric()
        && b[b.len() - 1].is_ascii_alphanumeric()
        && b.iter().all(|c| c.is_ascii_alphanumeric() || *c == b'-' || *c == b'_' || *c == b'.')
}

fn valid_dns_subdomain(s: &str) -> bool {
    !s.is_empty()
        && s.len() <= 253
        && s.split('.').all(|l| {
            let b = l.as_bytes();
            !b.is_empty()
                && b[0].is_ascii_alphanumeric()
                && b[b.len() - 1].is_ascii_alphanumeric()
                && b.iter().all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-')
        })
}

fn validate_key(k: &str) -> Result<(), String> {
    let (prefix, name) = match k.rsplit_once('/') {
        Some((p, n)) => (Some(p), n),
        None => (None, k),
    };
    if let Some(p) = prefix {
        if !valid_dns_subdomain(p) {
            return Err(format!("key: Invalid value: {:?}: prefix part must be a valid DNS subdomain", k));
        }
    }
    if !valid_name_part(name) {
        return Err(format!(
            "key: Invalid value: {:?}: name part must consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character",
            k
        ));
    }
    Ok(())
}

fn validate_value(v: &str) -> Result<(), String> {
    if v.is_empty() || valid_name_part(v) {
        Ok(())
    } else {
        Err(format!(
            "values[0][]: Invalid value: {:?}: a valid label must be an empty string or consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character",
            v
        ))
    }
}

impl Selector {
    /// ACS-12: converts a LabelSelector; an invalid one is an error.
    pub fn from_label_selector(ls: &LabelSelector) -> Result<Selector, String> {
        let mut reqs = Vec::new();
        for (k, v) in &ls.match_labels {
            validate_key(k)?;
            validate_value(v)?;
            reqs.push(Req { key: k.clone(), op: Op::Equals, values: vec![v.clone()] });
        }
        for e in &ls.match_expressions {
            let op = match e.operator.as_str() {
                "In" => Op::In,
                "NotIn" => Op::NotIn,
                "Exists" => Op::Exists,
                "DoesNotExist" => Op::DoesNotExist,
                other => return Err(format!("{:?} is not a valid label selector operator", other)),
            };
            validate_key(&e.key)?;
            match op {
                Op::In | Op::NotIn => {
                    if e.values.is_empty() {
                        return Err(
                            "values: Invalid value: []string{}: for 'in', 'notin' operators, values set can't be empty"
                                .into(),
                        );
                    }
                }
                _ => {
                    if !e.values.is_empty() {
                        return Err(
                            "values: Invalid value: values set must be empty for exists and does not exist".into()
                        );
                    }
                }
            }
            for v in &e.values {
                validate_value(v)?;
            }
            let mut values = e.values.clone();
            values.sort();
            values.dedup();
            reqs.push(Req { key: e.key.clone(), op, values });
        }
        // Stable sort by key, as labels.Selector does.
        reqs.sort_by(|a, b| a.key.cmp(&b.key));
        Ok(Selector { reqs })
    }

    pub fn matches(&self, labels: &BTreeMap<String, String>) -> bool {
        self.reqs.iter().all(|r| {
            let v = labels.get(&r.key);
            match r.op {
                Op::Equals | Op::In => v.map(|v| r.values.contains(v)).unwrap_or(false),
                Op::NotIn => v.map(|v| !r.values.contains(v)).unwrap_or(true),
                Op::Exists => v.is_some(),
                Op::DoesNotExist => v.is_none(),
            }
        })
    }
}

impl std::fmt::Display for Selector {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let parts: Vec<String> = self
            .reqs
            .iter()
            .map(|r| match r.op {
                Op::Equals => format!("{}={}", r.key, r.values[0]),
                Op::In => format!("{} in ({})", r.key, r.values.join(",")),
                Op::NotIn => format!("{} notin ({})", r.key, r.values.join(",")),
                Op::Exists => r.key.clone(),
                Op::DoesNotExist => format!("!{}", r.key),
            })
            .collect();
        f.write_str(&parts.join(","))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use promoter_core::types::LabelSelectorRequirement;

    #[test]
    fn selectors() {
        let mut ls = LabelSelector::default();
        ls.match_labels.insert("app".into(), "x".into());
        ls.match_expressions.push(LabelSelectorRequirement {
            key: "env".into(),
            operator: "In".into(),
            values: vec!["b".into(), "a".into()],
        });
        let s = Selector::from_label_selector(&ls).unwrap();
        assert_eq!(s.to_string(), "app=x,env in (a,b)");
        let mut l = BTreeMap::new();
        l.insert("app".to_string(), "x".to_string());
        assert!(!s.matches(&l));
        l.insert("env".to_string(), "a".to_string());
        assert!(s.matches(&l));
        ls.match_expressions[0].operator = "Foo".into();
        assert!(Selector::from_label_selector(&ls).is_err());
    }
}
