# SCM provider: Azure DevOps

HTTP contract for ScmProviders with `spec.azureDevOps`. Common rules are in `scm.md`. Placeholders: `<org>` =
ScmProvider `spec.azureDevOps.organization`; `<project>`, `<repo>` = GitRepository `spec.azureDevOps.project`,
`spec.azureDevOps.name` (the repository is addressed by name); `<id>` = PR ID (`pullRequestId`).

## Base URL and headers

- **AZ-1** Organization URL `<orgURL>`: `https://<domain>/<org>` when the provider `domain` is set, else
  `https://dev.azure.com/<org>`. Repository routes are
  `<orgURL>/<project>/_apis/git/repositories/<repo>/...`; the PR-by-ID route is
  `<orgURL>/<project>/_apis/git/pullRequests/<id>`.
- **AZ-2** Every request sends `Authorization: Basic base64(":" + <Secret token>)` (empty user name), or with
  workload identity `Authorization: Bearer <Entra ID access token>` for scope
  `499b84ac-1321-427f-aa17-267ca6975798/.default` (obtained with the federated token of the controller's
  environment: `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_FEDERATED_TOKEN_FILE`, overridden by
  `workloadIdentity.clientID` / `tenantID`). Workload identity is not exercised by the suite.
- **AZ-3** Requests carry `api-version=7.1` (query) and `Accept: application/json`; the fake server ignores the
  version. The Azure SDK first discovers routes with `OPTIONS <orgURL>/_apis` and
  `GET <orgURL>/_apis/ResourceAreas/<areaId>`; implementations MAY do this or use the routes above directly.

## Operation: find open pull request

- **AZ-10** `GET <repo routes>/pullRequests?searchCriteria.status=active&searchCriteria.sourceRefName=refs/heads/<source>&searchCriteria.targetRefName=refs/heads/<target>`
  (a branch name already starting with `refs/` is used as is). The first element of `value`, if any, is the
  result: ID = `pullRequestId`, creation time = `creationDate`. Labels are not reported.

## Operation: get pull request

- **AZ-15** `GET <orgURL>/<project>/_apis/git/pullRequests/<id>`. `404` → not found. `status`: `active` → `open`,
  `completed` → `merged` (merged target SHA = `lastMergeCommit.commitId`), `abandoned` → `closed`, anything
  else → `open`. Merge time = `closedDate` when present.

## Operation: create pull request

- **AZ-20** An empty title fails with `title is required for pull request creation` without a request.
- **AZ-21** `POST <repo routes>/pullRequests` with `{"title", "description", "sourceRefName":
  "refs/heads/<head>", "targetRefName": "refs/heads/<base>"}`. Success `201`; result ID = `pullRequestId`.
- **AZ-22** Server refusals: `409` `TF401179` an active pull request already exists; `400` `TF401398` a branch
  does not exist; `400` `TF401196` source and target are the same.

## Operation: update pull request

- **AZ-25** `PATCH <repo routes>/pullRequests/<id>` with `{"title", "description"}`.

## Operation: merge pull request

Azure DevOps completes pull requests asynchronously.

- **AZ-30** `PATCH <repo routes>/pullRequests/<id>` with
  `{"status": "completed", "lastMergeSourceCommit": {"commitId": <expected head SHA>}, "completionOptions":
  {"mergeCommitMessage": <message>, "deleteSourceBranch": false}}`. No `mergeStrategy` is sent (the server
  default is a merge commit, `noFastForward`).
- **AZ-31** Server refusals: `409` the source branch moved (`lastMergeSourceCommit` is not the head); `400`
  conflicts, unmet required status policies, or the pull request is not active.
- **AZ-32** After the PATCH succeeds, poll `GET <orgURL>/<project>/_apis/git/pullRequests/<id>` about once per
  second for up to 30 seconds:
  - `status: completed` → success; merged target SHA = `lastMergeCommit.commitId`.
  - `status: abandoned` → fail with `pull request <id> was abandoned while waiting for it to complete`.
  - non-empty `mergeFailureMessage` → fail with `pull request <id> could not be completed: <message>`.
  - a failed poll → fail with `failed to get pull request <id> after requesting completion: <err>`.
  - after 30 s → fail with `pull request <id> was not completed within 30s of the completion request (mergeStatus "<last mergeStatus>")`.

  A real Azure DevOps silently drops a completion request sent before the merge preview is ready; failing lets
  the caller request completion again.

## Operation: close pull request

- **AZ-35** `PATCH <repo routes>/pullRequests/<id>` with `{"status": "abandoned"}`.

## Operation: add labels

- **AZ-40** For each label: `POST <repo routes>/pullRequests/<id>/labels` with `{"name": <label>}`. Azure
  creates unknown labels itself; no repository label handling.

## Operation: remove labels

- **AZ-45** For each label: `DELETE <repo routes>/pullRequests/<id>/labels/<label, path-escaped>`. `404` is
  ignored.

## Operation: pull request URL

- **AZ-50** `https://<domain or dev.azure.com>/<org>/<project>/_git/<repo>/pullrequest/<id>`.

## Operation: set commit status

- **AZ-60** `POST <repo routes>/commits/<spec.sha>/statuses` with
  `{"context": {"name": spec.name, "genre": "promoter"}, "state": <pending|succeeded|failed>, "description":
  spec.description, "targetUrl": <url>}`, where `<url>` = `spec.url`, or when empty
  `https://dev.azure.com/<org>/<project>/_git/<repo>/commit/<spec.sha>` (AZ-90). Success `201`.
- **AZ-61** Result: `status.id` = response `id`; `status.phase` from response `state` (scm.md SCM-82);
  `status.sha` = `spec.sha`.
- **AZ-62** Then, best effort within 30 seconds (failures are ignored and do not fail the operation), so that
  branch policies on pull requests see the status:
  1. `GET <repo routes>/pullRequests?searchCriteria.status=active` → all active pull requests.
  2. For each: `GET <repo routes>/pullRequests/<id>/iterations`; pick the highest `id` among iterations whose
     `sourceRefCommit.commitId` equals `spec.sha` (case-insensitive). None → skip.
  3. `POST <repo routes>/pullRequests/<id>/statuses` with the same `context`, `state`, `description`,
     `targetUrl` as AZ-60 plus `"iterationId": <picked id>`.

## Errors and rate limits

- **AZ-70** Errors are JSON `{"message": "...", "typeKey": "..."}`. A missing commit gives `404` `TF401175`.
- **AZ-71** Rate limiting: `429` with `Retry-After`.

## Notes on the original

- **AZ-90** The default `targetUrl` always uses `dev.azure.com`, even with a custom `domain`. Accidental, but
  observable on the fake server; implementations MUST reproduce it.
- **AZ-91** The original fills `spec.url` in memory with that default; this change is not written back to the
  CommitStatus object (only its status is written).
