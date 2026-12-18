# Rust implementation: architecture

A cargo workspace with one binary (`promoter`), built on kube-rs, tokio, hyper and reqwest. Requirements:
`../../specs/` (start with `README.md` and `common.md`); rule IDs (C-*, PR-*, CTP-*, ...) are quoted in comments
next to the code that implements them. Design choices and spec ambiguities: `DESIGN.md`.

## Layout (cargo workspace, one binary)

| Crate (dir) | Contents |
| --- | --- |
| `crates/core` (`promoter-core`) | everything shared: k8s access, caches, work queues, Context, typed CRD models, common.md helpers, status/Ready/Events, SCM resolution (C-80..C-84), git/SCM **service traits**, template language, expression language, value model |
| `crates/promoter` (bin `promoter`) | `main.rs` (process: C-1..C-17, C-28, signals), `base/` controllers: ControllerConfiguration, ScmProvider, ClusterScmProvider, GitRepository |
| `crates/gitscm` (`promoter-gitscm`) | git.md + scm.md + scm-*.md: implements `GitService`/`GitRepo`/`ScmService`/`ScmClient` |
| `crates/promotion` (`promoter-promotion`) | PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, RestoreActiveCommit |
| `crates/pullrequest` (`promoter-pullrequest`) | PullRequest controller, CommitStatus controller (commit-status.md Part 1), webhook receiver |
| `crates/gates` (`promoter-gates`) | ArgoCD (incl. remote clusters C-70..C-72), Git, WebRequest, Scheduled, Timed, DependentsSuccessful gates (+ shared gate conventions, commit-status.md Part 2, as a module inside this crate) |

Crates other than `promoter-core` depend only on `promoter-core` (never on each other); the promotion, pull-request
and gate crates reach git and the SCMs only through the traits in `core/src/services.rs`, which `promoter-gitscm`
implements.

Main files:

- `crates/gitscm/src/`: `lib.rs` (`install(ctx)`), `git.rs` (`GitServiceImpl`),
  `scm/mod.rs` (`ScmServiceImpl`, dispatch), `scm/github.rs`, `gitlab.rs`, `bitbucket_cloud.rs`,
  `bitbucket_datacenter.rs`, `gitea.rs` (gitea + forgejo), `azuredevops.rs`, `fake.rs`, and git helpers.
- `crates/promotion/src/`: `lib.rs` (`register(ctx)`), `promotionstrategy.rs`, `changetransferpolicy.rs`,
  `ctphistory.rs`, `restoreactivecommit.rs`.
- `crates/pullrequest/src/`: `lib.rs` (`register(ctx)`), `pullrequest.rs`, `commitstatus.rs`,
  `webhook.rs` (`pub async fn serve(ctx: Arc<Context>, listener: tokio::net::TcpListener)` ).
- `crates/gates/src/`: `lib.rs` (`register(ctx)`), `argocd.rs`, `gitgate.rs`, `webrequest.rs`,
  `scheduled.rs`, `timed.rs`, `dependents.rs`, `common.rs` (GATE-* helpers), `remote.rs` (C-70..C-72).

The process (`crates/promoter/src/main.rs`) calls, in order: `promoter_gitscm::install`, base controllers,
`promoter_promotion::register`, `promoter_pullrequest::register`, `promoter_gates::register`, then starts all
caches, waits for them to sync, starts all work queues, binds the webhook listener and spawns
`promoter_pullrequest::webhook::serve`. **`register` must only register controllers and watch handlers; do not
spawn tasks that read the caches before they are synced** (spawn background tasks from inside your first
evaluation, or wait with `ctx.cache.wait_synced().await` inside the spawned task).

## Core API (crate `promoter_core`)

### Context (`ctx.rs`) — `Arc<Context>` is passed to every reconcile
- `ctx.client: kube::Client`, `ctx.controller_namespace`, `ctx.instance_id: Option<String>` (start-up C-20),
  `ctx.startup` (C-13 start-up settings: `namespace_scope`, `cluster_scm_provider_enabled`,
  `watch_local_applications`, `spec`), `ctx.cache`, `ctx.events`, `ctx.ca_pem`, `ctx.shutdown` (CancellationToken).
