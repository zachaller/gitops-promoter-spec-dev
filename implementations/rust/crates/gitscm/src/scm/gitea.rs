//! Gitea and Forgejo (scm-gitea.md).

use crate::http::{basic, id_string, parse_time, seg, send, str_of, Resp};
use async_trait::async_trait;
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};

const PAGE: usize = 50;

/// SCM-5/SCM-6: the `Authorization` header value.
pub fn authorization(scm: &ScmContext) -> Result<String, Error> {
    let token = scm.secret_value("token");
    let user = scm.secret_value("username");
    let pass = scm.secret_value("password");
    let s = &scm.secret_name;
    match (token, user, pass) {
        (Some(_), Some(_), Some(_)) => Err(Error::new(format!(
            "too many authentication methods in the secret \"{s}\", choose one between token or user/password"
        ))),
        (Some(t), _, _) => Ok(format!("token {t}")),
        (None, Some(u), Some(p)) => Ok(basic(u, p)),
        _ => Err(Error::new(format!("missing token or user/password keys in the secret \"{s}\""))),
    }
}

pub struct GiteaClient {
    http: reqwest::Client,
    auth: String,
    base: String,
    domain: String,
    owner: String,
    repo: String,
    forgejo: bool,
}

impl GiteaClient {
    pub fn new(http: reqwest::Client, scm: &ScmContext, forgejo: bool) -> Result<GiteaClient, Error> {
        let auth = authorization(scm)?;
        let domain = scm.domain();
        let spec = &scm.git_repository.spec;
        let r = if forgejo { spec.forgejo.clone() } else { spec.gitea.clone() }.unwrap_or_default();
        Ok(GiteaClient {
            http,
            auth,
            base: format!("https://{domain}/api/v1"),
            domain,
            owner: r.owner,
            repo: r.name,
            forgejo,
        })
    }

