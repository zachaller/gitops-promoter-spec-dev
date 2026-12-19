# ChangeTransferPolicy controller

A `ChangeTransferPolicy` (CTP) moves changes from one *proposed* branch onto one *active* branch of a git
repository. The hydrator writes rendered manifests to the proposed branch (`<env>-next`); the active branch is
what is deployed. For each CTP the program:

- reads both branch tips and reports them, with their dry (source) commit metadata, in `status.proposed` and
  `status.active`;
- collects the commit statuses (gates) configured for each side;
- keeps one `PullRequest` object that asks for the proposed branch to be merged into the active branch, and
  sets it to `merged` when every proposed gate passes and auto-merge is on;
- resolves merge conflicts on the proposed branch by an "ours" merge;
- records each promotion in a git note when its PullRequest is deleted after the merge;
- keeps a `ChangeTransferPolicyHistory` object and works with `RestoreActiveCommit` objects.

CTPs are normally created by the PromotionStrategy controller (`promotion-strategy.md`, PS-20), but a CTP
created by hand MUST work the same way (it just has no PromotionStrategy).

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_changetransferpolicies.yaml`,
`..._pullrequests.yaml`, `..._commitstatuses.yaml`, `..._changetransferpolicyhistories.yaml`,
`..._restoreactivecommits.yaml`, `..._promotionstrategies.yaml`, `..._gitrepositories.yaml`,
`..._controllerconfigurations.yaml`.

Git mechanics (cloning, fetching, reading branch tips, commit metadata, `hydrator.metadata`, hydrator notes,
promotion-history notes, trailers, the "ours" merge) are defined in `git.md`. This file says *when* they are
used and what is done with the result. The PullRequest controller (`pull-request.md`) turns PullRequest objects
into SCM pull requests; this file says what the CTP writes into them.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| ChangeTransferPolicy | read; update `metadata.finalizers`; write `status` | all of `spec`; `metadata.labels`, `metadata.ownerReferences`, `metadata.deletionTimestamp`; `status` |
| PullRequest | create; update (only the fields of CTP-50); read `status` | see CTP-50 |
| ChangeTransferPolicyHistory | create, update, delete (only its own) | see CTP-15 |
| CommitStatus | read only | `metadata.labels["promoter.argoproj.io/commit-status"]`, `spec.sha`, `spec.phase`, `spec.url`, `spec.description` |
| RestoreActiveCommit | create, delete; read | `spec.promotionStrategyRef.name`, `spec.branch`, `spec.sha`, `status.activeSha`, `status.restoredFrom`, `metadata.deletionTimestamp` |
| PromotionStrategy | read only | the whole object (template data, CTP-T2) |
| GitRepository, ScmProvider, ClusterScmProvider, Secret | read only | as `common.md` C-80 to C-84 say, to reach the repository |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.changeTransferPolicy.workQueue.requeueDuration`, `spec.pullRequest.template` |

## Terms

| Term | Meaning |
| --- | --- |
| `C` | The CTP being evaluated, in namespace `N`. |
| *active branch* `A` | `C.spec.activeBranch`. |
| *proposed branch* `P` | `C.spec.proposedBranch`. |
| *active path* | `C.spec.activePath`, possibly empty. |
| *metadata path* | `hydrator.metadata` if the active path is empty, otherwise `<activePath>/hydrator.metadata` (`git.md` GIT-20). |
| *PR labels* | The three labels `promoter.argoproj.io/promotion-strategy: SafeLabel(C.metadata.labels["promoter.argoproj.io/promotion-strategy"])` (empty value if `C` has no such label), `promoter.argoproj.io/change-transfer-policy: SafeLabel(C.metadata.name)`, `promoter.argoproj.io/environment: SafeLabel(A)`. |
| *C's PullRequests* | The PullRequest objects in `N` that carry all three PR labels with exactly those values (other labels are ignored). |
| *owning PS* | The PromotionStrategy named by the owner reference of `C` that has `kind: PromotionStrategy` and `controller: true`. `C` may have none. |
| *RACs for C* | RestoreActiveCommits in `N` that are not Terminating and whose CTP name for (`spec.promotionStrategyRef.name`, `spec.branch`) is `C.metadata.name` (PS-20 naming: `SafeName(psName + "-" + branch)`). Ones with an empty `promotionStrategyRef.name` or `branch` select no CTP. |
| *CTP-on-PR finalizer* | `changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer` |
| *cleanup finalizer* | `changetransferpolicy.promoter.argoproj.io/finalizer` (on the CTP itself) |
| *Finalized* PR | As in `pull-request.md` (Terms): `status.id` empty; or `status.state` is `closed` or `unknown`; or `status.state` is `merged` and `status.mergedTargetSha` is non-empty. |
| *field manager* | `promoter.argoproj.io/changetransferpolicy-controller` |

## Finalizer and deletion

- **CTP-1** While `C` is not Terminating, it MUST carry the cleanup finalizer. If it is missing, add it (a
  metadata update of `C`) before anything else in the evaluation. If that update fails the evaluation fails
  with `failed to add finalizer: <cause>`.
