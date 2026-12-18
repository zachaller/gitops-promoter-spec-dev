# WebRequestCommitStatus controller

A `WebRequestCommitStatus` (WRCS) is a promotion gate that asks an external HTTP service. It renders an HTTP
request from templates, sends it (optionally authenticated), and evaluates an expression over the response to
decide the phase. Requests are sent either on a fixed interval (*polling*) or when a trigger expression says so
(*trigger*). Results are evaluated either per environment, with one request per environment (*environments
context*), or once for the whole PromotionStrategy, with one shared request (*promotionstrategy context*).

All rules in `common.md` and in `commit-status.md` (GATE-*, TPL-*, EXPR-*) apply. Templates use the language of
`commit-status.md` TPL-1 to TPL-9. Schemas:
`specs/crds/promoter.argoproj.io_webrequestcommitstatuses.yaml`, `..._promotionstrategies.yaml`,
`..._commitstatuses.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| WebRequestCommitStatus | read; write `status` | all of `spec`; `status.environments`, `status.promotionStrategyContext` |
| PromotionStrategy | read only | the whole object (expression and template data); `spec.gitRepositoryRef.name`; GATE-30 selectors; `status.environments[].{branch, proposed.hydrated.sha, active.hydrated.sha}` |
| Namespace (of the WRCS) | read only | `metadata.labels`, `metadata.annotations` |
| Secret (in the WRCS namespace) | read only | authentication (WRCS-60) |
| GitRepository, ScmProvider/ClusterScmProvider and its Secret | read only | `scm` authentication (WRCS-66) |
| CommitStatus | create, update, delete (only its own); read | GATE-* |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.webRequestCommitStatus.namespaceMetadata` |

The CRD guarantees the following:
- exactly one of `spec.mode.polling` / `spec.mode.trigger` is set;
- exactly one of `spec.httpRequest.method` / `spec.httpRequest.methodTemplate` is non-empty;
- at most one authentication method is set.

These are the defaults:

| Field | Default |
| --- | --- |
| `spec.reportOn` | `proposed` (the other value is `active`) |
| `spec.mode.context` | `environments` |
| `spec.mode.polling.interval` | `1m` |
| `spec.mode.trigger.requeueDuration` | `1m` |
| `spec.httpRequest.timeout` | `30s` |
| `spec.publishTo` | `["scm"]` |

## Evaluation

To *evaluate* a WRCS `W` in namespace `N`:

- **WRCS-1** If `W` no longer exists, do nothing.
- **WRCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **WRCS-3** Read the PromotionStrategy `PS` named `spec.promotionStrategyRef.name` in `N`. The evaluation fails
  if it does not exist, or if rules C-21/C-22 hide it. The error description contains
  `referenced PromotionStrategy "<name>" not found`. Nothing else changes: `status.environments` keeps its
  previous value, which is empty for a new WRCS.
- **WRCS-4** *Namespace metadata.* If the ControllerConfiguration's `spec.webRequestCommitStatus.namespaceMetadata`
  is `Disabled`, `NamespaceMetadata` is `{Labels: empty, Annotations: empty}`. Otherwise read Namespace `N`; if
  that fails, the evaluation fails. `NamespaceMetadata` is then `{Labels: N's labels, Annotations: N's
  annotations}`.
- **WRCS-5** Remember the *previous phase per branch* from the current status: each `status.environments[].phase` by
  `branch`, then each `status.promotionStrategyContext.phasePerBranch[].phase` by `branch`. Where a branch is in
  both, the second one wins. The new phases (WRCS-7) are read from the new status in the same way.
- **WRCS-6** Run the environments context (WRCS-10) or the promotionstrategy context (WRCS-30), according to
  `spec.mode.context`.
- **WRCS-7** If that succeeded, emit a phase-change Event (GATE-20) for each branch in the new status whose new phase differs from its previous phase. Then delete orphans (GATE-10) and apply child readiness
  (GATE-8). The evaluation succeeded.
- **WRCS-8** If any step fails, the evaluation fails (rule C-31). Children already written stay. The status is
  written with the failure (WRCS-15).

## Environments context

