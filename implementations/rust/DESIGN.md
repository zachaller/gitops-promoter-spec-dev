# Design notes and spec ambiguities

Architecture and module guide: `ARCHITECTURE.md`. This file records design decisions and every ambiguity, with
the spec file + rule ID and the choice made.

## Design summary

- Rust workspace: `promoter-core` (shared runtime), `promoter-gitscm` (git + SCM), `promoter-promotion`,
  `promoter-pullrequest`, `promoter-gates`, binary `promoter`.
- kube 5.3 + k8s-openapi 0.29 (no derive macros; CRD types are hand-written serde structs in `core/src/types`).
- Watch-backed caches per kind with instance-ID / scope filtering applied at the cache (an object that becomes
  invisible looks deleted); per-controller work queues with dedupe, no overlapping evaluations of one key, the
  configured rate limiters (C-15) read at start-up, and catch-all panic isolation (C-3).
- Status: full status computed by the controller, merged and diffed against the stored one, written as a JSON
  merge patch on the status subresource only when something changes (C-38); C-37 fallback writes only the
  Ready condition.
- Template and expression languages are implemented from scratch over a shared dynamic `Value` model; Kubernetes
  objects are converted using the CRD schemas embedded at build time (`core/schemas/*.json`).

## Ambiguities and choices

### common.md
- **C-9** Missing ControllerConfiguration at start-up: exit non-zero immediately on "not found"; other read
  errors are retried for 15 s, then exit non-zero.
