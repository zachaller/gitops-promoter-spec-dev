# PromotionStrategy controller

A `PromotionStrategy` (PS) lists the environments a dry commit is promoted through, in order. For each
environment the program keeps one `ChangeTransferPolicy` (CTP), which does the actual work of moving the
environment's proposed branch onto its active branch (see `change-transfer-policy.md`). The PS controller:

- creates and updates those CTPs, and deletes the ones for removed environments;
- copies their state into `PS.status.environments`;
- adds the ordering gate's commit status key to every CTP, so environments promote in order;
- nudges CTPs whose view of the hydrator's git notes is behind their siblings'.

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_promotionstrategies.yaml`,
`..._changetransferpolicies.yaml`, `..._dependentssuccessfulcommitstatuses.yaml`,
`..._controllerconfigurations.yaml`.

The PS itself does not decide whether an environment may promote. Ordering between environments is
enforced by the commit status gate that `spec.orderCommitStatusRef` names, normally a
`DependentsSuccessfulCommitStatus`. Its own spec defines when it reports `success` for an environment
(the "upstream pending" logic). The PS controller only resolves the gate's key and adds it to every CTP's
`spec.proposedCommitStatuses` (PS-21), so a CTP's auto-merge waits for that gate.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| PromotionStrategy | read; write `status` | `metadata.uid`, `spec.gitRepositoryRef.name`, `spec.orderCommitStatusRef`, `spec.environments[]` (`branch`, `activePath`, `autoMerge`, `activeCommitStatuses[].key`, `proposedCommitStatuses[].key`), `spec.activePath`, `spec.activeCommitStatuses[].key`, `spec.proposedCommitStatuses[].key`, `spec.pullRequest.labels.expression`, `status.environments` |
| ChangeTransferPolicy | create, update, delete (only its own); read `status` and `status.conditions` | see PS-20 and PS-30 |
| DependentsSuccessfulCommitStatus (or the kind named by `spec.orderCommitStatusRef`) | read only | `spec.key`, `spec.promotionStrategyRef.name` |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.promotionStrategy.workQueue.requeueDuration` |

## Evaluation

To *evaluate* a PS `P` in namespace `N`:

- **PS-1** If `P` no longer exists, do nothing.
- **PS-2** If `P.metadata.deletionTimestamp` is set, do nothing at all: no CTP writes, no status write, no
  Ready condition, no Events. The program puts no finalizer on a PS. When the PS goes away, its CTPs are
  removed by Kubernetes garbage collection through their owner references (PS-20); the program MUST NOT
  delete them itself in that case.
- **PS-3** Resolve the ordering gate key (PS-40). On failure the evaluation fails with
  `failed to resolve orderCommitStatusRef: <cause>`. No CTP is created or changed.
- **PS-4** Check the instance ID (rule C-25). On drift the evaluation fails.
- **PS-5** Walk `P.spec.environments` in order. For each environment `E`, create or update its CTP (PS-20).
  If a write fails, the evaluation fails with `failed to create ChangeTransferPolicy for branch "<E.branch>":
  failed to apply ChangeTransferPolicy "<ctp name>": <cause>`. CTPs written before the failure stay.
- **PS-6** Delete orphaned CTPs (PS-25).
- **PS-7** Build `status.environments` (PS-30), using each CTP as the API server returned it from the write in
  PS-5.
- **PS-8** Nudge out-of-sync CTPs (PS-50).
- **PS-9** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34).
  *Child readiness* (rule C-33) applies, with the CTPs written in PS-5 as the children (in the state the API
  server returned from that write), `<Kind>` = `ChangeTransferPolicy` and `<not-ready reason>` =
  `ChangeTransferPolicyNotReady`.
- **PS-10** If any step fails, the evaluation fails (rule C-31). Changes already made stay. On failure,
  `status.environments` keeps the value it had before this evaluation.

## The ChangeTransferPolicy for an environment

