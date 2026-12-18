//! Helpers shared by the controllers of this crate: repository access (CTP-12), C's PullRequests
//! (change-transfer-policy.md Terms, CTP-29), the PullRequest apply body (CTP-50, CTP-52), trailer helpers.

use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use kube::api::ListParams;
use kube::Api;
use promoter_core::errors::Error;
use promoter_core::k8s::{self, has_finalizer, is_not_found};
use promoter_core::names::*;
use promoter_core::scmresolve::{self, ScmContext};
use promoter_core::services::{GitOpenError, GitRepo};
use promoter_core::types::*;
use promoter_core::Context;
use serde_json::json;
use std::sync::Arc;

pub const CTP_MANAGER: &str = "promoter.argoproj.io/changetransferpolicy-controller";

/// Commit message prefixes removed from `status.active.hydrated.body` (CTP-21, CTPH-14).
const STRIP_PREFIXES: &[&str] = &[
    "Pull-request-id",
    "Pull-request-source-branch",
    "Pull-request-target-branch",
    "Pull-request-creation-time",
    "Pull-request-merge-time",
    "Pull-request-url",
    "Commit-status-active-",
    "Commit-status-proposed-",
    "Sha-hydrated-active",
    "Sha-hydrated-proposed",
    "Sha-dry-active",
    "Sha-dry-proposed",
    "Promoter-merge-commit-snapshot-mismatch",
    "Promoter-restored-from",
    "Promoter-restore-unblocked-at",
];

/// CTP-21: removes the promoter's trailer lines from a commit body, joins the rest with `\n`, trims.
pub fn strip_promoter_trailers(body: &str) -> String {
    let kept: Vec<&str> = body.lines().filter(|l| !STRIP_PREFIXES.iter().any(|p| l.starts_with(p))).collect();
    kept.join("\n").trim().to_string()
}

/// `git.md` GIT-20 metadata path for an active path.
pub fn metadata_path(active_path: &str) -> String {
    if active_path.is_empty() {
        "hydrator.metadata".to_string()
    } else {
        join_path(&[active_path, "hydrator.metadata"])
    }
}

/// Access to a repository (CTP-12): SCM resolution, credentials, local copy.
pub struct RepoAccess {
    pub scm: ScmContext,
    pub repo: Arc<dyn GitRepo>,
}

/// Resolves and opens the repository `repo_name` in `ns`. `clone_suffix` is appended to the
/// `failed to clone repo "<repo>"` prefix (RAC-30 uses ` for unblock`).
pub async fn open_repo(ctx: &Arc<Context>, ns: &str, repo_name: &str, clone_suffix: &str) -> Result<RepoAccess, Error> {
    let scm = scmresolve::resolve(ctx, ns, repo_name).await.map_err(|e| {
        Error::new(format!("failed to get ScmProvider and secret for repo {}: {}", go_quote(repo_name), e.message))
    })?;
    let repo = ctx.git().open(ctx, &scm).await.map_err(|e| match e {
        GitOpenError::Auth(e) => {
            e.prefix(format!("failed to create git auth provider for ScmProvider {}", go_quote(&scm.provider_name)))
        }
        GitOpenError::Clone(e) => e.prefix(format!("failed to clone repo {}{}", go_quote(repo_name), clone_suffix)),
    })?;
    Ok(RepoAccess { scm, repo })
}

/// The owning PromotionStrategy name of an object: the owner reference with `kind: PromotionStrategy` and
/// `controller: true`.
pub fn owning_ps_name(meta: &ObjectMeta) -> Option<String> {
    meta.owner_references
        .as_ref()?
        .iter()
        .find(|o| o.kind == "PromotionStrategy" && o.controller == Some(true))
        .map(|o| o.name.clone())
}

/// The controller owner reference of kind `kind`, if any: `(name, uid)`.
pub fn controller_owner_of_kind(meta: &ObjectMeta, kind: &str) -> Option<(String, String)> {
    meta.owner_references
        .as_ref()?
        .iter()
        .find(|o| o.kind == kind && o.controller == Some(true))
        .map(|o| (o.name.clone(), o.uid.clone()))
}

