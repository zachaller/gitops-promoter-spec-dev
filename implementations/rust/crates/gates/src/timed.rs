//! TimedCommitStatus controller (timed-commit-status.md).

use crate::common::{self, ChildSpec, TIMED};
use async_trait::async_trait;
use kube::Resource;
use promoter_core::config::Section;
use promoter_core::duration::{format_go_duration, parse_go_duration};
use promoter_core::k8s::{self};
use promoter_core::status;
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::Duration;

const ID: ControllerId = ControllerId::TimedCommitStatus;

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(TimedCommitStatusReconciler));
    // TCS-40
    common::watch_own::<TimedCommitStatus>(ctx, ID, |c| &c.cache.timed_commit_statuses);
    // TCS-41
    common::watch_promotion_strategies::<TimedCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.timed_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| match (o, n) {
            (Some(o), Some(n)) => {
                common::generation_changed(o, n) || common::env_status_changed(o, n, |e| e.active.hydrated.clone())
            }
            _ => true,
        },
    );
}

pub struct TimedCommitStatusReconciler;

#[async_trait]
impl Reconciler for TimedCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // TCS-1
        let Some(obj) = k8s::get_visible::<TimedCommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        let mut min_wait: Option<Duration> = None;
        let res = evaluate(&ctx, &obj, &mut st, &mut children, &mut min_wait).await;
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        // TCS-42
        let mut d = ctx.requeue_duration(Section::TimedCommitStatus).unwrap_or(Duration::from_secs(3600));
        if let Some(w) = min_wait {
            let w = (w + Duration::from_millis(50)).min(Duration::from_secs(60));
            if d.is_zero() || w < d {
                d = w;
            }
        }
        Ok(common::requeue(d))
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    t: &TimedCommitStatus,
    st: &mut TimedCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
    min_wait: &mut Option<Duration>,
) -> Result<(), Error> {
    // TCS-2
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(t.meta());
    // TCS-3
    let ps = common::get_ps(ctx, ns, &t.spec.promotion_strategy_ref.name)?;
    let prev = t.status.environments.clone();
    let mut envs = Vec::new();
    let mut keep = BTreeSet::new();
    let now = promoter_core::time::now();
    for e in &t.spec.environments {
        let b = &e.branch;
        // TCS-4.1
        let Some(pe) = common::ps_env(&ps, b) else { continue };
        let sha = pe.active.hydrated.sha.clone();
        if sha.is_empty() {
            continue;
        }
        let Some(ct_str) = pe.active.hydrated.commit_time.clone() else { continue };
        let Some(ct) = promoter_core::time::parse(&ct_str) else { continue };
        let d = parse_go_duration(&e.duration).map_err(|err| {
            Error::new(format!(
                "failed to parse duration {} for environment {}: {err}",
                promoter_core::names::go_quote(&e.duration),
                promoter_core::names::go_quote(b)
            ))
        })?;
        // TCS-4.2 / 4.3
        let elapsed = (now - ct).num_nanoseconds().unwrap_or(i64::MAX);
        let phase = if elapsed >= d { "success" } else { "pending" };
        let remaining = (d.saturating_sub(elapsed)).max(0);
        if phase == "pending" && remaining > 0 {
            let w = Duration::from_nanos(remaining as u64);
            *min_wait = Some(min_wait.map(|m| m.min(w)).unwrap_or(w));
        }
        envs.push(TimedEnvironmentStatus {
            branch: b.clone(),
            sha: sha.clone(),
            commit_time: promoter_core::time::format_k8s(ct),
            required_duration: format_go_duration(d),
            phase: phase.to_string(),
            at_most_duration_remaining: format_go_duration(remaining),
        });
        // TCS-20 / TCS-21
        let description = if phase == "success" {
            format!("Time-based gate requirement met for {b} environment")
        } else {
            format!("Waiting for {} duration gate to complete on {b} environment", format_go_duration(d))
        };
        let spec = ChildSpec {
            branch: b.clone(),
            key: t.spec.key.clone(),
            name: format!("{}/{b}", t.spec.key),
            sha,
            phase: phase.to_string(),
            description,
            url: String::new(),
            repo: ps.spec.git_repository_ref.name.clone(),
            publish_to: t.spec.publish_to.clone(),
        };
        let cs = match common::write_child(ctx, &TIMED, t, &spec).await {
            Ok(cs) => cs,
            Err(err) => {
                // Keep the entries whose CommitStatus was written (their phase Events were emitted).
                envs.pop();
                st.environments = envs;
                return Err(err);
            }
        };
        keep.insert(k8s::name_of(cs.meta()).to_string());
        children.push(cs);
        // TCS-30
        let old = prev.iter().find(|x| &x.branch == b).map(|x| x.phase.as_str());
        common::phase_event(ctx, t, &t.spec.key, b, old, phase).await;
    }
    st.environments = envs;
    // TCS-5 / TCS-25
    common::delete_orphans(ctx, &TIMED, t, &keep, &common::no_legacy).await?;
    Ok(())
}
