# PullRequest controller

A `PullRequest` object is the promoter's handle on one pull request in an SCM. Usually the ChangeTransferPolicy
controller creates it and later changes it (title, description, labels, `mergeSha`, commit message, and
`spec.state`; see `change-transfer-policy.md`). The PullRequest controller makes the SCM match the object. It opens
the pull request, pushes title, description and label changes, merges it when asked, and notices when someone merged
or closed it outside the promoter. A finalizer makes sure that deleting the object closes the SCM pull request, or
records how it ended (`status.state`, `status.mergedTargetSha`), before the object goes away.

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_pullrequests.yaml`,
`..._gitrepositories.yaml`, `..._scmproviders.yaml`, `..._clusterscmproviders.yaml`,
`..._controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| PullRequest | read; update `metadata.finalizers`; delete; write `status` | all of `spec`; `metadata.generation`, `metadata.deletionTimestamp`, `metadata.finalizers`; all of `status` |
| GitRepository | read only | `spec.scmProviderRef`, the provider block (`spec.github`, `spec.gitlab`, ...) |
| ScmProvider / ClusterScmProvider | read only | `spec.secretRef`, the provider block |
| Secret | read only | the credentials named by the provider's `secretRef` |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.clusterScmProvider.mode`, `spec.pullRequest.workQueue` |

The controller MUST NOT change `spec`, labels, annotations or owner references of a PullRequest, and MUST NOT add or
remove any finalizer other than its own (PR-21). It never creates PullRequest objects.

## Terms

Each term is judged on the object as read at the start of an evaluation.

| Term | Meaning |
| --- | --- |
| *Our finalizer* | `pullrequest.promoter.argoproj.io/finalizer` |
| *Terminating* | `metadata.deletionTimestamp` is set. |
| *Released* | Terminating, and `metadata.finalizers` does not contain our finalizer. |
| *Terminal* | `spec.state` is `closed`, or `status.state` is `merged`, `closed` or `merged-or-closed`. (`unknown` is not Terminal. `merged` is Terminal with or without `status.mergedTargetSha`.) |
| *Finalized* | `status.id` is empty; or `status.state` is `closed` or `unknown`; or `status.state` is `merged` and `status.mergedTargetSha` is not empty. (`open`, `merged-or-closed`, and `merged` without a SHA are not Finalized.) Only used for Terminating objects. |
| *Digest* | `digest(title, description)` = SHA-256 of the UTF-8 bytes of `spec.title`, one `0x00` byte, then the UTF-8 bytes of `spec.description`, written as 64 lower-case hex characters. |
| *Synced* | `status.scmSyncedSpecDigest` is not empty and equals the digest of the current `spec.title` and `spec.description`. |
| *Label sets equal* | `spec.labels` and `status.appliedLabels` hold the same strings, ignoring order. An absent list counts as empty. |

Values of `status.state`:

| Value | Meaning |
| --- | --- |
| absent | No SCM pull request yet. |
| `open` | The SCM pull request `status.id` is open. |
| `merged` | It was merged (by the promoter or outside it). `status.mergedTargetSha` may still be missing. |
| `closed` | It was closed without merging. |
| `merged-or-closed` | The open-PR lookup no longer finds it; deletion will find out which (PR-13). |
| `unknown` | During deletion the SCM had no record of `status.id`. |

## SCM operations

The controller talks to the SCM only through these operations. `scm.md` defines each one for every provider, under
the section titled `Operation: <name>`. The controller uses only the inputs and results listed here.

| Operation | Inputs | Results used |
| --- | --- | --- |
| find open pull request | repository, `spec.sourceBranch`, `spec.targetBranch` | found or not; if found: its ID, its creation time, and its label names if the provider reports labels |
| get pull request | repository, `status.id` | found or not; if found: state (`open`, `closed`, `merged`) and, when merged, the SHA the target branch points at after the merge |
| create pull request | repository, `spec.title`, head `spec.sourceBranch`, base `spec.targetBranch`, `spec.description` | the new ID |
| update pull request | `status.id`, `spec.title`, `spec.description` | success or error |
| merge pull request | `status.id`, commit message (PR-30), expected head SHA `spec.mergeSha` | success or error; the merged target SHA if the provider reports it |
| close pull request | `status.id` | success or error |
| add labels | `status.id`, label names | success or error |
| remove labels | `status.id`, label names | success or error |
| pull request URL | the provider, repository and `status.id` | the URL written to `status.url` |