- `ctx.check_instance_id()?` — rule C-25; call it first in every evaluation (after the "object gone" check).
- `ctx.config()?` — current CC (live settings, C-11; error text of C-17 when missing).
  `ctx.requeue_duration(Section::X)?` — live `requeueDuration` (C-17 error prefix included).
- `ctx.is_visible(&meta)` — C-14/C-21/C-22 visibility; `ctx.instance_labels()` — the C-24 label map to put on
  every object you create/update (`k8s::apply_body` adds it for you).
- `ctx.add_controller(ControllerId::X, Arc::new(MyReconciler))` — registers a work queue (rate limiter and
  concurrency from the CC section of C-15; kinds without a section: exponential 1s..60s).
- `ctx.enqueue(ControllerId::X, ObjectKey::new(ns, name))`, `ctx.enqueue_after(id, key, delay)` — trigger an
  evaluation (deduplicated; earliest wins; never overlaps with a running evaluation of the same key; a trigger
  during a run re-runs it afterwards). Cross-controller triggers use the same calls.
- `ctx.git()` / `ctx.scm()` — services installed by `promoter-gitscm` (traits in `services.rs`).
- `ctx.http_client_builder()` — reqwest builder trusting exactly `SSL_CERT_FILE` (C-8). Use it for ALL
  outgoing HTTPS you make yourself (SCM APIs, web requests). Proxy env vars are honoured by reqwest.

### Reconciler contract (`queue.rs`)
```rust
#[async_trait] impl Reconciler for R { async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome }
// Outcome = Result<Option<Duration>, Error>
```
- `Ok(None)`: done; `Ok(Some(d))`: evaluate again after `d` (periodic requeue); `Err(e)`: failed — retried after
  `L(n)` of C-15 (n = consecutive failures; reset by any `Ok`). Panics are caught and count as failures.
- Typical shape (status is written by `status::finish`, which also emits the C-42 Event):
```rust
let Some(obj) = k8s::get_visible::<GitCommitStatus>(&ctx, &key.namespace, &key.name).await? else { return Ok(None) };
let mut st = obj.status.clone();                    // compute the full new status into `st`
let res: Result<(), Error> = evaluate(&ctx, &obj, &mut st).await;   // C-31: Err(description)
status::finish(&ctx, &obj, &st, &res, Readiness::Default).await?;   // C-30..C-38, C-42; returns res
Ok(Some(ctx.requeue_duration(Section::GitCommitStatus)?))
```
- Always read the primary object fresh (`get_visible`, an API GET filtered by visibility) at the start of an
  evaluation; use caches (`ctx.cache.<store>`) for other objects/listing.

### Caches and triggers (`cache.rs`)
`ctx.cache` has a watch-backed `Store<K>` per promoter kind plus `secrets`:
`controller_configurations, scm_providers, cluster_scm_providers, git_repositories, commit_statuses,
pull_requests, promotion_strategies, change_transfer_policies, change_transfer_policy_histories,
restore_active_commits, timed_commit_statuses, argocd_commit_statuses, git_commit_statuses,
dependents_successful_commit_statuses, scheduled_commit_statuses, web_request_commit_statuses, secrets`.
- `get(ns, name)`, `list()`, `list_ns(ns)` return `Arc<K>`; objects invisible to this instance (C-14/C-21/C-22)
  are never in a store (they look deleted).
- `store.on_change(|ctx, old: Option<&Arc<K>>, new: Option<&Arc<K>>| { ... })` — register in `register()`.
  Called for every add (old=None; includes the initial list at start-up => "evaluate at start-up"), update
  (both), delete or becoming invisible (new=None). Keep handlers cheap: compare fields and `ctx.enqueue`.
- Not in core: Argo CD Applications, Namespaces, remote clusters — the gates crate creates its own watches
  (`kube::runtime::watcher`) inside its crate (start them from a spawned task that first awaits
  `ctx.cache.wait_synced()`).

