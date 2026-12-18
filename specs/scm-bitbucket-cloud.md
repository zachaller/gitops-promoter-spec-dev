# SCM provider: Bitbucket Cloud

HTTP contract for ScmProviders with `spec.bitbucketCloud`. Common rules are in `scm.md`. Placeholders:
`<owner>`, `<repo>` = GitRepository `spec.bitbucketCloud.owner` (workspace), `spec.bitbucketCloud.name` (repo
slug); `<id>` = PR ID.

## Base URL and headers

- **BBC-1** API base: `https://<domain>/2.0` when the provider `domain` is set, else
  `https://api.bitbucket.org/2.0`. Web base: `https://<domain>` or `https://bitbucket.org`.
- **BBC-2** Every request sends `Authorization: Bearer <Secret token>`; JSON bodies use
  `Content-Type: application/json`. `<PR>` below is `/repositories/<owner>/<repo>/pullrequests`.

## Operation: find open pull request

- **BBC-10** `GET <PR>/?q=<query>` where `<query>` (query-encoded) is

  `source.branch.name="<source>" AND destination.branch.name="<target>" AND state="OPEN"`

  with each branch name written as a double-quoted string with `"` and `\` backslash-escaped. Pages are followed
  through the response's `next` URL. The first element of `values`, if any, is the result: ID = `id`, creation
  time = `created_on` (RFC 3339). Labels are not reported.

## Operation: get pull request

- **BBC-15** `GET <PR>/<id>`. `404` → not found. `state`:
  - `MERGED` → `merged`. If `merge_commit.hash` is present (Bitbucket gives a short hash), resolve it with
    `GET /repositories/<owner>/<repo>/commit/<hash>` and use its `hash` (MUST be a full 40/64-hex SHA) as the
    merged target SHA; if that lookup fails, the operation fails. No merge time is reported.
  - `DECLINED`, `SUPERSEDED` → `closed`.
  - anything else → `open`. (Archived repositories are not detected; scm.md SCM-32.)

## Operation: create pull request

- **BBC-20** `POST <PR>/` with

  `{"title": <title>, "description": <description>, "source": {"branch": {"name": <head>}},
  "destination": {"branch": {"name": <base>}}, "reviewers": [], "message": "", "close_source_branch": false}`.

  Success `201`; result ID = `id` (a JSON number, written as a decimal string).

## Operation: update pull request

- **BBC-25** `PUT <PR>/<id>` with `{"title", "description", "source": {}, "destination": {}, "reviewers": [],
  "message": "", "close_source_branch": false}`.

## Operation: merge pull request

- **BBC-30** `POST <PR>/<id>/merge` with `{"message": <commit message>, "close_source_branch": false,
  "title": "", "description": "", "source": {}, "destination": {}, "reviewers": []}`. No `merge_strategy`
  (server default: merge commit). Bitbucket Cloud's merge API takes no expected head SHA, so the expected head
  SHA is **not** sent and not checked (scm.md SCM-51 exception).
- **BBC-31** On `200`: if the response has `merge_commit.hash`, resolve it as in BBC-15; the full hash is the
  merged target SHA. A missing hash or a failed lookup is not an error: the merged target SHA is then empty.
- **BBC-32** Error answers (for example `400`/`409` conflicts or unmet merge checks) fail the operation; the
  error text SHOULD include the response body.

## Operation: close pull request

- **BBC-35** `POST <PR>/<id>/decline` with the body shape of BBC-25 (all fields empty).

## Operation: add labels / Operation: remove labels

- **BBC-40** Not supported: fail with `bitbucket cloud does not support pull request labels` (scm.md SCM-61).

## Operation: pull request URL

- **BBC-50** `<web base>/<owner>/<repo>/pull-requests/<id>`.

## Operation: set commit status

- **BBC-60** `POST /repositories/<owner>/<repo>/commit/<spec.sha>/statuses/build` with
  `{"key": <spec.name truncated to its first 40 characters (Unicode code points)>, "state":
  <INPROGRESS|SUCCESSFUL|FAILED>, "url": <url>, "description": spec.description}` where `<url>` = `spec.url`, or
  when empty `<web base>/<owner>/<repo>/commits/<spec.sha>`. (A `"name": ""` field may be present.)
- **BBC-61** Result: `status.phase` from response `state` (scm.md SCM-82), `status.sha` = `spec.sha`,
  `status.id` unchanged. A response without a string `state` fails with
  `state field missing or invalid type in Bitbucket API response`.

## Errors and rate limits

- **BBC-70** Rate limiting: `429` `Rate limit for this resource has been exceeded`.

## Notes on the original

- **BBC-90** A merge answered with `202 Accepted` (Bitbucket's asynchronous merge task) makes the original fail
  the merge, and the caller retries; the pull request then turns `MERGED` and *get pull request* sees it.
  Implementations MAY instead treat `202` as success with an empty merged target SHA.
