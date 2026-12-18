//! Interfaces of the git and SCM integration (implemented by module M1, crate `promoter-gitscm`, and
//! installed into the [`Context`] at start-up). Other modules call them through `ctx.git()` / `ctx.scm()`.
//!
//! All error values are plain descriptions (`Error`); callers add the prefixes their specs require.

use crate::ctx::Context;
use crate::errors::Error;
use crate::scmresolve::ScmContext;
use crate::types::CommitMetadata;
use async_trait::async_trait;
use chrono::{DateTime, Utc};
use std::collections::BTreeMap;
use std::sync::Arc;

/// Trailers / promotion-history notes: key -> values in order (`git.md` GIT-35, GIT-50).
pub type Trailers = BTreeMap<String, Vec<String>>;

// ============================================================================ SCM (scm.md)

/// Result of *find open pull request* (SCM-20..SCM-23).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct FoundPullRequest {
    /// PR ID as a decimal string (SCM-10).
    pub id: String,
    /// Creation time reported by the SCM.
    pub created_at: Option<DateTime<Utc>>,
    /// Label names, for providers that report them (SCM-22); `None` = "labels not reported".
    pub labels: Option<Vec<String>>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PullRequestState {
    Open,
    Closed,
    Merged,
}

/// Result of *get pull request* (SCM-30..SCM-33).
#[derive(Clone, Debug, PartialEq)]
pub struct PullRequestInfo {
    pub state: PullRequestState,
    pub merged_at: Option<DateTime<Utc>>,
    /// The merged target SHA (full), or empty when not reported / not merged.
    pub merged_target_sha: String,
}

/// Input of *set commit status* (SCM-80..SCM-83).
#[derive(Clone, Debug, Default)]
pub struct CommitStatusRequest {
    pub sha: String,
    /// Context name (`spec.name`).
    pub name: String,
    pub description: String,
    /// `pending` | `success` | `failure`.
    pub phase: String,
    /// Target URL (may be empty).
    pub url: String,
    /// The CommitStatus's current `status.id`, `status.sha`, `status.phase`.
    pub current_id: String,
    pub current_sha: String,
    pub current_phase: String,
}

/// Result of *set commit status*: the new `status.id`, `status.sha`, `status.phase` (SCM-82).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct CommitStatusResult {
    /// `None` = leave `status.id` unchanged (providers that assign no id).
    pub id: Option<String>,
    pub sha: String,
    pub phase: String,
}

/// A client for one repository on one SCM, built from a resolved [`ScmContext`].
/// Every method implements the `scm.md` operation of the same name for the provider.
#[async_trait]
pub trait ScmClient: Send + Sync {
    async fn find_open_pull_request(
        &self,
        source_branch: &str,
        target_branch: &str,
    ) -> Result<Option<FoundPullRequest>, Error>;
    /// `Ok(None)` = not found (HTTP 404, SCM-30).
    async fn get_pull_request(&self, id: &str) -> Result<Option<PullRequestInfo>, Error>;
    /// Returns the new PR ID.
    async fn create_pull_request(
        &self,
        title: &str,
        head: &str,
        base: &str,
        description: &str,
    ) -> Result<String, Error>;
    async fn update_pull_request(&self, id: &str, title: &str, description: &str) -> Result<(), Error>;
    /// Returns the merged target SHA if the provider reports it (else empty string).
    async fn merge_pull_request(
        &self,
        id: &str,
        commit_message: &str,
        expected_head_sha: &str,
    ) -> Result<String, Error>;
    async fn close_pull_request(&self, id: &str) -> Result<(), Error>;
    /// `labels` non-empty and sorted.
    async fn add_labels(&self, id: &str, labels: &[String]) -> Result<(), Error>;
    async fn remove_labels(&self, id: &str, labels: &[String]) -> Result<(), Error>;
    /// SCM-70 (no HTTP request).
    fn pull_request_url(&self, id: &str) -> Result<String, Error>;
    async fn set_commit_status(&self, req: &CommitStatusRequest) -> Result<CommitStatusResult, Error>;
}

/// HTTP headers to authenticate as the provider (web-request-commit-status.md WRCS-66).
pub type AuthHeaders = Vec<(String, String)>;

#[async_trait]
pub trait ScmService: Send + Sync {
    /// Builds the SCM client. Errors: `unsupported SCM provider: <name>`, the SCM-6 texts.
    async fn client(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<Arc<dyn ScmClient>, Error>;
    /// The headers that authenticate API calls for this provider (WRCS-66): GitHub installation token,
    /// `Private-Token`, Basic/Bearer, ...; empty for `fake`.
    async fn api_auth_headers(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<AuthHeaders, Error>;
    /// The *allowed host* of WRCS-67 (`domain`, or the per-provider default), possibly with a port.
    fn allowed_api_host(&self, scm: &ScmContext) -> String;
}

// ============================================================================ git (git.md)

/// Errors of [`GitService::open`], mapped by callers to the texts of change-transfer-policy.md CTP-12.
#[derive(Clone, Debug)]
pub enum GitOpenError {
    /// Building credentials failed (`failed to create git auth provider for ScmProvider "<name>": <cause>`),
    /// e.g. GIT-7 or a GitHub installation token failure.
    Auth(Error),
    /// Cloning / initialising the local copy failed (`failed to clone repo "<repo>": <cause>`).
    Clone(Error),
}

impl std::fmt::Display for GitOpenError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            GitOpenError::Auth(e) | GitOpenError::Clone(e) => write!(f, "{e}"),
        }
    }
}

/// Result of writing the promotion-history note of a merge (GIT-52, CTP-31).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct PromotionNoteResult {
    /// A note was written.
    pub written: bool,
    /// Step 4 replaced the proposed SHAs: `(old Sha-dry-proposed, merge commit dry SHA D)`.
    pub snapshot_mismatch: Option<(String, String)>,
}

