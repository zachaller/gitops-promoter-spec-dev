//! PullRequest controller (pull-request.md). Rule IDs (PR-*) are quoted next to the code implementing them.
//!
//! Structure: `reconcile` reads the object, runs the deletion lane or the live lane, then writes the status
//! (PR-5, PR-70) with `status::finish`. The SCM-facing parts of both lanes are pure functions over a
//! `&dyn ScmClient` (`live_scm`, `deletion_scm`) so they can be unit-tested with a fake client; Events they
//! call for are collected and emitted before the status write.

use async_trait::async_trait;
use chrono::{DateTime, Utc};
use promoter_core::config::Section;
use promoter_core::events::EventType;
use promoter_core::k8s;
use promoter_core::names::FINALIZER_PULL_REQUEST;
use promoter_core::scmresolve::{self, ResolveError};
use promoter_core::services::{PullRequestState, ScmClient};
use promoter_core::status::{self, Readiness};
use promoter_core::types::{PullRequest, PullRequestStatus};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::Duration;

/// Registers the controller and the watches that trigger it (PR-80).
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::PullRequest, Arc::new(PullRequestReconciler));
    ctx.cache.pull_requests.on_change(|ctx, old, new| {
        let Some(new) = new else { return };
        if should_trigger(old.map(|o| o.as_ref()), new) {
            ctx.enqueue(ControllerId::PullRequest, ObjectKey::of(new.as_ref()));
        }
    });
}

/// PR-80 items 1 to 6 (item 7, the CTP's wake-up, is an explicit enqueue by that controller). PR-84: any
/// other change (status writes by anyone, labels, annotations) does not trigger an evaluation.
pub fn should_trigger(old: Option<&PullRequest>, new: &PullRequest) -> bool {
    let Some(old) = old else { return true }; // 1. created (or seen at start-up / became visible)
    if old.metadata.generation != new.metadata.generation {
        return true; // 2.
    }
    let old_term = k8s::is_terminating(&old.metadata);
    let new_term = k8s::is_terminating(&new.metadata);
    if !old_term && new_term {
        return true; // 3.
    }
    if !is_terminal(old) && is_terminal(new) {
        return true; // 4.
    }
    if new_term {
        if !is_finalized(&old.status) && is_finalized(&new.status) {
            return true; // 5.
        }
        let n = |p: &PullRequest| p.metadata.finalizers.as_ref().map(|f| f.len()).unwrap_or(0);
        if n(old) != n(new) {
            return true; // 6.
        }
    }
    false
}

pub struct PullRequestReconciler;

#[async_trait]
impl Reconciler for PullRequestReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // PR-4: a missing object: do nothing.
        let Some(obj) = k8s::get_visible::<PullRequest>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut periodic: Option<Duration> = None;
        let res = evaluate(&ctx, &obj, &mut st, &mut periodic).await;
        // PR-5 / PR-70 / PR-71: always write the status (also after errors); a vanished object is skipped.
        status::finish(&ctx, &obj, &st, &res, Readiness::Default).await?;
        Ok(periodic.filter(|d| !d.is_zero()))
    }
}

// ------------------------------------------------------------------------------------------ terms

/// *Terminal*: `spec.state` is `closed`, or `status.state` is `merged`, `closed` or `merged-or-closed`.
pub fn is_terminal(pr: &PullRequest) -> bool {
    pr.spec.state == "closed" || matches!(pr.status.state.as_str(), "merged" | "closed" | "merged-or-closed")
}

/// *Finalized* (only used for Terminating objects).
pub fn is_finalized(st: &PullRequestStatus) -> bool {
    st.id.is_empty()
        || st.state == "closed"
        || st.state == "unknown"
        || (st.state == "merged" && !st.merged_target_sha.is_empty())
}

/// *Digest*: SHA-256 of title, a 0x00 byte, description; lower-case hex.
pub fn digest(title: &str, description: &str) -> String {
    let mut h = Sha256::new();
    h.update(title.as_bytes());
    h.update([0u8]);
    h.update(description.as_bytes());
    h.finalize().iter().map(|b| format!("{b:02x}")).collect()
}

