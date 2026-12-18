//! GitRepository controller (git-repository.md GR-1 .. GR-11).

use super::deletion_blocked_message;
use super::scmprovider::primary_trigger;
use async_trait::async_trait;
use promoter_core::errors::Error;
use promoter_core::events::EventType;
use promoter_core::k8s::{self, api_error_text, has_finalizer, is_terminating};
use promoter_core::names::FINALIZER_GIT_REPOSITORY;
use promoter_core::status::{self, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use std::sync::Arc;

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::GitRepository, Arc::new(GitRepositoryReconciler));
    ctx.cache.git_repositories.on_change(|ctx, old, new| {
        if let Some(n) = new {
            if primary_trigger(old.map(|o| &o.metadata), &n.metadata) {
                ctx.enqueue(ControllerId::GitRepository, ObjectKey::of(n.as_ref()));
            }
        }
    });
    // A PullRequest that disappears (or stops naming the repository) re-evaluates it (GR-1).
    ctx.cache.pull_requests.on_change(|ctx, old, new| {
        let Some(old) = old else { return };
        let same = new.map(|n| n.spec.git_repository_ref == old.spec.git_repository_ref).unwrap_or(false);
        if !same {
            ctx.enqueue(
                ControllerId::GitRepository,
                ObjectKey::new(
                    old.metadata.namespace.clone().unwrap_or_default(),
                    old.spec.git_repository_ref.name.clone(),
                ),
            );
        }
    });
}

struct GitRepositoryReconciler;

async fn evaluate(ctx: &Context, g: &GitRepository, blocked: &mut Option<String>) -> Result<bool, Error> {
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(&g.metadata);
    let name = k8s::name_of(&g.metadata);
    if is_terminating(&g.metadata) && has_finalizer(&g.metadata, FINALIZER_GIT_REPOSITORY) {
        let deps: Vec<String> = ctx
            .cache
            .pull_requests
            .list_ns(ns)
            .iter()
            .filter(|pr| pr.spec.git_repository_ref.name == name)
            .map(|pr| k8s::name_of(&pr.metadata).to_string())
            .collect();
        if !deps.is_empty() {
            let msg = deletion_blocked_message(&format!("GitRepository {ns}/{name}"), deps);
            *blocked = Some(msg.clone());
            return Err(Error::new(msg));
        }
        k8s::remove_finalizer(ctx, g, FINALIZER_GIT_REPOSITORY)
            .await
            .map_err(|e| Error::new(format!("failed to remove finalizer: {}", api_error_text(&e))))?;
        return Ok(true);
    }
    if !is_terminating(&g.metadata) && !has_finalizer(&g.metadata, FINALIZER_GIT_REPOSITORY) {
        k8s::add_finalizer(ctx, g, FINALIZER_GIT_REPOSITORY)
            .await
            .map_err(|e| Error::new(format!("failed to add finalizer: {}", api_error_text(&e))))?;
    }
    Ok(false)
}

#[async_trait]
impl Reconciler for GitRepositoryReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        let Some(g) = k8s::get_visible::<GitRepository>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut blocked = None;
        let res = evaluate(&ctx, &g, &mut blocked).await;
        if let Some(msg) = &blocked {
            ctx.events.emit(&g, EventType::Warning, "DeletionBlocked", msg).await;
        }
        if matches!(res, Ok(true)) {
            return Ok(None);
        }
        let res = res.map(|_| ());
        status::finish(&ctx, &g, &g.status, &res, Readiness::Default).await.map(|_| None)
    }
}
