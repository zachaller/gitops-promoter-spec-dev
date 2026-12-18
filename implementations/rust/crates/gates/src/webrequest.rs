//! WebRequestCommitStatus controller (web-request-commit-status.md).

use crate::common::{self, ChildSpec, WEB_REQUEST};
use crate::wrhttp::{self, Request, Response};
use async_trait::async_trait;
use kube::Resource;
use promoter_core::duration::parse_go_duration;
use promoter_core::events::EventType;
use promoter_core::expr::{self, Env};
use promoter_core::k8s;
use promoter_core::names::go_quote;
use promoter_core::status;
use promoter_core::template;
use promoter_core::types::*;
use promoter_core::value::{self, Field, ObjType, Type, Value};
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, OnceLock};
use std::time::Duration;

const ID: ControllerId = ControllerId::WebRequestCommitStatus;

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(WebRequestCommitStatusReconciler));
    // WRCS-51
    common::watch_own::<WebRequestCommitStatus>(ctx, ID, |c| &c.cache.web_request_commit_statuses);
    // WRCS-52
    common::watch_promotion_strategies::<WebRequestCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.web_request_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| match (o, n) {
            (Some(o), Some(n)) => common::generation_changed(o, n) || o.status.environments != n.status.environments,
            _ => true,
        },
    );
}

pub struct WebRequestCommitStatusReconciler;

#[async_trait]
impl Reconciler for WebRequestCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // WRCS-1
        let Some(obj) = k8s::get_visible::<WebRequestCommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        let mut no_requeue = false;
        let res = evaluate(&ctx, &obj, &mut st, &mut children, &mut no_requeue).await;
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        if no_requeue {
            return Ok(None);
        }
        // WRCS-50
        let d = match (&obj.spec.mode.polling, &obj.spec.mode.trigger) {
            (Some(p), _) => dur_or(&p.interval, Duration::from_secs(60)),
            (None, Some(t)) => dur_or(&t.requeue_duration, Duration::from_secs(60)),
            _ => Duration::from_secs(60),
        };
        Ok(common::requeue(d))
    }
}

fn dur_or(s: &str, d: Duration) -> Duration {
    if s.is_empty() {
        return d;
    }
    match parse_go_duration(s) {
        Ok(ns) if ns >= 0 => Duration::from_nanos(ns as u64),
        _ => d,
    }
}

// ------------------------------------------------------------------------------------------- data

/// The data of WRCS-12 / WRCS-33 (+ the variables of WRCS-43).
#[derive(Clone)]
struct Data {
    branch: String,
    phase: String,
    ps: Value,
    wrcs: Value,
    ns_meta: Value,
    trigger_output: Option<serde_json::Value>,
    response_output: Option<serde_json::Value>,
    success_output: Option<serde_json::Value>,
    trigger_vars: Option<Value>,
    success_vars: Option<Value>,
    http_vars: Option<Value>,
}

fn nil_map() -> Value {
    Value::nil_map(Type::Any)
}

fn out_value(o: &Option<serde_json::Value>) -> Value {
    match o {
        Some(j) if !j.is_null() => value::from_json(j),
        _ => nil_map(),
    }
}

fn vars_value(v: &Option<Value>) -> Value {
    v.clone().unwrap_or_else(nil_map)
}

fn ns_meta_type() -> Arc<ObjType> {
    static T: OnceLock<Arc<ObjType>> = OnceLock::new();
    T.get_or_init(|| {
        ObjType::new(
            "webrequest.NamespaceMetadata",
            vec![Field::new("Labels", Type::map(Type::Str)), Field::new("Annotations", Type::map(Type::Str))],
        )
    })
    .clone()
}

fn data_type() -> Arc<ObjType> {
    static T: OnceLock<Arc<ObjType>> = OnceLock::new();
    T.get_or_init(|| {
        ObjType::new(
            "webrequest.TemplateData",
            vec![
                Field::new("Branch", Type::Str),
                Field::new("Phase", Type::Str),
                Field::new("PromotionStrategy", Type::Object(value::kind_type("PromotionStrategy").unwrap())),
                Field::new("WebRequestCommitStatus", Type::Object(value::kind_type("WebRequestCommitStatus").unwrap())),
                Field::new("NamespaceMetadata", Type::Object(ns_meta_type())),
                Field::new("TriggerOutput", Type::map(Type::Any)),
                Field::new("ResponseOutput", Type::map(Type::Any)),
                Field::new("SuccessOutput", Type::map(Type::Any)),
                Field::new("TriggerVariables", Type::map(Type::Any)),
                Field::new("SuccessVariables", Type::map(Type::Any)),
                Field::new("HTTPRequestVariables", Type::map(Type::Any)),
            ],
        )
    })
    .clone()
}

