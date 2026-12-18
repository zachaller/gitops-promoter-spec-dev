//! ChangeTransferPolicy controller (change-transfer-policy.md CTP-1 .. CTP-77).

use crate::common::*;
use async_trait::async_trait;
use promoter_core::config::Section;
use promoter_core::errors::{Error, Wrap};
use promoter_core::events::EventType;
use promoter_core::expr::{self, Env, TypeEnv};
use promoter_core::k8s::{self, api_error_text, has_finalizer, is_terminating};
use promoter_core::names::*;
use promoter_core::services::{GitRepo, RestoreState};
use promoter_core::status::{self, child_readiness, Child, Readiness};
use promoter_core::template;
use promoter_core::types::*;
use promoter_core::value::{self, Type, Value};
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use serde_json::json;
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

const READY: &str = "Ready";

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::ChangeTransferPolicy, Arc::new(ChangeTransferPolicyReconciler));

    // CTP-70
    ctx.cache.change_transfer_policies.on_change(|ctx, old, new| {
        let Some(n) = new else { return };
        let trigger = match old {
            None => true,
            Some(o) => {
                o.metadata.generation != n.metadata.generation
                    || o.metadata.annotations != n.metadata.annotations
                    || (o.metadata.deletion_timestamp.is_none() && n.metadata.deletion_timestamp.is_some())
            }
        };
        if trigger {
            ctx.enqueue(ControllerId::ChangeTransferPolicy, ObjectKey::of(n.as_ref()));
        }
    });

    // CTP-71
    ctx.cache.commit_statuses.on_change(|ctx, old, new| {
        let relevant = match (old, new) {
            (None, Some(_)) | (Some(_), None) => true,
            (Some(o), Some(n)) => {
                (o.spec.phase == "success") != (n.spec.phase == "success")
                    || o.spec.sha != n.spec.sha
                    || k8s::label(&o.metadata, LABEL_COMMIT_STATUS) != k8s::label(&n.metadata, LABEL_COMMIT_STATUS)
            }
            (None, None) => false,
        };
        if !relevant {
            return;
        }
        let shas: Vec<&str> =
            [old, new].into_iter().flatten().map(|c| c.spec.sha.as_str()).filter(|s| !s.is_empty()).collect();
        if shas.is_empty() {
            return;
        }
        for c in ctx.cache.change_transfer_policies.list() {
            let a = c.status.active.hydrated.sha.as_str();
            let p = c.status.proposed.hydrated.sha.as_str();
            if shas.iter().any(|s| (!a.is_empty() && *s == a) || (!p.is_empty() && *s == p)) {
                ctx.enqueue(ControllerId::ChangeTransferPolicy, ObjectKey::of(c.as_ref()));
            }
        }
    });

    // CTP-72
    ctx.cache.pull_requests.on_change(|ctx, old, new| {
        let obj = new.or(old).unwrap();
        let Some((owner, _)) = controller_owner_of_kind(&obj.metadata, "ChangeTransferPolicy") else { return };
        if pr_triggers(old.map(|a| a.as_ref()), new.map(|a| a.as_ref())) {
            ctx.enqueue(ControllerId::ChangeTransferPolicy, ObjectKey::new(k8s::namespace_of(&obj.metadata), owner));
        }
    });

    // CTP-73
    ctx.cache.change_transfer_policy_histories.on_change(|ctx, old, new| {
        if new.is_some() {
            return;
        }
        let Some(o) = old else { return };
        if let Some((owner, _)) = controller_owner_of_kind(&o.metadata, "ChangeTransferPolicy") {
            ctx.enqueue(ControllerId::ChangeTransferPolicy, ObjectKey::new(k8s::namespace_of(&o.metadata), owner));
        }
    });

    // CTP-74
    ctx.cache.restore_active_commits.on_change(|ctx, old, new| {
        let trigger = match (old, new) {
            (Some(o), Some(n)) => {
                o.status.restored_from != n.status.restored_from || o.status.blocked_dry_sha != n.status.blocked_dry_sha
            }
            _ => true,
        };
        if !trigger {
            return;
        }
        let r = new.or(old).unwrap();
        if r.spec.promotion_strategy_ref.name.is_empty() || r.spec.branch.is_empty() {
            return;
        }
        let name = ctp_name(&r.spec.promotion_strategy_ref.name, &r.spec.branch);
        ctx.enqueue(ControllerId::ChangeTransferPolicy, ObjectKey::new(k8s::namespace_of(&r.metadata), name));
    });
}

fn ready_of(pr: &PullRequest) -> Option<&Condition> {
    pr.status.conditions.iter().find(|c| c.type_ == READY)
}

/// CTP-72: whether a PullRequest change triggers its CTP.
fn pr_triggers(old: Option<&PullRequest>, new: Option<&PullRequest>) -> bool {
    let (o, n) = match (old, new) {
        (Some(o), Some(n)) => (o, n),
        _ => return true,
    };
    let gen = |p: &PullRequest| p.metadata.generation.unwrap_or(0);
    let ready_status = |p: &PullRequest| ready_of(p).map(|c| c.status.clone());
    let caught_up =
        |p: &PullRequest| ready_of(p).map(|c| c.observed_generation.unwrap_or(0) == gen(p)).unwrap_or(false);
    gen(o) != gen(n)
        || has_finalizer(&o.metadata, FINALIZER_CTP_ON_PR) != has_finalizer(&n.metadata, FINALIZER_CTP_ON_PR)
        || o.status.state != n.status.state
        || o.status.merged_target_sha != n.status.merged_target_sha
        || (o.status.id.is_empty() && !n.status.id.is_empty())
        || ready_status(o) != ready_status(n)
        || (!caught_up(o) && caught_up(n))
}

pub struct ChangeTransferPolicyReconciler;

/// What an evaluation leaves for the end of the reconcile.
#[derive(Default)]
struct Out {
    /// CTP-19b children: the PullRequest of CTP-45..52, then the one CTP-55 looked at.
    pr_child: Option<PullRequest>,
    merge_child: Option<PullRequest>,
    /// CTP-18: an "ours" merge was pushed.
    conflict_resolved: bool,
    /// CTP-28: evaluate again right after the status write.
    again: bool,
}

