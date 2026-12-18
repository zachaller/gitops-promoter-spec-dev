//! GitLab (scm-gitlab.md).

use crate::http::{id_string, parse_time, query, seg, send, str_of, Resp};
use async_trait::async_trait;
use promoter_core::jsonci::CiGet;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use reqwest::Method;
use serde_json::{json, Value};

pub struct GitLabClient {
    http: reqwest::Client,
    base: String,
    web: String,
    token: String,
    pid: i64,
    namespace: String,
    name: String,
}

/// SCM-6 token check, shared with the auth-header helper.
pub fn token(scm: &ScmContext) -> Result<String, Error> {
    scm.secret_value("token")
        .map(|s| s.to_string())
        .ok_or_else(|| Error::new(format!("secret \"{}\" is missing required data key 'token'", scm.secret_name)))
}

impl GitLabClient {
    pub fn new(http: reqwest::Client, scm: &ScmContext) -> Result<GitLabClient, Error> {
        let token = token(scm)?;
        let domain = scm.domain();
        let host = if domain.is_empty() { "gitlab.com".to_string() } else { domain };
        let r = scm.git_repository.spec.gitlab.clone().unwrap_or_default();
        Ok(GitLabClient {
            http,
            base: format!("https://{host}/api/v4"),
            web: format!("https://{host}"),
            token,
            pid: r.project_id,
            namespace: r.namespace,
            name: r.name,
        })
    }

    fn url(&self, rest: &str) -> String {
        format!("{}/projects/{}{rest}", self.base, self.pid)
    }

