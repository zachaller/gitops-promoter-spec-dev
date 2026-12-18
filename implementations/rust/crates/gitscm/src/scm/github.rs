//! GitHub (scm-github.md): GitHub App authentication (GH-5..GH-8) and the REST contract.

use crate::http::{id_string, parse_time, query, seg, send, str_of, Resp};
use async_trait::async_trait;
use base64::Engine;
use chrono::{DateTime, Utc};
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

pub const ACCEPT: &str = "application/vnd.github.v3+json";

/// GH-1 API base.
pub fn api_base(domain: &str) -> String {
    if domain.is_empty() {
        "https://api.github.com".to_string()
    } else {
        format!("https://{domain}/api/v3")
    }
}

// ------------------------------------------------------------------ App authentication

/// What is needed to get an installation token for one owner.
#[derive(Clone)]
pub struct AppAuth {
    pub domain: String,
    pub app_id: i64,
    pub installation_id: i64,
    pub private_key_pem: Option<String>,
    pub secret_name: String,
}

impl AppAuth {
    pub fn from_scm(scm: &ScmContext) -> AppAuth {
        let p = scm.provider.github.clone().unwrap_or_default();
        AppAuth {
            domain: p.domain,
            app_id: p.app_id,
            installation_id: p.installation_id,
            private_key_pem: scm.secret_value("githubAppPrivateKey").map(|s| s.to_string()),
            secret_name: scm.secret_name.clone(),
        }
    }
}

#[derive(Clone)]
enum InstallLookup {
    Found(i64),
    NotInstalled,
}

struct Caches {
    installations: HashMap<(String, i64, String), (InstallLookup, Instant)>,
    tokens: HashMap<(String, i64, i64, u64), (String, DateTime<Utc>)>,
}

fn caches() -> &'static Mutex<Caches> {
    static C: OnceLock<Mutex<Caches>> = OnceLock::new();
    C.get_or_init(|| Mutex::new(Caches { installations: HashMap::new(), tokens: HashMap::new() }))
}

fn b64url(b: &[u8]) -> String {
    base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(b)
}

fn pem_der(pem: &str) -> Option<(String, Vec<u8>)> {
    let start = pem.find("-----BEGIN ")?;
    let rest = &pem[start + 11..];
    let label_end = rest.find("-----")?;
    let label = rest[..label_end].to_string();
    let body_start = label_end + 5;
    let end_marker = format!("-----END {label}-----");
    let body_end = rest.find(&end_marker)?;
    let b64: String = rest[body_start..body_end].chars().filter(|c| !c.is_whitespace()).collect();
    let der = base64::engine::general_purpose::STANDARD.decode(b64).ok()?;
    Some((label, der))
}

