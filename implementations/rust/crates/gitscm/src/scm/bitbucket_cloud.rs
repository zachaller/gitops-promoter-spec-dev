//! Bitbucket Cloud (scm-bitbucket-cloud.md).

use crate::http::{id_string, parse_time, query, seg, send, str_of, Resp};
use async_trait::async_trait;
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};

pub const NO_LABELS: &str = "bitbucket cloud does not support pull request labels";

pub fn token(scm: &ScmContext) -> Result<String, Error> {
    crate::scm::gitlab::token(scm)
}

pub struct BitbucketCloudClient {
    http: reqwest::Client,
    api: String,
    web: String,
    token: String,
    owner: String,
    repo: String,
}

fn quote(s: &str) -> String {
    format!("\"{}\"", s.replace('\\', "\\\\").replace('"', "\\\""))
}

fn is_full_sha(s: &str) -> bool {
    (s.len() == 40 || s.len() == 64) && s.chars().all(|c| c.is_ascii_hexdigit())
}

fn empty_body() -> Value {
    json!({"title": "", "description": "", "source": {}, "destination": {}, "reviewers": [], "message": "", "close_source_branch": false})
}

impl BitbucketCloudClient {
    pub fn new(http: reqwest::Client, scm: &ScmContext) -> Result<BitbucketCloudClient, Error> {
        let token = token(scm)?;
        let domain = scm.domain();
        let (api, web) = if domain.is_empty() {
            ("https://api.bitbucket.org/2.0".to_string(), "https://bitbucket.org".to_string())
        } else {
            (format!("https://{domain}/2.0"), format!("https://{domain}"))
        };
        let r = scm.git_repository.spec.bitbucket_cloud.clone().unwrap_or_default();
        Ok(BitbucketCloudClient { http, api, web, token, owner: r.owner, repo: r.name })
    }

    fn repo_url(&self, rest: &str) -> String {
        format!("{}/repositories/{}/{}{rest}", self.api, seg(&self.owner), seg(&self.repo))
    }

    async fn call(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let h = vec![
            ("Authorization".to_string(), format!("Bearer {}", self.token)),
            ("Accept".to_string(), "application/json".to_string()),
        ];
        send(&self.http, m, url, &h, body).await
    }

    async fn call_ok(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let r = self.call(m, url, body).await?;
        if !r.ok() {
            return Err(with_body(&r));
        }
        Ok(r)
    }

    /// Resolves a (short) commit hash to the full one (BBC-15).
    async fn resolve_commit(&self, hash: &str) -> Result<String, Error> {
        let v = self.call_ok(Method::GET, &self.repo_url(&format!("/commit/{}", seg(hash))), None).await?.json()?;
        let full = str_of(&v, &["hash"]);
        if !is_full_sha(full) {
            return Err(Error::new(format!("commit {hash:?} resolved to {full:?}, which is not a full commit SHA")));
        }
        Ok(full.to_string())
    }
}

/// Error text including the response body (BBC-32).
fn with_body(r: &Resp) -> Error {
    Error::new(format!("{} {}: {} {}", r.method, r.url, r.status, crate::http::truncate(r.body.trim(), 1000)))
}

