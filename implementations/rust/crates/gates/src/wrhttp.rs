//! HTTP execution and authentication of WebRequestCommitStatus (web-request-commit-status.md WRCS-44,
//! WRCS-60 .. WRCS-67).

use base64::Engine;
use promoter_core::k8s;
use promoter_core::names::{go_quote, LABEL_WRCS_ACCESS};
use promoter_core::types::*;
use promoter_core::value::{self, Type, Value};
use promoter_core::Context;
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

/// A rendered request (WRCS-43).
#[derive(Clone, Debug)]
pub struct Request {
    pub method: String,
    pub url: String,
    pub body: Option<String>,
    pub headers: BTreeMap<String, String>,
}

/// The response as the success expression sees it (WRCS-44.6, WRCS-44.7, WRCS-46).
#[derive(Clone, Debug)]
pub struct Response {
    pub status: u16,
    pub body: Value,
    pub headers: BTreeMap<String, Vec<String>>,
}

impl Response {
    pub fn to_value(&self) -> Value {
        let mut m = BTreeMap::new();
        m.insert("StatusCode".to_string(), Value::Int(self.status as i64));
        m.insert("Body".to_string(), self.body.clone());
        m.insert("Headers".to_string(), Value::string_list_map(&self.headers));
        Value::map(m)
    }
}

/// `Content-Type` canonical header form.
pub fn canonical_header(name: &str) -> String {
    let mut out = String::with_capacity(name.len());
    let mut upper = true;
    for c in name.chars() {
        if upper {
            out.extend(c.to_uppercase());
        } else {
            out.extend(c.to_lowercase());
        }
        upper = c == '-';
    }
    out
}

/// TPL-9 `urlQueryEscape` (also used by `urlValuesEncode`).
pub fn query_escape(s: &str) -> String {
    crate::dependents::query_escape(s)
}

fn secret_data(s: &Secret, key: &str, name: &str) -> Result<String, String> {
    match s.data.as_ref().and_then(|d| d.get(key)) {
        Some(v) => Ok(String::from_utf8_lossy(&v.0).into_owned()),
        None => Err(format!("key {} not found in secret {}", go_quote(key), go_quote(name))),
    }
}

/// WRCS-61: reads an opted-in Secret.
async fn read_secret(ctx: &Arc<Context>, ns: &str, name: &str) -> Result<Secret, String> {
    let s = match k8s::get_visible::<Secret>(ctx, ns, name).await {
        Ok(Some(s)) => s,
        Ok(None) => {
            return Err(format!("failed to get secret {}: {}", go_quote(name), k8s::not_found_text::<Secret>(name)))
        }
        Err(e) => return Err(format!("failed to get secret {}: {}", go_quote(name), k8s::api_error_text(&e))),
    };
    let allowed =
        s.metadata.labels.as_ref().and_then(|l| l.get(LABEL_WRCS_ACCESS)).map(|v| v.as_str()) == Some("allowed");
    if !allowed {
        return Err(format!(
            "secret {} is not opted in for WebRequestCommitStatus authentication: label it {LABEL_WRCS_ACCESS}=\"allowed\"",
            go_quote(name)
        ));
    }
    Ok(s)
}

/// WRCS-67: the host check. `Ok(())` when the URL's host is the allowed host.
pub fn check_host(u: &str, allowed: &str) -> Result<(), String> {
    let parsed = url::Url::parse(u).ok();
    let host = parsed.as_ref().and_then(|p| p.host_str().map(|h| h.to_string())).unwrap_or_default();
    if host.is_empty() {
        return Err(format!("URL {} has no host", go_quote(u)));
    }
    let p = parsed.unwrap();
    let host_port = match p.port() {
        Some(port) => format!("{host}:{port}"),
        None => host.clone(),
    };
    let allowed_l = allowed.to_ascii_lowercase();
    let has_port = allowed_l
        .rsplit_once(':')
        .map(|(_, port)| !port.is_empty() && port.chars().all(|c| c.is_ascii_digit()))
        .unwrap_or(false);
    let ok = if has_port {
        let full = match p.port_or_known_default() {
            Some(port) => format!("{host}:{port}"),
            None => host.clone(),
        };
        host_port.to_ascii_lowercase() == allowed_l || full.to_ascii_lowercase() == allowed_l
    } else {
        host.to_ascii_lowercase() == allowed_l
    };
    if ok {
        Ok(())
    } else {
        Err(format!(
            "URL host {} is not allowed for the configured SCM provider; permitted host: {}",
            go_quote(&host_port),
            go_quote(allowed)
        ))
    }
}