impl Data {
    /// WRCS-46 base environment.
    fn env(&self) -> Env {
        Env::new()
            .with("Branch", Value::Str(self.branch.clone()))
            .with("Phase", Value::Str(self.phase.clone()))
            .with("PromotionStrategy", self.ps.clone())
            .with("WebRequestCommitStatus", self.wrcs.clone())
            .with("NamespaceMetadata", self.ns_meta.clone())
            .with("TriggerOutput", out_value(&self.trigger_output))
            .with("ResponseOutput", out_value(&self.response_output))
            .with("SuccessOutput", out_value(&self.success_output))
    }

    /// Template data root (WRCS-20, WRCS-43).
    fn template_value(&self) -> Value {
        let mut m = BTreeMap::new();
        m.insert("Branch".to_string(), Value::Str(self.branch.clone()));
        m.insert("Phase".to_string(), Value::Str(self.phase.clone()));
        m.insert("PromotionStrategy".to_string(), self.ps.clone());
        m.insert("WebRequestCommitStatus".to_string(), self.wrcs.clone());
        m.insert("NamespaceMetadata".to_string(), self.ns_meta.clone());
        m.insert("TriggerOutput".to_string(), out_value(&self.trigger_output));
        m.insert("ResponseOutput".to_string(), out_value(&self.response_output));
        m.insert("SuccessOutput".to_string(), out_value(&self.success_output));
        m.insert("TriggerVariables".to_string(), vars_value(&self.trigger_vars));
        m.insert("SuccessVariables".to_string(), vars_value(&self.success_vars));
        m.insert("HTTPRequestVariables".to_string(), vars_value(&self.http_vars));
        Value::object(&data_type(), m)
    }
}

// ------------------------------------------------------------------------------------- expressions

fn run_expr(src: &str, env: &Env, what: &str) -> Result<Value, Error> {
    let p =
        expr::compile_cached(src, None, None).map_err(|e| e.prefix(format!("failed to compile {what} expression")))?;
    p.run(env).map_err(|e| e.prefix(format!("failed to evaluate {what} expression")))
}

fn expect_map(v: Value, what: &str) -> Result<Value, Error> {
    match &v {
        Value::Map(m) if !m.nil => Ok(v),
        other => Err(Error::new(format!("{what} expression must return a map/object, got {}", map_type_name(other)))),
    }
}

fn map_type_name(v: &Value) -> String {
    match v {
        Value::Map(m) if m.nil => "<nil>".into(),
        other => other.go_type(),
    }
}

fn to_json_map(v: &Value) -> serde_json::Value {
    v.to_json()
}

/// WRCS-45 phase strings.
fn parse_phase(v: Option<&Value>, default: &str, what: &str) -> Result<String, Error> {
    match v {
        None | Some(Value::Nil) | Some(Value::Missing) => Ok(default.to_string()),
        Some(Value::Str(s)) if s.is_empty() => Ok(default.to_string()),
        Some(Value::Str(s)) => match s.as_str() {
            "success" | "pending" | "failure" => Ok(s.clone()),
            other => Err(Error::new(format!(
                "{what}unrecognized phase {}, must be one of: success, pending, failure",
                go_quote(other)
            ))),
        },
        Some(other) => Err(Error::new(format!("{what}phase must be a string, got {}", other.go_type()))),
    }
}

/// The success result: a default phase and per-branch phases.
#[derive(Clone, Debug, Default)]
struct Verdict {
    default: String,
    per_branch: Vec<(String, String)>,
}

