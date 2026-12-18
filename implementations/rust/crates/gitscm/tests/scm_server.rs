//! Integration tests against the test SCM server of the devcluster (admin API `PROMOTER_SCM_ADMIN`, default
//! `http://127.0.0.1:9200`). Each test is skipped when the admin API is not reachable.
//! Repositories are created with owners prefixed `m1`.

use promoter_core::scmresolve::{ProviderKind, ScmContext};
use promoter_core::services::*;
use promoter_core::types::*;
use promoter_gitscm::git::GitServiceImpl;
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

fn admin_base() -> String {
    std::env::var("PROMOTER_SCM_ADMIN").unwrap_or_else(|_| "http://127.0.0.1:9200".into())
}

async fn admin(method: &str, path: &str, body: Option<Value>) -> Value {
    let c = reqwest::Client::new();
    let m = reqwest::Method::from_bytes(method.as_bytes()).unwrap();
    let mut rb = c.request(m, format!("{}{path}", admin_base()));
    if let Some(b) = body {
        rb = rb.json(&b);
    }
    let r = rb.send().await.expect("admin request");
    let status = r.status();
    let t = r.text().await.unwrap();
    assert!(status.is_success(), "admin {method} {path}: {status} {t}");
    serde_json::from_str(&t).unwrap_or(Value::Null)
}

struct Env {
    http: reqwest::Client,
    info: Value,
}

async fn env() -> Option<Env> {
    let c = reqwest::Client::builder().timeout(Duration::from_secs(3)).build().unwrap();
    let pem = match c.get(format!("{}/ca.pem", admin_base())).send().await {
        Ok(r) if r.status().is_success() => r.bytes().await.ok()?,
        _ => {
            eprintln!("SCM server not reachable; skipping");
            return None;
        }
    };
    let pem_path = std::env::temp_dir().join("m1-scm-ca.pem");
    std::fs::write(&pem_path, &pem).unwrap();
    std::env::set_var("GIT_SSL_CAINFO", &pem_path);
    let http = promoter_core::http::client_builder(Some(&pem)).timeout(Duration::from_secs(30)).build().unwrap();
    let info = admin("GET", "/api/info", None).await;
    Some(Env { http, info })
}

fn uniq() -> String {
    format!("{}{:04x}", chrono::Utc::now().format("%H%M%S"), rand::random::<u16>())
}

/// Builds a ScmContext for `provider` and returns it with the admin repo id.
async fn setup(e: &Env, provider: &str, secret: BTreeMap<String, String>) -> (ScmContext, i64) {
    let domain = e.info["providers"][provider]["domain"].as_str().unwrap().to_string();
    let name = format!("r{}", uniq());
    let owner = if provider == "bitbucketdatacenter" { "M1PRJ".to_string() } else { "m1-org".to_string() };
    let repo = admin(
        "POST",
        "/api/repos",
        Some(json!({"provider": provider, "owner": owner, "project": "m1proj", "name": name, "init": true})),
    )
    .await;
    let id = repo["id"].as_i64().unwrap();
    let mut ps = ScmProviderSpec { secret_ref: Some(NameRef { name: "m1-secret".into() }), ..Default::default() };
    let mut gs = GitRepositorySpec::default();
    let on = OwnerNameRepo { owner: owner.clone(), name: name.clone() };
    let dp = DomainProvider { domain: domain.clone() };
    let pt = match provider {
        "github" => {
            ps.github = Some(GitHubProvider { app_id: 910001, domain, installation_id: 0 });
            gs.github = Some(on);
            ProviderType::GitHub
        }
        "gitlab" => {
            ps.gitlab = Some(dp);
            gs.gitlab = Some(GitLabRepo { namespace: owner, name, project_id: id });
            ProviderType::GitLab
        }
        "azuredevops" => {
            ps.azure_dev_ops = Some(AzureDevOpsProvider { domain, organization: owner, workload_identity: None });
            gs.azure_dev_ops = Some(ProjectNameRepo { project: "m1proj".into(), name });
            ProviderType::AzureDevOps
        }
        "bitbucket" => {
            ps.bitbucket_cloud = Some(dp);
            gs.bitbucket_cloud = Some(on);
            ProviderType::BitbucketCloud
        }
        "gitea" => {
            ps.gitea = Some(dp);
            gs.gitea = Some(on);
            ProviderType::Gitea
        }
        "forgejo" => {
            ps.forgejo = Some(dp);
            gs.forgejo = Some(on);
            ProviderType::Forgejo
        }
        "bitbucketdatacenter" => {
            ps.bitbucket_data_center = Some(dp);
            gs.bitbucket_data_center = Some(ProjectNameRepo { project: owner, name });
            ProviderType::BitbucketDataCenter
        }
        _ => unreachable!(),
    };
    let scm = ScmContext {
        namespace: "m1".into(),
        git_repository: GitRepository::new(Some("m1"), "repo", gs),
        provider_kind: ProviderKind::ScmProvider,
        provider_name: "m1-provider".into(),
        provider: ps,
        provider_type: pt,
        secret_name: "m1-secret".into(),
        secret_namespace: "m1".into(),
        secret_data: secret,
    };
    (scm, id)
}