- **CTP-2** When `C` is Terminating and still carries the cleanup finalizer:
  1. Delete the ChangeTransferPolicyHistory named in CTP-15 (already gone is fine). Error:
     `failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: failed to delete ChangeTransferPolicyHistory "<name>": <cause>`.
  2. For each of C's PullRequests that still exists and carries the CTP-on-PR finalizer, remove that finalizer
     (leave every other field and finalizer as it is). Errors: `failed to clean up PullRequest finalizers for
     deleted ChangeTransferPolicy: failed to list PullRequests for ChangeTransferPolicy deletion cleanup: <cause>`,
     `... failed to remove PullRequest finalizer for "<pr name>": <cause>`.
  3. Remove the cleanup finalizer from `C` (`failed to remove finalizer: <cause>`).

  Nothing else happens: no git access, no PullRequest is created, changed (apart from step 2) or merged, and no
  promotion-history note is written. The PullRequests are then deleted by Kubernetes garbage collection through
  their owner reference (CTP-50), and the PullRequest controller closes them on the SCM (`pull-request.md`).
- **CTP-3** When `C` is Terminating without the cleanup finalizer, do nothing.

## Evaluation

To *evaluate* a CTP `C`, after CTP-1 to CTP-3:

- **CTP-10** Check the instance ID (rule C-25). On drift the evaluation fails.
- **CTP-11** Create or update the ChangeTransferPolicyHistory (CTP-15).
- **CTP-12** Get access to the repository named by `C.spec.gitRepositoryRef.name` in `N` and bring the local
  copy up to date, including both notes refs (`git.md` GIT-5, GIT-10, GIT-41, GIT-51). Errors (each followed by
  `: <cause>`; for the first, `<cause>` is a `common.md` C-82 description):
  `failed to get ScmProvider and secret for repo "<repo>"`, `failed to create git auth provider for ScmProvider
  "<provider name>"`, `failed to get GitRepository`, `failed to clone repo "<repo>"`, `failed to fetch git notes`.
- **CTP-13** Handle a PullRequest that is being deleted (CTP-30). Error: `failed to handle PR finalizer removal: <cause>`.
- **CTP-14** Compute the branch state (CTP-20 to CTP-28). Error: `failed to calculate ChangeTransferPolicy status: <cause>`.
- **CTP-16** Emit the promotion lifecycle Events (CTP-61), comparing the status read at the start of this
  evaluation with the one just computed.
- **CTP-17** Restore handling: delete superseded RACs (CTP-35, error `failed to delete superseded
  RestoreActiveCommits: <cause>`), adopt a restore tip (CTP-36, error `failed to adopt restore tip as
  RestoreActiveCommit: <cause>`), and compute the restore gate (CTP-37, error `failed to evaluate revert gate: <cause>`).
- **CTP-18** Resolve conflicts (CTP-40). If an "ours" merge was pushed, the evaluation ends here as a success
  (no PullRequest is touched) and `C` MUST be evaluated again within 1 second.
- **CTP-19** Create or update the PullRequest (CTP-45 to CTP-52). Error: `failed to set promotion state: <cause>`.
- **CTP-19a** Auto-merge (CTP-55). Error: `failed to merge pull requests: <cause>`.
- **CTP-19b** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34).
  *Child readiness* (rule C-33) applies with `<Kind>` = `PullRequest` and `<not-ready reason>` =
  `PullRequestNotReady`. The child is the PullRequest that CTP-45..52 produced or left (as the API server
  returned it), then the PullRequest that CTP-55 looked at (as the API server returned it). Apply C-33 to each
  in that order; a not-ready result from the second replaces one from the first, and a not-ready result from
  the first stands if the second is ready. With no such PullRequest, rule C-32's success values apply.
- **CTP-19c** If any step fails, the evaluation fails (rule C-31). Changes already made (git pushes, objects
  written) stay. The status written with the failure holds every field this evaluation had already computed
  before the failing step; the other fields keep their previous values. For example, if the proposed branch
  does not exist, `status.active` and `status.proposed` are unchanged; if the label expression fails, the new
  `status.active` and `status.proposed` are written.

## The ChangeTransferPolicyHistory object

- **CTP-15** The CTP keeps one ChangeTransferPolicyHistory (CTPH) in `N`:
  - `metadata.name`: the *history name* of `C.metadata.name`: take the last 245 characters of the CTP name (all
    of it if shorter), strip leading `-` (use `x` if nothing is left), then append `-history`.
  - `metadata.labels`: every label of `C`, plus `promoter.argoproj.io/change-transfer-policy:
    SafeLabel(C.metadata.name)`, plus `promoter.argoproj.io/instance-id` as rule C-24 says.
  - `metadata.ownerReferences`: exactly one entry pointing to `C` (`kind: ChangeTransferPolicy`, `controller:
    true`, `blockOwnerDeletion: true`).
  - `spec.gitRepositoryRef.name`, `spec.activeBranch`: copied from `C`; `spec.activePath`: copied from `C`, left
    out when empty.

  Create it or update it to match on every evaluation (server-side apply with the field manager and forced
  ownership is recommended). Its `status` is written by the CTPH controller (`change-transfer-policy-history.md`).
  Error: `failed to apply ChangeTransferPolicyHistory "<name>": <cause>`.

## Branch state: `status.active` and `status.proposed`

- **CTP-20** Read the tip of `P` and the tip of `A` from the remote (`git.md` GIT-12). Errors:
  - `P` cannot be read: `failed to get SHAs for proposed branch "<P>": <cause>`. If the cause says the remote
    ref does not exist (the cause contains `couldn't find remote ref`, `git.md` GIT-14), append
    ` (this branch may not exist yet - check if your hydrator is running and has processed this branch)`.
  - `A` cannot be read: `failed to get SHAs for active branch "<A>": <cause>`.