/// WRCS-45.2: reads the success expression's result.
fn read_verdict(v: &Value, ps_context: bool) -> Result<Verdict, Error> {
    match v {
        Value::Bool(b) => Ok(Verdict { default: if *b { "success" } else { "pending" }.into(), per_branch: vec![] }),
        Value::Map(m) if !m.nil => {
            if !ps_context {
                for k in ["defaultPhase", "environments"] {
                    if m.entries.contains_key(k) {
                        return Err(Error::new(format!(
                            "validation expression object must be {{ phase }} in environments context, got key {}, which is only supported with mode.context: promotionstrategy",
                            go_quote(k)
                        )));
                    }
                }
                let p = parse_phase(m.entries.get("phase"), "pending", "validation expression: ")?;
                return Ok(Verdict { default: p, per_branch: vec![] });
            }
            let default =
                parse_phase(m.entries.get("defaultPhase"), "pending", "validation expression defaultPhase: ")?;
            let mut per = Vec::new();
            match m.entries.get("environments") {
                None | Some(Value::Nil) | Some(Value::Missing) => {}
                Some(Value::List(l)) => {
                    let mut seen = BTreeSet::new();
                    for (i, item) in l.items.iter().enumerate() {
                        let pre = format!("validation expression environments[{i}]: ");
                        let Value::Map(im) = item else {
                            return Err(Error::new(format!("{pre}must be an object, got {}", item.go_type())));
                        };
                        let branch = match im.entries.get("branch") {
                            None | Some(Value::Nil) | Some(Value::Missing) => {
                                return Err(Error::new(format!("{pre}branch is required")))
                            }
                            Some(Value::Str(s)) if s.is_empty() => {
                                return Err(Error::new(format!("{pre}branch is required")))
                            }
                            Some(Value::Str(s)) => s.clone(),
                            Some(other) => {
                                return Err(Error::new(format!(
                                    "{pre}branch must be a string, got {}",
                                    other.go_type()
                                )))
                            }
                        };
                        let phase = parse_phase(im.entries.get("phase"), &default, &pre)?;
                        if !seen.insert(branch.clone()) {
                            return Err(Error::new(format!("{pre}duplicate branch {}", go_quote(&branch))));
                        }
                        per.push((branch, phase));
                    }
                }
                Some(other) => {
                    return Err(Error::new(format!(
                        "validation expression environments must be a list, got {}",
                        other.go_type()
                    )))
                }
            }
            Ok(Verdict { default, per_branch: per })
        }
        other => Err(Error::new(format!(
            "validation expression must return a boolean or an object, got {}",
            map_type_name(other)
        ))),
    }
}

/// The outcome of WRCS-41/42 (+ WRCS-40's trigger output).
struct Outcome2 {
    verdict: Verdict,
    last_request: Option<LastRequest>,
    trigger_output: Option<serde_json::Value>,
    response_output: Option<serde_json::Value>,
    success_output: Option<serde_json::Value>,
    trigger_vars: Option<Value>,
    success_vars: Option<Value>,
}

/// WRCS-45: success evaluation with `D` plus `Response`.
fn eval_success(
    w: &WebRequestCommitStatus,
    d: &Data,
    response: Value,
    ps_context: bool,
) -> Result<(Verdict, Option<serde_json::Value>, Option<Value>), Error> {
    let mut env = d.env().with("Response", response);
    let mut svars = None;
    if let Some(v) = w.spec.success.when.variables.as_ref().filter(|v| !v.expression.is_empty()) {
        let r = expect_map(run_expr(&v.expression, &env, "success.when.variables")?, "when.variables")?;
        env.set("Variables", r.clone());
        svars = Some(r);
    }
    let r = run_expr(&w.spec.success.when.expression, &env, "success.when")?;
    let verdict = read_verdict(&r, ps_context)?;
    let mut sout = None;
    if let Some(o) = w.spec.success.when.output.as_ref().filter(|o| !o.expression.is_empty()) {
        let r = expect_map(run_expr(&o.expression, &env, "success.when.output")?, "when.output")?;
        sout = Some(to_json_map(&r));
    }
    Ok((verdict, sout, svars))
}

/// WRCS-13 / WRCS-32: the success variables on a skipped success (errors give nil).
fn skip_success_vars(w: &WebRequestCommitStatus, d: &Data) -> Option<Value> {
    let v = w.spec.success.when.variables.as_ref().filter(|v| !v.expression.is_empty())?;
    let env = d.env().with("Response", Value::Nil);
    run_expr(&v.expression, &env, "success.when.variables").ok().and_then(|r| expect_map(r, "when.variables").ok())
}

/// WRCS-43: renders the request.
fn render_request(w: &WebRequestCommitStatus, d: &Data) -> Result<Request, Error> {
    let data = d.template_value();
    let hr = &w.spec.http_request;
    let method = if !hr.method_template.is_empty() {
        template::render("methodTemplate", &hr.method_template, &data, &[])
            .map_err(|e| e.prefix("failed to render methodTemplate"))?
            .trim()
            .to_uppercase()
    } else {
        hr.method.clone()
    };
    if !["GET", "POST", "PUT", "PATCH", "DELETE"].contains(&method.as_str()) {
        return Err(Error::new(format!(
            "invalid HTTP method {} (must be one of GET, POST, PUT, PATCH, DELETE)",
            go_quote(&method)
        )));
    }
    let url = template::render("urlTemplate", &hr.url_template, &data, &[])
        .map_err(|e| e.prefix("failed to render urlTemplate"))?;
    let body = if hr.body_template.is_empty() {
        None
    } else {
        Some(
            template::render("bodyTemplate", &hr.body_template, &data, &[])
                .map_err(|e| e.prefix("failed to render bodyTemplate"))?,
        )
    };
    let mut headers = BTreeMap::new();
    for (k, v) in &hr.header_templates {
        let r = template::render("headerTemplates", v, &data, &[])
            .map_err(|e| e.prefix(format!("failed to render header {}", go_quote(k))))?;
        headers.insert(k.clone(), r);
    }
    Ok(Request { method, url, body, headers })
}

