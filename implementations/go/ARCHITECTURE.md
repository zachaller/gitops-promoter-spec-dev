# Go implementation: architecture

Go module `github.com/zachaller/gitops-promoter-spec-dev/implementations/go`, one binary (`cmd/promoter`), built on
controller-runtime / client-go. Requirements: `../../specs/` (start with `README.md` and `common.md`); rule IDs
are quoted in comments next to the code that implements them. Design choices and spec ambiguities: `DESIGN.md`.

## Layout

| Path | What |
| --- | --- |
| `cmd/promoter/main.go` | process: kubeconfig, namespace, CC at start-up, cache filters, manager, signals, drift exit, webhook listener, registers every `Setup` |
| `api/v1alpha1/*` | typed models of all CRDs (+ generated deepcopy).; regenerate the deepcopy code with `controller-gen object paths=./api/...` after a change |
| `internal/core` | Runtime, status/Ready/Events, SSA apply, finalizers, names (SafeName/SafeLabel), durations, rate limiters, triggers, HTTP/TLS |
| `internal/resolve` | GitRepository → ScmProvider/ClusterScmProvider → Secret (C-80..C-84, exact C-82 texts) |
| `internal/tmpl`, `internal/exprlang` | template language (commit-status.md Part 3) and expression language (Part 4) |
| `internal/controllers/{controllerconfig,scmprovider,gitrepository}` | controller-configuration.md, scm-provider.md, git-repository.md |
| `internal/deps` | pins extra modules (jwt, cron) |
| `internal/git/**` | git.md. API in `api.go` |
| `internal/scm/**` | scm.md + scm-*.md, all 7 providers + `fake`. API in `api.go` |
| `internal/controllers/promotionstrategy/**` | promotion-strategy.md |
| `internal/controllers/changetransferpolicy/**` | change-transfer-policy.md |
| `internal/controllers/ctphistory/**` | change-transfer-policy-history.md |
| `internal/controllers/restoreactivecommit/**` | restore-active-commit.md |
| `internal/controllers/pullrequest/**` | pull-request.md |
| `internal/controllers/commitstatus/**` | commit-status.md Part 1 (CommitStatus controller) |
| `internal/webhook/**` | webhook-receiver.md (`NewHandler(rt) http.Handler`; main binds the listener) |
| `internal/controllers/gates/**` | shared GATE-* helpers (commit-status.md Part 2) |
| `internal/controllers/{timed,argocd,gitcs,webrequest,scheduled,dependents}/**` | the six gate kinds |
| `internal/clusters/**` | C-70..C-72 local + remote clusters (Argo CD Applications) |

Every controller package exposes `func Setup(rt *core.Runtime) error`, called from `main.go`.

## The Runtime (`internal/core`)

`rt *core.Runtime` is passed to every `Setup`. Fields/methods you use:

