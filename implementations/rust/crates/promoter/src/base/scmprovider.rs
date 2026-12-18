//! ScmProvider and ClusterScmProvider controllers (scm-provider.md SP-1 .. SP-21).

use super::deletion_blocked_message;
use async_trait::async_trait;
use promoter_core::errors::Error;
use promoter_core::events::EventType;
use promoter_core::k8s::{self, api_error_text, has_finalizer, is_not_found, is_terminating};
use promoter_core::names::*;
use promoter_core::status::{self, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use std::sync::Arc;

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::ScmProvider, Arc::new(ProviderReconciler { cluster: false }));
    if ctx.startup.cluster_scm_provider_enabled {
        ctx.add_controller(ControllerId::ClusterScmProvider, Arc::new(ProviderReconciler { cluster: true }));
    }
    ctx.cache.scm_providers.on_change(|ctx, old, new| {
        if let Some(n) = new {
            if primary_trigger(old.map(|o| &o.metadata), &n.metadata) {
                ctx.enqueue(ControllerId::ScmProvider, ObjectKey::of(n.as_ref()));
            }
        }
    });
    ctx.cache.cluster_scm_providers.on_change(|ctx, old, new| {
        if let Some(n) = new {
            if primary_trigger(old.map(|o| &o.metadata), &n.metadata) {
                ctx.enqueue(ControllerId::ClusterScmProvider, ObjectKey::of(n.as_ref()));
            }
        }
    });
    // A GitRepository that disappears (or stops naming a provider) re-evaluates that provider (SP-2).
    ctx.cache.git_repositories.on_change(|ctx, old, new| {
        let Some(old) = old else { return };
        let still_same = new.map(|n| n.spec.scm_provider_ref == old.spec.scm_provider_ref).unwrap_or(false);
        if still_same {
            return;
        }
        let r = &old.spec.scm_provider_ref;
        match r.kind.as_str() {
            "ClusterScmProvider" => ctx.enqueue(ControllerId::ClusterScmProvider, ObjectKey::new("", r.name.clone())),
            _ => ctx.enqueue(
                ControllerId::ScmProvider,
                ObjectKey::new(old.metadata.namespace.clone().unwrap_or_default(), r.name.clone()),
            ),
        }
    });
}

/// Creation, generation change, or the start of deletion.
pub fn primary_trigger(old: Option<&ObjectMeta>, new: &ObjectMeta) -> bool {
    match old {
        None => true,
        Some(o) => {
            o.generation != new.generation || (o.deletion_timestamp.is_none() && new.deletion_timestamp.is_some())
        }
    }
}

struct ProviderReconciler {
    cluster: bool,
}

/// A provider of either kind, reduced to what the controller needs.
struct Provider {
    name: String,
    namespace: String,
    meta: ObjectMeta,
    spec: ScmProviderSpec,
}

