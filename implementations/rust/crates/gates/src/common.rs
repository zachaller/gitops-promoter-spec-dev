//! Gate conventions shared by every gate controller (commit-status.md Part 2, GATE-1 .. GATE-40).

use kube::Resource;
use promoter_core::cache::Store;
use promoter_core::events::EventType;
use promoter_core::k8s::{self, label, name_of, namespace_of};
use promoter_core::names::{safe_label, safe_name, LABEL_COMMIT_STATUS, LABEL_ENVIRONMENT};
use promoter_core::status::{Child, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, Error, ObjectKey};
use serde_json::json;
use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;
use std::time::Duration;

/// GATE-1 / GATE-6: per-kind constants.
pub struct GateKind {
    pub kind: &'static str,
    pub stem: &'static str,
    pub label_key: &'static str,
    pub manager: &'static str,
}

pub const TIMED: GateKind = GateKind {
    kind: "TimedCommitStatus",
    stem: "timed",
    label_key: "promoter.argoproj.io/timed-commit-status",
    manager: "promoter.argoproj.io/timedcommitstatus-controller",
};
pub const ARGOCD: GateKind = GateKind {
    kind: "ArgoCDCommitStatus",
    stem: "argo-cd",
    label_key: "promoter.argoproj.io/argo-cd-commit-status",
    manager: "promoter.argoproj.io/argocdcommitstatus-controller",
};
pub const GIT: GateKind = GateKind {
    kind: "GitCommitStatus",
    stem: "git",
    label_key: "promoter.argoproj.io/git-commit-status",
    manager: "promoter.argoproj.io/gitcommitstatus-controller",
};
pub const WEB_REQUEST: GateKind = GateKind {
    kind: "WebRequestCommitStatus",
    stem: "web-request",
    label_key: "promoter.argoproj.io/web-request-commit-status",
    manager: "promoter.argoproj.io/webrequestcommitstatus-controller",
};
pub const SCHEDULED: GateKind = GateKind {
    kind: "ScheduledCommitStatus",
    stem: "scheduled",
    label_key: "promoter.argoproj.io/scheduled-commit-status",
    manager: "promoter.argoproj.io/scheduledcommitstatus-controller",
};
pub const DEPENDENTS: GateKind = GateKind {
    kind: "DependentsSuccessfulCommitStatus",
    stem: "dependents-successful",
    label_key: "promoter.argoproj.io/dependents-successful-commit-status",
    manager: "promoter.argoproj.io/dependentssuccessfulcommitstatus-controller",
};

/// GATE-2: the child CommitStatus name for `(P, B)`.
pub fn child_name(gk: &GateKind, parent_name: &str, branch: &str) -> String {
    safe_name(&format!("{parent_name}-{branch}-{}", gk.stem))
}

/// What the gate reports for one branch (GATE-5).
#[derive(Clone, Debug, Default)]
pub struct ChildSpec {
    pub branch: String,
    /// The commit status key (label `promoter.argoproj.io/commit-status`).
    pub key: String,
    /// `spec.name` (usually `key/branch`).
    pub name: String,
    pub sha: String,
    pub phase: String,
    pub description: String,
    /// Empty = absent.
    pub url: String,
    /// The PromotionStrategy's `spec.gitRepositoryRef.name`.
    pub repo: String,
    /// GATE-7.
    pub publish_to: Option<Vec<String>>,
}

