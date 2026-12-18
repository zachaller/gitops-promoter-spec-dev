//! Schema-driven conversion of Kubernetes objects to [`Value`]s with Go field names (TPL-7, TPL-8).

use super::{Field, ObjType, ObjectValue, Type, Value};
use crate::types::PromoterResource;
use serde::Serialize;
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};

fn schema_text(kind: &str) -> Option<&'static str> {
    Some(match kind {
        "Application" => include_str!("../../schemas/Application.json"),
        "ArgoCDCommitStatus" => include_str!("../../schemas/ArgoCDCommitStatus.json"),
        "ChangeTransferPolicy" => include_str!("../../schemas/ChangeTransferPolicy.json"),
        "ChangeTransferPolicyHistory" => include_str!("../../schemas/ChangeTransferPolicyHistory.json"),
        "ClusterScmProvider" => include_str!("../../schemas/ClusterScmProvider.json"),
        "CommitStatus" => include_str!("../../schemas/CommitStatus.json"),
        "ControllerConfiguration" => include_str!("../../schemas/ControllerConfiguration.json"),
        "DependentsSuccessfulCommitStatus" => include_str!("../../schemas/DependentsSuccessfulCommitStatus.json"),
        "GitCommitStatus" => include_str!("../../schemas/GitCommitStatus.json"),
        "GitRepository" => include_str!("../../schemas/GitRepository.json"),
        "PromotionStrategy" => include_str!("../../schemas/PromotionStrategy.json"),
        "PullRequest" => include_str!("../../schemas/PullRequest.json"),
        "RestoreActiveCommit" => include_str!("../../schemas/RestoreActiveCommit.json"),
        "ScheduledCommitStatus" => include_str!("../../schemas/ScheduledCommitStatus.json"),
        "ScmProvider" => include_str!("../../schemas/ScmProvider.json"),
        "TimedCommitStatus" => include_str!("../../schemas/TimedCommitStatus.json"),
        "WebRequestCommitStatus" => include_str!("../../schemas/WebRequestCommitStatus.json"),
        _ => return None,
    })
}

/// Go field name of a JSON property (TPL-7). `path` is the JSON path of the parent object.
fn go_name(kind: &str, path: &[String], json: &str) -> String {
    let special = match json {
        "gitRepositoryRef" => Some("RepositoryReference"),
        "id" => Some("ID"),
        "prCreationTime" => Some("PRCreationTime"),
        "prMergeTime" => Some("PRMergeTime"),
        "argocdCommitStatus" => Some("ArgoCDCommitStatus"),
        "github" => Some("GitHub"),
        "gitlab" => Some("GitLab"),
        "httpRequest" => Some("HTTPRequest"),
        "httpRequestVariables" => Some("HTTPRequestVariables"),
        "oauth2" => Some("OAuth2"),
        "projectId" => Some("ProjectID"),
        "scmSyncedSpecDigest" => Some("SCMSyncedSpecDigest"),
        "tls" => Some("TLS"),
        "url" if (kind == "ArgoCDCommitStatus" || kind == "DependentsSuccessfulCommitStatus") && path == ["spec"] => {
            Some("URL")
        }
        "urlTemplate" if path.len() == 2 && path[0] == "spec" && path[1] == "httpRequest" => Some("URLTemplate"),
        _ => None,
    };
    if let Some(s) = special {
        return s.to_string();
    }
    let mut c = json.chars();
    match c.next() {
        Some(f) => f.to_uppercase().collect::<String>() + c.as_str(),
        None => String::new(),
    }
}

/// Absent objects that are nil references (TPL-7) rather than empty objects.
fn is_nilable(kind: &str, path: &[String], json: &str) -> bool {
    let parent = path.last().map(|s| s.as_str()).unwrap_or("");
    if json == "note" {
        return true;
    }
    if json == "commit" && parent == "references" {
        return true;
    }
    match kind {
        "ChangeTransferPolicy" | "PromotionStrategy" | "ChangeTransferPolicyHistory" => {
            json == "pullRequest" || (json == "labels" && parent == "pullRequest")
        }
        "WebRequestCommitStatus" => matches!(
            json,
            "polling"
                | "trigger"
                | "response"
                | "variables"
                | "output"
                | "httpRequestVariables"
                | "authentication"
                | "basic"
                | "bearer"
                | "oauth2"
                | "tls"
                | "promotionStrategyContext"
        ),
        _ => false,
    }
}

