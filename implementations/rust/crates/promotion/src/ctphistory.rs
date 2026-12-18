//! ChangeTransferPolicyHistory controller (change-transfer-policy-history.md CTPH-1 .. CTPH-30).

use crate::common::{first_value, open_repo, strip_promoter_trailers};
use async_trait::async_trait;
use promoter_core::config::Section;
use promoter_core::errors::{Error, Wrap};
use promoter_core::k8s;
use promoter_core::names::*;
use promoter_core::services::{GitRepo, Trailers};
use promoter_core::status::{self, Readiness};
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, ObjectKey, Outcome, Reconciler};
use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, LazyLock, Mutex};

const MAX_HISTORY: usize = 20;

pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ControllerId::ChangeTransferPolicyHistory, Arc::new(CtphReconciler));
    // CTPH-20
    ctx.cache.change_transfer_policy_histories.on_change(|ctx, old, new| {
        let Some(n) = new else { return };
        let trigger = match old {
            None => true,
            Some(o) => {
                o.metadata.generation != n.metadata.generation || o.metadata.annotations != n.metadata.annotations
            }
        };
        if trigger {
            ctx.enqueue(ControllerId::ChangeTransferPolicyHistory, ObjectKey::of(n.as_ref()));
        }
    });
    // CTPH-21
    ctx.cache.change_transfer_policies.on_change(|ctx, old, new| {
        let (Some(o), Some(n)) = (old, new) else { return };
        let pr_key = |p: &Option<PullRequestCommonStatus>| {
            p.as_ref().map(|p| (p.id.clone(), p.state.clone(), p.merged_target_sha.clone()))
        };
        if o.status.active.hydrated.sha != n.status.active.hydrated.sha
            || pr_key(&o.status.pull_request) != pr_key(&n.status.pull_request)
        {
            ctx.enqueue(
                ControllerId::ChangeTransferPolicyHistory,
                ObjectKey::new(k8s::namespace_of(&n.metadata), ctph_name(k8s::name_of(&n.metadata))),
            );
        }
    });
    // CTPH-22
    ctx.cache.restore_active_commits.on_change(|ctx, old, new| {
        let Some(o) = old else { return };
        let trigger = match new {
            None => true,
            Some(n) => n.status.restored_from != o.status.restored_from,
        };
        if trigger && !o.spec.promotion_strategy_ref.name.is_empty() && !o.spec.branch.is_empty() {
            let ctp = ctp_name(&o.spec.promotion_strategy_ref.name, &o.spec.branch);
            ctx.enqueue(
                ControllerId::ChangeTransferPolicyHistory,
                ObjectKey::new(k8s::namespace_of(&o.metadata), ctph_name(&ctp)),
            );
        }
    });
}

/// The `refs/notes/promoter.history` SHA each CTPH was last built from (CTPH-6).
static LAST_NOTES: LazyLock<Mutex<HashMap<ObjectKey, Option<String>>>> = LazyLock::new(Default::default);

pub struct CtphReconciler;

#[async_trait]
impl Reconciler for CtphReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // CTPH-1
        let Some(h) = k8s::get_visible::<ChangeTransferPolicyHistory>(&ctx, &key.namespace, &key.name).await? else {
            LAST_NOTES.lock().unwrap().remove(&key);
            return Ok(None);
        };
        let mut st = h.status.clone();
        let mut requeue = None;
        let res = evaluate(&ctx, &h, &key, &mut st, &mut requeue).await;
        status::finish(&ctx, &h, &st, &res, Readiness::Default).await?;
        Ok(requeue.filter(|d: &std::time::Duration| !d.is_zero()))
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    h: &ChangeTransferPolicyHistory,
    key: &ObjectKey,
    st: &mut ChangeTransferPolicyHistoryStatus,
    requeue: &mut Option<std::time::Duration>,
) -> Result<(), Error> {
    // CTPH-2
    ctx.check_instance_id()?;
    // CTPH-3
    let d = ctx.requeue_duration(Section::ChangeTransferPolicyHistory)?;
    let ns = k8s::namespace_of(&h.metadata);
    let a = &h.spec.active_branch;
    // CTPH-4
    let access = open_repo(ctx, ns, &h.spec.git_repository_ref.name, "").await?;
    let repo = access.repo.clone();
    // CTPH-5
    let tip = repo.branch_tip(a).await.wrap_with(|| format!("failed to get SHA for active branch {}", go_quote(a)))?;
    // CTPH-10 (notes first, so CTPH-6 can compare the notes ref)
    let wrap_hist = |e: Error| e.prefix(format!("failed to calculate history for active branch {}", go_quote(a)));
    repo.fetch_notes().await.wrap("failed to fetch git notes").map_err(wrap_hist)?;
    let notes_ref = repo.history_notes_ref().await.ok().flatten();
    // CTPH-6
    if let Some(first) = st.history.as_ref().and_then(|h| h.first()) {
        let pr_ok =
            first.pull_request.as_ref().map(|p| !p.id.is_empty() && p.merged_target_sha == tip).unwrap_or(false);
        let same_notes = LAST_NOTES.lock().unwrap().get(key).map(|r| *r == notes_ref).unwrap_or(false);
        if pr_ok && first.active.hydrated.sha == tip && same_notes {
            *requeue = Some(d);
            return Ok(());
        }
    }
    // CTPH-7
    let history = build_history(repo.as_ref(), a, &tip, &h.spec.active_path).await.map_err(wrap_hist)?;
    st.history = Some(history);
    LAST_NOTES.lock().unwrap().insert(key.clone(), notes_ref);
    *requeue = Some(d);
    Ok(())
}

