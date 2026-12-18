//! GitCommitStatus controller (git-commit-status.md).

use crate::common::{self, ChildSpec, GIT};
use async_trait::async_trait;
use kube::Resource;
use promoter_core::config::Section;
use promoter_core::expr::{self, Env, TypeEnv};
use promoter_core::k8s;
use promoter_core::names::go_quote;
use promoter_core::status;
use promoter_core::types::*;
use promoter_core::value::{Field, ObjType, Type, Value};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, OnceLock};

const ID: ControllerId = ControllerId::GitCommitStatus;

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(GitCommitStatusReconciler));
    // GCS-20
    common::watch_own::<GitCommitStatus>(ctx, ID, |c| &c.cache.git_commit_statuses);
    // GCS-21
    common::watch_promotion_strategies::<GitCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.git_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| match (o, n) {
            (Some(o), Some(n)) => {
                common::generation_changed(o, n)
                    || common::env_status_changed(o, n, |e| (e.active.hydrated.clone(), e.proposed.hydrated.clone()))
            }
            _ => true,
        },
    );
}

/// GCS-10: the `Commit` record type.
fn commit_type() -> Arc<ObjType> {
    static T: OnceLock<Arc<ObjType>> = OnceLock::new();
    T.get_or_init(|| {
        ObjType::new(
            "gitcommitstatus.Commit",
            vec![
                Field::new("SHA", Type::Str),
                Field::new("Subject", Type::Str),
                Field::new("Body", Type::Str),
                Field::new("Author", Type::Str),
                Field::new("Trailers", Type::map(Type::list(Type::Str))),
            ],
        )
    })
    .clone()
}

pub struct GitCommitStatusReconciler;

#[async_trait]
impl Reconciler for GitCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // GCS-1
        let Some(obj) = k8s::get_visible::<GitCommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        // C-17: the live requeue setting is needed; a missing ControllerConfiguration fails the evaluation.
        let rq = ctx.check_instance_id().and_then(|_| ctx.requeue_duration(Section::GitCommitStatus));
        let res = match &rq {
            Ok(_) => evaluate(&ctx, &obj, &mut st, &mut children).await,
            Err(e) => Err(e.clone()),
        };
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        // GCS-22
        Ok(common::requeue(rq?))
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    g: &GitCommitStatus,
    st: &mut GitCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
) -> Result<(), Error> {
    // GCS-2
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(g.meta());
    // GCS-3
    let ps = common::get_ps(ctx, ns, &g.spec.promotion_strategy_ref.name)?;
    // GCS-4
    let target = if g.spec.target.is_empty() { "active".to_string() } else { g.spec.target.clone() };
    let applicable = common::applicable_envs(&ps, &g.spec.key, true);
    let prev = g.status.environments.clone();
    let mut envs: Vec<GitCommitStatusEnvironmentStatus> = Vec::new();
    let mut keep = BTreeSet::new();
    let mut program = None;
    for env in applicable {
        let b = &env.branch;
        let r = evaluate_env(ctx, g, &ps, b, &target, &mut program).await;
        let (entry, cs) = match r {
            Ok(x) => x,
            Err(e) => {
                st.environments = envs;
                return Err(e);
            }
        };
        let phase = entry.phase.clone();
        envs.push(entry);
        keep.insert(k8s::name_of(cs.meta()).to_string());
        children.push(cs);
        // GCS-5.9
        let old = prev.iter().find(|x| &x.branch == b).map(|x| x.phase.as_str());
        common::phase_event(ctx, g, &g.spec.key, b, old, &phase).await;
    }
    st.environments = envs;
    // GCS-6
    common::delete_orphans(ctx, &GIT, g, &keep, &common::no_legacy).await?;
    Ok(())
}

