//! git.md implementation (GitService / GitRepo) on top of the `git` command line tool.
//!
//! Each (repository URL, identity) has one bare local copy under a per-process temporary directory
//! (GIT-10). Every ref update (fetch, push) of a local copy happens under its async mutex; commits are built
//! with plumbing commands (no work tree, no index), so concurrent writers never see each other's unfinished
//! work. Fetched branch tips are kept in private refs.

use crate::gitcmd::{run, GitAuth, GitOut};
use async_trait::async_trait;
use chrono::{DateTime, TimeZone, Utc};
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::*;
use promoter_core::types::{CommitMetadata, ProviderType, RevisionReference, RevisionReferenceCommit};
use promoter_core::{Context, Error};
use serde::Deserialize;
use std::collections::{BTreeMap, HashMap};
use std::path::PathBuf;
use std::sync::{Arc, Mutex};

pub const HYDRATOR_NOTES: &str = "refs/notes/hydrator.metadata";
pub const HISTORY_NOTES: &str = "refs/notes/promoter.history";
const RESTORED_FROM: &str = "Promoter-restored-from";
const UNBLOCKED_AT: &str = "Promoter-restore-unblocked-at";

// ============================================================================ service

pub struct GitServiceImpl {
    base: PathBuf,
    repos: Mutex<HashMap<String, Arc<LocalRepo>>>,
}

impl GitServiceImpl {
    pub fn new() -> Self {
        let base =
            std::env::temp_dir().join(format!("promoter-git-{}-{:08x}", std::process::id(), rand::random::<u32>()));
        GitServiceImpl { base, repos: Mutex::new(HashMap::new()) }
    }
    pub fn with_base(base: PathBuf) -> Self {
        GitServiceImpl { base, repos: Mutex::new(HashMap::new()) }
    }

    /// `open` with an explicit HTTPS client (used for GitHub installation tokens).
    pub async fn open_with(&self, http: &reqwest::Client, scm: &ScmContext) -> Result<Arc<Repo>, GitOpenError> {
        let (url, auth, identity) = repo_access(http, scm).await.map_err(GitOpenError::Auth)?;
        let key = hex(&sha256(format!("{url}\0{identity}").as_bytes()))[..24].to_string();
        let repo = {
            let mut m = self.repos.lock().unwrap();
            m.entry(key.clone())
                .or_insert_with(|| {
                    Arc::new(LocalRepo {
                        dir: self.base.join(&key),
                        web_url: url.strip_suffix(".git").unwrap_or(&url).to_string(),
                        url: url.clone(),
                        auth: Mutex::new(auth.clone()),
                        lock: tokio::sync::Mutex::new(()),
                        ready: tokio::sync::OnceCell::new(),
                        conflicts: Mutex::new(HashMap::new()),
                    })
                })
                .clone()
        };
        *repo.auth.lock().unwrap() = auth;
        repo.ready.get_or_try_init(|| repo.init()).await.map_err(GitOpenError::Clone)?;
        Ok(Arc::new(Repo(repo)))
    }
}

impl Default for GitServiceImpl {
    fn default() -> Self {
        Self::new()
    }
}