An error from an operation is reported with the text `scm.md` gives for it, shown below as `<err>`.

## Resolving the SCM provider

The controller finds the SCM for a PullRequest `P` in namespace `N` as `common.md` C-80 to C-84 define, starting
from `P.spec.gitRepositoryRef.name`. Those rules are the only definition; the two below only name them.

- **PR-1** Resolve the GitRepository, its provider and the provider's Secret for `P` as `common.md` C-80 and C-81
  say (including C-83 for Azure DevOps workload identity).
- **PR-2** Resolution fails with the error descriptions of `common.md` C-82.
- **PR-3** Outside deletion, the evaluation error for a failed resolution is
  `failed to get PullRequest provider: <description>` (for example the Ready message then contains
  `secret from ScmProvider not found`). For a Terminating PullRequest see PR-14. Once resolution succeeded, two
  more errors are used without that prefix: `unsupported SCM provider: <provider name>` when the provider has no
  supported provider block, and the errors of `scm.md` SCM-6 for building the provider client (for example a
  missing `token`, or bad GitHub App settings).

## Evaluation

To *evaluate* a PullRequest `P`:

- **PR-4** If `P` no longer exists, do nothing. Otherwise check the instance ID (rule C-25); on drift the
  evaluation fails. Then follow the *deletion lane* (PR-10 to PR-16) if `P` is Terminating, otherwise the *live
  lane* (PR-20 to PR-29).
- **PR-5** Every evaluation of an existing `P` ends with a status write (PR-70), also after errors and in the
  deletion lane. Status changes made before an error are written too: an error never throws away the fields an
  evaluation has already set.

### Deletion lane

- **PR-10** If `P` is Released, stop. The evaluation succeeds and makes no SCM call. This holds however often `P` is
  evaluated while other finalizers keep it.
- **PR-11** If `P` is Finalized, remove our finalizer (a metadata update) and stop. No SCM call. If the update fails
  the evaluation fails with `failed to remove finalizer: <api error>`.
- **PR-12** Otherwise resolve the provider (PR-1, with PR-14 for missing objects) and call *get pull request*. If it
  fails, the evaluation fails with `failed to get pull request: <err>`. Then:

  | SCM result | `status.state` before | Action |
  | --- | --- | --- |
  | not found | any | Set `status.state` to `unknown`. |
  | `closed` | `merged` | Fail with `pull request "<id>" was merged, but the SCM reports it closed`. |
  | `closed` | anything else | Set `status.state` to `closed`. |
  | `open` | `merged` | Fail with `pull request "<id>" was merged, but the SCM still reports it open, waiting for the SCM to complete the merge`. MUST NOT close the pull request. |
  | `open` | `merged-or-closed` | Fail with the message in PR-13. MUST NOT close the pull request. |
  | `open` | anything else | Call *close pull request*. On error fail with `failed to close pull request: <err>`. On success set `status.state` to `closed` and emit the `PullRequestClosed` Event (PR-60). |
  | `merged` | any | Set `status.state` to `merged` and `status.mergedTargetSha` to the SHA from the result. If that SHA is empty, fail with `merged pull request "<id>" missing mergedTargetSha after Get`; `status.state` = `merged` is still written (PR-5). |
  | any other state `<s>` | any | Fail with `terminating Get returned unexpected pull request state "<s>" for id "<id>"`. |

  `<id>` is `status.id`. Our finalizer is NOT removed in this evaluation: the new status MUST be written while our
  finalizer is still on the object, and the finalizer is removed by a later evaluation (PR-11, triggered by
  PR-82). A watcher MUST be able to see, for example, `status.state: closed` together with our finalizer.
