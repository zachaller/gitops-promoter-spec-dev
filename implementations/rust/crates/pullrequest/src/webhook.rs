//! Webhook receiver (webhook-receiver.md, WH-*): plain HTTP, every path, triggers the ChangeTransferPolicy
//! whose proposed (else active) hydrated SHA is the push's *before SHA*.

use http_body_util::{BodyExt, Full};
use hyper::body::Bytes;
use hyper::header::{HeaderMap, CONTENT_LENGTH, CONTENT_TYPE};
use hyper::service::service_fn;
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use promoter_core::jsonci::CiGet;
use promoter_core::{Context, ControllerId, ObjectKey};
use serde_json::Value;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;
use tokio::net::TcpListener;

/// WH-22: at most this many deferred retries pending at once.
const MAX_PENDING_RETRIES: usize = 256;
static PENDING_RETRIES: AtomicUsize = AtomicUsize::new(0);

/// Serves the webhook receiver on `listener` until `ctx.shutdown` is cancelled (WH-1, WH-2).
pub async fn serve(ctx: Arc<Context>, listener: TcpListener) {
    loop {
        let accept = tokio::select! {
            _ = ctx.shutdown.cancelled() => return,
            a = listener.accept() => a,
        };
        let (stream, _) = match accept {
            Ok(a) => a,
            Err(e) => {
                tracing::warn!(error = %e, "webhook accept failed");
                tokio::time::sleep(Duration::from_millis(50)).await;
                continue;
            }
        };
        let ctx = ctx.clone();
        tokio::spawn(async move {
            let shutdown = ctx.shutdown.clone();
            let svc = service_fn(move |req: Request<hyper::body::Incoming>| {
                let ctx = ctx.clone();
                async move { Ok::<_, std::convert::Infallible>(handle(ctx, req).await) }
            });
            let conn = hyper::server::conn::http1::Builder::new().serve_connection(TokioIo::new(stream), svc);
            tokio::pin!(conn);
            tokio::select! {
                _ = conn.as_mut() => {}
                _ = shutdown.cancelled() => {
                    conn.as_mut().graceful_shutdown();
                    let _ = tokio::time::timeout(Duration::from_secs(2), conn).await;
                }
            }
        });
    }
}

fn text(code: StatusCode, body: &str) -> Response<Full<Bytes>> {
    Response::builder()
        .status(code)
        .header(CONTENT_TYPE, "text/plain; charset=utf-8")
        .body(Full::new(Bytes::from(format!("{body}\n"))))
        .unwrap()
}

fn no_content() -> Response<Full<Bytes>> {
    Response::builder().status(StatusCode::NO_CONTENT).body(Full::new(Bytes::new())).unwrap()
}

/// Providers of WH-10.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Provider {
    GitHub,
    GitLab,
    Forgejo,
    Gitea,
    BitbucketCloud,
    BitbucketDataCenter,
    AzureDevOps,
}

/// WH-10 rows 1 to 6 (headers only; names case-insensitive, empty values do not count).
pub fn detect_from_headers(h: &HeaderMap) -> Option<Provider> {
    let has = |n: &str| h.get_all(n).iter().any(|v| !v.as_bytes().is_empty());
    if has("x-github-event") || has("x-github-delivery") {
        Some(Provider::GitHub)
    } else if has("x-gitlab-event") || has("x-gitlab-token") {
        Some(Provider::GitLab)
    } else if has("x-forgejo-event") {
        Some(Provider::Forgejo)
    } else if has("x-gitea-event") {
        Some(Provider::Gitea)
    } else if has("x-hook-uuid") {
        Some(Provider::BitbucketCloud)
    } else if has("x-event-key") {
        Some(Provider::BitbucketDataCenter)
    } else {
        None
    }
}

/// WH-10 row 7: a JSON object with top-level `eventType` and `publisherId`.
pub fn is_azure_body(body: &[u8]) -> bool {
    // C-63: payload keys match case-insensitively.
    match promoter_core::jsonci::parse_slice(body) {
        Ok(Value::Object(m)) => m.ci_has("eventType") && m.ci_has("publisherId"),
        _ => false,
    }
}

fn content_length_nonzero(h: &HeaderMap) -> bool {
    h.get(CONTENT_LENGTH)
        .and_then(|v| v.to_str().ok())
        .and_then(|s| s.trim().parse::<u64>().ok())
        .map(|n| n > 0)
        .unwrap_or(false)
}