#[async_trait]
impl GitService for GitServiceImpl {
    async fn open(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<Arc<dyn GitRepo>, GitOpenError> {
        let r = self.open_with(&crate::http::shared_client(ctx), scm).await?;
        Ok(r)
    }

    async fn branch_tips(
        &self,
        ctx: &Arc<Context>,
        scm: &ScmContext,
        branches: &[String],
    ) -> Result<BTreeMap<String, String>, Error> {
        let r = self.open_with(&crate::http::shared_client(ctx), scm).await.map_err(|e| Error::new(e.to_string()))?;
        r.0.branch_tips(branches).await
    }
}

fn sha256(b: &[u8]) -> Vec<u8> {
    use sha2::Digest;
    sha2::Sha256::digest(b).to_vec()
}

fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

/// GIT-1 URL, GIT-5/GIT-6 credentials and an identity string for the local-copy key.
pub async fn repo_access(http: &reqwest::Client, scm: &ScmContext) -> Result<(String, GitAuth, String), Error> {
    let spec = &scm.git_repository.spec;
    let domain = scm.domain();
    let dom = |default: &str| if domain.is_empty() { default.to_string() } else { domain.clone() };
    let token = scm.secret_value("token").unwrap_or("").to_string();
    let basic = |user: &str, pw: &str| GitAuth { user: Some(user.to_string()), password: pw.to_string(), header: None };
    let wrong = || Error::new("wrong ScmProvider configured for Repository");
    let (url, auth, ident) = match scm.provider_type {
        ProviderType::GitHub => {
            let r = spec.github.clone().ok_or_else(wrong)?;
            let app = crate::scm::github::AppAuth::from_scm(scm);
            let tok = crate::scm::github::installation_token(http, &app, &r.owner).await?;
            let ident = format!("github-app:{}:{}:{}", app.app_id, app.installation_id, r.owner.to_lowercase());
            (format!("https://{}/{}/{}.git", dom("github.com"), r.owner, r.name), basic("git", &tok), ident)
        }
        ProviderType::GitLab => {
            let r = spec.gitlab.clone().ok_or_else(wrong)?;
            (
                format!("https://{}/{}/{}.git", dom("gitlab.com"), r.namespace, r.name),
                basic("oauth2", &token),
                String::new(),
            )
        }
        ProviderType::AzureDevOps => {
            let r = spec.azure_dev_ops.clone().ok_or_else(wrong)?;
            let p = scm.provider.azure_dev_ops.clone().unwrap_or_default();
            let host = dom("dev.azure.com");
            let url = format!("https://{host}/{}/{}/_git/{}", p.organization, r.project, r.name);
            if let Some(wi) = p.workload_identity.as_ref() {
                let tok = crate::scm::azuredevops::entra_token(http, &wi.client_id, &wi.tenant_id).await?;
                let auth = GitAuth {
                    user: Some("git".into()),
                    password: String::new(),
                    header: Some((format!("https://{host}/"), format!("Authorization: Bearer {tok}"))),
                };
                (url, auth, format!("azure-wi:{}:{}", wi.client_id, wi.tenant_id))
            } else {
                (url, basic("git", &token), String::new())
            }
        }
        ProviderType::BitbucketCloud => {
            let r = spec.bitbucket_cloud.clone().ok_or_else(wrong)?;
            (
                format!("https://{}/{}/{}.git", dom("bitbucket.org"), r.owner, r.name),
                basic("x-token-auth", &token),
                String::new(),
            )
        }
        ProviderType::Gitea | ProviderType::Forgejo => {
            let r = if scm.provider_type == ProviderType::Gitea { spec.gitea.clone() } else { spec.forgejo.clone() }
                .ok_or_else(wrong)?;
            // GIT-90: user oauth2 with the token (empty when the Secret has only username/password).
            (format!("https://{domain}/{}/{}.git", r.owner, r.name), basic("oauth2", &token), String::new())
        }
        ProviderType::BitbucketDataCenter => {
            let r = spec.bitbucket_data_center.clone().ok_or_else(wrong)?;
            let url = format!("https://{domain}/scm/{}/{}.git", r.project, r.name);
            if !token.is_empty() {
                let auth = GitAuth {
                    user: Some("x-token-auth".into()),
                    password: token.clone(),
                    header: Some((format!("https://{domain}/"), format!("Authorization: Bearer {token}"))),
                };
                (url, auth, String::new())
            } else {
                match (scm.secret_value("username"), scm.secret_value("password")) {
                    (Some(u), Some(p)) => (url, basic(u, p), String::new()),
                    // GIT-7
                    _ => {
                        return Err(Error::new(format!(
                            "secret \"{}\" must contain either 'token' or both 'username' and 'password'",
                            scm.secret_name
                        )))
                    }
                }
            }
        }
        ProviderType::Fake => {
            let r = spec.fake.clone().ok_or_else(wrong)?;
            (format!("https://{domain}/{}/{}.git", r.owner, r.name), GitAuth::default(), String::new())
        }
    };
    // Identity: who we are towards the server. For tokens that rotate (GitHub) the App identity is used.
    let identity = if ident.is_empty() {
        format!(
            "{}:{}:{}",
            auth.user.clone().unwrap_or_default(),
            hex(&sha256(auth.password.as_bytes())),
            auth.header.is_some()
        )
    } else {
        ident
    };
    Ok((url, auth, identity))
}

// ============================================================================ local copy

pub struct LocalRepo {
    dir: PathBuf,
    url: String,
    web_url: String,
    auth: Mutex<GitAuth>,
    /// Serialises ref updates (fetch, push, local note refs) of this local copy.
    lock: tokio::sync::Mutex<()>,
    ready: tokio::sync::OnceCell<()>,
    /// GIT-56 cache: (A tip, P tip) -> conflicts.
    conflicts: Mutex<HashMap<(String, String), bool>>,
}

/// The `GitRepo` handle given to controllers.
pub struct Repo(pub Arc<LocalRepo>);

impl Repo {
    /// GIT-13 on this repository.
    pub async fn branch_tips(&self, branches: &[String]) -> Result<BTreeMap<String, String>, Error> {
        self.0.branch_tips(branches).await
    }
}

/// Metadata-file read failures (GIT-23).
enum MetaErr {
    /// The commit cannot be read (unknown, git failure).
    Git(Error),
    /// The file is malformed: `could not unmarshal metadata file ...`.
    Unmarshal(Error),
}

impl MetaErr {
    fn into_error(self) -> Error {
        match self {
            MetaErr::Git(e) | MetaErr::Unmarshal(e) => e,
        }
    }
}

/// Field names of the hydrator metadata file and its references (GIT-21), matched case-insensitively (C-63).
const META_FIELDS: &[&str] = &["drySha", "repoURL", "author", "date", "subject", "body", "references", "commit", "sha"];

#[derive(Deserialize, Default, Debug)]
struct MetaFile {
    #[serde(rename = "drySha", default)]
    dry_sha: Option<String>,
    #[serde(rename = "repoURL", default)]
    #[allow(dead_code)]
    repo_url: Option<String>,
    #[serde(default)]
    author: Option<String>,
    #[serde(default, deserialize_with = "de_time")]
    date: Option<DateTime<Utc>>,
    #[serde(default)]
    subject: Option<String>,
    #[serde(default)]
    body: Option<String>,
    #[serde(default)]
    references: Option<Vec<MetaRef>>,
}

#[derive(Deserialize, Default, Debug)]
struct MetaRef {
    #[serde(default)]
    commit: Option<MetaRefCommit>,
}

#[derive(Deserialize, Default, Debug)]
struct MetaRefCommit {
    #[serde(default)]
    sha: Option<String>,
    #[serde(rename = "repoURL", default)]
    repo_url: Option<String>,
    #[serde(default)]
    author: Option<String>,
    #[serde(default, deserialize_with = "de_time")]
    date: Option<DateTime<Utc>>,
    #[serde(default)]
    subject: Option<String>,
    #[serde(default)]
    body: Option<String>,
}

/// RFC 3339 time like Go's `time.Time` JSON decoding (`null` = zero time).
fn de_time<'de, D: serde::Deserializer<'de>>(d: D) -> Result<Option<DateTime<Utc>>, D::Error> {
    let v: Option<String> = Option::deserialize(d)?;
    match v {
        None => Ok(None),
        Some(s) => match DateTime::parse_from_rfc3339(&s) {
            Ok(t) => Ok(Some(t.with_timezone(&Utc))),
            Err(e) => Err(serde::de::Error::custom(format!(
                "parsing time {:?} as \"2006-01-02T15:04:05Z07:00\": {e}",
                format!("\"{s}\"")
            ))),
        },
    }
}

fn fmt_time(t: DateTime<Utc>) -> String {
    promoter_core::time::format_k8s(t)
}

fn is_hex_sha(s: &str) -> bool {
    (s.len() == 40 || s.len() == 64) && s.bytes().all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn is_http_url(s: &str) -> bool {
    match url::Url::parse(s) {
        Ok(u) => (u.scheme() == "http" || u.scheme() == "https") && u.has_host(),
        Err(_) => false,
    }
}

/// GIT-20 path of the metadata file.
pub fn metadata_path(active_path: &str) -> String {
    if active_path.is_empty() {
        return "hydrator.metadata".to_string();
    }
    let p = promoter_core::names::clean_path(&format!("{active_path}/hydrator.metadata"));
    p.trim_start_matches('/').to_string()
}

/// Cleaned active path as a repository-relative path ("" = repository root).
fn clean_rel(p: &str) -> String {
    let c = promoter_core::names::clean_path(p);
    let c = c.trim_start_matches('/');
    if c == "." {
        String::new()
    } else {
        c.to_string()
    }
}

/// GIT-50 note text: compact JSON, keys sorted, `<>&` escaped as the original does, one newline.
pub fn encode_note(t: &Trailers) -> String {
    let s = serde_json::to_string(t).unwrap_or_else(|_| "{}".into());
    let s = s.replace('<', "\\u003c").replace('>', "\\u003e").replace('&', "\\u0026");
    format!("{s}\n")
}

/// GIT-51 parse: `None` when missing/empty/invalid/empty object.
pub fn parse_history_note(text: &str) -> Option<Trailers> {
    let t = text.trim();
    if t.is_empty() {
        return None;
    }
    // C-63: keys equal ignoring case collapse to the last one in the note.
    let v = promoter_core::jsonci::parse(t).ok()?;
    let m: BTreeMap<String, Vec<String>> = serde_json::from_value(v).ok()?;
    if m.is_empty() {
        None
    } else {
        Some(m)
    }
}

fn first<'a>(t: &'a Trailers, k: &str) -> Option<&'a str> {
    promoter_core::trailers::get_ci(t, k).and_then(|v| v.first()).map(|s| s.as_str())
}

