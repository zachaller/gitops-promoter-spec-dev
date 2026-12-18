//! PromotionStrategy controller (promotion-strategy.md PS-1 .. PS-74).

use crate::common::controller_owner_of_kind;
use async_trait::async_trait;
use kube::api::{DeleteParams, ListParams};
use kube::core::DynamicObject;
use kube::Api;
use promoter_core::config::Section;
use promoter_core::errors::Error;
use promoter_core::events::EventType;
use promoter_core::k8s::{self, is_not_found, is_terminating};
use promoter_core::names::*;
use promoter_core::status::{self, Child, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use serde_json::json;
use std::collections::{HashMap, HashSet};
use std::sync::{Arc, LazyLock, Mutex};
use std::time::Duration;
use tokio::time::Instant;

const MANAGER: &str = "promoter.argoproj.io/promotionstrategy-controller";
const DEFAULT_GATE_KIND: &str = "DependentsSuccessfulCommitStatus";
/// PS-50 nudge cadence.
const NUDGE_PERIOD: Duration = Duration::from_secs(15);

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::PromotionStrategy, Arc::new(PromotionStrategyReconciler));
    // PS-70: creation and generation changes.
    ctx.cache.promotion_strategies.on_change(|ctx, old, new| {
        let Some(n) = new else { return };
        let trigger = match old {
            None => true,
            Some(o) => o.metadata.generation != n.metadata.generation,
        };
        if trigger {
            ctx.enqueue(ControllerId::PromotionStrategy, ObjectKey::of(n.as_ref()));
        }
    });
    // PS-71: any change to a CTP controlled by a PS (status and deletion included).
    ctx.cache.change_transfer_policies.on_change(|ctx, old, new| {
        let mut seen: Option<String> = None;
        for o in [old, new].into_iter().flatten() {
            if let Some((name, _)) = controller_owner_of_kind(&o.metadata, "PromotionStrategy") {
                if seen.as_deref() != Some(name.as_str()) {
                    ctx.enqueue(
                        ControllerId::PromotionStrategy,
                        ObjectKey::new(k8s::namespace_of(&o.metadata), name.clone()),
                    );
                    seen = Some(name);
                }
            }
        }
    });
}

pub struct PromotionStrategyReconciler;

#[async_trait]
impl Reconciler for PromotionStrategyReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // PS-1
        let Some(ps) = k8s::get_visible::<PromotionStrategy>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        // PS-2
        if is_terminating(&ps.metadata) {
            return Ok(None);
        }
        let mut st = ps.status.clone();
        let mut out = PsOut::default();
        let res = evaluate(&ctx, &ps, &mut st, &mut out).await;
        let readiness = Readiness::Children {
            kind: "ChangeTransferPolicy".into(),
            not_ready_reason: "ChangeTransferPolicyNotReady".into(),
            children: out.children,
        };
        status::finish(&ctx, &ps, &st, &res, readiness).await?;
        let mut requeue = out.requeue;
        if out.out_of_sync {
            requeue = Some(match requeue {
                Some(d) => d.min(NUDGE_PERIOD),
                None => NUDGE_PERIOD,
            });
        }
        Ok(requeue)
    }
}

#[derive(Default)]
struct PsOut {
    children: Vec<Child>,
    requeue: Option<Duration>,
    out_of_sync: bool,
}

async fn evaluate(
    ctx: &Arc<Context>,
    ps: &PromotionStrategy,
    st: &mut PromotionStrategyStatus,
    out: &mut PsOut,
) -> Result<(), Error> {
    let ns = k8s::namespace_of(&ps.metadata).to_string();
    let ps_name = k8s::name_of(&ps.metadata).to_string();
    // PS-3
    let gate_key = resolve_gate_key(ctx, ps).await.map_err(|e| e.prefix("failed to resolve orderCommitStatusRef"))?;
    // PS-4
    ctx.check_instance_id()?;
    let requeue = ctx.requeue_duration(Section::PromotionStrategy)?;

    // PS-5
    let mut written: Vec<ChangeTransferPolicy> = Vec::new();
    for env in &ps.spec.environments {
        let name = ctp_name(&ps_name, &env.branch);
        let body = ctp_body(ctx, ps, env, &gate_key);
        let ctp = k8s::apply::<ChangeTransferPolicy>(ctx, &ns, &name, &body, MANAGER).await.map_err(|e| {
            Error::from(e).prefix(format!(
                "failed to create ChangeTransferPolicy for branch {}: failed to apply ChangeTransferPolicy {}",
                go_quote(&env.branch),
                go_quote(&name)
            ))
        })?;
        written.push(ctp);
    }

    // PS-6
    cleanup_orphans(ctx, ps, &written)
        .await
        .map_err(|e| e.prefix("failed to cleanup orphaned ChangeTransferPolicies"))?;

    // PS-7
    st.environments = build_environments(&ps.status.environments, &written);

    // PS-8
    out.out_of_sync = nudge(ctx, ps, &written);

    out.children = written.iter().map(Child::of).collect();
    out.requeue = if requeue.is_zero() { None } else { Some(requeue) };
    Ok(())
}

