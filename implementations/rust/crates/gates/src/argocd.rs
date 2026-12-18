//! ArgoCDCommitStatus controller (argocd-commit-status.md).

use crate::common::{self, ChildSpec, ARGOCD};
use crate::remote;
use crate::selector::Selector;
use async_trait::async_trait;
use chrono::Duration as CDuration;
use kube::Resource;
use promoter_core::config::Section;
use promoter_core::k8s;
use promoter_core::names::LABEL_COMMIT_STATUS;
use promoter_core::status;
use promoter_core::template;
use promoter_core::types::*;
use promoter_core::value::{self, Field, ObjType, Type, Value};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, OnceLock};
use std::time::Duration;

const ID: ControllerId = ControllerId::ArgoCDCommitStatus;
const DEFAULT_KEY: &str = "argocd-health";

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(ArgoCDCommitStatusReconciler));
    // ACS-40
    common::watch_own::<ArgoCDCommitStatus>(ctx, ID, |c| &c.cache.argocd_commit_statuses);
    // ACS-42: PromotionStrategy creation (deletion and other changes are harmless extra triggers we skip).
    common::watch_promotion_strategies::<ArgoCDCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.argocd_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| o.is_none() && n.is_some(),
    );
    // ACS-1 .. ACS-3, ACS-41
    remote::register(ctx);
}

pub struct ArgoCDCommitStatusReconciler;

#[async_trait]
impl Reconciler for ArgoCDCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // ACS-10
        let Some(obj) = k8s::get_visible::<ArgoCDCommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        let mut max_wait: Option<Duration> = None;
        // C-17: the live requeue setting is needed; a missing ControllerConfiguration fails the evaluation.
        let rq = ctx.check_instance_id().and_then(|_| ctx.requeue_duration(Section::ArgoCDCommitStatus));
        let res = match &rq {
            Ok(_) => evaluate(&ctx, &obj, &mut st, &mut children, &mut max_wait).await,
            Err(e) => Err(e.clone()),
        };
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        // ACS-43
        let mut d = rq?;
        if let Some(w) = max_wait {
            let w = w + Duration::from_millis(100);
            if d.is_zero() || w < d {
                d = w;
            }
        }
        Ok(common::requeue(d))
    }
}

fn key_of(a: &ArgoCDCommitStatus) -> String {
    if a.spec.key.is_empty() {
        DEFAULT_KEY.to_string()
    } else {
        a.spec.key.clone()
    }
}

struct Selected {
    app: Arc<Application>,
    entry: ApplicationsSelected,
}