#[async_trait]
impl Reconciler for ChangeTransferPolicyReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        let Some(c) = k8s::get_visible::<ChangeTransferPolicy>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        if is_terminating(&c.metadata) {
            // CTP-3
            if !has_finalizer(&c.metadata, FINALIZER_CTP) {
                return Ok(None);
            }
            // CTP-2
            let res = cleanup(&ctx, &c).await;
            if res.is_err() {
                status::finish(&ctx, &c, &c.status, &res, Readiness::Default).await?;
            }
            return res.map(|_| None);
        }
        // CTP-1
        let c = if has_finalizer(&c.metadata, FINALIZER_CTP) {
            c
        } else {
            match k8s::add_finalizer(&ctx, &c, FINALIZER_CTP).await {
                Ok(n) => n,
                Err(e) => {
                    let res = Err(Error::new(format!("failed to add finalizer: {}", api_error_text(&e))));
                    status::finish(&ctx, &c, &c.status, &res, Readiness::Default).await?;
                    return res.map(|_| None);
                }
            }
        };

        let mut st = c.status.clone();
        let mut out = Out::default();
        let mut res = evaluate(&ctx, &c, &mut st, &mut out).await;
        // CTP-76
        let mut requeue = None;
        if res.is_ok() && !out.conflict_resolved {
            match ctx.requeue_duration(Section::ChangeTransferPolicy) {
                Ok(d) => requeue = if d.is_zero() { None } else { Some(d) },
                Err(e) => res = Err(e),
            }
        }
        // CTP-19b
        let readiness = if out.conflict_resolved {
            Readiness::Default
        } else {
            let r1 = out
                .pr_child
                .as_ref()
                .and_then(|p| child_readiness("PullRequest", "PullRequestNotReady", &[Child::of(p)]));
            let r2 = out
                .merge_child
                .as_ref()
                .and_then(|p| child_readiness("PullRequest", "PullRequestNotReady", &[Child::of(p)]));
            match r2.or(r1) {
                Some((status, reason, message)) => Readiness::Explicit { status, reason, message },
                None => Readiness::Default,
            }
        };
        status::finish(&ctx, &c, &st, &res, readiness).await?;
        if out.conflict_resolved || out.again {
            return Ok(Some(Duration::ZERO));
        }
        Ok(requeue)
    }
}

/// CTP-2: clean-up of a Terminating CTP that still carries the cleanup finalizer.
async fn cleanup(ctx: &Arc<Context>, c: &ChangeTransferPolicy) -> Result<(), Error> {
    let ns = k8s::namespace_of(&c.metadata);
    let prefix = "failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy";
    // 1.
    let hname = ctph_name(k8s::name_of(&c.metadata));
    let visible = k8s::get_visible::<ChangeTransferPolicyHistory>(ctx, ns, &hname).await;
    let del = match visible {
        Ok(Some(_)) => k8s::delete_ignore_missing::<ChangeTransferPolicyHistory>(ctx, ns, &hname).await,
        Ok(None) => Ok(()),
        Err(e) => Err(e),
    };
    del.map_err(|e| {
        Error::from(e)
            .prefix(format!("failed to delete ChangeTransferPolicyHistory {}", go_quote(&hname)))
            .prefix(prefix)
    })?;
    // 2.
    let prs = list_ctp_prs(ctx, c).await.map_err(|e| {
        e.prefix("failed to list PullRequests for ChangeTransferPolicy deletion cleanup").prefix(prefix)
    })?;
    for pr in prs {
        if !has_finalizer(&pr.metadata, FINALIZER_CTP_ON_PR) {
            continue;
        }
        let name = k8s::name_of(&pr.metadata).to_string();
        release_pr(ctx, c, &pr).await.map_err(|e| {
            Error::from(e)
                .prefix(format!("failed to remove PullRequest finalizer for {}", go_quote(&name)))
                .prefix(prefix)
        })?;
    }
    // 3.
    k8s::remove_finalizer(ctx, c, FINALIZER_CTP)
        .await
        .map_err(|e| Error::new(format!("failed to remove finalizer: {}", api_error_text(&e))))?;
    Ok(())
}

async fn evaluate(
    ctx: &Arc<Context>,
    c: &ChangeTransferPolicy,
    st: &mut ChangeTransferPolicyStatus,
    out: &mut Out,
) -> Result<(), Error> {
    let ns = k8s::namespace_of(&c.metadata).to_string();
    // CTP-10
    ctx.check_instance_id()?;
    // CTP-11
    apply_history(ctx, c).await?;
    // CTP-12
    let access = open_repo(ctx, &ns, &c.spec.git_repository_ref.name, "").await?;
    let repo = access.repo.clone();
    repo.fetch_notes().await.wrap("failed to fetch git notes")?;
    // CTP-13
    handle_pr_deletion(ctx, c, repo.as_ref()).await.wrap("failed to handle PR finalizer removal")?;
    // CTP-14
    let prev = c.status.clone();
    compute_status(ctx, c, repo.as_ref(), st, out).await.wrap("failed to calculate ChangeTransferPolicy status")?;
    // CTP-16
    lifecycle_events(ctx, c, &prev, st).await;
    // CTP-17
    let restore = restore_handling(ctx, c, repo.as_ref(), st).await?;
    // CTP-18
    if resolve_conflicts(ctx, c, repo.as_ref(), st).await.wrap("failed to git merge for conflict resolution")? {
        out.conflict_resolved = true;
        return Ok(());
    }
    // CTP-19
    out.pr_child =
        set_promotion_state(ctx, c, repo.as_ref(), st, &restore).await.wrap("failed to set promotion state")?;
    // CTP-19a
    out.merge_child = merge_pull_request(ctx, c, st, &restore).await.wrap("failed to merge pull requests")?;
    Ok(())
}

// ------------------------------------------------------------------------------------- CTP-15

async fn apply_history(ctx: &Arc<Context>, c: &ChangeTransferPolicy) -> Result<(), Error> {
    let ns = k8s::namespace_of(&c.metadata);
    let cname = k8s::name_of(&c.metadata);
    let hname = ctph_name(cname);
    let mut labels: BTreeMap<String, String> = c.metadata.labels.clone().unwrap_or_default().into_iter().collect();
    labels.insert(LABEL_CHANGE_TRANSFER_POLICY.to_string(), safe_label(cname));
    labels.remove(LABEL_INSTANCE_ID);
    let mut body = k8s::apply_body::<ChangeTransferPolicyHistory>(ctx, ns, &hname, labels);
    body["metadata"]["ownerReferences"] = json!([k8s::controller_owner_ref(c)]);
    let mut spec = json!({
        "gitRepositoryRef": {"name": c.spec.git_repository_ref.name},
        "activeBranch": c.spec.active_branch,
    });
    if !c.spec.active_path.is_empty() {
        spec["activePath"] = json!(c.spec.active_path);
    }
    body["spec"] = spec;
    k8s::apply::<ChangeTransferPolicyHistory>(ctx, ns, &hname, &body, CTP_MANAGER).await.map_err(|e| {
        Error::from(e).prefix(format!("failed to apply ChangeTransferPolicyHistory {}", go_quote(&hname)))
    })?;
    Ok(())
}

// ------------------------------------------------------------------------------------- CTP-30

