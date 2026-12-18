# Design notes and spec issues

See `ARCHITECTURE.md` for the structure. This file records design choices and every place where the specs
are ambiguous, incomplete or contradictory, with the choice made (spec file + rule ID + choice). Add to it
when you make such a choice; when the spec is fixed instead, remove the entry.

## Design notes

- controller-runtime manager; one informer cache filtered by the instance-ID label selector (C-21/C-22:
  `!promoter.argoproj.io/instance-id` or `promoter.argoproj.io/instance-id=<id>`) and, with `scope: Namespace`,
  by the controller namespace (C-14). The ControllerConfiguration is cached separately (controller namespace,
  `metadata.name` field selector, no label filter: C-10, C-23). Secrets and Namespaces are never cached; Secrets
  are filtered on read (C-27).
- Cache NotFound errors are rewritten to the API server's text (`<plural>.<group> "<name>" not found`) so
  error descriptions match what an uncached implementation would print.
- Status writes: JSON merge patch of the status diff on the status subresource (no write when unchanged,
  C-38); on rejection a Ready-only write (C-37).
- Child objects: server-side apply with force and field manager `promoter.argoproj.io/<kind>-controller`.
- Events: own recorder that creates one `core/v1` Event per emission, asynchronously, in order (no
  aggregation, so no message is altered). Events about cluster-scoped objects (ClusterScmProvider) are created
  in namespace `default`.
- Retry back-off: client-go workqueue rate limiters built from the start-up CC (C-15); kinds without a section
  use exponential 500 ms → 60 s (C-35 bounds).
- Shutdown: SIGTERM/SIGINT and drift both cancel the manager; a timer forces exit (status 0) after 12 s.
- The webhook listener opens only after the controllers started and the caches synced (C-9: an open port means
  start-up is done).

- Process: `run.sh` does not change directory; at start-up the program turns relative `KUBECONFIG`,
  `SSL_CERT_FILE`, `GIT_SSL_CAINFO` into absolute paths (git runs in other directories). `build.sh` builds
  `bin/promoter` from any working directory.
- Fresh reads: every controller reads the object under evaluation directly from the API server (`rt.GetFresh`,
  `gates.GetFresh`, CTP `GetFresh`; the CC with `rt.API`), not from the informer cache, so idempotence checks
  (CS-2 *alreadyPublished*, PR digests) and "previous status" comparisons for Events never use a stale copy.
  Lists of other objects still come from the cache.
- Remote clusters (C-70..C-72): once a cluster's Application informer has synced, every ArgoCDCommitStatus is
  re-evaluated (Add events can arrive before the informer reports synced, and List skips unsynced clusters).

## Verified by hand (devcluster + scm-server, through `run.sh`)

GitHub App auth (installation lookup + tokens); 3-environment PromotionStrategy with the DSCS ordering gate
(dev → staging → production merged in order, history notes and CTPH written); gates ACS (Applications on the
remote clusters `dev`/`staging`, 5 s settling), GitCommitStatus, WebRequestCommitStatus (polling), TimedCommitStatus,
all published as GitHub check runs; webhook receiver (scm-server push webhooks → PR within 1 s); RestoreActiveCommit
(restore commit, hold, unblock + delete); instance-ID migration none → `wave-0` (children relabelled by their
writers; kubeconfig Secrets need the label too, C-27) and drift exit; a second instance with `scope: Namespace` and
its own instance ID next to the default one; GitLab through a ClusterScmProvider with an active path, `autoMerge:
false`, external merge on the SCM, conflict resolution (`Resolve conflicts for <path>`); Gitea, Forgejo, Bitbucket
Cloud, Bitbucket Data Center and Azure DevOps promotions with auto-merge; standalone PullRequest (create, labels on
the next evaluation, update, merge, delete); Kubernetes-only CommitStatus; SIGTERM exit in ~1.5 s; start-up
failures (no namespace, no CC, bad `SSL_CERT_FILE`) exit 1.

## Spec issues and choices

- **common.md C-17 vs C-25**: if the CC is missing while running, C-25's instance check cannot compare values.
  Choice: a missing CC is not drift (C-28 defines drift only when the CC exists), so the instance check passes;
  evaluations that need a live setting fail with `failed to get global promotion configuration: …` (C-17).