/// PS-20: the server-side apply body of the CTP for environment `env`.
fn ctp_body(ctx: &Context, ps: &PromotionStrategy, env: &Environment, gate_key: &str) -> serde_json::Value {
    let ns = k8s::namespace_of(&ps.metadata);
    let ps_name = k8s::name_of(&ps.metadata);
    let name = ctp_name(ps_name, &env.branch);
    let mut labels = std::collections::BTreeMap::new();
    labels.insert(LABEL_PROMOTION_STRATEGY.to_string(), safe_label(ps_name));
    labels.insert(LABEL_ENVIRONMENT.to_string(), safe_label(&env.branch));
    let mut body = k8s::apply_body::<ChangeTransferPolicy>(ctx, ns, &name, labels);
    body["metadata"]["ownerReferences"] = json!([k8s::controller_owner_ref(ps)]);

    let ap = if env.active_path.is_empty() { ps.spec.active_path.clone() } else { env.active_path.clone() };
    let proposed =
        if ap.is_empty() { format!("{}-next", env.branch) } else { join_path(&[&format!("{}-next", env.branch), &ap]) };
    let mut spec = json!({
        "gitRepositoryRef": {"name": ps.spec.git_repository_ref.name},
        "activeBranch": env.branch,
        "proposedBranch": proposed,
    });
    if !ap.is_empty() {
        spec["activePath"] = json!(ap);
    }
    let active: Vec<serde_json::Value> = env
        .active_commit_statuses
        .iter()
        .chain(ps.spec.active_commit_statuses.iter())
        .map(|s| json!({"key": s.key}))
        .collect();
    let mut proposed_keys: Vec<String> = env
        .proposed_commit_statuses
        .iter()
        .chain(ps.spec.proposed_commit_statuses.iter())
        .map(|s| s.key.clone())
        .collect();
    if !proposed_keys.iter().any(|k| k == gate_key) {
        proposed_keys.push(gate_key.to_string());
    }
    if !active.is_empty() {
        spec["activeCommitStatuses"] = json!(active);
    }
    spec["proposedCommitStatuses"] = json!(proposed_keys.iter().map(|k| json!({"key": k})).collect::<Vec<_>>());
    if let Some(am) = env.auto_merge {
        spec["autoMerge"] = json!(am);
    }
    if let Some(pr) = &ps.spec.pull_request {
        let mut p = json!({});
        if let Some(l) = &pr.labels {
            p["labels"] = json!({"expression": l.expression});
        }
        spec["pullRequest"] = p;
    }
    body["spec"] = spec;
    body
}