async fn handle_pr_deletion(ctx: &Arc<Context>, c: &ChangeTransferPolicy, repo: &dyn GitRepo) -> Result<(), Error> {
    let ns = k8s::namespace_of(&c.metadata);
    let prs = list_ctp_prs(ctx, c).await?;
    if prs.is_empty() {
        return Ok(());
    }
    if prs.len() > 1 {
        return Err(Error::new(too_many_prs(&prs)));
    }
    let Some(l) = k8s::get_visible::<PullRequest>(ctx, ns, k8s::name_of(&prs[0].metadata)).await? else {
        return Ok(());
    };
    if !is_terminating(&l.metadata) || !has_finalizer(&l.metadata, FINALIZER_CTP_ON_PR) {
        return Ok(());
    }
    let lname = k8s::name_of(&l.metadata).to_string();
    // 1. History note.
    let m = &l.status.merged_target_sha;
    if l.status.state == "merged" && !m.is_empty() {
        let message = l.spec.commit.as_ref().map(|x| x.message.clone()).unwrap_or_default();
        // The merge commit is on the active branch: make sure it is in the local copy.
        let _ = repo.branch_tip(&c.spec.active_branch).await;
        match repo.write_promotion_note(m, &message, &c.spec.active_path).await {
            Ok(r) => {
                if let Some((old, d)) = &r.snapshot_mismatch {
                    ctx.events
                        .emit_with_action(
                            c,
                            EventType::Warning,
                            "PromotionHistoryNoteMergeCommitSnapshotMismatch",
                            &format!(
                                "Promotion history merge commit snapshot mismatch for Pull Request {lname}: recorded dry SHA {} but merge commit carries {}; using the merge commit as the source of truth",
                                go_quote(old),
                                go_quote(d)
                            ),
                            "WritingPromotionHistoryNote",
                        )
                        .await;
                }
                if r.written {
                    ctx.enqueue(
                        ControllerId::ChangeTransferPolicyHistory,
                        ObjectKey::new(ns, ctph_name(k8s::name_of(&c.metadata))),
                    );
                }
            }
            Err(e) => {
                ctx.events
                    .emit_with_action(
                        c,
                        EventType::Warning,
                        "PromotionHistoryNoteFailed",
                        &format!("Failed to write promotion history note for Pull Request {lname}: {}", e.message),
                        "WritingPromotionHistoryNote",
                    )
                    .await;
                return Err(
                    e.prefix(format!("failed to write promotion history note for PullRequest {}", go_quote(&lname)))
                );
            }
        }
    }
    // 2. Release.
    let matches = c
        .status
        .pull_request
        .as_ref()
        .map(|p| p.id == l.status.id && p.state == l.status.state && p.merged_target_sha == l.status.merged_target_sha)
        .unwrap_or(false);
    if matches && pr_finalized(&l) {
        release_pr(ctx, c, &l)
            .await
            .map_err(|e| Error::from(e).prefix("failed to remove CTP finalizer from PullRequest"))?;
    }
    Ok(())
}

// ------------------------------------------------------------------------------------- CTP-20 .. CTP-28

async fn compute_status(
    ctx: &Arc<Context>,
    c: &ChangeTransferPolicy,
    repo: &dyn GitRepo,
    st: &mut ChangeTransferPolicyStatus,
    out: &mut Out,
) -> Result<(), Error> {
    let p = &c.spec.proposed_branch;
    let a = &c.spec.active_branch;
    let path = &c.spec.active_path;
    // CTP-20
    let p_sha = repo.branch_tip(p).await.map_err(|e| {
        let mut m = format!("failed to get SHAs for proposed branch {}: {}", go_quote(p), e.message);
        if e.message.contains("couldn't find remote ref") {
            m.push_str(
                " (this branch may not exist yet - check if your hydrator is running and has processed this branch)",
            );
        }
        Error { message: m, conflict: e.conflict }
    })?;
    let a_sha =
        repo.branch_tip(a).await.wrap_with(|| format!("failed to get SHAs for active branch {}", go_quote(a)))?;

    // CTP-21
    let meta_err = |e: Error| {
        e.prefix(format!("failed to get commit metadata for hydrated SHA {}", go_quote(&a_sha)))
            .prefix("failed to set commit metadata")
    };
    let active_dry = repo.dry_metadata(&a_sha, path).await.map_err(meta_err)?;
    let proposed_dry = repo.dry_metadata(&p_sha, path).await.map_err(meta_err)?;
    let mut active_h = repo.commit_metadata(&a_sha).await.map_err(meta_err)?;
    active_h.body = strip_promoter_trailers(&active_h.body);
    active_h.repo_url.clear();
    active_h.references.clear();
    let mut proposed_h = repo.commit_metadata(&p_sha).await.map_err(meta_err)?;
    proposed_h.repo_url.clear();
    proposed_h.references.clear();
    let note = repo.hydrator_note_dry_sha(&p_sha, &proposed_dry.sha).await.wrap("failed to set commit metadata")?;
    st.active.dry = active_dry;
    st.active.hydrated = active_h;
    st.proposed.dry = proposed_dry;
    st.proposed.hydrated = proposed_h;
    st.proposed.note = note.filter(|d| !d.is_empty()).map(|d| HydratorNote { dry_sha: d, ..Default::default() });

    // CTP-22
    if st.proposed.dry.sha.is_empty() && p_sha != a_sha {
        let mp = metadata_path(path);
        ctx.events
            .emit_with_action(
                c,
                EventType::Warning,
                "MissingProposedHydratorMetadata",
                &format!(
                    "Proposed branch {} has hydrated commit {} but no dry SHA from {}",
                    go_quote(p),
                    p_sha,
                    go_quote(&mp)
                ),
                "EvaluatingPromotion",
            )
            .await;
        let mut m = format!(
            "proposed branch {} has hydrated commit {} but no dry SHA from {} on that commit",
            go_quote(p),
            p_sha,
            go_quote(&mp)
        );
        if !path.is_empty() {
            m.push_str(&format!("; ensure the hydrator writes hydrator.metadata under activePath {}", go_quote(path)));
        }
        if let Some(n) = &st.proposed.note {
            m.push_str(&format!(" (git note reports dry SHA {}, confirming hydration ran)", n.dry_sha));
        }
        return Err(Error::new(m));
    }

    // CTP-25, CTP-26
    for (side, selectors) in
        [("active", &c.spec.active_commit_statuses), ("proposed", &c.spec.proposed_commit_statuses)]
    {
        let sha = if side == "active" { st.active.hydrated.sha.clone() } else { st.proposed.hydrated.sha.clone() };
        let (list, too_many) = side_commit_statuses(ctx, selectors, &sha);
        if side == "active" {
            st.active.commit_statuses = list;
        } else {
            st.proposed.commit_statuses = list;
        }
        if let Some(msg) = too_many {
            ctx.events
                .emit_with_action(
                    c,
                    EventType::Warning,
                    "TooManyMatchingSha",
                    &format!("There are too many matching SHAs for the {side} commit status"),
                    "EvaluatingPromotion",
                )
                .await;
            return Err(Error::new(format!("failed to set {side} commit status state: {msg}")));
        }
    }

    // CTP-28
    let prs = list_ctp_prs(ctx, c).await.wrap("failed to set pull request status state")?;
    match prs.len() {
        0 => {}
        1 => {
            let pr = &prs[0];
            if pr.status.id.is_empty() && pr.status.state.is_empty() {
                st.pull_request = None;
            } else {
                let mut s = st.pull_request.clone().unwrap_or_default();
                s.id = pr.status.id.clone();
                s.state = pr.status.state.clone();
                s.pr_creation_time = pr.status.pr_creation_time.clone();
                s.url = pr.status.url.clone();
                s.merged_target_sha = pr.status.merged_target_sha.clone();
                st.pull_request = Some(s);
                if is_terminating(&pr.metadata) && has_finalizer(&pr.metadata, FINALIZER_CTP_ON_PR) && pr_finalized(pr)
                {
                    out.again = true;
                }
            }
        }
        _ => return Err(Error::new(format!("failed to set pull request status state: {}", too_many_prs(&prs)))),
    }
    Ok(())
}

