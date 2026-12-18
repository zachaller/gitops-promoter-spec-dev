//! promoter-gates: see ARCHITECTURE.md for ownership and interfaces.

pub mod argocd;
pub mod common;
pub mod cron;
pub mod dependents;
pub mod gitgate;
pub mod remote;
pub mod scheduled;
pub mod selector;
pub mod timed;
pub mod webrequest;
pub mod wrhttp;

use promoter_core::Context;
use std::sync::Arc;

/// Registers every controller of this module (called once by the process before the caches start).
pub fn register(ctx: &Arc<Context>) {
    common::watch_children(ctx);
    argocd::register(ctx);
    gitgate::register(ctx);
    webrequest::register(ctx);
    scheduled::register(ctx);
    timed::register(ctx);
    dependents::register(ctx);
}
