//! Writing status and the Ready condition (common.md C-30 to C-38, C-42).
//!
//! Usage at the end of every evaluation of an object `obj` (as read at the start of the evaluation):
//!
//! ```ignore
//! let mut st = obj.status.clone();   // previous status
//! ... compute new fields into st ...
//! status::finish(&ctx, &obj, &st, &result, Readiness::Default).await
//! ```
//!
//! `finish` sets `conditions` (Ready), `observedGeneration`, `instanceID`, writes only the difference to
//! the stored status (JSON merge patch on the `status` subresource; nothing when unchanged, C-38), falls
//! back to a Ready-only write when the API server rejects the status (C-37), emits the Ready transition
//! Event (C-42), and returns the evaluation result (an error when the evaluation failed or the status
//! write was rejected).

use crate::ctx::Context;
use crate::errors::Error;
use crate::events::EventType;
use crate::k8s::{api_error_text, api_for, is_not_found};
use crate::types::{Condition, PromoterResource};
use kube::api::{Patch, PatchParams};
use kube::Api;
use serde::Serialize;
use serde_json::{json, Map, Value};

pub const READY: &str = "Ready";
pub const REASON_SUCCESS: &str = "ReconciliationSuccess";
pub const REASON_ERROR: &str = "ReconciliationError";
pub const MESSAGE_SUCCESS: &str = "Reconciliation successful";

/// A child for child readiness (C-33): its name, generation and conditions.
#[derive(Clone, Debug)]
pub struct Child {
    pub name: String,
    pub generation: i64,
    pub conditions: Vec<Condition>,
}

impl Child {
    pub fn of<K: PromoterResource>(obj: &K) -> Child {
        Child {
            name: obj.meta().name.clone().unwrap_or_default(),
            generation: obj.meta().generation.unwrap_or(0),
            conditions: obj.conditions().to_vec(),
        }
    }
}

/// How the Ready condition of a successful evaluation is decided.
#[derive(Clone, Debug)]
pub enum Readiness {
    /// C-32 success values.
    Default,
    /// C-33 child readiness over `children` (sorted by name here) of kind `kind` with `<not-ready reason>`.
    Children { kind: String, not_ready_reason: String, children: Vec<Child> },
    /// An explicit condition computed by the caller (`status`, `reason`, `message`) for a successful
    /// evaluation (e.g. CTP-19b's two-stage rule; see [`child_readiness`]).
    Explicit { status: String, reason: String, message: String },
}

/// The `(status, reason, message)` of C-33 for one list of children, or `None` when every child is ready.
pub fn child_readiness(kind: &str, not_ready_reason: &str, children: &[Child]) -> Option<(String, String, String)> {
    let mut sorted: Vec<&Child> = children.iter().collect();
    sorted.sort_by(|a, b| a.name.as_bytes().cmp(b.name.as_bytes()));
    for c in sorted {
        let ready = c.conditions.iter().find(|x| x.type_ == READY);
        match ready {
            None => {
                return Some((
                    "Unknown".into(),
                    not_ready_reason.into(),
                    format!("{kind} \"{}\" Ready condition is missing", c.name),
                ))
            }
            Some(r) if r.observed_generation.unwrap_or(0) != c.generation => {
                return Some((
                    "Unknown".into(),
                    not_ready_reason.into(),
                    format!("{kind} \"{}\" Ready condition is not up to date", c.name),
                ))
            }
            Some(r) if r.status != "True" => {
                return Some((
                    r.status.clone(),
                    not_ready_reason.into(),
                    format!("{kind} \"{}\" is not Ready because \"{}\": {}", c.name, r.reason, r.message),
                ))
            }
            _ => {}
        }
    }
    None
}

/// The Ready (status, reason, message) for an evaluation result.
pub fn ready_values(result: &Result<(), Error>, readiness: &Readiness) -> (String, String, String) {
    match result {
        Err(e) => ("False".into(), REASON_ERROR.into(), format!("Reconciliation failed: {}", e.message)),
        Ok(()) => match readiness {
            Readiness::Default => ("True".into(), REASON_SUCCESS.into(), MESSAGE_SUCCESS.into()),
            Readiness::Children { kind, not_ready_reason, children } => {
                child_readiness(kind, not_ready_reason, children)
                    .unwrap_or_else(|| ("True".into(), REASON_SUCCESS.into(), MESSAGE_SUCCESS.into()))
            }
            Readiness::Explicit { status, reason, message } => (status.clone(), reason.clone(), message.clone()),
        },
    }
}

/// Builds the new Ready condition, keeping `lastTransitionTime` when the status is unchanged (C-34).
pub fn ready_condition(prev: &[Condition], status: &str, reason: &str, message: &str, generation: i64) -> Condition {
    let old = prev.iter().find(|c| c.type_ == READY);
    let ltt = match old {
        Some(o) if o.status == status && !o.last_transition_time.is_empty() => o.last_transition_time.clone(),
        _ => crate::time::now_k8s(),
    };
    Condition {
        type_: READY.into(),
        status: status.into(),
        reason: reason.into(),
        message: message.into(),
        observed_generation: Some(generation),
        last_transition_time: ltt,
    }
}