fn token_secret() -> BTreeMap<String, String> {
    BTreeMap::from([("token".to_string(), "devtoken".to_string())])
}

async fn github_secret() -> BTreeMap<String, String> {
    // A fresh RSA key registered as App 910001 with an installation for m1-org.
    let dir = std::env::temp_dir().join("m1-ghapp");
    std::fs::create_dir_all(&dir).unwrap();
    let key = dir.join("app.pem");
    if !key.exists() {
        let st = std::process::Command::new("openssl").args(["genrsa", "-out"]).arg(&key).arg("2048").status().unwrap();
        assert!(st.success());
    }
    let pem = std::fs::read_to_string(&key).unwrap();
    admin(
        "POST",
        "/api/github/apps",
        Some(json!({"appID": 910001, "publicKeyPEM": pem, "installations": [{"id": 910011, "account": "m1-org"}]})),
    )
    .await;
    BTreeMap::from([("githubAppPrivateKey".to_string(), pem)])
}

async fn commit(repo: i64, branch: &str, files: Value, parent: Option<&str>) -> String {
    let mut b = json!({"branch": branch, "files": files});
    if let Some(p) = parent {
        b["parent"] = json!(p);
    }
    admin("POST", &format!("/api/repos/{repo}/commits"), Some(b)).await["sha"].as_str().unwrap().to_string()
}

async fn branch_sha(repo: i64, branch: &str) -> String {
    admin("GET", &format!("/api/repos/{repo}"), None).await["branches"][branch].as_str().unwrap_or("").to_string()
}

async fn find_eventually(c: &Arc<dyn ScmClient>, s: &str, t: &str) -> FoundPullRequest {
    for _ in 0..30 {
        if let Some(f) = c.find_open_pull_request(s, t).await.unwrap() {
            return f;
        }
        tokio::time::sleep(Duration::from_millis(300)).await;
    }
    panic!("pull request not found");
}

