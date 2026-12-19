# Git repositories

This file says what the controller does with git repositories, as seen from the git server: which URLs and
credentials it uses, which refs and files it reads, which notes it reads and writes, and which commits it pushes.
Other specs say *when* these things happen (for example `change-transfer-policy.md` decides when to resolve a
conflict, `restore-active-commit.md` when to restore). This file says *what* happens on the wire and in the
repository.

All rules in `common.md` apply. Credentials come from the ScmProvider and Secret found as `common.md` C-80 to C-84
say; `scm.md` (section "Credentials", SCM-5) lists, per provider, which Secret keys exist, and GIT-5 below says
which of them git uses.

The controller may use the `git` command-line tool or a git library. Either is fine, as long as the repository
contents, refs and notes it produces are the ones given here and it talks to the server over smart HTTP(S) with
the credentials given here.

## Repository URL

- **GIT-1** The controller reaches a repository only over HTTPS, at this URL. `<domain>` is the provider's
  `spec.<provider>.domain` on the ScmProvider or ClusterScmProvider; it may include a port (`127.0.0.1:8443`).
  The other placeholders come from the GitRepository's `spec.<provider>` block.

  | Provider | URL | Default when `domain` is empty |
  | --- | --- | --- |
  | GitHub | `https://<domain>/<owner>/<name>.git` | domain `github.com` |
  | GitLab | `https://<domain>/<namespace>/<name>.git` | domain `gitlab.com` |
  | Azure DevOps | `https://<domain>/<organization>/<project>/_git/<name>` (`organization` from the ScmProvider) | domain `dev.azure.com` |
  | Bitbucket Cloud | `https://<domain>/<owner>/<name>.git` | domain `bitbucket.org` |
  | Gitea | `https://<domain>/<owner>/<name>.git` | (domain is required) |
  | Forgejo | `https://<domain>/<owner>/<name>.git` | (domain is required) |
  | Bitbucket Data Center | `https://<domain>/scm/<project>/<name>.git` | (domain is required) |

  The same URL, with a trailing `.git` removed, is the *web repo URL* used in commit metadata (GIT-31).
- **GIT-2** The controller MUST trust the certificate authorities in the PEM file named by the environment
  variable `GIT_SSL_CAINFO` for git traffic, in addition to or instead of the system roots (`SSL_CERT_FILE`, for
  its own HTTPS clients such as SCM APIs, is `common.md` C-8). The suite starts the controller with both set to the CA that
  signs the fake SCM server's certificate. If the controller runs `git` as a child process, it MUST pass on
  `GIT_SSL_CAINFO`, `SSL_CERT_FILE`, `HTTPS_PROXY`, `https_proxy`, `HTTP_PROXY`, `http_proxy`, `NO_PROXY` and
  `no_proxy` when they are set.
- **GIT-3** Git MUST never prompt for credentials. A missing or rejected credential is an error, not a hang.

## Authentication

- **GIT-5** Every request to the git server carries HTTP Basic credentials `<user>:<password>`, from this table.
  A request MAY first go out without credentials and repeat them after a `401` challenge (as `git` does).

  | Provider | Basic user | Basic password | Extra header |
  | --- | --- | --- | --- |
  | GitHub | `git` | a GitHub App installation token (`scm-github.md` GH-5 to GH-8) | none |
  | GitLab | `oauth2` | Secret `token` | none |
  | Azure DevOps (token) | `git` | Secret `token` | none |
  | Azure DevOps (workload identity) | `git` | empty | `Authorization: Bearer <Entra ID token>` (GIT-6) |
  | Bitbucket Cloud | `x-token-auth` | Secret `token` | none |
  | Gitea, Forgejo | `oauth2` | Secret `token` (empty when the Secret has only `username`/`password`; GIT-90) | none |
  | Bitbucket Data Center, Secret has `token` | `x-token-auth` | Secret `token` | `Authorization: Bearer <token>` (GIT-6) |
  | Bitbucket Data Center, Secret has `username` and `password` | Secret `username` | Secret `password` | none |

- **GIT-6** An extra header is sent on every git request whose URL starts with `https://<domain>/` (Azure DevOps:
  `https://<domain or dev.azure.com>/`). When the header is sent the server authenticates with it; the fake SCM
  server accepts a Bitbucket Data Center token as a bearer header, or as Basic auth only with user name
  `bitbucketdatacenter-user`, so the header is what makes `x-token-auth` work there.
