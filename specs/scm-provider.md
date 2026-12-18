# ScmProvider and ClusterScmProvider controllers

A `ScmProvider` (namespaced) or `ClusterScmProvider` (cluster-scoped) says which SCM a GitRepository lives on
and where its credentials are. These two controllers do not talk to the SCM. They keep the provider from being
deleted while GitRepositories use it, keep its credentials Secret from being deleted while the provider uses
it, and report `Ready`. How other controllers find a provider and its Secret is in `common.md` (rules C-80 to
C-84).

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_scmproviders.yaml`,
`..._clusterscmproviders.yaml`, `..._gitrepositories.yaml`.

In this file *provider* means either kind. For a provider `P`:

| | ScmProvider | ClusterScmProvider |
| --- | --- | --- |
| *Secret namespace* `S` | `P.metadata.namespace` | the controller namespace |
| *Provider finalizer* | `scmprovider.promoter.argoproj.io/finalizer` | `clusterscmprovider.promoter.argoproj.io/finalizer` |
| *Secret finalizer* | `scmprovider.promoter.argoproj.io/secret-finalizer` | `clusterscmprovider.promoter.argoproj.io/secret-finalizer` |
| *Dependents* | GitRepositories in `P`'s namespace with `spec.scmProviderRef.kind: ScmProvider` and `spec.scmProviderRef.name` = `P`'s name | GitRepositories in any namespace with `spec.scmProviderRef.kind: ClusterScmProvider` and `spec.scmProviderRef.name` = `P`'s name |
| Dependent's name in messages | `<repo name>` | `<repo namespace>/<repo name>` |
| *Sibling providers* (for Secret sharing) | ScmProviders in `P`'s namespace | all ClusterScmProviders |
| `<Kind>` in messages | `ScmProvider` | `ClusterScmProvider` |

Dependents and siblings include objects being deleted. Objects hidden by rules C-14, C-21, C-22 and C-27 do not
count.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| ScmProvider, ClusterScmProvider | read; add/remove own finalizer; write `status` | `spec.secretRef.name`, `metadata.deletionTimestamp`, `metadata.finalizers` |
| GitRepository | read only | `spec.scmProviderRef.kind`, `spec.scmProviderRef.name` |
| Secret | read; patch `metadata.finalizers` only (C-84) | `metadata.finalizers`, `metadata.deletionTimestamp` |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.clusterScmProvider.mode` |

## Which controllers run

- **SP-1** The ScmProvider controller always runs. The ClusterScmProvider controller runs only if
  `spec.clusterScmProvider.mode` was not `Disabled` at start-up (rule C-13). When it does not run,
  ClusterScmProviders get no finalizer, no status and no Events, and their Secrets get no finalizer.

## When to evaluate

- **SP-2** Evaluate a provider when it is created, when its `metadata.generation` changes (spec changes and the
  start of deletion), and when a GitRepository whose `spec.scmProviderRef` names it (same kind; for a
  ScmProvider, same namespace) has disappeared from the API server. Also at start-up for every existing
  provider. Changes to Secrets do not trigger an evaluation. There is no periodic evaluation.

## Evaluation

To *evaluate* a provider `P`:

- **SP-3** If `P` no longer exists, do nothing.
- **SP-4** Check the instance ID (rule C-25). On drift the evaluation fails.
- **SP-5** *Deletion.* If `P` has a `metadata.deletionTimestamp` and carries its provider finalizer, apply rule
  C-55 with `P`'s dependents (names as in the table above). When there are no dependents, the cleanup is:
  1. If `P.spec.secretRef` is set, read the Secret `S/<secretRef.name>`. If it exists, carries the Secret
     finalizer, and no sibling provider **other than `P`** (compared by name) has a `spec.secretRef.name` equal to
     that name, remove the Secret finalizer from it (SP-10). A missing Secret is not an error.
  2. Then remove the provider finalizer from `P`.

  If step 1 fails, the evaluation fails and the provider finalizer stays, so both steps are retried. The
  evaluation ends here whether or not deletion was blocked. (While blocked, rule C-55 makes it fail with, for
  example, `ScmProvider default/my-provider still has dependent resource: my-repo` or
  `ClusterScmProvider my-csp still has dependent resource default/repo-a and 2 more`.)
- **SP-6** If `P` is not being deleted and does not carry its provider finalizer, add it (an update of `P`). If
  that write fails, the evaluation fails.