/// WH-11: a field read as a string: strings as is, `null` as empty, other JSON as its JSON text.
fn as_text(v: &Value) -> String {
    match v {
        Value::Null => String::new(),
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

fn path<'a>(v: &'a Value, p: &[&str]) -> Option<&'a Value> {
    let mut cur = v;
    for k in p {
        cur = match cur {
            Value::Object(m) => m.ci(k)?,
            Value::Array(a) => a.get(k.parse::<usize>().ok()?)?,
            _ => return None,
        };
    }
    Some(cur)
}

fn non_empty_array(v: Option<&Value>) -> Option<&Vec<Value>> {
    match v {
        Some(Value::Array(a)) if !a.is_empty() => Some(a),
        _ => None,
    }
}

/// WH-11: the before SHA of a push event (`None` = not a push of that provider / not JSON / empty).
pub fn before_sha(provider: Provider, body: &[u8]) -> Option<String> {
    let v: Value = promoter_core::jsonci::parse_slice(body).ok()?;
    if !v.is_object() {
        return None;
    }
    let sha = match provider {
        Provider::GitHub | Provider::Gitea | Provider::Forgejo => {
            path(&v, &["pusher"])?;
            as_text(path(&v, &["before"])?)
        }
        Provider::GitLab => {
            path(&v, &["user_name"])?;
            as_text(path(&v, &["before"])?)
        }
        Provider::BitbucketCloud => {
            path(&v, &["actor"])?;
            let changes = non_empty_array(path(&v, &["push", "changes"]))?;
            path(&changes[0], &["old", "target", "hash"]).map(as_text).unwrap_or_default()
        }
        Provider::BitbucketDataCenter => {
            path(&v, &["eventKey"])?;
            let changes = non_empty_array(path(&v, &["changes"]))?;
            path(&changes[0], &["fromHash"]).map(as_text).unwrap_or_default()
        }
        Provider::AzureDevOps => {
            let ups = non_empty_array(path(&v, &["resource", "refUpdates"]))?;
            path(&ups[0], &["oldObjectId"]).map(as_text).unwrap_or_default()
        }
    };
    if sha.is_empty() {
        None
    } else {
        Some(sha)
    }
}

/// WH-3 .. WH-7.
async fn handle(ctx: Arc<Context>, req: Request<hyper::body::Incoming>) -> Response<Full<Bytes>> {
    // WH-3
    if req.method() != Method::POST {
        return text(StatusCode::METHOD_NOT_ALLOWED, "must be a POST request");
    }
    // WH-4 (rows 1-6), WH-5 (body)
    let headers = req.headers().clone();
    let header_provider = detect_from_headers(&headers);
    if header_provider.is_none() && !content_length_nonzero(&headers) {
        return text(StatusCode::BAD_REQUEST, "unable to detect SCM provider from headers");
    }
    let body = match req.into_body().collect().await {
        Ok(b) => b.to_bytes(),
        Err(_) => return text(StatusCode::INTERNAL_SERVER_ERROR, "error reading body"),
    };
    let provider = match header_provider {
        Some(p) => p,
        None if is_azure_body(&body) => Provider::AzureDevOps, // row 7
        None => return text(StatusCode::BAD_REQUEST, "unable to detect SCM provider from headers"),
    };
    // WH-6
    let Some(before) = before_sha(provider, &body) else {
        return no_content();
    };
    tracing::debug!(?provider, %before, "webhook push received");
    // WH-7: one lookup, act on it, answer 204.
    match lookup(&ctx, &before) {
        Lookup::One(key) => trigger(&ctx, key),
        Lookup::Many => {}
        Lookup::None => schedule_retry(ctx.clone(), before),
    }
    no_content()
}

#[derive(Debug, PartialEq)]
enum Lookup {
    None,
    One(ObjectKey),
    Many,
}

/// WH-20: CTPs (visible to this instance) whose proposed hydrated SHA equals `sha`; if none, those whose
/// active hydrated SHA does.
fn lookup(ctx: &Context, sha: &str) -> Lookup {
    let all = ctx.cache.change_transfer_policies.list();
    let mut hits: Vec<ObjectKey> =
        all.iter().filter(|c| c.status.proposed.hydrated.sha == sha).map(|c| ObjectKey::of(c.as_ref())).collect();
    if hits.is_empty() {
        hits = all.iter().filter(|c| c.status.active.hydrated.sha == sha).map(|c| ObjectKey::of(c.as_ref())).collect();
    }
    match hits.len() {
        0 => Lookup::None,
        1 => Lookup::One(hits.pop().unwrap()),
        _ => Lookup::Many,
    }
}

/// WH-21: trigger an evaluation without changing the CTP (CTP-75).
fn trigger(ctx: &Context, key: ObjectKey) {
    tracing::info!(ctp = %key, "webhook: triggering ChangeTransferPolicy");
    ctx.enqueue(ControllerId::ChangeTransferPolicy, key);
}