- **PR-13** The message for an open pull request whose status is `merged-or-closed` is exactly (one line, single
  spaces):

  `pull request "<id>" is open on the SCM, but the open pull request lookup did not find it; refusing to close it, since that would start a create/close loop. This is a bug in the SCM provider or the promoter: please report it. To clear it, close the pull request on the SCM`

  The object stays Terminating with our finalizer and `Ready` `False` until someone closes the pull request on the
  SCM; the retries (rule C-35) then see `closed` and finish.
- **PR-14** *Deletion blocked by a missing object.* If, in the deletion lane, resolution fails because the
  GitRepository, the ScmProvider, the ClusterScmProvider or the Secret does not exist, the evaluation fails with
  exactly:

  `this PullRequest cannot close its SCM pull request because <type> "<name>" is missing - either restore that resource or remove the pullrequest.promoter.argoproj.io/finalizer finalizer from this PullRequest and manually close the SCM pull request if it is not already closed`

  `<name>` is the missing object's name. `<type>` is `promoter.argoproj.io/GitRepository`,
  `promoter.argoproj.io/ScmProvider`, `promoter.argoproj.io/ClusterScmProvider` or `Secret` (the kind, not the
  plural resource name). If the missing object cannot be identified, use instead:

  `this PullRequest cannot close its SCM pull request because a required dependency was not found - either restore the missing resource or remove the pullrequest.promoter.argoproj.io/finalizer finalizer from this PullRequest and manually close the SCM pull request if it is not already closed`

  Our finalizer stays, so deletion stays blocked; `status.state` is not changed. Other resolution failures in this
  lane use PR-3's text.
- **PR-15** The deletion lane never calls *find open pull request*, *create*, *update*, *merge* or the label
  operations.
- **PR-16** Consequences, for reference: deleting a PullRequest whose SCM pull request is open closes it; deleting
  one that was merged (even outside the promoter, even if the controller never saw the merge before deletion)
  records `merged` and the merged SHA before the object goes; a PullRequest that never got an ID is released at
  once.

### Live lane

- **PR-20** If our finalizer is missing, add it (a metadata update of `P`). If that fails the evaluation fails with
  `failed to add finalizer: <api error>`. The finalizer is added on the first evaluation, before any SCM call and
  even if the provider cannot be resolved.
- **PR-21** If `P` is Terminal, delete the PullRequest object (an already-missing object is not an error; other
  failures: `failed to delete PullRequest: <api error>`) and stop. No SCM call. The SCM side is settled later by
  the deletion lane. In particular `spec.state: closed` is never acted on in this lane; the deletion lane closes the
  pull request (PR-12).
- **PR-22** *Skip.* If all of these hold, stop without any SCM call (not even *find open pull request*):
  `spec.state` is `open`; `status.id` is not empty; `metadata.generation` is greater than
  `status.observedGeneration`; the spec is Synced; the label sets are equal. The evaluation succeeds. Effect: a
  spec change that touches only `spec.commit.message` or `spec.mergeSha` (or other fields the SCM does not
  show) on an open pull request causes no SCM call. The trade-off is that such an evaluation does not notice an
  outside merge or close.
- **PR-23** Resolve the provider (PR-1, PR-3) and call *find open pull request*. On error fail with
  `failed to check for open PR: <err>`.
- **PR-24** *Not found, `status.id` empty: create.* Call *create pull request*. On error emit the
  `PullRequestCreateFailed` Event (PR-61) and fail with `failed to create pull request: <err>`. On success set
  `status.id` to the new ID, `status.state` to `open` and `status.prCreationTime` to the current time; then get
  the *pull request URL* (on error fail with `failed to create pull request: failed to get pull request URL: <err>`)
  into `status.url`; then set `status.scmSyncedSpecDigest` to the current digest. Stop (labels wait for a later
  evaluation, PR-41).
- **PR-25** *Not found, `status.id` set: merged or closed outside.* Emit the `PullRequestExternallyMergedOrClosed`
  Event (PR-60) and set `status.state` to `merged-or-closed`. Stop. This lane never calls *get pull request*; the
  object is now Terminal, so the next evaluation deletes it (PR-21) and the deletion lane finds out what happened.
