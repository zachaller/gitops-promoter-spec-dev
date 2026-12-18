//! DependentsSuccessfulCommitStatus controller (dependents-successful-commit-status.md).

use crate::common::{self, ChildSpec, DEPENDENTS};
use async_trait::async_trait;
use kube::Resource;
use promoter_core::config::Section;
use promoter_core::k8s;
use promoter_core::names::{go_quote, safe_name, LABEL_COMMIT_STATUS};
use promoter_core::status;
use promoter_core::template;
use promoter_core::types::*;
use promoter_core::value::{self, Field, ObjType, Type, Value};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::sync::{Arc, OnceLock};

const ID: ControllerId = ControllerId::DependentsSuccessfulCommitStatus;

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(DependentsSuccessfulCommitStatusReconciler));
    // DSCS-40
    common::watch_own::<DependentsSuccessfulCommitStatus>(ctx, ID, |c| &c.cache.dependents_successful_commit_statuses);
    // DSCS-41
    common::watch_promotion_strategies::<DependentsSuccessfulCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.dependents_successful_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| match (o, n) {
            (Some(o), Some(n)) => {
                common::generation_changed(o, n)
                    || common::env_status_changed(o, n, |e| (e.active.clone(), e.proposed.clone()))
            }
            _ => true,
        },
    );
}

pub struct DependentsSuccessfulCommitStatusReconciler;

#[async_trait]
impl Reconciler for DependentsSuccessfulCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // DSCS-1
        let Some(obj) = k8s::get_visible::<DependentsSuccessfulCommitStatus>(&ctx, &key.namespace, &key.name).await?
        else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        // C-17: the live requeue setting is needed; a missing ControllerConfiguration fails the evaluation.
        let rq = ctx.check_instance_id().and_then(|_| ctx.requeue_duration(Section::DependentsSuccessfulCommitStatus));
        let res = match &rq {
            Ok(_) => evaluate(&ctx, &obj, &mut st, &mut children).await,
            Err(e) => Err(e.clone()),
        };
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        // DSCS-42
        Ok(common::requeue(rq?))
    }
}

/// DSCS-10: the dependency graph: nodes in `PS.spec.environments` order with their direct upstreams.
#[derive(Debug, PartialEq)]
pub struct Graph {
    pub nodes: Vec<(String, Vec<String>)>,
}

impl Graph {
    pub fn upstreams(&self, b: &str) -> &[String] {
        self.nodes.iter().find(|(n, _)| n == b).map(|(_, u)| u.as_slice()).unwrap_or(&[])
    }
}

pub fn build_graph(ps_name: &str, envs: &[Environment]) -> Result<Graph, String> {
    if envs.is_empty() {
        return Err(format!(
            "PromotionStrategy {} has no environments to build a dependency graph from",
            go_quote(ps_name)
        ));
    }
    let explicit = envs.iter().any(|e| !e.depends_on.is_empty());
    let nodes: Vec<(String, Vec<String>)> = envs
        .iter()
        .enumerate()
        .map(|(i, e)| {
            let ups = if explicit {
                e.depends_on.clone()
            } else if i == 0 {
                vec![]
            } else {
                vec![envs[i - 1].branch.clone()]
            };
            (e.branch.clone(), ups)
        })
        .collect();
    // DSCS-11.1
    let mut seen = BTreeSet::new();
    for (b, _) in &nodes {
        if !seen.insert(b.clone()) {
            return Err(format!("duplicate branch {} in environments", go_quote(b)));
        }
    }
    // DSCS-11.2
    for (b, ups) in &nodes {
        for u in ups {
            if !seen.contains(u) {
                return Err(format!("branch {} depends on unknown branch {}", go_quote(b), go_quote(u)));
            }
        }
    }
    // DSCS-11.3: cycle detection (DFS colouring).
    let idx: HashMap<&str, usize> = nodes.iter().enumerate().map(|(i, (b, _))| (b.as_str(), i)).collect();
    let mut color = vec![0u8; nodes.len()];
    fn dfs(i: usize, nodes: &[(String, Vec<String>)], idx: &HashMap<&str, usize>, color: &mut [u8]) -> bool {
        color[i] = 1;
        for u in &nodes[i].1 {
            let j = idx[u.as_str()];
            if color[j] == 1 || (color[j] == 0 && dfs(j, nodes, idx, color)) {
                return true;
            }
        }
        color[i] = 2;
        false
    }
    for i in 0..nodes.len() {
        if color[i] == 0 && dfs(i, &nodes, &idx, &mut color) {
            return Err("environments contain a dependency cycle".into());
        }
    }
    Ok(Graph { nodes })
}