/// WRCS-40, WRCS-41, WRCS-42 for one data set.
async fn decide_and_run(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    d: &Data,
    prev_last_request: Option<&LastRequest>,
    prev_response_output: Option<&serde_json::Value>,
    ps_context: bool,
) -> Result<Outcome2, Error> {
    let now = promoter_core::time::now();
    // WRCS-40
    let (fire, trigger_output, trigger_vars) = if let Some(p) = &w.spec.mode.polling {
        let interval = dur_or(&p.interval, Duration::from_secs(60));
        let recent = prev_last_request
            .and_then(|l| l.time.as_deref())
            .and_then(promoter_core::time::parse)
            .map(|t| (now - t).to_std().map(|e| e < interval).unwrap_or(true))
            .unwrap_or(false);
        (!recent, None, None)
    } else if let Some(t) = &w.spec.mode.trigger {
        let mut env = d.env();
        let mut tvars = None;
        if let Some(v) = t.when.variables.as_ref().filter(|v| !v.expression.is_empty()) {
            let r = expect_map(run_expr(&v.expression, &env, "trigger when.variables")?, "when.variables")?;
            env.set("Variables", r.clone());
            tvars = Some(r);
        }
        let fire = match run_expr(&t.when.expression, &env, "trigger when")? {
            Value::Bool(b) => b,
            other => {
                return Err(Error::new(format!("when.expression must return a boolean, got {}", map_type_name(&other))))
            }
        };
        let mut tout = None;
        if let Some(o) = t.when.output.as_ref().filter(|o| !o.expression.is_empty()) {
            let r = expect_map(run_expr(&o.expression, &env, "trigger when.output")?, "when.output")?;
            tout = Some(to_json_map(&r));
        }
        (fire, tout, tvars)
    } else {
        (true, None, None)
    };
    if !fire {
        // WRCS-42
        let (verdict, sout, svars) = eval_success(w, d, Value::Nil, ps_context)?;
        return Ok(Outcome2 {
            verdict,
            last_request: prev_last_request.cloned(),
            trigger_output,
            response_output: prev_response_output.cloned(),
            success_output: sout,
            trigger_vars,
            success_vars: svars,
        });
    }
    // WRCS-41.1
    let mut d2 = d.clone();
    d2.trigger_vars = trigger_vars.clone();
    if let Some(v) = w.spec.http_request.http_request_variables.as_ref().filter(|v| !v.expression.is_empty()) {
        let env = d
            .env()
            .with("TriggerVariables", vars_value(&trigger_vars))
            .func("urlValuesEncode", Arc::new(wrhttp::url_values_encode));
        let r = expect_map(run_expr(&v.expression, &env, "httpRequestVariables")?, "httpRequestVariables")?;
        d2.http_vars = Some(r);
    }
    // WRCS-41.2
    let req = render_request(w, &d2)?;
    // WRCS-41.3
    let resp: Response = match wrhttp::execute(ctx, w, ps, &req).await {
        Ok(r) => r,
        Err(e) => {
            ctx.events
                .emit(
                    w,
                    EventType::Warning,
                    "WebRequestFailed",
                    &format!("HTTP request for commit status {} failed: {e}", go_quote(&w.spec.key)),
                )
                .await;
            return Err(Error::new(format!("HTTP request failed: {e}")));
        }
    };
    let rv = resp.to_value();
    // WRCS-41.4
    let mut d3 = d.clone();
    let mut response_output = None;
    if let Some(r) = w.spec.mode.trigger.as_ref().and_then(|t| t.response.as_ref()) {
        let env = Env::new().with("Response", rv.clone());
        let out = expect_map(run_expr(&r.output.expression, &env, "response.output")?, "response.output")?;
        let j = to_json_map(&out);
        d3.response_output = Some(j.clone());
        response_output = Some(j);
    }
    // WRCS-41.5
    let (verdict, sout, svars) = eval_success(w, &d3, rv, ps_context)?;
    // WRCS-41.6
    let last_request = LastRequest {
        method: req.method.clone(),
        url: req.url.clone(),
        time: Some(promoter_core::time::format_k8s(promoter_core::time::now())),
        response_status_code: Some(resp.status as i64),
    };
    Ok(Outcome2 {
        verdict,
        last_request: Some(last_request),
        trigger_output,
        response_output,
        success_output: sout,
        trigger_vars,
        success_vars: svars,
    })
}