/// The three *PR labels* of a CTP (change-transfer-policy.md Terms).
pub fn pr_labels(c: &ChangeTransferPolicy) -> std::collections::BTreeMap<String, String> {
    let mut m = std::collections::BTreeMap::new();
    m.insert(LABEL_PROMOTION_STRATEGY.to_string(), safe_label(k8s::label(&c.metadata, LABEL_PROMOTION_STRATEGY)));
    m.insert(LABEL_CHANGE_TRANSFER_POLICY.to_string(), safe_label(k8s::name_of(&c.metadata)));
    m.insert(LABEL_ENVIRONMENT.to_string(), safe_label(&c.spec.active_branch));
    m
}

/// *C's PullRequests*: PullRequests in `N` with the three PR labels (exact values), in API list order.
pub async fn list_ctp_prs(ctx: &Context, c: &ChangeTransferPolicy) -> Result<Vec<PullRequest>, Error> {
    let ns = k8s::namespace_of(&c.metadata);
    let labels = pr_labels(c);
    let api: Api<PullRequest> = Api::namespaced(ctx.client.clone(), ns);
    let selector = format!(
        "{}={},{}={}",
        LABEL_CHANGE_TRANSFER_POLICY,
        labels[LABEL_CHANGE_TRANSFER_POLICY],
        LABEL_ENVIRONMENT,
        labels[LABEL_ENVIRONMENT]
    );
    let list = api.list(&ListParams::default().labels(&selector)).await.map_err(Error::from)?;
    Ok(list
        .items
        .into_iter()
        .filter(|pr| ctx.is_visible(&pr.metadata))
        .filter(|pr| labels.iter().all(|(k, v)| k8s::label(&pr.metadata, k) == v))
        .collect())
}

/// CTP-29 text for more than one PullRequest.
pub fn too_many_prs(prs: &[PullRequest]) -> String {
    let names: Vec<&str> = prs.iter().map(|p| k8s::name_of(&p.metadata)).collect();
    let listed = if names.len() > 3 {
        format!("{} and {} more", names[..3].join(", "), names.len() - 3)
    } else {
        names.join(", ")
    };
    format!("found more than one open PullRequest: {listed}")
}

/// *Finalized* (pull-request.md Terms).
pub fn pr_finalized(pr: &PullRequest) -> bool {
    pr.status.id.is_empty()
        || pr.status.state == "closed"
        || pr.status.state == "unknown"
        || (pr.status.state == "merged" && !pr.status.merged_target_sha.is_empty())
}

/// The CTP-50 fields of a PullRequest.
#[derive(Clone, Debug, Default)]
pub struct PrFields {
    pub git_repository: String,
    pub title: String,
    pub description: String,
    pub source_branch: String,
    pub target_branch: String,
    pub commit_message: String,
    pub merge_sha: String,
    pub state: String,
    pub labels: Option<Vec<String>>,
}

impl PrFields {
    /// The fields as they currently are on `pr` (CTP-52).
    pub fn from_existing(pr: &PullRequest) -> PrFields {
        PrFields {
            git_repository: pr.spec.git_repository_ref.name.clone(),
            title: pr.spec.title.clone(),
            description: pr.spec.description.clone(),
            source_branch: pr.spec.source_branch.clone(),
            target_branch: pr.spec.target_branch.clone(),
            commit_message: pr.spec.commit.as_ref().map(|c| c.message.clone()).unwrap_or_default(),
            merge_sha: pr.spec.merge_sha.clone(),
            state: pr.spec.state.clone(),
            labels: pr.spec.labels.clone(),
        }
    }
}

