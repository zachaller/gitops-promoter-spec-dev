//! promoter-pullrequest: see ARCHITECTURE.md for ownership and interfaces.

pub mod commitstatus;
pub mod pullrequest;
pub mod webhook;

use promoter_core::Context;
use std::sync::Arc;

/// Registers every controller of this module (called once by the process before the caches start).
pub fn register(ctx: &Arc<Context>) {
    pullrequest::register(ctx);
    commitstatus::register(ctx);
}