/// Successful restore (GIT-70).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct RestoreResult {
    pub active_sha: String,
    pub blocked_dry_sha: String,
    /// Step 4 "unchanged" success (nothing written, not a repeat).
    pub unchanged: bool,
}

/// Restore failure (GIT-70, RAC-41).
#[derive(Clone, Debug)]
pub enum RestoreError {
    /// Step 4's "already restores ... carries Promoter-restore-unblocked-at" failure (RAC: *already released*).
    AlreadyReleased { tip: String, message: String },
    /// Any other failure (message is the GIT-70 text or the git error).
    Other(Error),
}

/// Restore block state of a commit (GIT-71, RAC-40).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct RestoreState {
    /// The commit is a restore (history or trailers have `Promoter-restored-from`).
    pub is_restore: bool,
    /// First `Promoter-restored-from` value.
    pub restored_from: String,
    /// Its note has `Promoter-restore-unblocked-at`.
    pub unblocked: bool,
    /// `drySha` of the metadata file (active path) of its first parent; empty if none.
    pub blocked_dry_sha: String,
}

/// A local copy of one repository, reached with one identity (GIT-10). Every read reflects the server
/// state at the time of the call (fetching as needed). Methods are safe to call concurrently.
#[async_trait]
pub trait GitRepo: Send + Sync {
    /// GIT-1 URL.
    fn url(&self) -> String;
    /// GIT-31 web repo URL (GIT-1 without `.git`).
    fn web_url(&self) -> String;
    /// GIT-12 branch tip (fetches the branch). A missing branch fails with a text containing
    /// `couldn't find remote ref refs/heads/<B>` (GIT-14).
    async fn branch_tip(&self, branch: &str) -> Result<String, Error>;
    /// Fetches both notes refs (GIT-41, GIT-43); a missing ref on the server is "no notes".
    async fn fetch_notes(&self) -> Result<(), Error>;
    /// The server's current `refs/notes/promoter.history` SHA as last fetched (None when absent).
    async fn history_notes_ref(&self) -> Result<Option<String>, Error>;
    /// GIT-20..GIT-23 dry metadata of `sha` (the `repoURL` is the web URL); `Ok(default)` when the file is absent.
    async fn dry_metadata(&self, sha: &str, active_path: &str) -> Result<CommitMetadata, Error>;
    /// GIT-30 commit metadata (sha, commitTime, author, subject, body).
    async fn commit_metadata(&self, sha: &str) -> Result<CommitMetadata, Error>;
    /// GIT-42 hydrator note dry SHA for branch tip `tip` with expected dry SHA (None = no result).
    async fn hydrator_note_dry_sha(&self, tip: &str, expected_dry_sha: &str) -> Result<Option<String>, Error>;
    /// GIT-51 promotion-history note of `sha` (`None` = absent).
    async fn history_note(&self, sha: &str) -> Result<Option<Trailers>, Error>;
    /// GIT-36 trailers of the commit's message.
    async fn commit_trailers(&self, sha: &str) -> Result<Trailers, Error>;
    /// First-parent list from `tip`, newest first, at most `max` commits (CTPH-10).
    async fn first_parent_log(&self, tip: &str, max: usize) -> Result<Vec<String>, Error>;
    /// Whether `ancestor` is an ancestor of (or equal to) `descendant`. Errors carry git's message
    /// (e.g. `Not a valid object name`, `Not a valid commit name`, `not our ref`) so CTP-35 can tell them apart.
    async fn is_ancestor(&self, ancestor: &str, descendant: &str) -> Result<bool, Error>;
    /// GIT-55: whether proposed conflicts with active (tips given). Errors use GIT-55's text.
    async fn has_conflict(
        &self,
        active_branch: &str,
        active_tip: &str,
        proposed_branch: &str,
        proposed_tip: &str,
    ) -> Result<bool, Error>;
    /// GIT-60/GIT-61 conflict-resolution merge pushed to the proposed branch. Errors per GIT-62.
    async fn resolve_conflict(
        &self,
        active_branch: &str,
        active_tip: &str,
        proposed_branch: &str,
        proposed_tip: &str,
        active_path: &str,
    ) -> Result<(), Error>;
    /// GIT-52 promotion-history note for merge commit `merge_sha` with requested message.
    async fn write_promotion_note(
        &self,
        merge_sha: &str,
        requested_message: &str,
        active_path: &str,
    ) -> Result<PromotionNoteResult, Error>;
    /// GIT-70 restore of `active_branch` to `target`.
    async fn restore(
        &self,
        active_branch: &str,
        active_path: &str,
        target: &str,
    ) -> Result<RestoreResult, RestoreError>;
    /// GIT-71 restore state of `sha`.
    async fn restore_state(&self, sha: &str, active_path: &str) -> Result<RestoreState, Error>;
    /// GIT-75 unblock: `Ok(false)` = "not a restore" (not done), `Ok(true)` = done (also when already stamped).
    async fn unblock(&self, sha: &str, at: DateTime<Utc>) -> Result<bool, Error>;
}

#[async_trait]
pub trait GitService: Send + Sync {
    /// "Get access to the repository" (CTP-12): credentials (GIT-5..GIT-7) and the local copy.
    async fn open(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<Arc<dyn GitRepo>, GitOpenError>;
    /// GIT-13: tips of several branches at once (ls-remote, exact names). Missing branches fail with GIT-13's text.
    async fn branch_tips(
        &self,
        ctx: &Arc<Context>,
        scm: &ScmContext,
        branches: &[String],
    ) -> Result<BTreeMap<String, String>, Error>;
}