async fn exercise(provider: &str, secret: BTreeMap<String, String>, labels: bool) {
    let Some(e) = env().await else { return };
    let (scm, repo) = setup(&e, provider, secret).await;
    let main = branch_sha(repo, "main").await;
    commit(repo, "env/dev", json!({"a.txt": "dev"}), Some(&main)).await;
    let head = commit(repo, "env/dev-next", json!({"b.txt": "x"}), Some(&main)).await;
    let c = promoter_gitscm::scm::build_client(e.http.clone(), &scm).await.unwrap();

    assert!(c.find_open_pull_request("env/dev-next", "env/dev").await.unwrap().is_none());
    let id = c.create_pull_request("title 1", "env/dev-next", "env/dev", "desc").await.unwrap();
    let f = find_eventually(&c, "env/dev-next", "env/dev").await;
    assert_eq!(f.id, id);
    assert!(f.created_at.is_some());
    // a second create fails (SCM-41)
    let dup = c.create_pull_request("title 1", "env/dev-next", "env/dev", "desc").await;
    eprintln!("{provider} duplicate create: {dup:?}");
    if provider != "bitbucket" {
        assert!(dup.is_err());
    }
    c.update_pull_request(&id, "title 2", "desc 2").await.unwrap();
    let pr = admin("GET", &format!("/api/repos/{repo}/pulls/{id}"), None).await;
    assert_eq!(pr["title"], "title 2", "{pr}");
    assert_eq!(pr["body"], "desc 2", "{pr}");
    let info = c.get_pull_request(&id).await.unwrap().unwrap();
    assert_eq!(info.state, PullRequestState::Open);
    let url = c.pull_request_url(&id).unwrap();
    eprintln!("{provider} url: {url}");

    if labels {
        let ls = vec!["env/dev".to_string(), "promoter".to_string()];
        c.add_labels(&id, &ls).await.unwrap();
        c.add_labels(&id, &["zzz".to_string()]).await.unwrap();
        let pr = admin("GET", &format!("/api/repos/{repo}/pulls/{id}"), None).await;
        eprintln!("{provider} labels: {}", pr["labels"]);
        assert_eq!(pr["labels"].as_array().unwrap().len(), 3, "{pr}");
        c.remove_labels(&id, &["promoter".to_string(), "nope".to_string()]).await.unwrap();
        let pr = admin("GET", &format!("/api/repos/{repo}/pulls/{id}"), None).await;
        assert_eq!(pr["labels"].as_array().unwrap().len(), 2, "{pr}");
        if provider != "azuredevops" {
            let f = find_eventually(&c, "env/dev-next", "env/dev").await;
            assert_eq!(f.labels.unwrap().len(), 2);
        }
    } else {
        let err = c.add_labels(&id, &["x".to_string()]).await.unwrap_err();
        assert!(err.message.contains("does not support pull request labels"));
    }

    // commit statuses (SCM-80..SCM-82)
    let mut req = CommitStatusRequest {
        sha: head.clone(),
        name: "m1-check".into(),
        description: "waiting".into(),
        phase: "pending".into(),
        url: String::new(),
        ..Default::default()
    };
    let r1 = c.set_commit_status(&req).await.unwrap();
    assert_eq!(r1.phase, "pending");
    assert_eq!(r1.sha, head);
    req.current_id = r1.id.clone().unwrap_or_default();
    req.current_sha = r1.sha.clone();
    req.current_phase = r1.phase.clone();
    let r1b = c.set_commit_status(&req).await.unwrap(); // same state again (GL-62)
    assert_eq!(r1b.phase, "pending");
    req.phase = "success".into();
    req.description = "ok".into();
    req.url = "https://example.com/x".into();
    let r2 = c.set_commit_status(&req).await.unwrap();
    assert_eq!(r2.phase, "success");
    let sts = admin("GET", &format!("/api/statuses?repo={repo}&sha={head}"), None).await;
    eprintln!("{provider} statuses: {sts}");
    let last = sts.as_array().unwrap().iter().filter(|s| s["context"] == "m1-check").last().cloned().unwrap();
    assert!(
        ["success", "SUCCESSFUL", "succeeded"].contains(&last["state"].as_str().unwrap_or(""))
            || last["conclusion"] == "success",
        "{last}"
    );
    // unknown commit fails (SCM-83)
    let mut bad = req.clone();
    bad.sha = "0123456789012345678901234567890123456789".into();
    bad.current_id.clear();
    assert!(c.set_commit_status(&bad).await.is_err());

    // merge with a wrong expected SHA is refused (SCM-51), except Bitbucket Cloud
    if provider != "bitbucket" {
        let wrong = "1111111111111111111111111111111111111111";
        assert!(c.merge_pull_request(&id, "msg", wrong).await.is_err());
    }
    let mut merged = String::new();
    let mut last_err = None;
    for _ in 0..20 {
        match c.merge_pull_request(&id, "Merge msg\n\nPull-request-merge-time: 2026-01-01T00:00:00Z", &head).await {
            Ok(s) => {
                merged = s;
                last_err = None;
                break;
            }
            Err(err) => {
                eprintln!("{provider} merge: {err}");
                last_err = Some(err);
                tokio::time::sleep(Duration::from_millis(500)).await;
            }
        }
    }
    assert!(last_err.is_none(), "{last_err:?}");
    let tip = branch_sha(repo, "env/dev").await;
    let mut info = c.get_pull_request(&id).await.unwrap().unwrap();
    for _ in 0..20 {
        if info.state == PullRequestState::Merged {
            break;
        }
        tokio::time::sleep(Duration::from_millis(500)).await;
        info = c.get_pull_request(&id).await.unwrap().unwrap();
    }
    assert_eq!(info.state, PullRequestState::Merged);
    eprintln!("{provider} merge returned {merged:?}, get {info:?}, tip {tip}");
    if !merged.is_empty() {
        assert_eq!(merged, tip);
    }
    assert_eq!(info.merged_target_sha, tip);
    assert!(c.find_open_pull_request("env/dev-next", "env/dev").await.unwrap().is_none());

    // close
    let h2 = commit(repo, "env/dev-next", json!({"c.txt": "y"}), None).await;
    let _ = h2;
    let id2 = c.create_pull_request("t", "env/dev-next", "env/dev", "").await.unwrap();
    c.close_pull_request(&id2).await.unwrap();
    let info = c.get_pull_request(&id2).await.unwrap().unwrap();
    assert_eq!(info.state, PullRequestState::Closed);
    // not found
    assert!(c.get_pull_request("987654").await.unwrap().is_none());
}