fn err_chain(e: &(dyn std::error::Error + 'static)) -> String {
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

enum Auth {
    None,
    Header(String, String),
    Headers(Vec<(String, String)>),
}

/// WRCS-44: executes the request. Errors are the request failure descriptions (WRCS-70 `<error>`).
pub async fn execute(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    req: &Request,
) -> Result<Response, String> {
    let ns = w.metadata.namespace.clone().unwrap_or_default();
    let auth_spec = w.spec.http_request.authentication.clone().unwrap_or_default();
    let mut builder = ctx.http_client_builder();
    let mut scm_allowed: Option<String> = None;
    let mut auth = Auth::None;
    if auth_spec.scm.is_some() {
        // WRCS-66 / WRCS-67
        let scm = promoter_core::scmresolve::resolve(ctx, &ns, &ps.spec.git_repository_ref.name)
            .await
            .map_err(|e| format!("failed to resolve SCM provider: {}", e.message))?;
        let allowed = ctx.scm().allowed_api_host(&scm);
        check_host(&req.url, &allowed)?;
        let headers = ctx
            .scm()
            .api_auth_headers(ctx, &scm)
            .await
            .map_err(|e| format!("failed to get SCM credentials: {}", e.message))?;
        auth = Auth::Headers(headers);
        scm_allowed = Some(allowed);
    } else if let Some(b) = &auth_spec.basic {
        let name = &b.secret_ref.name;
        let s = read_secret(ctx, &ns, name).await?;
        let u = secret_data(&s, "username", name)?;
        let p = secret_data(&s, "password", name)?;
        let enc = base64::engine::general_purpose::STANDARD.encode(format!("{u}:{p}"));
        auth = Auth::Header("Authorization".into(), format!("Basic {enc}"));
    } else if let Some(b) = &auth_spec.bearer {
        let name = &b.secret_ref.name;
        let s = read_secret(ctx, &ns, name).await?;
        let t = secret_data(&s, "token", name)?;
        auth = Auth::Header("Authorization".into(), format!("Bearer {t}"));
    } else if let Some(o) = &auth_spec.oauth2 {
        let name = &o.secret_ref.name;
        let s = read_secret(ctx, &ns, name).await?;
        let id = secret_data(&s, "clientID", name)?;
        let secret = secret_data(&s, "clientSecret", name)?;
        let token = oauth2_token(ctx, &o.token_url, &id, &secret, &o.scopes).await?;
        auth = Auth::Header("Authorization".into(), format!("Bearer {token}"));
    } else if let Some(t) = &auth_spec.tls {
        let name = &t.secret_ref.name;
        let s = read_secret(ctx, &ns, name).await?;
        let crt = secret_data(&s, "tls.crt", name)?;
        let key = secret_data(&s, "tls.key", name)?;
        let ca = s.data.as_ref().and_then(|d| d.get("ca.crt")).map(|v| v.0.clone()).unwrap_or_default();
        let mut pem = crt.into_bytes();
        pem.push(b'\n');
        pem.extend_from_slice(key.as_bytes());
        let id = reqwest::Identity::from_pem(&pem).map_err(|e| {
            format!("failed to load client certificate from secret {}: {}", go_quote(name), err_chain(&e))
        })?;
        if !ca.is_empty() {
            let certs = promoter_core::http::parse_pem_certs(&ca)
                .map_err(|e| format!("failed to parse ca.crt from secret {}: {e}", go_quote(name)))?;
            let mut b = reqwest::Client::builder().tls_built_in_root_certs(false);
            for c in certs {
                b = b.add_root_certificate(c);
            }
            builder = b;
        }
        builder = builder.identity(id);
    }

    // WRCS-44.4 / 44.5
    let timeout = if w.spec.http_request.timeout.is_empty() {
        Duration::from_secs(30)
    } else {
        match promoter_core::duration::parse_go_duration(&w.spec.http_request.timeout) {
            Ok(ns) if ns > 0 => Duration::from_nanos(ns as u64),
            Ok(_) => Duration::from_secs(30),
            Err(e) => return Err(format!("invalid timeout {}: {e}", go_quote(&w.spec.http_request.timeout))),
        }
    };
    let redirect_err: Arc<Mutex<Option<String>>> = Arc::new(Mutex::new(None));
    let slot = redirect_err.clone();
    let allowed = scm_allowed.clone();
    let policy = reqwest::redirect::Policy::custom(move |attempt| {
        if attempt.previous().len() >= 10 {
            *slot.lock().unwrap() = Some("stopped after 10 redirects".into());
            return attempt.error("stopped after 10 redirects");
        }
        if let Some(allowed) = &allowed {
            let target = attempt.url().to_string();
            let prev_https = attempt.previous().last().map(|u| u.scheme() == "https").unwrap_or(false);
            let reason = if prev_https && attempt.url().scheme() != "https" {
                Some(format!("scheme downgrade from https to {}", attempt.url().scheme()))
            } else {
                check_host(&target, allowed).err()
            };
            if let Some(r) = reason {
                let msg = format!("refusing to follow redirect to {} with SCM credentials: {r}", go_quote(&target));
                *slot.lock().unwrap() = Some(msg.clone());
                return attempt.error(msg);
            }
        }
        attempt.follow()
    });
    let client = builder
        .timeout(timeout)
        .redirect(policy)
        .build()
        .map_err(|e| format!("failed to build HTTP client: {}", err_chain(&e)))?;

    let method = reqwest::Method::from_bytes(req.method.as_bytes()).map_err(|e| e.to_string())?;
    let mut headers = HeaderMap::new();
    for (k, v) in &req.headers {
        let name =
            HeaderName::from_bytes(k.as_bytes()).map_err(|e| format!("invalid header name {}: {e}", go_quote(k)))?;
        let val = HeaderValue::from_str(v).map_err(|e| format!("invalid value for header {}: {e}", go_quote(k)))?;
        headers.insert(name, val);
    }
    // WRCS-44.3
    let auth_headers = match auth {
        Auth::None => vec![],
        Auth::Header(k, v) => vec![(k, v)],
        Auth::Headers(h) => h,
    };
    for (k, v) in auth_headers {
        let name = HeaderName::from_bytes(k.as_bytes()).map_err(|e| e.to_string())?;
        let mut val = HeaderValue::from_str(&v).map_err(|e| e.to_string())?;
        val.set_sensitive(true);
        headers.insert(name, val);
    }
    let mut rb = client.request(method, &req.url).headers(headers);
    if let Some(b) = &req.body {
        rb = rb.body(b.clone());
    }
    let resp = match rb.send().await {
        Ok(r) => r,
        Err(e) => {
            if let Some(m) = redirect_err.lock().unwrap().clone() {
                return Err(format!("{} {}: {m}", req.method, go_quote(&req.url)));
            }
            return Err(request_error(&req.method, &req.url, &e));
        }
    };
    let status = resp.status().as_u16();
    let mut hm: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for (k, v) in resp.headers() {
        hm.entry(canonical_header(k.as_str())).or_default().push(String::from_utf8_lossy(v.as_bytes()).into_owned());
    }
    let bytes = resp.bytes().await.map_err(|e| request_error(&req.method, &req.url, &e))?;
    let body = match serde_json::from_slice::<serde_json::Value>(&bytes) {
        Ok(j) => value::from_json(&j),
        Err(_) => Value::Str(String::from_utf8_lossy(&bytes).into_owned()),
    };
    Ok(Response { status, body, headers: hm })
}

fn request_error(method: &str, url: &str, e: &reqwest::Error) -> String {
    let what = if e.is_timeout() {
        "context deadline exceeded (Client.Timeout exceeded while awaiting headers)".to_string()
    } else {
        err_chain(e)
    };
    format!("{method} {}: {what}", go_quote(url))
}

/// WRCS-64: OAuth 2.0 client-credentials token.
async fn oauth2_token(
    ctx: &Arc<Context>,
    token_url: &str,
    id: &str,
    secret: &str,
    scopes: &[String],
) -> Result<String, String> {
    let client = ctx
        .http_client_builder()
        .timeout(Duration::from_secs(30))
        .build()
        .map_err(|e| format!("failed to build HTTP client: {}", err_chain(&e)))?;
    let enc = |s: &str| url::form_urlencoded::byte_serialize(s.as_bytes()).collect::<String>();
    let mut form = String::from("grant_type=client_credentials");
    if !scopes.is_empty() {
        form.push_str("&scope=");
        form.push_str(&enc(&scopes.join(" ")));
    }
    let basic = base64::engine::general_purpose::STANDARD.encode(format!("{}:{}", enc(id), enc(secret)));
    let send = |body: String, with_basic: bool| {
        let mut rb = client
            .post(token_url)
            .header("Content-Type", "application/x-www-form-urlencoded")
            .header("Accept", "application/json")
            .body(body);
        if with_basic {
            rb = rb.header("Authorization", format!("Basic {basic}"));
        }
        rb.send()
    };
    let mut resp =
        send(form.clone(), true).await.map_err(|e| format!("oauth2: cannot fetch token: {}", err_chain(&e)))?;
    if resp.status().as_u16() == 401 || resp.status().as_u16() == 400 {
        let body = format!("{form}&client_id={}&client_secret={}", enc(id), enc(secret));
        resp = send(body, false).await.map_err(|e| format!("oauth2: cannot fetch token: {}", err_chain(&e)))?;
    }
    let status = resp.status();
    let text = resp.text().await.map_err(|e| format!("oauth2: cannot fetch token: {}", err_chain(&e)))?;
    if !status.is_success() {
        return Err(format!("oauth2: cannot fetch token: {status}\nResponse: {text}"));
    }
    // C-63: the token response's fields match case-insensitively (unlike a WRCS response body, which is data).
    let token = match promoter_core::jsonci::parse(&text) {
        Ok(j) => promoter_core::jsonci::CiGet::ci(&j, "access_token").and_then(|v| v.as_str()).map(|s| s.to_string()),
        Err(_) => {
            url::form_urlencoded::parse(text.as_bytes()).find(|(k, _)| k == "access_token").map(|(_, v)| v.into_owned())
        }
    };
    match token {
        Some(t) if !t.is_empty() => Ok(t),
        _ => Err("oauth2: server response missing access_token".into()),
    }
}

/// `urlValuesEncode(m)` (WRCS-41.1).
pub fn url_values_encode(args: &[Value]) -> Result<Value, String> {
    let m = match args.first() {
        Some(Value::Map(m)) => m.clone(),
        Some(other) => return Err(format!("urlValuesEncode: expected a map, got {}", other.go_type())),
        None => return Err("urlValuesEncode: expected 1 argument".into()),
    };
    let parts: Vec<String> = m
        .entries
        .iter()
        .map(|(k, v)| {
            let text = match v {
                Value::Nil | Value::Missing => String::new(),
                other => other.print(),
            };
            format!("{}={}", query_escape(k), query_escape(&text))
        })
        .collect();
    Ok(Value::Str(parts.join("&")))
}

/// The `Type` of untyped maps (used for nil maps).
pub fn any_map_type() -> Type {
    Type::Any
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn helpers() {
        assert_eq!(canonical_header("content-type"), "Content-Type");
        assert_eq!(canonical_header("x-request-id"), "X-Request-Id");
        assert!(check_host("https://api.github.com/x", "api.github.com").is_ok());
        assert!(check_host("https://API.github.com:8443/x", "api.github.com").is_ok());
        assert!(check_host("https://localhost:9001/x", "localhost:9001").is_ok());
        assert_eq!(
            check_host("https://evil.com/x", "api.github.com").unwrap_err(),
            "URL host \"evil.com\" is not allowed for the configured SCM provider; permitted host: \"api.github.com\""
        );
        assert!(check_host("https://localhost:9002/x", "localhost:9001").is_err());
        assert_eq!(check_host("/relative", "x").unwrap_err(), "URL \"/relative\" has no host");
        let mut m = BTreeMap::new();
        m.insert("q".to_string(), Value::Str("hello world".into()));
        m.insert("limit".to_string(), Value::Str("25".into()));
        assert_eq!(url_values_encode(&[Value::map(m)]).unwrap().print(), "limit=25&q=hello+world");
    }
}
