# SCM provider: GitHub

HTTP contract for ScmProviders with `spec.github`. Common rules and the meaning of each operation are in
`scm.md`; this file gives the requests. Placeholders: `<owner>`, `<repo>` = GitRepository `spec.github.owner`,
`spec.github.name`; `<n>` = PR ID.

## Base URL and headers

- **GH-1** API base: `https://<domain>/api/v3` when the provider `domain` is set, else `https://api.github.com`.
  All paths below are relative to it. (Setting `domain: github.com` gives `https://github.com/api/v3`; see GH-90.)
- **GH-2** Every API request sends `Accept: application/vnd.github.v3+json` (or a compatible GitHub media type)
  and, for JSON bodies, `Content-Type: application/json`.

## Authentication

Only GitHub App authentication is supported. Secret key: `githubAppPrivateKey` (PEM, PKCS#1 or PKCS#8 RSA).
ScmProvider fields: `appID` (required), `installationID` (optional).

- **GH-5** *App JWT*: a JWT signed with RS256 using the private key, with claims `iss` = the App ID (decimal;
  the fake server accepts it as a string or a number), `iat` = now − 30 s or later, `exp` = at most now + 10 min
  (the original uses `iat` + 2 min). Sent as `Authorization: Bearer <jwt>` on App endpoints only.
- **GH-6** *Installation ID*: `installationID` if non-zero. Otherwise look it up with the JWT:
  1. `GET /orgs/<owner>/installation`; on `200` use its `id`.
  2. on `404`: `GET /users/<owner>/installation`; on `200` use its `id`.
  3. on `404` again: the App is not installed: fail with
     `installation of app <appID> not found for org: <owner>` (`<owner>` may be lower-cased).
  Any other error fails the lookup. A found ID MAY be cached per `(domain, appID, lower-case owner)` for up to
  30 minutes, a "not installed" answer for up to 1 minute.
- **GH-7** *Installation token*: `POST /app/installations/<id>/access_tokens` with the JWT, empty body;
  `201` returns `{"token": "...", "expires_at": "<RFC 3339>"}`. The token MUST be refreshed before it expires
  (the original refreshes when less than one minute remains). All other API calls send
  `Authorization: token <installation token>`. The same token is the git password (`git.md` GIT-5).
- **GH-8** The installation lookup is per GitRepository owner: two GitRepositories with different owners under
  one ScmProvider use different installations.

## Operation: find open pull request

- **GH-10** `GET /repos/<owner>/<repo>/pulls?base=<target>&head=<owner>:<source>&state=open&per_page=100`,
  following `Link: rel="next"` pages. A candidate matches when `head.ref` = source branch, `head.repo` is not
  null, and `head.repo.id` = `base.repo.id` (if either id is missing or 0: `head.repo.full_name` equals
  `<owner>/<repo>` case-insensitively). The first match wins.
- **GH-11** If no candidate matched, repeat without the `head` filter
  (`GET /repos/<owner>/<repo>/pulls?base=<target>&state=open&per_page=100`, all pages) with the same match rule.
  This finds the pull request when GitHub resolves `owner:branch` to another repository (a same-owner fork),
  and ignores pull requests from forks.
- **GH-12** Result: ID = `number`, creation time = `created_at`, labels = `labels[].name` (reported).

## Operation: get pull request

- **GH-15** `GET /repos/<owner>/<repo>/pulls/<n>`. `404` → not found. Otherwise, in this order:
  `merged: true` → `merged`, merged target SHA = `merge_commit_sha`, merge time = `merged_at`;
  `state: "closed"` → `closed`; `base.repo.archived: true` → `closed` (scm.md SCM-32); else `open`.

## Operation: create pull request

- **GH-20** `POST /repos/<owner>/<repo>/pulls` with `{"title", "head": <source>, "base": <target>, "body":
  <description>}`. Success `201`; result ID = `number`. A response without `number` fails with
  `GitHub returned empty pull request response`.
- **GH-21** Server refusals (all `422 Validation Failed`): no commits between the branches, a pull request
  already exists for `<owner>:<source>`, invalid head or base.

## Operation: update pull request

- **GH-25** `PATCH /repos/<owner>/<repo>/pulls/<n>` with `{"title", "body"}`.

## Operation: merge pull request

- **GH-30** `PUT /repos/<owner>/<repo>/pulls/<n>/merge` with
  `{"commit_message": <message>, "merge_method": "merge", "sha": <expected head SHA>}`. `commit_message` is
  omitted when the message is empty. Success `200` `{"sha", "merged": true}`; merged target SHA = `sha`.
- **GH-31** Server refusals: `409` head moved (`Head branch was modified. Review and try the merge again.`),
  `405` not mergeable yet, conflicts or required status checks missing. All are errors.

## Operation: close pull request

- **GH-35** `PATCH /repos/<owner>/<repo>/pulls/<n>` with `{"state": "closed"}`.

## Operation: add labels

- **GH-40** List repository labels: `GET /repos/<owner>/<repo>/labels?per_page=100`, all pages (stop early once
  every wanted label is known is allowed).
- **GH-41** For each wanted label not in the list: `POST /repos/<owner>/<repo>/labels` with
  `{"name": <label>, "color": "00254a"}`. On `422`, list again; if the label is now there, continue, else fail.
- **GH-42** `POST /repos/<owner>/<repo>/issues/<n>/labels` with the label names as a JSON array (for example
  `["promoter","env/dev"]`; the body `{"labels": [...]}` is also accepted).

## Operation: remove labels

- **GH-45** For each label: `DELETE /repos/<owner>/<repo>/issues/<n>/labels/<label, path-escaped>`. `404` is
  ignored.

## Operation: pull request URL

- **GH-50** `https://github.com/<owner>/<repo>/pull/<n>` when the API host is `api.github.com`, else
  `https://<API host incl. port>/<owner>/<repo>/pull/<n>`.

## Operation: set commit status

GitHub commit statuses are published as **check runs** (Checks API; requires an installation token, a PAT gets
`403 You must authenticate via a GitHub App.`).

- **GH-60** Create a new check run when any of these holds: `status.sha` ≠ `spec.sha`; `status.id` is empty;
  `status.phase` is `success` or `failure` and differs from `spec.phase` (a completed check run is never
  reopened). Otherwise update check run `status.id`.
- **GH-61** Create: `POST /repos/<owner>/<repo>/check-runs` with

  | Field | Value |
  | --- | --- |
  | `name` | `spec.name` |
  | `head_sha` | `spec.sha` |
  | `status` | `in_progress` for `pending`, `completed` for `success`/`failure` |
  | `conclusion` | `spec.phase` (`success` or `failure`), only when completed |
  | `started_at` | now (RFC 3339), for `in_progress` and `completed` |
  | `completed_at` | now, only when completed |
  | `details_url` | `spec.url`; omitted when empty |
  | `output` | `{"title": spec.name, "summary": spec.description}`; omitted when either is empty |

- **GH-62** Update: `PATCH /repos/<owner>/<repo>/check-runs/<status.id>` with `name`, `status`, `details_url`,
  `output` as in GH-61, and `conclusion` and `completed_at` when completed. If the update answers `404`, create
  instead (GH-61).
- **GH-63** Result: `status.id` = the check run's `id`, `status.phase` = `spec.phase`, `status.sha` = `spec.sha`.

## Errors and rate limits

- **GH-70** Writes to an archived repository answer `403 Repository was archived so is read-only.`
- **GH-71** Rate limiting: `403` with JSON `message` starting `API rate limit exceeded` and headers
  `X-RateLimit-Limit`, `X-RateLimit-Remaining` (`0`), `X-RateLimit-Reset` (epoch seconds). A `403` with that
  message is a rate limit, not a permission error. See scm.md SCM-12/13.
- **GH-72** A JWT that the server rejects gives `401`; this fails the operation.

## Notes on the original

- **GH-90** With `domain: github.com` the original uses `https://github.com/api/v3` as API base, which is not
  GitHub's API host. Accidental; the suite always sets a domain.
- **GH-91** Personal access tokens are not supported, although the fake server accepts them for everything but
  the Checks API.
