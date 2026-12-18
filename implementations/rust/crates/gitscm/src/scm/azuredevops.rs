//! Azure DevOps (scm-azuredevops.md).

use crate::http::{basic, id_string, parse_time, query, seg, send, str_of, Resp};
use async_trait::async_trait;
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

const SCOPE: &str = "499b84ac-1321-427f-aa17-267ca6975798/.default";

/// AZ-2: the `Authorization` header value (Basic with the PAT, or the workload-identity Bearer token).
pub async fn authorization(http: &reqwest::Client, scm: &ScmContext) -> Result<String, Error> {
    let p = scm.provider.azure_dev_ops.clone().unwrap_or_default();
    if let Some(wi) = p.workload_identity.as_ref() {
        let tok = entra_token(http, &wi.client_id, &wi.tenant_id).await?;
        return Ok(format!("Bearer {tok}"));
    }
    match scm.secret_value("token") {
        Some(t) => Ok(basic("", t)),
        None => Err(Error::new("azure DevOps token not found in secret")),
    }
}

/// Workload identity (AZ-2): exchanges the federated token for an Entra ID access token (cached).
pub async fn entra_token(http: &reqwest::Client, client_id: &str, tenant_id: &str) -> Result<String, Error> {
    let client_id =
        if client_id.is_empty() { std::env::var("AZURE_CLIENT_ID").unwrap_or_default() } else { client_id.to_string() };
    let tenant_id =
        if tenant_id.is_empty() { std::env::var("AZURE_TENANT_ID").unwrap_or_default() } else { tenant_id.to_string() };
    static CACHE: OnceLock<Mutex<HashMap<(String, String), (String, Instant)>>> = OnceLock::new();
    let cache = CACHE.get_or_init(|| Mutex::new(HashMap::new()));
    let key = (client_id.clone(), tenant_id.clone());
    if let Some((t, until)) = cache.lock().unwrap().get(&key).cloned() {
        if Instant::now() < until {
            return Ok(t);
        }
    }
    let file = std::env::var("AZURE_FEDERATED_TOKEN_FILE").unwrap_or_default();
    if client_id.is_empty() || tenant_id.is_empty() || file.is_empty() {
        return Err(Error::new(
            "failed to get Azure workload identity token: AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE are required",
        ));
    }
    let assertion = std::fs::read_to_string(&file)
        .map_err(|e| Error::new(format!("failed to read federated token file {file:?}: {e}")))?;
    let authority =
        std::env::var("AZURE_AUTHORITY_HOST").unwrap_or_else(|_| "https://login.microsoftonline.com/".into());
    let url = format!("{}/{}/oauth2/v2.0/token", authority.trim_end_matches('/'), tenant_id);
    let form = query(&[
        ("client_id", &client_id),
        ("scope", SCOPE),
        ("grant_type", "client_credentials"),
        ("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"),
        ("client_assertion", assertion.trim()),
    ]);
    let r = http
        .post(&url)
        .header("Content-Type", "application/x-www-form-urlencoded")
        .body(form)
        .send()
        .await
        .map_err(|e| Error::new(format!("POST {url}: {e}")))?;
    let status = r.status();
    let body = r.text().await.unwrap_or_default();
    if !status.is_success() {
        return Err(Error::new(format!("POST {url}: {} {body}", status.as_u16())));
    }
    let v: Value = promoter_core::jsonci::parse(&body).map_err(|e| Error::new(format!("POST {url}: {e}")))?;
    let tok = str_of(&v, &["access_token"]).to_string();
    let ttl =
        v.ci("expires_in").and_then(|x| x.as_u64().or_else(|| x.as_str().and_then(|s| s.parse().ok()))).unwrap_or(600);
    cache
        .lock()
        .unwrap()
        .insert(key, (tok.clone(), Instant::now() + Duration::from_secs(ttl.saturating_sub(120).max(30))));
    Ok(tok)
}

pub struct AzureClient {
    http: reqwest::Client,
    auth: String,
    org_url: String,
    org: String,
    project: String,
    repo: String,
    web_host: String,
}

fn ref_name(b: &str) -> String {
    if b.starts_with("refs/") {
        b.to_string()
    } else {
        format!("refs/heads/{b}")
    }
}

impl AzureClient {
    pub async fn new(http: reqwest::Client, scm: &ScmContext) -> Result<AzureClient, Error> {
        let auth = authorization(&http, scm).await?;
        let p = scm.provider.azure_dev_ops.clone().unwrap_or_default();
        let host = if p.domain.is_empty() { "dev.azure.com".to_string() } else { p.domain.clone() };
        let r = scm.git_repository.spec.azure_dev_ops.clone().unwrap_or_default();
        Ok(AzureClient {
            http,
            auth,
            org_url: format!("https://{host}/{}", seg(&p.organization)),
            org: p.organization,
            project: r.project,
            repo: r.name,
            web_host: host,
        })
    }