#[async_trait]
impl ScmClient for BitbucketCloudClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // BBC-10
        let q = format!(
            "source.branch.name={} AND destination.branch.name={} AND state=\"OPEN\"",
            quote(source),
            quote(target)
        );
        let mut url = Some(self.repo_url(&format!("/pullrequests/?{}", query(&[("q", &q)]))));
        let mut pages = 0;
        while let Some(u) = url {
            let v = self.call_ok(Method::GET, &u, None).await?.json()?;
            if let Some(pr) = v.ci("values").and_then(|x| x.as_array()).and_then(|a| a.first()) {
                return Ok(Some(FoundPullRequest {
                    id: pr.ci("id").and_then(id_string).unwrap_or_default(),
                    created_at: parse_time(str_of(pr, &["created_on"])),
                    labels: None,
                }));
            }
            url = v.ci("next").and_then(|n| n.as_str()).filter(|s| !s.is_empty()).map(|s| s.to_string());
            pages += 1;
            if pages >= 1000 {
                return Err(Error::new(format!(
                    "no open pull request from {source:?} to {target:?} in the first 1000 pages"
                )));
            }
        }
        Ok(None)
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // BBC-15
        let r = self.call(Method::GET, &self.repo_url(&format!("/pullrequests/{}", seg(id))), None).await?;
        if r.status == 404 {
            return Ok(None);
        }
        if !r.ok() {
            return Err(with_body(&r));
        }
        let v = r.json()?;
        Ok(Some(match str_of(&v, &["state"]) {
            "MERGED" => {
                let hash = str_of(&v, &["merge_commit", "hash"]);
                let sha = if hash.is_empty() { String::new() } else { self.resolve_commit(hash).await? };
                PullRequestInfo { state: PullRequestState::Merged, merged_at: None, merged_target_sha: sha }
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
        // BBC-20
        let body = json!({
            "title": title, "description": description,
            "source": {"branch": {"name": head}}, "destination": {"branch": {"name": base}},
            "reviewers": [], "message": "", "close_source_branch": false,
        });
        let v = self.call_ok(Method::POST, &self.repo_url("/pullrequests/"), Some(&body)).await?.json()?;
        v.ci("id").and_then(id_string).ok_or_else(|| Error::new("Bitbucket returned empty pull request response"))
    }

    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error> {
        // BBC-25
        let mut body = empty_body();
        body["title"] = json!(title);
        body["description"] = json!(description);
        self.call_ok(Method::PUT, &self.repo_url(&format!("/pullrequests/{}", seg(id))), Some(&body)).await?;
        Ok(())
    }

    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        _expected_head_sha: &str,
    ) -> Result<String, Error> {
        // BBC-30 (no expected head SHA)
        let mut body = empty_body();
        body["message"] = json!(commit_message);
        let r = self
            .call_ok(Method::POST, &self.repo_url(&format!("/pullrequests/{}/merge", seg(id))), Some(&body))
            .await?;
        if r.status == 202 {
            // BBC-90: asynchronous merge accepted; get pull request reports the result.
            return Ok(String::new());
        }
        // BBC-31
        let v = r.json().unwrap_or(Value::Null);
        let hash = str_of(&v, &["merge_commit", "hash"]);
        if hash.is_empty() {
            return Ok(String::new());
        }
        Ok(self.resolve_commit(hash).await.unwrap_or_default())
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        // BBC-35
        self.call_ok(Method::POST, &self.repo_url(&format!("/pullrequests/{}/decline", seg(id))), Some(&empty_body()))
            .await?;
        Ok(())
    }

    async fn add_labels(&self, _id: &str, _labels: &[String]) -> Result<(), Error> {
        Err(Error::new(NO_LABELS))
    }

    async fn remove_labels(&self, _id: &str, _labels: &[String]) -> Result<(), Error> {
        Err(Error::new(NO_LABELS))
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // BBC-50
        Ok(format!("{}/{}/{}/pull-requests/{id}", self.web, self.owner, self.repo))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // BBC-60
        let state = match req.phase.as_str() {
            "success" => "SUCCESSFUL",
            "failure" => "FAILED",
            _ => "INPROGRESS",
        };
        let url = if req.url.is_empty() {
            format!("{}/{}/{}/commits/{}", self.web, self.owner, self.repo, req.sha)
        } else {
            req.url.clone()
        };
        let key: String = req.name.chars().take(40).collect();
        let body = json!({"key": key, "state": state, "url": url, "description": req.description});
        let v = self
            .call_ok(Method::POST, &self.repo_url(&format!("/commit/{}/statuses/build", seg(&req.sha))), Some(&body))
            .await?
            .json()?;
        // BBC-61
        let Some(st) = v.ci("state").and_then(|s| s.as_str()) else {
            return Err(Error::new("state field missing or invalid type in Bitbucket API response"));
        };
        let phase = match st {
            "SUCCESSFUL" => "success",
            "INPROGRESS" => "pending",
            _ => "failure",
        };
        Ok(CommitStatusResult { id: None, sha: req.sha.clone(), phase: phase.to_string() })
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn quoting() {
        assert_eq!(super::quote("a\"b\\c"), "\"a\\\"b\\\\c\"");
    }
}