/// CTP-25: the commit status entries of one side and the too-many message of its last failing key.
fn side_commit_statuses(
    ctx: &Context,
    selectors: &[CommitStatusSelector],
    sha: &str,
) -> (Vec<CommitStatusPhase>, Option<String>) {
    let all = ctx.cache.commit_statuses.list();
    let mut list = Vec::new();
    let mut too_many = None;
    for sel in selectors {
        let k = &sel.key;
        let matches: Vec<&Arc<CommitStatus>> =
            all.iter().filter(|cs| k8s::label(&cs.metadata, LABEL_COMMIT_STATUS) == k && cs.spec.sha == sha).collect();
        match matches.len() {
            0 => list.push(CommitStatusPhase {
                key: k.clone(),
                phase: "pending".into(),
                description: "Waiting for status to be reported".into(),
                url: String::new(),
            }),
            1 => {
                let m = matches[0];
                list.push(CommitStatusPhase {
                    key: k.clone(),
                    phase: if m.spec.phase.is_empty() { "pending".into() } else { m.spec.phase.clone() },
                    url: m.spec.url.clone(),
                    description: m.spec.description.clone(),
                });
            }
            n => {
                list.push(CommitStatusPhase { key: k.clone(), phase: "pending".into(), ..Default::default() });
                let names: Vec<String> = matches
                    .iter()
                    .map(|m| format!("{}/{}", k8s::namespace_of(&m.metadata), k8s::name_of(&m.metadata)))
                    .collect();
                let mut msg =
                    format!("there are too many matching SHAs for the '{k}' commit status: {}", names[..2].join(", "));
                if n > 2 {
                    msg.push_str(&format!(", and {} more...", n - 2));
                }
                too_many = Some(msg);
            }
        }
    }
    (list, too_many)
}

// ------------------------------------------------------------------------------------- CTP-61

async fn lifecycle_events(
    ctx: &Context,
    c: &ChangeTransferPolicy,
    prev: &ChangeTransferPolicyStatus,
    cur: &ChangeTransferPolicyStatus,
) {
    for (t, reason, msg) in lifecycle_event_list(&c.spec.active_branch, prev, cur) {
        ctx.events.emit_with_action(c, t, reason, &msg, "Promoting").await;
    }
}

fn pending(s: &ChangeTransferPolicyStatus) -> bool {
    !s.proposed.dry.sha.is_empty() && s.proposed.dry.sha != s.active.dry.sha
}

/// CTP-61: the lifecycle Events, in order.
fn lifecycle_event_list(
    a: &str,
    prev: &ChangeTransferPolicyStatus,
    cur: &ChangeTransferPolicyStatus,
) -> Vec<(EventType, &'static str, String)> {
    let mut evs = Vec::new();
    let new = pending(cur) && (!pending(prev) || prev.proposed.dry.sha != cur.proposed.dry.sha);
    let d = &cur.proposed.dry.sha;
    if new {
        evs.push((
            EventType::Normal,
            "PromotionStarted",
            format!(
                "Promotion of dry sha {d} to environment branch {a} started (current active dry sha {})",
                cur.active.dry.sha
            ),
        ));
    }
    if pending(cur) {
        for cs in &cur.proposed.commit_statuses {
            if cs.phase == "success" {
                continue;
            }
            if !new {
                let old = prev
                    .proposed
                    .commit_statuses
                    .iter()
                    .find(|p| p.key == cs.key)
                    .map(|p| p.phase.as_str())
                    .unwrap_or("");
                if old == cs.phase {
                    continue;
                }
            }
            let t = if cs.phase == "failure" { EventType::Warning } else { EventType::Normal };
            evs.push((
                t,
                "PromotionBlocked",
                format!(
                    "Promotion of dry sha {d} to environment branch {a} is blocked: commit status {} is {}",
                    go_quote(&cs.key),
                    cs.phase
                ),
            ));
        }
    }
    let (pa, ca) = (&prev.active.dry.sha, &cur.active.dry.sha);
    if !pa.is_empty() && !ca.is_empty() && pa != ca {
        evs.push((
            EventType::Normal,
            "PromotionCompleted",
            format!("Environment branch {a} promoted to dry sha {ca} (previously {pa})"),
        ));
    }
    evs
}

// ------------------------------------------------------------------------------------- CTP-35 .. CTP-37

/// The restore situation of the active tip (CTP-37).
#[derive(Default)]
struct Restore {
    /// The restore gate is pending.
    pending: bool,
    /// Restore state of the active tip `T` (only computed when the gate is not pending).
    tip: RestoreState,
}

/// *RACs for C* (Terms), from the cache.
fn racs_for(ctx: &Context, c: &ChangeTransferPolicy) -> Vec<Arc<RestoreActiveCommit>> {
    let ns = k8s::namespace_of(&c.metadata);
    let cname = k8s::name_of(&c.metadata);
    ctx.cache
        .restore_active_commits
        .list_ns(ns)
        .into_iter()
        .filter(|r| !is_terminating(&r.metadata))
        .filter(|r| !r.spec.promotion_strategy_ref.name.is_empty() && !r.spec.branch.is_empty())
        .filter(|r| ctp_name(&r.spec.promotion_strategy_ref.name, &r.spec.branch) == cname)
        .collect()
}