/// GATE-2 .. GATE-7: creates or updates the child CommitStatus with server-side apply (forced ownership),
/// followed by a merge patch for an explicit empty `publishTo`. Returns the object as the API server
/// returned it from the (last) write.
pub async fn write_child<P: PromoterResource>(
    ctx: &Arc<Context>,
    gk: &GateKind,
    parent: &P,
    c: &ChildSpec,
) -> Result<CommitStatus, Error> {
    let ns = namespace_of(parent.meta()).to_string();
    let pname = name_of(parent.meta()).to_string();
    let name = child_name(gk, &pname, &c.branch);
    let mut labels = BTreeMap::new();
    labels.insert(gk.label_key.to_string(), safe_label(&pname));
    labels.insert(LABEL_ENVIRONMENT.to_string(), safe_label(&c.branch));
    labels.insert(LABEL_COMMIT_STATUS.to_string(), c.key.clone());
    let mut body = k8s::apply_body::<CommitStatus>(ctx, &ns, &name, labels);
    body["metadata"]["ownerReferences"] = json!([k8s::controller_owner_ref(parent)]);
    let mut spec = json!({
        "gitRepositoryRef": {"name": c.repo},
        "name": c.name,
        "sha": c.sha,
        "phase": c.phase,
        "description": c.description,
    });
    if !c.url.is_empty() {
        spec["url"] = json!(c.url);
    }
    if let Some(l) = &c.publish_to {
        if !l.is_empty() {
            spec["publishTo"] = json!(l);
        }
    }
    body["spec"] = spec;
    let mut cs: CommitStatus = k8s::apply(ctx, &ns, &name, &body, gk.manager)
        .await
        .map_err(|e| Error::from(e).prefix(format!("failed to create or update CommitStatus \"{name}\"")))?;
    if let Some(l) = &c.publish_to {
        if l.is_empty() && cs.spec.publish_to.as_ref().map(|v| !v.is_empty()).unwrap_or(true) {
            cs = k8s::merge_patch::<CommitStatus>(ctx, &ns, &name, &json!({"spec": {"publishTo": []}}))
                .await
                .map_err(|e| Error::from(e).prefix(format!("failed to set publishTo of CommitStatus \"{name}\"")))?;
        }
    }
    Ok(cs)
}

/// Reads the existing child directly from the API server (hidden objects read as absent).
pub async fn get_child(ctx: &Arc<Context>, ns: &str, name: &str) -> Result<Option<CommitStatus>, Error> {
    k8s::get_visible::<CommitStatus>(ctx, ns, name)
        .await
        .map_err(|e| Error::from(e).prefix(format!("failed to get CommitStatus \"{name}\"")))
}

/// GATE-10 / GATE-11: deletes orphans of `parent` (plus the CommitStatuses `legacy` selects), never the
/// ones in `keep`. Emits `OrphanedCommitStatusDeleted` for each deletion.
pub async fn delete_orphans<P: PromoterResource>(
    ctx: &Arc<Context>,
    gk: &GateKind,
    parent: &P,
    keep: &BTreeSet<String>,
    legacy: &(dyn Fn(&CommitStatus) -> bool + Sync),
) -> Result<(), Error> {
    let ns = namespace_of(parent.meta());
    let uid = parent.meta().uid.clone().unwrap_or_default();
    let plabel = safe_label(name_of(parent.meta()));
    for cs in ctx.cache.commit_statuses.list_ns(ns) {
        let name = name_of(cs.meta()).to_string();
        if keep.contains(&name) {
            continue;
        }
        let orphan = k8s::is_controlled_by(cs.meta(), &uid)
            && cs.meta().labels.as_ref().and_then(|l| l.get(gk.label_key)) == Some(&plabel);
        if !(orphan || legacy(&cs)) {
            continue;
        }
        k8s::delete_ignore_missing::<CommitStatus>(ctx, ns, &name)
            .await
            .map_err(|e| Error::from(e).prefix(format!("failed to delete orphaned CommitStatus \"{name}\"")))?;
        ctx.events
            .emit(
                parent,
                EventType::Normal,
                "OrphanedCommitStatusDeleted",
                &format!("Deleted orphaned CommitStatus {name}"),
            )
            .await;
    }
    Ok(())
}

/// No legacy clean-up.
pub fn no_legacy(_: &CommitStatus) -> bool {
    false
}

/// GATE-20: the phase-change Event.
pub async fn phase_event<P: PromoterResource>(
    ctx: &Arc<Context>,
    parent: &P,
    key: &str,
    branch: &str,
    old: Option<&str>,
    new: &str,
) {
    let old = old.filter(|s| !s.is_empty());
    if old == Some(new) {
        return;
    }
    let t = if new == "failure" { EventType::Warning } else { EventType::Normal };
    let msg = format!(
        "Commit status \"{key}\" for environment branch {branch} changed from {} to {new}",
        old.unwrap_or("<none>")
    );
    ctx.events.emit(parent, t, "CommitStatusPhaseChanged", &msg).await;
}

/// GATE-8: child readiness over the written (or kept) CommitStatuses.
pub fn readiness(children: &[CommitStatus]) -> Readiness {
    Readiness::Children {
        kind: "CommitStatus".into(),
        not_ready_reason: "CommitStatusesNotReady".into(),
        children: children.iter().map(Child::of).collect(),
    }
}