- **WRCS-10** Compute the applicable environments (GATE-30) for key `spec.key` and side `spec.reportOn`. For each
  one, `currentSha` is the PS status entry's `proposed.hydrated.sha` if `reportOn` is `proposed`, or its
  `active.hydrated.sha` if `reportOn` is `active`.
  - If there is no PS status entry for the branch, the evaluation fails with
    `environment "<B>" not found in PromotionStrategy status`.
  - If `currentSha` is empty, the evaluation fails with `no SHA available for environment "<B>" (reportOn: "<r>")`.

  These checks are done for all applicable environments before anything else.
- **WRCS-11** Set `status.promotionStrategyContext` to absent and start a new, empty `status.environments`. For each
  applicable environment `B`, in order, let `prev` be the previous `status.environments` entry for `B` (if any),
  and do WRCS-12 to WRCS-14.
- **WRCS-12** *Data.* Build the data `D` for `B`:

  | Name | Value |
  | --- | --- |
  | `Branch` | `B` |
  | `Phase` | `prev.phase`, or `""` if there is no `prev` |
  | `PromotionStrategy` | `PS` |
  | `WebRequestCommitStatus` | `W` as read at the start of the evaluation |
  | `NamespaceMetadata` | WRCS-4 |
  | `TriggerOutput`, `ResponseOutput`, `SuccessOutput` | `prev.triggerOutput`, `prev.responseOutput`, `prev.successOutput` as maps, or nil if absent |
- **WRCS-13** *Skip a known success.* The request and the success evaluation are skipped when all of these hold:
  - `spec.mode.polling` is set;
  - `reportOn` is `proposed`;
  - `prev` exists;
  - `prev.phase` is `success`;
  - `prev.lastSuccessfulSha == currentSha`.

  Then:
  - append `prev` unchanged to `status.environments`;
  - evaluate `spec.success.when.variables` (if set) with `D` plus `Response = nil`. If that fails, `SuccessVariables`
    is nil and nothing fails;
  - write the CommitStatus (WRCS-20) with phase `success` and data `D` (with `SuccessVariables`).

  Continue with the next environment.
- **WRCS-14** Otherwise:
  1. Decide whether to send the request (WRCS-40). This gives `fire`, the new trigger output and
     `TriggerVariables`.
  2. If `fire`, send the request and evaluate the response (WRCS-41). Otherwise evaluate without a response
     (WRCS-42). Either way the result has `phase`, `lastRequest`, `responseOutput`, `successOutput` and
     `SuccessVariables`.
  3. `lastSuccessfulSha` = `currentSha` if `phase` is `success`, else `prev.lastSuccessfulSha` (or empty).
  4. Append the entry below to `status.environments`. Omit absent values. The outputs are stored as JSON objects.

     ```
     {branch: B, reportedSha: currentSha, lastSuccessfulSha, phase,
      lastRequest: {method, url, time, responseStatusCode},
      triggerOutput: <new trigger output or absent>, responseOutput, successOutput}
     ```
  5. Write the CommitStatus (WRCS-20) with `phase` and data `D'`. `D'` is `D` updated as follows:
     - `Phase` = `phase`;
     - `TriggerOutput` = the new trigger output if there is one;
     - `ResponseOutput` = the new response output if there is one;
     - `SuccessOutput` = the new success output if there is one;
     - `TriggerVariables` and `SuccessVariables` from steps 1 and 2.
- **WRCS-15** If a step fails part-way through WRCS-11, the status written with the failure has these
  `status.environments` entries:
  - the entries appended so far;
  - then, for each applicable environment not reached that had a previous entry, that previous entry unchanged.
- **WRCS-16** Requeue: WRCS-50.

## The CommitStatus

- **WRCS-20** Write the child CommitStatus for `B` (GATE-2 to GATE-7) with:
  - `key` = `spec.key`;
  - `spec.name` = `spec.key + "/" + B`;
  - `spec.sha` = `currentSha`;
  - `spec.phase` = the phase;
  - `spec.description` = `spec.descriptionTemplate` rendered with the data (empty, so absent, if the template is
    empty);
  - `spec.url` = `spec.urlTemplate` rendered with the data, set only if the template is non-empty.

  Templates are rendered without options. A template error fails the evaluation. Examples:
  - `Checking {{ .Branch }} ({{ .Phase }})`;
  - `Build: {{ index .SuccessVariables "tag" }}` → `Build: v1.2.3`;
  - `Run: {{ index .TriggerVariables "runId" }}` → `Run: 42`.

  `HTTPRequestVariables` is nil in these templates.