fn retryable_push(stderr: &str) -> bool {
    [
        "non-fast-forward",
        "fetch first",
        "cannot lock ref",
        "[rejected]",
        "remote rejected",
        "failed to update ref",
        "stale info",
    ]
    .iter()
    .any(|s| stderr.contains(s))
}

fn branch_ref(branch: &str) -> String {
    format!("refs/promoter/tips/{}", hex(branch.as_bytes()))
}

impl LocalRepo {
    fn auth(&self) -> GitAuth {
        self.auth.lock().unwrap().clone()
    }

    async fn out(&self, args: &[&str], stdin: Option<&[u8]>) -> Result<GitOut, Error> {
        run(Some(&self.dir), &self.auth(), args, stdin).await
    }

    /// Runs git, failing with git's message.
    async fn git(&self, args: &[&str]) -> Result<String, Error> {
        self.git_in(args, None).await
    }

    async fn git_in(&self, args: &[&str], stdin: Option<&[u8]>) -> Result<String, Error> {
        let o = self.out(args, stdin).await?;
        if o.code != 0 {
            return Err(Error::new(o.err_text()));
        }
        Ok(o.stdout_str())
    }

    async fn init(&self) -> Result<(), Error> {
        let _ = std::fs::remove_dir_all(&self.dir);
        std::fs::create_dir_all(&self.dir)
            .map_err(|e| Error::new(format!("failed to create {}: {e}", self.dir.display())))?;
        let res = async {
            let o =
                run(None, &GitAuth::default(), &["init", "--bare", "-q", &self.dir.to_string_lossy()], None).await?;
            if o.code != 0 {
                return Err(Error::new(o.err_text()));
            }
            self.git(&["config", "remote.origin.url", &self.url]).await?;
            // Reach the server once with the credentials, like a clone would.
            self.git(&["ls-remote", "origin", "HEAD"]).await?;
            Ok(())
        }
        .await;
        if res.is_err() {
            let _ = std::fs::remove_dir_all(&self.dir);
        }
        res
    }

    async fn rev_parse(&self, rev: &str) -> Result<Option<String>, Error> {
        let o = self.out(&["rev-parse", "-q", "--verify", "--end-of-options", rev], None).await?;
        if o.code != 0 {
            return Ok(None);
        }
        Ok(Some(o.stdout_str().trim().to_string()))
    }

    async fn has_commit(&self, sha: &str) -> bool {
        matches!(self.out(&["cat-file", "-e", &format!("{sha}^{{commit}}")], None).await, Ok(o) if o.code == 0)
    }

    /// Makes `sha` available locally (fetching it, or all branches, when missing).
    async fn ensure_commit(&self, sha: &str) -> Result<(), Error> {
        if self.has_commit(sha).await {
            return Ok(());
        }
        let _g = self.lock.lock().await;
        if self.has_commit(sha).await {
            return Ok(());
        }
        if is_hex_sha(sha) {
            let _ = self.out(&["fetch", "--no-tags", "--no-write-fetch-head", "-q", "origin", sha], None).await;
            if self.has_commit(sha).await {
                return Ok(());
            }
        }
        let o = self
            .out(
                &[
                    "fetch",
                    "--no-tags",
                    "--no-write-fetch-head",
                    "--prune",
                    "-q",
                    "origin",
                    "+refs/heads/*:refs/promoter/all/*",
                ],
                None,
            )
            .await?;
        if o.code != 0 {
            return Err(Error::new(o.err_text()));
        }
        if self.has_commit(sha).await {
            return Ok(());
        }
        // Report git's own message for the unknown object.
        let o = self.out(&["rev-parse", "--verify", "--end-of-options", &format!("{sha}^{{commit}}")], None).await?;
        Err(Error::new(if o.code != 0 { o.err_text() } else { format!("commit {sha} not found") }))
    }

    /// GIT-12 / GIT-14.
    async fn fetch_branch(&self, branch: &str) -> Result<String, Error> {
        let _g = self.lock.lock().await;
        let local = branch_ref(branch);
        let refspec = format!("+refs/heads/{branch}:{local}");
        let o = self.out(&["fetch", "--no-tags", "--no-write-fetch-head", "-q", "origin", &refspec], None).await?;
        if o.code != 0 {
            return Err(Error::new(o.err_text()));
        }
        self.rev_parse(&local).await?.ok_or_else(|| Error::new(format!("couldn't find remote ref refs/heads/{branch}")))
    }

