//! CommitStatus controller (commit-status.md Part 1, CS-*).

use async_trait::async_trait;
use promoter_core::events::EventType;
use promoter_core::k8s;
use promoter_core::scmresolve;
use promoter_core::services::CommitStatusRequest;
use promoter_core::status::{self, Readiness};
use promoter_core::types::{CommitStatus, CommitStatusStatus};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::sync::Arc;

/// Registers the controller and the watches that trigger it (CS-20, CS-22).
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::CommitStatus, Arc::new(CommitStatusReconciler));
    ctx.cache.commit_statuses.on_change(|ctx, old, new| {
        let Some(new) = new else { return };
        let trigger = match old {
            None => true, // created / present at start-up
            Some(old) => old.metadata.generation != new.metadata.generation,
        };
        if trigger {
            ctx.enqueue(ControllerId::CommitStatus, ObjectKey::of(new.as_ref()));
        }
    });
}

pub struct CommitStatusReconciler;

#[async_trait]
impl Reconciler for CommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // CS-1
        let Some(obj) = k8s::get_visible::<CommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let res = evaluate(&ctx, &obj, &mut st).await;
        // CS-9 / CS-10: on failure the previous sha/phase/id are kept.
        let st = if res.is_ok() { st } else { obj.status.clone() };
        status::finish(&ctx, &obj, &st, &res, Readiness::Default).await?;
        // CS-21: no periodic evaluation.
        Ok(None)
    }
}

/// CS-2.
pub fn already_published(obj: &CommitStatus) -> bool {
    let ready = obj.status.conditions.iter().find(|c| c.type_ == status::READY);
    obj.status.observed_generation == obj.metadata.generation
        && obj.metadata.generation.is_some()
        && obj.status.sha == obj.spec.sha
        && obj.status.phase == obj.spec.phase
        && ready.map(|c| c.status == "True").unwrap_or(false)
}

/// Whether `spec.publishTo` asks for SCM publishing (absent = CRD default `["scm"]`).
pub fn publishes_to_scm(obj: &CommitStatus) -> bool {
    match &obj.spec.publish_to {
        None => true,
        Some(l) => l.iter().any(|x| x == "scm"),
    }
}

async fn evaluate(ctx: &Arc<Context>, obj: &CommitStatus, st: &mut CommitStatusStatus) -> Result<(), Error> {
    let published = already_published(obj); // CS-2 (before anything changes)
    ctx.check_instance_id()?; // CS-3
    let spec = &obj.spec;
    if spec.sha.is_empty() || spec.phase.is_empty() {
        return Ok(()); // CS-4
    }
    if published {
        return Ok(()); // CS-5
    }
    let name = k8s::name_of(&obj.metadata).to_string();
    if !publishes_to_scm(obj) {
        // CS-6: Kubernetes only; never reads the GitRepository / provider / Secret.
        st.sha = spec.sha.clone();
        st.phase = spec.phase.clone();
        st.id = String::new();
    } else {
        // CS-7
        let ns = k8s::namespace_of(&obj.metadata);
        let scm = scmresolve::resolve(ctx, ns, &spec.git_repository_ref.name)
            .await
            .map_err(|e| Error::from(e).prefix("failed to get CommitStatus provider"))?;
        let client = ctx.scm().client(ctx, &scm).await.map_err(|e| e.prefix("failed to get CommitStatus provider"))?;
        let req = CommitStatusRequest {
            sha: spec.sha.clone(),
            name: spec.name.clone(),
            description: spec.description.clone(),
            phase: spec.phase.clone(),
            url: spec.url.clone(),
            current_id: obj.status.id.clone(),
            current_sha: obj.status.sha.clone(),
            current_phase: obj.status.phase.clone(),
        };
        let out = client
            .set_commit_status(&req)
            .await
            .map_err(|e| e.prefix(format!("failed to set CommitStatus state for \"{name}\"")))?;
        st.sha = spec.sha.clone();
        st.phase = if out.phase.is_empty() { spec.phase.clone() } else { out.phase };
        if let Some(id) = out.id {
            st.id = id;
        }
    }
    // CS-8
    ctx.events
        .emit(
            obj,
            EventType::Normal,
            "CommitStatusSet",
            &format!("Commit status {name} set to {} for hash {}", spec.phase, spec.sha),
        )
        .await;
    Ok(())
}
