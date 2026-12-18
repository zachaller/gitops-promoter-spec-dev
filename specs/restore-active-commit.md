# RestoreActiveCommit controller

A `RestoreActiveCommit` (RAC) puts an older version back on an environment's active branch, and holds
promotion of that environment until someone releases it. It names a PromotionStrategy, one of its environment
branches, and a commit `S` from that active branch's history. The program writes, once, a new *restore commit* on
top of the active branch whose content is `S`'s (only under the active path, when the environment has one), with
a promotion-history note that marks it as a restore. While the RAC exists with `spec.blockEnvironment` true (the
default), the environment's ChangeTransferPolicy does not auto-merge and does not re-propose the dry SHA that was
rolled back (`change-transfer-policy.md`, CTP-46 and CTP-55). Setting `spec.blockEnvironment` to false stamps
`Promoter-restore-unblocked-at` on the restore commit's note and deletes the RAC, which releases the hold.

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_restoreactivecommits.yaml`,
`..._promotionstrategies.yaml`, `..._changetransferpolicies.yaml`, `..._controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| RestoreActiveCommit | read; update `metadata.finalizers` and `metadata.ownerReferences`; delete; write `status` | `spec.promotionStrategyRef.name`, `spec.branch`, `spec.sha`, `spec.blockEnvironment`, `metadata.deletionTimestamp`, `status` |
| PromotionStrategy | read only | `spec.environments[].branch` |
| ChangeTransferPolicy | read only | `metadata.uid`, `spec.gitRepositoryRef.name`, `spec.activeBranch`, `spec.activePath` |
| GitRepository, ScmProvider, ClusterScmProvider, Secret | read only | to reach the repository |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.restoreActiveCommit.workQueue.requeueDuration` |

## Terms

| Term | Meaning |
| --- | --- |
| `R` | The RAC being evaluated, in namespace `N`. |
| `S` | `R.spec.sha`. |
| *blocks* | `R.spec.blockEnvironment` is absent or true. |
| *restored* | `R.status.restoredFrom` equals `S`. |
| *the CTP* | The ChangeTransferPolicy in `N` named `SafeName(R.spec.promotionStrategyRef.name + "-" + R.spec.branch)` (rule C-50; `promotion-strategy.md` PS-20). |
| `A`, *active path* | The CTP's `spec.activeBranch` and `spec.activePath`. |
| *finalizer* | `restoreactivecommit.promoter.argoproj.io/finalizer` |
| *field manager* | `promoter.argoproj.io/restoreactivecommit-controller` |

## Evaluation

To *evaluate* `R`:

- **RAC-1** If `R` no longer exists, do nothing.
- **RAC-2** If `R` is not Terminating and lacks the finalizer, add it (metadata update). Error:
  `failed to add finalizer: <cause>`.
- **RAC-3** If `R` is Terminating: if it carries the finalizer, then (only when `R` does not *block*) unblock
  (RAC-30), then remove the finalizer (`failed to remove finalizer: <cause>`). If unblocking fails the evaluation
  fails and the finalizer stays. Stop here in all Terminating cases. Deleting a RAC that still *blocks* stamps
  nothing, so the hold on the active tip stays (CTP-36 will then recreate a RAC for it).
- **RAC-4** Check the instance ID (rule C-25). On drift the evaluation fails.
- **RAC-5** Resolve the CTP:
  1. Read the PromotionStrategy `R.spec.promotionStrategyRef.name` in `N`. Error: `failed to get
     PromotionStrategy "<name>": <cause>`.
  2. If no entry of its `spec.environments` has `branch` = `R.spec.branch`: error `branch "<branch>" is not an
     environment on PromotionStrategy "<name>"`.
  3. Read the CTP. Error: `failed to get ChangeTransferPolicy "<ctp>" for PromotionStrategy "<ps>" branch
     "<branch>": <cause>`.
- **RAC-6** If no owner reference of `R` has the CTP's `uid`, add one: `apiVersion: promoter.argoproj.io/v1alpha1`,
  `kind: ChangeTransferPolicy`, the CTP's `name` and `uid`, `controller: true`, `blockOwnerDeletion: true`.
  Other owner references stay. Error: `failed to set owner reference on RestoreActiveCommit "<name>": <cause>`.
  (So deleting the CTP, or its PromotionStrategy, deletes the RAC through garbage collection.)
- **RAC-7** If `R` is *restored*:
  - if it *blocks*: nothing to do; the evaluation succeeds;
  - otherwise: unblock (RAC-30), then delete `R` (already gone is fine; error `failed to delete
    RestoreActiveCommit after blockEnvironment was set false: <cause>`). The evaluation succeeds.
- **RAC-8** Otherwise restore: get access to the CTP's repository (errors `failed to get ScmProvider and secret
  for repo "<repo>": <cause>`, `failed to create git auth provider for ScmProvider "<name>": <cause>`, `failed
  to clone repo "<repo>": <cause>`) and run *restore* (RAC-41) for (`A`, active path, `S`).
  - If restore reports *already released*: emit the Event `RestoreAlreadyReleased` (RAC-50) and delete `R`
    (already gone is fine; error `failed to delete RestoreActiveCommit for already-unblocked tip "<tip>":
    <cause>`). The status is not changed. The evaluation succeeds.
  - Any other failure: the evaluation fails with `failed to restore "<A>" to "<S>": <cause>`. The status is not
    changed, and the evaluation is retried (RAC-62). Nothing was pushed unless the failure came after the push.
  - Success: set `status.activeSha` = the result's active SHA, `status.blockedDrySha` = the result's blocked dry
    SHA (left out when empty), `status.restoredFrom` = `S`, all in the same status write. Emit `AlreadyRestored`
    if the result is *unchanged*, else `Restored` (RAC-50).
- **RAC-9** Write the status and the `Ready` condition (rules C-30 to C-34; no child readiness) at the end of
  every evaluation that got past RAC-3, success or failure. (The write after a self-delete may find the object
  Terminating or gone; that is fine.)

`spec.promotionStrategyRef`, `spec.branch` and `spec.sha` are immutable (CRD rule), so a RAC restores at most
once. Once *restored*, it never touches git again except to unblock.

## Unblocking

- **RAC-30** To *unblock* `R`:
  1. If `R` is not *restored* or `status.activeSha` is empty, do nothing (nothing was written).
  2. If `R.spec.promotionStrategyRef.name` or `R.spec.branch` is empty: error `failed to resolve
     ChangeTransferPolicy for unblock: RestoreActiveCommit "<name>" has empty promotionStrategyRef or branch`.
     Read the CTP (the PromotionStrategy is not read here). If it does not exist, do nothing. Other read errors:
     `failed to resolve ChangeTransferPolicy for unblock: failed to get ChangeTransferPolicy "<ctp>": <cause>`.
  3. Get access to the repository as in RAC-8 (clone error: `failed to clone repo "<repo>" for unblock: <cause>`),
     fetch the notes (`failed to fetch git notes for unblock: <cause>`), and run *stamp unblock* (RAC-43) on
     `status.activeSha` with the current time. Error: `failed to stamp Promoter-restore-unblocked-at on
     "<activeSha>": <cause>`.
  4. If the stamp reports *done*, emit the Event `RestoreUnblocked` (RAC-50).

## Restore git operations

The git side is specified in `git.md`, section "Restore of the active branch". This file uses these names:

- **RAC-40** *Restore state of a commit* (used by `change-transfer-policy.md` CTP-36, CTP-37 and CTP-46): `git.md`
  GIT-71. A commit is a *restore tip* when it is a restore; it is *unblocked* when its promotion-history note
  (never its commit message) has `Promoter-restore-unblocked-at`; its *blocked dry SHA* is the `drySha` of the
  hydrator metadata file (at the active path) of its first parent.
- **RAC-41** *Restore* (`A`, active path, `S`): `git.md` GIT-70. Its outcomes map to RAC-8 as follows: the
  "already restores ... and carries Promoter-restore-unblocked-at" failure of step 4 is *already released*; the
  *unchanged* success of step 4 is *unchanged*; every other failure is an ordinary failure; the other successes
  give the active SHA and blocked dry SHA. A metadata file that cannot be read when computing the blocked dry SHA
  fails with `failed to read hydrator metadata for active branch "<A>" at "<sha>": <cause>`.
- **RAC-43** *Stamp unblock* (commit `c`, time `t`): `git.md` GIT-75. It reports *not done* when `c` is not a
  restore, and *done* otherwise (also when the stamp was already there and nothing was written). The active
  branch is never changed.

Trailer keys involved: `Promoter-restored-from` (restore commit's message and note: `S`) and
`Promoter-restore-unblocked-at` (note only: RFC 3339 UTC time the hold was released, e.g.
`2026-01-02T03:04:05Z`).

## Events

All about `R`. The action is for Event APIs that carry one; it is not checked.

- **RAC-50**

  | Reason | Type | Message | Action |
  | --- | --- | --- | --- |
  | `Restored` | Normal | `Restored <A> to <S> as <activeSha>` | `Restoring` |
  | `AlreadyRestored` | Normal | `<A> already matches <S> at <activeSha>; nothing was written` | `Restoring` |
  | `RestoreAlreadyReleased` | Normal | `Deleted RestoreActiveCommit <R name>; active tip <T0> already carries Promoter-restore-unblocked-at` | `Deleting` |
  | `RestoreUnblocked` | Normal | `Stamped Promoter-restore-unblocked-at on <activeSha> so promotion may resume` | `Unblocking` |

- **RAC-51** The Ready transition Event of rule C-42.

## When to evaluate

- **RAC-60** Evaluate `R` soon after it is created, after each change to its `metadata.generation` (for example
  `spec.blockEnvironment` set to false), and when it becomes Terminating.
- **RAC-61** After a successful evaluation that ended in RAC-7 (blocking) or RAC-8 success, evaluate `R` again
  after the current `spec.restoreActiveCommit.workQueue.requeueDuration` (rule C-11; error `failed to get
  requeue duration for RestoreActiveCommit: <cause>`). After the self-delete paths no further evaluation is
  scheduled apart from the deletion itself (RAC-60).
- **RAC-62** After a failed evaluation, retry as rule C-35 says.
- **RAC-63** Changes to `R`'s status, labels or annotations alone, and changes to the CTP or PromotionStrategy,
  need not trigger an evaluation.

## Notes

- *`RestoreUnblocked` can repeat.* Setting `spec.blockEnvironment` to false unblocks in RAC-7 and then deletes `R`;
  the deletion evaluation (RAC-3) unblocks again, finds the stamp already there and reports *done*, so the Event is
  emitted twice. This is the original's behaviour.
- *Unchanged restores block nothing.* When the active branch already has `S`'s content without a restore marker,
  the RAC is *restored* with `activeSha` = the tip and no `blockedDrySha`. No restore commit exists, so the CTP's
  restore gate (CTP-37) does not hold anything once the RAC is restored, and deleting or unblocking it stamps
  nothing (RAC-43 reports *not done*).
- *Pending RACs hold everything.* Until `status.restoredFrom` is set, the CTP holds every pull request and
  auto-merge (CTP-37, CTP-46). A RAC whose restore keeps failing therefore blocks the environment until it is
  fixed or deleted.
- *Superseded RACs.* When a later promotion moves the active branch past the restore commit, the CTP deletes the
  RAC (CTP-35) without stamping; the new tip is not a restore, so nothing is held.