impl ProviderReconciler {
    fn kind(&self) -> &'static str {
        if self.cluster {
            "ClusterScmProvider"
        } else {
            "ScmProvider"
        }
    }
    fn provider_finalizer(&self) -> &'static str {
        if self.cluster {
            FINALIZER_CLUSTER_SCM_PROVIDER
        } else {
            FINALIZER_SCM_PROVIDER
        }
    }
    fn secret_finalizer(&self) -> &'static str {
        if self.cluster {
            FINALIZER_CLUSTER_SCM_PROVIDER_SECRET
        } else {
            FINALIZER_SCM_PROVIDER_SECRET
        }
    }
    fn secret_namespace(&self, ctx: &Context, p: &Provider) -> String {
        if self.cluster {
            ctx.controller_namespace.clone()
        } else {
            p.namespace.clone()
        }
    }

    /// Dependents (names as written in messages), sorted.
    fn dependents(&self, ctx: &Context, p: &Provider) -> Vec<String> {
        let mut out = Vec::new();
        if self.cluster {
            for r in ctx.cache.git_repositories.list() {
                if r.spec.scm_provider_ref.kind == "ClusterScmProvider" && r.spec.scm_provider_ref.name == p.name {
                    out.push(format!("{}/{}", k8s::namespace_of(&r.metadata), k8s::name_of(&r.metadata)));
                }
            }
        } else {
            for r in ctx.cache.git_repositories.list_ns(&p.namespace) {
                let kind = r.spec.scm_provider_ref.kind.as_str();
                if (kind.is_empty() || kind == "ScmProvider") && r.spec.scm_provider_ref.name == p.name {
                    out.push(k8s::name_of(&r.metadata).to_string());
                }
            }
        }
        out.sort_by(|a, b| a.as_bytes().cmp(b.as_bytes()));
        out
    }

    /// `spec.secretRef.name` of every sibling provider (including `p` unless `exclude_self`).
    fn sibling_secret_names(&self, ctx: &Context, p: &Provider, exclude_self: bool) -> Vec<String> {
        let mut out = Vec::new();
        if self.cluster {
            for s in ctx.cache.cluster_scm_providers.list() {
                if exclude_self && k8s::name_of(&s.metadata) == p.name {
                    continue;
                }
                if let Some(n) = s.spec.secret_name() {
                    out.push(n.to_string());
                }
            }
        } else {
            for s in ctx.cache.scm_providers.list_ns(&p.namespace) {
                if exclude_self && k8s::name_of(&s.metadata) == p.name {
                    continue;
                }
                if let Some(n) = s.spec.secret_name() {
                    out.push(n.to_string());
                }
            }
        }
        // The provider being evaluated is read fresh; make sure its own current ref counts.
        if !exclude_self {
            if let Some(n) = p.spec.secret_name() {
                out.push(n.to_string());
            }
        }
        out
    }

    async fn evaluate(
        &self,
        ctx: &Arc<Context>,
        p: &Provider,
        emit_blocked: &mut Option<String>,
    ) -> Result<bool, Error> {
        ctx.check_instance_id()?;
        let secret_ns = self.secret_namespace(ctx, p);
        // SP-5 deletion
        if is_terminating(&p.meta) && has_finalizer(&p.meta, self.provider_finalizer()) {
            let deps = self.dependents(ctx, p);
            if !deps.is_empty() {
                let prefix = if self.cluster {
                    format!("{} {}", self.kind(), p.name)
                } else {
                    format!("{} {}/{}", self.kind(), p.namespace, p.name)
                };
                let msg = deletion_blocked_message(&prefix, deps);
                *emit_blocked = Some(msg.clone());
                return Err(Error::new(msg));
            }
            if let Some(sname) = p.spec.secret_name() {
                match k8s::get_visible::<Secret>(ctx, &secret_ns, sname).await {
                    Ok(Some(secret)) => {
                        let shared = self.sibling_secret_names(ctx, p, true).iter().any(|n| n == sname);
                        if has_finalizer(&secret.metadata, self.secret_finalizer()) && !shared {
                            self.remove_secret_finalizer(ctx, &secret).await?;
                        }
                    }
                    Ok(None) => {}
                    Err(e) => return Err(Error::new(api_error_text(&e))),
                }
            }
            self.remove_provider_finalizer(ctx, p).await?;
            return Ok(true);
        }
        // SP-6
        if !is_terminating(&p.meta) && !has_finalizer(&p.meta, self.provider_finalizer()) {
            self.add_provider_finalizer(ctx, p).await?;
        }
        // SP-7
        if let Some(sname) = p.spec.secret_name() {
            match k8s::get_visible::<Secret>(ctx, &secret_ns, sname).await {
                Ok(Some(secret)) => {
                    if !is_terminating(&secret.metadata) && !has_finalizer(&secret.metadata, self.secret_finalizer()) {
                        let mut list = secret.metadata.finalizers.clone().unwrap_or_default();
                        list.push(self.secret_finalizer().to_string());
                        k8s::patch_finalizers(ctx, &secret, list).await.map_err(|e| {
                            Error::new(format!("failed to ensure Secret finalizer: {}", api_error_text(&e)))
                        })?;
                    }
                }
                Ok(None) => {}
                Err(e) => return Err(Error::new(format!("failed to ensure Secret finalizer: {}", api_error_text(&e)))),
            }
        }
        // SP-8
        let referenced = self.sibling_secret_names(ctx, p, false);
        let mut errors = Vec::new();
        for s in ctx.cache.secrets.list_ns(&secret_ns) {
            if !has_finalizer(&s.metadata, self.secret_finalizer()) {
                continue;
            }
            let sname = k8s::name_of(&s.metadata);
            if referenced.iter().any(|n| n == sname) {
                continue;
            }
            if let Err(e) = self.remove_secret_finalizer(ctx, &s).await {
                errors.push(e.message);
            }
        }
        if !errors.is_empty() {
            return Err(Error::new(format!("failed to remove stale Secret finalizers: {}", errors.join("; "))));
        }
        Ok(false)
    }

    async fn remove_secret_finalizer(&self, ctx: &Context, secret: &Secret) -> Result<(), Error> {
        let list: Vec<String> = secret
            .metadata
            .finalizers
            .clone()
            .unwrap_or_default()
            .into_iter()
            .filter(|f| f != self.secret_finalizer())
            .collect();
        match k8s::patch_finalizers(ctx, secret, list).await {
            Ok(_) => Ok(()),
            Err(e) if is_not_found(&e) => Ok(()),
            Err(e) => Err(Error::new(format!(
                "failed to remove finalizer from Secret {}/{}: {}",
                k8s::namespace_of(&secret.metadata),
                k8s::name_of(&secret.metadata),
                api_error_text(&e)
            ))),
        }
    }

    async fn add_provider_finalizer(&self, ctx: &Context, p: &Provider) -> Result<(), Error> {
        let r = if self.cluster {
            let obj = ClusterScmProvider { metadata: p.meta.clone(), spec: p.spec.clone(), ..Default::default() };
            k8s::add_finalizer(ctx, &obj, self.provider_finalizer()).await.map(|_| ())
        } else {
            let obj = ScmProvider { metadata: p.meta.clone(), spec: p.spec.clone(), ..Default::default() };
            k8s::add_finalizer(ctx, &obj, self.provider_finalizer()).await.map(|_| ())
        };
        r.map_err(|e| Error::new(format!("failed to add finalizer: {}", api_error_text(&e))))
    }

    async fn remove_provider_finalizer(&self, ctx: &Context, p: &Provider) -> Result<(), Error> {
        let r = if self.cluster {
            let obj = ClusterScmProvider { metadata: p.meta.clone(), spec: p.spec.clone(), ..Default::default() };
            k8s::remove_finalizer(ctx, &obj, self.provider_finalizer()).await.map(|_| ())
        } else {
            let obj = ScmProvider { metadata: p.meta.clone(), spec: p.spec.clone(), ..Default::default() };
            k8s::remove_finalizer(ctx, &obj, self.provider_finalizer()).await.map(|_| ())
        };
        r.map_err(|e| Error::new(format!("failed to remove finalizer: {}", api_error_text(&e))))
    }
}