/// WH-22: deferred retries (100 ms doubling to 2 s, for 15 s; at most 256 pending; end on shutdown).
fn schedule_retry(ctx: Arc<Context>, sha: String) {
    let prev = PENDING_RETRIES.fetch_add(1, Ordering::SeqCst);
    if prev >= MAX_PENDING_RETRIES {
        PENDING_RETRIES.fetch_sub(1, Ordering::SeqCst);
        tracing::warn!("webhook: too many pending retries; dropping retry");
        return;
    }
    tokio::spawn(async move {
        let deadline = tokio::time::Instant::now() + Duration::from_secs(15);
        let mut pause = Duration::from_millis(100);
        loop {
            let wake = tokio::time::Instant::now() + pause;
            if wake > deadline {
                break;
            }
            tokio::select! {
                _ = ctx.shutdown.cancelled() => break,
                _ = tokio::time::sleep_until(wake) => {}
            }
            match lookup(&ctx, &sha) {
                Lookup::One(key) => {
                    trigger(&ctx, key);
                    break;
                }
                Lookup::Many => break,
                Lookup::None => {}
            }
            pause = (pause * 2).min(Duration::from_secs(2));
        }
        PENDING_RETRIES.fetch_sub(1, Ordering::SeqCst);
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use hyper::header::HeaderValue;

    #[test]
    fn c63_case_insensitive_payload_keys() {
        assert_eq!(before_sha(Provider::GitHub, br#"{"Before":"abc","PUSHER":{}}"#).as_deref(), Some("abc"));
        assert_eq!(before_sha(Provider::GitHub, br#"{"before":"a","BEFORE":"b","pusher":{}}"#).as_deref(), Some("b"));
        assert_eq!(
            before_sha(
                Provider::BitbucketCloud,
                br#"{"Push":{"Changes":[{"Old":{"Target":{"Hash":"h"}}}]},"Actor":{}}"#
            )
            .as_deref(),
            Some("h")
        );
        assert!(is_azure_body(br#"{"EventType":"git.push","publisherid":"tfs"}"#));
    }

    #[test]
    fn detection() {
        let mut h = HeaderMap::new();
        assert_eq!(detect_from_headers(&h), None);
        h.insert("X-GitHub-Event", HeaderValue::from_static(""));
        assert_eq!(detect_from_headers(&h), None);
        h.insert("X-Gitea-Event", HeaderValue::from_static("push"));
        assert_eq!(detect_from_headers(&h), Some(Provider::Gitea));
        h.insert("x-forgejo-event", HeaderValue::from_static("push"));
        assert_eq!(detect_from_headers(&h), Some(Provider::Forgejo));
        h.insert("x-github-delivery", HeaderValue::from_static("1"));
        assert_eq!(detect_from_headers(&h), Some(Provider::GitHub));
        assert!(is_azure_body(br#"{"eventType":"git.push","publisherId":null}"#));
        assert!(!is_azure_body(br#"{"eventType":"git.push"}"#));
    }

    #[test]
    fn before() {
        assert_eq!(before_sha(Provider::GitHub, br#"{"before":"abc","pusher":{}}"#), Some("abc".into()));
        assert_eq!(before_sha(Provider::GitHub, br#"{"before":"abc"}"#), None);
        assert_eq!(before_sha(Provider::GitHub, br#"{"before":null,"pusher":null}"#), None);
        assert_eq!(before_sha(Provider::GitHub, br#"{"before":12,"pusher":null}"#), Some("12".into()));
        assert_eq!(before_sha(Provider::GitHub, b"not json"), None);
        assert_eq!(before_sha(Provider::GitLab, br#"{"before":"a","user_name":"u"}"#), Some("a".into()));
        assert_eq!(
            before_sha(
                Provider::BitbucketCloud,
                br#"{"actor":{},"push":{"changes":[{"old":{"target":{"hash":"h"}}}]}}"#
            ),
            Some("h".into())
        );
        assert_eq!(before_sha(Provider::BitbucketCloud, br#"{"actor":{},"push":{"changes":[{"old":null}]}}"#), None);
        assert_eq!(before_sha(Provider::BitbucketCloud, br#"{"actor":{},"push":{"changes":[]}}"#), None);
        assert_eq!(
            before_sha(Provider::BitbucketDataCenter, br#"{"eventKey":"x","changes":[{"fromHash":"f"}]}"#),
            Some("f".into())
        );
        assert_eq!(
            before_sha(Provider::AzureDevOps, br#"{"resource":{"refUpdates":[{"oldObjectId":"o"}]}}"#),
            Some("o".into())
        );
    }
}