/// `e.hydratedFor`.
fn hydrated_for(e: &EnvironmentStatus) -> &str {
    match &e.proposed.note {
        Some(n) if !n.dry_sha.is_empty() => &n.dry_sha,
        _ => &e.proposed.dry.sha,
    }
}

fn short7(s: &str) -> &str {
    if s.len() > 7 {
        &s[..7]
    } else {
        s
    }
}

/// DSCS-22.
fn statuses(u: &EnvironmentStatus) -> (bool, String) {
    let cs = &u.active.commit_statuses;
    if cs.iter().all(|c| c.phase == "success") {
        return (false, String::new());
    }
    let who = if u.branch.is_empty() {
        "previous environment's".to_string()
    } else {
        format!("{} environment's", go_quote(&u.branch))
    };
    if cs.len() == 1 {
        (true, format!("Waiting for {who} {} commit status to be successful", go_quote(&cs[0].key)))
    } else {
        (true, format!("Waiting for {who} commit statuses to be successful"))
    }
}

fn time_of(s: &Option<String>) -> Option<chrono::DateTime<chrono::Utc>> {
    s.as_deref().and_then(promoter_core::time::parse)
}

/// DSCS-21 `check(U)`: (pending, reason).
fn check(
    graph: &Graph,
    idx: &HashMap<&str, &EnvironmentStatus>,
    u_branch: &str,
    target: &str,
    t0: &Option<String>,
    depth: usize,
) -> (bool, String) {
    let Some(u) = idx.get(u_branch) else {
        return (true, format!("Waiting for {} environment status to be reported", go_quote(u_branch)));
    };
    let hf = hydrated_for(u);
    if hf != target {
        let cur = if hf.is_empty() { "none" } else { short7(hf) };
        return (
            true,
            format!(
                "Waiting for hydrator on {} to process dry {} (currently {cur})",
                go_quote(u_branch),
                short7(target)
            ),
        );
    }
    if u.active.dry.sha == target {
        let ut = time_of(&u.active.dry.commit_time);
        let t0t = time_of(t0);
        // An absent time is Go's zero time.
        let zero = value::zero_time();
        if ut.unwrap_or(zero) < t0t.unwrap_or(zero) {
            return (true, "Previous environment's commit is older than current environment's commit".into());
        }
        return statuses(u);
    }
    let no_op = hf != u.proposed.dry.sha;
    let has_pending = u.active.dry.sha != u.proposed.dry.sha;
    if !no_op || has_pending {
        return (true, format!("Waiting for {} to be promoted", go_quote(u_branch)));
    }
    let s = statuses(u);
    if s.0 {
        return s;
    }
    if depth < 64 {
        for v in graph.upstreams(u_branch) {
            let r = check(graph, idx, v, target, t0, depth + 1);
            if r.0 {
                return r;
            }
        }
    }
    (false, String::new())
}

/// DSCS-20.1: transitive upstreams, roots first.
fn ancestors(graph: &Graph, b: &str) -> Vec<String> {
    fn visit(graph: &Graph, u: &str, out: &mut Vec<String>, seen: &mut BTreeSet<String>) {
        if !seen.insert(u.to_string()) {
            return;
        }
        for v in graph.upstreams(u) {
            visit(graph, v, out, seen);
        }
        out.push(u.to_string());
    }
    let mut out = Vec::new();
    let mut seen = BTreeSet::new();
    for u in graph.upstreams(b) {
        visit(graph, u, &mut out, &mut seen);
    }
    out
}