- **SP-7** *Ensure the Secret finalizer.* If `P.spec.secretRef` is set, read the Secret `S/<secretRef.name>`. If
  it does not exist, or has a `metadata.deletionTimestamp`, skip this step (no error). Otherwise add the Secret
  finalizer to it if missing (SP-10). If the read (other than "not found") or the write fails, the evaluation
  fails with `failed to ensure Secret finalizer: <error>`.
- **SP-8** *Release stale Secret finalizers.* For every Secret in `S` that carries the Secret finalizer and whose
  name is not the `spec.secretRef.name` of any sibling provider (including `P` itself), remove the Secret
  finalizer (SP-10). Go on past failures; if any failed, the evaluation fails with
  `failed to remove stale Secret finalizers: <errors>`. This is how a Secret is released when a provider's
  `spec.secretRef` changes.
- **SP-9** Otherwise the evaluation succeeded.

The Secret's contents are not checked here. A provider whose Secret is missing, empty or lacks the keys below
is still `Ready` `True`; the error shows up in the controllers that use it (C-82).

### Writing Secret finalizers

- **SP-10** A Secret's finalizers are changed with a patch that touches only `metadata.finalizers` and that
  fails if the Secret changed since it was read (optimistic locking on `metadata.resourceVersion`). The rest of
  the Secret, in particular `data`, MUST stay as it is (rule C-84). A failed patch is not retried within the
  same evaluation; the evaluation fails and rule C-35 retries it.

## Status and Events

- **SP-20** After each evaluation of a provider that still exists, write its status as rules C-30 to C-34 say,
  with no child readiness: `Ready` `True`/`ReconciliationSuccess`/`Reconciliation successful`, or rule C-31's
  values with the error descriptions above. The status has only `conditions`, `observedGeneration` and
  `instanceID`. If the provider is gone (finalizer removed), write nothing.
- **SP-21** Events: the Ready transition Event of rule C-42, and the `DeletionBlocked` Event of rule C-43 each
  time an evaluation finds the deletion blocked.

## Provider types and Secret keys

Exactly one provider block is set in `spec` (the CRD enforces this for ScmProvider, ClusterScmProvider and
GitRepository). A GitRepository must set the same block as its provider (C-82, `wrong ScmProvider configured
for Repository`). The Secret keys each block reads, how they are sent, and the errors when they are missing are
defined in `scm.md` SCM-5 and SCM-6 (API) and `git.md` GIT-5 and GIT-7 (git). Those errors come from the
controllers that use the provider, never from this one. (The `fake` block, used only by the original's unit
tests, reads no keys.) An Azure DevOps ClusterScmProvider with `spec.azureDevOps.workloadIdentity` has no Secret
(C-83).

## Resolution by other controllers

Other controllers find a GitRepository's provider and Secret as `common.md` rules C-80 to C-84 say, with the
exact error texts of rule C-82 (for example `secret from ScmProvider not found: secrets "my-secret" not found`).
Those rules are the definition `pull-request.md` (PR-1, PR-2) and the other feature specs refer to.

## Rules the API server enforces

| Rule | Message |
| --- | --- |
| A ScmProvider has no `spec.azureDevOps.workloadIdentity` field | with strict field validation: `unknown field`; otherwise the field is dropped |
| ClusterScmProvider: `spec.secretRef` with `spec.azureDevOps.workloadIdentity` | `secretRef must not be set when azureDevOps.workloadIdentity is used` |
| ClusterScmProvider: `workloadIdentity` with a custom Azure DevOps domain | `workloadIdentity is only supported for Azure DevOps Services` |
| Not exactly one provider block (all three kinds) | `exactly one of the fields in [github gitlab forgejo gitea bitbucketCloud bitbucketDataCenter azureDevOps fake] must be set` |

## Notes on the original

- **SP-90** While deletion is blocked, the original does not reset the previous `Ready` condition first, so it
  emits the Ready transition Event (C-42) and sets a new `lastTransitionTime` on every blocked evaluation, even
  though the condition did not change. Rule C-41 allows folding these Events.
- **SP-91** A provider that is being deleted but no longer carries its provider finalizer (for example another
  finalizer keeps it) is evaluated like a live one by SP-7 to SP-9, without SP-6.
- **SP-92** Because Secret changes trigger nothing, a Secret created after its provider gets its finalizer only at
  the provider's next evaluation (for example after a spec change or a restart).
