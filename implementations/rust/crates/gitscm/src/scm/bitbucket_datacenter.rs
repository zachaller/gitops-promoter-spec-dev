//! Bitbucket Data Center (scm-bitbucket-datacenter.md).

use crate::http::{basic, id_string, seg, send, str_of, Resp};
use async_trait::async_trait;
use chrono::{TimeZone, Utc};
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};

pub const NO_LABELS: &str = "bitbucket datacenter does not support pull request labels";

/// SCM-5/SCM-6 (and git.md GIT-7): the API `Authorization` header value.
pub fn authorization(scm: &ScmContext) -> Result<String, Error> {
    if let Some(t) = scm.secret_value("token") {
        return Ok(format!("Bearer {t}"));
    }
    match (scm.secret_value("username"), scm.secret_value("password")) {
        (Some(u), Some(p)) => Ok(basic(u, p)),
        _ => Err(Error::new(format!(
            "secret \"{}\" must contain either 'token' or both 'username' and 'password'",
            scm.secret_name
        ))),
    }
}

pub struct BitbucketDataCenterClient {
    http: reqwest::Client,
    auth: String,
    domain: String,
    project: String,
    repo: String,
}

impl BitbucketDataCenterClient {
    pub fn new(http: reqwest::Client, scm: &ScmContext) -> Result<BitbucketDataCenterClient, Error> {
        let auth = authorization(scm)?;
        let r = scm.git_repository.spec.bitbucket_data_center.clone().unwrap_or_default();
        Ok(BitbucketDataCenterClient { http, auth, domain: scm.domain(), project: r.project, repo: r.name })
    }

    fn pr_path(&self) -> String {
        format!("/rest/api/1.0/projects/{}/repos/{}/pull-requests", seg(&self.project), seg(&self.repo))
    }

    fn url(&self, path: &str) -> String {
        format!("https://{}{path}", self.domain)
    }

    async fn call(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let mut h = vec![
            ("Authorization".to_string(), self.auth.clone()),
            ("Accept".to_string(), "application/json".to_string()),
        ];
        if body.is_none() {
            // BBD-2: every request carries the JSON content type (bodies get it from `send`).
            h.push(("Content-Type".to_string(), "application/json".to_string()));
        }
        let fut = send(&self.http, m.clone(), url, &h, body);
        match tokio::time::timeout(std::time::Duration::from_secs(30), fut).await {
            Ok(r) => r,
            Err(_) => Err(Error::new(format!("{m} {url}: request timed out after 30s"))),
        }
    }

    fn ref_obj(&self, branch: &str) -> Value {
        json!({"id": format!("refs/heads/{branch}"), "repository": {"slug": self.repo, "project": {"key": self.project}}})
    }

    async fn get_pr(&self, id: &str) -> Result<Value, Error> {
        let r = self.call(Method::GET, &self.url(&format!("{}/{}", self.pr_path(), seg(id))), None).await?;
        if r.status != 200 {
            return Err(r.error());
        }
        r.json()
    }

    /// BBD-15: the merge commit from the activities (at most 10 pages).
    async fn merge_commit_from_activities(&self, id: &str) -> Result<String, Error> {
        let mut start: i64 = 0;
        for _ in 0..10 {
            let url = self.url(&format!("{}/{}/activities?start={start}&limit=50", self.pr_path(), seg(id)));
            let r = self.call(Method::GET, &url, None).await?;
            if r.status != 200 {
                return Err(r.error());
            }
            let v = r.json()?;
            for a in v.ci("values").and_then(|x| x.as_array()).cloned().unwrap_or_default() {
                if str_of(&a, &["action"]) == "MERGED" {
                    return Ok(str_of(&a, &["commit", "id"]).to_string());
                }
            }
            if v.ci("isLastPage").and_then(|x| x.as_bool()).unwrap_or(true) {
                break;
            }
            match v.ci("nextPageStart").and_then(|x| x.as_i64()) {
                Some(n) => start = n,
                None => break,
            }
        }
        Ok(String::new())
    }
}

