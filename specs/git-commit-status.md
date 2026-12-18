# GitCommitStatus controller

A `GitCommitStatus` (GCS) is a promotion gate that evaluates a boolean expression over commit metadata (subject,
body, author, trailers) for each environment. `true` reports `success`, `false` reports `failure`.

All rules in `common.md` and in `commit-status.md` (GATE-*, EXPR-*) apply. Schemas:
`specs/crds/promoter.argoproj.io_gitcommitstatuses.yaml`, `..._promotionstrategies.yaml`,
`..._commitstatuses.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| GitCommitStatus | read; write `status` | `spec.promotionStrategyRef.name`, `spec.key`, `spec.description`, `spec.publishTo`, `spec.target`, `spec.expression` |
| PromotionStrategy | read only | `spec.gitRepositoryRef.name`, `spec.environments[]` with their `proposedCommitStatuses`, `spec.proposedCommitStatuses`, `status.environments[].branch`, `status.environments[].{proposed,active}.hydrated.{sha,subject,body,author}` |
| CommitStatus | create, update, delete (only its own); read | GATE-* |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.gitCommitStatus.workQueue.requeueDuration` |

`spec.target` is `active` (CRD default) or `proposed`.

The commit data comes entirely from the PromotionStrategy status. The controller does not read the git repository.

## Evaluation

To *evaluate* a GCS `G` in namespace `N`:

- **GCS-1** If `G` no longer exists, do nothing.
- **GCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **GCS-3** Read the PromotionStrategy (PS) named `spec.promotionStrategyRef.name` in `N`. If it does not exist, or
  rules C-21/C-22 hide it, the evaluation fails with an error description containing
  `referenced PromotionStrategy "<name>" not found`. `status.environments` keeps whatever it held before.
- **GCS-4** Compute the applicable environments (GATE-30) for key `spec.key` and side `proposed`. (The side is
  always `proposed`, whatever `spec.target` is.) Start a new, empty `status.environments` list.
- **GCS-5** For each applicable environment, in order, with branch `B`:
  1. Find the entry of `PS.status.environments` whose `branch` is `B`. If there is none, the evaluation fails with
     `environment "<B>" not found in PromotionStrategy status`.
  2. `proposedSha` = `proposed.hydrated.sha`; `activeSha` = `active.hydrated.sha`. Let `side` = `spec.target`;
     `targetSha` = `activeSha` if `side` is `active`, else `proposedSha`.
  3. If `targetSha` is empty, the evaluation fails with
     `commit SHA not yet available for branch "<B>" (target=<spec.target>): PromotionStrategy may not be fully reconciled`.
  4. Build the commit record `Commit` (GCS-10) from `<side>.hydrated` of that PS entry.
  5. Evaluate `spec.expression` (GCS-11). On an expression error the evaluation fails; the error description
     contains the branch and the expression error.
  6. `phase` = `success` if the result is `true`, `failure` if `false`.
  7. Append `{branch: B, proposedHydratedSha: proposedSha, activeHydratedSha: activeSha, targetedSha: targetSha,
     phase, expressionResult: <the boolean>}` to `status.environments`.
  8. Write the child CommitStatus (GATE-2 to GATE-7) with `key` = `spec.key`, `spec.sha` = **`proposedSha`**
     (whatever `spec.target` is), `spec.phase` = `phase`, `spec.description` = `spec.description`, no URL.
     (If `proposedSha` is empty the API server rejects the write and the evaluation fails.)
  9. Emit the phase-change Event (GATE-20). The previous phase is the `phase` of the entry for `B` in `G`'s
     `status.environments` before this evaluation.
- **GCS-6** Delete orphans (GATE-10). Apply child readiness (GATE-8). The evaluation succeeded; write the status
  (rules C-30 to C-34).
- **GCS-7** If any step fails, the evaluation fails (rule C-31). Children already written stay. The status written
  with the failure MAY hold the entries built so far or the previous list; the suite does not check it.

## Expression

- **GCS-10** The commit record has these fields (all strings unless stated):

  | Field | Value |
  | --- | --- |
  | `Commit.SHA` | `targetSha` |
  | `Commit.Subject` | `<side>.hydrated.subject` |
  | `Commit.Body` | `<side>.hydrated.body`: the message without the subject line, trimmed; for the active side the promoter's own trailer lines listed in CTP-21 are already removed, for the proposed side nothing is removed (`change-transfer-policy.md` CTP-21) |
  | `Commit.Author` | `<side>.hydrated.author` |
  | `Commit.Trailers` | map from trailer key to a list of values (GCS-12) |
- **GCS-11** The environment is **typed** (EXPR-21): the only variable is `Commit`, with exactly the fields of
  GCS-10, and the result type is boolean. An unknown variable or field (for example `Commit.Invalid`), a syntax
  error (for example `Commit.Invalid..Field`), or a non-boolean result is an expression error, found when the
  expression is compiled. Examples: `Commit.Author != ""`, `Commit.Subject startsWith "feat:"`,
  `!(Commit.Subject startsWith "Revert")`, `"yes" in Commit.Trailers["Approved"]`,
  `len(Commit.Trailers["Signed-off-by"]) > 0`.
- **GCS-12** *Trailers.* `Commit.Trailers` holds the trailers of the text `Commit.Body` (so, for the active side, never
  the promoter's own trailers, which CTP-21 removed) as `git.md` GIT-35 defines
  them: what `git interpret-trailers --only-trailers` prints when given `Commit.Body` on its input, parsed line by
  line:
  - split the output into lines (after trimming leading and trailing white space of the whole output);
  - a line without `:` is ignored;
  - otherwise the key is the text before the first `:`, trimmed; the value is the text after it, trimmed;
  - values are appended to the key's list in order; a key may have several values.

  The map is never nil; with no trailers it is empty, and a missing key gives an empty list.

  Git's rules decide what counts as a trailer. In summary: trailers are in the last paragraph of the input (after
  the last blank line), and the first paragraph of the input is never a trailer block because git treats it as the
  title. Since `Commit.Body` has no subject line, a body that consists of a single paragraph of trailers is
  therefore **not** recognized. This is how the original behaves; implementations MUST match it.

## When to evaluate

- **GCS-20** Evaluate a GCS soon after it is created and after each change to its `metadata.generation`.
- **GCS-21** Evaluate the GCSs that reference a PS (GATE-40) when it is created or deleted, when its
  `metadata.generation` changes, when the number of `status.environments` changes, or when any environment's
  `status.environments[].active.hydrated` or `.proposed.hydrated` changes (an environment present before and after
  is matched by `branch`; a new branch counts as a change).
- **GCS-22** After a successful evaluation, evaluate again after the ControllerConfiguration's current
  `spec.gitCommitStatus.workQueue.requeueDuration`. It MAY evaluate more often.
- **GCS-23** After a failed evaluation, retry as rule C-35 says.

## Events

- **GCS-30** `CommitStatusPhaseChanged` (GATE-20; `failure` gives a `Warning`), `OrphanedCommitStatusDeleted`
  (GATE-10), and the Ready transition Event of rule C-42.
