# DependentsSuccessfulCommitStatus controller

A `DependentsSuccessfulCommitStatus` (DSCS) is the *ordering gate* of a PromotionStrategy. For each environment
it reports `success` once every environment it depends on has promoted the **same dry commit** and is healthy, and
`pending` otherwise. The PromotionStrategy adds the gate's key to every environment's proposed commit statuses
(`promotion-strategy.md` PS-40), so an environment's promotion pull request can only merge after its upstream
environments have caught up.

The dependency graph comes from the PromotionStrategy: either the explicit `spec.environments[].dependsOn`, or
otherwise a linear chain in list order.

All rules in `common.md` and the gate conventions of `commit-status.md` (GATE-*, TPL-*) apply. Schemas:
`specs/crds/promoter.argoproj.io_dependentssuccessfulcommitstatuses.yaml`, `..._promotionstrategies.yaml`,
`..._commitstatuses.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| DependentsSuccessfulCommitStatus | read; write `status` | `spec.promotionStrategyRef.name`, `spec.key`, `spec.url.template`, `spec.url.options`, `spec.publishTo` |
| PromotionStrategy | read only | `metadata.name`, `spec.gitRepositoryRef.name`, `spec.environments[].branch`, `spec.environments[].dependsOn`, `status.environments[]`: `branch`, `proposed.dry.sha`, `proposed.note.drySha`, `proposed.hydrated.sha`, `active.dry.sha`, `active.dry.commitTime`, `active.commitStatuses[].{key,phase}` |
| CommitStatus | create, update, delete (only its own, plus the legacy objects of DSCS-30); read | GATE-* |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.dependentsSuccessfulCommitStatus.workQueue.requeueDuration` |

Terms, for a PS status entry `e`:

