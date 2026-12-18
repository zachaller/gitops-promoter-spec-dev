use super::*;
use promoter_core::services::{CommitStatusRequest, CommitStatusResult, FoundPullRequest, PullRequestInfo};
use promoter_core::types::{PullRequestCommit, PullRequestSpec};
use std::sync::Mutex;

#[derive(Default)]
struct Fake {
    found: Option<FoundPullRequest>,
    get: Option<PullRequestInfo>,
    fail: Option<&'static str>,
    merged_sha: String,
    calls: Mutex<Vec<String>>,
}

impl Fake {
    fn call(&self, c: String) -> Result<(), Error> {
        self.calls.lock().unwrap().push(c.clone());
        match self.fail {
            Some(op) if c.starts_with(op) => Err(Error::new("boom")),
            _ => Ok(()),
        }
    }
    fn calls(&self) -> Vec<String> {
        self.calls.lock().unwrap().clone()
    }
}

#[async_trait]
impl ScmClient for Fake {
    async fn find_open_pull_request(&self, s: &str, t: &str) -> Result<Option<FoundPullRequest>, Error> {
        self.call(format!("find {s} {t}"))?;
        Ok(self.found.clone())
    }
    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error> {
        self.call(format!("get {id}"))?;
        Ok(self.get.clone())
    }
    async fn create_pull_request(&self, title: &str, head: &str, base: &str, _d: &str) -> Result<String, Error> {
        self.call(format!("create {title} {head} {base}"))?;
        Ok("7".into())
    }
    async fn update_pull_request(&self, id: &str, title: &str, _d: &str) -> Result<(), Error> {
        self.call(format!("update {id} {title}"))
    }
    async fn merge_pull_request(&self, id: &str, msg: &str, sha: &str) -> Result<String, Error> {
        self.call(format!("merge {id} {sha} {msg}"))?;
        Ok(self.merged_sha.clone())
    }
    async fn close_pull_request(&self, id: &str) -> Result<(), Error> {
        self.call(format!("close {id}"))
    }
    async fn add_labels(&self, id: &str, l: &[String]) -> Result<(), Error> {
        self.call(format!("add {id} {}", l.join(",")))
    }
    async fn remove_labels(&self, id: &str, l: &[String]) -> Result<(), Error> {
        self.call(format!("remove {id} {}", l.join(",")))
    }
    fn pull_request_url(&self, id: &str) -> Result<String, Error> {
        Ok(format!("https://x/pull/{id}"))
    }
    async fn set_commit_status(&self, _r: &CommitStatusRequest) -> Result<CommitStatusResult, Error> {
        unreachable!()
    }
}

fn pr() -> PullRequest {
    let mut p = PullRequest::new(
        Some("ns"),
        "p1",
        PullRequestSpec {
            title: "T".into(),
            description: "D".into(),
            source_branch: "env/dev-next".into(),
            target_branch: "env/dev".into(),
            state: "open".into(),
            commit: Some(PullRequestCommit { message: "Subject\n\nBody\n".into() }),
            merge_sha: "abc".into(),
            ..Default::default()
        },
    );
    p.metadata.generation = Some(1);
    p
}

fn now() -> DateTime<Utc> {
    DateTime::parse_from_rfc3339("2026-12-18T10:00:00Z").unwrap().with_timezone(&Utc)
}

#[test]
fn digest_matches_definition() {
    // sha256("T\0D")
    assert_eq!(digest("", ""), "6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d");
    assert_eq!(digest("T", "D").len(), 64);
    assert_ne!(digest("a", "bc"), digest("ab", "c"));
}

#[test]
fn terms() {
    let mut p = pr();
    assert!(!is_terminal(&p));
    p.status.state = "merged-or-closed".into();
    assert!(is_terminal(&p));
    p.status.state = "unknown".into();
    assert!(!is_terminal(&p));
    let mut st = PullRequestStatus::default();
    assert!(is_finalized(&st));
    st.id = "1".into();
    st.state = "open".into();
    assert!(!is_finalized(&st));
    st.state = "merged".into();
    assert!(!is_finalized(&st));
    st.merged_target_sha = "x".into();
    assert!(is_finalized(&st));
}