    /// ls-remote of exact refs: ref -> sha.
    async fn ls_remote(&self, refs: &[String]) -> Result<HashMap<String, String>, Error> {
        let mut args: Vec<&str> = vec!["ls-remote", "origin"];
        args.extend(refs.iter().map(|s| s.as_str()));
        let out = self.git(&args).await?;
        let mut m = HashMap::new();
        for line in out.lines() {
            if let Some((sha, r)) = line.split_once('\t') {
                if refs.iter().any(|x| x == r) {
                    m.insert(r.to_string(), sha.trim().to_string());
                }
            }
        }
        Ok(m)
    }

    /// GIT-13.
    async fn branch_tips(&self, branches: &[String]) -> Result<BTreeMap<String, String>, Error> {
        let refs: Vec<String> = branches.iter().map(|b| format!("refs/heads/{b}")).collect();
        let found = self.ls_remote(&refs).await?;
        let mut out = BTreeMap::new();
        let mut missing = Vec::new();
        for b in branches {
            match found.get(&format!("refs/heads/{b}")) {
                Some(s) => {
                    out.insert(b.clone(), s.clone());
                }
                None => missing.push(b.clone()),
            }
        }
        if !missing.is_empty() {
            return Err(Error::new(format!(
                "missing branches: [{}] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)",
                missing.join(", ")
            )));
        }
        Ok(out)
    }

    /// Fetches the given notes refs (GIT-41, GIT-43). Caller holds the lock.
    async fn fetch_notes_locked(&self, refs: &[&str]) -> Result<(), Error> {
        let wanted: Vec<String> = refs.iter().map(|s| s.to_string()).collect();
        let found = self.ls_remote(&wanted).await?;
        let mut specs = Vec::new();
        for r in refs {
            if found.contains_key(*r) {
                specs.push(format!("+{r}:{r}"));
            } else if self.rev_parse(r).await?.is_some() {
                // A missing ref on the server: forget what we saw earlier.
                self.git(&["update-ref", "-d", r]).await?;
            }
        }
        if specs.is_empty() {
            return Ok(());
        }
        let mut args = vec!["fetch", "--no-tags", "--no-write-fetch-head", "-q", "origin"];
        args.extend(specs.iter().map(|s| s.as_str()));
        self.git(&args).await?;
        Ok(())
    }

    /// The note text of `sha` under `notes_ref` (local copy).
    async fn note_text(&self, notes_ref: &str, sha: &str) -> Result<Option<String>, Error> {
        if self.rev_parse(notes_ref).await?.is_none() {
            return Ok(None);
        }
        let o = self.out(&["notes", &format!("--ref={notes_ref}"), "list", sha], None).await?;
        if o.code != 0 {
            if o.stderr.contains("no note found") {
                return Ok(None);
            }
            return Err(Error::new(o.err_text()));
        }
        let blob = o.stdout_str().trim().to_string();
        let text = self.git(&["cat-file", "blob", &blob]).await?;
        Ok(Some(text))
    }

    /// GIT-51.
    async fn history_note(&self, sha: &str) -> Result<Option<Trailers>, Error> {
        Ok(self.note_text(HISTORY_NOTES, sha).await?.and_then(|t| parse_history_note(&t)))
    }

    async fn raw_message(&self, sha: &str) -> Result<String, Error> {
        let c = self.git(&["cat-file", "commit", sha]).await?;
        Ok(match c.find("\n\n") {
            Some(i) => c[i + 2..].to_string(),
            None => String::new(),
        })
    }

    async fn trailers(&self, sha: &str) -> Result<Trailers, Error> {
        promoter_core::trailers::parse_trailers(&self.raw_message(sha).await?).await
    }

    /// History of a commit (note, falling back to trailers) and whether it came from the note.
    async fn history_or_trailers(&self, sha: &str) -> Result<(Trailers, bool), Error> {
        match self.history_note(sha).await? {
            Some(t) => Ok((t, true)),
            None => Ok((self.trailers(sha).await?, false)),
        }
    }

    /// GIT-20..GIT-23: the metadata file of `sha`, `None` when absent.
    async fn read_metadata(&self, sha: &str, active_path: &str) -> Result<Option<MetaFile>, MetaErr> {
        self.ensure_commit(sha).await.map_err(MetaErr::Git)?;
        let path = metadata_path(active_path);
        let o = self.out(&["ls-tree", "-z", sha, "--", &path], None).await.map_err(MetaErr::Git)?;
        if o.code != 0 {
            return Err(MetaErr::Git(Error::new(o.err_text())));
        }
        let listing = o.stdout_str();
        let Some(entry) = listing.split('\0').find(|e| !e.is_empty()) else { return Ok(None) };
        let Some((meta, _name)) = entry.split_once('\t') else { return Ok(None) };
        let parts: Vec<&str> = meta.split_whitespace().collect();
        if parts.len() < 3 || parts[1] != "blob" {
            return Ok(None);
        }
        let o = self.out(&["cat-file", "blob", parts[2]], None).await.map_err(MetaErr::Git)?;
        if o.code != 0 {
            return Err(MetaErr::Git(Error::new(o.err_text())));
        }
        let content = String::from_utf8_lossy(&o.stdout).into_owned();
        promoter_core::jsonci::from_str::<MetaFile>(&content, META_FIELDS).map(Some).map_err(|e| {
            MetaErr::Unmarshal(Error::new(format!(
                "could not unmarshal metadata file \"{path}\" at revision \"{sha}\": {e}"
            )))
        })
    }

    async fn dry_sha_of(&self, sha: &str, active_path: &str) -> Result<String, MetaErr> {
        Ok(self.read_metadata(sha, active_path).await?.and_then(|m| m.dry_sha).unwrap_or_default())
    }

    async fn first_parent(&self, sha: &str) -> Result<Option<String>, Error> {
        self.rev_parse(&format!("{sha}^1")).await
    }

    async fn parents(&self, sha: &str) -> Result<Vec<String>, Error> {
        let out = self.git(&["rev-list", "--parents", "-n", "1", sha]).await?;
        Ok(out.split_whitespace().skip(1).map(|s| s.to_string()).collect())
    }