- **PR-26** *Found.* Set `status.id` to the found ID (it replaces any earlier value: an open SCM pull request
  for the same branches is adopted), `status.state` to `open`, and `status.prCreationTime` to the creation time
  the SCM reported. If the provider reported labels, update `status.appliedLabels` (PR-40). Then get the *pull
  request URL* into `status.url`; on error fail with `failed to get pull request URL: <err>`. Then:
  - if `spec.state` is `merged`: merge (PR-27) and stop;
  - otherwise, if the spec is not Synced: update (PR-28);
  - then, if the label sets are not equal: sync labels (PR-41).
- **PR-27** *Merge.* Build the commit message (PR-30). Call *merge pull request* with it and `spec.mergeSha`. On
  error emit the `PullRequestMergeFailed` Event (PR-61) and fail with `failed to merge pull request: <err>`,
  with that prefix exactly once. If building the message fails, fail with
  `failed to merge pull request: failed to add trailer to commit message: <reason>`. On success set
  `status.state` to `merged` and `status.mergedTargetSha` to the SHA the provider reported (left absent if it
  reported none; the deletion lane fills it in). `merged` and the SHA MUST land in the same status write, and that
  write MUST happen before the object is deleted: a watcher MUST be able to see `status.state: merged` (with the
  SHA, for providers that report it) while the object still exists. The next evaluation deletes the object
  (PR-21).
- **PR-28** *Update.* Call *update pull request* with `spec.title` and `spec.description`. On error fail with
  `failed to update pull request: <err>`. On success set `status.scmSyncedSpecDigest` to the current digest and
  emit the `PullRequestUpdated` Event (PR-60). Edits made to the title or description on the SCM by others are not
  detected: once Synced, the controller does not call *update pull request* again until `spec.title` or
  `spec.description` changes. In particular, periodic re-evaluations of an unchanged open pull request MUST NOT
  call *update pull request*. Adopting an existing SCM pull request (PR-26 with an empty digest) does call it.
- **PR-29** No other SCM write happens in the live lane. *Close pull request* is never called here.

## Labels

`spec.labels` is the desired set of SCM labels (not Kubernetes labels). `status.appliedLabels` records the labels
the promoter put on the pull request and still manages. Labels that the promoter did not put there (*third-party
labels*) MUST NOT be removed or recorded.

- **PR-40** *Refresh from the SCM* (PR-26, only when the provider reports labels): let `managed` = the union of
  `spec.labels` and the current `status.appliedLabels`. If `managed` is empty, `status.appliedLabels` becomes
  absent. Otherwise it becomes the labels the SCM reported that are in `managed`, sorted in byte order (absent if
  none). Labels in `managed` that were removed on the SCM therefore drop out and are added again by PR-41.
- **PR-41** *Sync* (PR-26, when the label sets are not equal after PR-40): `toRemove` = labels in
  `status.appliedLabels` but not in `spec.labels`; `toAdd` = labels in `spec.labels` but not in
  `status.appliedLabels`; both sorted in byte order. If `toRemove` is not empty call *remove labels* with it (on
  error fail with `failed to remove pull request labels: <err>`). Then, if `toAdd` is not empty, call *add labels*
  with it (on error fail with `failed to add pull request labels: <err>`). On success set `status.appliedLabels`
  to a copy of `spec.labels` in spec order (absent if `spec.labels` is absent or empty).
- **PR-42** When the label sets are equal after PR-40, no label operation is called. A merge (PR-27) skips label
  sync. A create (PR-24) does not sync labels in the same evaluation; they are applied at the next evaluation that
  reaches PR-26: the next spec change (PR-80 item 2; PR-22 does not skip while the label sets differ, and the
  ChangeTransferPolicy normally changes `spec.commit.message` right after the create, `change-transfer-policy.md`
  CTP-49) or else the periodic one (PR-81, with the live requeue setting of `common.md` C-11). An implementation
  MAY apply them sooner, for example in the evaluation that created the pull request.

## Merge commit message