async fn restore_handling(
    ctx: &Arc<Context>,
    c: &ChangeTransferPolicy,
    repo: &dyn GitRepo,
    st: &ChangeTransferPolicyStatus,
) -> Result<Restore, Error> {
    let ns = k8s::namespace_of(&c.metadata).to_string();
    let cname = k8s::name_of(&c.metadata).to_string();
    let t = st.active.hydrated.sha.clone();
    let a = &c.spec.active_branch;
    let path = &c.spec.active_path;
    let mut racs = racs_for(ctx, c);
    let mut tip_state: Option<RestoreState> = None;

    // CTP-35
    if !t.is_empty() {
        let mut kept = Vec::new();
        for r in racs {
            let rs = &r.status.active_sha;
            if rs.is_empty() || *rs == t {
                kept.push(r);
                continue;
            }
            match repo.is_ancestor(rs, &t).await {
                Ok(true) => {
                    let rname = k8s::name_of(&r.metadata).to_string();
                    ctx.events
                        .emit_with_action(
                            c,
                            EventType::Normal,
                            "RestoreSuperseded",
                            &format!("Deleted RestoreActiveCommit {rname}; its restore {rs} is behind active tip {t}"),
                            "Deleting",
                        )
                        .await;
                    k8s::delete_ignore_missing::<RestoreActiveCommit>(ctx, &ns, &rname)
                        .await
                        .map_err(|e| Error::from(e).prefix("failed to delete superseded RestoreActiveCommits"))?;
                }
                Ok(false) => kept.push(r),
                Err(e) if is_unknown_object_error(&e.message) => kept.push(r),
                Err(e) => return Err(e.prefix("failed to delete superseded RestoreActiveCommits")),
            }
        }
        racs = kept;
    }

    // CTP-36
    let mut created: Option<RestoreActiveCommit> = None;
    if !t.is_empty() && racs.is_empty() {
        let ts = repo.restore_state(&t, path).await.wrap("failed to adopt restore tip as RestoreActiveCommit")?;
        let f = ts.restored_from.clone();
        let adopt = ts.is_restore && !ts.unblocked && !f.is_empty();
        tip_state = Some(ts);
        if adopt {
            if let Some(ps_name) = owning_ps_name(&c.metadata) {
                k8s::get_required::<PromotionStrategy>(ctx, &ns, &ps_name).await.map_err(|e| {
                    e.prefix(format!(
                        "failed to get PromotionStrategy {} in namespace {}",
                        go_quote(&ps_name),
                        go_quote(&ns)
                    ))
                    .prefix("failed to adopt restore tip as RestoreActiveCommit")
                })?;
                let name = safe_name(&format!("{cname}-restore-{f}"));
                let mut labels = BTreeMap::new();
                labels.insert(LABEL_PROMOTION_STRATEGY.to_string(), safe_label(&ps_name));
                labels.insert(LABEL_CHANGE_TRANSFER_POLICY.to_string(), safe_label(&cname));
                labels.insert(LABEL_ENVIRONMENT.to_string(), safe_label(a));
                labels.extend(ctx.instance_labels());
                let mut rac = RestoreActiveCommit::new(
                    Some(&ns),
                    &name,
                    RestoreActiveCommitSpec {
                        promotion_strategy_ref: NameRef { name: ps_name.clone() },
                        branch: a.clone(),
                        sha: f.clone(),
                        block_environment: None,
                    },
                );
                rac.metadata.labels = Some(labels);
                let api: kube::Api<RestoreActiveCommit> = kube::Api::namespaced(ctx.client.clone(), &ns);
                match api.create(&kube::api::PostParams::default(), &rac).await {
                    Ok(o) => {
                        ctx.events
                            .emit_with_action(
                                c,
                                EventType::Normal,
                                "RestoreAdopted",
                                &format!("Created RestoreActiveCommit {name} for restore of {f} at tip {t}"),
                                "Adopting",
                            )
                            .await;
                        created = Some(o);
                    }
                    Err(kube::Error::Api(s)) if s.code == 409 => {}
                    Err(e) => return Err(Error::from(e).prefix("failed to adopt restore tip as RestoreActiveCommit")),
                }
            }
        }
    }

    // CTP-37
    let pending = racs.iter().any(|r| r.status.restored_from != r.spec.sha) || created.is_some();
    if pending {
        return Ok(Restore { pending: true, tip: tip_state.unwrap_or_default() });
    }
    let tip = match tip_state {
        Some(s) => s,
        None if t.is_empty() => RestoreState::default(),
        None => repo.restore_state(&t, path).await.wrap("failed to evaluate revert gate")?,
    };
    Ok(Restore { pending: false, tip })
}

// ------------------------------------------------------------------------------------- CTP-40

/// CTP-40: resolves conflicts; `Ok(true)` when an "ours" merge was pushed.
async fn resolve_conflicts(
    ctx: &Context,
    c: &ChangeTransferPolicy,
    repo: &dyn GitRepo,
    st: &ChangeTransferPolicyStatus,
) -> Result<bool, Error> {
    let p = &c.spec.proposed_branch;
    let a = &c.spec.active_branch;
    let p_sha = &st.proposed.hydrated.sha;
    let a_sha = &st.active.hydrated.sha;
    if p_sha == a_sha {
        return Ok(false);
    }
    let conflict = repo
        .has_conflict(a, a_sha, p, p_sha)
        .await
        .wrap_with(|| format!("failed to check for conflicts between branches {} and {}", go_quote(p), go_quote(a)))?;
    if !conflict {
        return Ok(false);
    }
    repo.resolve_conflict(a, a_sha, p, p_sha, &c.spec.active_path)
        .await
        .wrap_with(|| format!("failed to merge branches {} and {} with 'ours' strategy", go_quote(p), go_quote(a)))?;
    ctx.events
        .emit_with_action(
            c,
            EventType::Normal,
            "ResolvedConflict",
            &format!("Merged {a} into {p} with 'ours' strategy to resolve conflicts"),
            "ResolvingConflict",
        )
        .await;
    Ok(true)
}

// ------------------------------------------------------------------------------------- CTP-45 .. CTP-52

async fn set_promotion_state(
    ctx: &Arc<Context>,
    c: &ChangeTransferPolicy,
    repo: &dyn GitRepo,
    st: &ChangeTransferPolicyStatus,
    restore: &Restore,
) -> Result<Option<PullRequest>, Error> {
    let ns = k8s::namespace_of(&c.metadata).to_string();
    let a = &c.spec.active_branch;
    // CTP-45
    if st.proposed.dry.sha == st.active.dry.sha {
        if let Some(pr) = &st.pull_request {
            if !pr.id.is_empty() && pr.state == "open" {
                for p in list_ctp_prs(ctx, c).await? {
                    if !is_terminating(&p.metadata) {
                        ctx.enqueue(ControllerId::PullRequest, ObjectKey::of(&p));
                    }
                }
            }
        }
        return Ok(None);
    }
    // CTP-46
    if restore.pending {
        return Ok(None);
    }
    let t = &st.active.hydrated.sha;
    if restore.tip.is_restore {
        if !restore.tip.unblocked
            && !restore.tip.blocked_dry_sha.is_empty()
            && restore.tip.blocked_dry_sha == st.proposed.dry.sha
        {
            return Ok(None);
        }
        let ph = &st.proposed.hydrated.sha;
        let contained = ph == t
            || repo.is_ancestor(ph, t).await.wrap_with(|| {
                format!("failed to check whether proposed commit is contained in active branch {}", go_quote(a))
            })?;
        if contained {
            return Ok(None);
        }
    }
    // CTP-47
    let name = pull_request_name(ctx, c).await?;
    let existing = k8s::get_visible::<PullRequest>(ctx, &ns, &name).await?;
    // CTP-48
    if let Some(e) = &existing {
        if matches!(e.status.state.as_str(), "merged" | "closed" | "merged-or-closed") || is_terminating(&e.metadata) {
            return Ok(Some(e.clone()));
        }
    }
    // CTP-51, CTP-T1..T3, CTP-L1..L2
    let ps = match owning_ps_name(&c.metadata) {
        Some(psn) => Some(k8s::get_required::<PromotionStrategy>(ctx, &ns, &psn).await.map_err(|e| {
            e.prefix(format!("failed to get PromotionStrategy {} in namespace {}", go_quote(&psn), go_quote(&ns)))
                .prefix("failed to get PromotionStrategy for template")
        })?),
        None => None,
    };
    let mut cur = c.clone();
    cur.status = st.clone();
    let cfg = ctx.config()?;
    let tpl = &cfg.spec.pull_request.template;
    let data = template_data(&cur, ps.as_ref());
    let title = template::render("title", &tpl.title, &data, &[]).map_err(|e| {
        e.prefix("failed to render pull request title template").prefix("failed to template pull request")
    })?;
    let description = template::render("description", &tpl.description, &data, &[]).map_err(|e| {
        e.prefix("failed to render pull request description template").prefix("failed to template pull request")
    })?;
    let base = if tpl.commit_message.is_empty() {
        String::new()
    } else {
        template::render("commitMessage", &tpl.commit_message, &data, &[])
            .map_err(|e| {
                e.prefix("failed to render pull request commit message template")
                    .prefix("failed to template pull request commit message")
            })?
            .trim_end_matches('\n')
            .to_string()
    };
    let expr_labels =
        match c.spec.pull_request.as_ref().and_then(|p| p.labels.as_ref()).map(|l| l.expression.as_str()).unwrap_or("")
        {
            "" => None,
            src => Some(evaluate_labels(src, &cur, ps.as_ref()).map_err(|e| {
                e.prefix("failed to evaluate pull request labels expression")
                    .prefix("failed to evaluate pull request labels")
            })?),
        };
    // CTP-49
    let commit_message = match &existing {
        Some(e) => {
            let b = if base.is_empty() { format!("Promote to `{a}`") } else { base };
            format!("{b}\n\n{}", trailer_block(c, st, e))
        }
        None => base,
    };
    // CTP-50
    let fields = PrFields {
        git_repository: c.spec.git_repository_ref.name.clone(),
        title,
        description,
        source_branch: c.spec.proposed_branch.clone(),
        target_branch: a.clone(),
        commit_message,
        merge_sha: st.proposed.hydrated.sha.clone(),
        state: existing
            .as_ref()
            .map(|e| e.spec.state.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "open".into()),
        labels: match expr_labels {
            Some(l) => Some(l),
            None => existing.as_ref().and_then(|e| e.spec.labels.clone()),
        },
    };
    let body = pr_body(ctx, c, &name, &fields, true);
    let pr = k8s::apply::<PullRequest>(ctx, &ns, &name, &body, CTP_MANAGER)
        .await
        .map_err(|e| Error::from(e).prefix(format!("failed to apply PullRequest {}", go_quote(&name))))?;
    if existing.is_none() {
        ctx.events
            .emit_with_action(
                c,
                EventType::Normal,
                "PullRequestCreated",
                &format!("Pull Request {name} created"),
                "CreatingPullRequest",
            )
            .await;
    }
    Ok(Some(pr))
}