- **C-9** The webhook port is bound only after every cache has synced and every work queue started (so "port
  open" implies the controllers work). If the caches do not sync within 90 s the program starts anyway.
- **C-7** `:port` is bound as `0.0.0.0:port`.
- **C-8** With `SSL_CERT_FILE` set only its certificates are trusted (as the original). The kube client keeps
  the kubeconfig's own CA. Proxy variables (`HTTPS_PROXY`/`NO_PROXY`) are honoured by the kube client and reqwest.
- **C-25 / C-28** A missing ControllerConfiguration is not drift and does not fail C-25 checks. An empty string
  `spec.instanceID` cannot pass CRD validation; it is treated as absent.
- **C-28** On drift the CC controller writes the status, then exits with status 0 (also a 10 s watchdog from
  the watch handler).
- **C-35** Kinds without a CC section (CC, ScmProvider, ClusterScmProvider, GitRepository) use exponential
  back-off 1 s doubling to 60 s.
- **C-41** Events are not folded; each Event is a new core/v1 Event (count 1).
- **C-26** Adoption is done with server-side apply (force) of the labels; a label that another field manager
  owns and that this program wants removed (no instance ID) may stay. Not exercised as far as known.

### controller-configuration.md
- **CC-1** The CC is watched with a field selector on its name in the controller namespace only.

### scm-provider.md / git-repository.md
- **SP-5 / GR-4** After the provider finalizer is removed the evaluation writes no status (the object is gone
  or going); if another finalizer keeps the object, it is evaluated again only on its next trigger.
- **SP-2** A GitRepository that changes its `spec.scmProviderRef` also re-triggers the previously referenced
  provider (superset of "disappeared").
- **SP-90 / GR-90** Not replicated: while deletion is blocked, `lastTransitionTime` is kept (C-34) and the
  Ready Event is not re-emitted; the `DeletionBlocked` Event is emitted on every blocked evaluation.
- Dependents counted for a ScmProvider are GitRepositories whose `scmProviderRef.kind` is `ScmProvider` or
  empty (the API server defaults it to `ScmProvider`).

### common.md C-82 (SCM resolution)
- The "wrong ScmProvider configured for Repository" mismatch check runs after the provider and its Secret were
  read, so a missing Secret is reported before a block mismatch.

### commit-status.md Part 3 (templates)
- **TPL-5** Floats print as Go's `%v` does (strconv `'g'` with shortest precision): exponent form when the
  decimal exponent is < -4 or >= 6 (so `1000000.0` prints `1e+06`, `1e21` prints `1e+21`, `42.0` prints `42`).
  The spec's example `1e+21` is consistent with this; the threshold 6 is Go's.
- **TPL-3** Reading a field of a nil interface value (e.g. a JSON `null` in an untyped map) yields the missing
  value (`<no value>`), like a missing key; reading a field of a nil object reference is an execution error.
- **TPL-1** `define`, `template`, `block` are rejected at parse time (not used by any spec'd template).
- **TPL-7** Absent `metav1.Time` fields convert to Go's zero time (`0001-01-01 00:00:00 +0000 UTC`).
- **TPL-9** sprig functions that need randomness, semver, URL parsing, `wrap`, `ago`, `dateModify` return an
  execution error ("not supported").

### commit-status.md Part 4 (expressions)
- **EXPR-21** Result-type checking at compile time is done only when the inferred type is concrete; otherwise
  callers check the run-time value (CTP-L2 messages).
- **EXPR-2** `??` binds tighter than every other binary operator, as the table says.
- **EXPR-10** Index/member access on an untyped nil gives `cannot fetch <name> from <nil>`.

### commit-status.md GATE-5
- CommitStatus `spec.description` is required by the CRD, so it is always serialised (empty string when the
  rule says "absent").

## git (git.md) and SCM providers (scm.md, scm-*.md)

Implementation: `crates/gitscm` uses the `git` CLI (plumbing only, bare local copies, no work tree/index) and
reqwest. Integration tests against the devcluster SCM server: `crates/gitscm/tests/scm_server.rs` (skipped when
the admin API is unreachable; GitHub App 910001 is registered through `POST /api/github/apps`).

### git.md
- **GIT-5/GIT-6** Basic credentials come from a credential helper (so they are sent after the server's 401, as
  `git` does); the extra header is `http.<https://domain/>.extraHeader`. Config is passed via `GIT_CONFIG_COUNT`
  env vars (no secrets in argv); system/global git config is ignored.
- **GIT-5** Missing `token` for GitLab / Bitbucket Cloud / Azure / Gitea / Forgejo is not an early git error (an
  empty password is sent and the server refuses); only Bitbucket DC fails early (GIT-7).
- **GIT-10** One bare local copy per (URL, identity) in a per-process temp dir; identity = Basic user + hash of
  the secret (GitHub: App ID + installation + owner, since the token rotates). Branch tips are fetched (full, not
  blob-less) into private refs under a per-copy async mutex. Reading an unknown commit first tries
  `git fetch origin <sha>`, then a fetch of all branches.
- **CTP-12** `open` reaches the server once (`ls-remote origin HEAD`) when a local copy is created; that failure
  is `GitOpenError::Clone`. Credential building failures (GitHub token, GIT-7) are `GitOpenError::Auth`.
- **GIT-41/GIT-43** `fetch_notes` is explicit; `history_note`/`hydrator_note_dry_sha` read the notes as last
  fetched. Write paths (GIT-52, GIT-70, GIT-75) re-fetch `refs/notes/promoter.history` themselves.
- **GIT-42** step 1: a note that is valid JSON but has no `drySha` yields `Some("")`.
- **GIT-23** the `<parser error>` for a bad `date` mimics Go (`parsing time "\"\"" as "2006-01-02T15:04:05Z07:00": ...`);
  other parser errors are serde_json's texts.
- **GIT-52** step 4: "malformed" = the GIT-23 unmarshal failure (D empty); an unreadable commit is an error.
- **GIT-53** a push is retried (max 3 attempts, 50–300 ms random delay) only when git's stderr contains
  `non-fast-forward`, `fetch first`, `cannot lock ref`, `[rejected]`, `remote rejected`, `failed to update ref`
  or `stale info`; anything else (e.g. an injected 500) fails at once with
  `failed to push notes ref refs/notes/promoter.history: <git stderr>`. The local notes ref moves only after a
  successful push (GIT-81).
- **GIT-60/GIT-61** both messages end with one newline (`Resolve conflicts for <X>\n`, `<X>` as given).
- **GIT-55** `has_conflict`/`resolve_conflict` fetch the given tips if they are not local yet.
- **GIT-70** step 1 resolves `R` locally (`rev-parse <R>^{commit}` after fetching A; no fetch by SHA). The
  restored-from comparison of step 4 accepts `R` as given or its full SHA; messages, trailer and note use `R` as
  given. The blocked dry SHA (step 9) is read before anything is pushed; a read failure gives RAC-41's
  `failed to read hydrator metadata for active branch "<A>" at "<sha>": <cause>` (also for step 4's first parent).
- **GIT-71** a malformed metadata file of the first parent is an error of `restore_state`.
- **GIT-75** "already stamped" looks at the note only (history notes are re-fetched first).

### scm.md / providers
- **SCM-11** error text: `<METHOD> <URL>: <status> <message>` (message = JSON `message` / `error.message` /
  `errors[].message`, else the body, max 1000 chars). Exact texts of the provider files are used where given.
- **SCM-12/13** no retries inside an operation (only AZ-32's polling); every request has a 30 s timeout.
- **SCM-1** `unsupported SCM provider: <name>` uses the ScmProvider object's name (only reachable without a
  provider block).
- **GH-5** JWT: `iat` = now−30 s, `exp` = `iat`+120 s, `iss` = App ID as a string. PKCS#1 and PKCS#8 keys (ring).
  Missing key: `secret "<s>" is missing required data key 'githubAppPrivateKey' for GitHub App <id>`; bad key:
  `failed to parse private key of GitHub App <id>: <why>`.
- **GH-6/GH-7** caches: installation 30 min, "not installed" 1 min, token until < 60 s remain.
- **GH-30** `sha` is omitted when the expected head SHA is empty (as `commit_message` when empty).
- **GH-61/GH-62** `started_at` only on create; `output` omitted (create and update) when name or description is empty.
- **GL-40** paging follows `X-Next-Page`, else `X-Total-Pages`, else continues while a page is full.
- **GL-62** compares the `from :<state>` word with the requested GitLab state name (`pending`/`success`/`failed`).
- **AZ-32** polls `GET pullRequests/<id>` every second while less than 30 s have passed. **AZ-62** is capped at
  30 s total; all its errors are ignored.
- **BBC-10** no page cap in the spec; capped at 1000 pages (error). **BBC-15** `MERGED` without `merge_commit.hash`
  → empty merged SHA. **BBC-90** a `202` merge answer is success with an empty merged SHA (the MAY).
  The fake server answers a duplicate create with the existing PR (no error).
- **GT-36** Forgejo close body is `{"title":"","body":"","state":"closed"}` (other SDK fields omitted); Gitea
  sends `{"state":"closed"}`. **GT-41** create body adds `"description": ""`. **GT-11** an empty page ends the
  walk; otherwise `Link` decides when present, else a full page (50) continues.
- **BBD-2** `Content-Type: application/json` is sent on every request (also body-less ones).
- **BBD-15** a failing activities request fails *get pull request*.
- `fake` provider: an in-memory, process-wide PR store; URL `https://<domain or fake.example.com>/<owner>/<name>/pull/<id>`;
  git URL `https://<domain>/<owner>/<name>.git` without credentials.
- Azure workload identity (AZ-2) is implemented (federated token exchange, `AZURE_AUTHORITY_HOST` override) but
  untested.

## PullRequest, CommitStatus (Part 1), webhook receiver

Code: `crates/pullrequest/src/{pullrequest.rs, pullrequest/tests.rs, commitstatus.rs, webhook.rs}`. The SCM steps of
both PullRequest lanes are pure functions over `&dyn ScmClient` (`live_scm`, `deletion_scm`), unit-tested with a fake.

### pull-request.md
- **Terms / PR-22**: an empty `spec.state` (CRD default `open`) counts as `open`.
- **PR-26 / PR-93**: if the SCM reports no creation time, the stored `status.prCreationTime` is kept.
- **PR-14**: the missing object comes from core's `ResolveError.missing`; the "cannot be identified" text is used
  only for a not-found resolution failure without that identity (not expected in practice).
- **PR-24**: URL failure after a successful create emits no Event (the `PullRequestCreateFailed` Event is for the
  create call only).
- **PR-27 / PR-28 / PR-61**: if an SCM error text already starts with `failed to merge/create/update pull request: `,
  that prefix is stripped so the evaluation error and Event carry it exactly once (SCM-11).
- **PR-12 / PR-72**: an already stored `mergedTargetSha` is never replaced; the "missing mergedTargetSha" failure is
  raised only when neither the SCM nor the stored status has one.
- **PR-42**: labels are not applied in the create evaluation (the MAY is not taken).
- **PR-81**: the requeue read happens at the end of the lane; its failure
  (`failed to get pull request requeue duration: failed to get global promotion configuration: ...`) is the
  evaluation error, and status fields already set are still written (PR-5).
- **PR-80**: an object that becomes visible (instance label added) is treated as created and evaluated.
- **SCM-23 vs PR-25** (risk, spec followed literally): if *find open pull request* misses a just-created PR
  ("list lag"), the next live evaluation sets `merged-or-closed`, the object is deleted, and the deletion lane hits
  PR-13 (stuck until the SCM PR is closed). No extra guard was added because the spec forbids *get pull request*
  in the live lane (PR-25) and closing in PR-13.
- **PR-60 / PR-61** Events are emitted right after the SCM step, before the status write.

### commit-status.md Part 1
- **CS-7**: errors building the provider client (SCM-6 secret errors, unsupported provider) count as an "invalid"
  provider/Secret and are prefixed `failed to get CommitStatus provider: `.
- **CS-7.4**: an empty phase returned by the provider falls back to `spec.phase`; `id: None` keeps `status.id`.
- **CS-2**: `alreadyPublished` also requires `metadata.generation` to be set.
- **CS-10**: on failure the stored `status.sha/phase/id` are written back unchanged (only Ready changes).
- **CS-8**: the Event is emitted after the SCM call (or CS-6) succeeded, before the status write.

### webhook-receiver.md
- **WH-4 / WH-10 row 7**: the body is read for Azure DevOps detection only when no header matched and
  `Content-Length` parses as > 0 (an unparsable value counts as 0 → `400`); a body read error is answered `500`
  `error reading body` whether or not a provider was detected from headers.
- **WH-11**: JSON paths walk objects only (`push.changes` needs `push` to be an object); a non-object JSON body
  ends with `204`.
- **WH-22**: retries run while `now + pause <= scheduled + 15 s`; the 256-pending cap is process-wide; retries
  stop on shutdown.
- **WH-1**: on shutdown open keep-alive connections are shut down gracefully (at most 2 s).

## Gate controllers (commit-status.md Part 2, timed/argocd/git/web-request/scheduled/dependents)

Change outside crates/gates: core `value::MapValue` gained `nil: bool` + `Value::nil_map`; `is_nil()`/`to_json`
and `expr_equal` treat a nil map as nil. Needed so `TriggerOutput["k"] ?? x` and `ResponseOutput != nil` work on
an absent previous output (WRCS-46, Go typed nil map semantics).

Ambiguities / choices:
- GATE-8: gates also re-evaluate when an owned child CommitStatus's Ready condition changes or a child is deleted
  (spec only allows "MAY evaluate more often"); otherwise gate Ready stays Unknown until the 5m requeue.
- Error texts not fixed by the specs: `referenced PromotionStrategy "<n>" not found` (all gates);
  `failed to evaluate expression for branch "<B>": ...` (GCS); `HTTP request failed: <e>` (WRCS-41);
  `failed to build dependency graph: <e>` (DSCS-10).
- GATE (child spec): `description` is always serialized, even empty; explicit `publishTo: []` is kept via a
  follow-up merge patch (SSA drops empty lists). Orphans are listed from the cache, previous phases (ACS/DSCS)
  via API GET.
- TCS-*: remaining time at ns precision; requeue = min(requeueDuration, min remaining + 50ms, 60s).
- SCS-10: timezone `Local` = UTC; spec.timezone is validated even when the cron has a CRON_TZ= prefix.
- ACS-*: only engaged (listed/synced) clusters are searched, so a per-cluster listing error never surfaces;
  settling requeue uses the largest remaining wait + 100ms.
- WRCS-12/46: template data is a typed object; absent outputs/variables are nil maps. WRCS-15: the failing
  env keeps its previous entry in the partial status. WRCS-33: a PS-context failure keeps the previous
  promotionStrategyContext. WRCS-67: the host in the message is host[:explicit port].

## PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, RestoreActiveCommit

Code: `crates/promotion/src/{common.rs, promotionstrategy.rs, changetransferpolicy.rs, ctphistory.rs,
restoreactivecommit.rs}`. `common.rs` holds shared repo opening (C-82 error texts), PR listing/SSA/release helpers and
Go-style JSON string encoding.

### promotion-strategy.md
- PS-40: if discovery of the gate's group succeeds but no resource has the kind, the error is
  `no API resource found for ordering gate <kind>.<group>: no matches for kind "<k>" in group "<g>"`; a discovery
  failure uses the same prefix with the discovery error. No fallback version is tried (plural unknown).
- PS-25: an orphan CTP that is already terminating is skipped (no second delete, no second Event).
- PS-50: cadence = scheduled CTP enqueues (new pair now, same pair at max(now, last+15s)) plus a PS requeue of at
  most 15s while any CTP is out of sync. Equal commitTimes: earliest entry wins; missing commitTime = zero time.

### change-transfer-policy.md
- CTP-12: a missing GitRepository surfaces as `failed to get ScmProvider and secret for repo "<r>": failed to get
  GitRepository: ...` (C-82 resolution reads it first); the standalone `failed to get GitRepository` form is not produced.
- CTP-21: every metadata read error is `failed to set commit metadata: failed to get commit metadata for hydrated SHA
  "<aSha>": <cause>` (per Notes); the fields are set only if the whole step succeeds.
- CTP-18 success uses C-32 default readiness. CTP-45/46 "stop" cases have no PR child; CTP-48 frozen PR is the child;
  CTP-55 child is Q as returned by the merge write (or as listed).
- CTP-49 description trailer uses Go json.Marshal escaping (\u003c, \u003e, \u0026).
- Template names are `title`, `description`, `commitMessage`; templates render before the labels expression.
- CTP-L2: only untyped lists are accepted from the labels expression; typed string lists are rejected.
- The PR set of C and CTP-55's Q are listed from the API (not the cache); CommitStatuses come from the cache, sorted
  namespace/name.
- CTP-30 / CTP-2 PR release: SSA without the finalizer, then a merge-patch removal if it is still present; 404 = done.
- CTP-36: a RAC created in this evaluation counts as pending for CTP-37 in the same evaluation; T's restore state is
  computed lazily (not when a gate is already pending).
- CTP-1/CTP-2 failures write Ready=False status. Before writing a promotion note (CTP-30), a best-effort fetch of A's
  tip makes the commit local.

### change-transfer-policy-history.md
- CTPH-6: the "notes ref unchanged" skip is a per-process memo of the notes ref SHA per CTPH. History keys sorted.
  proposed.hydrated is not trailer-stripped.

### restore-active-commit.md
- RAC-2 failures write Ready=False; the terminating path (unblock + finalizer removal) writes no status.
- RAC-6: the controller ownerRef is added by merge patch with a resourceVersion precondition.
- RAC-8: a repeated restore that is not `unchanged` emits `Restored` again.
- RAC-30 unblock: best-effort fetch of A's tip before stamping, clone error suffix ` for unblock`.

### common.md C-63 (case-insensitive JSON keys)
- One shared implementation: `core/src/jsonci.rs`.
  - `jsonci::parse`/`parse_slice` decode JSON with an order-preserving visitor. Within each object, keys equal
    ignoring case (Unicode lower-case fold) collapse to the last one in document order. Its spelling and value
    are kept, and exact duplicates also resolve to the last one.
  - `CiGet::ci` (for `Value` and `Map`) looks a field up case-insensitively, trying the exact spelling first.
  - `canon_keys` + `jsonci::from_str` rename keys to the known field names of a serde struct.
- Applied to:
  - the hydrator metadata file, including `references[].commit` (`META_FIELDS` in `gitscm/src/git.rs`), so
    `drySHA` and `DrySha` are read as `drySha`;
  - hydrator notes (GIT-41);
  - promotion-history notes (GIT-51). Their trailer keys collapse case-insensitively and every trailer lookup
    (`trailers::get_ci`/`has_ci`, `common::first_value`, CTPH `keys_under`, the restore/unblock checks) matches
    keys ignoring case;
  - every SCM API response (`http::Resp::json`/`message`, `str_of`, and every field read in `scm/*.rs`, plus the
    Azure token exchange);
  - webhook payloads (WH-10 row 7 detection, WH-11 paths);
  - the WRCS oauth2 token response.
- Not applied, because the data is handed on as written:
  - WRCS response bodies given to expressions;
  - `Commit.Trailers` in GitCommitStatus;
  - `fromJson`/`fromJSON` in templates and expressions;
  - Kubernetes objects.
- Trailer keys parsed from commit messages (not JSON) are also looked up case-insensitively, exact spelling first.
- Type errors in the metadata file now come from `serde_json::from_value`, so they no longer carry a
  `line/column` position. JSON syntax errors keep it. The Go-style date error of GIT-23 is unchanged.
- Verified:
  - unit tests in core `jsonci`, gitscm `meta_parse`/`history_note_ci`, pullrequest webhook and promotion CTPH;
  - end to end: a hydrator.metadata with `drySHA`, `SUBJECT`, `References[].Commit.{SHA,RepoUrl}` and a
    hydrator note `{"DrySha": ...}` fill the CTP `active.dry`/`proposed.dry` fields (sha, subject, commit time,
    references), and the PRs are created;
  - the provider, webhook, RAC, label and gate scenarios were re-run on all 7 providers with no regressions.

## Verification by hand

Build: `build.sh` runs `cargo build --release --locked` and copies the binary to `bin/promoter`; `run.sh` execs it.
`cargo test -j 2 --lib` passes for every crate (after C-63: core 21, gates 14, gitscm 9, promotion 18, pullrequest 17).

Logging: stderr, `PROMOTER_LOG` filter (default `info`); ANSI colours only when stderr is a terminal.

End-to-end scenarios (devcluster, controller namespace `default`, shipped CC, webhook receiver on 127.0.0.1:3533):
- GitHub App auth (`POST /api/github/apps`, `githubAppPrivateKey`), 3 environments, DSCS ordering gate, auto-merge:
  PRs created with the default template titles and merged in dependency order; commit statuses published.
- Every provider (github, gitlab, gitea, forgejo, bitbucket cloud, bitbucket data center, azure devops): dev auto-merges,
  prod (autoMerge false) is merged on the SCM out of band and the PS catches up after the CTP is re-evaluated.
- Webhook receiver, every provider: real SCM push webhooks wake the CTP (proposed lookup after a new hydration,
  active lookup after an out-of-band merge) within ~0.6 s; `405`/`400`/`204` answers checked.
- All gate kinds in one PS (GitHub): GitCommitStatus, WRCS polling/environments context, WRCS trigger mode with
  promotionstrategy context (trigger/response outputs, per-branch phases), ScheduledCommitStatus, TimedCommitStatus
  (staging promoted 15 s after dev with a 15 s timer), ArgoCDCommitStatus with Applications in the main cluster and in
  both remote clusters (kubeconfig Secrets `dev`/`staging`), DependentsSuccessfulCommitStatus. All gates Ready.
- RestoreActiveCommit (GitHub and GitLab): restore commit written, `blockedDrySha` set, re-hydrated blocked dry SHA
  held, `blockEnvironment: false` stamps the note (two `RestoreUnblocked` Events, as the spec notes) and deletes the
  RAC, then the dry SHA is promoted again.
- PR label expressions (CTP-L1/L2) on GitHub and GitLab: labels synced to the SCM PR, reduced again on change, and
  the exact error texts for a non-list, duplicate, unknown field (compile error) and non-string element.
- Instance ID: a CC metadata change keeps the process running; drift (absent -> `wave-0`, `wave-0` -> absent,
  absent -> other) exits with status 0 within ~0.6 s after writing the CC status. Migration: labelling only the top
  objects (Secret, ScmProvider, GitRepository, PS, gates) with `wave-0` and restarting adopts every child
  (CTPs, CTP histories, gate CommitStatuses) and promotion continues.
- ChangeTransferPolicyHistory entries are written from the promotion notes; the promotion crate calls `fetch_notes` before reading
  notes (CTP-12 path, CTPH, RAC unblock) and the git layer re-fetches history notes on its write/restore paths.

Behaviour worth knowing when writing scenarios (spec-compliant, not bugs):
- An out-of-band merge is noticed only on the next CTP evaluation: a push webhook, an annotation change on the CTP
  (CTP-70/CTP-75), or the 5 min requeue of the shipped CC.
- CTP-25/26 match CommitStatuses by key and SHA across all namespaces: fixtures that give several environments the
  same hydrated commit SHA fail with "too many matching SHAs".
- After a restore is unblocked, a proposed hydrated commit that is already an ancestor of the restore tip stays held
  (CTP-46 third bullet); a new hydration is needed to promote again.

Known gaps / risks:
- Expression compile errors carry the message but not expr-lang's `(line:col)` position suffix and source excerpt.
- During the ~200 ms between drift detection and exit, queued evaluations fail with the C-25 drift error and write
  Ready=False on the objects they evaluate (the spec allows this; the original behaves the same way).
- Azure workload identity, WRCS oauth2/tls authentication and Namespace scope (C-14) were not exercised end to end.
