# SCM APIs

This file defines the operations the controller performs against an SCM's REST API (pull requests, labels,
commit statuses) and the rules shared by all providers. The exact HTTP contract of each provider is in its own
file, under section titles that match the ones here:

| Provider block | File |
| --- | --- |
| `github` | `scm-github.md` |
| `gitlab` | `scm-gitlab.md` |
| `azureDevOps` | `scm-azuredevops.md` |
| `bitbucketCloud` | `scm-bitbucket-cloud.md` |
| `gitea`, `forgejo` | `scm-gitea.md` (one contract, two provider names) |
| `bitbucketDataCenter` | `scm-bitbucket-datacenter.md` |

Git traffic (clone, fetch, push, notes) is in `git.md`. When each operation is called is in the controller
specs (`pull-request.md`, `commit-status.md`, ...). How the controller finds the ScmProvider, GitRepository and
Secret, and the error texts when that fails, is in `common.md` C-80 to C-84. The `fake` provider block is for unit tests
of the original only; the conformance suite always uses one of the providers above, served by the fake SCM
server in `test/scmserver`.

All rules in `common.md` apply.

## Provider selection

- **SCM-1** The provider is the one whose block is set on the ScmProvider/ClusterScmProvider `spec`
  (`github`, `gitlab`, `azureDevOps`, `bitbucketCloud`, `gitea`, `forgejo`, `bitbucketDataCenter`). The
  GitRepository has the matching block (`spec.github`, ...) naming the repository. Field names below are
  relative to these blocks: "provider `domain`" is `spec.<provider>.domain` of the ScmProvider, "repo `owner`"
  is `spec.<provider>.owner` of the GitRepository.
- **SCM-2** The provider `domain` is a host name, optionally with `:<port>`, without scheme or path. All API and
  git traffic uses `https://`. The fake SCM server serves every provider on its own `domain`; the suite puts
  that value into the ScmProvider.
- **SCM-3** HTTPS clients MUST trust the CA file named by `SSL_CERT_FILE` (`common.md` C-8; git: `git.md` GIT-2).

## Credentials

The Secret is the one named by the provider's `spec.secretRef` (`common.md` C-80, C-83). This section is the one
definition of the Secret keys each provider reads (`scm-provider.md` refers to it). Keys are read from
`Secret.data`. "Missing" means absent or empty.

- **SCM-5** Keys used, and how they are sent on API calls (git: `git.md` GIT-5):

  | Provider | Secret keys | API authentication |
  | --- | --- | --- |
  | GitHub | `githubAppPrivateKey` (PEM RSA private key of the GitHub App) | App JWT, then installation token (`scm-github.md` GH-5 to GH-8) |
  | GitLab | `token` | header `Private-Token: <token>` |
  | Azure DevOps | `token` (personal access token), unless the ClusterScmProvider sets `azureDevOps.workloadIdentity` (then no Secret) | Basic auth with empty user and the token as password (`Authorization: Basic base64(":" + token)`); workload identity: `Authorization: Bearer <Entra ID token>` |
  | Bitbucket Cloud | `token` | `Authorization: Bearer <token>` |
  | Gitea, Forgejo | either `token`, or `username` and `password` | `Authorization: token <token>`, or Basic `<username>:<password>` |
  | Bitbucket Data Center | either `token`, or `username` and `password` (`token` wins when both are present) | `Authorization: Bearer <token>`, or Basic `<username>:<password>` |