/// DSCS-20: (snapshots, pending, reason).
fn upstream_eval(
    graph: &Graph,
    idx: &HashMap<&str, &EnvironmentStatus>,
    b: &str,
    target: &str,
    t0: &Option<String>,
) -> (Vec<UpstreamSnapshot>, bool, String) {
    let mut snaps = Vec::new();
    let mut results: HashMap<String, (bool, String)> = HashMap::new();
    for u in ancestors(graph, b) {
        let r = check(graph, idx, &u, target, t0, 0);
        snaps.push(UpstreamSnapshot { branch: u.clone(), satisfied: !r.0, reason: r.1.clone() });
        results.insert(u, r);
    }
    for u in graph.upstreams(b) {
        if let Some((true, reason)) = results.get(u) {
            return (snaps, true, reason.clone());
        }
    }
    (snaps, false, String::new())
}

fn url_data_type() -> Arc<ObjType> {
    static T: OnceLock<Arc<ObjType>> = OnceLock::new();
    T.get_or_init(|| {
        ObjType::new(
            "dependentssuccessful.URLTemplateData",
            vec![
                Field::new(
                    "DependentsSuccessfulCommitStatus",
                    Type::Object(value::kind_type("DependentsSuccessfulCommitStatus").unwrap()),
                ),
                Field::new("PromotionStrategy", Type::Object(value::kind_type("PromotionStrategy").unwrap())),
                Field::new("Environment", Type::Str),
                Field::new("DependsOn", Type::list(Type::Str)),
                Field::new("DependsOnQuery", Type::Str),
            ],
        )
    })
    .clone()
}

/// DSCS-12.
fn render_url(
    d: &DependentsSuccessfulCommitStatus,
    ps: &PromotionStrategy,
    b: &str,
    depends_on: &[String],
) -> Result<String, Error> {
    let Some(u) = d.spec.url.as_ref().filter(|u| !u.template.is_empty()) else { return Ok(String::new()) };
    let q = depends_on.iter().map(|x| format!("env={}", query_escape(x))).collect::<Vec<_>>().join("&");
    let mut m = BTreeMap::new();
    m.insert("DependentsSuccessfulCommitStatus".to_string(), value::object_from_resource(Some(d)));
    m.insert("PromotionStrategy".to_string(), value::object_from_resource(Some(ps)));
    m.insert("Environment".to_string(), Value::Str(b.to_string()));
    m.insert(
        "DependsOn".to_string(),
        Value::typed_list(depends_on.iter().map(|s| Value::Str(s.clone())).collect(), Type::Str),
    );
    m.insert("DependsOnQuery".to_string(), Value::Str(q));
    let data = Value::object(&url_data_type(), m);
    let out = template::render("url", &u.template, &data, &u.options)?;
    common::check_url(&out)?;
    Ok(out)
}

/// TPL-9 `urlQueryEscape`.
pub fn query_escape(s: &str) -> String {
    let mut out = String::new();
    for b in s.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => out.push(b as char),
            b' ' => out.push('+'),
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
}