/// WRCS-20: writes the child CommitStatus for `b`.
async fn write_cs(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    b: &str,
    sha: &str,
    phase: &str,
    d: &Data,
) -> Result<CommitStatus, Error> {
    let mut d = d.clone();
    d.http_vars = None;
    let data = d.template_value();
    let description = if w.spec.description_template.is_empty() {
        String::new()
    } else {
        template::render("descriptionTemplate", &w.spec.description_template, &data, &[])
            .map_err(|e| e.prefix("failed to render descriptionTemplate"))?
    };
    let url = if w.spec.url_template.is_empty() {
        String::new()
    } else {
        template::render("urlTemplate", &w.spec.url_template, &data, &[])
            .map_err(|e| e.prefix("failed to render urlTemplate"))?
    };
    let spec = ChildSpec {
        branch: b.to_string(),
        key: w.spec.key.clone(),
        name: format!("{}/{b}", w.spec.key),
        sha: sha.to_string(),
        phase: phase.to_string(),
        description,
        url,
        repo: ps.spec.git_repository_ref.name.clone(),
        publish_to: w.spec.publish_to.clone(),
    };
    common::write_child(ctx, &WEB_REQUEST, w, &spec).await
}

// -------------------------------------------------------------------------------------- evaluation

fn phases_of(st: &WebRequestCommitStatusStatus) -> Vec<(String, String)> {
    let mut v: Vec<(String, String)> = Vec::new();
    let mut put = |b: &str, p: &str| {
        if let Some(e) = v.iter_mut().find(|(x, _)| x == b) {
            e.1 = p.to_string();
        } else {
            v.push((b.to_string(), p.to_string()));
        }
    };
    for e in &st.environments {
        put(&e.branch, &e.phase);
    }
    if let Some(c) = &st.promotion_strategy_context {
        for e in &c.phase_per_branch {
            put(&e.branch, &e.phase);
        }
    }
    v
}

async fn evaluate(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    st: &mut WebRequestCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
    no_requeue: &mut bool,
) -> Result<(), Error> {
    // WRCS-2
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(w.meta()).to_string();
    // WRCS-3
    let ps = common::get_ps(ctx, &ns, &w.spec.promotion_strategy_ref.name)?;
    // WRCS-4
    let cc = ctx.config()?;
    let ns_meta = if cc.spec.web_request_commit_status.namespace_metadata == "Disabled" {
        let mut m = BTreeMap::new();
        m.insert("Labels".to_string(), Value::string_map(&BTreeMap::new()));
        m.insert("Annotations".to_string(), Value::string_map(&BTreeMap::new()));
        Value::object(&ns_meta_type(), m)
    } else {
        let api: kube::Api<Namespace> = k8s::api_for(ctx, "");
        let n = api
            .get(&ns)
            .await
            .map_err(|e| Error::from(e).prefix(format!("failed to get namespace {}", go_quote(&ns))))?;
        let mut m = BTreeMap::new();
        m.insert("Labels".to_string(), Value::string_map(&n.metadata.labels.clone().unwrap_or_default()));
        m.insert("Annotations".to_string(), Value::string_map(&n.metadata.annotations.clone().unwrap_or_default()));
        Value::object(&ns_meta_type(), m)
    };
    // WRCS-5
    let prev_phases = phases_of(&w.status);
    let base = Data {
        branch: String::new(),
        phase: String::new(),
        ps: value::object_from_resource(Some(ps.as_ref())),
        wrcs: value::object_from_resource(Some(w)),
        ns_meta,
        trigger_output: None,
        response_output: None,
        success_output: None,
        trigger_vars: None,
        success_vars: None,
        http_vars: None,
    };
    // WRCS-6
    let mut keep = BTreeSet::new();
    if w.spec.mode.context == "promotionstrategy" {
        ps_context(ctx, w, &ps, &base, st, children, no_requeue).await?;
    } else {
        env_context(ctx, w, &ps, &base, st, children).await?;
    }
    for c in children.iter() {
        keep.insert(k8s::name_of(c.meta()).to_string());
    }
    // WRCS-7
    for (b, p) in phases_of(st) {
        let old = prev_phases.iter().find(|(x, _)| *x == b).map(|(_, p)| p.as_str());
        common::phase_event(ctx, w, &w.spec.key, &b, old, &p).await;
    }
    common::delete_orphans(ctx, &WEB_REQUEST, w, &keep, &common::no_legacy).await?;
    Ok(())
}