    /// The tree entry at `path` of `commit`: (mode, type, sha).
    async fn entry_at(&self, commit: &str, path: &str) -> Result<Option<(String, String, String)>, Error> {
        let out = self.git(&["ls-tree", "-z", commit, "--", path]).await?;
        for e in out.split('\0').filter(|e| !e.is_empty()) {
            if let Some((meta, name)) = e.split_once('\t') {
                if name == path {
                    let p: Vec<&str> = meta.split_whitespace().collect();
                    if p.len() >= 3 {
                        return Ok(Some((p[0].to_string(), p[1].to_string(), p[2].to_string())));
                    }
                }
            }
        }
        Ok(None)
    }

    /// Replaces (or removes) the entry at `comps` below `tree`; returns the new tree (None = empty).
    fn replace_path<'a>(
        &'a self,
        tree: Option<String>,
        comps: &'a [String],
        new: Option<(String, String, String)>,
    ) -> futures::future::BoxFuture<'a, Result<Option<String>, Error>> {
        Box::pin(async move {
            let mut entries: Vec<(String, String, String, String)> = Vec::new();
            if let Some(t) = &tree {
                let out = self.git(&["ls-tree", "-z", t]).await?;
                for e in out.split('\0').filter(|e| !e.is_empty()) {
                    if let Some((meta, name)) = e.split_once('\t') {
                        let p: Vec<&str> = meta.split_whitespace().collect();
                        if p.len() >= 3 {
                            entries.push((p[0].into(), p[1].into(), p[2].into(), name.into()));
                        }
                    }
                }
            }
            let name = &comps[0];
            let old = entries.iter().position(|e| &e.3 == name).map(|i| entries.remove(i));
            if comps.len() == 1 {
                if let Some((m, t, s)) = new {
                    entries.push((m, t, s, name.clone()));
                }
            } else {
                let child = old.filter(|o| o.1 == "tree").map(|o| o.2);
                if let Some(sub) = self.replace_path(child, &comps[1..], new).await? {
                    entries.push(("040000".into(), "tree".into(), sub, name.clone()));
                }
            }
            if entries.is_empty() {
                return Ok(None);
            }
            let mut input = String::new();
            for (m, t, s, n) in &entries {
                input.push_str(&format!("{m} {t} {s}\t{n}\0"));
            }
            let sha = self.git_in(&["mktree", "-z"], Some(input.as_bytes())).await?;
            Ok(Some(sha.trim().to_string()))
        })
    }

    /// The tree of `base` with the subtree at `path` replaced by `src`'s subtree at `path` (GIT-61, GIT-70).
    async fn overlay_tree(&self, base: &str, src: &str, path: &str) -> Result<String, Error> {
        let rel = clean_rel(path);
        if rel.is_empty() {
            return Ok(self.git(&["rev-parse", &format!("{src}^{{tree}}")]).await?.trim().to_string());
        }
        let comps: Vec<String> = rel.split('/').map(|s| s.to_string()).collect();
        let new = self.entry_at(src, &rel).await?;
        let base_tree = self.git(&["rev-parse", &format!("{base}^{{tree}}")]).await?.trim().to_string();
        match self.replace_path(Some(base_tree), &comps, new).await? {
            Some(t) => Ok(t),
            None => Ok(self.git_in(&["mktree", "-z"], Some(b"")).await?.trim().to_string()),
        }
    }

    async fn commit_tree(&self, tree: &str, parents: &[&str], message: &str) -> Result<String, Error> {
        let mut args = vec!["commit-tree", tree];
        for p in parents {
            args.push("-p");
            args.push(p);
        }
        args.push("-F");
        args.push("-");
        Ok(self.git_in(&args, Some(message.as_bytes())).await?.trim().to_string())
    }

    /// GIT-53: writes note `text` on `sha` and pushes `refs/notes/promoter.history` (fast-forward only,
    /// up to 3 attempts).
    async fn write_note(&self, sha: &str, text: &str) -> Result<(), Error> {
        self.ensure_commit(sha).await?;
        let _g = self.lock.lock().await;
        let blob = self.git_in(&["hash-object", "-w", "--stdin"], Some(text.as_bytes())).await?.trim().to_string();
        let mut last = String::new();
        for attempt in 1..=3 {
            self.fetch_notes_locked(&[HISTORY_NOTES]).await?;
            let tmp = format!("refs/notes/promoter-tmp-{:016x}", rand::random::<u64>());
            if let Some(base) = self.rev_parse(HISTORY_NOTES).await? {
                self.git(&["update-ref", &tmp, &base]).await?;
            }
            let res = async {
                self.git(&["notes", &format!("--ref={tmp}"), "add", "-f", "-C", &blob, sha]).await?;
                let new = self.rev_parse(&tmp).await?.ok_or_else(|| Error::new("failed to create note"))?;
                let o = self.out(&["push", "-q", "origin", &format!("{new}:{HISTORY_NOTES}")], None).await?;
                Ok::<_, Error>((new, o))
            }
            .await;
            let _ = self.out(&["update-ref", "-d", &tmp], None).await;
            let (new, o) = res?;
            if o.code == 0 {
                self.git(&["update-ref", HISTORY_NOTES, &new]).await?;
                return Ok(());
            }
            last = o.err_text();
            if !retryable_push(&o.stderr) || attempt == 3 {
                break;
            }
            let ms = 50 + rand::random::<u64>() % 250;
            tokio::time::sleep(std::time::Duration::from_millis(ms)).await;
        }
        Err(Error::new(format!("failed to push notes ref {HISTORY_NOTES}: {last}")))
    }

    async fn hydrator_note_dry(&self, sha: &str) -> Result<Option<String>, Error> {
        let Some(text) = self.note_text(HYDRATOR_NOTES, sha).await? else { return Ok(None) };
        let v: serde_json::Value = match promoter_core::jsonci::parse(text.trim()) {
            Ok(v) => v,
            Err(_) => return Ok(None),
        };
        if !v.is_object() {
            return Ok(None);
        }
        Ok(Some(promoter_core::jsonci::CiGet::ci(&v, "drySha").and_then(|s| s.as_str()).unwrap_or("").to_string()))
    }
}

fn restore_err(e: Error) -> RestoreError {
    RestoreError::Other(e)
}

#[async_trait]
impl GitRepo for Repo {
    fn url(&self) -> String {
        self.0.url.clone()
    }

    fn web_url(&self) -> String {
        self.0.web_url.clone()
    }