## Promotionstrategy context

- **WRCS-30** Compute the applicable environments (GATE-30) as in WRCS-10. If there are none:
  - set `status.environments` and `status.promotionStrategyContext` to absent;
  - send no request and write no CommitStatus;
  - the evaluation succeeds (orphans are then deleted), and there is no timed re-evaluation (WRCS-50).
- **WRCS-31** Resolve `currentSha` for every applicable environment, with the checks of WRCS-10. Let `prev` be
  `status.promotionStrategyContext` (if any).
- **WRCS-32** *Skip a known success.* The request and the success evaluation are skipped when all of these hold:
  - `spec.mode.polling` is set;
  - `reportOn` is `proposed`;
  - `prev` exists and `prev.lastSuccessfulShas` is non-empty;
  - for every applicable branch `B`, `prev.phasePerBranch[B]` is `success` and `prev.lastSuccessfulShas[B]` is
    `currentSha(B)`.

  Then:
  - evaluate `success.when.variables` once, as in WRCS-13, with the data of WRCS-33, except that `Phase` is
    `success`;
  - for each applicable branch, write the CommitStatus (WRCS-20) with phase `success`, `Branch` = `B` and
    `Phase` = `success`;
  - keep `status.promotionStrategyContext` unchanged, and set `status.environments` to absent.
- **WRCS-33** Otherwise build one data set `D`:

  | Name | Value |
  | --- | --- |
  | `Branch` | `""` |
  | `Phase` | the aggregate of `prev.phasePerBranch` (below), or `""` if there is no `prev` |
  | `PromotionStrategy`, `WebRequestCommitStatus`, `NamespaceMetadata` | as in WRCS-12 |
  | `TriggerOutput`, `ResponseOutput`, `SuccessOutput` | from `prev`, as in WRCS-12 |

  The *aggregate* of a branch→phase list is:
  - `failure` if any phase is `failure`;
  - else `success` if the list is non-empty and every phase is `success`;
  - else `pending` (an empty list also gives `pending`).

  Decide (WRCS-40) and send or evaluate (WRCS-41/42) once, exactly as in WRCS-14 steps 1 and 2. The success
  expression's result is read per WRCS-45 in the promotionstrategy form. It gives a default phase and per-branch
  phases.
- **WRCS-34** For each applicable branch `B`, `phase(B)` is the per-branch phase if the result lists `B`, else the
  default phase. Then set:
  - `status.environments` to absent;
  - `status.promotionStrategyContext` to the object below (lists omitted when empty).

    ```
    {phasePerBranch: [{branch, phase}] for every applicable branch, sorted by branch,
     lastRequest, triggerOutput, responseOutput, successOutput,
     lastSuccessfulShas: [{branch, lastSuccessfulSha}] sorted by branch}
    ```

  `lastSuccessfulShas` starts as `prev.lastSuccessfulShas`. Then, for each applicable branch with
  `phase(B) = success`, its entry is set to `currentSha(B)`. Entries for other branches are kept.

  Then write the CommitStatus (WRCS-20) for each applicable branch with phase `phase(B)`. The data is `D` updated
  with the new outputs and variables (as in WRCS-14 step 5), and with `Branch` = `B` and `Phase` = `phase(B)`.

## Sending the request

- **WRCS-40** *Decide.*
  - **Polling:** `fire` is true unless the previous `lastRequest.time` exists and less than
    `spec.mode.polling.interval` has passed since then. There is no trigger output, and `TriggerVariables` is nil.
  - **Trigger:** evaluate, in this order, with the data `D` as the expression environment:
    1. if `spec.mode.trigger.when.variables.expression` is non-empty, evaluate it. It MUST return a map
       (`when.variables expression must return a map/object, got <type>`). The result is `TriggerVariables`, and it
       is added to the environment as `Variables`.
    2. `spec.mode.trigger.when.expression` MUST return a boolean. That boolean is `fire`.
    3. if `spec.mode.trigger.when.output.expression` is non-empty, evaluate it. It MUST return a map, which is the
       new trigger output. Otherwise there is no trigger output, and `triggerOutput` is absent in the new status.

  Any expression error here fails the evaluation (for example: `when.variables` returning a non-map gives
  `Ready=False`).