#[tokio::test]
async fn github() {
    // Registering the GitHub App needs the server, so check for it first like `exercise` does.
    if env().await.is_none() {
        return;
    }
    exercise("github", github_secret().await, true).await;
}
#[tokio::test]
async fn gitlab() {
    exercise("gitlab", token_secret(), true).await;
}
#[tokio::test]
async fn azuredevops() {
    exercise("azuredevops", token_secret(), true).await;
}
#[tokio::test]
async fn bitbucket_cloud() {
    exercise("bitbucket", token_secret(), false).await;
}
#[tokio::test]
async fn gitea() {
    exercise("gitea", token_secret(), true).await;
}
#[tokio::test]
async fn forgejo() {
    exercise("forgejo", token_secret(), true).await;
}
#[tokio::test]
async fn bitbucket_datacenter() {
    exercise("bitbucketdatacenter", token_secret(), false).await;
}

#[tokio::test]
async fn secret_errors() {
    let Some(e) = env().await else { return };
    let empty = BTreeMap::new();
    let cases = [
        ("gitlab", "secret \"m1-secret\" is missing required data key 'token'"),
        ("bitbucket", "secret \"m1-secret\" is missing required data key 'token'"),
        ("azuredevops", "azure DevOps token not found in secret"),
        ("gitea", "missing token or user/password keys in the secret \"m1-secret\""),
        ("bitbucketdatacenter", "secret \"m1-secret\" must contain either 'token' or both 'username' and 'password'"),
    ];
    for (p, want) in cases {
        let (scm, _) = setup(&e, p, empty.clone()).await;
        let err = promoter_gitscm::scm::build_client(e.http.clone(), &scm).await.err().unwrap();
        assert_eq!(err.message, want);
    }
    let (scm, _) = setup(
        &e,
        "forgejo",
        BTreeMap::from([
            ("token".into(), "t".into()),
            ("username".into(), "u".into()),
            ("password".into(), "p".into()),
        ]),
    )
    .await;
    let err = promoter_gitscm::scm::build_client(e.http.clone(), &scm).await.err().unwrap();
    assert_eq!(
        err.message,
        "too many authentication methods in the secret \"m1-secret\", choose one between token or user/password"
    );
    // GitHub: App not installed for the owner (GH-6)
    let (mut scm, _) = setup(&e, "github", github_secret().await).await;
    scm.git_repository.spec.github.as_mut().unwrap().owner = "m1-nobody".into();
    let err = promoter_gitscm::scm::build_client(e.http.clone(), &scm).await.err().unwrap();
    assert_eq!(err.message, "installation of app 910001 not found for org: m1-nobody");
}

// ============================================================================ git

async fn git_repo(e: &Env, provider: &str, secret: BTreeMap<String, String>) -> (Arc<dyn GitRepo>, i64, ScmContext) {
    let (scm, id) = setup(e, provider, secret).await;
    let svc = GitServiceImpl::with_base(std::env::temp_dir().join(format!("m1-git-{}", uniq())));
    let r = svc.open_with(&e.http, &scm).await.map_err(|e| e.to_string()).unwrap();
    (r, id, scm)
}