/// CTPH-11: the history of commit `c` (note, else trailers). `None` when it cannot be read.
async fn trailers_of(repo: &dyn GitRepo, c: &str) -> Option<Trailers> {
    match repo.history_note(c).await {
        Ok(Some(t)) => Some(t),
        Ok(None) => repo.commit_trailers(c).await.ok(),
        Err(_) => None,
    }
}

/// CTPH-10 .. CTPH-14.
async fn build_history(repo: &dyn GitRepo, a: &str, tip: &str, active_path: &str) -> Result<Vec<HistoryEntry>, Error> {
    let list = repo
        .first_parent_log(tip, MAX_HISTORY)
        .await
        .wrap_with(|| format!("failed to get rev-list commit history for active branch {}", go_quote(a)))?;
    let mut commits: Vec<(String, Trailers)> = Vec::new();
    for c in &list {
        if let Some(t) = trailers_of(repo, c).await {
            commits.push((c.clone(), t));
        }
    }
    // CTPH-12: active snapshots.
    let mut snapshots: HashMap<String, Trailers> = HashMap::new();
    for (_, t) in &commits {
        if !first_value(t, "Promoter-restored-from").is_empty() {
            continue;
        }
        let x = first_value(t, "Sha-hydrated-active");
        if !x.is_empty() && !snapshots.contains_key(&x) {
            snapshots.insert(x, t.clone());
        }
    }
    // CTPH-13
    let mut out = Vec::new();
    for (c, t) in &commits {
        out.push(build_entry(repo, c, t, snapshots.get(c), active_path).await);
    }
    Ok(out)
}

/// CTPH-14: the entry of commit `c` with trailers `t`.
async fn build_entry(
    repo: &dyn GitRepo,
    c: &str,
    t: &Trailers,
    snapshot: Option<&Trailers>,
    active_path: &str,
) -> HistoryEntry {
    let mut e = HistoryEntry::default();
    if let Ok(mut m) = repo.commit_metadata(c).await {
        m.body = strip_promoter_trailers(&m.body);
        m.repo_url.clear();
        m.references.clear();
        e.active.hydrated = m;
    }
    if let Ok(d) = repo.dry_metadata(c, active_path).await {
        e.active.dry = d;
    }
    if let Some(s) = snapshot {
        e.active.commit_statuses = commit_statuses_from(s, "Commit-status-active-");
    }
    let hp = first_value(t, "Sha-hydrated-proposed");
    if !hp.is_empty() {
        if let Ok(mut m) = repo.commit_metadata(&hp).await {
            m.repo_url.clear();
            m.references.clear();
            e.proposed.hydrated = m;
        }
    }
    e.proposed.commit_statuses = commit_statuses_from(t, "Commit-status-proposed-");
    let url = first_value(t, "Pull-request-url");
    e.pull_request = Some(PullRequestCommonStatus {
        id: first_value(t, "Pull-request-id"),
        url: if is_http_url(&url) { url } else { String::new() },
        pr_creation_time: parse_time(&first_value(t, "Pull-request-creation-time")),
        pr_merge_time: parse_time(&first_value(t, "Pull-request-merge-time")),
        merged_target_sha: c.to_string(),
        ..Default::default()
    });
    e.merge_commit_snapshot_mismatch = first_value(t, "Promoter-merge-commit-snapshot-mismatch") == "true";
    e.restored_from = first_value(t, "Promoter-restored-from");
    e.restore_unblocked_at = parse_time(&first_value(t, "Promoter-restore-unblocked-at"));
    e
}

