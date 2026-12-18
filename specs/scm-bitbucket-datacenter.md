# SCM provider: Bitbucket Data Center

HTTP contract for ScmProviders with `spec.bitbucketDataCenter` (Bitbucket Server / Data Center). Common rules
are in `scm.md`. Placeholders: `<project>`, `<repo>` = GitRepository `spec.bitbucketDataCenter.project`
(project key), `spec.bitbucketDataCenter.name` (repository slug), both path-escaped; `<id>` = PR ID.

## Base URL and headers

- **BBD-1** Base: `https://<domain>` (`domain` is required). `<PR>` below is
  `/rest/api/1.0/projects/<project>/repos/<repo>/pull-requests`.
- **BBD-2** Every request sends `Authorization: Bearer <Secret token>` when the Secret has `token`, else
  `Authorization: Basic base64(<username>:<password>)` (scm.md SCM-6 for the error), and
  `Content-Type: application/json`, `Accept: application/json`. A request SHOULD time out after 30 seconds.
- **BBD-3** A *ref object* for branch `B` is
  `{"id": "refs/heads/<B>", "repository": {"slug": <repo>, "project": {"key": <project>}}}`.

## Operation: find open pull request

- **BBD-10** `GET <PR>?at=refs/heads/<source>&direction=OUTGOING&limit=50&state=OPEN`, then the same with
  `&start=<nextPageStart>` while `isLastPage` is false. A pull request in `values` matches when
  `fromRef.displayId` = source, `toRef.displayId` = target, and `toRef.repository.project.key` and
  `toRef.repository.slug` equal `<project>` and `<repo>` case-insensitively. The first match wins: ID = `id`,
  creation time = `createdDate` (milliseconds since the epoch). Labels are not reported.
- **BBD-11** After 10 pages without a match and without the last page, fail with
  `no matching open pull request in the first 10 pages of <PR path>`.
- **BBD-12** A status other than `200` fails with `unexpected status code <code> when listing pull requests: <body>`.

## Operation: get pull request

- **BBD-15** `GET <PR>/<id>`. `404` → not found. `state`:
  - `MERGED` → `merged`; merge time = `closedDate` (ms) when > 0; merged target SHA =
    `properties.mergeCommit.id`, or if absent the `commit.id` of the first activity with `action: "MERGED"`
    from `GET <PR>/<id>/activities?start=<s>&limit=50` (`s` = 0, then `nextPageStart`, at most 10 pages; empty
    if none).
  - `DECLINED`, `SUPERSEDED` → `closed`.
  - anything else → `open`.

## Operation: create pull request

- **BBD-20** `POST <PR>` with `{"title", "description", "fromRef": <ref(head)>, "toRef": <ref(base)>,
  "reviewers": []}`. Expect `201`; result ID = `id`. Any other status fails with
  `unexpected status code <code> when creating pull request: <body>`.
- **BBD-21** Server refusals: `409` duplicate pull request, archived repository, or no changes; `404` missing
  branch.

## Operation: update pull request

- **BBD-25** `GET <PR>/<id>` (to read `version`, `fromRef.displayId`, `toRef.displayId`), then `PUT <PR>/<id>` with
  `{"id": <id>, "version": <version>, "title", "description", "fromRef": <ref(fromRef.displayId)>, "toRef":
  <ref(toRef.displayId)>, "reviewers": []}`. Expect `200`
  (else `unexpected status code <code> when updating pull request: <body>`).

## Operation: merge pull request

- **BBD-30** `GET <PR>/<id>`. If `fromRef.latestCommit` differs (case-insensitively) from the expected head SHA,
  fail without merging:
  `source branch head "<latestCommit>" of pull request <id> does not match the expected merge SHA "<expected>"`.
- **BBD-31** Otherwise `POST <PR>/<id>/merge?version=<version>` with
  `{"strategyId": "no-ff", "message": <commit message>}` (`message` omitted when empty). Expect `200`
  (else `unexpected status code <code> when merging pull request: <body>`). Merged target SHA =
  `properties.mergeCommit.id` of the response, empty if absent or unparsable.
- **BBD-32** Server refusals (`409`): stale `version`, conflicts, vetoes (required builds), not open.

## Operation: close pull request

- **BBD-35** `GET <PR>/<id>`, then `POST <PR>/<id>/decline?version=<version>` with no body. Expect `200`
  (else `unexpected status code <code> when declining pull request: <body>`).

## Operation: add labels / Operation: remove labels

- **BBD-40** Not supported: fail with `bitbucket datacenter does not support pull request labels` (scm.md SCM-61).

## Operation: pull request URL

- **BBD-50** `https://<domain>/projects/<project>/repos/<repo>/pull-requests/<id>`.

## Operation: set commit status

- **BBD-60** `POST /rest/api/1.0/projects/<project>/repos/<repo>/commits/<spec.sha>/builds` with
  `{"state": <INPROGRESS|SUCCESSFUL|FAILED>, "key": spec.name, "parent": spec.name, "name": spec.name, "url":
  <url>, "description": spec.description}` where `<url>` = `spec.url`, or when empty
  `https://<domain>/projects/<project>/repos/<repo>/commits/<spec.sha>`.
- **BBD-61** `204`, `201` or `200` → success: `status.phase` = `spec.phase`, `status.sha` = `spec.sha`,
  `status.id` unchanged. Other statuses fail with `unexpected status code <code> when setting build status`.

## Errors and rate limits

- **BBD-70** Errors are JSON `{"errors": [{"context", "message", "exceptionName"}]}`. Rate limiting (off by default
  in the fake server): `429`.