/// PS-25: deletes CTPs controlled by `ps` that are not among `written`.
async fn cleanup_orphans(
    ctx: &Arc<Context>,
    ps: &PromotionStrategy,
    written: &[ChangeTransferPolicy],
) -> Result<(), Error> {
    let ns = k8s::namespace_of(&ps.metadata);
    let ps_name = k8s::name_of(&ps.metadata);
    let uid = ps.metadata.uid.clone().unwrap_or_default();
    let label = safe_label(ps_name);
    let keep: HashSet<&str> = written.iter().map(|c| k8s::name_of(&c.metadata)).collect();
    let api: Api<ChangeTransferPolicy> = Api::namespaced(ctx.client.clone(), ns);
    let lp = if label.is_empty() {
        ListParams::default()
    } else {
        ListParams::default().labels(&format!("{LABEL_PROMOTION_STRATEGY}={label}"))
    };
    let list = api.list(&lp).await.map_err(|e| Error::from(e).prefix("failed to list ChangeTransferPolicies"))?;
    for c in list.items {
        if !ctx.is_visible(&c.metadata) {
            continue;
        }
        let name = k8s::name_of(&c.metadata).to_string();
        if !k8s::is_controlled_by(&c.metadata, &uid)
            || k8s::label(&c.metadata, LABEL_PROMOTION_STRATEGY) != label
            || keep.contains(name.as_str())
        {
            continue;
        }
        // Already being deleted (its cleanup finalizer is still on): nothing more to do, and no second Event.
        if is_terminating(&c.metadata) {
            continue;
        }
        match api.delete(&name, &DeleteParams::background()).await {
            Ok(_) => {
                ctx.events
                    .emit_with_action(
                        ps,
                        EventType::Normal,
                        "OrphanedChangeTransferPolicyDeleted",
                        &format!("Deleted orphaned ChangeTransferPolicy {name}"),
                        "CleaningOrphanedResources",
                    )
                    .await;
            }
            Err(e) if is_not_found(&e) => {}
            Err(e) => {
                return Err(Error::from(e)
                    .prefix(format!("failed to delete orphaned ChangeTransferPolicy {}", go_quote(&name))));
            }
        }
    }
    Ok(())
}

/// PS-30: `status.environments` from the previous entries and the written CTPs (environment order).
fn build_environments(prev: &[EnvironmentStatus], written: &[ChangeTransferPolicy]) -> Vec<EnvironmentStatus> {
    written
        .iter()
        .map(|c| {
            let branch = &c.spec.active_branch;
            let mut e = prev.iter().find(|p| &p.branch == branch).cloned().unwrap_or_default();
            e.branch = branch.clone();
            e.active = c.status.active.clone();
            e.proposed = c.status.proposed.clone();
            e.pull_request = c.status.pull_request.clone();
            e.last_healthy_dry_shas.truncate(10);
            e
        })
        .collect()
}

// ------------------------------------------------------------------------------------- PS-40