fn is_http_url(s: &str) -> bool {
    s.starts_with("http://") || s.starts_with("https://")
}

fn parse_time(s: &str) -> Option<String> {
    if s.is_empty() {
        return None;
    }
    promoter_core::time::parse(s).map(promoter_core::time::format_k8s)
}

/// CTPH-15: the commit status keys under `prefix` (sorted, see Notes).
pub fn keys_under(t: &Trailers, prefix: &str) -> Vec<String> {
    let mut keys = BTreeSet::new();
    for k in t.keys() {
        // C-63: trailer keys from the history note match case-insensitively.
        let Some(rest) = k.get(..prefix.len()).filter(|h| h.eq_ignore_ascii_case(prefix)).map(|_| &k[prefix.len()..])
        else {
            continue;
        };
        if rest.is_empty() {
            continue;
        }
        let Some(i) = rest.rfind('-') else { continue };
        keys.insert(rest[..i].to_string());
    }
    keys.into_iter().collect()
}

/// CTPH-14 commit status entries read from trailers `t` under `prefix`.
fn commit_statuses_from(t: &Trailers, prefix: &str) -> Vec<CommitStatusPhase> {
    keys_under(t, prefix)
        .into_iter()
        .map(|key| {
            let phase = first_value(t, &format!("{prefix}{key}-phase"));
            let url = first_value(t, &format!("{prefix}{key}-url"));
            let url = if url.is_empty() || is_http_url(&url) { url } else { String::new() };
            let desc =
                promoter_core::trailers::get_ci(t, &format!("{prefix}{key}-description")).and_then(|v| v.first());
            let description = desc.and_then(|d| serde_json::from_str::<String>(d).ok()).unwrap_or_default();
            CommitStatusPhase { key, phase, url, description }
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn tr(pairs: &[(&str, &str)]) -> Trailers {
        let mut t = Trailers::new();
        for (k, v) in pairs {
            t.entry(k.to_string()).or_default().push(v.to_string());
        }
        t
    }

    #[test]
    fn c63_trailer_keys_case_insensitive() {
        let t = tr(&[("commit-status-proposed-Deploy-PHASE", "success"), ("PROMOTER-RESTORED-FROM", "abc")]);
        assert_eq!(keys_under(&t, "Commit-status-proposed-"), vec!["Deploy".to_string()]);
        let cs = commit_statuses_from(&t, "Commit-status-proposed-");
        assert_eq!((cs[0].key.as_str(), cs[0].phase.as_str()), ("Deploy", "success"));
        assert_eq!(first_value(&t, "Promoter-restored-from"), "abc");
    }

    #[test]
    fn keys() {
        let t = tr(&[
            ("Commit-status-proposed-deploy-check-phase", "success"),
            ("Commit-status-proposed-deploy-check-url", "x"),
            ("Commit-status-proposed--phase", "pending"),
            ("Commit-status-proposed-single", "x"),
            ("Commit-status-proposed-", "x"),
            ("Commit-status-active-a-phase", "x"),
        ]);
        assert_eq!(keys_under(&t, "Commit-status-proposed-"), vec!["".to_string(), "deploy-check".to_string()]);
    }

    #[test]
    fn statuses() {
        let t = tr(&[
            ("Commit-status-proposed-k-phase", "success"),
            ("Commit-status-proposed-k-url", "ftp://x"),
            ("Commit-status-proposed-k-description", "\"hi \\u003c\""),
            ("Commit-status-proposed-j-url", "https://x"),
            ("Commit-status-proposed-j-description", "not json"),
        ]);
        let s = commit_statuses_from(&t, "Commit-status-proposed-");
        assert_eq!(s.len(), 2);
        assert_eq!(
            s[0],
            CommitStatusPhase { key: "j".into(), phase: "".into(), url: "https://x".into(), description: "".into() }
        );
        assert_eq!(
            s[1],
            CommitStatusPhase { key: "k".into(), phase: "success".into(), url: "".into(), description: "hi <".into() }
        );
    }

    #[test]
    fn times() {
        assert_eq!(parse_time("2026-01-02T04:04:05+01:00").as_deref(), Some("2026-01-02T03:04:05Z"));
        assert_eq!(parse_time("garbage"), None);
    }
}