### k8s helpers (`k8s.rs`)
`get_visible`, `get_required`, `api_for::<K>(ctx, ns)` (`Api<K>`), `apply(ctx, ns, name, &body, manager)`
(server-side apply, force; manager `promoter.argoproj.io/<kind>-controller`, C-56), `apply_body::<K>(ctx, ns,
name, labels)` (SSA skeleton with the instance label), `merge_patch`, `delete_ignore_missing`,
`add_finalizer`/`remove_finalizer` (conflict-retrying), `patch_finalizers` (optimistic lock, no retry),
`controller_owner_ref(&owner)`, `is_controlled_by`, `has_finalizer`, `is_terminating`, `api_error_text(&e)` (the
API server's message, e.g. `secrets "x" not found`), `is_not_found`, `is_conflict`, `name_of`, `namespace_of`.
`Error` (`errors.rs`): `Error::new(msg)`, `.prefix("failed to x")` => `failed to x: <msg>`, `Wrap` trait
(`res.wrap("failed to x")?`), `From<kube::Error>`; `conflict` flag set for HTTP 409 (C-42 may skip Events).

### Status, Ready, Events (`status.rs`, `events.rs`)
- `status::finish(ctx, &obj, &new_status, &result, readiness)` implements C-30..C-38 and C-42 exactly; never
  write `status.conditions`/`observedGeneration`/`instanceID` yourself. `Readiness::Default` (C-32),
  `Readiness::Children{kind, not_ready_reason, children: Vec<Child>}` (C-33; `Child::of(&obj)`),
  `Readiness::Explicit{status, reason, message}` for custom success values.
- Other Events: `ctx.events.emit(&obj, EventType::Normal|Warning, reason, message).await` (best effort).
- Typed status structs serialize to the CRD field names; fields that must be absent must be `Option`/skipped.
  The typed models live in `core/src/types`.

### Common helpers
- `names.rs`: label/finalizer constants (C-52, C-54), `safe_name` (C-50), `safe_label` (C-51), `go_quote`
  (C-62), `ctp_name`, `ctph_name`, `clean_path`, `fnv1a32`.
- `duration.rs`: `parse_go_duration` / `format_go_duration` (C-60/C-61; nanoseconds), `parse_std`, `format_std`.
- `time.rs`: `now()`, `format_k8s` (RFC3339 seconds `Z`), `parse`.
- `trailers.rs`: `parse_trailers(text)` / `add_trailer` via `git interpret-trailers` (GIT-35).
- `jsonci.rs`: C-63 case-insensitive JSON keys (`parse`, `CiGet::ci`, `from_str` with known field names). Use it for every JSON object whose fields the program reads; never for data handed on as written. `trailers::get_ci`/`has_ci` do the same for trailer maps.
- `scmresolve.rs`: `resolve(ctx, ns, repo_name)` / `resolve_repository` → `ScmContext` (GitRepository, provider
  spec/kind/type, Secret data) or `ResolveError{message (exact C-82 text), missing: Option<(kind, name)>}`.
- `config.rs`: `Section`, `StartupSettings`, `missing_config_error`.

### Template language (`template/`, commit-status.md Part 3)
`template::render(name, text, &data: &Value, &options) -> Result<String, Error>` (errors
`failed to parse template: ...` / `failed to execute template: ...`, TPL-6), or `Template::parse` + `execute`.
Options = TPL-4 (`missingkey=...`; anything else is an error). Implemented: all TPL-1 actions/operands/built-ins,
TPL-2..TPL-5, the sprig generic set of TPL-9 (+ many more), `urlQueryEscape`.

### Value model (`value/`) — data for templates and expressions
- `Value` (Nil, Missing, Bool, Int, Float, Str, Time, Duration, List, Map, Object, NilObject) with
  `print()` (TPL-5), `truthy()`, `to_json()`, `go_type()` (Go type names for messages like CTP-L2).
- Kubernetes objects: `value::object_from_resource(Some(&obj))` / `object_from_json(kind, Some(&json))` build
  `Object`s with Go field names (TPL-7 exceptions, hoisted metadata `.Name .Namespace .Labels .Annotations .UID
  .Generation`, nil-able objects); `None` gives a nil object (e.g. `PromotionStrategy` absent, CTP-T2).
- JSON documents (HTTP bodies, stored outputs): `value::from_json(&json)` (untyped maps, numbers float64).
- Ad-hoc structs: `ObjType::new("Commit", vec![Field::new("SHA", Type::Str), ...])` + `Value::object(&ty, map)`;
  `Value::map`, `Value::string_map` (missing key → `""`), `Value::string_list_map`, `Value::list`.
- Types: `value::kind_type("ChangeTransferPolicy")` → `Arc<ObjType>`; `ty.field("Spec").unwrap().ty` etc.

### Expression language (`expr/`, commit-status.md Part 4)
`expr::compile(src, typed: Option<&TypeEnv>, expect: Option<&Type>) -> Result<Arc<Program>, Error>` (compile
error; cause only — add your spec's prefix), `program.run(&Env) -> Result<Value, Error>` (run-time error).
`expr::compile_cached` caches untyped programs (EXPR-22). `Env::new().with("Branch", v)`; native functions
(e.g. WRCS `urlValuesEncode`) via `.func(name, Arc::new(|args| ...))`. Typed envs (EXPR-21):
`TypeEnv::new().with("Commit", Type::Object(commit_ty))`, expected result `Some(&Type::Bool)`.

### Git / SCM interfaces (`services.rs`) — implemented by `promoter-gitscm`
- `ctx.scm().client(&ctx, &scm_context).await? -> Arc<dyn ScmClient>`: `find_open_pull_request`,
  `get_pull_request`, `create_pull_request`, `update_pull_request`, `merge_pull_request`, `close_pull_request`,
  `add_labels`, `remove_labels`, `pull_request_url`, `set_commit_status` (scm.md operations of the same name).
  `ctx.scm().api_auth_headers(...)`, `allowed_api_host(...)` for WRCS `scm` authentication.
- `ctx.git().open(&ctx, &scm_context).await -> Arc<dyn GitRepo>` (GitOpenError::Auth / ::Clone, mapped to
  CTP-12 texts by the CTP controller) and `branch_tips`. `GitRepo` covers every git.md operation the controllers need (branch tips,
  metadata, notes, trailers, ancestry, conflicts, merges, promotion notes, restore/unblock). The doc comments in
  `services.rs` name the git.md rule each method implements; callers must not assume behaviour beyond them.
- Controllers can unit-test with their own fake implementations of these traits (a test can `ctx.set_*_service` only before first use; prefer testing your
  logic as pure functions).

## Controller conventions

- Registration: in `register(ctx)`: `ctx.add_controller(id, reconciler)` + `on_change` handlers for every
  trigger your spec lists ("When to evaluate" sections). Start-up evaluation comes for free (initial list).
- Retry: return `Err` (C-35); back-off is automatic (C-15). Periodic re-evaluation: return `Ok(Some(d))` with
  the live requeue duration (controller-configuration.md table). Zero duration = `Ok(None)`.
- Status: compute the full status, then `status::finish`. Use `Readiness::Children` for child readiness rules.
- Instance ID: `ctx.check_instance_id()?` at the start; every object you create gets `ctx.instance_labels()`
  (apply_body does it); objects you read are already visibility-filtered (caches, `get_visible`). Secrets read
  directly must be checked with `ctx.is_visible` (C-27) — `get_visible::<Secret>` does it.
- Field managers (C-56): `promoter.argoproj.io/<kind lower>-controller`.
- Never block a reconcile on long sleeps; use `Ok(Some(delay))` or `ctx.enqueue_after`.
- Errors: use the exact texts of your spec; `api_error_text` for `<api error>` placeholders.
- Logging: `tracing::{info,warn,debug}`; `PROMOTER_LOG=debug` env var enables debug logs. Log text is free.

