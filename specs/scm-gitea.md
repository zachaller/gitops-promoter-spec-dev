# SCM providers: Gitea and Forgejo

HTTP contract for ScmProviders with `spec.gitea` or `spec.forgejo`. Both use the same API and the same rules;
differences are marked. Common rules are in `scm.md`. Placeholders: `<owner>`, `<repo>` = GitRepository
`spec.gitea.owner`/`name` (or `spec.forgejo.*`); `<n>` = PR ID (the pull request `number`, which Gitea also calls
the index).

## Base URL and headers

- **GT-1** API base: `https://<domain>/api/v1` (`domain` is required). Every request sends either
  `Authorization: token <Secret token>` or Basic `<username>:<password>` (scm.md SCM-5, SCM-6). JSON bodies use
  `Content-Type: application/json`.
- **GT-2** The original's SDK calls `GET /api/v1/version` once when it builds a client (the fake server answers
  `1.22.0` for Gitea and `9.0.0+gitea-1.22.0` for Forgejo). Implementations MAY skip it.
- **GT-3** `<P>` below is `/repos/<owner>/<repo>/pulls`.

## Operation: find open pull request

- **GT-10** `GET <P>?state=open&page=<p>&limit=50` for `p` = 1, 2, .... A pull request matches when `head.label`
  = source branch and `base.label` = target branch (for same-repository pull requests the label is the branch
  name). The first match wins: ID = `number`, creation time = `created_at`, labels = `labels[].name`
  (reported).
- **GT-11** Paging continues while there is a next page: per the `Link` header when present (`rel="next"`),
  otherwise while a page has 50 items. An empty page ends the walk. After 200 pages without an end, fail with
  `no open pull request from "<source>" to "<target>" in the first 200 pages of open pull requests`.

## Operation: get pull request

- **GT-15** `GET <P>/<n>`. `404` → not found. `merged: true` → `merged` (merged target SHA =
  `merge_commit_sha`, merge time = `merged_at`); `state: "closed"` → `closed`; else `open` (archived
  repositories still allow closing; scm.md SCM-32).

## Operation: create pull request

- **GT-20** `POST <P>` with `{"head": <source>, "base": <target>, "title", "body": <description>}`. Success
  `201`; result ID = `number`.
- **GT-21** Server refusals: `409` a pull request already exists for the branches; `422` no changes between
  the branches; `404` a branch does not exist; `423` the repository is archived.

## Operation: update pull request

- **GT-25** `PATCH <P>/<n>` with `{"title": <title>, "body": <description>}`.

## Operation: merge pull request

- **GT-30** First `GET <P>/<n>`. If its `state` is not `open`, stop: the operation succeeds and does nothing
  (merged target SHA empty). A failed GET fails the operation.
- **GT-31** Otherwise `POST <P>/<n>/merge` with
  `{"Do": "merge", "MergeMessageField": <commit message>, "MergeTitleField": "", "MergeCommitID": "",
  "head_commit_id": <expected head SHA>, "force_merge": false, "merge_when_checks_succeed": false}`
  (Forgejo also sends `"delete_branch_after_merge": false`).
- **GT-32** `200` → success with empty merged target SHA (the response has no body; the caller uses *get pull
  request*). Gitea's SDK also accepts `201`. Any other status fails with
  `gitea refused to merge pull request <n>: <HTTP status line, e.g. 405 Method Not Allowed>` (the same text for
  Forgejo, also starting with `gitea`).
- **GT-33** Server refusals: `405` not mergeable yet / required statuses / already merged; `409` head moved
  (`head_commit_id` is not the head) or conflicts; `404` closed; `423` archived.

## Operation: close pull request

- **GT-35** First `GET <P>/<n>`; if its `state` is not `open`, the operation succeeds without a change.
  Otherwise `PATCH <P>/<n>` with `{"state": "closed"}`.
- **GT-36** Forgejo sends the edit body with all fields present, so its close request is
  `{"title": "", "body": "", "state": "closed", ...}`: the server keeps the title but **clears the description**
  (GT-90).

## Operation: add labels

- **GT-40** List repository labels: `GET /repos/<owner>/<repo>/labels?page=<p>&limit=50`, `p` = 1, 2, ...;
  stop after a page with fewer than 50 labels or at the last page given by the `Link` header.
- **GT-41** For each wanted name not listed: `POST /repos/<owner>/<repo>/labels` with
  `{"name": <label>, "color": "00254a"}` (`description` empty); its `id` is used. On `422`, list again and use
  the label if it is now there; otherwise fail.
- **GT-42** `POST /repos/<owner>/<repo>/issues/<n>/labels` with `{"labels": [<label ids>]}` in the order of the
  wanted names.

## Operation: remove labels

- **GT-45** List repository labels as in GT-40. Names that do not exist are skipped. For each remaining id:
  `DELETE /repos/<owner>/<repo>/issues/<n>/labels/<id>`; `404` is ignored.

## Operation: pull request URL

- **GT-50** `https://<domain>/<owner>/<repo>/pulls/<n>`.

## Operation: set commit status

- **GT-60** `POST /repos/<owner>/<repo>/statuses/<spec.sha>` with `{"state": <pending|success|failure>,
  "target_url": spec.url, "description": spec.description, "context": spec.name}` (empty strings are sent).
  Success `201`.
- **GT-61** Result: `status.id` = response `id`, `status.phase` = `spec.phase`, `status.sha` = `spec.sha`.
- **GT-62** An unknown commit fails the operation (the fake server answers Forgejo with `404` and Gitea with
  `500`).

## Errors and rate limits

- **GT-70** Errors are JSON `{"message": "..."}`. Rate limiting: `429` `rate limit exceeded`.

## Notes on the original

- **GT-90** The Forgejo close request clears the pull request's description (GT-36) because the Forgejo SDK
  sends `"body": ""`. Accidental; implementations SHOULD match it for Forgejo. Gitea sends `"body": null` and
  keeps the description.
- **GT-91** Merge and close silently succeed on a pull request that is not open (GT-30, GT-35).