#[tokio::test]
async fn git_all_providers_basic() {
    let Some(e) = env().await else { return };
    for (p, s) in [
        ("github", github_secret().await),
        ("gitlab", token_secret()),
        ("azuredevops", token_secret()),
        ("bitbucket", token_secret()),
        ("gitea", token_secret()),
        ("forgejo", token_secret()),
        ("bitbucketdatacenter", token_secret()),
    ] {
        let (r, id, _) = git_repo(&e, p, s).await;
        let main = branch_sha(id, "main").await;
        let a = commit(id, "env/a", json!({"f": "1"}), Some(&main)).await;
        let b = commit(id, "env/a-next", json!({"f": "2"}), Some(&main)).await;
        assert_eq!(r.branch_tip("env/a").await.unwrap(), a, "{p}");
        let err = r.branch_tip("nope").await.unwrap_err();
        assert!(err.message.contains("couldn't find remote ref refs/heads/nope"), "{p}: {err}");
        assert!(r.has_conflict("env/a", &a, "env/a-next", &b).await.unwrap(), "{p}");
        r.resolve_conflict("env/a", &a, "env/a-next", &b, "").await.unwrap();
        let nb = branch_sha(id, "env/a-next").await;
        assert_ne!(nb, b);
        assert!(!r.has_conflict("env/a", &a, "env/a-next", &nb).await.unwrap(), "{p}");
        let m = r.commit_metadata(&nb).await.unwrap();
        assert_eq!(m.subject, "Merge env/a into env/a-next (ours)");
        assert_eq!(m.author, "GitOps Promoter");
        r.fetch_notes().await.unwrap();
        let tips = promoter_gitscm::git::GitServiceImpl::new();
        let _ = tips;
        eprintln!("{p}: ok");
    }
}

#[tokio::test]
async fn git_bbdc_basic_auth_and_errors() {
    let Some(e) = env().await else { return };
    // GIT-7
    let (scm, _) = setup(&e, "bitbucketdatacenter", BTreeMap::from([("username".into(), "u".into())])).await;
    let svc = GitServiceImpl::with_base(std::env::temp_dir().join(format!("m1-git-{}", uniq())));
    match svc.open_with(&e.http, &scm).await {
        Err(GitOpenError::Auth(err)) => {
            assert_eq!(
                err.message,
                "secret \"m1-secret\" must contain either 'token' or both 'username' and 'password'"
            )
        }
        _ => panic!("expected auth error"),
    }
    // username/password: the server's own user with the token as password
    let (scm, id) = setup(
        &e,
        "bitbucketdatacenter",
        BTreeMap::from([
            ("username".into(), "bitbucketdatacenter-user".into()),
            ("password".into(), "devtoken".into()),
        ]),
    )
    .await;
    let r = svc.open_with(&e.http, &scm).await.map_err(|e| e.to_string()).unwrap();
    assert_eq!(r.branch_tip("main").await.unwrap(), branch_sha(id, "main").await);
    // wrong token: clone fails, no hang (GIT-3)
    let (scm, _) = setup(&e, "gitlab", BTreeMap::from([("token".into(), "wrong".into())])).await;
    match svc.open_with(&e.http, &scm).await {
        Err(GitOpenError::Clone(err)) => eprintln!("clone error: {err}"),
        _ => panic!("expected clone error"),
    }
}

