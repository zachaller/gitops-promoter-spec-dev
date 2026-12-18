//! RestoreActiveCommit controller (restore-active-commit.md RAC-1 .. RAC-63).

use crate::common::open_repo;
use async_trait::async_trait;
use promoter_core::config::Section;
use promoter_core::errors::{Error, Wrap};
use promoter_core::events::EventType;
use promoter_core::k8s::{self, api_error_text, has_finalizer, is_terminating};
use promoter_core::names::*;
use promoter_core::services::RestoreError;
use promoter_core::status::{self, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use serde_json::json;
use std::sync::Arc;

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::RestoreActiveCommit, Arc::new(RacReconciler));
    // RAC-60
    ctx.cache.restore_active_commits.on_change(|ctx, old, new| {
        let Some(n) = new else { return };
        let trigger = match old {
            None => true,
            Some(o) => {
                o.metadata.generation != n.metadata.generation
                    || (o.metadata.deletion_timestamp.is_none() && n.metadata.deletion_timestamp.is_some())
            }
        };
        if trigger {
            ctx.enqueue(ControllerId::RestoreActiveCommit, ObjectKey::of(n.as_ref()));
        }
    });
}

fn blocks(r: &RestoreActiveCommit) -> bool {
    r.spec.block_environment.unwrap_or(true)
}

fn restored(r: &RestoreActiveCommit) -> bool {
    r.status.restored_from == r.spec.sha
}

/// How an evaluation ended (RAC-61).
enum End {
    /// RAC-7 blocking or RAC-8 success: periodic re-evaluation.
    Requeue,
    /// A self-delete path: no further evaluation.
    Deleted,
}

pub struct RacReconciler;

#[async_trait]
impl Reconciler for RacReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // RAC-1
        let Some(r) = k8s::get_visible::<RestoreActiveCommit>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        // RAC-3
        if is_terminating(&r.metadata) {
            if !has_finalizer(&r.metadata, FINALIZER_RAC) {
                return Ok(None);
            }
            if !blocks(&r) {
                unblock(&ctx, &r).await?;
            }
            k8s::remove_finalizer(&ctx, &r, FINALIZER_RAC)
                .await
                .map_err(|e| Error::new(format!("failed to remove finalizer: {}", api_error_text(&e))))?;
            return Ok(None);
        }
        let mut st = r.status.clone();
        let res = evaluate(&ctx, &r, &mut st).await;
        // RAC-61: the requeue duration is part of the evaluation result.
        let (res, requeue) = match res {
            Ok(End::Requeue) => match ctx.requeue_duration(Section::RestoreActiveCommit) {
                Ok(d) => (Ok(()), if d.is_zero() { None } else { Some(d) }),
                Err(e) => (Err(e.prefix("failed to get requeue duration for RestoreActiveCommit")), None),
            },
            Ok(End::Deleted) => (Ok(()), None),
            Err(e) => (Err(e), None),
        };
        // RAC-9
        status::finish(&ctx, &r, &st, &res, Readiness::Default).await?;
        Ok(requeue)
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    r: &RestoreActiveCommit,
    st: &mut RestoreActiveCommitStatus,
) -> Result<End, Error> {
    let ns = k8s::namespace_of(&r.metadata);
    let rname = k8s::name_of(&r.metadata);
    // RAC-2
    let r = if has_finalizer(&r.metadata, FINALIZER_RAC) {
        r.clone()
    } else {
        k8s::add_finalizer(ctx, r, FINALIZER_RAC)
            .await
            .map_err(|e| Error::new(format!("failed to add finalizer: {}", api_error_text(&e))))?
    };
    // RAC-4
    ctx.check_instance_id()?;
    // RAC-5
    let ps_name = &r.spec.promotion_strategy_ref.name;
    let branch = &r.spec.branch;
    let ps = k8s::get_required::<PromotionStrategy>(ctx, ns, ps_name)
        .await
        .wrap_with(|| format!("failed to get PromotionStrategy {}", go_quote(ps_name)))?;
    if !ps.spec.environments.iter().any(|e| &e.branch == branch) {
        return Err(Error::new(format!(
            "branch {} is not an environment on PromotionStrategy {}",
            go_quote(branch),
            go_quote(ps_name)
        )));
    }
    let cname = ctp_name(ps_name, branch);
    let ctp = k8s::get_required::<ChangeTransferPolicy>(ctx, ns, &cname).await.wrap_with(|| {
        format!(
            "failed to get ChangeTransferPolicy {} for PromotionStrategy {} branch {}",
            go_quote(&cname),
            go_quote(ps_name),
            go_quote(branch)
        )
    })?;
    // RAC-6
    let ctp_uid = ctp.metadata.uid.clone().unwrap_or_default();
    let owners = r.metadata.owner_references.clone().unwrap_or_default();
    if !owners.iter().any(|o| o.uid == ctp_uid) {
        let mut list = owners.clone();
        list.push(k8s::controller_owner_ref(&ctp));
        let patch = json!({"metadata": {"resourceVersion": r.metadata.resource_version, "ownerReferences": list}});
        k8s::merge_patch::<RestoreActiveCommit>(ctx, ns, rname, &patch).await.map_err(|e| {
            Error::from(e).prefix(format!("failed to set owner reference on RestoreActiveCommit {}", go_quote(rname)))
        })?;
    }
    // RAC-7
    if restored(&r) {
        if blocks(&r) {
            return Ok(End::Requeue);
        }
        unblock(ctx, &r).await?;
        k8s::delete_ignore_missing::<RestoreActiveCommit>(ctx, ns, rname).await.map_err(|e| {
            Error::from(e).prefix("failed to delete RestoreActiveCommit after blockEnvironment was set false")
        })?;
        return Ok(End::Deleted);
    }
    // RAC-8
    let a = &ctp.spec.active_branch;
    let s = &r.spec.sha;
    let access = open_repo(ctx, ns, &ctp.spec.git_repository_ref.name, "").await?;
    match access.repo.restore(a, &ctp.spec.active_path, s).await {
        Err(RestoreError::AlreadyReleased { tip, .. }) => {
            ctx.events
                .emit_with_action(
                    &r,
                    EventType::Normal,
                    "RestoreAlreadyReleased",
                    &format!("Deleted RestoreActiveCommit {rname}; active tip {tip} already carries Promoter-restore-unblocked-at"),
                    "Deleting",
                )
                .await;
            k8s::delete_ignore_missing::<RestoreActiveCommit>(ctx, ns, rname).await.map_err(|e| {
                Error::from(e).prefix(format!(
                    "failed to delete RestoreActiveCommit for already-unblocked tip {}",
                    go_quote(&tip)
                ))
            })?;
            Ok(End::Deleted)
        }
        Err(RestoreError::Other(e)) => Err(e.prefix(format!("failed to restore {} to {}", go_quote(a), go_quote(s)))),
        Ok(res) => {
            st.active_sha = res.active_sha.clone();
            st.blocked_dry_sha = res.blocked_dry_sha.clone();
            st.restored_from = s.clone();
            if res.unchanged {
                ctx.events
                    .emit_with_action(
                        &r,
                        EventType::Normal,
                        "AlreadyRestored",
                        &format!("{a} already matches {s} at {}; nothing was written", res.active_sha),
                        "Restoring",
                    )
                    .await;
            } else {
                ctx.events
                    .emit_with_action(
                        &r,
                        EventType::Normal,
                        "Restored",
                        &format!("Restored {a} to {s} as {}", res.active_sha),
                        "Restoring",
                    )
                    .await;
            }
            Ok(End::Requeue)
        }
    }
}