- **scm-provider.md SP-90 / git-repository.md GR-90**: the original re-emits the Ready Event and renews
  `lastTransitionTime` on every blocked deletion. We keep the condition (no new transition time) and emit no
  repeated Ready Event (C-41 allows folding); `DeletionBlocked` is emitted on every blocked evaluation (C-43).
- **scm-provider.md SP-5/SP-7**: a `secretRef` with an empty `name` is treated like no `secretRef`.
- **common.md C-40**: the namespace for Events about cluster-scoped objects is not specified; `default` is used.
- **commit-status.md GATE-5 vs CommitStatus CRD**: the CRD requires `spec.description` while GATE-5 treats an
  empty description as absent. Choice: always write `description` (empty string when absent).
- **controller-configuration.md CC-5 / common.md C-28**: "exit within 30 seconds"; we exit within ~1 s
  (graceful stop, forced after 12 s).
- **change-transfer-policy-history.md**: map key order of history entries is left open; stable byte order.

- **restore-active-commit.md RAC-7 + RAC-3**: setting `blockEnvironment: false` unblocks (RAC-7) and deletes the
  RAC; the Terminating evaluation unblocks again (RAC-3), and RAC-43 reports *done* when the stamp is already there,
  so `RestoreUnblocked` is emitted twice. Implemented literally.
- **dependents-successful-commit-status.md DSCS-5.4 vs common.md C-26**: a child that DSCS-5.4 keeps without
  writing is not relabelled when an install moves to an instance ID; it is then hidden from the new instance until
  the next write for that branch.
- **common.md C-27 / C-70**: kubeconfig Secrets are filtered by instance ID like other Secrets, so after a move to
  an instance ID the remote clusters are dropped until those Secrets carry the label.

### git and SCM providers (git.md, scm.md, scm-*.md)

Design: git via the `git` CLI (2.43) on one bare local copy per identity (dir = hash(identity, URL)), full fetches,
fetched tips under `refs/promoter/branches/<hex(branch)>` (no D/F clashes); credentials through an env-only
credential helper (never on argv), extra header via `GIT_CONFIG_*`, config isolated (`GIT_CONFIG_GLOBAL=/dev/null`),
`GIT_TERMINAL_PROMPT=0`. Trailer parsing/adding is a pure-Go port of `git interpret-trailers`, differential-tested
against git. Shared credentials code: `internal/scm/scmauth` (GitHub App JWT/installation token caches, Azure
workload identity, SCM-6 texts). SCM clients: stdlib `net/http`, no retries inside operations (SCM-12 allows).
Test SCM server tip (undocumented in SCM_SERVER.md): register a GitHub App with
`POST /api/github/apps {"appID", "publicKeyPEM", "installations": [{"id", "account": "<owner>"}]}`.

- **git.md GIT-30 vs api.go comment**: `CommitMetadata` does NOT set `repoURL` (CTP-21/PS: hydrated objects never
  carry it); use `Access.WebURL` where GIT-31 asks.
- **GIT-61**: message trailing newline unspecified; we write `Resolve conflicts for <X>\n` (like GIT-60).
- **GIT-20/23**: path = `path.Join(activePath, "hydrator.metadata")` (cleaned); leading `/` stripped for the tree
  lookup; error text shows the joined path. A non-blob at that path counts as absent.
- **GIT-52 step 4 / GIT-70 / GIT-71**: a malformed metadata file gives an empty dry SHA (not an error) in these
  lenient readers; unknown commits are errors.
- **GIT-52 step 1 / GIT-75**: the "already has a note" check is repeated against the freshly fetched server notes
  on every GIT-53 attempt. GIT-75 on an already-unblocked restore returns done=true without writing.
- **GIT-53**: failure text `failed to push git note to refs/notes/promoter.history: <git error>`; notes are added
  on a work ref and the local `refs/notes/promoter.history` only moves after a successful push (GIT-81).