async fn evaluate(
    ctx: &Arc<Context>,
    d: &DependentsSuccessfulCommitStatus,
    st: &mut DependentsSuccessfulCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
) -> Result<(), Error> {
    // DSCS-2
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(d.meta()).to_string();
    let dname = k8s::name_of(d.meta()).to_string();
    // DSCS-3
    let ps = common::get_ps(ctx, &ns, &d.spec.promotion_strategy_ref.name)?;
    let ps_name = k8s::name_of(ps.meta()).to_string();
    // DSCS-4
    let graph = build_graph(&ps_name, &ps.spec.environments)
        .map_err(|e| Error::new(format!("failed to build dependency graph: {e}")))?;
    // DSCS-5
    let idx: HashMap<&str, &EnvironmentStatus> =
        ps.status.environments.iter().map(|e| (e.branch.as_str(), e)).collect();
    let empty = EnvironmentStatus::default();
    let mut envs = Vec::new();
    let mut keep = BTreeSet::new();
    for (b, ups) in &graph.nodes {
        let e = idx.get(b.as_str()).copied().unwrap_or(&empty);
        let target = hydrated_for(e).to_string();
        let (snaps, pending, reason) = upstream_eval(&graph, &idx, b, &target, &e.active.dry.commit_time);
        let mut entry = DependentsSuccessfulEnvironmentStatus {
            branch: b.clone(),
            active_commit_statuses: e.active.commit_statuses.clone(),
            upstreams: snaps,
            ..Default::default()
        };
        let cname = common::child_name(&DEPENDENTS, &dname, b);
        let existing = match common::get_child(ctx, &ns, &cname).await {
            Ok(x) => x,
            Err(err) => {
                st.environments = envs;
                return Err(err);
            }
        };
        // DSCS-5.4
        if e.active.dry.sha == e.proposed.dry.sha {
            if let Some(cs) = existing {
                entry.phase = cs.spec.phase.clone();
                entry.description = cs.spec.description.clone();
                entry.url = cs.spec.url.clone();
                entry.reported_sha = cs.spec.sha.clone();
                keep.insert(cname.clone());
                children.push(cs);
            }
            envs.push(entry);
            continue;
        }
        // DSCS-5.5 / 5.6
        let phase = if pending { "pending" } else { "success" };
        let description = if pending {
            if reason.is_empty() {
                format!("{b} - waiting for upstream environments")
            } else {
                reason.clone()
            }
        } else {
            format!("{b} - all dependent environments promoted and successful")
        };
        let url = match render_url(d, &ps, b, ups) {
            Ok(u) => u,
            Err(err) => {
                st.environments = envs;
                return Err(err);
            }
        };
        let spec = ChildSpec {
            branch: b.clone(),
            key: d.spec.key.clone(),
            name: d.spec.key.clone(),
            sha: e.proposed.hydrated.sha.clone(),
            phase: phase.to_string(),
            description: description.clone(),
            url: url.clone(),
            repo: ps.spec.git_repository_ref.name.clone(),
            publish_to: d.spec.publish_to.clone(),
        };
        let cs = match common::write_child(ctx, &DEPENDENTS, d, &spec).await {
            Ok(cs) => cs,
            Err(err) => {
                st.environments = envs;
                return Err(err);
            }
        };
        // DSCS-5.7
        entry.phase = phase.to_string();
        entry.description = description;
        entry.url = url;
        entry.reported_sha = spec.sha.clone();
        envs.push(entry);
        keep.insert(cname);
        children.push(cs);
        // DSCS-5.8
        let old = existing.as_ref().map(|c| c.spec.phase.as_str());
        common::phase_event(ctx, d, &d.spec.key, b, old, phase).await;
    }
    st.environments = envs;
    // DSCS-6: orphans, then legacy (DSCS-30).
    common::delete_orphans(ctx, &DEPENDENTS, d, &keep, &common::no_legacy).await?;
    let legacy: BTreeSet<String> = ps
        .spec
        .environments
        .iter()
        .skip(1)
        .map(|e| safe_name(&format!("promoter-previous-env-{}", safe_name(&format!("{ps_name}-{}", e.branch)))))
        .collect();
    let legacy_fn = |cs: &CommitStatus| {
        legacy.contains(k8s::name_of(cs.meta()))
            && k8s::label(cs.meta(), LABEL_COMMIT_STATUS) == "promoter-previous-environment"
    };
    // Only the legacy objects (orphans of D were handled above): an empty parent-label match set.
    delete_legacy(ctx, d, &keep, &legacy_fn).await?;
    Ok(())
}