- `e.hydratedFor` (the dry SHA the environment's hydrator has processed) = `e.proposed.note.drySha` if that is
  present and non-empty, else `e.proposed.dry.sha`.
- `e.statusesPass` = every entry of `e.active.commitStatuses` has `phase` `success`. An empty list passes.

## Evaluation

To *evaluate* a DSCS `D` in namespace `N`:

- **DSCS-1** If `D` no longer exists, do nothing.
- **DSCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **DSCS-3** Read the PromotionStrategy `PS` named `spec.promotionStrategyRef.name` in `N`. The evaluation fails
  if it does not exist, or if rules C-21/C-22 hide it. The error description contains
  `referenced PromotionStrategy "<name>" not found`.
- **DSCS-4** Build the graph (DSCS-10). If that fails, the evaluation fails, and nothing is written or deleted.
  The error description contains the graph error, for example the unknown branch name.
- **DSCS-5** Index `PS.status.environments` by `branch`. Start a new, empty `status.environments`. For each branch
  `B` of the graph, in `PS.spec.environments` order:
  1. Let `e` be the PS status entry for `B`. If there is none, treat every field of `e` as empty.
  2. Let `target = e.hydratedFor`. Compute the upstream snapshots and the pending decision (DSCS-20) using `target`
     and `e.active.dry.commitTime`.
  3. Start the status entry `{branch: B, activeCommitStatuses: e.active.commitStatuses, upstreams: <snapshots>}`.
     Omit empty lists.
  4. *No proposed change.* If `e.active.dry.sha == e.proposed.dry.sha` (this includes both being empty), do not
     write a CommitStatus for `B`.
     - If the child CommitStatus for `B` (GATE-2) exists, keep it: it counts as a child of this evaluation for
       orphan clean-up and readiness. Copy its fields into the entry: `phase` = its `spec.phase`, `description` =
       its `spec.description`, `url` = its `spec.url`, `reportedSha` = its `spec.sha`.
     - Append the entry and continue with the next branch.
  5. Otherwise `phase` = `pending` if DSCS-20 says pending, else `success`.
  6. Write the child CommitStatus (GATE-2 to GATE-7) with:
     - `spec.sha` = `e.proposed.hydrated.sha` (if this is empty, the API server rejects the write and the
       evaluation fails);
     - `spec.name` = `spec.key` **alone**, not `key/B`;
     - `spec.phase` = `phase`;
     - `spec.description` = the pending reason from DSCS-20 if `phase` is `pending` and the reason is non-empty;
       `<B> - waiting for upstream environments` if `phase` is `pending` and the reason is empty;
       `<B> - all dependent environments promoted and successful` if `phase` is `success`;
     - `spec.url` from DSCS-12, or absent.
  7. Set the entry's `phase`, `description`, `url` (if any) and `reportedSha` (= `spec.sha`) to the values just
     written, and append it.
  8. Emit the phase-change Event (GATE-20). The previous phase is the `spec.phase` of the child as it existed
     before this write; there is none if the child did not exist.
- **DSCS-6** Delete orphans (GATE-10), then the legacy CommitStatuses (DSCS-30). Apply child readiness (GATE-8),
  where the children are the written and the kept CommitStatuses. The evaluation succeeded.
- **DSCS-7** If any step fails, the evaluation fails (rule C-31). Children already written stay. The status written
  with the failure MAY hold the entries built so far or the previous list; the suite does not check it.

## The graph

- **DSCS-10** The graph has one node per entry of `PS.spec.environments`, in that order.
  - If `PS.spec.environments` is empty, the error is
    `PromotionStrategy "<PS name>" has no environments to build a dependency graph from`.
  - *Explicit:* if at least one environment has a non-empty `dependsOn`, each node's upstreams are its own
    `dependsOn`, in the written order. An environment without `dependsOn` is a root.
  - *Linear:* otherwise each environment depends on the one before it, and the first is a root.
- **DSCS-11** Validation, in this order:
  1. A branch listed twice in `PS.spec.environments`: `duplicate branch "<B>" in environments`.
  2. Nodes in order, each node's `dependsOn` in order: an upstream that is not a node gives
     `branch "<B>" depends on unknown branch "<U>"`.
  3. A dependency cycle: `environments contain a dependency cycle`.

  (The CRD already forbids a branch that depends on itself.)
- **DSCS-12** *URL.* If `spec.url.template` is non-empty, render it (TPL-1 to TPL-9) with options `spec.url.options`.
  The data root has these fields:
  - `DependentsSuccessfulCommitStatus`: `D`
  - `PromotionStrategy`: `PS`
  - `Environment`: `B`
  - `DependsOn`: the direct upstreams of `B` (a list of strings, possibly empty)
  - `DependsOnQuery`: `env=<q(u1)>&env=<q(u2)>…` over `DependsOn`, where `q` is the `urlQueryEscape` function of TPL-9, or `""`
    when `DependsOn` is empty

  The result MUST parse as a URL with scheme `http` or `https`. If it does not, the evaluation fails with
  `URL scheme is not http or https: <scheme>`. Example: the template
  `https://example.com/ui?env={{ .Environment }}{{ if .DependsOnQuery }}&{{ .DependsOnQuery }}{{ end }}` gives
  `https://example.com/ui?env=environment/staging&env=environment%2Fdevelopment` for staging in the linear chain
  development → staging.

## Upstream evaluation

- **DSCS-20** For branch `B`, with `target` and `t0 = e.active.dry.commitTime` from DSCS-5:
  1. *Ancestors.* List every transitive upstream of `B` once. For each direct upstream of `B` in order, visit it.
     To visit `U`: if `U` was already visited, return; otherwise visit each of `U`'s own upstreams in order, then
     append `U`. The result lists roots before their dependents.
  2. *Snapshots.* For each ancestor `U`, in that order, compute `check(U)` (DSCS-21). Record
     `{branch: U, satisfied: not pending, reason}`; the reason is omitted when empty.
  3. *Decision.* Go through the **direct** upstreams of `B` in order. The first one whose snapshot is not satisfied
     makes `B` pending, and its reason is the pending reason. If all direct upstreams are satisfied (or `B` is a
     root), `B` is not pending and the reason is empty.
- **DSCS-21** `check(U)`, for upstream `U`, against `target` and `t0`, gives *pending* and a *reason*:
  1. If the PS has no status entry for `U`: pending, `Waiting for "<U>" environment status to be reported`.
     Otherwise let `u` be that entry.
  2. If `u.hydratedFor != target`: pending,
     `Waiting for hydrator on "<U>" to process dry <target7> (currently <current7>)`. `<target7>` is the first 7
     characters of `target`. `<current7>` is the first 7 characters of `u.hydratedFor`, or `none` if it is empty.
  3. If `u.active.dry.sha == target` (the upstream has merged the target):
     - If `u.active.dry.commitTime` is earlier than `t0`: pending,
       `Previous environment's commit is older than current environment's commit`.
     - Otherwise the result is `statuses(u)` (DSCS-22).
  4. Otherwise, the upstream has not merged the target. Let `noOp = (u.hydratedFor != u.proposed.dry.sha)` and
     `hasPending = (u.active.dry.sha != u.proposed.dry.sha)`. If `noOp` is false, or `hasPending` is true: pending,
     `Waiting for "<U>" to be promoted`.
  5. Otherwise (a clean no-op): if `statuses(u)` is pending, return it.
  6. Then look past the no-op: for each of `U`'s own upstreams `V`, in order, compute `check(V)` with the same
     `target` and `t0`. Return the first pending result.
  7. Otherwise: not pending, empty reason.
- **DSCS-22** `statuses(u)`: if `u.statusesPass`, the result is not pending. Otherwise it is pending, with this
  reason:
  - if `u.active.commitStatuses` has exactly one entry: `Waiting for <who> "<key>" commit status to be successful`;
  - otherwise: `Waiting for <who> commit statuses to be successful`.

  `<who>` is `"<u.branch>" environment's`, or `previous environment's` if `u.branch` is empty.
- **DSCS-23** Quoting. In DSCS-21 and DSCS-22, `"<X>"` means `X` in double quotes. Backslashes, double quotes and
  non-printable characters are escaped as in a Go or JSON string literal. Branch names allowed by the CRDs contain
  none of these.

Examples, for a linear chain dev → staging and `target` = `abcdef1…`:

| Upstream (`dev`) state | `staging` |
| --- | --- |
| no PS status entry for `dev` | pending, `Waiting for "dev" environment status to be reported` |
| `dev` hydrator still at `1234567…` | pending, `Waiting for hydrator on "dev" to process dry abcdef1 (currently 1234567)` |
| `dev` merged the target; its active gate `health` is `pending` | pending, `Waiting for "dev" environment's "health" commit status to be successful` |
| `dev` merged the target; all its active statuses are `success` | success |
| `dev` proposes the target but has not merged it | pending, `Waiting for "dev" to be promoted` |

The root (`dev`) has no upstreams, so its gate is `success` whenever it has a proposed change.

## Legacy clean-up

- **DSCS-30** For each environment of `PS.spec.environments` at index 1 or later, with branch `B`, let
  `n = SafeName("promoter-previous-env-" + SafeName(PS.metadata.name + "-" + B))`.
  - If a CommitStatus named `n` exists in `N` with the label
    `promoter.argoproj.io/commit-status: promoter-previous-environment`, delete it. Ownership does not matter.
  - For each deletion, emit the Event of GATE-10 on `D`.
  - A CommitStatus that is already gone is not an error. A CommitStatus with any other label value MUST NOT be
    deleted.

## When to evaluate

- **DSCS-40** Evaluate a DSCS soon after it is created, and after each change to its `metadata.generation`.
- **DSCS-41** Evaluate the DSCSs that reference a PS (GATE-40) when any of these happens:
  - the PS is created or deleted;
  - its `metadata.generation` changes;
  - the number of entries in its `status.environments` changes;
  - any environment's `status.environments[].active` or `status.environments[].proposed` changes in any field.

  Changes elsewhere in the PS status (pull requests, conditions, history) need not trigger an evaluation.
- **DSCS-42** After a successful evaluation, evaluate again after the ControllerConfiguration's current
  `spec.dependentsSuccessfulCommitStatus.workQueue.requeueDuration`. The controller MAY evaluate more often.
- **DSCS-43** After a failed evaluation, retry as rule C-35 says.

## Events

- **DSCS-50** The controller emits `CommitStatusPhaseChanged` (GATE-20), `OrphanedCommitStatusDeleted` (GATE-10,
  DSCS-30), and the Ready transition Event of rule C-42.

## Notes

- When an environment has no proposed change (DSCS-5.4), the last reported gate stays as it was, and it is
  mirrored into the status. It is not re-evaluated until a new proposed change appears.
- The gate compares upstreams against the dry SHA *this* environment is promoting, not against whether they are
  merely healthy. A downstream environment therefore cannot overtake its upstreams with a newer change.
- `spec.name` on the child is the bare key, so the SCM shows one stable context name (for example
  `dependents-successful`) for every environment.
