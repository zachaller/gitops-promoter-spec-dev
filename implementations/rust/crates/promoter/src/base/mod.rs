//! Foundation controllers: ControllerConfiguration, ScmProvider, ClusterScmProvider, GitRepository.

pub mod cc;
pub mod gitrepository;
pub mod scmprovider;

use promoter_core::Context;
use std::sync::Arc;

/// Registers the foundation controllers and their watches.
pub fn register(ctx: &Arc<Context>) {
    cc::register(ctx);
    scmprovider::register(ctx);
    gitrepository::register(ctx);
}

/// C-55 description for a blocked deletion. `prefix` is `<Kind> <namespace>/<name>` or `<Kind> <name>`.
pub fn deletion_blocked_message(prefix: &str, mut dependents: Vec<String>) -> String {
    dependents.sort_by(|a, b| a.as_bytes().cmp(b.as_bytes()));
    if dependents.len() == 1 {
        format!("{prefix} still has dependent resource: {}", dependents[0])
    } else {
        format!("{prefix} still has dependent resource {} and {} more", dependents[0], dependents.len() - 1)
    }
}