- **PR-30** The message passed to *merge pull request* is `spec.commit.message` with the trailer
  `Pull-request-merge-time: <time>` added, where `<time>` is the current time in RFC 3339 form with whole seconds
  (for example `2026-12-18T10:00:00Z`; UTC with `Z` is recommended). The trailer is added the way
  `git interpret-trailers --trailer "Pull-request-merge-time: <time>"` does with no git configuration, and the
  result has leading and trailing whitespace removed. In the usual cases:

  | `spec.commit.message` | Message sent |
  | --- | --- |
  | ends with a paragraph of `Key: value` trailer lines | the message, a newline, then the trailer line (appended to that block) |
  | has no trailer paragraph, for example `Subject\n\nBody text\n` | the message, a blank line, then the trailer line |
  | empty | the trailer line alone |

  A message whose last line has no final newline is a git edge case (git 2.43 then appends the trailer directly
  after the last line, with no blank line); the suite does not depend on it. The trailer is added in memory for
  this call only. It MUST NOT be written into `spec.commit.message`, so each
  merge attempt adds one fresh trailer to the stored message.

## Events

All Events are about the PullRequest. The `action` values are for `events.k8s.io/v1` Events and SHOULD be set.

- **PR-60** Events emitted after an SCM step succeeded or a state was detected:

  | When | Type | Reason | Message | Action |
  | --- | --- | --- | --- | --- |
  | PR-12, pull request closed by the controller | `Normal` | `PullRequestClosed` | `Pull Request <name> closed` | `ClosingPullRequest` |
  | PR-28, title/description pushed | `Normal` | `PullRequestUpdated` | `Pull Request <name> updated` | `UpdatingPullRequest` |
  | PR-25, open pull request no longer found | `Warning` | `PullRequestExternallyMergedOrClosed` | `Pull Request <name> (provider ID <id>) was merged or closed directly on the SCM` | `SyncingPullRequestState` |

  `<name>` is `metadata.name`; `<id>` is `status.id`.
- **PR-61** Failure Events. They are emitted only if the `Ready` condition at the start of the evaluation was
  absent or had `status: "True"`, so retries of a failing step do not repeat them:

  | When | Type | Reason | Message | Action |
  | --- | --- | --- | --- | --- |
  | PR-24, create failed | `Warning` | `PullRequestCreateFailed` | `Failed to create pull request <name> on SCM: <err>` | `CreatingPullRequest` |
  | PR-27, merge call failed | `Warning` | `PullRequestMergeFailed` | `Failed to merge pull request <name> on SCM: <err>` | `MergingPullRequest` |

  `<err>` is the operation's error without the `failed to ... pull request: ` prefix.
- **PR-62** The Ready transition Event of rule C-42. An implementation MAY skip it when the failure was an API
  write conflict. The controller emits no other Events (in particular no `PullRequestMerged` or
  `PullRequestCreated` Event; the ChangeTransferPolicy controller emits `PullRequestCreated` on its own object).

## Status and the Ready condition

- **PR-70** After each evaluation of an existing PullRequest, write its status as rules C-30 to C-34 say, with no
  child readiness: `Ready` is `True`/`ReconciliationSuccess`/`Reconciliation successful` when the evaluation
  succeeded (including PR-10, PR-11, PR-21 and PR-22), else `False`/`ReconciliationError`/
  `Reconciliation failed: <error description>` with the descriptions given in this file. The write MUST include
  every status field as the evaluation left it. If the object is gone by then (for example after PR-11), skip the
  write. Server-side apply of the status subresource with field manager
  `promoter.argoproj.io/pullrequest-controller` and forced ownership is the recommended way.
- **PR-71** *Rejected status write.* As `common.md` C-37 says (only the `Ready` condition is written; recommended
  field manager `promoter.argoproj.io/pullrequest-controller-fallback`, C-56). The evaluation then counts as
  failed.