- **CTP-21** With `pSha` = tip of `P` and `aSha` = tip of `A`, set (failures wrap as `failed to set commit
  metadata: <cause>`):
  - `status.active.dry` = the dry metadata of commit `aSha` with the CTP's active path (`git.md` GIT-20 to
    GIT-23). When the file is absent the result is empty (no `sha`); a malformed file fails the step.
  - `status.proposed.dry` = the same, at commit `pSha`.
  - `status.active.hydrated` = commit metadata of `aSha` (`sha`, `commitTime`, `author`, `subject`, `body`;
    `git.md` GIT-30), with these lines removed from `body`: every line that starts with one of `Pull-request-id`,
    `Pull-request-source-branch`, `Pull-request-target-branch`, `Pull-request-creation-time`,
    `Pull-request-merge-time`, `Pull-request-url`, `Commit-status-active-`, `Commit-status-proposed-`,
    `Sha-hydrated-active`, `Sha-hydrated-proposed`, `Sha-dry-active`, `Sha-dry-proposed`,
    `Promoter-merge-commit-snapshot-mismatch`, `Promoter-restored-from`, `Promoter-restore-unblocked-at`
    (plain prefix match, case-sensitive); the remaining lines are joined with `\n` and trimmed of surrounding
    white space.
  - `status.proposed.hydrated` = commit metadata of `pSha`, body unchanged (trailer lines included).
  - The `hydrated` objects therefore have exactly `sha`, `commitTime`, `author` (name only), `subject` and `body`;
    `repoURL` and `references` are never set on them. The `dry` objects have the fields of GIT-22 (`sha`,
    `commitTime`, `repoURL`, `author`, `subject`, `body`, `references`), copied from the metadata file without
    any trailer stripping. `promotion-strategy.md` PS-30 copies these objects unchanged into
    `PromotionStrategy.status.environments[].active` / `.proposed`, which is where `git-commit-status.md` (GCS-10)
    and the other gates read them.
  - `status.proposed.note` = `{drySha: <d>}` where `<d>` is the dry SHA of the hydrator note found for `pSha`
    with expected dry SHA `status.proposed.dry.sha` (`git.md` GIT-42: the tip's own note, else a first-parent walk
    of at most 32 commits). Left out when no note is found, also when an earlier evaluation had set it.
- **CTP-22** *Missing proposed metadata.* If `status.proposed.dry.sha` is empty and `pSha` ≠ `aSha`, the
  evaluation fails with this exact message (before the `failed to calculate ChangeTransferPolicy status:` prefix
  of CTP-14 is added):
  `proposed branch "<P>" has hydrated commit <pSha> but no dry SHA from "<metadata path>" on that commit`,
  followed by `; ensure the hydrator writes hydrator.metadata under activePath "<activePath>"` when the active
  path is non-empty, followed by ` (git note reports dry SHA <d>, confirming hydration ran)` when
  `status.proposed.note.drySha` is non-empty. Also emit the Warning Event `MissingProposedHydratorMetadata`
  (CTP-60). An empty `status.active.dry.sha` is normal (nothing promoted yet) and not an error.

## Commit statuses

- **CTP-25** For each side `S` in (active, proposed), in that order, build `status.<S>.commitStatuses` from
  `C.spec.<S>CommitStatuses`, one entry per selector, in selector order. For a selector with key `K`, list the
  CommitStatuses **in all namespaces** whose label `promoter.argoproj.io/commit-status` equals `K` exactly and
  whose `spec.sha` equals `status.<S>.hydrated.sha`:
  - exactly one match `M`: `{key: K, phase: M.spec.phase (or "pending" if empty), url: M.spec.url, description:
    M.spec.description}` (empty `url`/`description` are left out);
  - none: `{key: K, phase: "pending", description: "Waiting for status to be reported"}`;
  - more than one: `{key: K, phase: "pending"}`, and the side has a *too-many* error for `K`.

  The phase is read from `spec.phase`, never from the CommitStatus's `status`. An empty selector list gives an
  empty (absent) list.
- **CTP-26** If the active side has a too-many error, the list for the active side is still set, and the
  evaluation fails with `failed to set active commit status state: <msg>` (the proposed side is not
  recomputed). If only the proposed side has one: `failed to set proposed commit status state: <msg>`. When
  several keys of one side have the error, `<msg>` names the last of them in selector order. `<msg>` is
  `there are too many matching SHAs for the '<K>' commit status: ` followed by the matches as `<ns>/<name>`,
  separated by `, `; after two of them, if more remain, it ends with `, and <n> more...` instead of listing them.
  Examples: `... status: ns/a, ns/b`; `... status: ns/a, ns/b, and 2 more...`. The order of the matches is the
  order the API server lists them in. Also emit the Warning Event `TooManyMatchingSha` (CTP-60).

## Pull request status

- **CTP-28** Set `status.pullRequest` from C's PullRequests:
  - none: leave `status.pullRequest` as it was (the last known pull request stays visible);
  - more than one: the evaluation fails with `failed to set pull request status state: found more than one open
    PullRequest: <names>` (see CTP-29);
  - one, with empty `status.id` and empty `status.state`: remove `status.pullRequest`;
  - one, otherwise: set `status.pullRequest.id`, `.state`, `.prCreationTime`, `.url`, `.mergedTargetSha` to the
    PullRequest's `status` values (other fields of `status.pullRequest` keep their old values). If that
    PullRequest is Terminating, carries the CTP-on-PR finalizer and is Finalized, `C` MUST be evaluated again
    right after this evaluation's status write (so CTP-30 can release it).