/// CTP-47: the PullRequest name.
async fn pull_request_name(ctx: &Context, c: &ChangeTransferPolicy) -> Result<String, Error> {
    let ns = k8s::namespace_of(&c.metadata);
    let repo_name = &c.spec.git_repository_ref.name;
    let gr = k8s::get_required::<GitRepository>(ctx, ns, repo_name)
        .await
        .wrap_with(|| format!("failed to get GitRepository {}", go_quote(repo_name)))?;
    let (new, legacy) = pr_names(&gr, &c.spec.proposed_branch, &c.spec.active_branch)?;
    if new == legacy || k8s::get_visible::<PullRequest>(ctx, ns, &new).await?.is_some() {
        return Ok(new);
    }
    if let Some(l) = k8s::get_visible::<PullRequest>(ctx, ns, &legacy).await? {
        if k8s::is_controlled_by(&l.metadata, c.metadata.uid.as_deref().unwrap_or("")) {
            return Ok(legacy);
        }
    }
    Ok(new)
}

/// CTP-47: (new name, legacy name).
fn pr_names(gr: &GitRepository, p: &str, a: &str) -> Result<(String, String), Error> {
    let s = &gr.spec;
    let (owner, repo) = if let Some(g) = &s.github {
        (g.owner.clone(), g.name.clone())
    } else if let Some(g) = &s.gitlab {
        (g.namespace.clone(), g.name.clone())
    } else if let Some(g) = &s.forgejo {
        (g.owner.clone(), g.name.clone())
    } else if let Some(g) = &s.gitea {
        (g.owner.clone(), g.name.clone())
    } else if let Some(g) = &s.fake {
        (g.owner.clone(), g.name.clone())
    } else if let Some(g) = &s.bitbucket_cloud {
        (g.owner.clone(), g.name.clone())
    } else if let Some(g) = &s.bitbucket_data_center {
        (g.project.clone(), g.name.clone())
    } else if let Some(g) = &s.azure_dev_ops {
        (g.project.clone(), g.name.clone())
    } else {
        return Err(Error::new("failed to get PullRequest name: unsupported git repository type"));
    };
    let s = format!("{owner}-{repo}-{p}-{a}");
    let stem = collapse_non_alnum(&s).to_lowercase();
    let hash = format!("{:x}", fnv1a32(format!("{}:{p}:{a}", k8s::name_of(&gr.metadata)).as_bytes()));
    Ok((safe_name_from_parts(&stem, &hash), safe_name(&s)))
}

/// CTP-49: the trailer block (each line ends with `\n`).
fn trailer_block(c: &ChangeTransferPolicy, st: &ChangeTransferPolicyStatus, e: &PullRequest) -> String {
    let mut t: BTreeMap<String, String> = BTreeMap::new();
    t.insert("Pull-request-id".into(), e.status.id.clone());
    t.insert("Pull-request-source-branch".into(), c.spec.proposed_branch.clone());
    t.insert("Pull-request-target-branch".into(), c.spec.active_branch.clone());
    let created = e
        .status
        .pr_creation_time
        .as_deref()
        .and_then(promoter_core::time::parse)
        .map(promoter_core::time::format_k8s)
        .unwrap_or_else(|| "0001-01-01T00:00:00Z".into());
    t.insert("Pull-request-creation-time".into(), created);
    t.insert("Pull-request-url".into(), e.status.url.clone());
    for (side, list) in [("active", &st.active.commit_statuses), ("proposed", &st.proposed.commit_statuses)] {
        for cs in list {
            t.insert(format!("Commit-status-{side}-{}-phase", cs.key), cs.phase.clone());
            t.insert(format!("Commit-status-{side}-{}-url", cs.key), cs.url.clone());
            if !cs.description.is_empty() {
                t.insert(format!("Commit-status-{side}-{}-description", cs.key), go_json_string(&cs.description));
            }
        }
    }
    t.insert("Sha-hydrated-active".into(), st.active.hydrated.sha.clone());
    t.insert("Sha-hydrated-proposed".into(), st.proposed.hydrated.sha.clone());
    t.insert("Sha-dry-active".into(), st.active.dry.sha.clone());
    t.insert("Sha-dry-proposed".into(), st.proposed.dry.sha.clone());
    let mut out = String::new();
    for (k, v) in t {
        out.push_str(&format!("{k}: {v}\n"));
    }
    out
}

/// CTP-T2: the template data root.
fn template_data(c: &ChangeTransferPolicy, ps: Option<&PromotionStrategy>) -> Value {
    let mut m = BTreeMap::new();
    m.insert("ChangeTransferPolicy".to_string(), value::object_from_resource(Some(c)));
    m.insert("PromotionStrategy".to_string(), value::object_from_resource(ps));
    Value::map(m)
}