fn report_on(w: &WebRequestCommitStatus) -> &str {
    if w.spec.report_on.is_empty() {
        "proposed"
    } else {
        &w.spec.report_on
    }
}

/// WRCS-10 checks: the applicable branches with their `currentSha`.
fn applicable_shas(w: &WebRequestCommitStatus, ps: &PromotionStrategy) -> Result<Vec<(String, String)>, Error> {
    let r = report_on(w);
    let mut v = Vec::new();
    for e in common::applicable_envs(ps, &w.spec.key, r == "proposed") {
        let b = &e.branch;
        let Some(pe) = common::ps_env(ps, b) else {
            return Err(Error::new(format!("environment {} not found in PromotionStrategy status", go_quote(b))));
        };
        let sha = if r == "active" { &pe.active.hydrated.sha } else { &pe.proposed.hydrated.sha };
        if sha.is_empty() {
            return Err(Error::new(format!(
                "no SHA available for environment {} (reportOn: {})",
                go_quote(b),
                go_quote(r)
            )));
        }
        v.push((b.clone(), sha.clone()));
    }
    Ok(v)
}

/// WRCS-10 .. WRCS-15.
async fn env_context(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    base: &Data,
    st: &mut WebRequestCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
) -> Result<(), Error> {
    let shas = applicable_shas(w, ps)?;
    // WRCS-11
    st.promotion_strategy_context = None;
    let prev_envs = w.status.environments.clone();
    let mut out: Vec<WebRequestEnvironmentStatus> = Vec::new();
    for (i, (b, sha)) in shas.iter().enumerate() {
        let prev = prev_envs.iter().find(|e| &e.branch == b);
        match env_one(ctx, w, ps, base, b, sha, prev).await {
            Ok((entry, cs)) => {
                out.push(entry);
                children.push(cs);
            }
            Err(e) => {
                // WRCS-15
                for (b2, _) in &shas[i..] {
                    if let Some(p) = prev_envs.iter().find(|e| &e.branch == b2) {
                        out.push(p.clone());
                    }
                }
                st.environments = out;
                return Err(e);
            }
        }
    }
    st.environments = out;
    Ok(())
}

/// WRCS-12 .. WRCS-14 for one environment.
async fn env_one(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    base: &Data,
    b: &str,
    sha: &str,
    prev: Option<&WebRequestEnvironmentStatus>,
) -> Result<(WebRequestEnvironmentStatus, CommitStatus), Error> {
    // WRCS-12
    let mut d = base.clone();
    d.branch = b.to_string();
    d.phase = prev.map(|p| p.phase.clone()).unwrap_or_default();
    d.trigger_output = prev.and_then(|p| p.trigger_output.clone());
    d.response_output = prev.and_then(|p| p.response_output.clone());
    d.success_output = prev.and_then(|p| p.success_output.clone());
    // WRCS-13
    if let Some(p) = prev {
        if w.spec.mode.polling.is_some()
            && report_on(w) == "proposed"
            && p.phase == "success"
            && p.last_successful_sha == sha
        {
            d.success_vars = skip_success_vars(w, &d);
            let cs = write_cs(ctx, w, ps, b, sha, "success", &d).await?;
            return Ok((p.clone(), cs));
        }
    }
    // WRCS-14
    let o = decide_and_run(
        ctx,
        w,
        ps,
        &d,
        prev.and_then(|p| p.last_request.as_ref()),
        prev.and_then(|p| p.response_output.as_ref()),
        false,
    )
    .await?;
    let phase = o.verdict.default.clone();
    let last_successful_sha = if phase == "success" {
        sha.to_string()
    } else {
        prev.map(|p| p.last_successful_sha.clone()).unwrap_or_default()
    };
    let entry = WebRequestEnvironmentStatus {
        branch: b.to_string(),
        reported_sha: sha.to_string(),
        last_successful_sha,
        phase: phase.clone(),
        last_request: o.last_request.clone(),
        trigger_output: o.trigger_output.clone(),
        response_output: o.response_output.clone(),
        success_output: o.success_output.clone(),
    };
    let mut d2 = d.clone();
    d2.phase = phase.clone();
    if o.trigger_output.is_some() {
        d2.trigger_output = o.trigger_output.clone();
    }
    if o.response_output.is_some() {
        d2.response_output = o.response_output.clone();
    }
    if o.success_output.is_some() {
        d2.success_output = o.success_output.clone();
    }
    d2.trigger_vars = o.trigger_vars.clone();
    d2.success_vars = o.success_vars.clone();
    let cs = write_cs(ctx, w, ps, b, sha, &phase, &d2).await?;
    Ok((entry, cs))
}

