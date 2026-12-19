# ChangeTransferPolicyHistory controller

A `ChangeTransferPolicyHistory` (CTPH) lists the most recent promotions of one environment: one entry per commit
on the active branch's first-parent line, newest first, at most 20. Each entry says which pull request
promoted the commit, which proposed commit it came from, and which commit statuses were reported at the time.
The data comes from git only: promotion-history notes (`refs/notes/promoter.history`) and, where a commit has
no note, the trailers in its commit message (`git.md` GIT-50, GIT-51). The ChangeTransferPolicy controller creates and owns
the CTPH (`change-transfer-policy.md`, CTP-15) and writes the notes (CTP-31); restores write them too
(`restore-active-commit.md` RAC-41, `git.md` GIT-70).

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_changetransferpolicyhistories.yaml`,
`..._changetransferpolicies.yaml`, `..._restoreactivecommits.yaml`, `..._controllerconfigurations.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| ChangeTransferPolicyHistory | read; write `status` | `spec.gitRepositoryRef.name`, `spec.activeBranch`, `spec.activePath`, `status.history` |
| ChangeTransferPolicy | read only (watched) | `status.active.hydrated.sha`, `status.pullRequest` |
| RestoreActiveCommit | read only (watched) | `spec.promotionStrategyRef.name`, `spec.branch`, `status.restoredFrom` |
| GitRepository, ScmProvider, ClusterScmProvider, Secret | read only | to reach the repository |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.changeTransferPolicyHistory.workQueue.requeueDuration` |

## Evaluation

To *evaluate* a CTPH `H` in namespace `N`, with `A` = `H.spec.activeBranch` and the *metadata path* as in
`change-transfer-policy.md` (Terms) for `H.spec.activePath` (`git.md` GIT-20):

- **CTPH-1** If `H` no longer exists, do nothing. (There is no finalizer; a Terminating `H` is evaluated like any
  other.)
- **CTPH-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **CTPH-3** Read `spec.changeTransferPolicyHistory.workQueue.requeueDuration`; if that fails the evaluation
  fails with `failed to get global promotion configuration: <cause>`.
- **CTPH-4** Get access to the repository `H.spec.gitRepositoryRef.name` in `N` and bring the local copy up to
  date. Errors as in `change-transfer-policy.md` CTP-12 (`failed to get ScmProvider and secret for repo
  "<repo>": ...`, `failed to create git auth provider for ScmProvider "<name>": ...`, `failed to get
  GitRepository: ...`, `failed to clone repo "<repo>": ...`).
- **CTPH-5** Read the tip `T` of `A` from the remote. Error: `failed to get SHA for active branch "<A>": <cause>`.
- **CTPH-6** *Skip.* If `status.history` is non-empty and its first entry has a `pullRequest` with a non-empty
  `id`, `pullRequest.mergedTargetSha` = `T` and `active.hydrated.sha` = `T`, and the remote
  `refs/notes/promoter.history` is the same as the copy this process last fetched (`git.md` GIT-50), then leave
  `status.history` as it is (the evaluation succeeds). Otherwise go on. (This is an optimisation; an
  implementation MAY always rebuild, since the result is the same.)
- **CTPH-7** Build the history (CTPH-10) and set `status.history` to it. Error: `failed to calculate history for
  active branch "<A>": <cause>`.
- **CTPH-8** Write the status and the `Ready` condition (rules C-30 to C-34; no child readiness). On failure,
  `status.history` keeps its previous value.

## Building the history

- **CTPH-10** Fetch both notes refs (`failed to fetch git notes: <cause>`). List the first-parent commits of the
  remote-tracking `A` (`git.md` GIT-12), starting at the tip, at most 20 (`failed to get rev-list commit history for
  active branch "<A>": <cause>`). Call this list `L`, newest first.
- **CTPH-11** *Trailers of a commit `c`.* The history of `c` (`git.md` GIT-51): its promotion-history note if it
  is not absent, otherwise the trailers of its commit message (GIT-36). The *first value* of a key is its first list element, or empty.
  If reading them fails, `c` gets no entry (it is skipped, no error).
- **CTPH-12** *Active snapshots.* Walk `L` from newest to oldest. For each commit whose trailers (CTPH-11) have no
  `Promoter-restored-from` and a non-empty first `Sha-hydrated-active` value `X`: if no snapshot for `X` was
  recorded yet, record these trailers as *the snapshot for `X`*. (So the snapshot that describes a commit `X` is
  the trailers of the newest later commit that names `X` as the active commit it was promoted on top of.)
- **CTPH-13** For each commit `c` of `L`, in order (newest first), build an entry (CTPH-14) and append it.
  `status.history` is that list (empty list if `L` is empty or all are skipped).
- **CTPH-14** *Entry for `c`*, with `t` = trailers of `c` (CTPH-11) and `v(k)` = first value of `k` in `t`:
  - `active.hydrated`: commit metadata of `c` (`git.md` GIT-30), with the
    known trailer lines removed from `body` exactly as `change-transfer-policy.md` CTP-21 does for
    `status.active.hydrated`. If reading it fails, the field is left empty.
  - `active.dry`: dry metadata of `c` with the active path (`git.md` GIT-22; empty if absent or unreadable).
  - `active.commitStatuses`: from the snapshot for `c` (CTPH-12), if there is one; otherwise an empty list. For
    each *key* found under prefix `Commit-status-active-` (CTPH-15) in the snapshot: `{key, phase:
    v'("Commit-status-active-<key>-phase"), url, description}` where `v'` reads the snapshot; `url` =
    `v'("Commit-status-active-<key>-url")` if it is empty or starts with `http://` or `https://`, otherwise
    empty; `description` = `v'("Commit-status-active-<key>-description")` decoded as a JSON string literal
    (empty if absent or not a valid JSON string).
  - `proposed.hydrated`: commit metadata of `v("Sha-hydrated-proposed")` when non-empty (left empty if absent or
    unreadable).
  - `proposed.commitStatuses`: the same as `active.commitStatuses`, but from `t` itself with prefix
    `Commit-status-proposed-`. An empty list is written as an absent field (the same for `active.commitStatuses`).
  - `pullRequest` (always present):
    - `id`: `v("Pull-request-id")`;
    - `url`: `v("Pull-request-url")` if it starts with `http://` or `https://`, otherwise left out;
    - `prCreationTime`: `v("Pull-request-creation-time")` parsed as RFC 3339; left out if absent or unparsable;
    - `prMergeTime`: `v("Pull-request-merge-time")`, the same way;
    - `mergedTargetSha`: the SHA of `c` (always).
    - `state` is not set.
  - `mergeCommitSnapshotMismatch`: true if `v("Promoter-merge-commit-snapshot-mismatch")` is exactly `true`.
  - `restoredFrom`: `v("Promoter-restored-from")` (left out when empty).
  - `restoreUnblockedAt`: `v("Promoter-restore-unblocked-at")` parsed as RFC 3339; left out if absent or
    unparsable.

  A restore commit (`git.md` GIT-70) carries a copy of the trailers of the commit it restored plus
  `Promoter-restored-from`, so its entry repeats that commit's pull request and proposed data.
- **CTPH-15** *Keys under a prefix.* Take every trailer key that starts with the prefix. Remove the prefix. If
  the rest is empty, ignore it. Split the rest on `-`; if there is only one part, ignore it. Otherwise the key is
  the rest without its last `-`-separated part (`deploy-check-phase` → `deploy-check`; `-phase` → the empty key).
  Each key appears once. The order of the keys is not specified (see Notes).

## When to evaluate

- **CTPH-20** Evaluate `H` soon after it is created, and after each change to its `metadata.generation` or its
  annotations.
- **CTPH-21** Evaluate the CTPH whose name is the history name (`change-transfer-policy.md` CTP-15) of a CTP, in
  the CTP's namespace, soon after that CTP is updated so that `status.active.hydrated.sha` changes, or
  `status.pullRequest` changes in `id`, `state` or `mergedTargetSha`, or appears or disappears. CTP creation and
  deletion need not trigger it.
- **CTPH-22** Evaluate the CTPH of the CTP selected by a RestoreActiveCommit (`change-transfer-policy.md`, Terms)
  soon after that RestoreActiveCommit is deleted or its `status.restoredFrom` changes. The CTPH is found by name
  alone: the history name (CTP-15) of `SafeName(<spec.promotionStrategyRef.name> + "-" + <spec.branch>)`, whether
  or not that CTP exists; if no CTPH has that name, nothing happens.
- **CTPH-23** Evaluate the CTPH when the ChangeTransferPolicy controller asks for it after writing a
  promotion-history note (`change-transfer-policy.md` CTP-30).
- **CTPH-24** After a successful evaluation, evaluate `H` again after the current
  `spec.changeTransferPolicyHistory.workQueue.requeueDuration` (rule C-11). It MAY evaluate more often.
- **CTPH-25** After a failed evaluation, retry as rule C-35 says.

## Events

- **CTPH-30** Only the Ready transition Event of rule C-42.

## Notes

- *Key order is random in the original.* The original collects commit status keys (CTPH-15) by iterating a hash
  map, so the order of `commitStatuses` entries in a history entry can differ between evaluations. Tests MUST NOT
  rely on that order; implementations SHOULD use a stable order (for example sorted by key).
- *Empty key.* A trailer `Commit-status-proposed--phase` gives an entry with key `""`.
- *Phase without validation.* `phase` is copied as written in the trailer (it may be empty when only a `-url`
  trailer exists for the key).
- *Entries the CRD rejects.* An empty key, an empty phase or a phase outside `pending`/`success`/`failure` fails the
  CRD validation of the status write; rule C-37 then applies (only the `Ready` condition is written). The suite
  does not write such trailers.
- *`mergedTargetSha` on every entry* is the entry's own commit, also for commits that were not made by a pull
  request merge.
- *Snapshot lookups skip restores.* A restore commit's trailers are a copy of an older promotion's and would name
  an old `Sha-hydrated-active`, so CTPH-12 ignores them.