- **CTP-29** *Too many PullRequests.* Wherever this file lists C's PullRequests and finds more than one, the step
  fails with `found more than one open PullRequest: <names>`, where `<names>` are the object names, each once,
  joined with `, ` in an order of the implementation's choosing; with more than three, only three of them are
  listed, followed by ` and <n> more`, where `<n>` is the number not listed (example: `found more than one open
  PullRequest: a, b, c and 2 more`). The program never
  deletes or merges a PullRequest to resolve this; it keeps failing until someone removes the extra objects.
  CTP-30, CTP-28 and CTP-55 all apply this rule.

## When a PullRequest is being deleted

The PullRequest controller deletes a PullRequest object once its SCM pull request is merged or closed, records
the outcome in its status, and removes its own finalizer (`pull-request.md`). The CTP-on-PR finalizer keeps the
object around until the CTP has recorded the promotion.

- **CTP-30** List C's PullRequests. None: nothing to do. More than one: CTP-29. One: read it fresh (`L`). If `L`
  is not Terminating or does not carry the CTP-on-PR finalizer, nothing to do. Otherwise:
  1. *History note.* If `L.status.state` is `merged`, `L.status.mergedTargetSha` (`M`) is non-empty, and commit
     `M` has no promotion-history note yet (`git.md` GIT-51: an empty or invalid note counts as none),
     write one as CTP-31 says. If that fails, emit the Warning Event `PromotionHistoryNoteFailed` (CTP-60) and
     fail with `failed to write promotion history note for PullRequest "<L name>": <cause>`. After a note was
     written, the CTPH of CTP-15 MUST be evaluated soon (the note push triggers no webhook).
  2. *Release.* Remove the CTP-on-PR finalizer from `L` (leave everything else) only if all hold:
     `C.status.pullRequest` (as stored at the start of this evaluation) is present; its `id`, `state` and
     `mergedTargetSha` equal those of `L.status`; and `L` is Finalized. Otherwise keep it; a later evaluation
     releases it (CTP-28 asks for one). Error: `failed to remove CTP finalizer from PullRequest: <cause>`.
     The CTP-on-PR finalizer is written with the CTP's field manager (CTP-50). If another field manager also
     owns that finalizer entry (for example after a manual edit or a restore from a backup), the release MAY
     leave it in place, as a server-side apply that leaves it out does; the suite does not test that case.
- **CTP-31** *Note content.* Write the note with `git.md` GIT-52, with merge commit `M`, the message
  `L.spec.commit.message` and the CTP's active path. When GIT-52 step 4 replaces the proposed SHAs, emit the
  Warning Event `PromotionHistoryNoteMergeCommitSnapshotMismatch` (CTP-60), where `<old>` is the first
  `Sha-dry-proposed` value of the message's trailers (empty if none) and `<D>` the merge commit's dry SHA. A
  message without trailers writes no note and is not an error.

## Restore handling

A RestoreActiveCommit (RAC, `restore-active-commit.md`) writes a *restore commit* on the active branch. The tip
of `A` is a *restore tip* when its promotion-history note (or, if the note is absent/empty/invalid, its commit
trailers) has `Promoter-restored-from`. It is *unblocked* when its note has `Promoter-restore-unblocked-at`. Its
*blocked dry SHA* is the dry SHA in the metadata path of its first parent (empty if none). These are defined in
`restore-active-commit.md`, RAC-40.

- **CTP-35** *Superseded RACs.* If `status.active.hydrated.sha` (`T`) is non-empty, for each RAC for C with a
  non-empty `status.activeSha` (`R`) ≠ `T`: if `R` is a strict ancestor of `T`, emit the Event `RestoreSuperseded`
  (CTP-60) and delete the RAC (already gone is fine). If `R` is not in the local copy at all (git reports `Not a
  valid object name`, `Not a valid commit name` or `not our ref`), leave the RAC. Other git errors fail the step.
  An `R` that the CRD allows but that cannot name a commit of this repository (a 64-digit SHA in a SHA-1
  repository, or the SHA of a tree or blob) MAY either leave the RAC or fail the step: git's message for it
  depends on the command used. The suite does not test such values.
- **CTP-36** *Adopt a restore tip.* If `T` is non-empty, there are no RACs for C, `T` is a restore tip that is not
  unblocked, its `Promoter-restored-from` value `F` is non-empty, and `C` has an owning PS, create a RAC in `N`:
  - `metadata.name`: `SafeName(C.metadata.name + "-restore-" + F)`;
  - `metadata.labels`: `promoter.argoproj.io/promotion-strategy: SafeLabel(<owning PS name>)`,
    `promoter.argoproj.io/change-transfer-policy: SafeLabel(C.metadata.name)`,
    `promoter.argoproj.io/environment: SafeLabel(A)`, plus instance-id as rule C-24 says;
  - `spec`: `promotionStrategyRef.name: <owning PS name>`, `branch: A`, `sha: F` (`blockEnvironment` not set).

  If it already exists, that is fine. After creating it, emit the Event `RestoreAdopted` (CTP-60). If the owning
  PS reference exists but the PS cannot be read: error `failed to get PromotionStrategy "<name>" in namespace "<N>": <cause>`.
- **CTP-37** *Restore gate.* If some RAC for C has `status.restoredFrom` ≠ `spec.sha`, the gate is *pending*.
  Otherwise the gate is the restore state of `T` (restore tip or not, unblocked or not, blocked dry SHA).

## Conflict resolution