/// GH-5: the App JWT (RS256).
pub fn app_jwt(auth: &AppAuth) -> Result<String, Error> {
    let Some(pem) = auth.private_key_pem.as_deref() else {
        return Err(Error::new(format!(
            "secret \"{}\" is missing required data key 'githubAppPrivateKey' for GitHub App {}",
            auth.secret_name, auth.app_id
        )));
    };
    let bad = |why: &str| Error::new(format!("failed to parse private key of GitHub App {}: {why}", auth.app_id));
    let (label, der) = pem_der(pem).ok_or_else(|| bad("no PEM block found"))?;
    let key = match label.as_str() {
        "RSA PRIVATE KEY" => ring::signature::RsaKeyPair::from_der(&der).map_err(|e| bad(&e.to_string()))?,
        "PRIVATE KEY" => ring::signature::RsaKeyPair::from_pkcs8(&der).map_err(|e| bad(&e.to_string()))?,
        other => return Err(bad(&format!("unsupported PEM block {other:?}, want an RSA private key"))),
    };
    let now = Utc::now().timestamp();
    let iat = now - 30;
    let header = b64url(br#"{"alg":"RS256","typ":"JWT"}"#);
    let claims = b64url(json!({"iat": iat, "exp": iat + 120, "iss": auth.app_id.to_string()}).to_string().as_bytes());
    let signing_input = format!("{header}.{claims}");
    let mut sig = vec![0u8; key.public().modulus_len()];
    key.sign(&ring::signature::RSA_PKCS1_SHA256, &ring::rand::SystemRandom::new(), signing_input.as_bytes(), &mut sig)
        .map_err(|_| bad("signing failed"))?;
    Ok(format!("{signing_input}.{}", b64url(&sig)))
}

fn jwt_headers(jwt: &str) -> Vec<(String, String)> {
    vec![("Accept".into(), ACCEPT.into()), ("Authorization".into(), format!("Bearer {jwt}"))]
}

/// GH-6: installation ID for `owner`.
async fn installation_id(http: &reqwest::Client, auth: &AppAuth, owner: &str, jwt: &str) -> Result<i64, Error> {
    if auth.installation_id != 0 {
        return Ok(auth.installation_id);
    }
    let key = (auth.domain.clone(), auth.app_id, owner.to_lowercase());
    if let Some((v, until)) = caches().lock().unwrap().installations.get(&key).cloned() {
        if Instant::now() < until {
            return match v {
                InstallLookup::Found(id) => Ok(id),
                InstallLookup::NotInstalled => Err(not_installed(auth, owner)),
            };
        }
    }
    let base = api_base(&auth.domain);
    let mut found = None;
    for kind in ["orgs", "users"] {
        let url = format!("{base}/{kind}/{}/installation", seg(owner));
        let r = send(http, Method::GET, &url, &jwt_headers(jwt), None).await?;
        if r.status == 404 {
            continue;
        }
        if !r.ok() {
            return Err(r.error());
        }
        let v = r.json()?;
        found = Some(
            v.ci("id")
                .and_then(|x| x.as_i64())
                .ok_or_else(|| Error::new(format!("GET {url}: response has no installation id")))?,
        );
        break;
    }
    let mut c = caches().lock().unwrap();
    match found {
        Some(id) => {
            c.installations.insert(key, (InstallLookup::Found(id), Instant::now() + Duration::from_secs(30 * 60)));
            Ok(id)
        }
        None => {
            c.installations.insert(key, (InstallLookup::NotInstalled, Instant::now() + Duration::from_secs(60)));
            Err(not_installed(auth, owner))
        }
    }
}

fn not_installed(auth: &AppAuth, owner: &str) -> Error {
    Error::new(format!("installation of app {} not found for org: {}", auth.app_id, owner))
}

fn key_hash(auth: &AppAuth) -> u64 {
    use std::hash::{Hash, Hasher};
    let mut h = std::collections::hash_map::DefaultHasher::new();
    auth.private_key_pem.hash(&mut h);
    h.finish()
}

/// GH-7: an installation token for `owner` (cached, refreshed when less than a minute remains).
pub async fn installation_token(http: &reqwest::Client, auth: &AppAuth, owner: &str) -> Result<String, Error> {
    let jwt = app_jwt(auth)?;
    let inst = installation_id(http, auth, owner, &jwt).await?;
    let key = (auth.domain.clone(), auth.app_id, inst, key_hash(auth));
    if let Some((tok, exp)) = caches().lock().unwrap().tokens.get(&key).cloned() {
        if exp - Utc::now() > chrono::Duration::seconds(60) {
            return Ok(tok);
        }
    }
    let url = format!("{}/app/installations/{inst}/access_tokens", api_base(&auth.domain));
    let r = send(http, Method::POST, &url, &jwt_headers(&jwt), None).await?;
    if !r.ok() {
        return Err(r.error());
    }
    let v = r.json()?;
    let tok = str_of(&v, &["token"]).to_string();
    if tok.is_empty() {
        return Err(Error::new(format!("POST {url}: response has no token")));
    }
    let exp = parse_time(str_of(&v, &["expires_at"])).unwrap_or_else(|| Utc::now() + chrono::Duration::minutes(10));
    caches().lock().unwrap().tokens.insert(key, (tok.clone(), exp));
    Ok(tok)
}

// ------------------------------------------------------------------ client

pub struct GitHubClient {
    http: reqwest::Client,
    base: String,
    domain: String,
    owner: String,
    repo: String,
    token: String,
}

impl GitHubClient {
    pub async fn new(http: reqwest::Client, scm: &ScmContext) -> Result<GitHubClient, Error> {
        let auth = AppAuth::from_scm(scm);
        let r = scm.git_repository.spec.github.clone().unwrap_or_default();
        let token = installation_token(&http, &auth, &r.owner).await?;
        Ok(GitHubClient {
            http,
            base: api_base(&auth.domain),
            domain: auth.domain,
            owner: r.owner,
            repo: r.name,
            token,
        })
    }

    fn headers(&self) -> Vec<(String, String)> {
        vec![("Accept".into(), ACCEPT.into()), ("Authorization".into(), format!("token {}", self.token))]
    }

    fn repo_url(&self, rest: &str) -> String {
        format!("{}/repos/{}/{}{rest}", self.base, seg(&self.owner), seg(&self.repo))
    }

    async fn call(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        send(&self.http, m, url, &self.headers(), body).await
    }

    async fn call_ok(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let r = self.call(m, url, body).await?;
        if !r.ok() {
            return Err(r.error());
        }
        Ok(r)
    }

    fn matches(&self, pr: &Value, source: &str) -> bool {
        if str_of(pr, &["head", "ref"]) != source {
            return false;
        }
        let head_repo = match pr.ci("head").and_then(|h| h.ci("repo")) {
            Some(r) if !r.is_null() => r,
            _ => return false,
        };
        let hid = head_repo.ci("id").and_then(|x| x.as_i64()).unwrap_or(0);
        let bid =
            pr.ci("base").and_then(|b| b.ci("repo")).and_then(|r| r.ci("id")).and_then(|x| x.as_i64()).unwrap_or(0);
        if hid != 0 && bid != 0 {
            return hid == bid;
        }
        str_of(head_repo, &["full_name"]).eq_ignore_ascii_case(&format!("{}/{}", self.owner, self.repo))
    }

    async fn search(&self, first_url: String, source: &str) -> Result<Option<FoundPullRequest>, Error> {
        let mut url = Some(first_url);
        while let Some(u) = url {
            let r = self.call_ok(Method::GET, &u, None).await?;
            let v = r.json()?;
            for pr in v.as_array().cloned().unwrap_or_default() {
                if self.matches(&pr, source) {
                    let labels = pr
                        .ci("labels")
                        .and_then(|l| l.as_array())
                        .map(|a| a.iter().map(|l| str_of(l, &["name"]).to_string()).collect())
                        .unwrap_or_default();
                    return Ok(Some(FoundPullRequest {
                        id: pr.ci("number").and_then(id_string).unwrap_or_default(),
                        created_at: parse_time(str_of(&pr, &["created_at"])),
                        labels: Some(labels),
                    }));
                }
            }
            url = r.next_link();
        }
        Ok(None)
    }

    async fn list_labels(&self) -> Result<Vec<String>, Error> {
        let mut out = Vec::new();
        let mut url = Some(self.repo_url("/labels?per_page=100"));
        while let Some(u) = url {
            let r = self.call_ok(Method::GET, &u, None).await?;
            for l in r.json()?.as_array().cloned().unwrap_or_default() {
                out.push(str_of(&l, &["name"]).to_string());
            }
            url = r.next_link();
        }
        Ok(out)
    }

    fn check_run_body(&self, req: &CommitStatusRequest, create: bool) -> Value {
        let now = promoter_core::time::format_k8s(Utc::now());
        let completed = req.phase == "success" || req.phase == "failure";
        let mut b = serde_json::Map::new();
        b.insert("name".into(), json!(req.name));
        if create {
            b.insert("head_sha".into(), json!(req.sha));
        }
        b.insert("status".into(), json!(if completed { "completed" } else { "in_progress" }));
        if completed {
            b.insert("conclusion".into(), json!(req.phase));
        }
        if create {
            b.insert("started_at".into(), json!(now));
        }
        if completed {
            b.insert("completed_at".into(), json!(now));
        }
        if !req.url.is_empty() {
            b.insert("details_url".into(), json!(req.url));
        }
        if !req.name.is_empty() && !req.description.is_empty() {
            b.insert("output".into(), json!({"title": req.name, "summary": req.description}));
        }
        Value::Object(b)
    }
}

#[async_trait]
impl ScmClient for GitHubClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // GH-10
        let head = format!("{}:{source}", self.owner);
        let q = query(&[("base", target), ("head", &head), ("state", "open"), ("per_page", "100")]);
        if let Some(f) = self.search(self.repo_url(&format!("/pulls?{q}")), source).await? {
            return Ok(Some(f));
        }
        // GH-11
        let q = query(&[("base", target), ("state", "open"), ("per_page", "100")]);
        self.search(self.repo_url(&format!("/pulls?{q}")), source).await
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // GH-15
        let r = self.call(Method::GET, &self.repo_url(&format!("/pulls/{}", seg(id))), None).await?;
        if r.status == 404 {
            return Ok(None);
        }
        if !r.ok() {
            return Err(r.error());
        }
        let v = r.json()?;
        if v.ci("merged").and_then(|m| m.as_bool()) == Some(true) {
            return Ok(Some(PullRequestInfo {
                state: PullRequestState::Merged,
                merged_at: parse_time(str_of(&v, &["merged_at"])),
                merged_target_sha: str_of(&v, &["merge_commit_sha"]).to_string(),
            }));
        }
        let archived = v.ci("base").and_then(|b| b.ci("repo")).and_then(|r| r.ci("archived")).and_then(|a| a.as_bool())
            == Some(true);
        let state = if str_of(&v, &["state"]) == "closed" || archived {
            PullRequestState::Closed
        } else {
            PullRequestState::Open
        };
        Ok(Some(PullRequestInfo { state, merged_at: None, merged_target_sha: String::new() }))
    }

    async fn create_pull_request(
        &self,
        title: &str,
        head: &str,
        base: &str,
        description: &str,
    ) -> Result<String, Error> {
        // GH-20
        let body = json!({"title": title, "head": head, "base": base, "body": description});
        let r = self.call_ok(Method::POST, &self.repo_url("/pulls"), Some(&body)).await?;
        let v = r.json()?;
        match v.ci("number").and_then(id_string) {
            Some(n) if n != "0" => Ok(n),
            _ => Err(Error::new("GitHub returned empty pull request response")),
        }
    }

    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error> {
        let body = json!({"title": title, "body": description});
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pulls/{}", seg(id))), Some(&body)).await?;
        Ok(())
    }

    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        expected_head_sha: &str,
    ) -> Result<String, Error> {
        // GH-30
        let mut b = serde_json::Map::new();
        if !commit_message.is_empty() {
            b.insert("commit_message".into(), json!(commit_message));
        }
        b.insert("merge_method".into(), json!("merge"));
        if !expected_head_sha.is_empty() {
            b.insert("sha".into(), json!(expected_head_sha));
        }
        let r = self
            .call_ok(Method::PUT, &self.repo_url(&format!("/pulls/{}/merge", seg(id))), Some(&Value::Object(b)))
            .await?;
        let v = r.json()?;
        Ok(str_of(&v, &["sha"]).to_string())
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        let body = json!({"state": "closed"});
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pulls/{}", seg(id))), Some(&body)).await?;
        Ok(())
    }

    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GH-40, GH-41
        let mut existing = self.list_labels().await?;
        for l in labels {
            if existing.iter().any(|e| e == l) {
                continue;
            }
            let r = self
                .call(Method::POST, &self.repo_url("/labels"), Some(&json!({"name": l, "color": "00254a"})))
                .await?;
            if r.ok() {
                existing.push(l.clone());
                continue;
            }
            if r.status == 422 {
                existing = self.list_labels().await?;
                if existing.iter().any(|e| e == l) {
                    continue;
                }
            }
            return Err(r.error());
        }
        // GH-42
        let body = json!(labels);
        self.call_ok(Method::POST, &self.repo_url(&format!("/issues/{}/labels", seg(id))), Some(&body)).await?;
        Ok(())
    }

    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GH-45
        for l in labels {
            let r = self
                .call(Method::DELETE, &self.repo_url(&format!("/issues/{}/labels/{}", seg(id), seg(l))), None)
                .await?;
            if !r.ok() && r.status != 404 {
                return Err(r.error());
            }
        }
        Ok(())
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // GH-50
        let host = if self.domain.is_empty() { "github.com" } else { self.domain.as_str() };
        Ok(format!("https://{host}/{}/{}/pull/{id}", self.owner, self.repo))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // GH-60
        let completed_current = req.current_phase == "success" || req.current_phase == "failure";
        let create = req.current_sha != req.sha
            || req.current_id.is_empty()
            || (completed_current && req.current_phase != req.phase);
        let mut resp = None;
        if !create {
            // GH-62
            let url = self.repo_url(&format!("/check-runs/{}", seg(&req.current_id)));
            let r = self.call(Method::PATCH, &url, Some(&self.check_run_body(req, false))).await?;
            if r.ok() {
                resp = Some(r);
            } else if r.status != 404 {
                return Err(r.error());
            }
        }
        let r = match resp {
            Some(r) => r,
            None => {
                self.call_ok(Method::POST, &self.repo_url("/check-runs"), Some(&self.check_run_body(req, true))).await?
            }
        };
        let v = r.json()?;
        // GH-63
        Ok(CommitStatusResult { id: v.ci("id").and_then(id_string), sha: req.sha.clone(), phase: req.phase.clone() })
    }
}