#[test]
fn skip_rule() {
    let mut p = pr();
    p.status.id = "1".into();
    p.status.observed_generation = Some(1);
    p.metadata.generation = Some(2);
    p.status.scm_synced_spec_digest = digest("T", "D");
    assert!(should_skip(&p));
    p.spec.labels = Some(vec!["a".into()]);
    assert!(!should_skip(&p));
    p.status.applied_labels = Some(vec!["a".into()]);
    assert!(should_skip(&p));
    p.metadata.generation = Some(1);
    assert!(!should_skip(&p));
}

#[test]
fn label_refresh() {
    let spec = Some(vec!["b".to_string(), "a".to_string()]);
    let applied = Some(vec!["c".to_string()]);
    let r = refresh_labels(&spec, &applied, &["z".into(), "c".into(), "a".into()]);
    assert_eq!(r, Some(vec!["a".to_string(), "c".to_string()]));
    assert_eq!(refresh_labels(&None, &None, &["a".into()]), None);
    assert_eq!(refresh_labels(&spec, &None, &["z".into()]), None);
}

#[test]
fn triggers() {
    let p = pr();
    assert!(should_trigger(None, &p));
    let mut q = p.clone();
    q.status.url = "https://x".into();
    assert!(!should_trigger(Some(&p), &q));
    q.status.state = "merged".into();
    assert!(should_trigger(Some(&p), &q));
    let mut t = p.clone();
    t.metadata.deletion_timestamp =
        Some(k8s_openapi::apimachinery::pkg::apis::meta::v1::Time(k8s_openapi::jiff::Timestamp::now()));
    t.status.id = "1".into();
    t.status.state = "open".into();
    assert!(should_trigger(Some(&p), &t));
    let mut u = t.clone();
    u.status.state = "closed".into();
    assert!(should_trigger(Some(&t), &u));
    let mut v = u.clone();
    v.metadata.finalizers = Some(vec!["x".into()]);
    assert!(should_trigger(Some(&u), &v));
}

#[tokio::test]
async fn create_then_stop() {
    let f = Fake::default();
    let p = pr();
    let mut st = p.status.clone();
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap();
    assert_eq!(f.calls(), vec!["find env/dev-next env/dev", "create T env/dev-next env/dev"]);
    assert_eq!(st.id, "7");
    assert_eq!(st.state, "open");
    assert_eq!(st.pr_creation_time.as_deref(), Some("2026-12-18T10:00:00Z"));
    assert_eq!(st.url, "https://x/pull/7");
    assert_eq!(st.scm_synced_spec_digest, digest("T", "D"));
    assert!(ev.is_empty());
}

#[tokio::test]
async fn create_failure_event_only_when_ready() {
    let f = Fake { fail: Some("create"), ..Default::default() };
    let p = pr();
    let mut st = p.status.clone();
    let mut ev = vec![];
    let e = live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap_err();
    assert_eq!(e.message, "failed to create pull request: boom");
    assert_eq!(ev[0].message, "Failed to create pull request p1 on SCM: boom");
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, false, now()).await.unwrap_err();
    assert!(ev.is_empty());
}

#[tokio::test]
async fn externally_closed() {
    let f = Fake::default();
    let mut p = pr();
    p.status.id = "3".into();
    p.status.state = "open".into();
    let mut st = p.status.clone();
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap();
    assert_eq!(st.state, "merged-or-closed");
    assert_eq!(ev[0].message, "Pull Request p1 (provider ID 3) was merged or closed directly on the SCM");
    assert_eq!(f.calls().len(), 1);
}

#[tokio::test]
async fn found_adopt_update_labels() {
    let f = Fake {
        found: Some(FoundPullRequest {
            id: "9".into(),
            created_at: Some(now()),
            labels: Some(vec!["third".into(), "old".into()]),
        }),
        ..Default::default()
    };
    let mut p = pr();
    p.spec.labels = Some(vec!["b".into(), "a".into()]);
    p.status.applied_labels = Some(vec!["old".into()]);
    let mut st = p.status.clone();
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap();
    assert_eq!(f.calls(), vec!["find env/dev-next env/dev", "update 9 T", "remove 9 old", "add 9 a,b"]);
    assert_eq!(st.applied_labels, Some(vec!["b".to_string(), "a".to_string()]));
    assert_eq!(st.id, "9");
    assert_eq!(ev[0].reason, "PullRequestUpdated");
}