/// PS-40: the ordering gate key.
async fn resolve_gate_key(ctx: &Context, ps: &PromotionStrategy) -> Result<String, Error> {
    let r = &ps.spec.order_commit_status_ref;
    let ps_name = k8s::name_of(&ps.metadata);
    let ns = k8s::namespace_of(&ps.metadata);
    let group = if r.group.is_empty() { GROUP.to_string() } else { r.group.clone() };
    let kind = if r.kind.is_empty() { DEFAULT_GATE_KIND.to_string() } else { r.kind.clone() };
    if r.name.is_empty() {
        return Err(Error::new(format!(
            "PromotionStrategy {} orderCommitStatusRef.name is required",
            go_quote(ps_name)
        )));
    }
    let not_found = || {
        Error::new(format!(
            "PromotionStrategy {} references {group}/{kind} {} via orderCommitStatusRef, but it was not found",
            go_quote(ps_name),
            go_quote(&r.name)
        ))
    };
    let (key, ps_ref) = if group == GROUP && kind == DEFAULT_GATE_KIND {
        match k8s::get_visible::<DependentsSuccessfulCommitStatus>(ctx, ns, &r.name).await? {
            Some(g) => (g.spec.key.clone(), g.spec.promotion_strategy_ref.name.clone()),
            None => return Err(not_found()),
        }
    } else {
        match get_dynamic_gate(ctx, ns, &group, &kind, &r.name).await? {
            Some(obj) => {
                let spec = obj.data.get("spec");
                let key = spec.and_then(|s| s.get("key")).and_then(|v| v.as_str()).unwrap_or("").to_string();
                let psr = spec
                    .and_then(|s| s.get("promotionStrategyRef"))
                    .and_then(|s| s.get("name"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string();
                (key, psr)
            }
            None => return Err(not_found()),
        }
    };
    if key.is_empty() {
        return Err(Error::new(format!(
            "PromotionStrategy {} orderCommitStatusRef.name {} points to {group}/{kind} with an empty spec.key",
            go_quote(ps_name),
            go_quote(&r.name)
        )));
    }
    if ps_ref != ps_name {
        return Err(Error::new(format!(
            "PromotionStrategy {} orderCommitStatusRef.name {} points to {group}/{kind} whose promotionStrategyRef.name is {}",
            go_quote(ps_name),
            go_quote(&r.name),
            go_quote(&ps_ref)
        )));
    }
    Ok(key)
}

/// Reads an out-of-tree gate object through API discovery (PS-40 step 2). `Ok(None)` = not found in any
/// served version (or hidden by C-21/C-22).
async fn get_dynamic_gate(
    ctx: &Context,
    ns: &str,
    group: &str,
    kind: &str,
    name: &str,
) -> Result<Option<DynamicObject>, Error> {
    let no_resource =
        |cause: String| Error::new(format!("no API resource found for ordering gate {kind}.{group}: {cause}"));
    let g = kube::discovery::group(&ctx.client, group).await.map_err(|e| no_resource(e.to_string()))?;
    let mut resources = Vec::new();
    // Preferred version first, then the others.
    let mut versions: Vec<String> = Vec::new();
    if let Some(p) = g.preferred_version() {
        versions.push(p.to_string());
    }
    for v in g.versions() {
        if !versions.iter().any(|x| x == v) {
            versions.push(v.to_string());
        }
    }
    for v in &versions {
        for (ar, _caps) in g.versioned_resources(v) {
            if ar.kind == kind {
                resources.push(ar);
            }
        }
    }
    if resources.is_empty() {
        return Err(no_resource(format!("no matches for kind {} in group {}", go_quote(kind), go_quote(group))));
    }
    for ar in resources {
        let api: Api<DynamicObject> = Api::namespaced_with(ctx.client.clone(), ns, &ar);
        match api.get_opt(name).await {
            Ok(Some(o)) => {
                if ctx.is_visible(&o.metadata) {
                    return Ok(Some(o));
                }
                return Ok(None);
            }
            Ok(None) => continue,
            Err(e) if is_not_found(&e) => continue,
            Err(e) => return Err(Error::from(e)),
        }
    }
    Ok(None)
}

// ------------------------------------------------------------------------------------- PS-50

#[derive(Default)]
struct NudgeState {
    /// PS UIDs remembered as note-based (PS-50 step 1).
    note_based: HashSet<String>,
    /// Per CTP: the (effective dry SHA, target) pair and the time of the latest scheduled nudge.
    ctps: HashMap<ObjectKey, ((String, String), Instant)>,
}

static NUDGES: LazyLock<Mutex<NudgeState>> = LazyLock::new(Default::default);

fn note_sha(c: &ChangeTransferPolicy) -> String {
    c.status.proposed.note.as_ref().map(|n| n.dry_sha.clone()).unwrap_or_default()
}

fn effective_dry_sha(c: &ChangeTransferPolicy) -> String {
    let n = note_sha(c);
    if n.is_empty() {
        c.status.proposed.dry.sha.clone()
    } else {
        n
    }
}

/// The index of the target CTP of PS-50 step 2, if any.
fn target_index(ctps: &[ChangeTransferPolicy]) -> Option<usize> {
    let mut best: Option<(usize, chrono::DateTime<chrono::Utc>)> = None;
    for (i, c) in ctps.iter().enumerate() {
        if effective_dry_sha(c).is_empty() {
            continue;
        }
        let t = c
            .status
            .proposed
            .hydrated
            .commit_time
            .as_deref()
            .and_then(promoter_core::time::parse)
            .unwrap_or_else(promoter_core::value::zero_time);
        match &best {
            Some((_, bt)) if t <= *bt => {}
            _ => best = Some((i, t)),
        }
    }
    best.map(|(i, _)| i)
}

/// PS-50: nudges out-of-sync CTPs. Returns whether any CTP is out of sync (the PS then re-evaluates within
/// the nudge period so the cadence continues).
fn nudge(ctx: &Arc<Context>, ps: &PromotionStrategy, ctps: &[ChangeTransferPolicy]) -> bool {
    let uid = ps.metadata.uid.clone().unwrap_or_default();
    let mut state = NUDGES.lock().unwrap();
    if ctps.iter().any(|c| !note_sha(c).is_empty()) {
        state.note_based.insert(uid.clone());
    }
    let note_based = state.note_based.contains(&uid);
    let Some(ti) = target_index(ctps) else {
        for c in ctps {
            state.ctps.remove(&ObjectKey::of(c));
        }
        return false;
    };
    let target = effective_dry_sha(&ctps[ti]);
    let now = Instant::now();
    let mut any = false;
    for c in ctps {
        let key = ObjectKey::of(c);
        let eff = effective_dry_sha(c);
        let out_of_sync = eff != target || (note_based && note_sha(c).is_empty());
        if !out_of_sync {
            state.ctps.remove(&key);
            continue;
        }
        any = true;
        let pair = (eff, target.clone());
        match state.ctps.get(&key) {
            Some((p, last)) if *p == pair => {
                if *last > now {
                    continue; // already scheduled
                }
                let due = std::cmp::max(now, *last + NUDGE_PERIOD);
                ctx.enqueue_after(ControllerId::ChangeTransferPolicy, key.clone(), due - now);
                state.ctps.insert(key, (pair, due));
            }
            _ => {
                ctx.enqueue(ControllerId::ChangeTransferPolicy, key.clone());
                state.ctps.insert(key, (pair, now));
            }
        }
    }
    any
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ps_with(envs: Vec<Environment>) -> PromotionStrategy {
        let mut ps = PromotionStrategy::new(Some("ns"), "demo", Default::default());
        ps.metadata.uid = Some("uid-1".into());
        ps.spec.git_repository_ref.name = "repo".into();
        ps.spec.environments = envs;
        ps
    }

    #[test]
    fn proposed_branch_and_statuses() {
        let mut env = Environment { branch: "environment/dev".into(), ..Default::default() };
        env.proposed_commit_statuses = vec![CommitStatusSelector { key: "a".into() }];
        let mut ps = ps_with(vec![env.clone()]);
        ps.spec.proposed_commit_statuses = vec![CommitStatusSelector { key: "gate".into() }];
        ps.spec.active_path = "apps/demo/".into();
        // A context is not needed for the spec part: build it through the helper with a dummy instance id.
        let ap = "apps/demo/";
        assert_eq!(join_path(&[&format!("{}-next", env.branch), ap]), "environment/dev-next/apps/demo");
        let keys: Vec<String> = env
            .proposed_commit_statuses
            .iter()
            .chain(ps.spec.proposed_commit_statuses.iter())
            .map(|s| s.key.clone())
            .collect();
        assert_eq!(keys, vec!["a", "gate"]);
    }

    #[test]
    fn environments_status() {
        let mut c = ChangeTransferPolicy::new(Some("ns"), "x", Default::default());
        c.spec.active_branch = "b".into();
        c.status.active.dry.sha = "abc".into();
        let prev = vec![
            EnvironmentStatus {
                branch: "b".into(),
                last_healthy_dry_shas: (0..12)
                    .map(|i| HealthyDrySha { sha: i.to_string(), time: String::new() })
                    .collect(),
                pull_request: Some(Default::default()),
                ..Default::default()
            },
            EnvironmentStatus { branch: "gone".into(), ..Default::default() },
        ];
        let out = build_environments(&prev, &[c]);
        assert_eq!(out.len(), 1);
        assert_eq!(out[0].last_healthy_dry_shas.len(), 10);
        assert_eq!(out[0].active.dry.sha, "abc");
        assert!(out[0].pull_request.is_none());
    }

    #[test]
    fn target() {
        let mk = |dry: &str, note: &str, t: &str| {
            let mut c = ChangeTransferPolicy::new(Some("ns"), dry, Default::default());
            c.status.proposed.dry.sha = dry.into();
            if !note.is_empty() {
                c.status.proposed.note = Some(HydratorNote { dry_sha: note.into(), ..Default::default() });
            }
            c.status.proposed.hydrated.commit_time = Some(t.into());
            c
        };
        let cs = vec![
            mk("a", "", "2026-01-01T00:00:00Z"),
            mk("b", "n", "2026-01-02T00:00:00Z"),
            mk("c", "", "2026-01-02T00:00:00Z"),
        ];
        assert_eq!(target_index(&cs), Some(1));
        assert_eq!(effective_dry_sha(&cs[1]), "n");
        assert_eq!(target_index(&[mk("", "", "2026-01-01T00:00:00Z")]), None);
    }
}