- **CTP-40** If `status.proposed.hydrated.sha` ≠ `status.active.hydrated.sha` and `P` conflicts with `A`
  (`git.md` GIT-55), write the conflict resolution merge on `P` (`git.md` GIT-60 without an active path, GIT-61
  with one) and push it. Then emit the Event `ResolvedConflict` (CTP-60) and end the evaluation (CTP-18). Errors:
  `failed to git merge for conflict resolution: failed to check for conflicts between branches "<P>" and "<A>":
  <cause>` and `failed to git merge for conflict resolution: failed to merge branches "<P>" and "<A>" with 'ours'
  strategy: <cause>`.

## Creating and updating the PullRequest

- **CTP-45** *Nothing to promote.* If `status.proposed.dry.sha` equals `status.active.dry.sha` (both empty counts
  as equal), do not create or change any PullRequest. Instead, if `C.status.pullRequest` (as just computed) has a
  non-empty `id` and `state: open`, *wake* each of C's PullRequests that is not Terminating: ask the PullRequest
  controller to evaluate it soon without changing the object (this is `pull-request.md` PR-83; it lets the
  PullRequest controller notice that the SCM pull request was merged). Stop this step.
- **CTP-46** *Held by a restore.* Do not create or change any PullRequest (stop this step, no error) if:
  - the restore gate is pending; or
  - `T` is a restore tip, not unblocked, with a non-empty blocked dry SHA equal to `status.proposed.dry.sha`; or
  - `T` is a restore tip (blocked or not) and `status.proposed.hydrated.sha` is `T` or an ancestor of `T` (error
    on git failure: `failed to check whether proposed commit is contained in active branch "<A>": <cause>`).
- **CTP-47** *Name.* Read the GitRepository `C.spec.gitRepositoryRef.name` in `N` (`failed to get GitRepository
  "<name>": <cause>`). Take `(owner, repo)` from the first provider block present, checked in this order:
  `github` (`owner`, `name`), `gitlab` (`namespace`, `name`), `forgejo` (`owner`, `name`), `gitea` (`owner`,
  `name`), `fake` (`owner`, `name`), `bitbucketCloud` (`owner`, `name`), `bitbucketDataCenter` (`project`,
  `name`), `azureDevOps` (`project`, `name`). None present: error `failed to get PullRequest name: unsupported git
  repository type`. Let `s` = `<owner>-<repo>-<P>-<A>`.
  - *New name*: `stem` = `s` with every maximal run of characters outside `[a-zA-Z0-9]` replaced by one `-`, then
    lower-cased; `hash` = 32-bit FNV-1a of the UTF-8 bytes of `<GitRepository name>:<P>:<A>` (unsanitized), in
    lower-case hex; then steps 3 to 6 of rule C-50 with this `stem` and `hash`.
  - *Legacy name*: `SafeName(s)` (rule C-50).

  Use the new name, except when it differs from the legacy name, no PullRequest has the new name, and a
  PullRequest with the legacy name exists whose controller owner reference is `C`: then use the legacy name.
- **CTP-48** *Frozen PullRequest.* If a PullRequest with that name exists and either its `status.state` is
  `merged`, `closed` or `merged-or-closed`, or it is Terminating, do not change it. It is still the child for
  CTP-19b.
- **CTP-49** *Commit message.* Render the templates (CTP-T1). If a PullRequest with that name exists (`E`), the
  commit message is `<base>\n\n<trailers>`, where `<base>` is the rendered commit message and `<trailers>` is
  the block below; if `<base>` is empty it is replaced by ``Promote to `<A>` `` (with backticks around `A`).
  If no PullRequest exists yet, the commit message is just `<base>` (no trailers). The trailer block has one line
  `<key>: <value>\n` per key, keys sorted in byte order:

  | Key | Value |
  | --- | --- |
  | `Pull-request-id` | `E.status.id` |
  | `Pull-request-source-branch` | `P` |
  | `Pull-request-target-branch` | `A` |
  | `Pull-request-creation-time` | `E.status.prCreationTime` in RFC 3339 UTC (`0001-01-01T00:00:00Z` if unset) |
  | `Pull-request-url` | `E.status.url` |
  | `Commit-status-active-<key>-phase`, `-url` | for each entry of `status.active.commitStatuses`: its `phase`, its `url` (possibly empty) |
  | `Commit-status-active-<key>-description` | only when the entry's `description` is non-empty: the description as a JSON string literal (`common.md` C-64, quotes included) |
  | `Commit-status-proposed-<key>-phase`, `-url`, `-description` | the same for `status.proposed.commitStatuses` |
  | `Sha-hydrated-active`, `Sha-hydrated-proposed`, `Sha-dry-active`, `Sha-dry-proposed` | `status.active.hydrated.sha`, `status.proposed.hydrated.sha`, `status.active.dry.sha`, `status.proposed.dry.sha` |

  Values may be empty (`Pull-request-url: ` followed by the newline). The message therefore ends with `\n`.
  Example with an empty rendered message, one proposed gate and no active gates (SHAs shortened):
  ```
  Promote to `environment/dev`

  Commit-status-proposed-dependents-successful-phase: success
  Commit-status-proposed-dependents-successful-url: 
  Pull-request-creation-time: 2026-01-02T03:04:05Z
  Pull-request-id: 7
  Pull-request-source-branch: environment/dev-next
  Pull-request-target-branch: environment/dev
  Pull-request-url: http://scm.example/pr/7
  Sha-dry-active: 1111...
  Sha-dry-proposed: 2222...
  Sha-hydrated-active: 3333...
  Sha-hydrated-proposed: 4444...
  ```