async fn delete_legacy(
    ctx: &Arc<Context>,
    d: &DependentsSuccessfulCommitStatus,
    keep: &BTreeSet<String>,
    f: &(dyn Fn(&CommitStatus) -> bool + Sync),
) -> Result<(), Error> {
    let ns = k8s::namespace_of(d.meta());
    for cs in ctx.cache.commit_statuses.list_ns(ns) {
        let name = k8s::name_of(cs.meta()).to_string();
        if keep.contains(&name) || !f(&cs) {
            continue;
        }
        k8s::delete_ignore_missing::<CommitStatus>(ctx, ns, &name)
            .await
            .map_err(|e| Error::from(e).prefix(format!("failed to delete legacy CommitStatus \"{name}\"")))?;
        ctx.events
            .emit(
                d,
                promoter_core::events::EventType::Normal,
                "OrphanedCommitStatusDeleted",
                &format!("Deleted orphaned CommitStatus {name}"),
            )
            .await;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn env(b: &str, deps: &[&str]) -> Environment {
        Environment { branch: b.into(), depends_on: deps.iter().map(|s| s.to_string()).collect(), ..Default::default() }
    }

    #[test]
    fn graphs() {
        let g = build_graph("ps", &[env("a", &[]), env("b", &[]), env("c", &[])]).unwrap();
        assert_eq!(g.upstreams("c"), &["b".to_string()]);
        assert_eq!(g.upstreams("a").len(), 0);
        assert_eq!(
            build_graph("ps", &[]).unwrap_err(),
            "PromotionStrategy \"ps\" has no environments to build a dependency graph from"
        );
        assert_eq!(
            build_graph("ps", &[env("a", &[]), env("a", &[])]).unwrap_err(),
            "duplicate branch \"a\" in environments"
        );
        assert_eq!(build_graph("ps", &[env("a", &["x"])]).unwrap_err(), "branch \"a\" depends on unknown branch \"x\"");
        assert_eq!(
            build_graph("ps", &[env("a", &["b"]), env("b", &["a"])]).unwrap_err(),
            "environments contain a dependency cycle"
        );
        let g = build_graph("ps", &[env("a", &[]), env("b", &["a"]), env("c", &["b", "a"])]).unwrap();
        assert_eq!(ancestors(&g, "c"), vec!["a".to_string(), "b".to_string()]);
    }

    fn st(b: &str, proposed_dry: &str, active_dry: &str, statuses: &[(&str, &str)]) -> EnvironmentStatus {
        let mut e = EnvironmentStatus { branch: b.into(), ..Default::default() };
        e.proposed.dry.sha = proposed_dry.into();
        e.active.dry.sha = active_dry.into();
        e.active.commit_statuses = statuses
            .iter()
            .map(|(k, p)| CommitStatusPhase { key: k.to_string(), phase: p.to_string(), ..Default::default() })
            .collect();
        e
    }

    #[test]
    fn checks() {
        let g = build_graph("ps", &[env("dev", &[]), env("staging", &[])]).unwrap();
        let target = "abcdef1234567";
        let none: HashMap<&str, &EnvironmentStatus> = HashMap::new();
        let r = upstream_eval(&g, &none, "staging", target, &None);
        assert_eq!(r.2, "Waiting for \"dev\" environment status to be reported");
        let dev = st("dev", "1234567890", "1234567890", &[]);
        let idx: HashMap<&str, &EnvironmentStatus> = [("dev", &dev)].into_iter().collect();
        assert_eq!(
            upstream_eval(&g, &idx, "staging", target, &None).2,
            "Waiting for hydrator on \"dev\" to process dry abcdef1 (currently 1234567)"
        );
        let dev = st("dev", target, target, &[("health", "pending")]);
        let idx: HashMap<&str, &EnvironmentStatus> = [("dev", &dev)].into_iter().collect();
        assert_eq!(
            upstream_eval(&g, &idx, "staging", target, &None).2,
            "Waiting for \"dev\" environment's \"health\" commit status to be successful"
        );
        let dev = st("dev", target, target, &[("health", "success")]);
        let idx: HashMap<&str, &EnvironmentStatus> = [("dev", &dev)].into_iter().collect();
        assert!(!upstream_eval(&g, &idx, "staging", target, &None).1);
        let dev = st("dev", target, "old", &[]);
        let idx: HashMap<&str, &EnvironmentStatus> = [("dev", &dev)].into_iter().collect();
        assert_eq!(upstream_eval(&g, &idx, "staging", target, &None).2, "Waiting for \"dev\" to be promoted");
        assert_eq!(query_escape("a b/c"), "a+b%2Fc");
    }
}