fn ms_time(v: &Value) -> Option<chrono::DateTime<Utc>> {
    let ms = v.as_i64()?;
    if ms <= 0 {
        return None;
    }
    Utc.timestamp_millis_opt(ms).single()
}

#[async_trait]
impl ScmClient for BitbucketDataCenterClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // BBD-10
        let path = self.pr_path();
        let at = format!("refs/heads/{source}");
        let q = crate::http::query(&[("at", &at), ("direction", "OUTGOING"), ("limit", "50"), ("state", "OPEN")]);
        let base = format!("{}?{q}", self.url(&path));
        let mut start: Option<i64> = None;
        for _ in 0..10 {
            let url = match start {
                Some(s) => format!("{base}&start={s}"),
                None => base.clone(),
            };
            let r = self.call(Method::GET, &url, None).await?;
            if r.status != 200 {
                // BBD-12
                return Err(Error::new(format!(
                    "unexpected status code {} when listing pull requests: {}",
                    r.status,
                    r.body.trim()
                )));
            }
            let v = r.json()?;
            for pr in v.ci("values").and_then(|x| x.as_array()).cloned().unwrap_or_default() {
                if str_of(&pr, &["fromRef", "displayId"]) == source
                    && str_of(&pr, &["toRef", "displayId"]) == target
                    && str_of(&pr, &["toRef", "repository", "project", "key"]).eq_ignore_ascii_case(&self.project)
                    && str_of(&pr, &["toRef", "repository", "slug"]).eq_ignore_ascii_case(&self.repo)
                {
                    return Ok(Some(FoundPullRequest {
                        id: pr.ci("id").and_then(id_string).unwrap_or_default(),
                        created_at: pr.ci("createdDate").and_then(ms_time),
                        labels: None,
                    }));
                }
            }
            if v.ci("isLastPage").and_then(|x| x.as_bool()).unwrap_or(true) {
                return Ok(None);
            }
            match v.ci("nextPageStart").and_then(|x| x.as_i64()) {
                Some(n) => start = Some(n),
                None => return Ok(None),
            }
        }
        // BBD-11
        Err(Error::new(format!("no matching open pull request in the first 10 pages of {path}")))
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // BBD-15
        let r = self.call(Method::GET, &self.url(&format!("{}/{}", self.pr_path(), seg(id))), None).await?;
        if r.status == 404 {
            return Ok(None);
        }
        if r.status != 200 {
            return Err(r.error());
        }
        let v = r.json()?;
        Ok(Some(match str_of(&v, &["state"]) {
            "MERGED" => {
                let mut sha = str_of(&v, &["properties", "mergeCommit", "id"]).to_string();
                if sha.is_empty() {
                    sha = self.merge_commit_from_activities(id).await?;
                }
                PullRequestInfo {
                    state: PullRequestState::Merged,
                    merged_at: v.ci("closedDate").and_then(ms_time),
                    merged_target_sha: sha,
                }
            }
            "DECLINED" | "SUPERSEDED" => {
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
        // BBD-20
        let body = json!({"title": title, "description": description, "fromRef": self.ref_obj(head), "toRef": self.ref_obj(base), "reviewers": []});
        let r = self.call(Method::POST, &self.url(&self.pr_path()), Some(&body)).await?;
        if r.status != 201 {
            return Err(Error::new(format!(
                "unexpected status code {} when creating pull request: {}",
                r.status,
                r.body.trim()
            )));
        }
        r.json()?
            .ci("id")
            .and_then(id_string)
            .ok_or_else(|| Error::new("Bitbucket Data Center returned empty pull request response"))
    }

    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error> {
        // BBD-25
        let pr = self.get_pr(id).await?;
        let body = json!({
            "id": pr.ci("id").cloned().unwrap_or_else(|| json!(id.parse::<i64>().unwrap_or(0))),
            "version": pr.ci("version").cloned().unwrap_or(json!(0)),
            "title": title,
            "description": description,
            "fromRef": self.ref_obj(str_of(&pr, &["fromRef", "displayId"])),
            "toRef": self.ref_obj(str_of(&pr, &["toRef", "displayId"])),
            "reviewers": [],
        });
        let r = self.call(Method::PUT, &self.url(&format!("{}/{}", self.pr_path(), seg(id))), Some(&body)).await?;
        if r.status != 200 {
            return Err(Error::new(format!(
                "unexpected status code {} when updating pull request: {}",
                r.status,
                r.body.trim()
            )));
        }
        Ok(())
    }

    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        expected_head_sha: &str,
    ) -> Result<String, Error> {
        // BBD-30
        let pr = self.get_pr(id).await?;
        let latest = str_of(&pr, &["fromRef", "latestCommit"]);
        if !latest.eq_ignore_ascii_case(expected_head_sha) {
            return Err(Error::new(format!(
                "source branch head \"{latest}\" of pull request {id} does not match the expected merge SHA \"{expected_head_sha}\""
            )));
        }
        // BBD-31
        let version = pr.ci("version").and_then(|x| x.as_i64()).unwrap_or(0);
        let mut body = json!({"strategyId": "no-ff"});
        if !commit_message.is_empty() {
            body["message"] = json!(commit_message);
        }
        let r = self
            .call(
                Method::POST,
                &self.url(&format!("{}/{}/merge?version={version}", self.pr_path(), seg(id))),
                Some(&body),
            )
            .await?;
        if r.status != 200 {
            return Err(Error::new(format!(
                "unexpected status code {} when merging pull request: {}",
                r.status,
                r.body.trim()
            )));
        }
        let v = r.json().unwrap_or(Value::Null);
        Ok(str_of(&v, &["properties", "mergeCommit", "id"]).to_string())
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        // BBD-35
        let pr = self.get_pr(id).await?;
        let version = pr.ci("version").and_then(|x| x.as_i64()).unwrap_or(0);
        let r = self
            .call(Method::POST, &self.url(&format!("{}/{}/decline?version={version}", self.pr_path(), seg(id))), None)
            .await?;
        if r.status != 200 {
            return Err(Error::new(format!(
                "unexpected status code {} when declining pull request: {}",
                r.status,
                r.body.trim()
            )));
        }
        Ok(())
    }

    async fn add_labels(&self, _id: &str, _labels: &[String]) -> Result<(), Error> {
        Err(Error::new(NO_LABELS))
    }

    async fn remove_labels(&self, _id: &str, _labels: &[String]) -> Result<(), Error> {
        Err(Error::new(NO_LABELS))
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // BBD-50
        Ok(format!(
            "https://{}/projects/{}/repos/{}/pull-requests/{id}",
            self.domain,
            seg(&self.project),
            seg(&self.repo)
        ))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // BBD-60
        let state = match req.phase.as_str() {
            "success" => "SUCCESSFUL",
            "failure" => "FAILED",
            _ => "INPROGRESS",
        };
        let url = if req.url.is_empty() {
            format!(
                "https://{}/projects/{}/repos/{}/commits/{}",
                self.domain,
                seg(&self.project),
                seg(&self.repo),
                req.sha
            )
        } else {
            req.url.clone()
        };
        let body = json!({"state": state, "key": req.name, "parent": req.name, "name": req.name, "url": url, "description": req.description});
        let path = format!(
            "/rest/api/1.0/projects/{}/repos/{}/commits/{}/builds",
            seg(&self.project),
            seg(&self.repo),
            seg(&req.sha)
        );
        let r = self.call(Method::POST, &self.url(&path), Some(&body)).await?;
        // BBD-61
        if !matches!(r.status, 200 | 201 | 204) {
            return Err(Error::new(format!("unexpected status code {} when setting build status", r.status)));
        }
        Ok(CommitStatusResult { id: None, sha: req.sha.clone(), phase: req.phase.clone() })
    }
}