- **GIT-14**: error text is git's stderr verbatim (`fatal: couldn't find remote ref refs/heads/<B>`).
- **GIT-5..7 / GIT-90**: GitLab, Bitbucket Cloud, Azure (token) missing `token` -> `AccessFor` fails with the SCM-6
  text; GitHub App errors fail `AccessFor`; Bitbucket DC without usable keys -> `Access.Err` (GIT-7), returned by
  `Open`; Gitea/Forgejo never fail early (user `oauth2`, token or empty password), even with no keys at all.
- **IsAncestor / unknown commits**: a full SHA not in the local copy is fetched by ID once before
  `ErrUnknownCommit` is returned. GIT-70 step 1 does not do this (spec: "known after fetching A").
- **GIT-70 step 4**: the repeat check accepts `Promoter-restored-from` equal to R as given or its full SHA.
- **scm-github.md GH-6 / SCM-6**: `NewProvider`/`NewHTTPAuth` fetch the installation token eagerly, so a missing
  installation fails client construction. Key errors: `secret "<s>" is missing required data key
  'githubAppPrivateKey' for GitHub App <id>`, `failed to parse private key of GitHub App <id>: ...`.
- **SCM-11**: generic error text `<METHOD> <URL>: <code> <SCM message>`.
- **SCM-50 vs GT-31**: Gitea/Forgejo merge commits start with the server's own title
  (`Merge pull request '<title>' (#n) from ...`) and our message follows as body. This is GT-31's exact body
  (`MergeTitleField: ""`, `MergeMessageField: <message>`), so it is left as is; trailers still parse (last paragraph).
  GitHub is similar (GH-30 sends no `commit_title`).
- **BBC-90**: a `202` merge answer is treated as a failure (as the original). **BBC-10**: no page cap given; we fail
  after 1000 pages rather than report "not found".
- **GT-36**: Forgejo close sends `{"title":"","body":"","state":"closed"}` (not every edit field); Gitea sends
  `{"state":"closed"}`.
- **AZ-32**: first poll right after the PATCH, then once per second. **AZ-62** runs synchronously, bounded by 30 s.
- **GL-40**: paging by `X-Next-Page`/`X-Total-Pages`, falling back to "page had 100 items".
- **fake provider**: in-memory, process-wide store; git access fails `the fake SCM provider has no git repository`;
  `NewHTTPAuth` allowed host = its domain, no headers.
- **AZ-2 workload identity**: client-assertion flow with `AZURE_CLIENT_ID/TENANT_ID/FEDERATED_TOKEN_FILE`
  (`AZURE_AUTHORITY_HOST`, default login.microsoftonline.com); untested (the suite does not exercise it).

### Promotion (promotion-strategy.md, change-transfer-policy*.md, restore-active-commit.md)

- **promotion-strategy.md PS-30 vs CRD**: the CRD requires `status.environments[].active`/`.proposed`, which are
  empty for a CTP that has not been evaluated (or keeps failing before CTP-21); the status writer prunes empty
  objects. Choice: `core.RegisterStatusFixup` (small opt-in addition to `internal/core/status.go`) puts `{}` back
  for PromotionStrategy, applied to both sides of the diff so no extra writes happen.
- **PS-50**: nudge cadence implemented by re-evaluating the PS (RequeueAfter <= 15 s) while some CTP is out of
  sync; a CTP is nudged when its (effective dry SHA, target) pair is new or 15 s have passed since its last nudge.
  Nudge memory and "note-based" memory are process-local, per PS UID.
- **PS-25**: Terminating orphans are skipped (no second delete, no repeated Event).
- **PS-72 / CTP-76 / CTPH-3**: an unreadable live requeue duration fails the evaluation (`failed to get global
  promotion configuration: ...`).
- **PS-2**: the devcluster/envtest has no garbage collector, so CTPs of a deleted PS stay; we never delete them.
- **All promotion kinds**: the object is read directly from the API server at the start of each evaluation (instance-ID /
  scope filtering applied by hand), not from the informer cache: with a lagging cache CTP-61's `prev` (and RAC-8's
  `restored`) were stale and lifecycle Events were emitted twice.
- **change-transfer-policy.md CTP-12**: the bare `failed to get GitRepository` text is never produced (resolution
  already reports a missing GitRepository as `failed to get ScmProvider and secret for repo "<repo>": failed to get
  GitRepository: ...`). `<repo>` is `spec.gitRepositoryRef.name`.
- **CTP-14 / CTP-26 / CTP-28**: every error of CTP-20..CTP-28 gets the `failed to calculate ChangeTransferPolicy
  status: ` prefix. On an active-side too-many error, `status.proposed.commitStatuses` keeps its previous value
  while `status.proposed.dry/hydrated/note` (CTP-21, already computed) are written. CTP-21 is all-or-nothing.
- **CTP-25**: matches are ordered by (namespace, name), i.e. the API server's list order.
- **CTP-21**: a hydrator note whose `drySha` is empty is treated as no note. A failing hydrator-note read is
  reported as `failed to set commit metadata: failed to get hydrator note for hydrated SHA "<pSha>": ...`.