pub fn shared(c: GitHubClient) -> Arc<dyn ScmClient> {
    Arc::new(c)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn jwt_pkcs1_and_pkcs8() {
        let dir = std::env::temp_dir().join(format!("m1-jwt-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        for (file, args) in [("k1.pem", vec!["genrsa", "-traditional"]), ("k8.pem", vec!["genrsa"])] {
            let p = dir.join(file);
            let ok = std::process::Command::new("openssl").args(&args).arg("-out").arg(&p).arg("2048").status();
            if !matches!(ok, Ok(s) if s.success()) {
                continue; // openssl not available
            }
            let pem = std::fs::read_to_string(&p).unwrap();
            let auth = AppAuth {
                domain: String::new(),
                app_id: 42,
                installation_id: 0,
                private_key_pem: Some(pem),
                secret_name: "s".into(),
            };
            let jwt = app_jwt(&auth).unwrap();
            assert_eq!(jwt.split('.').count(), 3);
        }
        let _ = std::fs::remove_dir_all(&dir);
        let auth = AppAuth {
            domain: String::new(),
            app_id: 42,
            installation_id: 0,
            private_key_pem: None,
            secret_name: "s".into(),
        };
        assert!(app_jwt(&auth).unwrap_err().message.contains("App 42"));
    }
}
