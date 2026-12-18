# ArgoCDCommitStatus controller

An `ArgoCDCommitStatus` (ACS) is a promotion gate based on the health of Argo CD Applications. It selects
Applications by label, possibly across several clusters, groups them by the environment branch they deploy, and
for each branch reports whether all of its Applications are synced to the branch head and healthy.

All rules in `common.md` and the gate conventions of `commit-status.md` (GATE-*) apply. Schemas:
`specs/crds/promoter.argoproj.io_argocdcommitstatuses.yaml`, `..._promotionstrategies.yaml`,
`..._commitstatuses.yaml`. The Argo CD `Application` fields used are listed below; the rest of that schema is
ignored.

## Resources

| Resource | Where | Access | Fields used |
| --- | --- | --- | --- |
| ArgoCDCommitStatus | main cluster | read; write `status` | `spec.promotionStrategyRef.name`, `spec.applicationSelector`, `spec.key`, `spec.url.template`, `spec.url.options`, `spec.publishTo` |
| PromotionStrategy | main cluster | read only | `spec.gitRepositoryRef.name`, `spec.environments[].branch` |
| GitRepository, ScmProvider/ClusterScmProvider, Secret | main cluster | read only | to reach the repository with git (`common.md` C-80 to C-84) |
| `Application` (`argoproj.io/v1alpha1`) | remote clusters, and the main cluster if enabled | read only | `metadata.namespace`, `metadata.name`, `metadata.labels`, `spec.sourceHydrator.drySource.repoURL`, `spec.sourceHydrator.syncSource.targetBranch`, `spec.source.repoURL`, `spec.source.targetRevision`, `status.health.status`, `status.health.lastTransitionTime`, `status.sync.status`, `status.sync.revision` |
| CommitStatus | main cluster | create, update, delete (only its own); read | GATE-* |
| ControllerConfiguration | main cluster | read only | `spec.instanceID`, `spec.argocdCommitStatus.watchLocalApplications`, `spec.argocdCommitStatus.workQueue.requeueDuration` |

`spec.key` has a CRD default of `argocd-health`. If it is somehow empty, use `argocd-health`.

## Clusters

- **ACS-1** *Remote clusters.* The remote clusters are those of `common.md` C-70 and C-71 (kubeconfig Secrets in
  the controller namespace, picked up and dropped while running).
- **ACS-2** *Main cluster.* Whether the main cluster (cluster name: the empty string) is also searched is decided
  by `common.md` C-72 (`spec.argocdCommitStatus.watchLocalApplications` and the Application CRD, both as at
  start-up).
- **ACS-3** Applications are listed in **all namespaces** of each searched cluster; instance-ID labels do not apply to them (C-27, C-72).

## Evaluation

To *evaluate* an ACS `A` in namespace `N`:

- **ACS-10** If `A` no longer exists, do nothing.
- **ACS-11** Check the instance ID (rule C-25). On drift the evaluation fails.
- **ACS-12** Turn `spec.applicationSelector` into a label selector (standard Kubernetes `matchLabels` and
  `matchExpressions` semantics). If that is impossible, the evaluation fails.
- **ACS-13** List the Applications that match the selector in every searched cluster (ACS-1, ACS-2). If a listing
  fails, the evaluation fails; the error description names the cluster (`on cluster <name>`) or says
  `on the local cluster`.
- **ACS-14** If no Application matched anywhere, the evaluation fails with an error description containing
  `no Argo CD Applications found matching selector <selector> - check that the clusters successfully engaged`,
  where `<selector>` is the selector in Kubernetes string form (`k=v,k2 in (a,b)`).
- **ACS-15** Read the PromotionStrategy (PS) named `spec.promotionStrategyRef.name` in `N`. If it does not exist,
  or rules C-21/C-22 hide it, the evaluation fails, and the error description MUST contain the PS name.
- **ACS-16** *Group.* For each matched Application `app` (from every cluster):
  1. `repoURL` = `spec.sourceHydrator.drySource.repoURL` if `spec.sourceHydrator` is present (even if that value
     is empty), else `spec.source.repoURL` if `spec.source` is present, else empty. If empty, fail with
     `application <ns>/<name> must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured`.
  2. All Applications MUST have the same `repoURL` (exact string match). If not, fail with
     `all applications must have the same repo configured`.
  3. `environment` = `spec.sourceHydrator.syncSource.targetBranch` if `spec.sourceHydrator` is present, else
     `spec.source.targetRevision` if `spec.source` is present, else empty. If empty, fail with
     `application <ns>/<name> must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured`.
     (The error description MUST contain the Application name.)
  4. The *app phase*: `success` if `status.health.status` is `Healthy` and `status.sync.status` is `Synced`;
     else `failure` if `status.health.status` is `Degraded`; else `pending`.
  5. Add an entry to `status.applicationsSelected`: `{namespace, name, phase: <app phase>, sha, lastTransitionTime:
     status.health.lastTransitionTime (absent if absent), environment, clusterName}`, where `sha` is
     `status.sync.revision` if `status.sync.status` is `Synced`, else the empty string, and `clusterName` is the
     cluster name (empty for the main cluster).

  Sort `status.applicationsSelected` by: the index of `environment` in `PS.spec.environments` (an environment not
  in the PS sorts as index -1, before all others), then `namespace`, then `name` (byte-wise ascending).
  `status.applicationsSelected` is set even if a later step fails.