- **CTP-30 / CTP-2 release**: the CTP-on-PR finalizer is removed with an optimistic-locked merge patch of
  `metadata.finalizers`, not with SSA (CTP-52's "write the whole set without the finalizer"): SSA would not remove
  an element another manager co-owns. Before writing the note, the active branch is fetched so the merge commit is
  local; a note already present (GIT-51) is left alone.
- **CTP-47..CTP-51 order**: name, existing-object lookup (direct API read, hidden objects count as absent), frozen
  check (CTP-48, before any template is rendered), owning PS, title, description, commit message, labels, apply.
  CTP-T1's ControllerConfiguration read failure is reported as `failed to set promotion state: failed to get
  global promotion configuration: ...`.
- **CTP-49**: `Commit-status-*-description` is encoded with Go's `json.Marshal` (so `<`, `>`, `&` become
  `\u003c` etc.).
- **CTP-55 / CTP-52**: conditions are checked on the listed copy, but the merge write uses the copy written by
  CTP-50 in the same evaluation when it is the same PullRequest (so a title just updated is not reverted).
- **CTP-19b**: no child when CTP-45/46 stopped the step or CTP-18 ended the evaluation; CTP-55's child is the
  listed PullRequest once step 4 found exactly one (the written one if it set `merged`).
- **CTP-18**: re-evaluation after 200 ms.
- **CTP-36**: the RAC is created with a plain create (AlreadyExists is fine); the restore state of `T` (RAC-40) is
  computed once per evaluation; its failure is reported as `failed to evaluate revert gate: ...`.
- **CTP-74 / CTPH-22**: Terminating transitions of a RAC also trigger (harmless).
- **change-transfer-policy-history.md CTPH-6**: not implemented (always rebuild; allowed). CTPH-15 keys are
  sorted. Commit-status `phase` is copied unvalidated; an empty phase is rejected by the CRD enum (then C-37).
- **restore-active-commit.md RAC-8**: notes are fetched before GIT-70 (`failed to restore "<A>" to "<S>": failed to
  fetch git notes: ...` on failure). *Already released* is recognised by GIT-70's error text; `<T0>` is parsed
  from it. The step-4 *repeat* success emits `Restored` (only *unchanged* emits `AlreadyRestored`).
- **RAC-3**: Terminating evaluations write no status (RAC-9 covers only evaluations past RAC-3); a failed unblock
  is returned as the error (back-off retry).
- **RAC-30**: the active branch is fetched before stamping so the restore commit is local.

### Pull requests, webhook receiver, CommitStatus

- Design: the PullRequest controller reads the PullRequest straight from the API server (rt.API + rt.Visible), not
  from the cache, so a trigger/requeue that races the informer never acts on a status older than the one the
  previous evaluation wrote (would re-create a pull request or misjudge *Finalized*). Predicates implement PR-80
  items 1-6 exactly (own status writes and other status-only changes do not evaluate, PR-84); item 7 is
  `rt.Trigger(core.KindPullRequest)`.
- **pull-request.md PR-30**: the trailer is added by running `git interpret-trailers --trailer ...` (git 2.43) with
  no configuration (GIT_CONFIG_NOSYSTEM, GIT_CONFIG_GLOBAL=/dev/null, empty temp cwd, GIT_* env dropped), output
  trimmed. A failure of that command is the `failed to add trailer to commit message: <reason>` case.
- **pull-request.md PR-24/PR-26**: "on error fail with ... failed to get pull request URL" is unreachable: the frozen
  `scm.Provider.PullRequestURL` cannot fail (SCM-70 builds it from configuration).
- **pull-request.md PR-26**: if the provider reports a zero creation time, the stored `status.prCreationTime` is kept.
- **pull-request.md PR-22 / Terms**: an empty `spec.state` (CRD default is `open`) is treated as `open`.
- **pull-request.md PR-27/PR-61, scm.md SCM-11**: a leading `failed to merge pull request: ` (likewise create/update)
  in a provider error is stripped defensively, so the prefix appears exactly once.
- **pull-request.md PR-12 `merged` row**: an already stored `mergedTargetSha` is never replaced (PR-72), even if the
  SCM reports another one.
- **commit-status.md CS-7**: errors building the provider client (scm.md SCM-6, e.g. missing `token`) are reported
  with the `failed to get CommitStatus provider: ` prefix (treated as an "invalid" provider/Secret, CS-7.1).
- **commit-status.md CS-7.4**: an empty phase/sha from the provider falls back to `spec.phase`/`spec.sha`; an empty
  ID leaves `status.id` unchanged (SCM-82 "not set").
- **commit-status.md CS-20**: the controller also listens to `rt.Trigger(core.KindCommitStatus)` (harmless if unused).
- **webhook-receiver.md WH-4/WH-5**: for requests without provider headers the body must be read for row 7 (Azure
  DevOps); if that read fails the answer is `500 error reading body` (not 400).
- **webhook-receiver.md WH-11**: a present non-string value is read as its compact JSON text.
- **webhook-receiver.md WH-22**: lookups at about 0.1, 0.3, 0.7, 1.5, 3.1, 5.1, 7.1, 9.1, 11.1, 13.1 s after the
  request; a lookup that would start after the 15 s window is not made. The 256 cap counts retry goroutines alive.
  Retries are tied to a manager runnable's context, so they stop with the program. The first lookup has a 3 s
  timeout so the answer stays within WH-7's 5 s.

### Gates (commit-status.md Part 2 and the gate kinds)

- commit-status.md GATE-5/GATE-7: child spec.description is always written (also ""); url only when non-empty. SSA drops an explicit `publishTo: []` on update (it is kept on create), so Write adds [] to the apply and follows with a merge patch `{"spec":{"publishTo":[]}}` when the stored value is not [].
- GATE (all gates): the gate object is read again through rt.API (uncached) at the start of Reconcile. This makes the "previous status" used for phase-change/Ready events accurate and avoids duplicate events from a stale cache.
- TCS-44 / GATE child watches: a child CommitStatus Ready change enqueues the owning gate only when the gate's Ready is missing or has reason CommitStatusesNotReady.
- Gate "PS not found" error text (all gates): `referenced PromotionStrategy "<n>" not found: <api err>`; any other get error: `failed to get PromotionStrategy "<n>": <err>`.
- Requeue fallback when the ControllerConfiguration can't be read: ACS/GCS/DSCS use 5m and TCS/SCS use 1h (as in the spec defaults); WRCS uses 1m (also the fallback when the polling interval doesn't parse).
- timed-commit-status.md: requeue at min(earliest remaining + 100ms, 1m) while any env is pending; env skipped if active hydrated sha empty or commitTime zero. Invalid duration -> reconcile error naming the env and the duration.
- scheduled-commit-status.md: window errors read `<kind> cron "<c>" has non-positive duration <d>`, `invalid <kind> cron "<c>": <err>`, `invalid timezone "<tz>" for <kind> cron "<c>": <err>`, wrapped `failed to evaluate windows for environment "<b>": ...`. A CRON_TZ=/TZ= prefix with no space is rejected (robfig would panic). Requeue at next transition + 1s.
- argocd-commit-status.md ACS-13: errors `failed to list Applications on cluster <name>` / `... on the local cluster`. Applications are listed from per-cluster informer caches, and clusters not yet synced are skipped. A nil selector matches nothing. ACS-17 errors are wrapped `failed to get branch heads: ...`. Requeue is min(5m-or-config, remaining settle time). ACS-30: legacy `argocd-health` children owned by the ACS are deleted.
- common.md C-70..72: kubeconfig Secrets are watched in the controller namespace by label `sigs.k8s.io/multicluster-runtime-kubeconfig=true`. A cluster is re-engaged when the kubeconfig bytes change. The local cluster is used only if watchLocalApplications is set and discovery serves argoproj.io applications.
- web-request-commit-status.md: output maps (TriggerOutput, ResponseOutput, ...) are passed to expressions as typed nil maps when absent, so `X["k"] ?? ""` works and `X != nil` is false; Response is untyped nil. When the request fired but there is no response config, responseOutput is left absent. WRCS-15: if one env fails, its previous status entry is restored. Empty-map outputs are pruned. WRCS-67: the host error shows u.Host. SCM-credential redirects are refused on scheme downgrade or host change; non-SCM auth drops the Authorization header on a host change.
- dependents-successful-commit-status.md DSCS-10/11: graph errors are wrapped `failed to build dependency graph: ...`. Child spec.name = key. The child is kept unchanged when active.dry == proposed.dry. A bad URL scheme gives `URL scheme is not http or https: <s>`.
