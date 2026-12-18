# TimedCommitStatus controller

A `TimedCommitStatus` (TCS) is a promotion gate based on time. For each listed environment it reports `pending`
until the commit currently deployed in that environment has been there for a required duration, then `success`.
It reports through `CommitStatus` objects, which other parts of the system read.

All rules in `common.md` and the gate conventions of `commit-status.md` (GATE-*) apply. Schemas:
`specs/crds/promoter.argoproj.io_timedcommitstatuses.yaml`,
`..._promotionstrategies.yaml`, `..._commitstatuses.yaml`, `..._controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| TimedCommitStatus | read; write `status` | `spec.promotionStrategyRef.name`, `spec.environments[].branch`, `spec.environments[].duration`, `spec.key`, `spec.publishTo` |
| PromotionStrategy | read only | `spec.gitRepositoryRef.name`, `status.environments[].branch`, `status.environments[].active.hydrated.sha`, `status.environments[].active.hydrated.commitTime` |
| CommitStatus | create, update, delete (only its own); read `status.conditions` | see TCS-20, GATE-* |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.timedCommitStatus.workQueue.requeueDuration` |

`spec.key` has a CRD default of `timer`, so the API server fills it in. `spec.publishTo` may be absent, a
non-empty list, or an explicit empty list `[]`; these are three different cases (TCS-22).

## Evaluation

To *evaluate* a TCS `T` in namespace `N`:

- **TCS-1** If `T` no longer exists, do nothing.
- **TCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **TCS-3** Read the PromotionStrategy (PS) named `T.spec.promotionStrategyRef.name` in namespace `N`. If it does
  not exist, or rules C-21/C-22 hide it, the evaluation fails, and the error description MUST contain the PS
  name. `status.environments` keeps whatever it held before.
- **TCS-4** Otherwise build a new `status.environments` list by walking `T.spec.environments` in order. For each
  entry `E` (branch `B`, duration `D`):
  1. Find the entry in `PS.status.environments` whose `branch` is `B`. If there is none, or its
     `active.hydrated.sha` is empty, or its `active.hydrated.commitTime` is absent, skip `E`: no status entry,
     no CommitStatus, and no error.
  2. Let `sha` = `active.hydrated.sha`, `commitTime` = `active.hydrated.commitTime`, `now` = the current time,
     `elapsed` = `now − commitTime`.
  3. `phase` = `success` if `elapsed ≥ D`, otherwise `pending`. `remaining` = `max(D − elapsed, 0)`.
  4. Append to the list: `{branch: B, sha, commitTime, requiredDuration: D, phase, atMostDurationRemaining:
     remaining}`. Durations are written in canonical form (rule C-61).
  5. Create or update this entry's CommitStatus (TCS-20).
  6. Emit a phase-change Event (TCS-30) if `phase` differs from the phase of the entry for `B` in `T`'s
     `status.environments` before this evaluation.
- **TCS-5** Delete orphaned CommitStatuses (TCS-25).
- **TCS-6** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34) with the
  new `status.environments`. *Child readiness* (rule C-33) applies as GATE-8 says, with the CommitStatuses written
  in step 5 as the children, `<Kind>` = `CommitStatus` and `<not-ready reason>` = `CommitStatusesNotReady`. Use the
  state of each CommitStatus as the API server returned it from the write in step 5.
- **TCS-7** If any step fails, the evaluation fails (rule C-31). Changes already made stay.

## The CommitStatus for an environment

The CommitStatus is the gate child defined by the shared gate conventions in `commit-status.md` (GATE-1 to
GATE-11), with stem `timed` and `key` = `T.spec.key`. This file gives only the TimedCommitStatus values.

- **TCS-20** For TCS `T` and branch `B` the CommitStatus is the child of GATE-2 to GATE-7, so it is named
  `SafeName(T.metadata.name + "-" + B + "-timed")`, carries the labels `promoter.argoproj.io/timed-commit-status:
  SafeLabel(T.metadata.name)`, `promoter.argoproj.io/environment: SafeLabel(B)` and
  `promoter.argoproj.io/commit-status: T.spec.key`, is owned by `T`, has `spec.gitRepositoryRef.name` = the PS's
  `spec.gitRepositoryRef.name` and `spec.name` = `T.spec.key + "/" + B`, and no `spec.url`. Its other fields:
  - `spec.sha`: `sha` from TCS-4.
  - `spec.phase`: `phase` from TCS-4.
  - `spec.description`:
    - `success`: `Time-based gate requirement met for <B> environment`
    - `pending`: `Waiting for <D> duration gate to complete on <B> environment`, with `<D>` in canonical form
      (rule C-61), for example `Waiting for 1h0m0s duration gate to complete on environment/development environment`.
  - `spec.publishTo`: TCS-22.
- **TCS-21** Create or update it as GATE-6 says (field manager `promoter.argoproj.io/timedcommitstatus-controller`).
- **TCS-22** `spec.publishTo` follows GATE-7: copied from `T.spec.publishTo` when present, an explicit `[]` stays
  `[]` (also after a change from `["scm"]` to `[]`), and the field is left unset when `T.spec.publishTo` is absent.
- **TCS-25** *Orphans.* Delete orphans as GATE-10 and GATE-11 say (parent label
  `promoter.argoproj.io/timed-commit-status`), with the `OrphanedCommitStatusDeleted` Event of GATE-10.

## Events

- **TCS-30** *Phase change.* The `CommitStatusPhaseChanged` Event of GATE-20, with `<key>` = `T.spec.key`. The
  previous phase is the `phase` of the entry for `B` in `T`'s `status.environments` before this evaluation
  (`<none>` if there was none). A TimedCommitStatus only reports `pending` and `success`, so the Event is always
  `Normal`.
- **TCS-31** The Ready transition Event of rule C-42.

## When to evaluate

- **TCS-40** Evaluate a TCS soon after it is created, and after each change to its `metadata.generation`.
- **TCS-41** Evaluate every TCS that references a PS (same namespace, `spec.promotionStrategyRef.name` equal to
  the PS name) soon after that PS is created or deleted, after a change to its `metadata.generation`, and after a
  change to any environment's `status.environments[].active.hydrated` (including environments being added or
  removed). This MUST happen within 10 seconds, whatever the requeue setting.
- **TCS-42** After a successful evaluation, evaluate the TCS again:
  - within 1 minute if some environment is `pending` with `atMostDurationRemaining > 0`;
  - otherwise after the ControllerConfiguration's current `spec.timedCommitStatus.workQueue.requeueDuration`
    (rule C-11), or after 1 hour if that cannot be read.

  It MAY evaluate more often.
- **TCS-43** After a failed evaluation, retry as rule C-35 says.
- **TCS-44** Changes to CommitStatuses do not need to trigger an evaluation.
