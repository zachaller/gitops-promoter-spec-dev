//! Evaluation errors.
//!
//! Every evaluation error is ultimately a *description* string (common.md C-31: the Ready message is
//! `Reconciliation failed: <description>`). Specs give exact texts, so errors are plain strings built with
//! `format!` and prefixed with [`Wrap::wrap`] / [`Error::prefix`].

use std::fmt;

/// An evaluation error: the error description of common.md C-31.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Error {
    pub message: String,
    /// True when the failure was an API write conflict (HTTP 409). C-42 allows skipping the Ready
    /// transition Event then.
    pub conflict: bool,
}

impl Error {
    pub fn new(msg: impl Into<String>) -> Self {
        Error { message: msg.into(), conflict: false }
    }
    /// `"<prefix>: <self>"`.
    pub fn prefix(self, prefix: impl AsRef<str>) -> Self {
        Error { message: format!("{}: {}", prefix.as_ref(), self.message), conflict: self.conflict }
    }
    pub fn msg(&self) -> &str {
        &self.message
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for Error {}

impl From<String> for Error {
    fn from(s: String) -> Self {
        Error::new(s)
    }
}
impl From<&str> for Error {
    fn from(s: &str) -> Self {
        Error::new(s)
    }
}
impl From<kube::Error> for Error {
    fn from(e: kube::Error) -> Self {
        let conflict = matches!(&e, kube::Error::Api(s) if s.code == 409);
        Error { message: crate::k8s::api_error_text(&e), conflict }
    }
}
impl From<serde_json::Error> for Error {
    fn from(e: serde_json::Error) -> Self {
        Error::new(e.to_string())
    }
}

pub type Result<T, E = Error> = std::result::Result<T, E>;

/// Adds a prefix to an error: `res.wrap("failed to x")` turns `Err(e)` into `Err("failed to x: <e>")`.
pub trait Wrap<T> {
    fn wrap(self, prefix: impl AsRef<str>) -> Result<T>;
    fn wrap_with<F: FnOnce() -> String>(self, f: F) -> Result<T>;
}

impl<T, E: Into<Error>> Wrap<T> for std::result::Result<T, E> {
    fn wrap(self, prefix: impl AsRef<str>) -> Result<T> {
        self.map_err(|e| e.into().prefix(prefix))
    }
    fn wrap_with<F: FnOnce() -> String>(self, f: F) -> Result<T> {
        self.map_err(|e| e.into().prefix(f()))
    }
}

/// `bail!("...", args)` returns `Err(Error::new(format!(...)))`.
#[macro_export]
macro_rules! bail {
    ($($arg:tt)*) => { return Err($crate::errors::Error::new(format!($($arg)*))) };
}

/// `err!("...", args)` builds an `Error`.
#[macro_export]
macro_rules! err {
    ($($arg:tt)*) => { $crate::errors::Error::new(format!($($arg)*)) };
}
