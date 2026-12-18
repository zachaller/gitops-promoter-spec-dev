//! Time helpers. Kubernetes times are RFC 3339 strings with whole seconds (`2026-01-02T03:04:05Z`).

use chrono::{DateTime, SecondsFormat, Utc};

/// The current time.
pub fn now() -> DateTime<Utc> {
    Utc::now()
}

/// Formats as a Kubernetes time: RFC 3339, UTC, whole seconds, `Z`.
pub fn format_k8s(t: DateTime<Utc>) -> String {
    t.to_rfc3339_opts(SecondsFormat::Secs, true)
}

/// The current time as a Kubernetes time string.
pub fn now_k8s() -> String {
    format_k8s(now())
}

/// Parses an RFC 3339 time (any offset) into UTC.
pub fn parse(s: &str) -> Option<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(s).ok().map(|t| t.with_timezone(&Utc))
}