/// The aggregate phase of WRCS-33.
fn aggregate(l: &[BranchPhase]) -> String {
    if l.iter().any(|p| p.phase == "failure") {
        "failure".into()
    } else if !l.is_empty() && l.iter().all(|p| p.phase == "success") {
        "success".into()
    } else {
        "pending".into()
    }
}

/// WRCS-30 .. WRCS-34.
async fn ps_context(
    ctx: &Arc<Context>,
    w: &WebRequestCommitStatus,
    ps: &PromotionStrategy,
    base: &Data,
    st: &mut WebRequestCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
    no_requeue: &mut bool,
) -> Result<(), Error> {
    // WRCS-30
    if common::applicable_envs(ps, &w.spec.key, report_on(w) == "proposed").is_empty() {
        st.environments = vec![];
        st.promotion_strategy_context = None;
        *no_requeue = true;
        return Ok(());
    }
    // WRCS-31
    let shas = applicable_shas(w, ps)?;
    let prev = w.status.promotion_strategy_context.clone();
    // WRCS-32
    if let Some(p) = &prev {
        let skip = w.spec.mode.polling.is_some()
            && report_on(w) == "proposed"
            && !p.last_successful_shas.is_empty()
            && shas.iter().all(|(b, sha)| {
                p.phase_per_branch.iter().any(|x| &x.branch == b && x.phase == "success")
                    && p.last_successful_shas.iter().any(|x| &x.branch == b && &x.last_successful_sha == sha)
            });
        if skip {
            let mut d = base.clone();
            d.phase = "success".into();
            d.trigger_output = p.trigger_output.clone();
            d.response_output = p.response_output.clone();
            d.success_output = p.success_output.clone();
            d.success_vars = skip_success_vars(w, &d);
            for (b, sha) in &shas {
                let mut db = d.clone();
                db.branch = b.clone();
                let cs = write_cs(ctx, w, ps, b, sha, "success", &db).await?;
                children.push(cs);
            }
            st.environments = vec![];
            return Ok(());
        }
    }
    // WRCS-33
    let mut d = base.clone();
    d.phase = prev.as_ref().map(|p| aggregate(&p.phase_per_branch)).unwrap_or_default();
    d.trigger_output = prev.as_ref().and_then(|p| p.trigger_output.clone());
    d.response_output = prev.as_ref().and_then(|p| p.response_output.clone());
    d.success_output = prev.as_ref().and_then(|p| p.success_output.clone());
    let o = decide_and_run(
        ctx,
        w,
        ps,
        &d,
        prev.as_ref().and_then(|p| p.last_request.as_ref()),
        prev.as_ref().and_then(|p| p.response_output.as_ref()),
        true,
    )
    .await?;
    // WRCS-34
    let phase_of = |b: &str| -> String {
        o.verdict
            .per_branch
            .iter()
            .find(|(x, _)| x == b)
            .map(|(_, p)| p.clone())
            .unwrap_or_else(|| o.verdict.default.clone())
    };
    let mut ppb: Vec<BranchPhase> =
        shas.iter().map(|(b, _)| BranchPhase { branch: b.clone(), phase: phase_of(b) }).collect();
    ppb.sort_by(|a, b| a.branch.cmp(&b.branch));
    let mut lss: BTreeMap<String, String> = prev
        .as_ref()
        .map(|p| p.last_successful_shas.iter().map(|x| (x.branch.clone(), x.last_successful_sha.clone())).collect())
        .unwrap_or_default();
    for (b, sha) in &shas {
        if phase_of(b) == "success" {
            lss.insert(b.clone(), sha.clone());
        }
    }
    let new_ctx = PromotionStrategyContextStatus {
        phase_per_branch: ppb,
        last_request: o.last_request.clone(),
        trigger_output: o.trigger_output.clone(),
        response_output: o.response_output.clone(),
        success_output: o.success_output.clone(),
        last_successful_shas: lss
            .into_iter()
            .map(|(branch, last_successful_sha)| BranchSha { branch, last_successful_sha })
            .collect(),
    };
    st.environments = vec![];
    let mut d2 = d.clone();
    if o.trigger_output.is_some() {
        d2.trigger_output = o.trigger_output.clone();
    }
    if o.response_output.is_some() {
        d2.response_output = o.response_output.clone();
    }
    if o.success_output.is_some() {
        d2.success_output = o.success_output.clone();
    }
    d2.trigger_vars = o.trigger_vars.clone();
    d2.success_vars = o.success_vars.clone();
    let mut written = Vec::new();
    for (b, sha) in &shas {
        let p = phase_of(b);
        let mut db = d2.clone();
        db.branch = b.clone();
        db.phase = p.clone();
        let cs = write_cs(ctx, w, ps, b, sha, &p, &db).await?;
        written.push(cs);
    }
    st.promotion_strategy_context = Some(new_ctx);
    children.extend(written);
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn base() -> Data {
        Data {
            branch: "env/dev".into(),
            phase: String::new(),
            ps: value::object_from_json(
                "PromotionStrategy",
                Some(
                    &serde_json::json!({"metadata": {"name": "ps"}, "status": {"environments": [{"branch": "env/dev", "proposed": {"hydrated": {"sha": "abc"}}, "active": {}}]}}),
                ),
            ),
            wrcs: value::object_from_json(
                "WebRequestCommitStatus",
                Some(&serde_json::json!({"metadata": {"name": "w"}})),
            ),
            ns_meta: Value::object(&ns_meta_type(), BTreeMap::new()),
            trigger_output: None,
            response_output: None,
            success_output: None,
            trigger_vars: None,
            success_vars: None,
            http_vars: None,
        }
    }

    #[test]
    fn suite_expressions() {
        let d = base();
        let env = d.env().with("Response", Value::Nil);
        let r = run_expr(
            "Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == \"success\"",
            &env,
            "x",
        )
        .unwrap();
        assert!(matches!(r, Value::Bool(false)));
        let r = run_expr("find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput[\"trackedSha\"] ?? \"\")", &env, "x").unwrap();
        assert!(matches!(r, Value::Bool(true)));
        let r = run_expr("Response != nil ? (Response.StatusCode == 200 && float(now().Unix()) < Response.Body.validUntilUnix) : (ResponseOutput != nil && float(now().Unix()) < ResponseOutput[\"validUntilUnix\"])", &env, "x").unwrap();
        assert!(matches!(r, Value::Bool(false)));
        let r = run_expr("Response == nil ? { phase: Phase } : (Response.StatusCode >= 500 ? { phase: \"failure\" } : { phase: Response.StatusCode == 200 ? \"success\" : \"pending\" })", &env, "x").unwrap();
        assert_eq!(read_verdict(&r, false).unwrap().default, "pending");
        let resp = Response {
            status: 200,
            body: value::from_json(&serde_json::json!({"approved": true})),
            headers: BTreeMap::new(),
        };
        let env = d.env().with("Response", resp.to_value());
        let r = run_expr(
            "Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == \"success\"",
            &env,
            "x",
        )
        .unwrap();
        assert!(matches!(r, Value::Bool(true)));
        // templates on nil maps
        let out =
            template::render("t", "Run: {{ index .TriggerVariables \"runId\" }}", &d.template_value(), &[]).unwrap();
        assert_eq!(out, "Run: <no value>");
        let out = template::render("t", "Checking {{ .Branch }} ({{ .Phase }})", &d.template_value(), &[]).unwrap();
        assert_eq!(out, "Checking env/dev ()");
    }

    #[test]
    fn verdicts() {
        let m = |j: serde_json::Value| value::from_json(&j);
        assert!(read_verdict(&m(serde_json::json!({"defaultPhase": "success"})), false)
            .unwrap_err()
            .message
            .contains("got key \"defaultPhase\""));
        let v = read_verdict(&m(serde_json::json!({"defaultPhase": "failure", "environments": [{"branch": "a", "phase": "success"}, {"branch": "b"}]})), true).unwrap();
        assert_eq!(v.default, "failure");
        assert_eq!(
            v.per_branch,
            vec![("a".to_string(), "success".to_string()), ("b".to_string(), "failure".to_string())]
        );
        assert!(read_verdict(&m(serde_json::json!({"environments": [{"phase": "success"}]})), true)
            .unwrap_err()
            .message
            .contains("validation expression environments[0]: branch is required"));
        assert!(read_verdict(&m(serde_json::json!({"phase": "bogus"})), false)
            .unwrap_err()
            .message
            .contains("unrecognized phase \"bogus\", must be one of: success, pending, failure"));
        assert!(read_verdict(&m(serde_json::json!({"environments": [{"branch": "a"}, {"branch": "a"}]})), true)
            .unwrap_err()
            .message
            .contains("duplicate branch \"a\""));
    }
}