/// RAC-30: unblock `r`.
async fn unblock(ctx: &Arc<Context>, r: &RestoreActiveCommit) -> Result<(), Error> {
    let ns = k8s::namespace_of(&r.metadata);
    // 1.
    if !restored(r) || r.status.active_sha.is_empty() {
        return Ok(());
    }
    // 2.
    let ps_name = &r.spec.promotion_strategy_ref.name;
    if ps_name.is_empty() || r.spec.branch.is_empty() {
        return Err(Error::new(format!(
            "failed to resolve ChangeTransferPolicy for unblock: RestoreActiveCommit {} has empty promotionStrategyRef or branch",
            go_quote(k8s::name_of(&r.metadata))
        )));
    }
    let cname = ctp_name(ps_name, &r.spec.branch);
    let ctp = match k8s::get_visible::<ChangeTransferPolicy>(ctx, ns, &cname).await {
        Ok(Some(c)) => c,
        Ok(None) => return Ok(()),
        Err(e) => {
            return Err(Error::from(e)
                .prefix(format!("failed to get ChangeTransferPolicy {}", go_quote(&cname)))
                .prefix("failed to resolve ChangeTransferPolicy for unblock"))
        }
    };
    // 3.
    let access = open_repo(ctx, ns, &ctp.spec.git_repository_ref.name, " for unblock").await?;
    access.repo.fetch_notes().await.wrap("failed to fetch git notes for unblock")?;
    let sha = &r.status.active_sha;
    // Make sure the restore commit is in the local copy (it is on the active branch, or was pushed by us).
    let _ = access.repo.branch_tip(&ctp.spec.active_branch).await;
    let done = access
        .repo
        .unblock(sha, promoter_core::time::now())
        .await
        .wrap_with(|| format!("failed to stamp Promoter-restore-unblocked-at on {}", go_quote(sha)))?;
    // 4.
    if done {
        ctx.events
            .emit_with_action(
                r,
                EventType::Normal,
                "RestoreUnblocked",
                &format!("Stamped Promoter-restore-unblocked-at on {sha} so promotion may resume"),
                "Unblocking",
            )
            .await;
    }
    Ok(())
}