/// GATE-30: applicable environments for key `key` and side proposed (`true`) / active (`false`).
pub fn applicable_envs<'a>(ps: &'a PromotionStrategy, key: &str, proposed: bool) -> Vec<&'a Environment> {
    let global = if proposed { &ps.spec.proposed_commit_statuses } else { &ps.spec.active_commit_statuses };
    let in_global = global.iter().any(|s| s.key == key);
    ps.spec
        .environments
        .iter()
        .filter(|e| {
            let own = if proposed { &e.proposed_commit_statuses } else { &e.active_commit_statuses };
            in_global || own.iter().any(|s| s.key == key)
        })
        .collect()
}

/// Reads the referenced PromotionStrategy (cache; hidden objects are absent).
pub fn get_ps(ctx: &Arc<Context>, ns: &str, name: &str) -> Result<Arc<PromotionStrategy>, Error> {
    ctx.cache.promotion_strategies.get(ns, name).ok_or_else(|| {
        Error::new(format!("referenced PromotionStrategy {} not found", promoter_core::names::go_quote(name)))
    })
}

/// The PS status entry of a branch.
pub fn ps_env<'a>(ps: &'a PromotionStrategy, branch: &str) -> Option<&'a EnvironmentStatus> {
    ps.status.environments.iter().find(|e| e.branch == branch)
}

/// Converts a requeue duration to an outcome delay (zero = no timed re-evaluation).
pub fn requeue(d: Duration) -> Option<Duration> {
    if d.is_zero() {
        None
    } else {
        Some(d)
    }
}

/// GATE-40: registers a PromotionStrategy change handler that enqueues every gate of the store
/// (`store_of(ctx)`) in the PS namespace whose `spec.promotionStrategyRef.name` equals the PS name,
/// when `changed(old, new)` is true. Creation/deletion are passed as `None` sides.
pub fn watch_promotion_strategies<G>(
    ctx: &Arc<Context>,
    id: ControllerId,
    store_of: fn(&Context) -> &Store<G>,
    ps_ref: fn(&G) -> &str,
    changed: fn(Option<&PromotionStrategy>, Option<&PromotionStrategy>) -> bool,
) where
    G: PromoterResource,
{
    ctx.cache.promotion_strategies.on_change(move |ctx, old, new| {
        let o = old.map(|x| x.as_ref());
        let n = new.map(|x| x.as_ref());
        if !changed(o, n) {
            return;
        }
        let Some(ps) = n.or(o) else { return };
        let ns = namespace_of(ps.meta()).to_string();
        let name = name_of(ps.meta()).to_string();
        for g in store_of(ctx).list_ns(&ns) {
            if ps_ref(&g) == name {
                ctx.enqueue(id, ObjectKey::new(ns.clone(), name_of(g.meta()).to_string()));
            }
        }
    });
}

/// Registers the gate's own change handler: evaluate on creation and on each `metadata.generation`
/// change (and on deletion, which is a no-op evaluation).
pub fn watch_own<G: PromoterResource>(ctx: &Arc<Context>, id: ControllerId, store_of: fn(&Context) -> &Store<G>) {
    store_of(ctx).on_change(move |ctx, old, new| {
        let enqueue = match (old, new) {
            (None, Some(_)) => true,
            (Some(o), Some(n)) => o.meta().generation != n.meta().generation,
            _ => false,
        };
        if enqueue {
            let n = new.unwrap();
            ctx.enqueue(id, ObjectKey::new(namespace_of(n.meta()).to_string(), name_of(n.meta()).to_string()));
        }
    });
}