    /// `<repo routes><rest>` with `api-version=7.1`.
    fn repo_url(&self, rest: &str, q: &[(&str, &str)]) -> String {
        let mut pairs: Vec<(&str, &str)> = q.to_vec();
        pairs.push(("api-version", "7.1"));
        format!(
            "{}/{}/_apis/git/repositories/{}{rest}?{}",
            self.org_url,
            seg(&self.project),
            seg(&self.repo),
            query(&pairs)
        )
    }

    fn pr_url(&self, id: &str) -> String {
        format!("{}/{}/_apis/git/pullRequests/{}?api-version=7.1", self.org_url, seg(&self.project), seg(id))
    }

    async fn call(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let h = vec![
            ("Authorization".to_string(), self.auth.clone()),
            ("Accept".to_string(), "application/json".to_string()),
        ];
        send(&self.http, m, url, &h, body).await
    }

    async fn call_ok(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let r = self.call(m, url, body).await?;
        if !r.ok() {
            return Err(r.error());
        }
        Ok(r)
    }

    /// AZ-62: best-effort PR iteration statuses.
    async fn post_pr_statuses(&self, sha: &str, status: &Value) {
        let Ok(r) = self
            .call_ok(Method::GET, &self.repo_url("/pullRequests", &[("searchCriteria.status", "active")]), None)
            .await
        else {
            return;
        };
        let Ok(v) = r.json() else { return };
        for pr in v.ci("value").and_then(|x| x.as_array()).cloned().unwrap_or_default() {
            let Some(id) = pr.ci("pullRequestId").and_then(id_string) else { continue };
            let Ok(r) = self
                .call_ok(Method::GET, &self.repo_url(&format!("/pullRequests/{}/iterations", seg(&id)), &[]), None)
                .await
            else {
                continue;
            };
            let Ok(it) = r.json() else { continue };
            let best = it
                .ci("value")
                .and_then(|x| x.as_array())
                .cloned()
                .unwrap_or_default()
                .iter()
                .filter(|i| str_of(i, &["sourceRefCommit", "commitId"]).eq_ignore_ascii_case(sha))
                .filter_map(|i| i.ci("id").and_then(|x| x.as_i64()))
                .max();
            let Some(iter_id) = best else { continue };
            let mut body = status.clone();
            body["iterationId"] = json!(iter_id);
            let _ = self
                .call(Method::POST, &self.repo_url(&format!("/pullRequests/{}/statuses", seg(&id)), &[]), Some(&body))
                .await;
        }
    }
}