- **WRCS-41** *Send and evaluate.*
  1. If `spec.httpRequest.httpRequestVariables.expression` is non-empty, evaluate it with `D` plus
     `TriggerVariables` and the function `urlValuesEncode`. It MUST return a map, which becomes
     `HTTPRequestVariables`.
     - `urlValuesEncode(m)` turns each value into text, sorts by key, and joins `key=value` pairs with `&`. Keys and
       values are encoded as in `urlQueryEscape` (TPL-9). Example: `urlValuesEncode({"q": "hello world", "limit": "25"})`
       → `limit=25&q=hello+world`.
  2. Render the request templates (WRCS-43) with `D` plus `TriggerVariables` and `HTTPRequestVariables`.
     `SuccessVariables` is nil here.
  3. Execute the request (WRCS-44). If that fails, emit the Event of WRCS-70, and the evaluation fails.
  4. If `spec.mode.trigger.response` is set (trigger mode only), evaluate `response.output.expression` with an
     environment containing **only** `Response` (WRCS-46). It MUST return a map. The map is the new
     `responseOutput`, and it also replaces `ResponseOutput` in the data for the next steps. In polling mode there
     is never a response output, so `responseOutput` stays absent.
  5. Evaluate success (WRCS-45) with `D` plus `Response`.
  6. `lastRequest` = `{method, url}` as rendered, `time` = now, and `responseStatusCode` = the response status.
- **WRCS-42** *Evaluate without a response.* Evaluate success (WRCS-45) with `D` plus `Response = nil`. Carry
  forward `lastRequest` and `responseOutput` from the previous state unchanged.
- **WRCS-43** *Rendering.*
  - Method: if `methodTemplate` is non-empty, render it, trim surrounding white space and upper-case it.
    Otherwise use `method`. The result MUST be one of `GET`, `POST`, `PUT`, `PATCH`, `DELETE`, else the error is
    `invalid HTTP method "<m>" (must be one of GET, POST, PUT, PATCH, DELETE)`.
  - URL: render `urlTemplate`.
  - Body: render `bodyTemplate` if it is non-empty.
  - Headers: render each value of `headerTemplates`.

  The data fields available are `Branch`, `Phase`, `PromotionStrategy`, `WebRequestCommitStatus`,
  `NamespaceMetadata`, `TriggerOutput`, `ResponseOutput`, `SuccessOutput`, `TriggerVariables`, `SuccessVariables`
  and `HTTPRequestVariables`. Examples:
  - `{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}`;
  - `/validate/{{ index .TriggerVariables "env" }}`;
  - a JSON body `{"branch": "{{ .Branch }}"}`.
- **WRCS-44** *HTTP execution.*
  1. If authentication is `scm`, check the URL host first (WRCS-67).
  2. Build the request with the rendered method and URL. Send a body only if `bodyTemplate` is non-empty. Set each
     rendered header, replacing any existing value of that header.
  3. Apply authentication (WRCS-60).
  4. Time out after `spec.httpRequest.timeout` (`30s` if zero). The timeout covers the whole exchange, including
     redirects and reading the body.
  5. Follow redirects: at most 10, with the extra checks of WRCS-67 for `scm`. Without `scm`, a redirect to
     another host MUST NOT carry the `Authorization` header.
  6. Read the whole body. If it parses as JSON, `Body` is the parsed value (objects become maps, numbers become
     floats). Otherwise `Body` is the body as a string.
  7. `Headers` maps each header name, in canonical form (`Content-Type`), to the list of its values. `StatusCode`
     is the integer status.

  Any status code is a successful execution: a 500 response is evaluated, not an error. Connection errors,
  timeouts, authentication errors and host check errors are failures.