/// CTP-L1, CTP-L2: evaluates the labels expression (errors without the common prefix).
fn evaluate_labels(src: &str, c: &ChangeTransferPolicy, ps: Option<&PromotionStrategy>) -> Result<Vec<String>, Error> {
    let ctp_ty = value::kind_type("ChangeTransferPolicy")
        .ok_or_else(|| Error::new("failed to compile expression: no type for ChangeTransferPolicy"))?;
    let ps_ty = value::kind_type("PromotionStrategy")
        .ok_or_else(|| Error::new("failed to compile expression: no type for PromotionStrategy"))?;
    let spec_ty = ctp_ty.field("Spec").map(|f| f.ty.clone()).unwrap_or(Type::Any);
    let status_ty = ctp_ty.field("Status").map(|f| f.ty.clone()).unwrap_or(Type::Any);
    let tenv =
        TypeEnv::new().with("Spec", spec_ty).with("Status", status_ty).with("PromotionStrategy", Type::Object(ps_ty));
    let prog = expr::compile(src, Some(&tenv), None).map_err(|e| e.prefix("failed to compile expression"))?;
    let obj = value::object_from_resource(Some(c));
    let (spec, status) = match &obj {
        Value::Object(o) => {
            (o.get("Spec").cloned().unwrap_or(Value::Nil), o.get("Status").cloned().unwrap_or(Value::Nil))
        }
        _ => (Value::Nil, Value::Nil),
    };
    let env =
        Env::new().with("Spec", spec).with("Status", status).with("PromotionStrategy", value::object_from_resource(ps));
    let v = prog.run(&env).map_err(|e| e.prefix("failed to evaluate expression"))?;
    labels_from_value(&v)
}

/// CTP-L2 result checks and CTP-L1 validation.
fn labels_from_value(v: &Value) -> Result<Vec<String>, Error> {
    let items = match v {
        Value::List(l) if l.elem == Type::Any => &l.items,
        other => return Err(Error::new(format!("expression must return []string, got {}", other.go_type()))),
    };
    let mut out = Vec::new();
    for (i, it) in items.iter().enumerate() {
        match it {
            Value::Str(s) => out.push(s.clone()),
            other => {
                return Err(Error::new(format!(
                    "expression must return []string, got {} at index {i}",
                    other.go_type()
                )))
            }
        }
    }
    validate_labels(&out).map_err(|m| Error::new(format!("expression returned invalid label names: {m}")))?;
    Ok(out)
}

fn validate_labels(labels: &[String]) -> Result<(), String> {
    if labels.len() > 10 {
        return Err(format!("at most 10 labels allowed, got {}", labels.len()));
    }
    for (i, l) in labels.iter().enumerate() {
        if l.is_empty() {
            return Err(format!("label at index {i} must not be empty"));
        }
        if l.chars().count() > 50 {
            return Err(format!("label {} exceeds maximum length of 50 characters", go_quote(l)));
        }
        if l.contains('\n') || l.contains('\r') || l.contains('\0') {
            return Err(format!(
                "label {} contains invalid characters (newlines and NUL are not allowed)",
                go_quote(l)
            ));
        }
        if labels[..i].contains(l) {
            return Err(format!("duplicate label {}", go_quote(l)));
        }
    }
    Ok(())
}

// ------------------------------------------------------------------------------------- CTP-55