async fn evaluate_env(
    ctx: &Arc<Context>,
    g: &GitCommitStatus,
    ps: &PromotionStrategy,
    b: &str,
    target: &str,
    program: &mut Option<Arc<expr::Program>>,
) -> Result<(GitCommitStatusEnvironmentStatus, CommitStatus), Error> {
    // GCS-5.1
    let Some(pe) = common::ps_env(ps, b) else {
        return Err(Error::new(format!("environment {} not found in PromotionStrategy status", go_quote(b))));
    };
    // GCS-5.2
    let proposed_sha = pe.proposed.hydrated.sha.clone();
    let active_sha = pe.active.hydrated.sha.clone();
    let side = if target == "proposed" { &pe.proposed.hydrated } else { &pe.active.hydrated };
    let target_sha = if target == "proposed" { proposed_sha.clone() } else { active_sha.clone() };
    // GCS-5.3
    if target_sha.is_empty() {
        return Err(Error::new(format!(
            "commit SHA not yet available for branch {} (target={target}): PromotionStrategy may not be fully reconciled",
            go_quote(b)
        )));
    }
    // GCS-5.4 / GCS-10 / GCS-12
    let trailers = promoter_core::trailers::parse_trailers(&side.body)
        .await
        .map_err(|e| e.prefix(format!("failed to parse trailers for branch {}", go_quote(b))))?;
    let mut fields = BTreeMap::new();
    fields.insert("SHA".to_string(), Value::Str(target_sha.clone()));
    fields.insert("Subject".to_string(), Value::Str(side.subject.clone()));
    fields.insert("Body".to_string(), Value::Str(side.body.clone()));
    fields.insert("Author".to_string(), Value::Str(side.author.clone()));
    fields.insert("Trailers".to_string(), Value::string_list_map(&trailers));
    let commit = Value::object(&commit_type(), fields);
    // GCS-5.5 / GCS-11
    let prog = match program {
        Some(p) => p.clone(),
        None => {
            let tenv = TypeEnv::new().with("Commit", Type::Object(commit_type()));
            let p = expr::compile(&g.spec.expression, Some(&tenv), Some(&Type::Bool)).map_err(|e| {
                e.prefix("failed to compile expression")
                    .prefix(format!("failed to evaluate expression for branch {}", go_quote(b)))
            })?;
            *program = Some(p.clone());
            p
        }
    };
    let v = prog.run(&Env::new().with("Commit", commit)).map_err(|e| {
        e.prefix("failed to run expression").prefix(format!("failed to evaluate expression for branch {}", go_quote(b)))
    })?;
    let result = match v {
        Value::Bool(x) => x,
        other => {
            return Err(Error::new(format!(
                "failed to evaluate expression for branch {}: expression must return a boolean, got {}",
                go_quote(b),
                other.go_type()
            )))
        }
    };
    // GCS-5.6
    let phase = if result { "success" } else { "failure" };
    // GCS-5.7
    let entry = GitCommitStatusEnvironmentStatus {
        branch: b.to_string(),
        proposed_hydrated_sha: proposed_sha.clone(),
        active_hydrated_sha: active_sha,
        targeted_sha: target_sha,
        phase: phase.to_string(),
        expression_result: Some(result),
    };
    // GCS-5.8
    let spec = ChildSpec {
        branch: b.to_string(),
        key: g.spec.key.clone(),
        name: format!("{}/{b}", g.spec.key),
        sha: proposed_sha,
        phase: phase.to_string(),
        description: g.spec.description.clone(),
        url: String::new(),
        repo: ps.spec.git_repository_ref.name.clone(),
        publish_to: g.spec.publish_to.clone(),
    };
    let cs = common::write_child(ctx, &GIT, g, &spec).await?;
    Ok((entry, cs))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn typed_expressions() {
        let tenv = TypeEnv::new().with("Commit", Type::Object(commit_type()));
        assert!(expr::compile("Commit.Author != \"\"", Some(&tenv), Some(&Type::Bool)).is_ok());
        assert!(expr::compile("Commit.Invalid", Some(&tenv), Some(&Type::Bool)).is_err());
        assert!(expr::compile("Commit.Invalid..Field", Some(&tenv), Some(&Type::Bool)).is_err());
        assert!(expr::compile("Commit.Subject", Some(&tenv), Some(&Type::Bool)).is_err());
        assert!(expr::compile("\"yes\" in Commit.Trailers[\"Approved\"]", Some(&tenv), Some(&Type::Bool)).is_ok());
        assert!(expr::compile("len(Commit.Trailers[\"Signed-off-by\"]) > 0", Some(&tenv), Some(&Type::Bool)).is_ok());
        let mut tr = BTreeMap::new();
        tr.insert("Approved".to_string(), vec!["yes".to_string()]);
        let mut f = BTreeMap::new();
        f.insert("Trailers".to_string(), Value::string_list_map(&tr));
        let c = Value::object(&commit_type(), f);
        let p = expr::compile(
            "\"yes\" in Commit.Trailers[\"Approved\"] && len(Commit.Trailers[\"X\"]) == 0",
            Some(&tenv),
            Some(&Type::Bool),
        )
        .unwrap();
        assert!(matches!(p.run(&Env::new().with("Commit", c)).unwrap(), Value::Bool(true)));
    }
}
