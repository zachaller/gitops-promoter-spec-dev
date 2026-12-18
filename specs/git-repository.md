# GitRepository controller

A `GitRepository` names one repository on an SCM and the provider (`ScmProvider` or `ClusterScmProvider`) used
to reach it. Other controllers read it to find the SCM and credentials (rules C-80 to C-84 in `common.md`). This
controller does not talk to the SCM or to git. It keeps the GitRepository from being deleted while PullRequests
use it, and reports `Ready`.

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_gitrepositories.yaml`,
`..._pullrequests.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| GitRepository | read; add/remove own finalizer; write `status` | `metadata.deletionTimestamp`, `metadata.finalizers` |
| PullRequest | read only | `spec.gitRepositoryRef.name` |
| ControllerConfiguration | read only | `spec.instanceID` |

The GitRepository's provider block (`spec.github`, `spec.gitlab`, …) and `spec.scmProviderRef` are not checked
here. `spec.scmProviderRef.kind` defaults to `ScmProvider` (the API server fills it in). A GitRepository whose
provider is missing or mismatched is still `Ready` `True`; the controllers that use it report the error (C-82).

## When to evaluate

- **GR-1** Evaluate a GitRepository when it is created, when its `metadata.generation` changes (spec changes and
  the start of deletion), and when a PullRequest in the same namespace whose `spec.gitRepositoryRef.name` names
  it has disappeared from the API server. Also at start-up for every existing GitRepository. There is no
  periodic evaluation.

## Evaluation

To *evaluate* a GitRepository `G` in namespace `N`:

- **GR-2** If `G` no longer exists, do nothing.
- **GR-3** Check the instance ID (rule C-25). On drift the evaluation fails.
- **GR-4** *Deletion.* If `G` has a `metadata.deletionTimestamp` and carries the finalizer
  `gitrepository.promoter.argoproj.io/finalizer`, apply rule C-55. The dependents are the PullRequests in `N`
  whose `spec.gitRepositoryRef.name` is `G`'s name, including PullRequests that are being deleted; each is
  named by its `metadata.name`. With no dependents there is no cleanup: remove the finalizer. The evaluation ends
  here. While blocked it fails with, for example,
  `GitRepository default/my-repo still has dependent resource: my-pr` or
  `GitRepository default/my-repo still has dependent resource pr-a and 2 more`.
- **GR-5** If `G` is not being deleted and does not carry the finalizer, add it (an update of `G`). If that write
  fails, the evaluation fails.
- **GR-6** Otherwise the evaluation succeeded.

So a GitRepository stays (with its finalizer) as long as any PullRequest that references it exists in the API
server, even one that is itself terminating, and it is deleted within 10 seconds after the last one is gone
(rule C-55).

## Status and Events

- **GR-10** After each evaluation of a GitRepository that still exists, write its status as rules C-30 to C-34
  say, with no child readiness: `Ready` `True`/`ReconciliationSuccess`/`Reconciliation successful`, or rule
  C-31's values. The status has only `conditions`, `observedGeneration` and `instanceID`. If the GitRepository is
  gone, write nothing.
- **GR-11** Events: the Ready transition Event of rule C-42, and the `DeletionBlocked` Event of rule C-43 each
  time an evaluation finds the deletion blocked.

## Relation to the provider

Other controllers resolve a GitRepository to its provider and Secret as `common.md` rules C-80 to C-84 say
(exact error texts in C-82).

The ScmProvider/ClusterScmProvider controller counts GitRepositories as its dependents (`scm-provider.md`), so
the chain PullRequest → GitRepository → provider → Secret is torn down in that order: each object goes only
after everything that references it is gone.

## Notes on the original

- **GR-90** As in `scm-provider.md` SP-90, while deletion is blocked the Ready transition Event is emitted and
  `lastTransitionTime` is renewed on every blocked evaluation.
- **GR-91** A GitRepository that is being deleted but no longer carries this finalizer (another finalizer keeps
  it) is evaluated as live: GR-6 applies and `Ready` is `True`.
