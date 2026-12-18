# ControllerConfiguration controller

The `ControllerConfiguration` (CC) holds the program's settings (rules C-10 to C-17 in `common.md`). This
controller reports the CC's own status and stops the program when `spec.instanceID` changes (rule C-28).

All rules in `common.md` apply, except where this file says otherwise. Schema:
`specs/crds/promoter.argoproj.io_controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| ControllerConfiguration `promoter-controller-configuration` in the controller namespace | read; write `status` | `spec.instanceID`, `metadata.generation`, `status.conditions` |

Every other CC is ignored (rule C-10): no status write, no Event, no effect on the process. The CC is never
subject to instance-ID partitioning (rule C-23) and never gets the label of rule C-24.

## When to evaluate

- **CC-1** Evaluate the CC once at start-up, and again each time its `metadata.generation` changes (a spec
  change), including when it is deleted and created again. Status-only and metadata-only changes do not trigger
  an evaluation. There is no periodic evaluation.

## Evaluation

- **CC-2** If the CC does not exist, do nothing (no status, no Event, no exit).
- **CC-3** There is no instance-ID check (rule C-25 does not apply to this kind); the comparison of CC-5 takes
  its place.
- **CC-4** Write the status as rule C-30 says: `Ready` `True` / `ReconciliationSuccess` /
  `Reconciliation successful` (no child readiness), `status.observedGeneration` = the evaluated generation, and
  `status.instanceID` = the program's **start-up** instance ID (rule C-20), left out when there is none. So after
  a drift the status shows the old value, not `spec.instanceID`. Emit the Ready transition Event of rule C-42 on
  the CC (on the first evaluation of a CC without a `Ready` condition this is a `Normal` Event with reason
  `ReconciliationSuccess`). If the evaluation fails (for example the read failed with an error other than "not
  found"), use rule C-31 and retry as rule C-35 says.
- **CC-5** Compare `spec.instanceID` with the start-up value as rule C-28 defines drift. On drift, after the
  status write of CC-4 (whether or not that write succeeded), stop the program: it MUST exit within 30 seconds of
  the change, and SHOULD exit with status `0`. Without drift, nothing else happens.

## Settings and when they apply

The program reads the CC's settings directly; this controller does not need to pass them on. Each setting is
either *live* (rule C-11: the current value is used at the next evaluation that needs it) or *start-up* (rule
C-13: read once).

| Field | Live or start-up | Used by |
| --- | --- | --- |
| `spec.instanceID` | start-up; a change stops the program (CC-5) | every controller (C-20 to C-28) |
| `spec.scope` (`Cluster` or `Namespace`) | start-up | all (C-14) |
| `spec.clusterScmProvider.mode` (`Enabled` or `Disabled`) | start-up for running the ClusterScmProvider controller (`scm-provider.md` SP-1); live for resolving providers (C-81) | `scm-provider.md`, C-80 to C-83 |
| `spec.argocdCommitStatus.watchLocalApplications` | start-up | C-72 (`argocd-commit-status.md` ACS-2) |
| `spec.<section>.workQueue.rateLimiter` | start-up | retry back-off (C-15; "Rate limiters" below) |
| `spec.<section>.workQueue.maxConcurrentReconciles` | start-up | C-13 |
| `spec.<section>.workQueue.requeueDuration` | live | periodic re-evaluation (table below) |
| `spec.pullRequest.template.title`, `.description`, `.commitMessage` | live | `change-transfer-policy.md` CTP-T1 (rendered into the PullRequest's `spec.title`, `spec.description`, `spec.commit.message`; `pull-request.md` only sends those) |
| `spec.webRequestCommitStatus.namespaceMetadata` (`Enabled` or `Disabled`) | live | `web-request-commit-status.md` WRCS-4: `Disabled` gives templates and expressions empty `NamespaceMetadata` and skips reading the Namespace |
| `spec.metrics` (`labels.gitRepository`) | live (MAY be ignored, C-16) | metrics only |

`<section>` is one of the sections of rule C-15's table. Each `requeueDuration` is used as follows (a zero value
means "no periodic evaluation" wherever the rule uses the value directly):

| Section | Periodic re-evaluation | Rule |
| --- | --- | --- |
| `promotionStrategy` | after each successful evaluation | `promotion-strategy.md` PS-72 |
| `changeTransferPolicy` | after each successful evaluation, except one that ended in CTP-18 | `change-transfer-policy.md` CTP-76 |
| `changeTransferPolicyHistory` | after each successful evaluation | `change-transfer-policy-history.md` CTPH-3, CTPH-24 |
| `pullRequest` | after a successful evaluation ending in PR-22, PR-24..PR-27 (not the deletion lane or PR-21) | `pull-request.md` PR-81 |
| `commitStatus` | not used (no periodic evaluation) | `commit-status.md` CS-21 |
| `argocdCommitStatus` | after each successful evaluation, or after the largest positive ACS-18 wait if shorter | `argocd-commit-status.md` ACS-43 |
| `dependentsSuccessfulCommitStatus` | after each successful evaluation | `dependents-successful-commit-status.md` DSCS-42 |
| `gitCommitStatus` | after each successful evaluation | `git-commit-status.md` GCS-22 |
| `restoreActiveCommit` | after a successful evaluation ending in RAC-7 (blocking) or RAC-8 | `restore-active-commit.md` RAC-61 |
| `scheduledCommitStatus` | when no window transition is pending (1 hour if unreadable) | `scheduled-commit-status.md` SCS-32 |
| `timedCommitStatus` | when no gate is still counting down (1 hour if unreadable) | `timed-commit-status.md` TCS-42 |
| `webRequestCommitStatus` | not used: the WRCS's own `spec.mode.polling.interval` / `spec.mode.trigger.requeueDuration` apply | `web-request-commit-status.md` WRCS-50 |

### Rate limiters

Each `workQueue.rateLimiter` sets the retry delay `L(n)` of rule C-15. The suite uses the shipped configuration
(`deploy/base/controllerconfiguration.yaml`, renamed to `promoter-controller-configuration`): for every
section `maxOf` of `bucket` (`qps: 10`, `bucket: 100`) and `fastSlow` (`fastDelay: 1s`, `slowDelay: 5m`,
`maxFastAttempts: 3`). In some runs it changes every `slowDelay` to `5s` before the program starts. So with the
shipped settings the first three retries of an object come 1 second after each failure, and later retries
`slowDelay` after it, until an evaluation succeeds.

## Rules the API server enforces

The CRD rejects these, with these messages (exact substrings), before the program sees them:

| Rule | Message |
| --- | --- |
| A `rateLimiter` sets none, or more than one, of `fastSlow`, `exponentialFailure`, `bucket`, `maxOf` | `exactly one of the fields in [fastSlow exponentialFailure bucket maxOf] must be set` |
| `maxOf` is an empty list | `should have at least 1 items` |
| A `maxOf` entry sets none, or more than one, of `fastSlow`, `exponentialFailure`, `bucket` | `exactly one of fastSlow, exponentialFailure or bucket must be specified` |
| `spec.instanceID` is not 1–63 characters of `[a-zA-Z0-9._-]` starting and ending with a letter or digit | the API server's pattern / length message |

`spec.scope` defaults to `Cluster`, `spec.clusterScmProvider.mode` to `Enabled`,
`spec.argocdCommitStatus.watchLocalApplications` to `true`, `spec.webRequestCommitStatus.namespaceMetadata` to
`Enabled`. The API server fills these in.

## Notes on the original

- **CC-90** The status write and Event of CC-4 also happen on the evaluation that detects drift, so the CC may
  briefly show `Ready` `True` while the program is exiting.
- **CC-91** On drift the original cancels its own run and exits with status `0`, as after `SIGTERM`. In a real
  install Kubernetes then restarts the container, and the new process starts with the new instance ID. The
  suite checks only that the process exits, and that it keeps running for at least 10 seconds in the cases of
  rule C-28 where it must not exit.
- **CC-92** A change made while the program is stopped is not drift: the next start reads the new value.