fn prop_type(kind: &str, path: &[String], json: &str, s: &serde_json::Value) -> Type {
    if s.get("x-kubernetes-preserve-unknown-fields").and_then(|v| v.as_bool()) == Some(true) {
        return Type::Any;
    }
    let t = s.get("type").and_then(|v| v.as_str()).unwrap_or("");
    match t {
        "string" => {
            if s.get("format").and_then(|v| v.as_str()) == Some("date-time") {
                Type::Time
            } else {
                Type::Str
            }
        }
        "integer" => Type::Int,
        "number" => Type::Float,
        "boolean" => Type::Bool,
        "array" => {
            let mut p = path.to_vec();
            p.push(json.to_string());
            Type::list(s.get("items").map(|i| prop_type(kind, &p, json, i)).unwrap_or(Type::Any))
        }
        "object" => {
            if let Some(props) = s.get("properties").and_then(|p| p.as_object()) {
                let mut p = path.to_vec();
                if !json.is_empty() {
                    p.push(json.to_string());
                }
                let mut fields = Vec::new();
                for (k, v) in props {
                    let ty = prop_type(kind, &p, k, v);
                    let nilable = matches!(ty, Type::Object(_)) && is_nilable(kind, &p, k);
                    fields.push(Field { name: go_name(kind, &p, k), json: vec![k.clone()], ty, nilable });
                }
                let tn = format!("v1alpha1.{}{}", kind, p.iter().map(|x| go_name(kind, &[], x)).collect::<String>());
                Type::Object(ObjType::new(tn, fields))
            } else if let Some(ap) = s.get("additionalProperties") {
                Type::map(prop_type(kind, path, json, ap))
            } else {
                Type::map(Type::Any)
            }
        }
        _ => Type::Any,
    }
}

fn build_kind(kind: &str) -> Option<Arc<ObjType>> {
    let schema: serde_json::Value = serde_json::from_str(schema_text(kind)?).ok()?;
    let mut fields = vec![
        Field::new("Kind", Type::Str),
        Field::new("APIVersion", Type::Str).json(&["apiVersion"]),
        Field::new("Name", Type::Str).json(&["metadata", "name"]),
        Field::new("Namespace", Type::Str).json(&["metadata", "namespace"]),
        Field::new("Labels", Type::map(Type::Str)).json(&["metadata", "labels"]),
        Field::new("Annotations", Type::map(Type::Str)).json(&["metadata", "annotations"]),
        Field::new("UID", Type::Str).json(&["metadata", "uid"]),
        Field::new("Generation", Type::Int).json(&["metadata", "generation"]),
        Field::new("ResourceVersion", Type::Str).json(&["metadata", "resourceVersion"]),
        Field::new("CreationTimestamp", Type::Time).json(&["metadata", "creationTimestamp"]),
        Field::new("Finalizers", Type::list(Type::Str)).json(&["metadata", "finalizers"]),
    ];
    let props = schema.get("properties").and_then(|p| p.as_object())?;
    for key in ["spec", "status"] {
        if let Some(s) = props.get(key) {
            let ty = prop_type(kind, &[], key, s);
            fields.push(Field { name: go_name(kind, &[], key), json: vec![key.to_string()], ty, nilable: false });
        }
    }
    Some(ObjType::new(format!("v1alpha1.{kind}"), fields))
}

/// The object type of a kind (`ChangeTransferPolicy`, ...), built from its embedded CRD schema.
pub fn kind_type(kind: &str) -> Option<Arc<ObjType>> {
    static CACHE: OnceLock<Mutex<HashMap<String, Option<Arc<ObjType>>>>> = OnceLock::new();
    let m = CACHE.get_or_init(Default::default);
    let mut g = m.lock().unwrap();
    g.entry(kind.to_string()).or_insert_with(|| build_kind(kind)).clone()
}