- **PR-72** Status fields this controller writes, besides PR-70's:

  | Field | Written by |
  | --- | --- |
  | `status.id` | PR-24 (new ID), PR-26 (found ID) |
  | `status.state` | PR-12, PR-24, PR-25, PR-26, PR-27 |
  | `status.prCreationTime` | PR-24 (controller clock), PR-26 (SCM's creation time) |
  | `status.url` | PR-24, PR-26 |
  | `status.mergedTargetSha` | PR-12, PR-27. Never replaced or cleared once set. |
  | `status.scmSyncedSpecDigest` | PR-24, PR-28 |
  | `status.appliedLabels` | PR-40, PR-41 |
  | `status.externallyMergedOrClosed` | never set; a value already present is kept as it is |

  All other status fields keep their stored values.

## When to evaluate

- **PR-80** Evaluate a PullRequest soon after:
  1. it is created;
  2. its `metadata.generation` changes (any spec change);
  3. `metadata.deletionTimestamp` becomes set;
  4. its stored status changes from not Terminal to Terminal (also when someone else writes the status, for
     example sets `status.state: closed`);
  5. it is Terminating and its stored status changes from not Finalized to Finalized;
  6. it is Terminating and the number of entries in `metadata.finalizers` changes;
  7. the ChangeTransferPolicy controller asks for it (PR-83).
- **PR-81** After a successful evaluation that ended in PR-22, PR-24, PR-25, PR-27 or PR-26's normal end,
  evaluate the PullRequest again after the ControllerConfiguration's current
  `spec.pullRequest.workQueue.requeueDuration` (rule C-11; zero means no periodic evaluation). If that value
  cannot be read, the evaluation fails with `failed to get pull request requeue duration: <reason>`. The
  deletion lane and PR-21 do not schedule periodic evaluations; they rely on PR-80.
- **PR-82** Each step that needs a follow-up MUST get it without waiting for the periodic evaluation: PR-25 and
  PR-27 make the object Terminal (PR-80.4), PR-21 makes it Terminating (PR-80.3), and PR-12 makes it Finalized
  (PR-80.5). The whole chain (merge or close, delete, record the outcome, remove our finalizer) MUST finish within
  30 seconds when the SCM answers, whatever the requeue setting.
- **PR-83** When `change-transfer-policy.md` CTP-45 says the ChangeTransferPolicy controller wakes its
  PullRequests (the policy's proposed and active dry SHAs are equal while its `status.pullRequest` shows an open
  pull request with an ID), each non-Terminating PullRequest the policy owns MUST be evaluated soon, without the
  object being changed. With requeue set to 1 hour, a pull request merged on the SCM outside the promoter MUST
  lead to the PullRequest being deleted within 30 seconds of the ChangeTransferPolicy noticing the merge.
- **PR-84** Changes that are none of PR-80's MUST NOT lead to an SCM call before the next periodic evaluation. In
  particular, status writes by other parties (for example a changed `status.url`) and the controller's own status
  writes MUST NOT. (Evaluating anyway would call *find open pull request*, because PR-22 does not apply when
  `metadata.generation` equals `status.observedGeneration`.)
- **PR-85** Failed evaluations are retried as rules C-35 and C-15 say, using the back-off configured in
  `spec.pullRequest.workQueue.rateLimiter` (`controller-configuration.md`, "Rate limiters"). For example a merge
  the SCM refuses is retried at that pace until it succeeds. The rate limiter and `maxConcurrentReconciles` are
  start-up settings (`common.md` C-13): later changes MAY be ignored until a restart, as the original does.

## Rules the API server enforces

The CRD's validation rules reject some writes before the controller sees them. The controller relies on them and
MUST NOT try to break them. Messages are exact.

| Rule | Message |
| --- | --- |
| On create and update, `spec.state` must be `open` unless `status.id` is set. | `Cannot transition to 'closed' or 'merged' state when status.id is empty` |
| `spec.targetBranch` and `spec.sourceBranch` cannot change. | `field is immutable` |
| Branches must not start with `-` or contain `:` or `..`. | `branch must not start with '-'`, `branch must not contain ':'`, `branch must not contain '..'` |
| `status.mergedTargetSha` only with `status.state: merged`. | `mergedTargetSha may only be set when status.state is merged` |
| No `status.mergedTargetSha` with `merged-or-closed` or `unknown`. | `mergedTargetSha may not be set when status.state is merged-or-closed or unknown` |
| `status.mergedTargetSha` cannot be changed or removed once set. | `mergedTargetSha is immutable once set` |
| `spec` cannot change once `status.state` is `merged`, `closed` or `merged-or-closed`. | `spec is immutable once status.state is merged, closed, or merged-or-closed` |
| `status.state` cannot change once it is `merged`, `closed` or `unknown`. | `status.state is immutable once merged, closed, or unknown` |
| `status.url` must be empty or an `http`/`https` URL. | `must be a valid URL` |

So `status.state` may move `open` → `merged-or-closed` → `merged`, `closed` or `unknown`, but never out of
`merged`, `closed` or `unknown`. Writing `spec.state: closed` while `status.state` is still `open` is allowed.

## Several PullRequest objects for one SCM pull request

The controller treats each PullRequest object on its own. Because PR-26 adopts whatever open pull request *find
open pull request* returns for the branches, two objects with the same repository and branches end up tracking the
same SCM pull request. When it is closed on the SCM, both see it missing (PR-25), are deleted, and both record
`closed` in the deletion lane. Detecting and resolving duplicate objects ("found more than one open PullRequest")
is the ChangeTransferPolicy controller's job (`change-transfer-policy.md` CTP-29). What *find open pull request*
returns when the SCM has several open pull requests for the same branches is defined in `scm.md` SCM-21.

## Notes on the original

These describe how the original behaves where it is accidental or easy to miss. They are part of the spec.

- **PR-90** A `status.state: merged` object whose SCM pull request is reported `closed` (PR-12) stays stuck
  Terminating with `Ready` `False` until someone removes our finalizer by hand. Likewise PR-13.
- **PR-91** In the live lane PR-26 writes `status.state: open` whatever the stored value. If an outside party set
  `unknown` on a live object, that write is rejected by the API server and PR-71 applies. The same happens in
  PR-12 when `status.state` is `merged` (no SHA yet) and *get pull request* reports "not found": the write of
  `unknown` is rejected, and the retries repeat it.
- **PR-92** If *create pull request* succeeds but the URL lookup fails, `status.id`, `status.state` and
  `status.prCreationTime` are written without `status.url` and without a digest; the next evaluation finds the pull
  request, fills the URL and calls *update pull request* (empty digest).
- **PR-93** `status.prCreationTime` holds the controller's clock right after a create and is replaced by the SCM's
  creation time at the next evaluation that finds the pull request.
- **PR-94** The controller makes at most one SCM read (*find open pull request* or *get pull request*) and at most
  one of *create*, *update*, *merge* or *close* per evaluation, plus the URL lookup (no HTTP request, `scm.md`
  SCM-70) and label operations.
- **PR-95** *Call-count rules and the suite.* PR-10, PR-11, PR-15, PR-22, PR-28, PR-42, PR-84 and PR-94 limit which
  SCM operations an evaluation may call. They are MUST rules: they keep the promoter within SCM rate limits. The
  suite checks them from the SCM server's request log, which tags each provider API request with its repository and
  the operation of the table in "SCM operations" it belongs to: PR-10 and PR-15 for a PullRequest that another
  finalizer keeps, PR-22 for changes to `spec.commit.message` or `spec.mergeSha` alone, PR-28 across periodic
  evaluations, PR-42 for labels, and PR-84 for status-only writes. PR-11 and PR-94 are not checked: the log cannot
  tell which evaluation sent a request.

## Cross-file notes

- `change-transfer-policy.md`: what it writes into PullRequest objects (CTP-47 to CTP-52: names, owner references,
  the `changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer` finalizer, `spec.*`), when it sets
  `spec.state` to `merged` (CTP-55; it never sets `closed`), and the wake-up of PR-83 (CTP-45).
- `git-repository.md`: a GitRepository is not deleted while PullRequests reference it (GR-4).
- `scm.md`: the operations above, including archived repositories (SCM-32: *get pull request* reports an open pull
  request in an archived repository as `closed`, so deletion records `closed` without calling *close*) and providers
  that merge asynchronously (SCM-33, Azure DevOps; PR-12's `open`/`merged` row).