- **GIT-7** For Bitbucket Data Center, if the Secret has no `token` and lacks `username` or `password`, every git
  operation fails with `secret "<secret name>" must contain either 'token' or both 'username' and 'password'` (the
  same text as the API client's, `scm.md` SCM-6).

## Clones and identities

- **GIT-10** The controller keeps local copies of a repository per *identity*. Nothing about local copies is
  observable except through these rules:
  - Reads MUST reflect the remote state at the time of the read (GIT-12); a local copy MUST NOT hide a change
    that is on the server.
  - A local copy MUST NOT be shared between two concurrent writers in a way that lets one push the other's
    unfinished work.
  - Fetches SHOULD be lazy: fetch only the branches named (no tags, no other branches), and fetch file contents
    only when read. The suite does not check this.
- **GIT-11** Commits the controller creates have author and committer name `GitOps Promoter` and email
  `GitOpsPromoter@argoproj.io`, and author and committer time = the time of creation.

## Reading branches

- **GIT-12** *Branch tip* of branch `B`: the commit SHA that `refs/heads/B` points at on the server, read during
  the current evaluation. The controller MAY use `ls-remote` first and skip the fetch when it already has that
  commit; it MUST NOT use a tip older than the current evaluation.
- **GIT-13** *Several branch tips at once* (used by gates that only need SHAs, for example
  `argocd-commit-status.md` ACS-17): the controller asks the server for exactly the refs `refs/heads/<B>` (exact
  full-name match; `environment/production` MUST NOT match `team/environment/production`). If any requested
  branch is missing, the read fails with

  `missing branches: [<b1>, <b2>] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)`

  listing the missing branches in request order, joined by `, `.
- **GIT-14** Fetching a branch that does not exist on the server fails, and the error text MUST contain
  `couldn't find remote ref refs/heads/<B>` (the text `git fetch` prints). Other specs append hints when they see
  this text.

## Hydrator metadata file

The hydrator (for example Argo CD's source hydrator) writes a JSON file into each hydrated commit.

- **GIT-20** Path: `hydrator.metadata` at the repository root. When the reader has an *active path* `P`
  (`activePath` on the PromotionStrategy environment or the ChangeTransferPolicy), the path is
  `<P>/hydrator.metadata`, where `P` is used as given (no leading or trailing `/` is added or removed beyond
  normal path joining).
- **GIT-21** Content: a JSON object. Fields read (all optional, unknown fields ignored; keys match the field names
  case-insensitively, `common.md` C-63, so `drySHA` sets `drySha`):

  | Field | Type | Meaning |
  | --- | --- | --- |
  | `drySha` | string | SHA of the dry commit that was hydrated |
  | `repoURL` | string | dry repository URL (read but not used; GIT-22) |
  | `author` | string | dry commit author |
  | `date` | string, RFC 3339 | dry commit time |
  | `subject` | string | dry commit subject |
  | `body` | string | dry commit body |
  | `references` | array | each `{"commit": {"sha", "repoURL", "author", "date", "subject", "body"}}` |

  Example:

  ```json
  {"repoURL":"https://github.com/acme/dry.git","drySha":"5468b78dfef356739559abf1f883cd713794fd96",
   "author":"Jane <jane@example.com>","date":"2026-01-02T03:04:05Z","subject":"bump image","body":"",
   "references":[{"commit":{"sha":"0123456789abcdef0123456789abcdef01234567","repoURL":"https://github.com/acme/app"}}]}
  ```
- **GIT-22** *Dry metadata* of hydrated commit `H` is derived from `H`'s metadata file:

  | Result field | Value |
  | --- | --- |
  | `sha` | `drySha` |
  | `commitTime` | `date` |
  | `repoURL` | the web repo URL of the GitRepository (GIT-1 without `.git`), not the file's `repoURL` |
  | `author`, `subject`, `body` | copied |
  | `references` | copied, then sanitized: a `commit.sha` that does not match `^([a-f0-9]{40}|[a-f0-9]{64})$` is cleared to empty; a non-empty `commit.repoURL` that is not an absolute `http://` or `https://` URL is cleared to empty. Entries are never dropped. |

- **GIT-23** If `H` exists but has no file at that path, the dry metadata is empty (all fields empty) and this is
  not an error. If `H` is unknown, the read fails. If the file is not valid JSON for the shape above (including a
  `date` that is not an RFC 3339 string, for example `""`), the read fails with

  `could not unmarshal metadata file "<path>" at revision "<H>": <parser error>`

  where `<path>` is the path from GIT-20.
- **GIT-24** Field names are matched as `common.md` C-63 says: case-insensitively, the last of several matching
  keys winning. The suite relies on it: its fixtures write `drySHA`.

## Hydrated commit metadata

- **GIT-30** *Commit metadata* of commit `C`, read from the commit object:

  | Field | Value |
  | --- | --- |
  | `sha` | `C` (full lower-case hex) |
  | `commitTime` | committer time |
  | `author` | author name only (no email) |
  | `subject` | the first paragraph of the message, lines joined with single spaces (as `git log --format=%s`) |
  | `body` | the rest of the message after the first blank line (as `%b`), with leading and trailing whitespace removed |

- **GIT-31** Where a spec asks for a commit's `repoURL`, it is the web repo URL (GIT-1 without `.git`).

## Commit trailers

Where these rules say what `git interpret-trailers` prints, they mean git 2.47 (the version in the release image,
`build/Dockerfile`) with no git configuration. Other versions differ at the edges: git 2.43 appends a trailer to a
title without a final newline with no blank line between them, and git 2.56 no longer reads `http://x: y` as a
trailer. An implementation that runs git for this gets the version it finds on `PATH`.

- **GIT-35** The *trailers* of a message are what `git interpret-trailers --only-trailers` prints for it, one
  `Key: value` line each. Each line is split at its first `:`, and key and value are trimmed of surrounding
  whitespace. A key may appear several times; its values keep their order. Lines without `:` are ignored.
- **GIT-36** The *trailers of a commit* are the trailers of its full message.
- **GIT-37** To *add a trailer* `K: V` to a message `M`: the result is the output of
  `git interpret-trailers --trailer "K: V"` with `M` on standard input, with leading and trailing whitespace
  removed. (In particular, if `M` has no trailer block, a blank line and then `K: V` are appended; if it has one,
  `K: V` is added at its end.)
- **GIT-38** Trailer keys used by the controller (exact spelling):

  | Key | Written by |
  | --- | --- |
  | `Sha-dry-active`, `Sha-dry-proposed`, `Sha-hydrated-active`, `Sha-hydrated-proposed` | change-transfer-policy.md CTP-49 (PR commit message) |
  | `Commit-status-active-<key>-…`, `Commit-status-proposed-<key>-…` (suffixes `phase`, `url`, `description`) | change-transfer-policy.md CTP-49 |
  | `Pull-request-id`, `Pull-request-url`, `Pull-request-source-branch`, `Pull-request-target-branch`, `Pull-request-creation-time` | change-transfer-policy.md CTP-49 |
  | `Pull-request-merge-time` | pull-request.md PR-30 (added just before merging), and GIT-52 |
  | `Promoter-merge-commit-snapshot-mismatch` | GIT-52 (note only) |
  | `Promoter-restored-from` | GIT-70 (restore commit message and note) |
  | `Promoter-restore-unblocked-at` | GIT-75 (note only) |

## Git notes

Two notes refs are used. Notes are standard git notes: the notes ref is a commit whose tree maps an annotated
commit's SHA (fan-out allowed) to a blob holding the note text.

### Hydrator notes: `refs/notes/hydrator.metadata`

- **GIT-40** The hydrator may write a note on a hydrated commit under `refs/notes/hydrator.metadata`. The
  controller only reads this ref; it MUST NOT write it.
- **GIT-41** The note text, trimmed, is a JSON object with the fields of GIT-21 (keys matched as in C-63); only
  `drySha` is used. A note that is not valid JSON counts as no note. A missing notes ref on the server counts as
  "no notes" (not an error), and any notes the controller saw earlier for it MUST be forgotten.
- **GIT-42** *Hydrator note for a branch tip* `T` with *expected dry SHA* `E` (`E` is the `drySha` of `T`'s
  metadata file, possibly empty):
  1. If `T` has a note, that is the result.
  2. Otherwise, if `E` is empty, there is no result.
  3. Otherwise walk the first-parent chain from `T`: `T`, `T^1`, `T^1^1`, ... at most 32 commits including `T`.
     The result is the note of the first of these commits (after `T`) whose note's `drySha` equals `E`.
     If none, there is no result.

  This finds the hydrator's note after the controller put a conflict-resolution merge (GIT-60) on top of a
  noted hydrated commit.
- **GIT-43** Notes are read from the server's current notes ref in each evaluation that reads them (pushing a note
  triggers no webhook; `change-transfer-policy.md` CTP-76 and `promotion-strategy.md` PS-50 re-evaluate to notice
  them).

### Promotion history notes: `refs/notes/promoter.history`

- **GIT-50** The controller writes notes under `refs/notes/promoter.history`. The note text is a JSON object
  mapping trailer key to an array of string values, encoded compactly (no whitespace), keys sorted by byte order,
  followed by one newline. Example:

  `{"Pull-request-id":["42"],"Pull-request-merge-time":["2026-01-02T03:04:05Z"],"Sha-dry-proposed":["5468b78dfef356739559abf1f883cd713794fd96"]}`

  Strings are JSON-escaped; `<`, `>` and `&` MAY be written as `\u003c`, `\u003e`, `\u0026` (the original does).
- **GIT-51** *History of commit* `C`: the note on `C` under `refs/notes/promoter.history`, parsed as GIT-50. A note
  that is missing, empty after trimming, not valid JSON, or an empty object counts as **absent**; readers then
  use the trailers of `C` (GIT-36) instead. A note that parses and lacks a key is used as is (the commit's
  trailers are not consulted for that key).
- **GIT-52** *Writing the history note* for a merged promotion (when, and whether, is in
  `change-transfer-policy.md` CTP-30 and CTP-31): given merge commit `M` on the active branch
  and the PR commit message `S` that was requested:
  1. If `M` already has a history note (GIT-51, not absent), do nothing.
  2. Let `T` = trailers of `S` (GIT-35). If `T` is empty, do nothing.
  3. If `T` has no `Pull-request-merge-time`, set it to `[<M's committer time>]`, written in RFC 3339 with
     seconds and the commit's own UTC offset as `±hh:mm`, or `Z` when that offset is zero (where `git log
     --format=%cI` prints `+00:00`).
  4. Let `D` = `drySha` of `M`'s metadata file (GIT-20, with the CTP's active path); `D` is empty when the file
     is missing or malformed (GIT-23 is not an error here; any other read failure is). If `D` is non-empty and
     differs from the first `Sha-dry-proposed` value in `T` (or `T` has none): set `Sha-dry-proposed` to `[D]`;
     if `M` has two or more parents, set `Sha-hydrated-proposed` to `[<M's second parent>]`; set
     `Promoter-merge-commit-snapshot-mismatch` to `["true"]`. (The Event for this case is `change-transfer-policy.md` CTP-31.)
  5. Write `T` as the note on `M` (GIT-53).
- **GIT-53** *Writing a note* `N` on commit `C`: fetch the server's `refs/notes/promoter.history` (absent is fine),
  add or overwrite the note for `C` on top of it, and push it with a normal (fast-forward) push of
  `refs/notes/promoter.history`. If the push is rejected because the ref moved (non-fast-forward, "fetch first",
  "cannot lock ref", or any `[rejected]`/`remote rejected`), repeat fetch, add, push; at most 3 attempts in
  total, with a short random delay between attempts. Notes on other commits written concurrently by others MUST
  be preserved. A notes push MUST NOT be a force push.
- **GIT-54** Notes on `refs/notes/promoter.history` are written only by GIT-52, GIT-70 and GIT-75.

## Detecting conflicts

- **GIT-55** Proposed branch `P` *conflicts* with active branch `A` when a three-way merge of the tips of `A`
  and `P` (as `git merge-tree --write-tree <A tip> <P tip>`) has a content conflict, **or** when the two tips
  have no common ancestor ("unrelated histories"). Any other failure of the check is an error:
  `failed to run merge-tree for branches "<A>" and "<P>": <git error>`.
- **GIT-56** The result depends only on the two tip SHAs, so it MAY be cached by `(repository, A tip, P tip)`.

## Commits the controller writes

### Conflict resolution merge on the proposed branch

- **GIT-60** Without an active path: create a commit with
  - tree = the tree of the `P` tip (the proposed content wins entirely),
  - parents = `[P tip, A tip]` in that order,
  - message = `Merge <A> into <P> (ours)` followed by a single newline,

  and push it to `refs/heads/<P>` with a normal (non-force) push. Example: `Merge environment/development into
  environment/development-next (ours)`.
- **GIT-61** With active path `X`: the tree is the `A` tip's tree with the subtree at `X` replaced by the `P`
  tip's subtree at `X` (and removed if `P` has nothing at `X`); everything outside `X` keeps `A`'s content.
  Parents `[P tip, A tip]`; message `Resolve conflicts for <X>`; normal push to `refs/heads/<P>`.
- **GIT-62** Either commit gives `A` and `P` a merge base, so the pull request from `P` to `A` can merge. Errors:
  `failed to push merged branch "<P>": <git error>` when the push fails (for example because `P` moved).

### Restore of the active branch

`restore-active-commit.md` (RAC-8, RAC-41) says when a restore is requested. Given active branch `A`, optional active path `X`
and target commit `R`:

- **GIT-70** Steps, using the current server state of `A` (tip `T0`) and both notes refs:
  1. `R` MUST be a commit known after fetching `A`, else fail with
     `"<R>" is not a commit in the history of active branch "<A>": <git error>`.
  2. Unless `R` = `T0`, `R` MUST be an ancestor of `T0`, else fail with
     `commit "<R>" is not in the history of active branch "<A>"; only a version that was on the active branch can be restored`.
  3. *Wanted tree*: `R`'s tree; with `X`, `T0`'s tree with the subtree at `X` replaced by `R`'s subtree at `X`
     (removed if `R` has nothing at `X`).
  4. If `T0`'s tree equals the wanted tree:
     - if `T0`'s history (GIT-51, falling back to `T0`'s trailers) has first `Promoter-restored-from` value =
       `R`, this is a repeat: if `T0`'s **note** (not trailers) has `Promoter-restore-unblocked-at`, fail with
       `active tip "<T0>" already restores "<R>" and carries Promoter-restore-unblocked-at; it cannot be restored again until the active branch moves`;
       otherwise succeed with *active SHA* `T0` and *blocked dry SHA* = `drySha` of the metadata file (GIT-20,
       with `X`) of `T0`'s first parent. Nothing is written.
     - otherwise succeed *unchanged*: active SHA `T0`, empty blocked dry SHA. Nothing is written.
  5. If `R`'s history (GIT-51, falling back to trailers) has `Promoter-restored-from`, fail with
     `commit "<R>" carries Promoter-restored-from and cannot be restored to`.
  6. Create the restore commit `S`: tree = wanted tree, single parent `T0`, message

     ```
     Restore <A> to <first 7 characters of R>

     <K1>: <v>
     <K2>: <v>
     Promoter-restored-from: <R>
     ```

     where the `K: v` lines are the trailers of `R`'s commit message (GIT-36), keys sorted by byte order, one
     line per value in original order, excluding `Promoter-restored-from`. The message ends with a newline. With
     no trailers the blank line is followed directly by the `Promoter-restored-from` line.
  7. Write `S`'s history note (GIT-53): `R`'s history (GIT-51; if absent, `R`'s commit trailers) plus
     `Promoter-restored-from: [R]`.
  8. Push `S` to `refs/heads/<A>` with a lease: the push MUST succeed only if the server's `A` is still `T0`
     (`git push --force-with-lease=refs/heads/<A>:<T0>`). The note is pushed before the branch.
  9. Succeed with active SHA `S` and blocked dry SHA = `drySha` of `T0`'s metadata file (GIT-20, with `X`),
     empty if the file is absent.

  Push failure: `failed to push <S> to "<A>": <git error>`. A failed branch push leaves the note on `S` in place
  (harmless: `S` is unreachable).
- **GIT-71** A commit *is a restore* when its history (GIT-51, falling back to its trailers) has a
  `Promoter-restored-from` value. Its *restore block state*: restored-from = the first such value; *unblocked* =
  its **note** has `Promoter-restore-unblocked-at`; *blocked dry SHA* = `drySha` of the metadata file (GIT-20)
  of its first parent (empty if none).
- **GIT-75** *Unblocking* restore commit `S` at time `t`: if `S` is not a restore (GIT-71), do nothing and report
  "not a restore". If `S`'s note already has `Promoter-restore-unblocked-at`, do nothing. Otherwise write
  (GIT-53) `S`'s history (note, or trailers if absent) plus `Promoter-restore-unblocked-at: [<t in RFC 3339,
  UTC, seconds, e.g. 2026-10-02T18:00:00Z>]`.

## Errors and failures

- **GIT-80** Any failure to reach the server, authenticate, fetch or push fails the operation. Error texts
  wrapping a git failure SHOULD include git's message (stderr). The suite checks only the texts given in this
  file.
- **GIT-81** The fake SCM server may answer any git request with an injected `500`. The controller MUST
  recover by retrying in a later evaluation (rule C-31); it MUST NOT leave a half-written state that a retry
  cannot repair (for example a local note that the server never received must not be reported as written).
- **GIT-82** A push to an archived repository is refused by the server with `403`; it is an ordinary push
  failure.

## Notes on the original

- **GIT-90** Gitea and Forgejo: a Secret with only `username` and `password` (no `token`) works for the API but
  git sends user `oauth2` with an empty password, so git operations fail on a server that requires auth. This is
  accidental; implementations MUST match it only in that they MUST NOT fail earlier than the server does.
- **GIT-91** An older doc comment says the restore message starts with `Revert`; the original writes `Restore`
  (GIT-70). `Restore` is correct.
- **GIT-92** The original fetches with `--no-tags` and a blob-less partial clone; this is not observable beyond
  request counts.