- **PS-20** For PS `P` and environment `E` (an entry of `P.spec.environments`), the CTP is in `P`'s namespace
  and has:
  - `metadata.name`: `SafeName(P.metadata.name + "-" + E.branch)` (rule C-50). Example: PS `demo`, branch
    `environment/development` → `demo-environment-development-<hash>`. Other specs refer to this as
    *the CTP name for (`P`, `B`)*.
  - `metadata.labels`:
    - `promoter.argoproj.io/promotion-strategy`: `SafeLabel(P.metadata.name)` (rule C-51)
    - `promoter.argoproj.io/environment`: `SafeLabel(E.branch)`
    - `promoter.argoproj.io/instance-id`: only as rule C-24 says.
  - `metadata.ownerReferences`: exactly one entry: `apiVersion: promoter.argoproj.io/v1alpha1`,
    `kind: PromotionStrategy`, `name` and `uid` of `P`, `controller: true`, `blockOwnerDeletion: true`.
  - `spec.gitRepositoryRef.name`: `P.spec.gitRepositoryRef.name`.
  - `spec.activeBranch`: `E.branch`.
  - `spec.activePath`: the *effective active path* `AP` = `E.activePath` if it is non-empty, otherwise
    `P.spec.activePath`. Left out when `AP` is empty.
  - `spec.proposedBranch`: `E.branch + "-next"` if `AP` is empty, otherwise `E.branch + "-next/" + AP` joined
    as a slash-separated path and cleaned. Cleaning means: collapse repeated `/`, drop `.` segments, resolve `..`
    segments, and drop a trailing `/`. Examples: branch `environment/dev`, no `AP` → `environment/dev-next`;
    `AP` = `apps/demo` → `environment/dev-next/apps/demo`; `AP` = `apps/demo/` → `environment/dev-next/apps/demo`.
  - `spec.activeCommitStatuses`: one entry `{key}` for each key in `E.activeCommitStatuses`, in order, then
    one for each key in `P.spec.activeCommitStatuses`, in order. Duplicates are not removed (see Notes).
  - `spec.proposedCommitStatuses`: one entry `{key}` for each key in `E.proposedCommitStatuses`, in order,
    then for each key in `P.spec.proposedCommitStatuses`, in order, then the ordering gate key from PS-40,
    unless an earlier entry already has that key.
  - `spec.autoMerge`: `E.autoMerge` when `E` sets it. When `E` does not set it, the field is not written by
    this program (the CTP CRD default `true` then applies).
  - `spec.pullRequest`: written only when `P.spec.pullRequest` is present. It is then `{}` plus
    `labels: {expression: P.spec.pullRequest.labels.expression}` when `P.spec.pullRequest.labels` is present.
- **PS-21** If the CTP exists, update it to match PS-20. A field PS-20 says to leave out MUST be removed if
  this program wrote it earlier (for example `spec.activePath` after both active paths were cleared, or
  `spec.autoMerge` after `E.autoMerge` was removed). Fields PS-20 does not mention, the CTP's `status`, and
  finalizers that other parts of the program add MUST be left alone. Server-side apply with field manager
  `promoter.argoproj.io/promotionstrategy-controller` and forced ownership is the recommended way.
- **PS-25** *Orphans.* A CTP in `P`'s namespace is an orphan of `P` if (a) its controller owner reference
  points to `P`'s `uid`, (b) its label `promoter.argoproj.io/promotion-strategy` is `SafeLabel(P.metadata.name)`,
  and (c) its name is not one of the CTP names written in PS-5. Delete each orphan. A CTP that is already gone
  is not an error and gets no Event. For each deletion emit the Event of PS-60. CTPs that do not match (a) and
  (b) MUST NOT be deleted. Error texts: `failed to cleanup orphaned ChangeTransferPolicies: failed to list
  ChangeTransferPolicies: <cause>` and `failed to cleanup orphaned ChangeTransferPolicies: failed to delete
  orphaned ChangeTransferPolicy "<name>": <cause>`.

  Deleting a CTP does not delete its PullRequest right away; the CTP's own deletion handling
  (`change-transfer-policy.md`, CTP-2) releases the PullRequest.

