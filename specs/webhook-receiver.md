# Webhook receiver

SCMs send an HTTP request (a *webhook*) when someone pushes to a repository. The program receives these and
re-evaluates the ChangeTransferPolicy (CTP) whose branch was pushed to, so promotions do not wait for the next
periodic evaluation. The receiver changes no objects itself.

All rules in `common.md` apply. Schema used: `specs/crds/promoter.argoproj.io_changetransferpolicies.yaml`.
What a CTP evaluation does is in `change-transfer-policy.md` (CTP-10 to CTP-19b); how it is triggered is
CTP-70 to CTP-75.

## Listening

- **WH-1** The receiver is a plain-HTTP server on the address of rule C-7. It MUST answer requests to every path
  (`/`, `/webhook`, `/anything/else`, …) the same way, and MUST accept connections as rule C-9 says. It MUST keep
  serving while the program runs, and stop when the program stops.
- **WH-2** Requests are handled independently and concurrently. A slow or failing request MUST NOT block
  others.

## Request handling

For each request, in this order:

- **WH-3** If the method is not `POST`, answer `405` with the body `must be a POST request` followed by a newline
  (`Content-Type: text/plain; charset=utf-8`). Stop.
- **WH-4** Detect the provider from the request headers (WH-10). Header names are case-insensitive; a header
  counts only if its value is non-empty. If no provider is detected, answer `400` with the body
  `unable to detect SCM provider from headers` and a newline (plain text). Stop.
- **WH-5** Read the whole body. If that fails, answer `500` with the body `error reading body` and a newline.
  Stop.
- **WH-6** Extract the *before SHA* (the commit the pushed branch pointed to before the push) from the body as
  WH-11 says. If the body is not JSON, is not a push event of that provider, or the before SHA is empty, answer
  `204` with an empty body. Stop. (Pull request events, pings and other events end here.)
- **WH-7** Look up the CTP for the before SHA once (WH-20) and act on the result (WH-21). Then answer `204` with
  an empty body, whatever the result. The answer MUST NOT wait for the deferred retries of WH-22, and MUST be
  sent within 5 seconds of the request (the suite's client gives up after that).

### Provider detection

- **WH-10** The first matching row wins:

  | # | Condition | Provider |
  | --- | --- | --- |
  | 1 | `X-GitHub-Event` or `X-GitHub-Delivery` present | GitHub |
  | 2 | `X-Gitlab-Event` or `X-Gitlab-Token` present | GitLab |
  | 3 | `X-Forgejo-Event` present | Forgejo |
  | 4 | `X-Gitea-Event` present | Gitea |
  | 5 | `X-Hook-UUID` present | Bitbucket Cloud |
  | 6 | `X-Event-Key` present | Bitbucket Data Center |
  | 7 | the request has a non-zero `Content-Length` and the body is a JSON object with top-level fields `eventType` and `publisherId` (any values) | Azure DevOps |
  | 8 | otherwise | none (WH-4) |

  Gitea and Forgejo also send `X-GitHub-*` headers, so they are usually detected as GitHub. Their push payloads
  have the same shape, so the result is the same.

### Before SHA

- **WH-11** Field paths are JSON paths into the body. "Present" means the field exists (even as `null`). A
  field that is present but not a string is read as its JSON text; `null` reads as empty.

  | Provider | Required fields (else WH-6 ends with `204`) | Before SHA |
  | --- | --- | --- |
  | GitHub, Gitea, Forgejo | `before` and `pusher` present | `before` |
  | GitLab | `before` and `user_name` present | `before` |
  | Bitbucket Cloud | `push.changes` and `actor` present; `push.changes` a non-empty array | `push.changes[0].old.target.hash` |
  | Bitbucket Data Center | `eventKey` and `changes` present; `changes` a non-empty array | `changes[0].fromHash` |
  | Azure DevOps | `resource.refUpdates` a non-empty array | `resource.refUpdates[0].oldObjectId` |

  The pushed ref (`ref`, `push.changes[0].new.name`, `changes[0].ref.id`, `resource.refUpdates[0].name`) is not
  used for matching. Only the first change of a multi-ref push is used.

## Finding the ChangeTransferPolicy

- **WH-20** *Lookup.* Among the CTPs the program can see (rules C-14, C-21, C-22; all namespaces), find those
  whose `status.proposed.hydrated.sha` equals the before SHA exactly. If there are none, find instead those whose
  `status.active.hydrated.sha` equals it. The result is the set from whichever search was used last.
- **WH-21** *Outcome.*
  - Exactly one CTP: trigger an evaluation of it. It MUST start within 5 seconds (or right after an evaluation of
    that CTP already running), even if nothing about the CTP changed and its periodic re-evaluation is far off.
    The trigger does not change the CTP (no annotation or other write); see `change-transfer-policy.md` CTP-75.
  - Two or more CTPs: do nothing more for this request; no retry.
  - None, or the lookup failed (for example an API or cache error): schedule a deferred retry (WH-22).
- **WH-22** *Deferred retry.* Repeat the lookup of WH-20 in the background with growing pauses: the first after
  100 milliseconds, each pause twice the one before, at most 2 seconds. Stop at the first lookup that finds
  exactly one CTP (and trigger it as WH-21 says) or two or more (no trigger), or 15 seconds after the retry was
  scheduled. So a CTP whose `status.proposed.hydrated.sha` or `status.active.hydrated.sha` gets the before SHA
  up to about 10 seconds after the request is still triggered; the suite relies on this. At most 256 deferred retries may be
  pending at once; a request that would exceed that gets no retry. Retries end when the program stops.

## Notes on the original

- **WH-90** If the address cannot be bound (for example the port is in use), the original logs the error and
  goes on running without a receiver. A new implementation SHOULD exit with a non-zero status instead; the suite
  does not test this.
- **WH-91** Azure DevOps detection needs a `Content-Length` header: a chunked request without one is answered
  `400`.
- **WH-92** The receiver trusts every request: there is no signature or secret check.
- **WH-93** The suite sends its own GitHub-style pushes to force an evaluation of a CTP: `POST /` with headers
  `X-GitHub-Event: push` and `X-GitHub-Delivery: <id>`, and a body with `before` set to the CTP's proposed
  hydrated SHA (or, if empty, its active one) and a `pusher` object. A CTP with no proposed hydrated SHA may
  not be reachable this way (its active SHA can be shared with other CTPs, WH-21), so for such a CTP the suite
  also sets the annotation `conformance.promoter.argoproj.io/nudge` (at most once a second), which triggers an
  evaluation by `change-transfer-policy.md` CTP-70. The suite's SCM server also delivers real push and pull
  request webhooks of each provider type to this address.