#[async_trait]
impl Reconciler for ProviderReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        if self.cluster {
            let Some(obj) = k8s::get_visible::<ClusterScmProvider>(&ctx, "", &key.name).await? else { return Ok(None) };
            let p = Provider {
                name: key.name.clone(),
                namespace: String::new(),
                meta: obj.metadata.clone(),
                spec: obj.spec.clone(),
            };
            let mut blocked = None;
            let res = self.evaluate(&ctx, &p, &mut blocked).await;
            if let Some(msg) = &blocked {
                ctx.events.emit(&obj, EventType::Warning, "DeletionBlocked", msg).await;
            }
            if matches!(res, Ok(true)) {
                return Ok(None); // finalizer removed: the provider is gone (SP-20)
            }
            let res = res.map(|_| ());
            status::finish(&ctx, &obj, &obj.status, &res, Readiness::Default).await.map(|_| None)
        } else {
            let Some(obj) = k8s::get_visible::<ScmProvider>(&ctx, &key.namespace, &key.name).await? else {
                return Ok(None);
            };
            let p = Provider {
                name: key.name.clone(),
                namespace: key.namespace.clone(),
                meta: obj.metadata.clone(),
                spec: obj.spec.clone(),
            };
            let mut blocked = None;
            let res = self.evaluate(&ctx, &p, &mut blocked).await;
            if let Some(msg) = &blocked {
                ctx.events.emit(&obj, EventType::Warning, "DeletionBlocked", msg).await;
            }
            if matches!(res, Ok(true)) {
                return Ok(None); // finalizer removed: the provider is gone (SP-20)
            }
            let res = res.map(|_| ());
            status::finish(&ctx, &obj, &obj.status, &res, Readiness::Default).await.map(|_| None)
        }
    }
}