- **CTP-50** *The PullRequest object.* Create or update the PullRequest named by CTP-47 in `N` so that it has
  (server-side apply with the field manager and forced ownership is recommended; fields not listed, `status`,
  and others' finalizers MUST be left alone):
  - `metadata.labels`: the three PR labels, plus instance-id as rule C-24 says;
  - `metadata.ownerReferences`: exactly one entry pointing to `C` (`kind: ChangeTransferPolicy`, `controller: true`,
    `blockOwnerDeletion: true`);
  - `metadata.finalizers`: contains the CTP-on-PR finalizer;
  - `spec.gitRepositoryRef.name`: `C.spec.gitRepositoryRef.name`;
  - `spec.title`, `spec.description`: rendered (CTP-T1); `spec.description` left out when empty;
  - `spec.sourceBranch`: `P`; `spec.targetBranch`: `A`;
  - `spec.commit.message`: CTP-49; left out when empty;
  - `spec.mergeSha`: `status.proposed.hydrated.sha`;
  - `spec.state`: the existing PullRequest's `spec.state`, or `open` for a new one. The CTP never sets `closed`;
  - `spec.labels`: if `C.spec.pullRequest.labels.expression` is non-empty, the evaluated list (CTP-L1), left out
    when the list is empty; otherwise the existing PullRequest's `spec.labels` (left out for a new one).

  Error: `failed to apply PullRequest "<name>": <cause>`. When the PullRequest did not exist before, emit the
  Event `PullRequestCreated` (CTP-60).
- **CTP-51** The owning PS (if any) is read for the template data (CTP-T2). If the reference exists but the PS
  cannot be read: `failed to get PromotionStrategy for template: failed to get PromotionStrategy "<name>" in
  namespace "<N>": <cause>`. Template errors (CTP-T3) and label errors (CTP-L2) fail this step; no PullRequest
  is created or changed then.
- **CTP-52** Every time the CTP writes a PullRequest (CTP-50, CTP-55, CTP-30 release) it writes the whole set of
  fields of CTP-50 as they currently are on the object (plus the change), so its ownership of those fields
  stays consistent. CTP-2 and CTP-30 release write the set without the finalizer.

## Auto-merge

- **CTP-55** Set the PullRequest to merged only if all hold, checked in this order (any failure ends the step
  without error):
  1. every entry of `status.proposed.commitStatuses` has phase `success` (an empty list passes);
  2. `C.spec.autoMerge` is true (the CRD default is true);
  3. the restore gate is not pending, and `T` is not a restore tip that is not unblocked;
  4. C's PullRequests are exactly one, `Q` (none: stop; more than one: CTP-29);
  5. `Q.status.state` is `open`; `Q.spec.state` is `open`; `Q.spec.mergeSha` equals `status.proposed.hydrated.sha`;
  6. `Q.status.id` is non-empty. If it is empty this is an error: when `Q` has a `Ready` condition with status
     `False`: `cannot merge PullRequest without an ID: PullRequest not ready: <reason>: <message>`; otherwise
     `cannot merge PullRequest "<Q name>" without an ID`.

  Then set `Q.spec.state` to `merged` (CTP-52; error `failed to apply PR "<Q name>" state to merged: <cause>`)
  and emit the Event `PullRequestMerged` (CTP-60). The PullRequest controller then merges it on the SCM.

## Templates

The template language (syntax, functions, field names, printing, errors) is defined once, in `commit-status.md`
Part 3 (TPL-1 to TPL-10). This section says which templates the CTP renders and with what data.

- **CTP-T1** Title, description and commit message come from the ControllerConfiguration's
  `spec.pullRequest.template.title`, `.description` and `.commitMessage` (read fresh, rule C-11). Each is rendered
  with the data of CTP-T2. The rendered commit message has trailing `\n` characters removed; an empty
  `commitMessage` template renders as empty. Title and description are used exactly as rendered.
- **CTP-T2** *Data.* Templates use the language of `commit-status.md` TPL-1 to TPL-9, without options (TPL-4).
  The data root is a map with two keys:
  - `ChangeTransferPolicy`: the CTP being evaluated, with the status computed in this evaluation;
  - `PromotionStrategy`: the owning PS as stored, or a nil object when there is none. A nil object is false in
    `if`/`with`, and reading a field of it (`{{ .PromotionStrategy.Name }}`) is an execution error (TPL-3; see
    Notes).

  Objects are reached by the field names of TPL-7. Examples:
  `.ChangeTransferPolicy.Spec.ActiveBranch`, `.ChangeTransferPolicy.Status.Proposed.Dry.Sha`,
  `.ChangeTransferPolicy.Status.Active.Dry.RepoURL`, `.ChangeTransferPolicy.Status.Proposed.Dry.References`
  (each element has `.Commit` with `.Sha`, `.RepoURL`, `.Subject`, `.Body`, `.Author`, `.Date`),
  `.ChangeTransferPolicy.Status.PullRequest.ID`, `.PromotionStrategy.Status.Environments` (elements with
  `.Branch`, `.Active`, `.Proposed`, `.PullRequest`, with `.PullRequest.Url`). A time value prints as TPL-5, for
  example `2026-01-02 03:04:05 +0000 UTC`.
- **CTP-T3** Errors: a template that does not parse or fails while running gives the errors of
  `commit-status.md` TPL-6 (`failed to parse template: <cause>`, `failed to execute template: <cause>`). These are
  wrapped as
  `failed to template pull request: failed to render pull request title template: <...>` (or `... description
  template: <...>`) and `failed to template pull request commit message: failed to render pull request commit
  message template: <...>`. The step error of CTP-19 is added in front.
- **CTP-T4** *Default templates.* The ControllerConfiguration shipped in `deploy/base/controllerconfiguration.yaml`
  holds the default templates; the conformance suite installs it. Examples of their output: with active path
  `apps/demo`, proposed dry SHA `bbbbbbb...`, branch `environment/development` and an owning PS, the title is
  ``Promote `apps/demo` (bbbbb) to `environment/development` ``, the description contains
  ``This PR promotes changes to **`environment/development`** (PromotionStrategy `<ps name>`)`` and the commit
  message's first line is `Promote apps/demo (bbbbb) to environment/development`. Without an owning PS the
  description contains ``This PR promotes changes to **`environment/development`**.``

## Pull request labels expression

- **CTP-L1** When `C.spec.pullRequest.labels.expression` is non-empty, evaluate it with the expression language
  of `commit-status.md` Part 4 (EXPR-1 to EXPR-22; the one definition). The environment is *typed* (EXPR-21), so
  unknown variables and fields are compile errors, and has three variables: `Spec` (`C.spec`), `Status`
  (`C.status` as computed in this evaluation) and `PromotionStrategy` (the owning PS, or nil). Field names follow
  `commit-status.md` TPL-7 (Go field names), for example `Status.Proposed.CommitStatuses`, `Spec.ProposedCommitStatuses[0].Key`,
  `PromotionStrategy.Name`. The result MUST be a list whose elements are all strings. It is then validated, in
  this order:
  1. at most 10 elements: `at most 10 labels allowed, got <n>`;
  2. for each element at index `i`, in order: empty → `label at index <i> must not be empty`; more than 50
     Unicode characters → `label "<l>" exceeds maximum length of 50 characters`; contains `\n`, `\r` or NUL →
     `label "<l>" contains invalid characters (newlines and NUL are not allowed)`; equal to an earlier element →
     `duplicate label "<l>"`. (`"<l>"` is the label as a quoted string, `common.md` C-62.)

  Examples: `['lgtm', 'approved']` → those two; `len(Status.Proposed.CommitStatuses) > 0 &&
  all(Status.Proposed.CommitStatuses, {.Phase == 'success'}) ? ['lgtm', 'approved'] : []` → the two labels
  once every proposed gate passes, otherwise none; `flatten([['promoter'], map(Spec.ProposedCommitStatuses,
  {.Key})])` → `promoter` plus one label per key.
- **CTP-L2** Errors, each prefixed by `failed to evaluate pull request labels: failed to evaluate pull request
  labels expression: `:
  - does not compile: `failed to compile expression: <cause>`;
  - fails at run time (for example an index out of range, EXPR-19): `failed to evaluate expression: <cause>`;
  - result not a list: `expression must return []string, got <type>`, where `<type>` is `<nil>` for nil,
    `string`, `bool`, `int`, `float64`, `map[string]interface {}` and so on (Go type names);
  - an element not a string: `expression must return []string, got <type> at index <i>`;
  - validation: `expression returned invalid label names: <message of CTP-L1>`.

## Events

All Events are about `C`. The action column is for Event APIs that carry one; it is not checked.

- **CTP-60**

  | Reason | Type | Message | Action | When |
  | --- | --- | --- | --- | --- |
  | `MissingProposedHydratorMetadata` | Warning | `Proposed branch "<P>" has hydrated commit <pSha> but no dry SHA from "<metadata path>"` | `EvaluatingPromotion` | CTP-22 |
  | `TooManyMatchingSha` | Warning | `There are too many matching SHAs for the active commit status` / `There are too many matching SHAs for the proposed commit status` | `EvaluatingPromotion` | CTP-26 (once per side per evaluation) |
  | `PromotionHistoryNoteFailed` | Warning | `Failed to write promotion history note for Pull Request <L name>: <cause>` | `WritingPromotionHistoryNote` | CTP-30 |
  | `PromotionHistoryNoteMergeCommitSnapshotMismatch` | Warning | `Promotion history merge commit snapshot mismatch for Pull Request <L name>: recorded dry SHA "<old>" but merge commit carries "<D>"; using the merge commit as the source of truth` | `WritingPromotionHistoryNote` | CTP-31 |
  | `RestoreSuperseded` | Normal | `Deleted RestoreActiveCommit <name>; its restore <R> is behind active tip <T>` | `Deleting` | CTP-35 (emitted before the delete) |
  | `RestoreAdopted` | Normal | `Created RestoreActiveCommit <name> for restore of <F> at tip <T>` | `Adopting` | CTP-36 |
  | `ResolvedConflict` | Normal | `Merged <A> into <P> with 'ours' strategy to resolve conflicts` | `ResolvingConflict` | CTP-40 |
  | `PullRequestCreated` | Normal | `Pull Request <pr name> created` | `CreatingPullRequest` | CTP-50 |
  | `PullRequestMerged` | Normal | `Pull Request <pr name> merged` | `MergingPullRequest` | CTP-55 |

  (`"<x>"` is a quoted string, `common.md` C-62. `MissingProposedHydratorMetadata` gives the proposed hydrated SHA
  as computed.)
- **CTP-61** *Promotion lifecycle.* Compare `prev` = the status stored when this evaluation started with `cur` =
  the status computed by CTP-20 to CTP-28 (only when that computation succeeded). Let `pending(s)` =
  `s.proposed.dry.sha` non-empty and ≠ `s.active.dry.sha`. Let `new` = `pending(cur)` and (not `pending(prev)`
  or `prev.proposed.dry.sha` ≠ `cur.proposed.dry.sha`). Emit, in this order:
  1. if `new`: Normal `PromotionStarted`, `Promotion of dry sha <cur.proposed.dry.sha> to environment branch <A>
     started (current active dry sha <cur.active.dry.sha>)`;
  2. if `pending(cur)`: for each entry of `cur.proposed.commitStatuses` in order whose phase is not `success`,
     and (if not `new`) whose phase differs from the phase of the entry with the same key in
     `prev.proposed.commitStatuses` (missing counts as empty): `PromotionBlocked`, `Promotion of dry sha
     <cur.proposed.dry.sha> to environment branch <A> is blocked: commit status "<key>" is <phase>`, type
     `Warning` if the phase is `failure`, otherwise `Normal`;
  3. if `prev.active.dry.sha` and `cur.active.dry.sha` are both non-empty and differ: Normal
     `PromotionCompleted`, `Environment branch <A> promoted to dry sha <cur.active.dry.sha> (previously
     <prev.active.dry.sha>)`.

  Action: `Promoting`. Since `prev` is the stored status, a failed status write makes the next evaluation emit
  the same Events again.
- **CTP-62** The Ready transition Event of rule C-42.

## When to evaluate

- **CTP-70** Evaluate `C` soon after it is created, after each change to its `metadata.generation` or to its
  annotations, and when it becomes Terminating.
- **CTP-71** Evaluate `C` soon (within 10 seconds) after a CommitStatus (any namespace) is created or deleted, or
  updated so that its `spec.phase` changes from or to `success`, its `spec.sha` changes, or its
  `promoter.argoproj.io/commit-status` label changes, when `C.status.active.hydrated.sha` or
  `C.status.proposed.hydrated.sha` (as stored) equals the CommitStatus's old or new `spec.sha` (empty SHAs match
  nothing). Other CommitStatus changes (description, URL) need not trigger an evaluation.