#[tokio::test]
async fn found_synced_no_update() {
    let f =
        Fake { found: Some(FoundPullRequest { id: "9".into(), created_at: None, labels: None }), ..Default::default() };
    let mut p = pr();
    p.status.scm_synced_spec_digest = digest("T", "D");
    let mut st = p.status.clone();
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap();
    assert_eq!(f.calls().len(), 1);
}

#[tokio::test]
async fn merge_with_trailer() {
    let f = Fake {
        found: Some(FoundPullRequest { id: "9".into(), created_at: None, labels: None }),
        merged_sha: "m".into(),
        ..Default::default()
    };
    let mut p = pr();
    p.spec.state = "merged".into();
    p.spec.labels = Some(vec!["x".into()]);
    let mut st = p.status.clone();
    let mut ev = vec![];
    live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap();
    assert_eq!(f.calls()[1], "merge 9 abc Subject\n\nBody\n\nPull-request-merge-time: 2026-12-18T10:00:00Z");
    assert_eq!(f.calls().len(), 2);
    assert_eq!(st.state, "merged");
    assert_eq!(st.merged_target_sha, "m");
}

#[tokio::test]
async fn merge_failure() {
    let f = Fake {
        found: Some(FoundPullRequest { id: "9".into(), ..Default::default() }),
        fail: Some("merge"),
        ..Default::default()
    };
    let mut p = pr();
    p.spec.state = "merged".into();
    let mut st = p.status.clone();
    let mut ev = vec![];
    let e = live_scm(&f, &p, &mut st, &mut ev, true, now()).await.unwrap_err();
    assert_eq!(e.message, "failed to merge pull request: boom");
    assert_eq!(ev[0].reason, "PullRequestMergeFailed");
}

#[tokio::test]
async fn deletion_table() {
    let mut p = pr();
    p.status.id = "5".into();
    p.status.state = "open".into();
    // open -> close
    let f = Fake {
        get: Some(PullRequestInfo { state: PullRequestState::Open, merged_at: None, merged_target_sha: String::new() }),
        ..Default::default()
    };
    let mut st = p.status.clone();
    let mut ev = vec![];
    deletion_scm(&f, &p, &mut st, &mut ev).await.unwrap();
    assert_eq!(st.state, "closed");
    assert_eq!(f.calls(), vec!["get 5", "close 5"]);
    assert_eq!(ev[0].message, "Pull Request p1 closed");
    // open with merged-or-closed -> PR-13
    p.status.state = "merged-or-closed".into();
    let mut st = p.status.clone();
    let e = deletion_scm(&f, &p, &mut st, &mut vec![]).await.unwrap_err();
    assert!(e.message.starts_with("pull request \"5\" is open on the SCM, but the open pull request lookup"));
    // not found -> unknown
    let f = Fake::default();
    let mut st = p.status.clone();
    deletion_scm(&f, &p, &mut st, &mut vec![]).await.unwrap();
    assert_eq!(st.state, "unknown");
    // merged without SHA
    let f = Fake {
        get: Some(PullRequestInfo {
            state: PullRequestState::Merged,
            merged_at: None,
            merged_target_sha: String::new(),
        }),
        ..Default::default()
    };
    let mut st = p.status.clone();
    let e = deletion_scm(&f, &p, &mut st, &mut vec![]).await.unwrap_err();
    assert_eq!(e.message, "merged pull request \"5\" missing mergedTargetSha after Get");
    assert_eq!(st.state, "merged");
    // closed while merged
    p.status.state = "merged".into();
    let f = Fake {
        get: Some(PullRequestInfo {
            state: PullRequestState::Closed,
            merged_at: None,
            merged_target_sha: String::new(),
        }),
        ..Default::default()
    };
    let e = deletion_scm(&f, &p, &mut p.status.clone(), &mut vec![]).await.unwrap_err();
    assert_eq!(e.message, "pull request \"5\" was merged, but the SCM reports it closed");
}

#[test]
fn pr14_texts() {
    let e = resolve_error(
        ResolveError {
            message: "secret from ScmProvider not found: secrets \"s\" not found".into(),
            missing: Some(("Secret".into(), "s".into())),
        },
        true,
    );
    assert!(e
        .message
        .starts_with("this PullRequest cannot close its SCM pull request because Secret \"s\" is missing - either"));
    let e = resolve_error(
        ResolveError { message: "wrong ScmProvider configured for Repository".into(), missing: None },
        true,
    );
    assert_eq!(e.message, "failed to get PullRequest provider: wrong ScmProvider configured for Repository");
}