/// *Synced*.
pub fn is_synced(pr: &PullRequest, st: &PullRequestStatus) -> bool {
    !st.scm_synced_spec_digest.is_empty() && st.scm_synced_spec_digest == digest(&pr.spec.title, &pr.spec.description)
}

fn set_of(l: &Option<Vec<String>>) -> BTreeSet<&str> {
    l.as_ref().map(|v| v.iter().map(|s| s.as_str()).collect()).unwrap_or_default()
}

/// *Label sets equal* (order ignored, absent = empty).
pub fn labels_equal(spec: &Option<Vec<String>>, applied: &Option<Vec<String>>) -> bool {
    set_of(spec) == set_of(applied)
}

fn spec_state_open(pr: &PullRequest) -> bool {
    // The CRD defaults spec.state to `open`; an absent value counts as open.
    pr.spec.state.is_empty() || pr.spec.state == "open"
}

// ------------------------------------------------------------------------------------------ evaluation

/// An Event to emit (collected by the SCM steps, emitted before the status write).
#[derive(Clone, Debug, PartialEq)]
pub struct PendingEvent {
    pub type_: EventType,
    pub reason: &'static str,
    pub message: String,
    pub action: &'static str,
}

async fn emit_all(ctx: &Context, obj: &PullRequest, events: Vec<PendingEvent>) {
    for e in events {
        ctx.events.emit_with_action(obj, e.type_, e.reason, &e.message, e.action).await;
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    obj: &PullRequest,
    st: &mut PullRequestStatus,
    periodic: &mut Option<Duration>,
) -> Result<(), Error> {
    // PR-4: instance ID (C-25).
    ctx.check_instance_id()?;
    if k8s::is_terminating(&obj.metadata) {
        deletion_lane(ctx, obj, st).await
    } else {
        live_lane(ctx, obj, st, periodic).await
    }
}

/// PR-81: the live requeue duration, read when the evaluation ends in PR-22, PR-24..PR-27.
fn requeue(ctx: &Context) -> Result<Duration, Error> {
    ctx.requeue_duration(Section::PullRequest).map_err(|e| e.prefix("failed to get pull request requeue duration"))
}

/// Builds the SCM client for `obj`. `deleting` selects the PR-14 texts for missing objects.
async fn scm_client(ctx: &Arc<Context>, obj: &PullRequest, deleting: bool) -> Result<Arc<dyn ScmClient>, Error> {
    let ns = k8s::namespace_of(&obj.metadata);
    let scm = match scmresolve::resolve(ctx, ns, &obj.spec.git_repository_ref.name).await {
        Ok(s) => s,
        Err(e) => return Err(resolve_error(e, deleting)),
    };
    // PR-3: client-building errors (unsupported provider, SCM-6) are used without a prefix.
    ctx.scm().client(ctx, &scm).await
}

/// PR-3 / PR-14 texts of a failed resolution.
pub fn resolve_error(e: ResolveError, deleting: bool) -> Error {
    if deleting {
        if let Some((typ, name)) = &e.missing {
            return Error::new(format!(
                "this PullRequest cannot close its SCM pull request because {typ} \"{name}\" is missing - either restore that resource or remove the pullrequest.promoter.argoproj.io/finalizer finalizer from this PullRequest and manually close the SCM pull request if it is not already closed"
            ));
        }
        if is_missing_text(&e.message) {
            return Error::new(
                "this PullRequest cannot close its SCM pull request because a required dependency was not found - either restore the missing resource or remove the pullrequest.promoter.argoproj.io/finalizer finalizer from this PullRequest and manually close the SCM pull request if it is not already closed",
            );
        }
    }
    Error::new(format!("failed to get PullRequest provider: {}", e.message))
}

/// A resolution failure caused by a missing object whose identity is unknown.
fn is_missing_text(msg: &str) -> bool {
    msg.ends_with(" not found") && (msg.starts_with("failed to get ") || msg.starts_with("secret from "))
}

// ------------------------------------------------------------------------------------------ deletion lane

async fn deletion_lane(ctx: &Arc<Context>, obj: &PullRequest, st: &mut PullRequestStatus) -> Result<(), Error> {
    // PR-10: Released.
    if !k8s::has_finalizer(&obj.metadata, FINALIZER_PULL_REQUEST) {
        return Ok(());
    }
    // PR-11: Finalized: remove our finalizer, no SCM call.
    if is_finalized(&obj.status) {
        k8s::remove_finalizer(ctx, obj, FINALIZER_PULL_REQUEST)
            .await
            .map_err(|e| Error::from(e).prefix("failed to remove finalizer"))?;
        return Ok(());
    }
    // PR-12 / PR-14.
    let client = scm_client(ctx, obj, true).await?;
    let mut events = Vec::new();
    let res = deletion_scm(client.as_ref(), obj, st, &mut events).await;
    emit_all(ctx, obj, events).await;
    // Our finalizer stays: the new status is written first; PR-80.5 triggers PR-11.
    res
}

/// PR-12 (SCM part of the deletion lane): *get pull request*, then the table.
pub async fn deletion_scm(
    client: &dyn ScmClient,
    obj: &PullRequest,
    st: &mut PullRequestStatus,
    events: &mut Vec<PendingEvent>,
) -> Result<(), Error> {
    let id = obj.status.id.clone();
    let before = obj.status.state.as_str();
    let info = client.get_pull_request(&id).await.map_err(|e| e.prefix("failed to get pull request"))?;
    let Some(info) = info else {
        st.state = "unknown".into();
        return Ok(());
    };
    match info.state {
        PullRequestState::Closed => {
            if before == "merged" {
                return Err(Error::new(format!("pull request \"{id}\" was merged, but the SCM reports it closed")));
            }
            st.state = "closed".into();
            Ok(())
        }
        PullRequestState::Open => {
            if before == "merged" {
                return Err(Error::new(format!(
                    "pull request \"{id}\" was merged, but the SCM still reports it open, waiting for the SCM to complete the merge"
                )));
            }
            if before == "merged-or-closed" {
                // PR-13
                return Err(Error::new(format!(
                    "pull request \"{id}\" is open on the SCM, but the open pull request lookup did not find it; refusing to close it, since that would start a create/close loop. This is a bug in the SCM provider or the promoter: please report it. To clear it, close the pull request on the SCM"
                )));
            }
            client.close_pull_request(&id).await.map_err(|e| e.prefix("failed to close pull request"))?;
            st.state = "closed".into();
            events.push(PendingEvent {
                type_: EventType::Normal,
                reason: "PullRequestClosed",
                message: format!("Pull Request {} closed", k8s::name_of(&obj.metadata)),
                action: "ClosingPullRequest",
            });
            Ok(())
        }
        PullRequestState::Merged => {
            st.state = "merged".into();
            if st.merged_target_sha.is_empty() {
                // PR-72: never replaced once set.
                st.merged_target_sha = info.merged_target_sha.clone();
            }
            if info.merged_target_sha.is_empty() && st.merged_target_sha.is_empty() {
                return Err(Error::new(format!("merged pull request \"{id}\" missing mergedTargetSha after Get")));
            }
            Ok(())
        }
    }
}

// ------------------------------------------------------------------------------------------ live lane

async fn live_lane(
    ctx: &Arc<Context>,
    obj: &PullRequest,
    st: &mut PullRequestStatus,
    periodic: &mut Option<Duration>,
) -> Result<(), Error> {
    // PR-20: add our finalizer first (before any SCM call, even if the provider cannot be resolved).
    if !k8s::has_finalizer(&obj.metadata, FINALIZER_PULL_REQUEST) {
        k8s::add_finalizer(ctx, obj, FINALIZER_PULL_REQUEST)
            .await
            .map_err(|e| Error::from(e).prefix("failed to add finalizer"))?;
    }
    // PR-21: Terminal: delete the object, no SCM call, no periodic evaluation.
    if is_terminal(obj) {
        let ns = k8s::namespace_of(&obj.metadata);
        k8s::delete_ignore_missing::<PullRequest>(ctx, ns, k8s::name_of(&obj.metadata))
            .await
            .map_err(|e| Error::from(e).prefix("failed to delete PullRequest"))?;
        return Ok(());
    }
    // PR-22: skip.
    if should_skip(obj) {
        *periodic = Some(requeue(ctx)?);
        return Ok(());
    }
    // PR-23..PR-28.
    let client = scm_client(ctx, obj, false).await?;
    let ready_ok = ready_ok_at_start(obj);
    let mut events = Vec::new();
    let res = live_scm(client.as_ref(), obj, st, &mut events, ready_ok, Utc::now()).await;
    emit_all(ctx, obj, events).await;
    res?;
    *periodic = Some(requeue(ctx)?);
    Ok(())
}

/// PR-22.
pub fn should_skip(obj: &PullRequest) -> bool {
    spec_state_open(obj)
        && !obj.status.id.is_empty()
        && obj.metadata.generation.unwrap_or(0) > obj.status.observed_generation.unwrap_or(0)
        && is_synced(obj, &obj.status)
        && labels_equal(&obj.spec.labels, &obj.status.applied_labels)
}

/// PR-61: failure Events only when Ready was absent or True at the start of the evaluation.
fn ready_ok_at_start(obj: &PullRequest) -> bool {
    match obj.status.conditions.iter().find(|c| c.type_ == status::READY) {
        None => true,
        Some(c) => c.status == "True",
    }
}

/// `<err>` of PR-61: the operation's error without a `failed to ... pull request: ` prefix.
fn strip_prefix<'a>(msg: &'a str, prefix: &str) -> &'a str {
    let mut m = msg;
    while let Some(rest) = m.strip_prefix(prefix) {
        m = rest;
    }
    m
}