#[async_trait]
impl ScmClient for AzureClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // AZ-10
        let (s, t) = (ref_name(source), ref_name(target));
        let url = self.repo_url(
            "/pullRequests",
            &[
                ("searchCriteria.status", "active"),
                ("searchCriteria.sourceRefName", &s),
                ("searchCriteria.targetRefName", &t),
            ],
        );
        let v = self.call_ok(Method::GET, &url, None).await?.json()?;
        let Some(pr) = v.ci("value").and_then(|x| x.as_array()).and_then(|a| a.first()).cloned() else {
            return Ok(None);
        };
        Ok(Some(FoundPullRequest {
            id: pr.ci("pullRequestId").and_then(id_string).unwrap_or_default(),
            created_at: parse_time(str_of(&pr, &["creationDate"])),
            labels: None,
        }))
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // AZ-15
        let r = self.call(Method::GET, &self.pr_url(id), None).await?;
        if r.status == 404 {
            return Ok(None);
        }
        if !r.ok() {
            return Err(r.error());
        }
        let v = r.json()?;
        let merged_at = parse_time(str_of(&v, &["closedDate"]));
        Ok(Some(match str_of(&v, &["status"]) {
            "completed" => PullRequestInfo {
                state: PullRequestState::Merged,
                merged_at,
                merged_target_sha: str_of(&v, &["lastMergeCommit", "commitId"]).to_string(),
            },
            "abandoned" => {
                PullRequestInfo { state: PullRequestState::Closed, merged_at: None, merged_target_sha: String::new() }
            }
            _ => PullRequestInfo { state: PullRequestState::Open, merged_at: None, merged_target_sha: String::new() },
        }))
    }

    async fn create_pull_request(
        &self,
        title: &str,
        head: &str,
        base: &str,
        description: &str,
    ) -> Result<String, Error> {
        // AZ-20, AZ-21
        if title.is_empty() {
            return Err(Error::new("title is required for pull request creation"));
        }
        let body = json!({"title": title, "description": description, "sourceRefName": ref_name(head), "targetRefName": ref_name(base)});
        let v = self.call_ok(Method::POST, &self.repo_url("/pullRequests", &[]), Some(&body)).await?.json()?;
        v.ci("pullRequestId")
            .and_then(id_string)
            .ok_or_else(|| Error::new("Azure DevOps returned empty pull request response"))
    }

    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error> {
        let body = json!({"title": title, "description": description});
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pullRequests/{}", seg(id)), &[]), Some(&body)).await?;
        Ok(())
    }

    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        expected_head_sha: &str,
    ) -> Result<String, Error> {
        // AZ-30
        let body = json!({
            "status": "completed",
            "lastMergeSourceCommit": {"commitId": expected_head_sha},
            "completionOptions": {"mergeCommitMessage": commit_message, "deleteSourceBranch": false},
        });
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pullRequests/{}", seg(id)), &[]), Some(&body)).await?;
        // AZ-32
        let deadline = Instant::now() + Duration::from_secs(30);
        let mut last_merge_status: String;
        loop {
            let v = match self.call_ok(Method::GET, &self.pr_url(id), None).await.and_then(|r| r.json()) {
                Ok(v) => v,
                Err(e) => {
                    return Err(Error::new(format!("failed to get pull request {id} after requesting completion: {e}")))
                }
            };
            last_merge_status = str_of(&v, &["mergeStatus"]).to_string();
            match str_of(&v, &["status"]) {
                "completed" => return Ok(str_of(&v, &["lastMergeCommit", "commitId"]).to_string()),
                "abandoned" => {
                    return Err(Error::new(format!("pull request {id} was abandoned while waiting for it to complete")))
                }
                _ => {}
            }
            let mfm = str_of(&v, &["mergeFailureMessage"]);
            if !mfm.is_empty() {
                return Err(Error::new(format!("pull request {id} could not be completed: {mfm}")));
            }
            if Instant::now() + Duration::from_secs(1) > deadline {
                break;
            }
            tokio::time::sleep(Duration::from_secs(1)).await;
        }
        Err(Error::new(format!(
            "pull request {id} was not completed within 30s of the completion request (mergeStatus \"{last_merge_status}\")"
        )))
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        let body = json!({"status": "abandoned"});
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pullRequests/{}", seg(id)), &[]), Some(&body)).await?;
        Ok(())
    }

    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // AZ-40
        for l in labels {
            let url = self.repo_url(&format!("/pullRequests/{}/labels", seg(id)), &[]);
            self.call_ok(Method::POST, &url, Some(&json!({"name": l}))).await?;
        }
        Ok(())
    }

    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // AZ-45
        for l in labels {
            let url = self.repo_url(&format!("/pullRequests/{}/labels/{}", seg(id), seg(l)), &[]);
            let r = self.call(Method::DELETE, &url, None).await?;
            if !r.ok() && r.status != 404 {
                return Err(r.error());
            }
        }
        Ok(())
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // AZ-50
        Ok(format!("https://{}/{}/{}/_git/{}/pullrequest/{id}", self.web_host, self.org, self.project, self.repo))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // AZ-60
        let state = match req.phase.as_str() {
            "success" => "succeeded",
            "failure" => "failed",
            _ => "pending",
        };
        let target_url = if req.url.is_empty() {
            // AZ-90: always dev.azure.com
            format!("https://dev.azure.com/{}/{}/_git/{}/commit/{}", self.org, self.project, self.repo, req.sha)
        } else {
            req.url.clone()
        };
        let body = json!({
            "context": {"name": req.name, "genre": "promoter"},
            "state": state,
            "description": req.description,
            "targetUrl": target_url,
        });
        let url = self.repo_url(&format!("/commits/{}/statuses", seg(&req.sha)), &[]);
        let v = self.call_ok(Method::POST, &url, Some(&body)).await?.json()?;
        // AZ-61
        let phase = match str_of(&v, &["state"]) {
            "succeeded" => "success",
            "failed" | "error" => "failure",
            _ => "pending",
        };
        // AZ-62
        let _ = tokio::time::timeout(Duration::from_secs(30), self.post_pr_statuses(&req.sha, &body)).await;
        Ok(CommitStatusResult { id: v.ci("id").and_then(id_string), sha: req.sha.clone(), phase: phase.to_string() })
    }
}
