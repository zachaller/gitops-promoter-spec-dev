//! ControllerConfiguration controller (controller-configuration.md CC-1 .. CC-5, common.md C-28).

use async_trait::async_trait;
use promoter_core::names::CC_NAME;
use promoter_core::status::{self, Readiness};
use promoter_core::types::ControllerConfiguration;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

static EXITING: AtomicBool = AtomicBool::new(false);

fn live_id(cc: &ControllerConfiguration) -> Option<String> {
    cc.spec.instance_id.clone().filter(|s| !s.is_empty())
}

fn drifted(ctx: &Context, cc: &ControllerConfiguration) -> bool {
    live_id(cc) != ctx.instance_id
}

/// Stops the process (C-28): exit 0 within 30 seconds of the drift.
fn schedule_exit(delay: Duration) {
    if EXITING.swap(true, Ordering::SeqCst) {
        return;
    }
    tokio::spawn(async move {
        tokio::time::sleep(delay).await;
        tracing::warn!("ControllerConfiguration spec.instanceID drifted since startup; exiting");
        std::process::exit(0);
    });
}

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::ControllerConfiguration, Arc::new(CcReconciler));
    ctx.cache.controller_configurations.on_change(|ctx, old, new| {
        let Some(new) = new else { return };
        let key = ObjectKey::new(ctx.controller_namespace.clone(), CC_NAME);
        let gen_changed = match old {
            None => true,
            Some(o) => o.metadata.generation != new.metadata.generation,
        };
        if gen_changed {
            ctx.enqueue(ControllerId::ControllerConfiguration, key);
        }
        if drifted(ctx, new) {
            // The evaluation writes the status and exits; this is the safety net.
            schedule_exit(Duration::from_secs(10));
        }
    });
}

struct CcReconciler;

#[async_trait]
impl Reconciler for CcReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        let api: kube::Api<ControllerConfiguration> = kube::Api::namespaced(ctx.client.clone(), &key.namespace);
        let cc = match api.get_opt(&key.name).await {
            Ok(Some(cc)) => cc,
            Ok(None) => return Ok(None),
            Err(e) => return Err(e.into()),
        };
        let st = cc.status.clone();
        let res = status::finish(&ctx, &cc, &st, &Ok(()), Readiness::Default).await;
        if drifted(&ctx, &cc) {
            // CC-5: exit after the status write, whether or not it succeeded.
            EXITING.store(true, Ordering::SeqCst);
            ctx.shutdown.cancel();
            tracing::warn!("ControllerConfiguration spec.instanceID drifted since startup; exiting");
            tokio::time::sleep(Duration::from_millis(200)).await;
            std::process::exit(0);
        }
        res.map(|_| None)
    }
}