    async fn branch_tip(&self, branch: &str) -> Result<String, Error> {
        self.0.fetch_branch(branch).await
    }

    async fn fetch_notes(&self) -> Result<(), Error> {
        let _g = self.0.lock.lock().await;
        self.0.fetch_notes_locked(&[HYDRATOR_NOTES, HISTORY_NOTES]).await
    }

    async fn history_notes_ref(&self) -> Result<Option<String>, Error> {
        self.0.rev_parse(HISTORY_NOTES).await
    }

    async fn dry_metadata(&self, sha: &str, active_path: &str) -> Result<CommitMetadata, Error> {
        let Some(m) = self.0.read_metadata(sha, active_path).await.map_err(MetaErr::into_error)? else {
            return Ok(CommitMetadata::default());
        };
        // GIT-22
        let references = m
            .references
            .unwrap_or_default()
            .into_iter()
            .map(|r| RevisionReference {
                commit: r.commit.map(|c| {
                    let sha = c.sha.unwrap_or_default();
                    let repo_url = c.repo_url.unwrap_or_default();
                    RevisionReferenceCommit {
                        author: c.author.unwrap_or_default(),
                        body: c.body.unwrap_or_default(),
                        date: c.date.map(fmt_time),
                        repo_url: if repo_url.is_empty() || is_http_url(&repo_url) { repo_url } else { String::new() },
                        sha: if is_hex_sha(&sha) { sha } else { String::new() },
                        subject: c.subject.unwrap_or_default(),
                    }
                }),
            })
            .collect();
        Ok(CommitMetadata {
            author: m.author.unwrap_or_default(),
            body: m.body.unwrap_or_default(),
            commit_time: m.date.map(fmt_time),
            references,
            repo_url: self.0.web_url.clone(),
            sha: m.dry_sha.unwrap_or_default(),
            subject: m.subject.unwrap_or_default(),
        })
    }

    async fn commit_metadata(&self, sha: &str) -> Result<CommitMetadata, Error> {
        // GIT-30
        self.0.ensure_commit(sha).await?;
        let out = self
            .0
            .git(&["log", "-1", "--no-show-signature", "--format=%H%x00%ct%x00%an%x00%s%x00%b", sha, "--"])
            .await?;
        let parts: Vec<&str> = out.splitn(5, '\0').collect();
        if parts.len() < 5 {
            return Err(Error::new(format!("unexpected git log output for {sha}")));
        }
        let ct: i64 = parts[1].trim().parse().unwrap_or(0);
        Ok(CommitMetadata {
            sha: parts[0].trim().to_string(),
            commit_time: Utc.timestamp_opt(ct, 0).single().map(fmt_time),
            author: parts[2].to_string(),
            subject: parts[3].to_string(),
            body: parts[4].trim().to_string(),
            ..Default::default()
        })
    }

    async fn hydrator_note_dry_sha(&self, tip: &str, expected_dry_sha: &str) -> Result<Option<String>, Error> {
        // GIT-42
        if let Some(d) = self.0.hydrator_note_dry(tip).await? {
            return Ok(Some(d));
        }
        if expected_dry_sha.is_empty() {
            return Ok(None);
        }
        let log = self.first_parent_log(tip, 32).await?;
        for c in log.iter().skip(1) {
            if let Some(d) = self.0.hydrator_note_dry(c).await? {
                if d == expected_dry_sha {
                    return Ok(Some(d));
                }
            }
        }
        Ok(None)
    }

    async fn history_note(&self, sha: &str) -> Result<Option<Trailers>, Error> {
        self.0.history_note(sha).await
    }

    async fn commit_trailers(&self, sha: &str) -> Result<Trailers, Error> {
        self.0.ensure_commit(sha).await?;
        self.0.trailers(sha).await
    }

    async fn first_parent_log(&self, tip: &str, max: usize) -> Result<Vec<String>, Error> {
        if max == 0 {
            return Ok(vec![]);
        }
        let out = self.0.git(&["rev-list", "--first-parent", &format!("--max-count={max}"), tip, "--"]).await?;
        Ok(out.lines().map(|l| l.trim().to_string()).filter(|l| !l.is_empty()).collect())
    }

    async fn is_ancestor(&self, ancestor: &str, descendant: &str) -> Result<bool, Error> {
        let o = self.0.out(&["merge-base", "--is-ancestor", ancestor, descendant], None).await?;
        match o.code {
            0 => Ok(true),
            1 => Ok(false),
            _ => Err(Error::new(o.err_text())),
        }
    }

    async fn has_conflict(
        &self,
        active_branch: &str,
        active_tip: &str,
        proposed_branch: &str,
        proposed_tip: &str,
    ) -> Result<bool, Error> {
        // GIT-55, GIT-56
        let key = (active_tip.to_string(), proposed_tip.to_string());
        if let Some(v) = self.0.conflicts.lock().unwrap().get(&key) {
            return Ok(*v);
        }
        for t in [active_tip, proposed_tip] {
            self.0.ensure_commit(t).await.map_err(|e| {
                Error::new(format!(
                    "failed to run merge-tree for branches \"{active_branch}\" and \"{proposed_branch}\": {e}"
                ))
            })?;
        }
        let o = self
            .0
            .out(&["merge-tree", "--write-tree", "--name-only", "--no-messages", active_tip, proposed_tip], None)
            .await?;
        let conflict = match o.code {
            0 => false,
            1 => true,
            _ if o.stderr.contains("unrelated histories") => true,
            _ => {
                return Err(Error::new(format!(
                    "failed to run merge-tree for branches \"{active_branch}\" and \"{proposed_branch}\": {}",
                    o.err_text()
                )))
            }
        };
        self.0.conflicts.lock().unwrap().insert(key, conflict);
        Ok(conflict)
    }