- **SCM-6** Building the client fails, and so does every operation that needs it, with these texts
  (`<secret>` is the Secret's name):

  | Provider | Condition | Error text |
  | --- | --- | --- |
  | GitLab, Bitbucket Cloud | `token` missing | `secret "<secret>" is missing required data key 'token'` |
  | Azure DevOps | `token` missing (no workload identity) | `azure DevOps token not found in secret` |
  | Gitea, Forgejo | neither `token` nor both `username` and `password` | `missing token or user/password keys in the secret "<secret>"` |
  | Gitea, Forgejo | `token` and both `username`/`password` | `too many authentication methods in the secret "<secret>", choose one between token or user/password` |
  | Bitbucket Data Center | no `token` and not both `username`/`password` | `secret "<secret>" must contain either 'token' or both 'username' and 'password'` |
  | GitHub | `githubAppPrivateKey` missing or not a PEM RSA key, or the App installation cannot be found | the installation lookup failure is `scm-github.md` GH-6's text; the others are implementation-defined (SHOULD name the App ID) |

  Other specs MAY wrap these texts in a prefix.

## Shared rules for operations

- **SCM-10** *Repository* in an operation means the GitRepository of the PullRequest or CommitStatus; its
  provider block names the SCM repository. *PR ID* is the provider's pull request number as a decimal string:
  GitHub `number`, GitLab merge request `iid`, Azure DevOps `pullRequestId`, Bitbucket `id`, Gitea/Forgejo
  `number` (the index, not the global id).
- **SCM-11** *Error texts.* When an operation fails because the SCM answered with an error status or could not be
  reached, the error text is implementation-defined but SHOULD contain the HTTP method, URL, status code and the
  SCM's error message, so users can act on it. It MUST NOT repeat the caller's prefix (for example a merge failure
  reported by `pull-request.md` as `failed to merge pull request: <err>` MUST NOT contain
  `failed to merge pull request: failed to merge pull request`). Texts given in `code` in this file and the
  provider files are exact.
- **SCM-12** *Transient failures.* The fake SCM server can fail any request with `500` (fault injection) or
  `429`/`403` rate-limit answers (scm-<provider>.md, "Errors and rate limits"). The operation then fails, or the
  implementation MAY retry it within the operation. Either way the overall system MUST converge once the faults
  stop: callers retry in a later evaluation. An implementation that retries a non-idempotent request (create
  pull request, create label, create check run) MUST tolerate the consequences: a "pull request already exists"
  answer is resolved by *find open pull request* in the next evaluation, and a label that already exists counts
  as created.
- **SCM-13** *Rate limits.* An implementation SHOULD honour `Retry-After` and rate-limit reset headers when it
  retries. It MUST NOT treat a rate-limit answer as "not found" or as a final state.
- **SCM-14** *Pagination.* List calls MUST follow pages until the wanted item is found or the list ends, within
  the per-provider page caps. A miss caused by stopping early would be read as "the pull request was closed",
  so hitting a page cap is an error, not a miss, where the provider file says so.
- **SCM-15** Path segments built from names (owner, repository, branch, label) MUST be percent-encoded as path
  segments; query values MUST be query-encoded.

## Operation: find open pull request

Inputs: repository, source branch (`spec.sourceBranch`), target branch (`spec.targetBranch`).
Result: *found* or *not found*; if found: PR ID, creation time, and, where the provider reports them, the PR's
label names.

- **SCM-20** Finds an **open** pull request in the repository whose source branch is exactly the source branch
  and whose target branch is exactly the target branch. Pull requests from forks MUST NOT match, even if the
  fork's branch has the same name (GitHub: `scm-github.md` GH-10, GH-11).
- **SCM-21** If several open pull requests match, the result is the first match in the order the provider's
  list call returns them (provider files give the request). The suite does not depend on which one is chosen.
- **SCM-22** Providers that report labels here: GitHub, GitLab, Gitea, Forgejo. Azure DevOps, Bitbucket Cloud
  and Bitbucket Data Center do not report labels ("labels not reported", so `pull-request.md` PR-40 is skipped).
  When reported, labels are the full list of label names on the pull request, in the order the SCM gives them.
- **SCM-23** A pull request just created may be missing from list results for a short time (the fake server
  models this "list lag"). That is not an error: the operation reports *not found* and the caller copes.

## Operation: get pull request

Inputs: repository, PR ID (`status.id`).
Result: *found* or *not found*; if found: state `open`, `closed` or `merged`; when merged, the merge time if the
SCM reports it and the *merged target SHA*: the commit the target branch points at after the merge (the merge
commit), as a full 40- or 64-character SHA, or empty if the SCM does not report it.

- **SCM-30** HTTP `404` for the pull request means *not found*. Any other error status is an error.
- **SCM-31** State mapping is per provider. A pull request that is neither merged nor closed is `open`.
- **SCM-32** *Archived repositories.* An open pull request that the SCM can neither merge nor close because its
  repository is archived (read-only) is reported `closed`. GitHub and GitLab do this (their servers refuse
  merge and close on archived repositories); the other providers' servers still allow closing, so they report
  such a pull request `open`, and closing it works.
- **SCM-33** *Asynchronous merges.* Some SCMs report a pull request as still `open` for a while after a merge
  request was accepted (Azure DevOps completes asynchronously; Bitbucket Cloud may answer a merge with `202`).
  *get pull request* reports what the SCM says at the time; callers retry.

## Operation: create pull request

Inputs: repository, title (`spec.title`), head = source branch, base = target branch, description
(`spec.description`).
Result: the new PR ID.

- **SCM-40** Creates a pull request from head to base in the same repository, with the given title and
  description (description may be empty). It MUST NOT request deletion of the source branch on merge, add
  reviewers, or mark it draft.
- **SCM-41** If the SCM refuses because an open pull request already exists for the branches, or because the
  branches have no difference, the operation fails (the caller recovers through *find open pull request*).

## Operation: update pull request

Inputs: repository, PR ID, title, description. Result: success or error.

- **SCM-45** Sets the pull request's title and description to the given values. Nothing else changes.

## Operation: merge pull request

Inputs: repository, PR ID, commit message (as given by `pull-request.md` PR-30, already including the
`Pull-request-merge-time` trailer), expected head SHA (`spec.mergeSha`).
Result: success or error; on success the merged target SHA if the provider reports it (else empty).

- **SCM-50** Merges with a **merge commit** (no squash, no rebase, no fast-forward), using the commit message
  as the merge commit's message where the SCM allows it, and without deleting the source branch.
- **SCM-51** The merge MUST be refused by the SCM when the pull request's head is no longer the expected head
  SHA, on every provider that supports such a guard (all except Bitbucket Cloud, which has none; see its file).
  The SCM's refusal is an error.
- **SCM-52** If the SCM reports that the pull request cannot be merged yet (mergeability still being computed,
  required checks pending, conflicts), the operation fails; the caller retries later.
- **SCM-53** On success, if the SCM's merge answer gives the merge commit SHA, return it (full SHA).
  Providers whose answer does not (Gitea, Forgejo) return empty; the caller then uses *get pull request*.

## Operation: close pull request

Inputs: repository, PR ID. Result: success or error.

- **SCM-55** Closes (declines, abandons) the pull request without merging. It MUST NOT delete the source branch.

## Operation: add labels

Inputs: repository, PR ID, label names (non-empty, sorted). Result: success or error.

- **SCM-60** Adds the given labels to the pull request, keeping the labels it already has. Providers whose
  labels are repository objects (GitHub, GitLab, Gitea, Forgejo) first create any label that does not exist in
  the repository, with colour `00254a` (GitHub, Gitea, Forgejo) or `#00254a` (GitLab) and no description. A
  "label already exists" answer during creation is not an error.
- **SCM-61** Bitbucket Cloud and Bitbucket Data Center have no pull request labels: the operation fails with
  `bitbucket cloud does not support pull request labels` / `bitbucket datacenter does not support pull request labels`
  without any HTTP request.

## Operation: remove labels

Inputs: repository, PR ID, label names. Result: success or error.

- **SCM-65** Removes the given labels from the pull request. A label that is not on the pull request (or does not
  exist in the repository) is not an error. Repository labels are never deleted. Bitbucket: as SCM-61.

## Operation: pull request URL

Inputs: provider, repository, PR ID. Result: the web URL of the pull request (written to `status.url`).

- **SCM-70** Built from configuration, without an HTTP request. The URL per provider:

  | Provider | URL |
  | --- | --- |
  | GitHub | `https://github.com/<owner>/<name>/pull/<id>` without `domain`; `https://<domain>/<owner>/<name>/pull/<id>` with it |
  | GitLab | `https://<domain or gitlab.com>/<namespace>/<name>/-/merge_requests/<id>` |
  | Azure DevOps | `https://<domain or dev.azure.com>/<organization>/<project>/_git/<name>/pullrequest/<id>` |
  | Bitbucket Cloud | `https://<domain or bitbucket.org>/<owner>/<name>/pull-requests/<id>` |
  | Gitea, Forgejo | `https://<domain>/<owner>/<name>/pulls/<id>` |
  | Bitbucket Data Center | `https://<domain>/projects/<project>/repos/<name>/pull-requests/<id>` |

## Operation: set commit status

Used by `commit-status.md` to publish a CommitStatus to the SCM.
Inputs: repository, `spec.sha`, `spec.name`, `spec.description`, `spec.phase` (`pending`, `success`,
`failure`), `spec.url` (may be empty), and the CommitStatus's current `status.id`, `status.sha`,
`status.phase`.
Result: new values for `status.id`, `status.sha`, `status.phase`.

- **SCM-80** Publishes the phase of the named status (check) on commit `spec.sha` so that the SCM shows it and
  can use it as a required status. Publishing the same name on the same commit again replaces the earlier
  state (the SCM keeps one current state per name and commit).
- **SCM-81** Phase mapping:

  | `spec.phase` | GitHub check run | GitLab | Azure DevOps | Bitbucket Cloud / DC | Gitea, Forgejo |
  | --- | --- | --- | --- | --- | --- |
  | `pending` | `status: in_progress` | `pending` | `pending` | `INPROGRESS` | `pending` |
  | `success` | `status: completed`, `conclusion: success` | `success` | `succeeded` | `SUCCESSFUL` | `success` |
  | `failure` | `status: completed`, `conclusion: failure` | `failed` | `failed` | `FAILED` | `failure` |

- **SCM-82** Result fields, per provider:

  | Provider | `status.id` | `status.phase` | `status.sha` |
  | --- | --- | --- | --- |
  | GitHub | check run `id` | `spec.phase` | `spec.sha` |
  | GitLab | status `id` (unchanged in the "already in this state" case) | from the response `status` (`success`→`success`, `pending`→`pending`, anything else →`failure`) | `spec.sha` |
  | Azure DevOps | status `id` | from the response `state` (`succeeded`→`success`, `failed`/`error`→`failure`, else `pending`) | `spec.sha` |
  | Bitbucket Cloud | not set (unchanged) | from the response `state` (`SUCCESSFUL`→`success`, `INPROGRESS`→`pending`, else `failure`) | `spec.sha` |
  | Gitea, Forgejo | status `id` | `spec.phase` | `spec.sha` |
  | Bitbucket Data Center | not set (unchanged) | `spec.phase` | `spec.sha` |

- **SCM-83** A commit that does not exist on the SCM makes the operation fail.

## Notes on the original

- **SCM-90** Error texts in the original are the Go SDKs' texts (for example
  `PUT https://host/api/v3/repos/o/r/pulls/1/merge: 405 Pull Request is not mergeable []`). They are not part
  of the contract (SCM-11).
- **SCM-91** The original's GitLab client retries `429` and `5xx` (except `501`) up to 5 times inside one
  operation, waiting for the rate-limit reset; the other providers do not retry inside an operation.
