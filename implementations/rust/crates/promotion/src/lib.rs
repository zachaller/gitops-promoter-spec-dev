//! promoter-promotion: see ARCHITECTURE.md for ownership and interfaces.

pub mod changetransferpolicy;
pub mod common;
pub mod ctphistory;
pub mod promotionstrategy;
pub mod restoreactivecommit;

use promoter_core::Context;
use std::sync::Arc;

/// Registers every controller of this module (called once by the process before the caches start).
pub fn register(ctx: &Arc<Context>) {
    promotionstrategy::register(ctx);
    changetransferpolicy::register(ctx);
    ctphistory::register(ctx);
    restoreactivecommit::register(ctx);
}