- `rt.Client` — controller-runtime client. Reads come from the shared informer cache, **already filtered** by
  instance ID (C-21/C-22) and scope (C-14): hidden objects simply do not exist (Get → NotFound with the API
  server's text `<plural>.promoter.argoproj.io "<name>" not found`). Writes go to the API server.
  Secrets and Namespaces are not cached: `rt.Client` reads them directly (unfiltered).
- `rt.API` — direct, unfiltered reader (use `rt.Visible(obj)` to apply C-14/C-21/C-22/C-27 yourself).
- `rt.GetFresh(ctx, key, obj)` — direct API read with visibility rules; use it for the object under evaluation.
- `rt.GetSecret(ctx, ns, name)` — Secret read with C-27 filtering (hidden → `secrets "<name>" not found`).
- `rt.Namespace` (controller namespace), `rt.InstanceID` (start-up value, "" = none), `rt.Startup` (CC at
  start-up: rate limiters, scope, `watchLocalApplications`), `rt.NamespaceScope`.
- `rt.CheckInstanceID(ctx)` — rule C-25; **call first in every evaluation** (all kinds except CC); on error the
  evaluation fails with it.
- `rt.LiveConfig(ctx)` — current CC (C-11); errors already read `failed to get global promotion configuration: …`
  (C-17). `rt.RequeueDuration(ctx, core.SectionX)` — live `workQueue.requeueDuration`.
  `rt.ClusterScmProviderEnabled(ctx)` (used by resolve).
- `rt.ControllerOptions(core.SectionX)` — controller options with the C-15 rate limiter from the start-up CC and
  `maxConcurrentReconciles` (`""` for kinds without a section). Always pass it via `WithOptions`.
- `rt.Trigger(core.KindX)` — cross-controller wake-ups (section 4).
- `rt.Events` — Events (C-40..C-43): `rt.Events.Normal(obj, reason, msg)`, `rt.Events.Warning(obj, reason, msg)`,
  `rt.Events.Event(obj, type, reason, action, msg)`. Ready-transition Events are emitted by WriteStatus; do not
  emit them yourself.
- `rt.Apply(ctx, u, core.FieldManager(kind))` / `rt.ApplyInto(...)` — server-side apply with force for child
  objects you own (C-24 instance label and C-26 adoption handled). Build `u` with
  `core.NewApplyObject(kind, ns, name)` and set only the fields you own; owner refs via `rt.OwnerReference(owner)`.
- `rt.AddFinalizer / rt.RemoveFinalizer(ctx, obj, f)` (optimistic-locked, retried on conflict),
  `rt.PatchFinalizersOnce` (Secrets, SP-10). Finalizer names: `core.Finalizer*`. Labels: `core.Label*`.
- `rt.HTTPClient(timeout)` / `rt.HTTPTransport()` / `rt.TLSConfig()` — trust `SSL_CERT_FILE` (C-8). Use these
  for every outgoing HTTPS call. git gets `GIT_SSL_CAINFO` from the inherited environment.
- `rt.GitWorkDir` — private temp dir for local git copies.
- `rt.Shutdown(reason)` — process exit 0 (only the CC controller uses it).
- Names: `core.SafeName`, `core.SafeLabel`, `core.SafeNameWithHash`, `core.CTPName`, `core.HistoryName`,
  `core.GateChildName`, `core.Quote`, `core.ShortSHA`. Durations: `core.ParseDuration`, `core.FormatDuration`.
  C-55: `core.DependentsError`.
- Resolution: `resolve.Resolve(ctx, rt, ns, gitRepoName)` → `*resolve.Result` (GitRepository, provider spec/kind/
  name, Secret) or the exact C-82 error; `resolve.AsMissing(err)` for PR-14.
- Templates: `tmpl.Render(text, data, options...)`; expressions: `exprlang.CompileUntyped/CompileTyped/Run`.

## Writing a controller (pattern)

```go
func Setup(rt *core.Runtime) error {
    r := &reconciler{rt: rt}
    return ctrl.NewControllerManagedBy(rt.Mgr).
        Named("changetransferpolicy").                       // lower-case kind, unique
        For(&v1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(/* spec says when to evaluate */)).
        Owns(&v1alpha1.PullRequest{}) / Watches(&X{}, handler.EnqueueRequestsFromMapFunc(f)).
        WatchesRawSource(rt.Trigger(core.KindChangeTransferPolicy).Source()). // required if anyone triggers you
        WithOptions(rt.ControllerOptions(core.SectionChangeTransferPolicy)).
        Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    obj := &v1alpha1.ChangeTransferPolicy{}
    if err := r.rt.GetFresh(ctx, req.NamespacedName, obj); err != nil {   // not the cache: see NOTES.md
        if apierrors.IsNotFound(err) { return ctrl.Result{}, nil }
        return ctrl.Result{}, err
    }
    orig := obj.DeepCopy()
    res, child, err := r.evaluate(ctx, obj)        // first step: r.rt.CheckInstanceID(ctx)
    // evaluate fills obj.Status (on failure: whatever the spec says survives); child from core.ChildReadiness
    if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
        return ctrl.Result{}, werr                  // failed evaluation -> C-15 back-off retry
    }
    return res, nil                                 // res.RequeueAfter = periodic re-evaluation
}
```

- **Status** is written **only** through `rt.WriteStatus(ctx, orig, obj, evalErr, child)`: it sets Ready
  (C-31/C-32/C-33), `observedGeneration`, `instanceID`, merge-patches the status diff (no write if unchanged,
  C-38), falls back to a Ready-only write when the API server rejects the status (C-37), emits the Ready
  transition Event (C-42), and returns the error to return from Reconcile. Never call `Status().Update`.
- **Retries**: returning an error = failed evaluation → C-15 back-off (per-section rate limiter). Periodic
  evaluation = `ctrl.Result{RequeueAfter: d}` with `d` from `rt.RequeueDuration`. Do not return both.
- **Triggers** (in-process wake-ups, not rate limited): `rt.Trigger(core.KindX).Enqueue(ns, name)` /
  `EnqueueAfter(ns, name, d)`. Known uses: webhook → CTP, PS nudge → CTP, CTP → PullRequest wake,
  CTP → CTPH, gates/CommitStatus changes reach CTPs through watches (the CTP controller watches CommitStatus
  by label `promoter.argoproj.io/commit-status` etc.). The owning controller must add `WatchesRawSource`.
- **Predicates**: follow the spec's "When to evaluate" exactly (generation changes vs. any change). Deletion
  events of the main kind are usually not needed (finalizers make deletion an update).
- **Children**: SSA with `rt.Apply` and the field manager `core.FieldManager(kind)` (C-56). Child names via
  `core.SafeName*`/`core.GateChildName`. GATE-7: an explicit `publishTo: []` must be written as empty list (SSA
  drops it only if you omit it).
- **Events** besides Ready: `rt.Events.Normal/Warning(obj, reason, message)` with exact reasons from the spec.
- **Errors**: keep the spec's exact wrapping texts (`fmt.Errorf("failed to …: %w", err)`).
- Remote/local Argo CD clusters (`internal/clusters`): build their own caches/clients (e.g. `cluster.New`) and `rt.Mgr.Add` them;
  do **not** add Application types to the main cache (the CRD may be absent; manager creation would fail).

## Internal APIs

- `internal/git/api.go` (used by the promotion, pull-request and gate controllers): `git.AccessFor(ctx, rt, res)`, `git.For(rt).Open(ctx,
  acc, identity)` → `*git.Repo` (`Close()` it) with `BranchTip`, `BranchTips`, `FetchNotes`, `CommitMetadata`,
  `DryMetadata`, `HydratorNote`, `History`, `HistoryOrTrailers`, `FirstParentLog`, `IsAncestor`,
  `HasConflict`, `ResolveConflict`, `WriteHistoryNote`, `Restore`, `GetRestoreState`, `Unblock`; pure helpers
  `ParseTrailers`, `TrailerMap`, `First`, `AddTrailer`, `EncodeHistoryNote`, `Trailer*` key constants.
- `internal/scm/api.go` (used by the pull-request, commit-status and gate controllers): `scm.NewProvider(ctx, rt, res)` → `scm.Provider`
  (`FindOpenPullRequest`, `GetPullRequest`, `CreatePullRequest`, `UpdatePullRequest`, `MergePullRequest`,
  `ClosePullRequest`, `AddLabels`, `RemoveLabels`, `PullRequestURL`, `SetCommitStatus`), and
  `scm.NewHTTPAuth(ctx, rt, res)` (WRCS-66/67).
- `internal/webhook.NewHandler(rt) http.Handler` (main serves it on `PROMOTER_WEBHOOK_RECEIVER_ADDR`, opened
  only after caches synced and controllers started).

Prefer adding a function next to an existing one over changing a signature many packages call.

## Dependencies

Already in go.mod: controller-runtime, client-go, apimachinery, apiextensions, expr, slim-sprig, json-patch,
golang-jwt/jwt/v5, robfig/cron/v3 (pinned via `internal/deps`). Prefer the standard library (`net/http`,
`encoding/json`) for SCM APIs: the fake SCM server's behaviour is specified at the HTTP level. To add a
module: import it and run `go mod tidy`.

## Process

Start-up: KUBECONFIG current context (namespace required, else exit 1) → `SSL_CERT_FILE` (exit 1 if bad) →
read CC with 15 s retry (missing → exit 1) → manager with cache `DefaultLabelSelector` = instance selector,
`DefaultNamespaces` = controller namespace when scope=Namespace, CC watched only by name in the controller
namespace with no label filter → register controllers → start → after controllers start and caches sync, bind
the webhook listener (bind failure → exit 1). SIGTERM/SIGINT → exit 0 (hard deadline 12 s). CC
`spec.instanceID` drift → CC status written, exit 0 (hard deadline 12 s).
