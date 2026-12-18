//! The `fake` provider (scm.md: for unit tests of the original only): an in-memory SCM, no credentials.

use async_trait::async_trait;
use chrono::Utc;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::Error;
use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};

#[derive(Clone)]
struct Pr {
    id: u64,
    source: String,
    target: String,
    state: PullRequestState,
    labels: Vec<String>,
    created: chrono::DateTime<Utc>,
}

#[derive(Default)]
struct Store {
    next: u64,
    prs: HashMap<String, Vec<Pr>>,
}

fn store() -> &'static Mutex<Store> {
    static S: OnceLock<Mutex<Store>> = OnceLock::new();
    S.get_or_init(|| Mutex::new(Store { next: 1, ..Default::default() }))
}

pub struct FakeClient {
    key: String,
    domain: String,
    owner: String,
    name: String,
}

impl FakeClient {
    pub fn new(scm: &ScmContext) -> Arc<dyn ScmClient> {
        let r = scm.git_repository.spec.fake.clone().unwrap_or_default();
        Arc::new(FakeClient {
            key: format!("{}/{}", r.owner, r.name),
            domain: scm.domain(),
            owner: r.owner,
            name: r.name,
        })
    }
    fn with<T>(&self, f: impl FnOnce(&mut Vec<Pr>, &mut u64) -> T) -> T {
        let mut s = store().lock().unwrap();
        let s = &mut *s;
        let v = s.prs.entry(self.key.clone()).or_default();
        f(v, &mut s.next)
    }
}

fn not_found(id: &str) -> Error {
    Error::new(format!("pull request {id} not found"))
}

#[async_trait]
impl ScmClient for FakeClient {
    async fn find_open_pull_request(&self, source: &str, target: &str) -> Result<Option<FoundPullRequest>, Error> {
        Ok(self.with(|v, _| {
            v.iter().find(|p| p.state == PullRequestState::Open && p.source == source && p.target == target).map(|p| {
                FoundPullRequest { id: p.id.to_string(), created_at: Some(p.created), labels: Some(p.labels.clone()) }
            })
        }))
    }
    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        Ok(self.with(|v, _| {
            v.iter().find(|p| p.id.to_string() == id).map(|p| PullRequestInfo {
                state: p.state,
                merged_at: (p.state == PullRequestState::Merged).then(Utc::now),
                merged_target_sha: String::new(),
            })
        }))
    }
    async fn create_pull_request(
        &self,
        _title: &str,
        head: &str,
        base: &str,
        _description: &str,
    ) -> Result<String, Error> {
        self.with(|v, next| {
            if v.iter().any(|p| p.state == PullRequestState::Open && p.source == head && p.target == base) {
                return Err(Error::new("a pull request already exists for these branches"));
            }
            let id = *next;
            *next += 1;
            v.push(Pr {
                id,
                source: head.into(),
                target: base.into(),
                state: PullRequestState::Open,
                labels: vec![],
                created: Utc::now(),
            });
            Ok(id.to_string())
        })
    }
    async fn update_pull_request(&self, id: &str, _t: &str, _d: &str) -> Result<(), Error> {
        self.with(|v, _| v.iter().any(|p| p.id.to_string() == id).then_some(()).ok_or_else(|| not_found(id)))
    }
    async fn merge_pull_request(&self, id: &str, _m: &str, _s: &str) -> Result<String, Error> {
        self.with(|v, _| match v.iter_mut().find(|p| p.id.to_string() == id) {
            Some(p) => {
                p.state = PullRequestState::Merged;
                Ok(String::new())
            }
            None => Err(not_found(id)),
        })
    }
    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        self.with(|v, _| match v.iter_mut().find(|p| p.id.to_string() == id) {
            Some(p) => {
                p.state = PullRequestState::Closed;
                Ok(())
            }
            None => Err(not_found(id)),
        })
    }
    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        self.with(|v, _| match v.iter_mut().find(|p| p.id.to_string() == id) {
            Some(p) => {
                for l in labels {
                    if !p.labels.contains(l) {
                        p.labels.push(l.clone());
                    }
                }
                Ok(())
            }
            None => Err(not_found(id)),
        })
    }
    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error> {
        self.with(|v, _| match v.iter_mut().find(|p| p.id.to_string() == id) {
            Some(p) => {
                p.labels.retain(|l| !labels.contains(l));
                Ok(())
            }
            None => Err(not_found(id)),
        })
    }
    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        let host = if self.domain.is_empty() { "fake.example.com" } else { self.domain.as_str() };
        Ok(format!("https://{host}/{}/{}/pull/{id}", self.owner, self.name))
    }
    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        Ok(CommitStatusResult {
            id: Some(format!("{}-{}", req.sha, req.name)),
            sha: req.sha.clone(),
            phase: req.phase.clone(),
        })
    }
}