/// ACS-16.4: the app phase.
fn app_phase(a: &Application) -> &'static str {
    if a.status.health.status == "Healthy" && a.status.sync.status == "Synced" {
        "success"
    } else if a.status.health.status == "Degraded" {
        "failure"
    } else {
        "pending"
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    a: &ArgoCDCommitStatus,
    st: &mut ArgoCDCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
    max_wait: &mut Option<Duration>,
) -> Result<(), Error> {
    // ACS-11
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(a.meta()).to_string();
    let aname = k8s::name_of(a.meta()).to_string();
    let key = key_of(a);
    // ACS-12
    let sel = Selector::from_label_selector(&a.spec.application_selector)
        .map_err(|e| Error::new(format!("failed to parse application selector: {e}")))?;
    // ACS-13
    let mut matched: Vec<(String, Arc<Application>)> = Vec::new();
    for store in remote::searched_stores() {
        for app in store.list() {
            let empty = BTreeMap::new();
            if sel.matches(app.metadata.labels.as_ref().unwrap_or(&empty)) {
                matched.push((store.cluster.clone(), app));
            }
        }
    }
    // ACS-14
    if matched.is_empty() {
        return Err(Error::new(format!(
            "no Argo CD Applications found matching selector {sel} - check that the clusters successfully engaged"
        )));
    }
    // ACS-15
    let ps = common::get_ps(ctx, &ns, &a.spec.promotion_strategy_ref.name)?;
    // ACS-16
    let mut repo: Option<String> = None;
    let mut selected: Vec<Selected> = Vec::new();
    for (cluster, app) in matched {
        let ans = app.metadata.namespace.clone().unwrap_or_default();
        let an = app.metadata.name.clone().unwrap_or_default();
        let repo_url = match (&app.spec.source_hydrator, &app.spec.source) {
            (Some(h), _) => h.dry_source.repo_url.clone(),
            (None, Some(s)) => s.repo_url.clone(),
            _ => String::new(),
        };
        if repo_url.is_empty() {
            return Err(Error::new(format!(
                "application {ans}/{an} must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured"
            )));
        }
        match &repo {
            None => repo = Some(repo_url),
            Some(r) if *r != repo_url => return Err(Error::new("all applications must have the same repo configured")),
            _ => {}
        }
        let environment = match (&app.spec.source_hydrator, &app.spec.source) {
            (Some(h), _) => h.sync_source.target_branch.clone(),
            (None, Some(s)) => s.target_revision.clone(),
            _ => String::new(),
        };
        if environment.is_empty() {
            return Err(Error::new(format!(
                "application {ans}/{an} must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured"
            )));
        }
        let sha = if app.status.sync.status == "Synced" { app.status.sync.revision.clone() } else { String::new() };
        let entry = ApplicationsSelected {
            namespace: ans,
            name: an,
            phase: app_phase(&app).to_string(),
            sha,
            last_transition_time: app.status.health.last_transition_time.clone(),
            environment,
            cluster_name: cluster,
        };
        selected.push(Selected { app, entry });
    }
    let env_index =
        |b: &str| -> i64 { ps.spec.environments.iter().position(|e| e.branch == b).map(|i| i as i64).unwrap_or(-1) };
    selected.sort_by(|x, y| {
        env_index(&x.entry.environment)
            .cmp(&env_index(&y.entry.environment))
            .then_with(|| x.entry.namespace.as_bytes().cmp(y.entry.namespace.as_bytes()))
            .then_with(|| x.entry.name.as_bytes().cmp(y.entry.name.as_bytes()))
    });
    st.applications_selected = selected.iter().map(|s| s.entry.clone()).collect();
    // ACS-17
    let branches: Vec<String> =
        selected.iter().map(|s| s.entry.environment.clone()).collect::<BTreeSet<_>>().into_iter().collect();
    let scm = promoter_core::scmresolve::resolve(ctx, &ns, &ps.spec.git_repository_ref.name)
        .await
        .map_err(|e| Error::new(format!("failed to get branch heads: {}", e.message)))?;
    let heads = ctx
        .git()
        .branch_tips(ctx, &scm, &branches)
        .await
        .map_err(|e| e.prefix(format!("failed to get branch heads for {}", branches.join(", "))))?;
    // ACS-18
    let now = promoter_core::time::now();
    let mut keep = BTreeSet::new();
    for b in &branches {
        let Some(h) = heads.get(b) else {
            return Err(Error::new(format!(
                "failed to get branch heads for {}: branch {b} not found",
                branches.join(", ")
            )));
        };
        let apps: Vec<&Selected> = selected.iter().filter(|s| &s.entry.environment == b).collect();
        let n = apps.len();
        let (mut healthy, mut degraded, mut pending) = (0usize, 0usize, 0usize);
        for s in &apps {
            if &s.app.status.sync.revision != h {
                pending += 1;
            } else {
                match app_phase(&s.app) {
                    "success" => healthy += 1,
                    "failure" => degraded += 1,
                    _ => pending += 1,
                }
            }
        }
        let (mut phase, description) = if healthy == n {
            ("success", format!("{healthy}/{n} apps are healthy"))
        } else if degraded == n {
            ("failure", format!("{degraded}/{n} apps are degraded"))
        } else {
            (
                "pending",
                format!("Waiting for apps to be healthy ({healthy} healthy, {degraded} degraded, {pending} pending)"),
            )
        };
        // ACS-18.3 settling time
        let latest = apps
            .iter()
            .filter_map(|s| s.app.status.health.last_transition_time.as_deref().and_then(promoter_core::time::parse))
            .max();
        if let Some(t) = latest {
            let tp = t + CDuration::seconds(1) - CDuration::nanoseconds(1);
            let since = now - tp;
            let five = CDuration::seconds(5);
            if since < five {
                phase = "pending";
                let wait = (five - since).to_std().unwrap_or(Duration::ZERO);
                if !wait.is_zero() {
                    *max_wait = Some(max_wait.map(|m| m.max(wait)).unwrap_or(wait));
                }
            }
        }
        // ACS-20
        let url = render_url(a, b)?;
        // ACS-18.4
        let cname = common::child_name(&ARGOCD, &aname, b);
        let existing = common::get_child(ctx, &ns, &cname).await?;
        let spec = ChildSpec {
            branch: b.clone(),
            key: key.clone(),
            name: format!("{key}/{b}"),
            sha: h.clone(),
            phase: phase.to_string(),
            description,
            url,
            repo: ps.spec.git_repository_ref.name.clone(),
            publish_to: a.spec.publish_to.clone(),
        };
        let cs = common::write_child(ctx, &ARGOCD, a, &spec).await?;
        keep.insert(k8s::name_of(cs.meta()).to_string());
        children.push(cs);
        // ACS-18.5
        common::phase_event(ctx, a, &key, b, existing.as_ref().map(|c| c.spec.phase.as_str()), phase).await;
    }
    // ACS-19: orphans, then legacy (ACS-30).
    common::delete_orphans(ctx, &ARGOCD, a, &keep, &common::no_legacy).await?;
    let uid = a.meta().uid.clone().unwrap_or_default();
    let legacy = move |cs: &CommitStatus| {
        k8s::label(cs.meta(), LABEL_COMMIT_STATUS) == DEFAULT_KEY && k8s::is_controlled_by(cs.meta(), &uid)
    };
    common::delete_orphans(ctx, &NO_PARENT_LABEL, a, &keep, &legacy).await?;
    Ok(())
}

/// A pseudo gate kind whose parent label never matches, so `delete_orphans` only applies `legacy`.
const NO_PARENT_LABEL: common::GateKind = common::GateKind {
    kind: "ArgoCDCommitStatus",
    stem: "argo-cd",
    label_key: "promoter.argoproj.io/\u{0}no-such-label",
    manager: "promoter.argoproj.io/argocdcommitstatus-controller",
};

fn url_data_type() -> Arc<ObjType> {
    static T: OnceLock<Arc<ObjType>> = OnceLock::new();
    T.get_or_init(|| {
        ObjType::new(
            "argocd.URLTemplateData",
            vec![
                Field::new("ArgoCDCommitStatus", Type::Object(value::kind_type("ArgoCDCommitStatus").unwrap())),
                Field::new("Environment", Type::Str),
            ],
        )
    })
    .clone()
}

/// ACS-20.
fn render_url(a: &ArgoCDCommitStatus, b: &str) -> Result<String, Error> {
    let Some(u) = a.spec.url.as_ref().filter(|u| !u.template.is_empty()) else { return Ok(String::new()) };
    let mut m = BTreeMap::new();
    m.insert("ArgoCDCommitStatus".to_string(), value::object_from_resource(Some(a)));
    m.insert("Environment".to_string(), Value::Str(b.to_string()));
    let data = Value::object(&url_data_type(), m);
    let out = template::render("url", &u.template, &data, &u.options)?;
    common::check_url(&out)?;
    Ok(out)
}