- **WRCS-45** *Success.* Evaluate, in this order:
  1. `spec.success.when.variables.expression`, if non-empty. It MUST return a map, which becomes
     `SuccessVariables` and is added to the environment as `Variables`.
  2. `spec.success.when.expression`, read as follows:
     - **environments context:**
       - `true` → `success`; `false` → `pending`;
       - a map → its key `phase`: `success`, `pending`, `failure`, or absent/nil/`""` → `pending`;
       - a map with a key `defaultPhase` or `environments` is an error:
         `validation expression object must be { phase } in environments context, got key "<k>", which is only supported with mode.context: promotionstrategy`.
     - **promotionstrategy context:**
       - `true` → default phase `success`; `false` → default `pending`; no per-branch phases;
       - a map `{defaultPhase?, environments?}`:
         - `defaultPhase`: a phase string, absent/`""` meaning `pending`;
         - `environments`: absent, nil or an empty list means no per-branch phases. Otherwise it is a list of maps
           `{branch, phase}`. `branch` is a required non-empty string. `phase` is a phase string, and absent/`""`
           means the default phase. A repeated `branch` is an error (`duplicate branch "<b>"`). Errors name the
           index: `validation expression environments[<i>]: branch is required`.
     - Any other phase string is an error: `unrecognized phase "<p>", must be one of: success, pending, failure`.
       A non-string value for a phase or branch is an error. A result that is neither a boolean nor a map is an
       error.
  3. `spec.success.when.output.expression`, if non-empty. It MUST return a map, which is the new `successOutput`.
     Otherwise `successOutput` is absent.

  Any expression error fails the evaluation.
- **WRCS-46** *Expression environment* (untyped, EXPR-20). The variables are:

  | Variable | Value |
  | --- | --- |
  | `Branch`, `Phase` | strings, WRCS-12 / WRCS-33 |
  | `PromotionStrategy` | the PS object (field names as TPL-7), e.g. `PromotionStrategy.Status.Environments`, `PromotionStrategy.Name` |
  | `WebRequestCommitStatus` | `W` |
  | `NamespaceMetadata` | object with `Labels` and `Annotations` (maps of strings; a missing key gives `""`) |
  | `TriggerOutput`, `ResponseOutput`, `SuccessOutput` | maps from the previous status (JSON values: numbers are floats), or nil |
  | `Variables` | only after the matching `when.variables` (WRCS-40, WRCS-45); otherwise not defined (nil) |
  | `Response` | in success expressions: nil when no request was sent; otherwise a map `{StatusCode: integer, Body: parsed body, Headers: map of lists}` |
  | `TriggerVariables`, `urlValuesEncode` | only in `httpRequestVariables` |

  Examples used by the suite:
  - `Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == "success"`;
  - `Response == nil ? { phase: Phase } : (Response.StatusCode >= 500 ? { phase: "failure" } : { phase: Response.StatusCode == 200 ? "success" : "pending" })`;
  - `find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput["trackedSha"] ?? "")`;
  - `Response != nil ? (Response.StatusCode == 200 && float(now().Unix()) < Response.Body.validUntilUnix) : (ResponseOutput != nil && float(now().Unix()) < ResponseOutput["validUntilUnix"])`.

## When to evaluate

- **WRCS-50** After a successful evaluation, evaluate again after `spec.mode.polling.interval` (polling) or
  `spec.mode.trigger.requeueDuration` (trigger). The exception is WRCS-30 with no applicable environments, which
  has no timed re-evaluation. The controller MAY evaluate more often; WRCS-40 keeps the request rate within the
  polling interval.
- **WRCS-51** Evaluate a WRCS soon after it is created and after each change to its `metadata.generation`.
- **WRCS-52** Evaluate the WRCSs that reference a PS (GATE-40) when any of these happens:
  - the PS is created or deleted;
  - its `metadata.generation` changes;
  - anything in its `status.environments` changes.
- **WRCS-53** After a failed evaluation, retry as rule C-35 says.

## Authentication

- **WRCS-60** `spec.httpRequest.authentication` is one of the methods below. With no authentication, nothing is
  added to the request.
- **WRCS-61** *Secret opt-in.* `basic`, `bearer`, `oauth2` and `tls` read the Secret `secretRef.name` in `N`. If it
  cannot be read, the evaluation fails. The Secret MUST have the label
  `promoter.argoproj.io/webrequestcommitstatus-access: allowed`. Otherwise the request is refused before any
  credential is read, and the error is
  `secret "<name>" is not opted in for WebRequestCommitStatus authentication: label it promoter.argoproj.io/webrequestcommitstatus-access="allowed"`.
  (This makes `Ready=False` with that text in the message. A later evaluation after the label is added succeeds.)
- **WRCS-62** A required key that is missing from `Secret.data` gives `key "<k>" not found in secret "<name>"`.
- **WRCS-63** `basic`: keys `username` and `password`. Sets `Authorization: Basic <base64(username:password)>`.
  `bearer`: key `token`. Sets `Authorization: Bearer <token>`.