- **CTP-72** Evaluate `C` soon after one of its PullRequests (controller owner reference `C`) is created or deleted,
  or updated so that: its `metadata.generation` changes; the CTP-on-PR finalizer is added or removed; its
  `status.state` or `status.mergedTargetSha` changes; its `status.id` goes from empty to non-empty; its `Ready`
  condition's status changes (missing counts as its own value); or its `Ready` condition's `observedGeneration`
  catches up with `metadata.generation`.
- **CTP-73** Evaluate `C` soon after its ChangeTransferPolicyHistory is deleted (so CTP-15 recreates it).
- **CTP-74** Evaluate `C` soon after a RestoreActiveCommit that selects `C` (Terms, *RACs for C*, ignoring
  Terminating) is created or deleted, or its `status.restoredFrom` or `status.blockedDrySha` changes.
- **CTP-75** Evaluate `C` when the webhook receiver asks for it (`webhook-receiver.md` WH-21, WH-22: within 5
  seconds, without any change to `C`; the receiver writes no annotation or other field), when the PS controller
  nudges it (`promotion-strategy.md` PS-50, also without changing `C`), and as CTP-18 and CTP-28 say. These
  triggers are independent of CTP-70: an annotation change made by a user or tool (the suite sets one to force an
  evaluation) triggers an evaluation by CTP-70, not by the receiver.