## Status

- **PS-30** `status.environments` has exactly one entry per entry of `P.spec.environments`, in the same order.
  For the environment at index `i` with branch `B` and CTP `C` (as returned by the write in PS-5):
  1. Start from the entry of the previous `status.environments` whose `branch` is `B`, if there is one;
     otherwise from an empty entry. Entries for branches no longer in the spec are dropped.
  2. Set `branch` = `C.spec.activeBranch` (equal to `B`).
  3. Set `active` = `C.status.active`, `proposed` = `C.status.proposed`, and `pullRequest` =
     `C.status.pullRequest` (all three copied whole, including `note`, `commitStatuses` and `references`;
     `pullRequest` is left out when `C.status.pullRequest` is absent). What the commit-metadata fields hold is
     `change-transfer-policy.md` CTP-21: in particular `active.hydrated.body` is the active commit's body with the
     promoter's own trailer lines removed, `proposed.hydrated.body` is the proposed commit's body unchanged,
     `*.hydrated` has no `repoURL` or `references`, and `*.dry` is read from the `hydrator.metadata` file.
  4. `lastHealthyDryShas`: keep the value carried over in step 1, cut to its first 10 entries. The program
     never adds entries.

  A CTP that has not been evaluated yet has an empty status, so its entry has empty `active` and `proposed`.
- **PS-31** The status write replaces `status.environments` as a whole.

## The ordering gate key

- **PS-40** Let `ref` = `P.spec.orderCommitStatusRef`, with `group` defaulting to `promoter.argoproj.io` and
  `kind` to `DependentsSuccessfulCommitStatus` when empty. Resolve it as follows; every error below is then
  wrapped by PS-3.
  1. If `ref.name` is empty: error `PromotionStrategy "<P>" orderCommitStatusRef.name is required`.
  2. Read the object of group `ref.group`, kind `ref.kind`, name `ref.name`, in namespace `N`. For the default
     group and kind this is the `DependentsSuccessfulCommitStatus` resource. For any other group and kind, use
     the versions that API discovery lists for that group and kind; if discovery finds none, try versions `v1`,
     `v1beta2`, `v1beta1`, `v1alpha2`, `v1alpha1` in that order. Take the first version where the object exists.
  3. If the object does not exist (in any tried version): error
     `PromotionStrategy "<P>" references <group>/<kind> "<name>" via orderCommitStatusRef, but it was not found`.
     If the kind is not served by the API server at all: error
     `no API resource found for ordering gate <kind>.<group>: <cause>`.
  4. Read `spec.key` (absent counts as empty) and `spec.promotionStrategyRef.name` (absent counts as empty)
     from the object.
  5. If the key is empty: error
     `PromotionStrategy "<P>" orderCommitStatusRef.name "<name>" points to <group>/<kind> with an empty spec.key`.
  6. If `spec.promotionStrategyRef.name` is not `P.metadata.name`: error
     `PromotionStrategy "<P>" orderCommitStatusRef.name "<name>" points to <group>/<kind> whose promotionStrategyRef.name is "<value>"`.
  7. Otherwise the key is the *ordering gate key*.

  The gate object is subject to rules C-21/C-22 like any promoter object: a gate hidden by instance-ID
  partitioning counts as not found.

  Example: `P` = `demo`, gate `DependentsSuccessfulCommitStatus` `demo-order` with `spec.key:
  dependents-successful` and `spec.promotionStrategyRef.name: demo` → every CTP of `demo` gets
  `{key: dependents-successful}` at the end of `spec.proposedCommitStatuses` (unless it is already listed).

## Nudging CTPs that lag behind