/// `conditions` with the Ready condition replaced (other conditions kept, C-36).
pub fn with_ready(prev: &[Condition], ready: Condition) -> Vec<Condition> {
    let mut out: Vec<Condition> = Vec::new();
    let mut placed = false;
    for c in prev {
        if c.type_ == READY {
            if !placed {
                out.push(ready.clone());
                placed = true;
            }
        } else {
            out.push(c.clone());
        }
    }
    if !placed {
        out.push(ready);
    }
    out
}

/// RFC 7386 merge-patch difference from `old` to `new` (`None` when equal).
pub fn merge_diff(old: &Value, new: &Value) -> Option<Value> {
    match (old, new) {
        (Value::Object(o), Value::Object(n)) => {
            let mut patch = Map::new();
            for (k, nv) in n {
                match o.get(k) {
                    Some(ov) => {
                        if let Some(d) = merge_diff(ov, nv) {
                            patch.insert(k.clone(), d);
                        }
                    }
                    None => {
                        patch.insert(k.clone(), nv.clone());
                    }
                }
            }
            for k in o.keys() {
                if !n.contains_key(k) {
                    patch.insert(k.clone(), Value::Null);
                }
            }
            if patch.is_empty() {
                None
            } else {
                Some(Value::Object(patch))
            }
        }
        (o, n) => {
            if o == n {
                None
            } else {
                Some(n.clone())
            }
        }
    }
}

/// Writes the status of `obj` and its Ready condition at the end of an evaluation. See the module docs.
///
/// - `obj`: the object as read at the start of the evaluation (previous status, generation).
/// - `new_status`: the full desired status (its `conditions`, `observedGeneration`, `instanceID` are
///   replaced here).
/// - `result`: the evaluation's result.
///
/// Returns `result`, or an error if the status write was rejected (C-37). A vanished object is not an
/// error (nothing is written).
pub async fn finish<K, S>(
    ctx: &Context,
    obj: &K,
    new_status: &S,
    result: &Result<(), Error>,
    readiness: Readiness,
) -> Result<(), Error>
where
    K: PromoterResource,
    S: Serialize,
{
    let generation = obj.meta().generation.unwrap_or(0);
    let prev_conditions = obj.conditions().to_vec();
    let (st, reason, message) = ready_values(result, &readiness);
    let ready = ready_condition(&prev_conditions, &st, &reason, &message, generation);
    let conditions = with_ready(&prev_conditions, ready.clone());

    let mut new_val = serde_json::to_value(new_status).unwrap_or(Value::Null);
    if !new_val.is_object() {
        new_val = json!({});
    }
    {
        let m = new_val.as_object_mut().unwrap();
        m.insert("conditions".into(), serde_json::to_value(&conditions).unwrap());
        m.insert("observedGeneration".into(), json!(generation));
        match &ctx.instance_id {
            Some(id) => {
                m.insert("instanceID".into(), json!(id));
            }
            None => {
                m.remove("instanceID");
            }
        }
    }
    let mut old_val = obj.status_value();
    if !old_val.is_object() {
        old_val = json!({});
    }
    let ns = obj.meta().namespace.clone().unwrap_or_default();
    let name = obj.meta().name.clone().unwrap_or_default();
    let api: Api<K> = api_for(ctx, &ns);

    let diff = merge_diff(&old_val, &new_val);
    let mut written_ready: Option<Condition> = None;
    let mut outcome = result.clone();
    if let Some(d) = diff {
        let patch = json!({ "status": d });
        match api.patch_status(&name, &PatchParams::default(), &Patch::Merge(&patch)).await {
            Ok(_) => written_ready = Some(ready),
            Err(e) if is_not_found(&e) => return result.clone(),
            Err(e) => {
                // C-37: write only the Ready condition.
                let api_err = api_error_text(&e);
                tracing::info!(%name, error = %api_err, "status write rejected; writing Ready only");
                let msg = match result {
                    Err(err) => format!("Reconciliation failed: {}", err.message),
                    Ok(()) => format!("Reconciliation succeeded but failed to apply status: {api_err}"),
                };
                let fresh = match api.get_opt(&name).await {
                    Ok(Some(f)) => f,
                    Ok(None) => return result.clone(),
                    Err(e2) => return Err(Error::new(api_error_text(&e2))),
                };
                let fresh_conds = fresh.conditions().to_vec();
                let fb = ready_condition(&fresh_conds, "False", REASON_ERROR, &msg, generation);
                let conds = with_ready(&fresh_conds, fb.clone());
                let patch = json!({"status": {"conditions": conds}});
                match api.patch_status(&name, &PatchParams::default(), &Patch::Merge(&patch)).await {
                    Ok(_) => written_ready = Some(fb),
                    Err(e3) if is_not_found(&e3) => {}
                    Err(e3) => tracing::warn!(%name, error = %api_error_text(&e3), "fallback status write failed"),
                }
                outcome = match result {
                    Err(err) => Err(err.clone()),
                    Ok(()) => Err(Error::new(format!("failed to apply status: {api_err}"))),
                };
            }
        }
    }
    // C-42 Ready transition Event.
    if let Some(r) = written_ready {
        let prev = prev_conditions.iter().find(|c| c.type_ == READY);
        let changed = match prev {
            None => true,
            Some(p) => p.status != r.status || p.reason != r.reason,
        };
        let conflict = matches!(result, Err(e) if e.conflict);
        if changed && !conflict {
            let t = if r.status == "False" { EventType::Warning } else { EventType::Normal };
            ctx.events.emit(obj, t, &r.reason, &r.message).await;
        }
    }
    outcome
}