    async fn call(&self, m: Method, url: &str, body: Option<&Value>) -> Result<Resp, Error> {
        let h = vec![
            ("Private-Token".to_string(), self.token.clone()),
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

    async fn list_labels(&self) -> Result<Vec<String>, Error> {
        let mut out = Vec::new();
        let mut page: u64 = 1;
        loop {
            let r = self.call_ok(Method::GET, &self.url(&format!("/labels?page={page}&per_page=100")), None).await?;
            let items = r.json()?.as_array().cloned().unwrap_or_default();
            for l in &items {
                out.push(str_of(l, &["name"]).to_string());
            }
            let next = r.header("x-next-page").and_then(|s| s.trim().parse::<u64>().ok());
            let total = r.header("x-total-pages").and_then(|s| s.trim().parse::<u64>().ok());
            match (next, total) {
                (Some(n), _) if n > page => page = n,
                (None, Some(t)) if page < t => page += 1,
                (None, None) if items.len() == 100 => page += 1,
                _ => break,
            }
            if page > 10_000 {
                break;
            }
        }
        Ok(out)
    }

    async fn put_mr(&self, id: &str, body: Value) -> Result<Resp, Error> {
        self.call_ok(Method::PUT, &self.url(&format!("/merge_requests/{}", seg(id))), Some(&body)).await
    }
}

fn merged_sha(v: &Value) -> String {
    let m = str_of(v, &["merge_commit_sha"]);
    if m.is_empty() {
        str_of(v, &["squash_commit_sha"]).to_string()
    } else {
        m.to_string()
    }
}

/// GL-62: parses `Cannot transition status via :<event> from :<state> ...` and returns `<state>`.
fn transition_from_state(msg: &str) -> Option<String> {
    if !msg.contains("Cannot transition status") {
        return None;
    }
    let i = msg.find("from :")?;
    let rest = &msg[i + 6..];
    let st: String = rest.chars().take_while(|c| c.is_ascii_alphanumeric() || *c == '_').collect();
    Some(st)
}

#[async_trait]
impl ScmClient for GitLabClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        // GL-10
        let q = query(&[("source_branch", source), ("target_branch", target), ("state", "opened")]);
        let r = self.call_ok(Method::GET, &self.url(&format!("/merge_requests?{q}")), None).await?;
        let v = r.json()?;
        let Some(mr) = v.as_array().and_then(|a| a.first()).cloned() else { return Ok(None) };
        let labels = mr
            .ci("labels")
            .and_then(|l| l.as_array())
            .map(|a| {
                a.iter()
                    .map(|l| match l {
                        Value::String(s) => s.clone(),
                        o => str_of(o, &["name"]).to_string(),
                    })
                    .collect()
            })
            .unwrap_or_default();
        Ok(Some(FoundPullRequest {
            id: mr.ci("iid").and_then(id_string).unwrap_or_default(),
            created_at: parse_time(str_of(&mr, &["created_at"])),
            labels: Some(labels),
        }))
    }

    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        // GL-15
        let r = self.call(Method::GET, &self.url(&format!("/merge_requests/{}", seg(id))), None).await?;
        if r.status == 404 {
            return Ok(None);
        }
        if !r.ok() {
            return Err(r.error());
        }
        let v = r.json()?;
        match str_of(&v, &["state"]) {
            "merged" => Ok(Some(PullRequestInfo {
                state: PullRequestState::Merged,
                merged_at: parse_time(str_of(&v, &["merged_at"])),
                merged_target_sha: merged_sha(&v),
            })),
            "closed" => Ok(Some(PullRequestInfo {
                state: PullRequestState::Closed,
                merged_at: None,
                merged_target_sha: String::new(),
            })),
            _ => {
                let p = self.call_ok(Method::GET, &self.url(""), None).await?.json()?;
                let archived = p.ci("archived").and_then(|a| a.as_bool()) == Some(true);
                let state = if archived { PullRequestState::Closed } else { PullRequestState::Open };
                Ok(Some(PullRequestInfo { state, merged_at: None, merged_target_sha: String::new() }))
            }
        }
    }

    async fn create_pull_request(
        &self,
        title: &str,
        head: &str,
        base: &str,
        description: &str,
    ) -> Result<String, Error> {
        // GL-20
        let body = json!({"title": title, "source_branch": head, "target_branch": base, "description": description});
        let v = self.call_ok(Method::POST, &self.url("/merge_requests"), Some(&body)).await?.json()?;
        v.ci("iid").and_then(id_string).ok_or_else(|| Error::new("GitLab returned empty merge request response"))
    }

    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error> {
        self.put_mr(id, json!({"title": title, "description": description})).await?;
        Ok(())
    }

    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        expected_head_sha: &str,
    ) -> Result<String, Error> {
        // GL-30
        let mut b = serde_json::Map::new();
        b.insert("auto_merge".into(), json!(false));
        b.insert("should_remove_source_branch".into(), json!(false));
        b.insert("squash".into(), json!(false));
        b.insert("sha".into(), json!(expected_head_sha));
        if !commit_message.is_empty() {
            b.insert("merge_commit_message".into(), json!(commit_message));
        }
        let r = self
            .call_ok(Method::PUT, &self.url(&format!("/merge_requests/{}/merge", seg(id))), Some(&Value::Object(b)))
            .await?;
        Ok(merged_sha(&r.json()?))
    }

    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        self.put_mr(id, json!({"state_event": "close"})).await?;
        Ok(())
    }

    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GL-40, GL-41
        let existing = self.list_labels().await?;
        for l in labels {
            if existing.iter().any(|e| e == l) {
                continue;
            }
            let r =
                self.call(Method::POST, &self.url("/labels"), Some(&json!({"name": l, "color": "#00254a"}))).await?;
            if !r.ok() && r.status != 409 {
                return Err(r.error());
            }
        }
        // GL-42
        self.put_mr(id, json!({"add_labels": labels.join(",")})).await?;
        Ok(())
    }

    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        // GL-45
        if labels.is_empty() {
            return Ok(());
        }
        self.put_mr(id, json!({"remove_labels": labels.join(",")})).await?;
        Ok(())
    }

    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        // GL-50
        Ok(format!("{}/{}/{}/-/merge_requests/{id}", self.web, self.namespace, self.name))
    }

    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        // GL-60
        let state = match req.phase.as_str() {
            "success" => "success",
            "failure" => "failed",
            _ => "pending",
        };
        let body = json!({"state": state, "target_url": req.url, "name": req.name, "description": req.description});
        let r = self.call(Method::POST, &self.url(&format!("/statuses/{}", seg(&req.sha))), Some(&body)).await?;
        if r.status == 400 {
            // GL-62
            if transition_from_state(&r.message()).as_deref() == Some(state) {
                return Ok(CommitStatusResult { id: None, sha: req.sha.clone(), phase: req.phase.clone() });
            }
            return Err(r.error());
        }
        if !r.ok() {
            return Err(r.error());
        }
        let v = r.json()?;
        // GL-61 / SCM-82
        let phase = match str_of(&v, &["status"]) {
            "success" => "success",
            "pending" => "pending",
            _ => "failure",
        };
        Ok(CommitStatusResult { id: v.ci("id").and_then(id_string), sha: req.sha.clone(), phase: phase.to_string() })
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn transition() {
        assert_eq!(
            super::transition_from_state("Cannot transition status via :run from :running (Reason(s): x)").as_deref(),
            Some("running")
        );
        assert_eq!(super::transition_from_state("other"), None);
    }
}
