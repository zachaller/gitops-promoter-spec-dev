//! promoter-core: the foundation shared by every controller (see ARCHITECTURE.md).

pub mod cache;
pub mod config;
pub mod ctx;
pub mod duration;
pub mod errors;
pub mod events;
pub mod expr;
pub mod http;
pub mod jsonci;
pub mod k8s;
pub mod names;
pub mod queue;
pub mod scmresolve;
pub mod services;
pub mod status;
pub mod template;
pub mod time;
pub mod trailers;
pub mod types;
pub mod value;

pub use ctx::Context;
pub use errors::{Error, Result, Wrap};
pub use queue::{ControllerId, ObjectKey, Outcome, Reconciler};