    async fn resolve_conflict(
        &self,
        active_branch: &str,
        active_tip: &str,
        proposed_branch: &str,
        proposed_tip: &str,
        active_path: &str,
    ) -> Result<(), Error> {
        // GIT-60 / GIT-61
        self.0.ensure_commit(active_tip).await?;
        self.0.ensure_commit(proposed_tip).await?;
        let (tree, message) = if active_path.is_empty() {
            let t = self.0.git(&["rev-parse", &format!("{proposed_tip}^{{tree}}")]).await?.trim().to_string();
            (t, format!("Merge {active_branch} into {proposed_branch} (ours)\n"))
        } else {
            (
                self.0.overlay_tree(active_tip, proposed_tip, active_path).await?,
                format!("Resolve conflicts for {active_path}\n"),
            )
        };
        let sha = self.0.commit_tree(&tree, &[proposed_tip, active_tip], &message).await?;
        let _g = self.0.lock.lock().await;
        let o = self.0.out(&["push", "-q", "origin", &format!("{sha}:refs/heads/{proposed_branch}")], None).await?;
        if o.code != 0 {
            // GIT-62
            return Err(Error::new(format!("failed to push merged branch \"{proposed_branch}\": {}", o.err_text())));
        }
        let _ = self.0.out(&["update-ref", &branch_ref(proposed_branch), &sha], None).await;
        Ok(())
    }

    async fn write_promotion_note(
        &self,
        merge_sha: &str,
        requested_message: &str,
        active_path: &str,
    ) -> Result<PromotionNoteResult, Error> {
        // GIT-52
        let r = &self.0;
        r.ensure_commit(merge_sha).await?;
        {
            let _g = r.lock.lock().await;
            r.fetch_notes_locked(&[HISTORY_NOTES]).await?;
        }
        if r.history_note(merge_sha).await?.is_some() {
            return Ok(PromotionNoteResult::default());
        }
        let mut t = promoter_core::trailers::parse_trailers(requested_message).await?;
        if t.is_empty() {
            return Ok(PromotionNoteResult::default());
        }
        if !promoter_core::trailers::has_ci(&t, "Pull-request-merge-time") {
            let ci = r.git(&["log", "-1", "--format=%cI", merge_sha, "--"]).await?.trim().to_string();
            t.insert("Pull-request-merge-time".into(), vec![ci]);
        }
        let d = match r.dry_sha_of(merge_sha, active_path).await {
            Ok(d) => d,
            Err(MetaErr::Unmarshal(_)) => String::new(),
            Err(MetaErr::Git(e)) => return Err(e),
        };
        let mut mismatch = None;
        let old = first(&t, "Sha-dry-proposed").map(|s| s.to_string());
        if !d.is_empty() && old.as_deref() != Some(d.as_str()) {
            t.insert("Sha-dry-proposed".into(), vec![d.clone()]);
            let parents = r.parents(merge_sha).await?;
            if parents.len() >= 2 {
                t.insert("Sha-hydrated-proposed".into(), vec![parents[1].clone()]);
            }
            t.insert("Promoter-merge-commit-snapshot-mismatch".into(), vec!["true".into()]);
            mismatch = Some((old.unwrap_or_default(), d));
        }
        r.write_note(merge_sha, &encode_note(&t)).await?;
        Ok(PromotionNoteResult { written: true, snapshot_mismatch: mismatch })
    }

    async fn restore(
        &self,
        active_branch: &str,
        active_path: &str,
        target: &str,
    ) -> Result<RestoreResult, RestoreError> {
        // GIT-70
        let r = &self.0;
        let a = active_branch;
        let t0 = r.fetch_branch(a).await.map_err(restore_err)?;
        {
            let _g = r.lock.lock().await;
            r.fetch_notes_locked(&[HYDRATOR_NOTES, HISTORY_NOTES]).await.map_err(restore_err)?;
        }
        // 1.
        let o = r
            .out(&["rev-parse", "--verify", "--end-of-options", &format!("{target}^{{commit}}")], None)
            .await
            .map_err(restore_err)?;
        if o.code != 0 {
            return Err(RestoreError::Other(Error::new(format!(
                "\"{target}\" is not a commit in the history of active branch \"{a}\": {}",
                o.err_text()
            ))));
        }
        let rsha = o.stdout_str().trim().to_string();
        // 2.
        if rsha != t0 && !self.is_ancestor(&rsha, &t0).await.map_err(restore_err)? {
            return Err(RestoreError::Other(Error::new(format!(
                "commit \"{target}\" is not in the history of active branch \"{a}\"; only a version that was on the active branch can be restored"
            ))));
        }
        let meta_err = |sha: &str, e: MetaErr| {
            RestoreError::Other(Error::new(format!(
                "failed to read hydrator metadata for active branch \"{a}\" at \"{sha}\": {}",
                e.into_error()
            )))
        };
        // 3.
        let wanted = if active_path.is_empty() || clean_rel(active_path).is_empty() {
            r.git(&["rev-parse", &format!("{rsha}^{{tree}}")]).await.map_err(restore_err)?.trim().to_string()
        } else {
            r.overlay_tree(&t0, &rsha, active_path).await.map_err(restore_err)?
        };
        let t0_tree = r.git(&["rev-parse", &format!("{t0}^{{tree}}")]).await.map_err(restore_err)?.trim().to_string();
        // 4.
        if t0_tree == wanted {
            let (hist, _) = r.history_or_trailers(&t0).await.map_err(restore_err)?;
            let rf = first(&hist, RESTORED_FROM).unwrap_or("");
            if !rf.is_empty() && (rf == target || rf == rsha) {
                let note = r.history_note(&t0).await.map_err(restore_err)?;
                if note.map(|n| promoter_core::trailers::has_ci(&n, UNBLOCKED_AT)).unwrap_or(false) {
                    let message = format!(
                        "active tip \"{t0}\" already restores \"{target}\" and carries Promoter-restore-unblocked-at; it cannot be restored again until the active branch moves"
                    );
                    return Err(RestoreError::AlreadyReleased { tip: t0, message });
                }
                let blocked = match r.first_parent(&t0).await.map_err(restore_err)? {
                    Some(p) => r.dry_sha_of(&p, active_path).await.map_err(|e| meta_err(&p, e))?,
                    None => String::new(),
                };
                return Ok(RestoreResult { active_sha: t0, blocked_dry_sha: blocked, unchanged: false });
            }
            return Ok(RestoreResult { active_sha: t0, blocked_dry_sha: String::new(), unchanged: true });
        }
        // 5.
        let (rhist, _) = r.history_or_trailers(&rsha).await.map_err(restore_err)?;
        if promoter_core::trailers::has_ci(&rhist, RESTORED_FROM) {
            return Err(RestoreError::Other(Error::new(format!(
                "commit \"{target}\" carries Promoter-restored-from and cannot be restored to"
            ))));
        }
        let blocked = r.dry_sha_of(&t0, active_path).await.map_err(|e| meta_err(&t0, e))?;
        // 6.
        let rtrailers = r.trailers(&rsha).await.map_err(restore_err)?;
        let short: String = target.chars().take(7).collect();
        let mut msg = format!("Restore {a} to {short}\n\n");
        for (k, vals) in &rtrailers {
            if k == RESTORED_FROM {
                continue;
            }
            for v in vals {
                msg.push_str(&format!("{k}: {v}\n"));
            }
        }
        msg.push_str(&format!("{RESTORED_FROM}: {target}\n"));
        let s = r.commit_tree(&wanted, &[&t0], &msg).await.map_err(restore_err)?;
        // 7.
        let mut note = rhist;
        note.insert(RESTORED_FROM.into(), vec![target.to_string()]);
        r.write_note(&s, &encode_note(&note)).await.map_err(restore_err)?;
        // 8.
        {
            let _g = r.lock.lock().await;
            let lease = format!("--force-with-lease=refs/heads/{a}:{t0}");
            let o = r
                .out(&["push", "-q", &lease, "origin", &format!("{s}:refs/heads/{a}")], None)
                .await
                .map_err(restore_err)?;
            if o.code != 0 {
                return Err(RestoreError::Other(Error::new(format!(
                    "failed to push {s} to \"{a}\": {}",
                    o.err_text()
                ))));
            }
            let _ = r.out(&["update-ref", &branch_ref(a), &s], None).await;
        }
        // 9.
        Ok(RestoreResult { active_sha: s, blocked_dry_sha: blocked, unchanged: false })
    }