async fn merge_pull_request(
    ctx: &Arc<Context>,
    c: &ChangeTransferPolicy,
    st: &ChangeTransferPolicyStatus,
    restore: &Restore,
) -> Result<Option<PullRequest>, Error> {
    // 1.
    if !st.proposed.commit_statuses.iter().all(|s| s.phase == "success") {
        return Ok(None);
    }
    // 2.
    if !c.spec.auto_merge.unwrap_or(true) {
        return Ok(None);
    }
    // 3.
    if restore.pending || (restore.tip.is_restore && !restore.tip.unblocked) {
        return Ok(None);
    }
    // 4.
    let prs = list_ctp_prs(ctx, c).await?;
    if prs.is_empty() {
        return Ok(None);
    }
    if prs.len() > 1 {
        return Err(Error::new(too_many_prs(&prs)));
    }
    let q = prs.into_iter().next().unwrap();
    let qname = k8s::name_of(&q.metadata).to_string();
    // 5.
    if q.status.state != "open" || q.spec.state != "open" || q.spec.merge_sha != st.proposed.hydrated.sha {
        return Ok(Some(q));
    }
    // 6.
    if q.status.id.is_empty() {
        if let Some(r) = ready_of(&q).filter(|r| r.status == "False") {
            return Err(Error::new(format!(
                "cannot merge PullRequest without an ID: PullRequest not ready: {}: {}",
                r.reason, r.message
            )));
        }
        return Err(Error::new(format!("cannot merge PullRequest {} without an ID", go_quote(&qname))));
    }
    let mut f = PrFields::from_existing(&q);
    f.state = "merged".into();
    let with_fin = has_finalizer(&q.metadata, FINALIZER_CTP_ON_PR) || !is_terminating(&q.metadata);
    let body = pr_body(ctx, c, &qname, &f, with_fin);
    let ns = k8s::namespace_of(&q.metadata).to_string();
    let merged = k8s::apply::<PullRequest>(ctx, &ns, &qname, &body, CTP_MANAGER)
        .await
        .map_err(|e| Error::from(e).prefix(format!("failed to apply PR {} state to merged", go_quote(&qname))))?;
    ctx.events
        .emit_with_action(
            c,
            EventType::Normal,
            "PullRequestMerged",
            &format!("Pull Request {qname} merged"),
            "MergingPullRequest",
        )
        .await;
    Ok(Some(merged))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn labels_validation() {
        assert!(validate_labels(&["a".into(), "b".into()]).is_ok());
        assert_eq!(validate_labels(&["a".into(), "".into()]).unwrap_err(), "label at index 1 must not be empty");
        assert_eq!(validate_labels(&["a".into(), "a".into()]).unwrap_err(), "duplicate label \"a\"");
        assert_eq!(
            validate_labels(&["x\ny".into()]).unwrap_err(),
            "label \"x\\ny\" contains invalid characters (newlines and NUL are not allowed)"
        );
        let long = "é".repeat(51);
        assert!(validate_labels(&[long]).unwrap_err().contains("exceeds maximum length of 50 characters"));
        let many: Vec<String> = (0..11).map(|i| i.to_string()).collect();
        assert_eq!(validate_labels(&many).unwrap_err(), "at most 10 labels allowed, got 11");
    }

    #[test]
    fn labels_values() {
        assert_eq!(labels_from_value(&Value::list(vec!["a".into()])).unwrap(), vec!["a".to_string()]);
        assert_eq!(labels_from_value(&Value::Nil).unwrap_err().message, "expression must return []string, got <nil>");
        assert_eq!(
            labels_from_value(&Value::Str("x".into())).unwrap_err().message,
            "expression must return []string, got string"
        );
        assert_eq!(
            labels_from_value(&Value::list(vec!["a".into(), Value::Int(1)])).unwrap_err().message,
            "expression must return []string, got int at index 1"
        );
        assert_eq!(
            labels_from_value(&Value::typed_list(vec!["a".into()], Type::Str)).unwrap_err().message,
            "expression must return []string, got []string"
        );
    }

    fn ctp() -> ChangeTransferPolicy {
        let mut c = ChangeTransferPolicy::new(Some("ns"), "demo-env-dev", Default::default());
        c.metadata.uid = Some("u".into());
        c.spec.active_branch = "environment/dev".into();
        c.spec.proposed_branch = "environment/dev-next".into();
        c.spec.git_repository_ref.name = "repo".into();
        c.spec.proposed_commit_statuses = vec![CommitStatusSelector { key: "dependents-successful".into() }];
        c
    }

    #[test]
    fn labels_expression() {
        let mut c = ctp();
        c.status.proposed.commit_statuses =
            vec![CommitStatusPhase { key: "k".into(), phase: "success".into(), ..Default::default() }];
        let r = evaluate_labels(
            "len(Status.Proposed.CommitStatuses) > 0 && all(Status.Proposed.CommitStatuses, {.Phase == 'success'}) ? ['lgtm', 'approved'] : []",
            &c,
            None,
        )
        .unwrap();
        assert_eq!(r, vec!["lgtm", "approved"]);
        let r = evaluate_labels("flatten([['promoter'], map(Spec.ProposedCommitStatuses, {.Key})])", &c, None).unwrap();
        assert_eq!(r, vec!["promoter", "dependents-successful"]);
        let e = evaluate_labels("Spec.Nope", &c, None).unwrap_err();
        assert!(e.message.starts_with("failed to compile expression: "), "{}", e.message);
        let e = evaluate_labels("[Spec.ProposedCommitStatuses[5].Key]", &c, None).unwrap_err();
        assert!(e.message.starts_with("failed to evaluate expression: "), "{}", e.message);
        let e = evaluate_labels("{'a': 1}", &c, None).unwrap_err();
        assert_eq!(e.message, "expression must return []string, got map[string]interface {}");
    }

    #[test]
    fn trailers() {
        let c = ctp();
        let mut st = ChangeTransferPolicyStatus::default();
        st.proposed.commit_statuses = vec![CommitStatusPhase {
            key: "dependents-successful".into(),
            phase: "success".into(),
            description: "ok <go>".into(),
            url: String::new(),
        }];
        st.active.hydrated.sha = "3333".into();
        st.proposed.hydrated.sha = "4444".into();
        st.active.dry.sha = "1111".into();
        st.proposed.dry.sha = "2222".into();
        let mut e = PullRequest::new(Some("ns"), "pr", Default::default());
        e.status.id = "7".into();
        e.status.url = "http://scm.example/pr/7".into();
        let b = trailer_block(&c, &st, &e);
        assert_eq!(
            b,
            "Commit-status-proposed-dependents-successful-description: \"ok \\u003cgo\\u003e\"\n\
Commit-status-proposed-dependents-successful-phase: success\n\
Commit-status-proposed-dependents-successful-url: \n\
Pull-request-creation-time: 0001-01-01T00:00:00Z\n\
Pull-request-id: 7\n\
Pull-request-source-branch: environment/dev-next\n\
Pull-request-target-branch: environment/dev\n\
Pull-request-url: http://scm.example/pr/7\n\
Sha-dry-active: 1111\n\
Sha-dry-proposed: 2222\n\
Sha-hydrated-active: 3333\n\
Sha-hydrated-proposed: 4444\n"
        );
    }

    #[test]
    fn names() {
        let mut gr = GitRepository::new(Some("ns"), "my-repo", Default::default());
        gr.spec.github = Some(OwnerNameRepo { owner: "Acme".into(), name: "deploy".into() });
        let (new, legacy) = pr_names(&gr, "environment/dev-next", "environment/dev").unwrap();
        assert_eq!(legacy, safe_name("Acme-deploy-environment/dev-next-environment/dev"));
        let h = format!("{:x}", fnv1a32(b"my-repo:environment/dev-next:environment/dev"));
        assert_eq!(new, format!("acme-deploy-environment-dev-next-environment-dev-{h}"));
        let gr2 = GitRepository::new(Some("ns"), "x", Default::default());
        assert_eq!(
            pr_names(&gr2, "a", "b").unwrap_err().message,
            "failed to get PullRequest name: unsupported git repository type"
        );
    }

    #[test]
    fn templates_default() {
        let mut c = ctp();
        c.spec.active_branch = "environment/development".into();
        c.spec.active_path = "apps/demo".into();
        c.status.proposed.dry.sha = "bbbbbbbbbbbbbbbbbbbb".into();
        let data = template_data(&c, None);
        let t = "Promote {{ with .ChangeTransferPolicy.Spec.ActivePath }}`{{ . }}` {{ end }}({{ trunc 5 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }}) to `{{ .ChangeTransferPolicy.Spec.ActiveBranch }}`";
        assert_eq!(
            template::render("title", t, &data, &[]).unwrap(),
            "Promote `apps/demo` (bbbbb) to `environment/development`"
        );
        let d = "x{{ if .PromotionStrategy }} (PromotionStrategy `{{ .PromotionStrategy.Name }}`){{ end }}.";
        assert_eq!(template::render("description", d, &data, &[]).unwrap(), "x.");
        let ps = PromotionStrategy::new(Some("ns"), "demo", Default::default());
        let data = template_data(&c, Some(&ps));
        assert_eq!(template::render("description", d, &data, &[]).unwrap(), "x (PromotionStrategy `demo`).");
    }

    #[test]
    fn lifecycle() {
        let mut prev = ChangeTransferPolicyStatus::default();
        prev.active.dry.sha = "a1".into();
        prev.proposed.dry.sha = "a1".into();
        let mut cur = prev.clone();
        cur.proposed.dry.sha = "p2".into();
        cur.proposed.commit_statuses = vec![
            CommitStatusPhase { key: "k1".into(), phase: "pending".into(), ..Default::default() },
            CommitStatusPhase { key: "k2".into(), phase: "failure".into(), ..Default::default() },
            CommitStatusPhase { key: "k3".into(), phase: "success".into(), ..Default::default() },
        ];
        let evs = lifecycle_event_list("env/dev", &prev, &cur);
        assert_eq!(evs.len(), 3);
        assert_eq!(
            evs[0].2,
            "Promotion of dry sha p2 to environment branch env/dev started (current active dry sha a1)"
        );
        assert_eq!(evs[2].0, EventType::Warning);
        assert_eq!(
            evs[2].2,
            "Promotion of dry sha p2 to environment branch env/dev is blocked: commit status \"k2\" is failure"
        );
        // Same state again: nothing new.
        assert!(lifecycle_event_list("env/dev", &cur, &cur).is_empty());
        let mut done = cur.clone();
        done.active.dry.sha = "p2".into();
        let evs = lifecycle_event_list("env/dev", &cur, &done);
        assert_eq!(evs.len(), 1);
        assert_eq!(evs[0].2, "Environment branch env/dev promoted to dry sha p2 (previously a1)");
    }
}
