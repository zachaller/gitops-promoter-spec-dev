//! promoter-gitscm (module M1): git access (git.md) and SCM API clients (scm.md, scm-*.md).
//! Implements the traits of `promoter_core::services` and installs them into the Context.

pub mod git;
pub mod gitcmd;
pub mod http;
pub mod scm;

use promoter_core::Context;
use std::sync::Arc;

/// Installs the git and SCM services (called once by the process before controllers start).
pub fn install(ctx: &Arc<Context>) {
    ctx.set_git_service(Arc::new(git::GitServiceImpl::new()));
    ctx.set_scm_service(Arc::new(scm::ScmServiceImpl::new()));
}
