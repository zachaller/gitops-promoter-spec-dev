//! Small HTTP helper shared by the SCM clients: sending JSON requests, error texts (scm.md SCM-11),
//! percent-encoding (SCM-15) and `Link` header parsing (SCM-14).

use percent_encoding::{utf8_percent_encode, AsciiSet, NON_ALPHANUMERIC};
use promoter_core::jsonci::CiGet;
use promoter_core::Error;
use reqwest::header::HeaderMap;
use reqwest::Method;
use serde_json::Value;
use std::sync::OnceLock;
use std::time::Duration;

/// Characters left as-is in a path segment: unreserved characters (RFC 3986).
const SEGMENT: &AsciiSet = &NON_ALPHANUMERIC.remove(b'-').remove(b'.').remove(b'_').remove(b'~');

/// Percent-encodes one path segment (SCM-15).
pub fn seg(s: &str) -> String {
    utf8_percent_encode(s, SEGMENT).to_string()
}

/// Builds a query string (`a=b&c=d`, values query-encoded, SCM-15).
pub fn query(pairs: &[(&str, &str)]) -> String {
    let mut s = url::form_urlencoded::Serializer::new(String::new());
    for (k, v) in pairs {
        s.append_pair(k, v);
    }
    s.finish()
}

static CLIENT: OnceLock<reqwest::Client> = OnceLock::new();

/// The process-wide HTTPS client for SCM APIs (trusts `SSL_CERT_FILE`, C-8 / SCM-3).
pub fn shared_client(ctx: &promoter_core::Context) -> reqwest::Client {
    CLIENT
        .get_or_init(|| {
            ctx.http_client_builder()
                .timeout(Duration::from_secs(30))
                .build()
                .unwrap_or_else(|_| reqwest::Client::new())
        })
        .clone()
}

/// A finished HTTP exchange.
#[derive(Debug, Clone)]
pub struct Resp {
    pub method: String,
    pub url: String,
    pub status: u16,
    pub headers: HeaderMap,
    pub body: String,
}

impl Resp {
    pub fn ok(&self) -> bool {
        (200..300).contains(&self.status)
    }
    pub fn json(&self) -> Result<Value, Error> {
        if self.body.trim().is_empty() {
            return Ok(Value::Null);
        }
        // C-63: SCM response fields match case-insensitively (see `CiGet::ci`).
        promoter_core::jsonci::parse(&self.body)
            .map_err(|e| Error::new(format!("{} {}: failed to decode response body: {e}", self.method, self.url)))
    }
    /// The status line text, e.g. `405 Method Not Allowed`.
    pub fn status_line(&self) -> String {
        let reason = reqwest::StatusCode::from_u16(self.status).ok().and_then(|s| s.canonical_reason()).unwrap_or("");
        if reason.is_empty() {
            self.status.to_string()
        } else {
            format!("{} {reason}", self.status)
        }
    }
    /// The SCM's error message extracted from the body (JSON `message`, `error.message`,
    /// `errors[].message`), else the trimmed body.
    pub fn message(&self) -> String {
        if let Ok(v) = promoter_core::jsonci::parse(&self.body) {
            let mut parts: Vec<String> = Vec::new();
            match v.ci("message") {
                Some(Value::String(s)) => parts.push(s.clone()),
                Some(Value::Array(a)) => parts.extend(a.iter().map(value_text)),
                Some(m @ Value::Object(_)) => parts.push(m.to_string()),
                _ => {}
            }
            if let Some(e) = v.ci("error") {
                match e {
                    Value::String(s) => parts.push(s.clone()),
                    Value::Object(o) => {
                        if let Some(m) = o.ci("message") {
                            parts.push(value_text(m));
                        }
                    }
                    _ => {}
                }
            }
            if let Some(Value::Array(errs)) = v.ci("errors") {
                for e in errs {
                    if let Some(m) = e.ci("message") {
                        parts.push(value_text(m));
                    } else if let Some(m) = e.ci("code") {
                        parts.push(value_text(m));
                    }
                }
            }
            if !parts.is_empty() {
                return parts.join(": ");
            }
        }
        truncate(self.body.trim(), 1000)
    }
    /// The generic error of SCM-11: `<METHOD> <URL>: <status> <message>`.
    pub fn error(&self) -> Error {
        let m = self.message();
        if m.is_empty() {
            Error::new(format!("{} {}: {}", self.method, self.url, self.status))
        } else {
            Error::new(format!("{} {}: {} {}", self.method, self.url, self.status, m))
        }
    }
    pub fn header(&self, name: &str) -> Option<String> {
        self.headers.get(name).and_then(|v| v.to_str().ok()).map(|s| s.to_string())
    }
    /// The `rel="next"` target of the `Link` header.
    pub fn next_link(&self) -> Option<String> {
        let link = self.header("link")?;
        for part in link.split(',') {
            let mut segs = part.split(';');
            let target = segs.next()?.trim();
            if segs.any(|p| {
                let p = p.trim().replace(' ', "");
                p == "rel=\"next\"" || p == "rel=next"
            }) {
                return Some(target.trim_start_matches('<').trim_end_matches('>').to_string());
            }
        }
        None
    }
    /// Whether the `Link` header exists at all.
    pub fn has_link(&self) -> bool {
        self.headers.contains_key("link")
    }
}

