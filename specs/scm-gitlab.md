# SCM provider: GitLab

HTTP contract for ScmProviders with `spec.gitlab`. Common rules are in `scm.md`. Placeholders: `<pid>` =
GitRepository `spec.gitlab.projectID` (numeric project ID); `<namespace>`, `<name>` = `spec.gitlab.namespace`,
`spec.gitlab.name`; `<iid>` = PR ID (merge request IID).

## Base URL and headers

- **GL-1** API base: `https://<domain>/api/v4` when the provider `domain` is set, else
  `https://gitlab.com/api/v4`. Every request sends `Private-Token: <Secret token>`; JSON bodies use
  `Content-Type: application/json`.
- **GL-2** The project is always addressed by numeric ID (`/projects/<pid>/...`), never by path.

## Operation: find open pull request

- **GL-10** `GET /projects/<pid>/merge_requests?source_branch=<source>&target_branch=<target>&state=opened`.
  The first element, if any, is the result: ID = `iid`, creation time = `created_at`, labels = `labels`
  (array of names; reported). Only the first page is read (the server filters by branches).

## Operation: get pull request

- **GL-15** `GET /projects/<pid>/merge_requests/<iid>`. `404` → not found. `state`:
  - `merged` → `merged`; merged target SHA = `merge_commit_sha`, or `squash_commit_sha` if that is empty;
    merge time = `merged_at`.
  - `closed` → `closed`.
  - anything else: `GET /projects/<pid>`; if `archived` is true → `closed` (scm.md SCM-32), else `open`.

## Operation: create pull request

- **GL-20** `POST /projects/<pid>/merge_requests` with `{"title", "source_branch", "target_branch",
  "description"}`. Success `201`; result ID = `iid`.
- **GL-21** Server refusals: `409` an open merge request already exists for the branches; `400` a branch does not
  exist.

## Operation: update pull request

- **GL-25** `PUT /projects/<pid>/merge_requests/<iid>` with `{"title", "description"}`.

## Operation: merge pull request

- **GL-30** `PUT /projects/<pid>/merge_requests/<iid>/merge` with
  `{"auto_merge": false, "should_remove_source_branch": false, "squash": false, "sha": <expected head SHA>,
  "merge_commit_message": <message>}`; `merge_commit_message` is omitted when the message is empty (GitLab
  answers `422` to an empty one). Success `200` returns the merge request; merged target SHA =
  `merge_commit_sha`, or `squash_commit_sha` if empty.
- **GL-31** Server refusals: `409` `SHA does not match HEAD of source branch: <head>`; `405` not mergeable yet
  (still checking, required statuses); `422` `Branch cannot be merged` (conflicts); `401` merge in an archived
  project.

## Operation: close pull request

- **GL-35** `PUT /projects/<pid>/merge_requests/<iid>` with `{"state_event": "close"}`.

## Operation: add labels

- **GL-40** `GET /projects/<pid>/labels?page=<p>&per_page=100` for `p` = 1, 2, ... until the last page
  (`X-Total-Pages` / `X-Next-Page`).
- **GL-41** For each wanted label not listed: `POST /projects/<pid>/labels` with
  `{"name": <label>, "color": "#00254a"}`. `409` (already exists) is ignored.
- **GL-42** `PUT /projects/<pid>/merge_requests/<iid>` with `{"add_labels": "<l1>,<l2>"}` (names joined with
  `,`; a JSON array of names is also accepted by the server).

## Operation: remove labels

- **GL-45** `PUT /projects/<pid>/merge_requests/<iid>` with `{"remove_labels": "<l1>,<l2>"}`. No label lookup
  or creation.

## Operation: pull request URL

- **GL-50** `https://<domain or gitlab.com>/<namespace>/<name>/-/merge_requests/<iid>` (scheme and host of the
  API base).

## Operation: set commit status

- **GL-60** `POST /projects/<pid>/statuses/<spec.sha>` with
  `{"state": <pending|success|failed>, "target_url": spec.url, "name": spec.name, "description":
  spec.description}` (`target_url` and `description` are sent even when empty).
- **GL-61** On success: `status.id` = response `id`; `status.phase` from response `status` (scm.md SCM-82);
  `status.sha` = `spec.sha`.
- **GL-62** GitLab rejects posting the state a status already has with
  `400 {"message": "Cannot transition status via :<event> from :<state> ..."}`. When `<state>` equals the
  requested state, the operation succeeds: `status.phase` = `spec.phase`, `status.sha` = `spec.sha`,
  `status.id` unchanged. Any other `400` is an error. (Consequence: a change of only the description or URL
  without a phase change does not reach GitLab.)

## Errors and rate limits

- **GL-70** Writes to an archived project answer `403` (merge: `401`).
- **GL-71** Rate limiting: `429` with body `Retry later`, headers `Retry-After`, `RateLimit-Limit`,
  `RateLimit-Remaining`, `RateLimit-Reset`.