    fn repo_url(&self, rest: &str) -> String {
        format!("{}/repos/{}/{}{rest}", self.base, seg(&self.owner), seg(&self.repo))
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

    /// GT-40: all repository labels as (name, id).
    async fn list_labels(&self) -> Result<Vec<(String, i64)>, Error> {
        let mut out = Vec::new();
        let mut page = 1;
        loop {
            let r =
                self.call_ok(Method::GET, &self.repo_url(&format!("/labels?page={page}&limit={PAGE}")), None).await?;
            let items = r.json()?.as_array().cloned().unwrap_or_default();
            for l in &items {
                out.push((str_of(l, &["name"]).to_string(), l.ci("id").and_then(|x| x.as_i64()).unwrap_or(0)));
            }
            if items.len() < PAGE || (r.has_link() && r.next_link().is_none()) {
                break;
            }
            page += 1;
            if page > 1000 {
                break;
            }
        }
        Ok(out)
    }

    async fn get_pr(&self, id: &str) -> Result<Value, Error> {
        self.call_ok(Method::GET, &self.repo_url(&format!("/pulls/{}", seg(id))), None).await?.json()
    }
}

#[async_trait]
impl ScmClient for GiteaClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // GT-10, GT-11
        for page in 1..=200 {
            let r = self
                .call_ok(Method::GET, &self.repo_url(&format!("/pulls?state=open&page={page}&limit={PAGE}")), None)
                .await?;
            let items = r.json()?.as_array().cloned().unwrap_or_default();
            for pr in &items {
                if str_of(pr, &["head", "label"]) == source && str_of(pr, &["base", "label"]) == target {
                    let labels = pr
                        .ci("labels")
                        .and_then(|l| l.as_array())
                        .map(|a| a.iter().map(|l| str_of(l, &["name"]).to_string()).collect())
                        .unwrap_or_default();
                    return Ok(Some(FoundPullRequest {
                        id: pr.ci("number").and_then(id_string).unwrap_or_default(),
                        created_at: parse_time(str_of(pr, &["created_at"])),
                        labels: Some(labels),
                    }));
                }
            }
            if items.is_empty() {
                return Ok(None);
            }
            let more = if r.has_link() { r.next_link().is_some() } else { items.len() >= PAGE };
            if !more {
                return Ok(None);
            }
        }
        Err(Error::new(format!(
            "no open pull request from \"{source}\" to \"{target}\" in the first 200 pages of open pull requests"
        )))
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // GT-15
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
        let state = if str_of(&v, &["state"]) == "closed" { PullRequestState::Closed } else { PullRequestState::Open };
        Ok(Some(PullRequestInfo { state, merged_at: None, merged_target_sha: String::new() }))
    }

    async fn create_pull_request(
        &self,
        title: &str,
        head: &str,
        base: &str,
        description: &str,
    ) -> Result<String, Error> {
        // GT-20
        let body = json!({"head": head, "base": base, "title": title, "body": description});
        let v = self.call_ok(Method::POST, &self.repo_url("/pulls"), Some(&body)).await?.json()?;
        v.ci("number").and_then(id_string).ok_or_else(|| Error::new("gitea returned empty pull request response"))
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
        // GT-30
        let pr = self.get_pr(id).await?;
        if str_of(&pr, &["state"]) != "open" {
            return Ok(String::new());
        }
        // GT-31
        let mut body = json!({
            "Do": "merge", "MergeMessageField": commit_message, "MergeTitleField": "", "MergeCommitID": "",
            "head_commit_id": expected_head_sha, "force_merge": false, "merge_when_checks_succeed": false,
        });
        if self.forgejo {
            body["delete_branch_after_merge"] = json!(false);
        }
        let r = self.call(Method::POST, &self.repo_url(&format!("/pulls/{}/merge", seg(id))), Some(&body)).await?;
        // GT-32
        if r.status == 200 || r.status == 201 {
            return Ok(String::new());
        }
        Err(Error::new(format!("gitea refused to merge pull request {id}: {}", r.status_line())))
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        // GT-35
        let pr = self.get_pr(id).await?;
        if str_of(&pr, &["state"]) != "open" {
            return Ok(());
        }
        // GT-36 / GT-90: Forgejo sends every field (clearing the description).
        let body =
            if self.forgejo { json!({"title": "", "body": "", "state": "closed"}) } else { json!({"state": "closed"}) };
        self.call_ok(Method::PATCH, &self.repo_url(&format!("/pulls/{}", seg(id))), Some(&body)).await?;
        Ok(())
    }

    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GT-40, GT-41
        let mut existing = self.list_labels().await?;
        let mut ids = Vec::new();
        for l in labels {
            if let Some((_, lid)) = existing.iter().find(|(n, _)| n == l) {
                ids.push(*lid);
                continue;
            }
            let r = self
                .call(
                    Method::POST,
                    &self.repo_url("/labels"),
                    Some(&json!({"name": l, "color": "00254a", "description": ""})),
                )
                .await?;
            if r.ok() {
                let v = r.json()?;
                ids.push(v.ci("id").and_then(|x| x.as_i64()).unwrap_or(0));
                continue;
            }
            if r.status == 422 {
                existing = self.list_labels().await?;
                if let Some((_, lid)) = existing.iter().find(|(n, _)| n == l) {
                    ids.push(*lid);
                    continue;
                }
            }
            return Err(r.error());
        }
        // GT-42
        self.call_ok(
            Method::POST,
            &self.repo_url(&format!("/issues/{}/labels", seg(id))),
            Some(&json!({"labels": ids})),
        )
        .await?;
        Ok(())
    }

    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GT-45
        let existing = self.list_labels().await?;
        for l in labels {
            let Some((_, lid)) = existing.iter().find(|(n, _)| n == l) else { continue };
            let r =
                self.call(Method::DELETE, &self.repo_url(&format!("/issues/{}/labels/{lid}", seg(id))), None).await?;
            if !r.ok() && r.status != 404 {
                return Err(r.error());
            }
        }
        Ok(())
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // GT-50
        Ok(format!("https://{}/{}/{}/pulls/{id}", self.domain, self.owner, self.repo))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // GT-60
        let state = match req.phase.as_str() {
            "success" => "success",
            "failure" => "failure",
            _ => "pending",
        };
        let body = json!({"state": state, "target_url": req.url, "description": req.description, "context": req.name});
        let v = self
            .call_ok(Method::POST, &self.repo_url(&format!("/statuses/{}", seg(&req.sha))), Some(&body))
            .await?
            .json()?;
        // GT-61
        Ok(CommitStatusResult { id: v.ci("id").and_then(id_string), sha: req.sha.clone(), phase: req.phase.clone() })
    }
}
