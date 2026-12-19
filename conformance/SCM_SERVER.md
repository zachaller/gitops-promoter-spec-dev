# The test SCM server (`scm-server`)

`devcluster` runs `scm-server`, the fake SCM the conformance suite uses. It serves the REST APIs of
GitHub (Enterprise-style, under `/api/v3`), GitLab, Azure DevOps, Bitbucket Cloud, Gitea, Forgejo and
Bitbucket Data Center over HTTPS, one listener per provider, and git over HTTPS on the same listeners. Its CA
certificate is the file in `SSL_CERT_FILE`. Point an ScmProvider's domain field at `localhost:<port>` of a
listener (see the spec files for how each provider kind builds its URLs).

It also has a plain-HTTP **admin API** (default `http://127.0.0.1:9000`) that tests use to set up repositories
and inspect what a controller did. This file documents the admin API. It is tooling for your own testing; the
behaviour your controller must have is in the specs.

## Credentials

- Every provider accepts the token passed to `devcluster -scm-token` (default `devtoken`). The token belongs to the
  user `<provider>-user` (for example `github-user`). Bitbucket Data Center only accepts a token used as a
  basic-auth password together with that user name.
- More credentials: `POST /api/credentials` with `{"provider": "...", "token": "..."}` or
  `{"provider": "...", "username": "...", "password": "..."}` (basic auth: Gitea, Forgejo, Bitbucket Data Center).

Provider names in the admin API: `github`, `gitlab`, `azuredevops`, `bitbucket`, `gitea`, `forgejo`,
`bitbucketdatacenter`.

## Endpoints

| Method and path | Body / query | Result |
| --- | --- | --- |
| `GET /healthz` | | 200 when up |
| `GET /ca.pem` | | CA certificate |
| `GET /api/info` | | `{"providers": {"<provider>": {"address", "domain", "baseURL"}}, "dataDir"}` |
| `POST /api/reset` | | deletes all repositories, pull requests, statuses, webhooks |
| `POST /api/credentials` | Credential (above) | |
| `POST /api/github/apps` | RegisterGitHubApp | registers a GitHub App whose JWTs the GitHub API accepts (installation tokens) |
| `POST /api/repos` | CreateRepo | RepoInfo |
| `GET /api/repos` | | `[RepoInfo]` |
| `GET /api/repos/{id}` | | RepoInfo (`branches` maps branch name to head SHA) |
| `DELETE /api/repos/{id}` | | |
| `POST /api/repos/{id}/commits` | Commit | `{"sha", "before"}` |
| `PUT /api/repos/{id}/branches/{branch}` | `{"sha", "force"}` | points a branch at a commit, as if pushed |
| `PUT /api/repos/{id}/protection/{branch}` | `{"requiredStatuses": ["context", ...]}` | statuses that must succeed before a PR into the branch can merge |
| `PUT /api/repos/{id}/archived` | `{"archived": true}` | |
| `GET /api/pulls` | `?repo=<id>&state=<open,closed,merged>` | `[PullRequestInfo]` |
| `GET /api/repos/{id}/pulls/{number}` | | PullRequestInfo |
| `POST /api/repos/{id}/pulls/{number}/actions` | PullRequestAction | changes a PR out of band, as a person in the provider UI would |
| `GET /api/statuses` | `?repo=<id>&sha=<sha>` | `[CommitStatusInfo]` |
| `GET /api/requests` | `?repo=<id>&since=<RFC 3339 time>&op=<op or any>` (all optional) | `[RequestRecord]`, oldest first: the provider API and git requests the server received (the last 20000) |
| `DELETE /api/requests` | | clears the request log (every client shares it: the suite never clears it, it filters by repository and time) |
| `POST /api/webhooks` | `{"provider", "repo" (full name; empty = all), "url", "secret"}` | sends provider-format push webhooks to `url` on every push |
| `GET /api/webhooks`, `DELETE /api/webhooks/{id}`, `GET /api/webhooks/deliveries` | | |

Pushing with git (for example `git push https://github-user:devtoken@localhost:9001/<owner>/<name>.git`) works
too, and also triggers webhooks.

### Shapes

```text
CreateRepo   { provider, owner, project (Azure DevOps only), name, defaultBranch (default "main"),
               init (bool: initial commit with a README) }
             owner = GitHub/Gitea/Forgejo owner, GitLab namespace (may contain "/"), Bitbucket Cloud workspace,
             Bitbucket Data Center project key, or Azure DevOps organization.
RepoInfo     { id, provider, owner, project, name, fullName, defaultBranch, cloneURL, branches {name: sha},
               uuid (Azure DevOps repo ID / Bitbucket UUID), projectUUID, archived, createdAt }
Commit       { branch, files {path: content}, delete [path], notes {notesRef: note}, parent, message
               (default "Update <branch>"), authorName, authorEmail, orphan (bool), force (bool) }
             Creates the branch if missing. notes attaches a git note (ref name as for `git notes --ref`).
RegisterGitHubApp { appID, clientID (optional, accepted as JWT issuer), publicKeyPEM (PKIX or PKCS#1 RSA
               public key, or the private key itself), installations [{id, account (org or user login)}] }
PullRequestInfo { id, repoID, number, provider, repo, state, title, body, source, target, author, headSHA,
               baseSHA, mergeCommitSHA, squashCommitSHA, labels [..], conflicts, mergeabilityKnown,
               createdAt, updatedAt, closedAt, mergedAt, statuses [{context, genre, state, iterationID}]
               (Azure DevOps PR statuses), iterations, ... }
PullRequestAction { action: merge | close | reopen | set-labels | delete | hide | show | complete-now |
               fail-completion, message, labels [..], squash (bool) }
CommitStatusInfo { repo, repoID, sha, context, state, description, targetURL, status, conclusion, id,
               createdAt, updatedAt }
RequestRecord { time (when the request started), provider, method, path, query, principal, duration,
               statusCode, fault, git, route (the matched route pattern), repoID (the repository the request
               was resolved to; 0 if none), op }
             op names the pull request operation of specs/pull-request.md the request belongs to: find-open, get,
             create, update, merge, close or labels; empty for anything else. Routes that serve several operations
             are told apart by method, query and body (for example a GitHub PATCH with "state": "closed" is close).
             An operation made of several requests tags each (a Gitea close reads the pull request first: get).
```

## Example

```sh
eval "$(devcluster | grep '^export')"   # or copy the export lines it prints
curl -s -X POST localhost:9000/api/repos -d '{"provider":"github","owner":"acme","name":"deploy","init":true}'
curl -s -X POST localhost:9000/api/repos/1001/commits \
  -d '{"branch":"environment/development","files":{"hydrator.metadata":"{\"drySha\":\"...\"}"}}'
curl -s 'localhost:9000/api/pulls?repo=1001'
```