/// Converts a value of type `ty` from JSON (absent = `None`).
pub fn convert(ty: &Type, nilable: bool, j: Option<&serde_json::Value>) -> Value {
    use serde_json::Value as J;
    let j = match j {
        None | Some(J::Null) => {
            if nilable {
                if let Type::Object(o) = ty {
                    return Value::NilObject(o.clone());
                }
            }
            return ty.zero();
        }
        Some(j) => j,
    };
    match ty {
        Type::Any => super::from_json(j),
        Type::Bool => Value::Bool(j.as_bool().unwrap_or(false)),
        Type::Int => Value::Int(j.as_i64().or_else(|| j.as_f64().map(|f| f as i64)).unwrap_or(0)),
        Type::Float => Value::Float(j.as_f64().unwrap_or(0.0)),
        Type::Str => match j {
            J::String(s) => Value::Str(s.clone()),
            other => Value::Str(other.to_string()),
        },
        Type::Time => match j.as_str().and_then(crate::time::parse) {
            Some(t) => Value::Time(t),
            None => Value::Time(super::zero_time()),
        },
        Type::Duration => Value::Duration(j.as_i64().unwrap_or(0)),
        Type::List(e) => match j.as_array() {
            Some(a) => Value::typed_list(a.iter().map(|x| convert(e, false, Some(x))).collect(), (**e).clone()),
            None => ty.zero(),
        },
        Type::Map(e) => match j.as_object() {
            Some(o) => Value::typed_map(
                o.iter().map(|(k, v)| (k.clone(), convert(e, false, Some(v)))).collect(),
                (**e).clone(),
            ),
            None => ty.zero(),
        },
        Type::Object(o) => {
            let values = o
                .fields
                .iter()
                .map(|f| {
                    let mut cur = Some(j);
                    for seg in &f.json {
                        cur = cur.and_then(|c| c.get(seg));
                    }
                    convert(&f.ty, f.nilable, cur)
                })
                .collect();
            Value::Object(Arc::new(ObjectValue { ty: o.clone(), values }))
        }
    }
}

/// Converts a Kubernetes object of `kind` given as JSON. `None` (no object) gives a nil object.
pub fn object_from_json(kind: &str, j: Option<&serde_json::Value>) -> Value {
    let ty = kind_type(kind).unwrap_or_else(|| ObjType::new(kind, vec![]));
    convert(&Type::Object(ty), true, j)
}

/// Converts a typed resource (`None` = nil object).
pub fn object_from_resource<K: PromoterResource + Serialize>(obj: Option<&K>) -> Value {
    let j = obj.map(|o| serde_json::to_value(o).unwrap_or_default());
    object_from_json(K::KIND, j.as_ref())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn ctp_fields() {
        let ty = kind_type("ChangeTransferPolicy").unwrap();
        let v = object_from_json(
            "ChangeTransferPolicy",
            Some(
                &json!({"metadata": {"name": "c1", "labels": {"a": "b"}}, "spec": {"activeBranch": "env/x", "gitRepositoryRef": {"name": "r"}}, "status": {"proposed": {"dry": {"sha": "abc"}}}}),
            ),
        );
        let Value::Object(o) = &v else { panic!() };
        assert_eq!(o.get("Name").unwrap().print(), "c1");
        let Value::Object(spec) = o.get("Spec").unwrap() else { panic!() };
        assert_eq!(spec.get("ActiveBranch").unwrap().print(), "env/x");
        assert!(spec.get("RepositoryReference").is_some());
        let Value::Object(st) = o.get("Status").unwrap() else { panic!() };
        assert!(matches!(st.get("PullRequest"), Some(Value::NilObject(_))));
        let Value::Object(p) = st.get("Proposed").unwrap() else { panic!() };
        assert!(matches!(p.get("Note"), Some(Value::NilObject(_))));
        assert!(ty.field("Spec").is_some());
        assert!(matches!(object_from_json("PromotionStrategy", None), Value::NilObject(_)));
    }
}