Hydrators may record "hydration of dry commit X is done" as a git note on the proposed branch's commit
(`refs/notes/hydrator.metadata`, `git.md` GIT-40 to GIT-43). SCMs send no webhook when a note is pushed, so a CTP may
not notice a new note for a long time. The PS controller compares its CTPs and asks the laggards to
re-evaluate.

- **PS-50** After building the status, take the CTPs written in PS-5 (with the status the API server returned).
  For a CTP `C`:
  - its *note SHA* is `C.status.proposed.note.drySha`, or empty if `note` is absent;
  - its *effective dry SHA* is its note SHA if non-empty, otherwise `C.status.proposed.dry.sha`.

  Then:
  1. If any CTP of `P` has a non-empty note SHA, remember `P.metadata.uid` as *note-based* for the rest of the
     process's life.
  2. The *target* is the effective dry SHA of the CTP, among those with a non-empty effective dry SHA, whose
     `status.proposed.hydrated.commitTime` is the latest. On a tie the earliest CTP in environment order wins.
     If no CTP has a non-empty effective dry SHA, stop here.
  3. A CTP is *out of sync* if its effective dry SHA differs from the target, or if `P` is note-based and its
     note SHA is empty. Otherwise it is *in sync*.
  4. Each out-of-sync CTP MUST be evaluated again (`change-transfer-policy.md` CTP-75), without being changed, soon, normally
     within a few seconds. While it stays out of sync with the same (effective dry SHA, target) pair, it MUST
     be evaluated again at least every 15 seconds, also when nothing else changes. Once it is in sync, or the
     pair changes, the old cadence stops (a changed pair starts a new one at once).
  5. The same CTP SHOULD NOT be nudged by this rule more often than once per 15 seconds per pair.

  A single-environment PS has nothing to compare, so its CTP is never out of sync by rule 3 unless `P` is
  note-based and the CTP has no note.

## Events

- **PS-60** *Orphan deleted.* `type`: `Normal`. `reason`: `OrphanedChangeTransferPolicyDeleted`.
  `message`: `Deleted orphaned ChangeTransferPolicy <name>`. (Action, where the Event API has one:
  `CleaningOrphanedResources`.)
- **PS-61** The Ready transition Event of rule C-42 (not emitted for a PS that is being deleted, PS-2).

## When to evaluate

- **PS-70** Evaluate a PS soon after it is created, and after each change to its `metadata.generation`.
- **PS-71** Evaluate a PS soon (within 10 seconds) after any change to a CTP whose controller owner reference
  points to it, including changes to the CTP's status and its deletion.
- **PS-72** After a successful evaluation, evaluate the PS again after the ControllerConfiguration's current
  `spec.promotionStrategy.workQueue.requeueDuration` (rule C-11). It MAY evaluate more often.
- **PS-73** After a failed evaluation, retry as rule C-35 says. This is also how a PS recovers when its
  ordering gate is created or fixed after the PS: changes to the gate object need not trigger an evaluation.
- **PS-74** Changes to annotations or labels alone, and changes to `status` alone, of a PS need not trigger an
  evaluation.

## Notes

- *Duplicate keys.* When the same key appears both in an environment's and in the PS's `activeCommitStatuses`
  (or `proposedCommitStatuses`), PS-20 writes it twice. The CTP CRD keys these lists by `key`, so the API server
  rejects the write and the evaluation fails (PS-5). This is what the original does; implementers MUST NOT
  silently deduplicate. The ordering gate key is the only one that is deduplicated.
- *Gate errors block everything.* PS-3 runs before any CTP is written, so a missing or mismatched ordering
  gate leaves all CTPs as they were (new environments get no CTP) until the gate is fixed.
- *Order of checks.* The ordering gate is resolved before the instance-ID check (C-25), so with both problems
  present the error reports the gate.
- *`lastHealthyDryShas`* is never filled in by the original; PS-30 only carries existing values over and trims
  them.
- *Note-based memory* (PS-50 step 1) is kept in process memory only. After a restart the PS is not note-based
  until a CTP reports a note again.