    async fn restore_state(&self, sha: &str, active_path: &str) -> Result<RestoreState, Error> {
        // GIT-71
        let r = &self.0;
        r.ensure_commit(sha).await?;
        let (hist, _) = r.history_or_trailers(sha).await?;
        let Some(rf) = first(&hist, RESTORED_FROM) else { return Ok(RestoreState::default()) };
        let unblocked =
            r.history_note(sha).await?.map(|n| promoter_core::trailers::has_ci(&n, UNBLOCKED_AT)).unwrap_or(false);
        let blocked = match r.first_parent(sha).await? {
            Some(p) => r.dry_sha_of(&p, active_path).await.map_err(MetaErr::into_error)?,
            None => String::new(),
        };
        Ok(RestoreState { is_restore: true, restored_from: rf.to_string(), unblocked, blocked_dry_sha: blocked })
    }

    async fn unblock(&self, sha: &str, at: DateTime<Utc>) -> Result<bool, Error> {
        // GIT-75
        let r = &self.0;
        r.ensure_commit(sha).await?;
        {
            let _g = r.lock.lock().await;
            r.fetch_notes_locked(&[HISTORY_NOTES]).await?;
        }
        let (mut hist, from_note) = r.history_or_trailers(sha).await?;
        if !promoter_core::trailers::has_ci(&hist, RESTORED_FROM) {
            return Ok(false);
        }
        if from_note && promoter_core::trailers::has_ci(&hist, UNBLOCKED_AT) {
            return Ok(true);
        }
        hist.insert(UNBLOCKED_AT.into(), vec![fmt_time(at)]);
        r.write_note(sha, &encode_note(&hist)).await?;
        Ok(true)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn note_encoding() {
        let mut t = Trailers::new();
        t.insert("b".into(), vec!["<x&y>".into()]);
        t.insert("a".into(), vec!["1".into(), "2".into()]);
        assert_eq!(encode_note(&t), "{\"a\":[\"1\",\"2\"],\"b\":[\"\\u003cx\\u0026y\\u003e\"]}\n");
        assert_eq!(parse_history_note(&encode_note(&t)), Some(t));
        assert_eq!(parse_history_note("{}"), None);
        assert_eq!(parse_history_note("  "), None);
        assert_eq!(parse_history_note("nope"), None);
    }
    #[test]
    fn paths() {
        assert_eq!(metadata_path(""), "hydrator.metadata");
        assert_eq!(metadata_path("apps/x/"), "apps/x/hydrator.metadata");
        assert_eq!(metadata_path("/apps"), "apps/hydrator.metadata");
        assert_eq!(clean_rel("./a//b/"), "a/b");
    }
    #[test]
    fn meta_parse() {
        let pm = |t: &str| promoter_core::jsonci::from_str::<MetaFile>(t, META_FIELDS);
        let m: MetaFile = pm(r#"{"drySha":"abc","date":"2026-01-02T03:04:05+01:00","x":1}"#).unwrap();
        assert_eq!(m.date.map(fmt_time).unwrap(), "2026-01-02T02:04:05Z");
        assert!(pm(r#"{"date":""}"#).is_err());
        assert!(pm(r#"{"date":null}"#).unwrap().date.is_none());
        // C-63
        assert_eq!(pm(r#"{"drySHA":"x"}"#).unwrap().dry_sha.as_deref(), Some("x"));
        assert_eq!(pm(r#"{"drySha":"a","DRYSHA":"b"}"#).unwrap().dry_sha.as_deref(), Some("b"));
        let m =
            pm(r#"{"DrySha":"d","References":[{"Commit":{"SHA":"s","RepoUrl":"u","Date":"2026-01-02T03:04:05Z"}}]}"#)
                .unwrap();
        let c = m.references.unwrap().remove(0).commit.unwrap();
        assert_eq!((m.dry_sha.as_deref(), c.sha.as_deref(), c.repo_url.as_deref()), (Some("d"), Some("s"), Some("u")));
        assert!(c.date.is_some());
    }
    #[test]
    fn history_note_ci() {
        let t = parse_history_note(r#"{"promoter-restored-from":["a"],"PROMOTER-RESTORED-FROM":["b"]}"#).unwrap();
        assert_eq!(t.len(), 1);
        assert_eq!(first(&t, RESTORED_FROM), Some("b"));
    }
}