- **CTP-76** After a successful evaluation, evaluate `C` again after the ControllerConfiguration's current
  `spec.changeTransferPolicy.workQueue.requeueDuration` (rule C-11), except after CTP-18. If that value cannot be
  read the evaluation fails with `failed to get global promotion configuration: <cause>`. It MAY evaluate more
  often.
- **CTP-77** After a failed evaluation, retry as rule C-35 says.

## Notes

- *CommitStatuses from any namespace.* CTP-25 does not restrict the CommitStatus search to `N`. A CommitStatus
  with the same key and SHA in another namespace counts (and can cause a too-many error).
- *Commit status error keeps going for one side only.* On an active-side too-many error the proposed side is not
  recomputed and keeps its previous value in the written status (CTP-19c).
- *Trailers only on updates.* A PullRequest's first write has no trailers (CTP-49). A PullRequest that is merged
  before any second evaluation has a commit message without trailers, so CTP-31 writes no note for it.
- *Creation time trailer.* The `Pull-request-creation-time` trailer is written even when the PullRequest has no
  creation time yet, as `0001-01-01T00:00:00Z`.
- *Legacy name fallback* (CTP-47) exists for upgrades from an older naming scheme; new PullRequests always get
  the new name.
- *Nil PromotionStrategy in templates.* Field access on a nil `.PromotionStrategy` (for example
  `{{ .PromotionStrategy.Name }}` on a CTP without an owning PS) is a template execution error in Go
  `text/template` ("nil pointer evaluating ..."); the default templates guard such access with `if`/`with`.
- *Merge uses the listed copy.* CTP-55 works on the PullRequest as listed, which may predate the write of CTP-50
  in the same evaluation; condition 5 (mergeSha) protects against merging the wrong commit, and the next
  evaluation catches up.
- *A list result typed as a Go string slice* (rather than a generic list) is rejected by CTP-L2 with `expression
  must return []string, got []string`. No field reachable from the environment has that type today.
- *Misleading error text.* When reading the dry metadata of the proposed commit fails (CTP-21), the original's
  error says `failed to get commit metadata for hydrated SHA "<aSha>"`, naming the active SHA instead of the
  proposed one. Implementations SHOULD keep the text; the suite only checks the prefix.
- *Lifecycle Events and history.* CTP-61 compares against the stored status, so the first evaluation of a new CTP
  emits `PromotionStarted` if a change is already pending, but never `PromotionCompleted`.