/// The server-side apply body of a PullRequest owned by `c` (CTP-50).
pub fn pr_body(
    ctx: &Context,
    c: &ChangeTransferPolicy,
    name: &str,
    f: &PrFields,
    with_finalizer: bool,
) -> serde_json::Value {
    let ns = k8s::namespace_of(&c.metadata);
    let mut body = k8s::apply_body::<PullRequest>(ctx, ns, name, pr_labels(c));
    body["metadata"]["ownerReferences"] = json!([k8s::controller_owner_ref(c)]);
    if with_finalizer {
        body["metadata"]["finalizers"] = json!([FINALIZER_CTP_ON_PR]);
    }
    let mut spec = json!({
        "gitRepositoryRef": {"name": f.git_repository},
        "title": f.title,
        "sourceBranch": f.source_branch,
        "targetBranch": f.target_branch,
        "mergeSha": f.merge_sha,
        "state": if f.state.is_empty() { "open" } else { f.state.as_str() },
    });
    if !f.description.is_empty() {
        spec["description"] = json!(f.description);
    }
    if !f.commit_message.is_empty() {
        spec["commit"] = json!({"message": f.commit_message});
    }
    if let Some(l) = &f.labels {
        if !l.is_empty() {
            spec["labels"] = json!(l);
        }
    }
    body["spec"] = spec;
    body
}

/// Removes the CTP-on-PR finalizer from `pr` by applying the CTP-50 field set without it (CTP-52); falls
/// back to a finalizer patch when the finalizer is not owned by the field manager. A vanished
/// PullRequest is not an error.
pub async fn release_pr(ctx: &Context, c: &ChangeTransferPolicy, pr: &PullRequest) -> Result<(), kube::Error> {
    let name = k8s::name_of(&pr.metadata).to_string();
    let ns = k8s::namespace_of(&pr.metadata).to_string();
    let body = pr_body(ctx, c, &name, &PrFields::from_existing(pr), false);
    let after = match k8s::apply::<PullRequest>(ctx, &ns, &name, &body, CTP_MANAGER).await {
        Ok(o) => o,
        Err(e) if is_not_found(&e) => return Ok(()),
        Err(e) => {
            // The apply may be refused (for example a CRD rule on a field another party changed); the
            // finalizer must still go.
            tracing::debug!(pr = %name, error = %e, "apply without finalizer failed; patching finalizers");
            pr.clone()
        }
    };
    if has_finalizer(&after.metadata, FINALIZER_CTP_ON_PR) {
        k8s::remove_finalizer(ctx, &after, FINALIZER_CTP_ON_PR).await?;
    }
    Ok(())
}

/// A JSON string literal as Go's `encoding/json` writes it (HTML characters escaped).
pub fn go_json_string(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\u{8}' => out.push_str("\\b"),
            '\u{c}' => out.push_str("\\f"),
            '<' => out.push_str("\\u003c"),
            '>' => out.push_str("\\u003e"),
            '&' => out.push_str("\\u0026"),
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            c if (c as u32) < 0x20 => out.push_str(&format!("\\u{:04x}", c as u32)),
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

/// First value of a trailer key (empty if absent).
pub fn first_value(t: &promoter_core::services::Trailers, key: &str) -> String {
    promoter_core::trailers::get_ci(t, key).and_then(|v| v.first()).cloned().unwrap_or_default()
}

/// Whether a git error says the object is not in the local copy (CTP-35).
pub fn is_unknown_object_error(msg: &str) -> bool {
    msg.contains("Not a valid object name") || msg.contains("Not a valid commit name") || msg.contains("not our ref")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strip() {
        let b = "line one\nPull-request-id: 4\nSha-dry-active: x\n\nkeep: me\nCommit-status-active-a-phase: success\n";
        assert_eq!(strip_promoter_trailers(b), "line one\n\nkeep: me");
        assert_eq!(strip_promoter_trailers("  \nPromoter-restored-from: abc\n"), "");
    }

    #[test]
    fn json_string() {
        assert_eq!(go_json_string("a \"b\" <c> & d\n"), "\"a \\\"b\\\" \\u003cc\\u003e \\u0026 d\\n\"");
    }

    #[test]
    fn metadata_paths() {
        assert_eq!(metadata_path(""), "hydrator.metadata");
        assert_eq!(metadata_path("apps/demo/"), "apps/demo/hydrator.metadata");
    }

    #[test]
    fn too_many() {
        let mk = |n: &str| PullRequest::new(Some("ns"), n, Default::default());
        let prs: Vec<PullRequest> = ["a", "b", "c", "d", "e"].iter().map(|n| mk(n)).collect();
        assert_eq!(too_many_prs(&prs), "found more than one open PullRequest: a, b, c and 2 more");
        assert_eq!(too_many_prs(&prs[..2]), "found more than one open PullRequest: a, b");
    }
}