/// Re-evaluates a gate when the Ready condition of one of its child CommitStatuses changes, or a child
/// is deleted, so the gate's child readiness (GATE-8) follows its children without waiting for the
/// periodic re-evaluation ("MAY evaluate more often").
pub fn watch_children(ctx: &Arc<Context>) {
    ctx.cache.commit_statuses.on_change(|ctx, old, new| {
        let relevant = match (old, new) {
            (Some(o), Some(n)) => ready_of(o) != ready_of(n),
            (Some(_), None) => true,
            _ => false,
        };
        if !relevant {
            return;
        }
        let Some(cs) = new.or(old) else { return };
        let Some(owner) = k8s::controller_of(cs.meta()) else { return };
        if owner.api_version != promoter_core::names::API_VERSION {
            return;
        }
        let id = match owner.kind.as_str() {
            "TimedCommitStatus" => ControllerId::TimedCommitStatus,
            "ArgoCDCommitStatus" => ControllerId::ArgoCDCommitStatus,
            "GitCommitStatus" => ControllerId::GitCommitStatus,
            "WebRequestCommitStatus" => ControllerId::WebRequestCommitStatus,
            "ScheduledCommitStatus" => ControllerId::ScheduledCommitStatus,
            "DependentsSuccessfulCommitStatus" => ControllerId::DependentsSuccessfulCommitStatus,
            _ => return,
        };
        ctx.enqueue(id, ObjectKey::new(namespace_of(cs.meta()).to_string(), owner.name.clone()));
    });
}

fn ready_of(cs: &CommitStatus) -> Option<(String, String, String, Option<i64>, Option<i64>)> {
    cs.status
        .conditions
        .iter()
        .find(|c| c.type_ == "Ready")
        .map(|c| (c.status.clone(), c.reason.clone(), c.message.clone(), c.observed_generation, cs.metadata.generation))
}

/// GATE-40 change: created or deleted.
pub fn created_or_deleted(old: Option<&PromotionStrategy>, new: Option<&PromotionStrategy>) -> bool {
    old.is_none() || new.is_none()
}

/// GATE-40 change: generation changed.
pub fn generation_changed(old: &PromotionStrategy, new: &PromotionStrategy) -> bool {
    old.metadata.generation != new.metadata.generation
}

/// Whether, matched by branch, some `f(entry)` differs between the two status lists (a branch present
/// in only one list counts as a change), or the number of entries changed.
pub fn env_status_changed<T: PartialEq>(
    old: &PromotionStrategy,
    new: &PromotionStrategy,
    f: fn(&EnvironmentStatus) -> T,
) -> bool {
    let o = &old.status.environments;
    let n = &new.status.environments;
    if o.len() != n.len() {
        return true;
    }
    for e in n {
        match o.iter().find(|x| x.branch == e.branch) {
            None => return true,
            Some(x) => {
                if f(x) != f(e) {
                    return true;
                }
            }
        }
    }
    false
}

/// ACS-20 / DSCS-12: the rendered URL must be http(s).
pub fn check_url(u: &str) -> Result<(), Error> {
    match url::Url::parse(u) {
        Ok(p) => {
            let s = p.scheme();
            if s == "http" || s == "https" {
                Ok(())
            } else {
                Err(Error::new(format!("URL scheme is not http or https: {s}")))
            }
        }
        Err(url::ParseError::RelativeUrlWithoutBase) => Err(Error::new("URL scheme is not http or https: ")),
        Err(e) => {
            // An unparsable URL with a recognisable scheme prefix still reports the scheme.
            if let Some(i) = u.find(':') {
                let s = &u[..i];
                if !s.is_empty() && s.chars().all(|c| c.is_ascii_alphanumeric() || c == '+' || c == '-' || c == '.') {
                    let sl = s.to_ascii_lowercase();
                    if sl != "http" && sl != "https" {
                        return Err(Error::new(format!("URL scheme is not http or https: {sl}")));
                    }
                }
            }
            Err(Error::new(format!("failed to parse URL {}: {e}", promoter_core::names::go_quote(u))))
        }
    }
}

/// `label(meta, key)` re-export for gate files.
pub fn label_of<'a>(cs: &'a CommitStatus, key: &str) -> &'a str {
    label(cs.meta(), key)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names() {
        assert_eq!(
            child_name(&TIMED, "my-tcs", "environment/development"),
            safe_name("my-tcs-environment/development-timed")
        );
        assert_eq!(safe_name("my-tcs-environment/development-timed"), "my-tcs-environment-development-timed-5e50204a");
    }

    #[test]
    fn urls() {
        assert!(check_url("https://example.com/x").is_ok());
        assert_eq!(check_url("ftp://x/y").unwrap_err().message, "URL scheme is not http or https: ftp");
        assert_eq!(check_url("example.com/x").unwrap_err().message, "URL scheme is not http or https: ");
    }
}