#[tokio::test]
async fn git_metadata_notes_restore() {
    let Some(e) = env().await else { return };
    let (r, id, _) = git_repo(&e, "gitea", token_secret()).await;
    let svc = GitServiceImpl::with_base(std::env::temp_dir().join(format!("m1-git-{}", uniq())));
    let _ = svc;
    let main = branch_sha(id, "main").await;
    let dry1 = "1111111111111111111111111111111111111111";
    let dry2 = "2222222222222222222222222222222222222222";
    let meta1 = json!({"drySha": dry1, "repoURL": "x", "author": "Jane <j@x>", "date": "2026-01-02T03:04:05+02:00", "subject": "s1", "body": "b1",
        "references": [{"commit": {"sha": "nothex", "repoURL": "ftp://x"}}, {"commit": {"sha": dry2, "repoURL": "https://a/b"}}]})
    .to_string();
    let c1 = commit(id, "env/prod", json!({"apps/hydrator.metadata": meta1}), Some(&main)).await;
    let meta2 = json!({"drySha": dry2, "date": "2026-01-03T00:00:00Z"}).to_string();
    // c2: a "PR merge" with trailers
    let c2 = admin(
        "POST",
        &format!("/api/repos/{id}/commits"),
        Some(json!({"branch": "env/prod", "files": {"apps/hydrator.metadata": meta2, "apps/x.yaml": "v2", "other.txt": "o"},
            "message": "Promote\n\nbody line\n\nSha-dry-proposed: 3333333333333333333333333333333333333333\nPull-request-id: 7",
            "notes": {"hydrator.metadata": json!({"drySha": dry2}).to_string()}})),
    )
    .await["sha"]
        .as_str()
        .unwrap()
        .to_string();
    let tip = r.branch_tip("env/prod").await.unwrap();
    assert_eq!(tip, c2);
    r.fetch_notes().await.unwrap();
    // GIT-22
    let d = r.dry_metadata(&c1, "apps").await.unwrap();
    assert_eq!(d.sha, dry1);
    assert_eq!(d.commit_time.as_deref(), Some("2026-01-02T01:04:05Z"));
    assert_eq!(d.repo_url, r.web_url());
    assert!(!d.repo_url.ends_with(".git"));
    assert_eq!(d.references.len(), 2);
    assert_eq!(d.references[0].commit.as_ref().unwrap().sha, "");
    assert_eq!(d.references[0].commit.as_ref().unwrap().repo_url, "");
    assert_eq!(d.references[1].commit.as_ref().unwrap().sha, dry2);
    assert!(r.dry_metadata(&c1, "").await.unwrap().is_empty());
    // GIT-30
    let m = r.commit_metadata(&c2).await.unwrap();
    assert_eq!(m.subject, "Promote");
    assert!(m.body.starts_with("body line"));
    // GIT-36
    let t = r.commit_trailers(&c2).await.unwrap();
    assert_eq!(t["Pull-request-id"], vec!["7".to_string()]);
    // GIT-42
    assert_eq!(r.hydrator_note_dry_sha(&c2, dry2).await.unwrap().as_deref(), Some(dry2));
    assert_eq!(r.hydrator_note_dry_sha(&c1, "").await.unwrap(), None);
    // GIT-23 malformed
    let bad = commit(id, "env/bad", json!({"hydrator.metadata": "{\"date\":\"\"}"}), Some(&main)).await;
    r.branch_tip("env/bad").await.unwrap();
    let err = r.dry_metadata(&bad, "").await.unwrap_err();
    assert!(
        err.message
            .starts_with(&format!("could not unmarshal metadata file \"hydrator.metadata\" at revision \"{bad}\": ")),
        "{err}"
    );
    // GIT-52: note on c2 (merge commit with one parent)
    assert!(r.history_note(&c2).await.unwrap().is_none());
    let res = r
        .write_promotion_note(
            &c2,
            "Promote\n\nSha-dry-proposed: 3333333333333333333333333333333333333333\nPull-request-id: 7",
            "apps",
        )
        .await
        .unwrap();
    assert!(res.written);
    assert_eq!(res.snapshot_mismatch, Some(("3333333333333333333333333333333333333333".to_string(), dry2.to_string())));
    let n = r.history_note(&c2).await.unwrap().unwrap();
    assert_eq!(n["Sha-dry-proposed"], vec![dry2.to_string()]);
    assert_eq!(n["Promoter-merge-commit-snapshot-mismatch"], vec!["true".to_string()]);
    assert!(n.contains_key("Pull-request-merge-time"));
    // second time: nothing
    assert!(!r.write_promotion_note(&c2, "x\n\nA: b", "apps").await.unwrap().written);
    assert!(r.history_notes_ref().await.unwrap().is_some());

    // GIT-55/61 with active path
    let p1 = commit(id, "env/prod-next", json!({"apps/x.yaml": "next", "other.txt": "next-other"}), Some(&c1)).await;
    let a_tip = r.branch_tip("env/prod").await.unwrap();
    let p_tip = r.branch_tip("env/prod-next").await.unwrap();
    assert_eq!(p_tip, p1);
    assert!(r.has_conflict("env/prod", &a_tip, "env/prod-next", &p_tip).await.unwrap());
    r.resolve_conflict("env/prod", &a_tip, "env/prod-next", &p_tip, "apps").await.unwrap();
    let np = r.branch_tip("env/prod-next").await.unwrap();
    assert_eq!(r.commit_metadata(&np).await.unwrap().subject, "Resolve conflicts for apps");

    // GIT-70 restore to c1 with active path "apps"
    let res = r.restore("env/prod", "apps", &c1).await.unwrap();
    assert!(!res.unchanged);
    assert_eq!(res.blocked_dry_sha, dry2);
    let s = res.active_sha.clone();
    assert_eq!(branch_sha(id, "env/prod").await, s);
    let st = r.restore_state(&s, "apps").await.unwrap();
    assert!(st.is_restore && !st.unblocked);
    assert_eq!(st.restored_from, c1);
    assert_eq!(st.blocked_dry_sha, dry2);
    assert_eq!(r.dry_metadata(&s, "apps").await.unwrap().sha, dry1);
    let msg = r.commit_metadata(&s).await.unwrap();
    assert_eq!(msg.subject, format!("Restore env/prod to {}", &c1[..7]));
    // repeat: same result, nothing written
    let again = r.restore("env/prod", "apps", &c1).await.unwrap();
    assert_eq!(again.active_sha, s);
    assert_eq!(again.blocked_dry_sha, dry2);
    // unblock (GIT-75)
    assert!(r.unblock(&s, chrono::Utc::now()).await.unwrap());
    assert!(r.restore_state(&s, "apps").await.unwrap().unblocked);
    assert!(!r.unblock(&c1, chrono::Utc::now()).await.unwrap());
    match r.restore("env/prod", "apps", &c1).await {
        Err(RestoreError::AlreadyReleased { tip, .. }) => assert_eq!(tip, s),
        other => panic!("{other:?}"),
    }
    // restoring to a restore commit fails; non-ancestor fails
    let err = r.restore("env/prod", "apps", &bad).await.err().unwrap();
    match err {
        RestoreError::Other(e) => assert!(e.message.contains("is not in the history of active branch"), "{e}"),
        _ => panic!(),
    }
    let err = r.restore("env/prod", "apps", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef").await.err().unwrap();
    match err {
        RestoreError::Other(e) => assert!(
            e.message.starts_with("\"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\" is not a commit in the history"),
            "{e}"
        ),
        _ => panic!(),
    }
    // first-parent log and ancestry
    let log = r.first_parent_log(&s, 10).await.unwrap();
    assert_eq!(log[0], s);
    assert!(r.is_ancestor(&c1, &s).await.unwrap());
    assert!(!r.is_ancestor(&s, &c1).await.unwrap());
    let err = r.is_ancestor("abababababababababababababababababababab", &s).await.unwrap_err();
    eprintln!("is_ancestor unknown: {err}");
}

#[tokio::test]
async fn git_branch_tips() {
    let Some(e) = env().await else { return };
    let (scm, id) = setup(&e, "gitlab", token_secret()).await;
    let main = branch_sha(id, "main").await;
    commit(id, "team/environment/production", json!({"f": "1"}), Some(&main)).await;
    let svc = GitServiceImpl::with_base(std::env::temp_dir().join(format!("m1-git-{}", uniq())));
    let r = svc.open_with(&e.http, &scm).await.map_err(|e| e.to_string()).unwrap();
    let _ = r;
    // Through the inner repo (the service method needs a Context).
    let local = svc.open_with(&e.http, &scm).await.map_err(|e| e.to_string()).unwrap();
    let err = local.branch_tips(&["main".into(), "environment/production".into(), "x".into()]).await.unwrap_err();
    assert_eq!(
        err.message,
        "missing branches: [environment/production, x] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)"
    );
    let ok = local.branch_tips(&["main".into()]).await.unwrap();
    assert_eq!(ok["main"], main);
}