fn value_text(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

pub fn truncate(s: &str, n: usize) -> String {
    if s.chars().count() <= n {
        s.to_string()
    } else {
        let t: String = s.chars().take(n).collect();
        format!("{t}...")
    }
}

/// Sends a request. `headers` are added as given; a JSON body sets `Content-Type: application/json`.
/// Transport failures give `<METHOD> <URL>: <error>`.
pub async fn send(
    client: &reqwest::Client,
    method: Method,
    url: &str,
    headers: &[(String, String)],
    body: Option<&Value>,
) -> Result<Resp, Error> {
    let mut rb = client.request(method.clone(), url);
    for (k, v) in headers {
        rb = rb.header(k.as_str(), v.as_str());
    }
    if let Some(b) = body {
        rb = rb.header("Content-Type", "application/json").body(serde_json::to_vec(b).unwrap_or_default());
    }
    let resp = rb.send().await.map_err(|e| Error::new(format!("{method} {url}: {}", error_chain(&e))))?;
    let status = resp.status().as_u16();
    let headers = resp.headers().clone();
    let body =
        resp.text().await.map_err(|e| Error::new(format!("{method} {url}: failed to read response body: {e}")))?;
    tracing::debug!(%method, url, status, "scm request");
    Ok(Resp { method: method.to_string(), url: url.to_string(), status, headers, body })
}

fn error_chain(e: &dyn std::error::Error) -> String {
    let mut s = e.to_string();
    let mut cur = e.source();
    while let Some(c) = cur {
        let t = c.to_string();
        if !s.contains(&t) {
            s.push_str(": ");
            s.push_str(&t);
        }
        cur = c.source();
    }
    s
}

/// Parses an RFC 3339 time (any offset) into UTC.
pub fn parse_time(s: &str) -> Option<chrono::DateTime<chrono::Utc>> {
    chrono::DateTime::parse_from_rfc3339(s).ok().map(|t| t.with_timezone(&chrono::Utc))
}

/// A JSON value as a decimal string ID (numbers or strings).
pub fn id_string(v: &Value) -> Option<String> {
    match v {
        Value::Number(n) => Some(n.to_string()),
        Value::String(s) if !s.is_empty() => Some(s.clone()),
        _ => None,
    }
}

pub fn str_of<'a>(v: &'a Value, path: &[&str]) -> &'a str {
    let mut cur = v;
    for p in path {
        cur = match cur.ci(p) {
            Some(x) => x,
            None => return "",
        };
    }
    cur.as_str().unwrap_or("")
}

pub fn basic(user: &str, pass: &str) -> String {
    use base64::Engine;
    format!("Basic {}", base64::engine::general_purpose::STANDARD.encode(format!("{user}:{pass}")))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn encoding() {
        assert_eq!(seg("env/dev x"), "env%2Fdev%20x");
        assert_eq!(query(&[("head", "o:b/c"), ("q", "a=\"x\"")]), "head=o%3Ab%2Fc&q=a%3D%22x%22");
    }
    #[test]
    fn link() {
        let mut h = HeaderMap::new();
        h.insert("link", "<https://x/a?page=2>; rel=\"next\", <https://x/a?page=5>; rel=\"last\"".parse().unwrap());
        let r = Resp { method: "GET".into(), url: "u".into(), status: 200, headers: h, body: String::new() };
        assert_eq!(r.next_link().as_deref(), Some("https://x/a?page=2"));
    }
}