/// PR-23 to PR-28, PR-40 to PR-42 (SCM part of the live lane). `now` is the controller clock.
pub async fn live_scm(
    client: &dyn ScmClient,
    obj: &PullRequest,
    st: &mut PullRequestStatus,
    events: &mut Vec<PendingEvent>,
    ready_ok: bool,
    now: DateTime<Utc>,
) -> Result<(), Error> {
    let name = k8s::name_of(&obj.metadata).to_string();
    let spec = &obj.spec;
    // PR-23
    let found = client
        .find_open_pull_request(&spec.source_branch, &spec.target_branch)
        .await
        .map_err(|e| e.prefix("failed to check for open PR"))?;
    let Some(found) = found else {
        if obj.status.id.is_empty() {
            // PR-24: create.
            let id = match client
                .create_pull_request(&spec.title, &spec.source_branch, &spec.target_branch, &spec.description)
                .await
            {
                Ok(id) => id,
                Err(e) => {
                    let err = strip_prefix(&e.message, "failed to create pull request: ").to_string();
                    if ready_ok {
                        events.push(PendingEvent {
                            type_: EventType::Warning,
                            reason: "PullRequestCreateFailed",
                            message: format!("Failed to create pull request {name} on SCM: {err}"),
                            action: "CreatingPullRequest",
                        });
                    }
                    return Err(Error::new(format!("failed to create pull request: {err}")));
                }
            };
            st.id = id.clone();
            st.state = "open".into();
            st.pr_creation_time = Some(promoter_core::time::format_k8s(now));
            st.url = client
                .pull_request_url(&id)
                .map_err(|e| e.prefix("failed to get pull request URL").prefix("failed to create pull request"))?;
            st.scm_synced_spec_digest = digest(&spec.title, &spec.description);
            return Ok(());
        }
        // PR-25: merged or closed outside.
        events.push(PendingEvent {
            type_: EventType::Warning,
            reason: "PullRequestExternallyMergedOrClosed",
            message: format!(
                "Pull Request {name} (provider ID {}) was merged or closed directly on the SCM",
                obj.status.id
            ),
            action: "SyncingPullRequestState",
        });
        st.state = "merged-or-closed".into();
        return Ok(());
    };

    // PR-26: found.
    st.id = found.id.clone();
    st.state = "open".into();
    if let Some(t) = found.created_at {
        st.pr_creation_time = Some(promoter_core::time::format_k8s(t));
    }
    if let Some(reported) = &found.labels {
        st.applied_labels = refresh_labels(&spec.labels, &st.applied_labels, reported);
        // PR-40
    }
    st.url = client.pull_request_url(&st.id).map_err(|e| e.prefix("failed to get pull request URL"))?;
    let id = st.id.clone();

    if spec.state == "merged" {
        // PR-27: merge (label sync skipped, PR-42).
        let message = promoter_core::trailers::add_trailer(
            spec.commit.as_ref().map(|c| c.message.as_str()).unwrap_or(""),
            "Pull-request-merge-time",
            &promoter_core::time::format_k8s(now),
        )
        .await
        .map_err(|e| e.prefix("failed to add trailer to commit message").prefix("failed to merge pull request"))?;
        match client.merge_pull_request(&id, &message, &spec.merge_sha).await {
            Ok(sha) => {
                st.state = "merged".into();
                if st.merged_target_sha.is_empty() {
                    st.merged_target_sha = sha;
                }
                return Ok(());
            }
            Err(e) => {
                let err = strip_prefix(&e.message, "failed to merge pull request: ").to_string();
                if ready_ok {
                    events.push(PendingEvent {
                        type_: EventType::Warning,
                        reason: "PullRequestMergeFailed",
                        message: format!("Failed to merge pull request {name} on SCM: {err}"),
                        action: "MergingPullRequest",
                    });
                }
                return Err(Error::new(format!("failed to merge pull request: {err}")));
            }
        }
    }

    // PR-28: update when not Synced.
    if !is_synced(obj, st) {
        client.update_pull_request(&id, &spec.title, &spec.description).await.map_err(|e| {
            Error::new(format!(
                "failed to update pull request: {}",
                strip_prefix(&e.message, "failed to update pull request: ")
            ))
        })?;
        st.scm_synced_spec_digest = digest(&spec.title, &spec.description);
        events.push(PendingEvent {
            type_: EventType::Normal,
            reason: "PullRequestUpdated",
            message: format!("Pull Request {name} updated"),
            action: "UpdatingPullRequest",
        });
    }

    // PR-41 / PR-42: label sync.
    if !labels_equal(&spec.labels, &st.applied_labels) {
        let desired = set_of(&spec.labels);
        let applied = set_of(&st.applied_labels);
        let to_remove: Vec<String> = applied.difference(&desired).map(|s| s.to_string()).collect();
        let to_add: Vec<String> = desired.difference(&applied).map(|s| s.to_string()).collect();
        if !to_remove.is_empty() {
            client
                .remove_labels(&id, &to_remove)
                .await
                .map_err(|e| e.prefix("failed to remove pull request labels"))?;
        }
        if !to_add.is_empty() {
            client.add_labels(&id, &to_add).await.map_err(|e| e.prefix("failed to add pull request labels"))?;
        }
        st.applied_labels = spec.labels.clone().filter(|l| !l.is_empty());
    }
    Ok(())
}

/// PR-40: `managed` = spec ∪ applied; the reported labels that are managed, sorted (absent if none).
pub fn refresh_labels(
    spec: &Option<Vec<String>>,
    applied: &Option<Vec<String>>,
    reported: &[String],
) -> Option<Vec<String>> {
    let mut managed = set_of(spec);
    managed.extend(set_of(applied));
    if managed.is_empty() {
        return None;
    }
    let out: BTreeSet<&str> = reported.iter().map(|s| s.as_str()).filter(|s| managed.contains(s)).collect();
    if out.is_empty() {
        None
    } else {
        Some(out.into_iter().map(|s| s.to_string()).collect())
    }
}

#[cfg(test)]
mod tests;