- **ACS-17** *Branch heads.* Let `branches` be the distinct `environment` values, sorted ascending. Read the tips of
  all of them at once (`git.md` GIT-13) from the repository of the PS's GitRepository, with that GitRepository's
  provider credentials (`git.md` GIT-5, GIT-6). If that fails, including when a branch does not exist, the
  evaluation fails. When the error description names the branches, they MUST appear in ascending order, and
  repeated evaluations MUST produce the same description.
- **ACS-18** *Per branch.* For each branch `B` with head `H` and its Applications `apps(B)`:
  1. Count each app in `apps(B)` once, in the first matching bucket:
     - `pending` if `status.sync.revision != H`;
     - `healthy` if its app phase is `success`;
     - `degraded` if its app phase is `failure`;
     - `pending` otherwise.
  2. With `n = |apps(B)|`:
     - all `n` healthy: phase `success`, description `<healthy>/<n> apps are healthy`;
     - else all `n` degraded: phase `failure`, description `<degraded>/<n> apps are degraded`;
     - else phase `pending`, description `Waiting for apps to be healthy (<healthy> healthy, <degraded> degraded, <pending> pending)`.
  3. *Settling time.* Let `T` be the latest `status.health.lastTransitionTime` among `apps(B)` (ignore absent
     ones). If there is one, let `T' = T + 1s − 1ns` (the stored time has whole seconds). If `now − T' < 5s`, the
     phase becomes `pending` (the description is not changed) and `wait(B) = 5s − (now − T')`.
  4. Write the child CommitStatus (GATE-2 to GATE-7) with `key` = `spec.key`, `spec.sha` = `H`, `spec.phase` and
     `spec.description` from the steps above, and `spec.url` from ACS-20.
  5. Emit the phase-change Event (GATE-20). The previous phase is the `spec.phase` of the child CommitStatus as it
     existed before this write (none if it did not exist).
- **ACS-19** Delete orphans (GATE-10), then the legacy CommitStatuses of ACS-30. Then apply child readiness
  (GATE-8). The evaluation succeeded.
- **ACS-20** *URL.* If `spec.url.template` is non-empty, render it (TPL-1 to TPL-9) with options `spec.url.options` and data
  root `{ArgoCDCommitStatus: A, Environment: B}`. `A` is the ArgoCDCommitStatus object (field names as TPL-7).
  The result MUST parse as a URL with scheme `http` or `https`; otherwise the evaluation fails with
  `URL scheme is not http or https: <scheme>`. Set `spec.url` to the result. If the template is empty, `spec.url` is
  absent.
- **ACS-21** If any step fails, the evaluation fails (rule C-31). Children already written stay.

## Legacy clean-up

- **ACS-30** Delete every CommitStatus in `N` that has the label
  `promoter.argoproj.io/commit-status: argocd-health`, whose controller owner reference is `A`, and that is not one
  of the children written in this evaluation, even if it has no parent label. For each deletion emit the Event of
  GATE-10. (Such objects come from older versions, for example named `SafeName(A.name + "-" + B + "-argocd")`.)

## When to evaluate

- **ACS-40** Evaluate an ACS soon after it is created and after each change to its `metadata.generation`.
- **ACS-41** *Application changes.* When an Application in a searched cluster is created or deleted, or its
  `status.health.status`, `status.sync.status`, `status.sync.revision` or `status.health.lastTransitionTime`
  changes, evaluate **every** ACS (in any namespace) whose selector matches the Application's labels, within
  10 seconds. Other Application changes need not trigger an evaluation.
- **ACS-42** *PromotionStrategy.* When a PromotionStrategy is created, evaluate each ACS that references it
  (GATE-40). Other PromotionStrategy changes need not trigger an evaluation.
- **ACS-43** After a successful evaluation, evaluate again after the ControllerConfiguration's current
  `spec.argocdCommitStatus.workQueue.requeueDuration`, or after the largest `wait(B)` of ACS-18 if that is positive
  and shorter. It MAY evaluate more often.
- **ACS-44** After a failed evaluation, retry as rule C-35 says.

## Events

- **ACS-50** `CommitStatusPhaseChanged` (GATE-20), `OrphanedCommitStatusDeleted` (GATE-10, ACS-30), and the Ready
  transition Event of rule C-42.

## Notes

- The settling rule (ACS-18.3) holds back a `success` (or `failure`) for 5 seconds after the latest health change of
  any app in the environment.
- An app synced to an older revision counts as `pending` even if Healthy.