- **WRCS-64** `oauth2`: keys `clientID` and `clientSecret`, plus `spec…oauth2.tokenURL` and `.scopes`. Before each
  request, obtain a token with the OAuth 2.0 client-credentials grant:
  - `POST` to `tokenURL` with form body `grant_type=client_credentials`, plus `scope=<scopes joined by space>` if
    there are scopes;
  - client authentication: HTTP Basic with the URL-encoded `clientID`/`clientSecret`. If the server rejects that,
    the credentials MAY instead be sent in the form body;
  - the response is JSON (or form-encoded) with `access_token`.

  Then set `Authorization: Bearer <access_token>`. Any failure fails the request. Tokens MAY be cached until they
  expire.
- **WRCS-65** `tls`: keys `tls.crt` and `tls.key` (PEM), and optionally `ca.crt`. Present the client certificate.
  If `ca.crt` is present and non-empty, trust only those CAs for the server; otherwise use the system trust store.
  An unparsable `ca.crt` is an error.
- **WRCS-66** `scm` (`scm: {}`): use the credentials of the provider of the PS's GitRepository
  (`PS.spec.gitRepositoryRef.name`), and send them as `scm.md` SCM-5 sends them on API calls:
  - GitHub: an installation token for the repository owner (`scm-github.md` GH-5 to GH-8), on every request, including
    redirects;
  - GitLab: `Private-Token`;
  - Gitea/Forgejo: `token` or Basic;
  - Bitbucket Cloud: Bearer;
  - Bitbucket Data Center: Bearer or Basic;
  - Azure DevOps: Basic `:token` or the workload-identity Bearer;
  - the test provider `fake`: no credentials, so no `Authorization` or `Private-Token` header.
- **WRCS-67** *SCM host check.* With `scm`, the rendered URL's host MUST be the provider's *allowed host*. The
  allowed host is the provider's `domain` if set. Otherwise it is:

  | Provider | Allowed host when `domain` is not set |
  | --- | --- |
  | GitHub | `api.github.com` |
  | GitLab | `gitlab.com` |
  | Bitbucket Cloud | `api.bitbucket.org` |
  | Azure DevOps | `dev.azure.com` |
  | Gitea, Forgejo, Bitbucket Data Center, fake | their `domain` |

  The comparison is case-insensitive:
  - if the allowed host includes a port, the URL's `host:port` must equal it;
  - otherwise only the host names are compared, and any port is accepted.

  A URL without a host gives `URL "<url>" has no host`. A mismatch gives
  `URL host "<host>" is not allowed for the configured SCM provider; permitted host: "<allowed>"`. Both are failures
  of the request (WRCS-70, `Ready=False`), and nothing is sent.

  The same check applies to every redirect target. A redirect to another host MUST NOT be followed, and the other
  host MUST NOT be contacted. The error is `refusing to follow redirect to "<url>" with SCM credentials: <reason>`.
  A redirect from `https` to a non-`https` URL is refused the same way (`scheme downgrade from https to <scheme>`).
  After 10 redirects the error is `stopped after 10 redirects`. A redirect to the same allowed host is followed.

## Events

- **WRCS-70** When executing the request fails (WRCS-44, including authentication and the host check), emit a
  `Warning` Event on `W`. The reason is `WebRequestFailed` and the message is
  `HTTP request for commit status "<spec.key>" failed: <error>`.
- **WRCS-71** The controller also emits `CommitStatusPhaseChanged` (GATE-20, WRCS-7), `OrphanedCommitStatusDeleted`
  (GATE-10), and the Ready transition Event of rule C-42.

## Notes

- *Polling skips.* In polling mode with `reportOn: proposed`, a branch that reached `success` for its current SHA
  is not requested again until the SHA changes (WRCS-13, WRCS-32). Within the interval, the success expression is
  still evaluated on every evaluation with `Response = nil`. This is why expressions fall back to `Phase` or the
  stored outputs.
- *Trigger dedupe.* A common trigger pattern stores the SHA it last checked in `when.output`, and fires only when
  the current SHA differs (`… != (TriggerOutput["trackedSha"] ?? "")`).
- `lastSuccessfulSha` changes only when the phase is `success`.
- When the context changes between evaluations, the other context's status is cleared: `promotionStrategyContext`
  is cleared in the environments context, and `environments` is cleared in the promotionstrategy context.
