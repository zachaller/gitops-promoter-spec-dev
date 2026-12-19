# CommitStatus controller, and conventions shared by all gates

This file has four parts:

1. **The CommitStatus controller** (rules `CS-*`). A `CommitStatus` is the single object through which the system
   reports a phase (`pending`, `success`, `failure`) for one commit SHA. This controller copies it to the SCM.
2. **Gate conventions** (rules `GATE-*`). A *gate* is a controller that writes CommitStatuses: TimedCommitStatus,
   ArgoCDCommitStatus, GitCommitStatus, WebRequestCommitStatus, ScheduledCommitStatus and
   DependentsSuccessfulCommitStatus. They share how the child CommitStatus is named, labelled, owned, written,
   cleaned up and reported in Events. The per-gate files refer to these rules.
3. **The template language** (rules `TPL-*`), used by the pull request templates (`change-transfer-policy.md`
   CTP-T1) and by the URL/description/request templates of the ArgoCD, WebRequest and DependentsSuccessful gates.
   This is the one shared definition of the template language.
4. **The expression language** (rules `EXPR-*`), used by WebRequest and Git gates. This is the one shared
   definition of the expression language; `change-transfer-policy.md` rule CTP-L1 uses the same language.

All rules in `common.md` apply. Schemas: `specs/crds/promoter.argoproj.io_commitstatuses.yaml`, and the CRD
of each gate kind.

---

## Part 1: CommitStatus controller

### Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| CommitStatus | read; write `status` | `metadata.generation`, `spec.*`, `status.sha`, `status.phase`, `status.id`, `status.observedGeneration`, `status.conditions` |
| GitRepository | read only | `spec.scmProviderRef`, and the provider-specific repository fields (`common.md` C-80) |
| ScmProvider / ClusterScmProvider and its Secret | read only | `common.md` C-80 to C-84; `scm.md` SCM-5 |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.commitStatus.workQueue.*` |

The CRD enforces these, so the controller can rely on them:

- `spec.sha` matches `^([a-f0-9]{40}|[a-f0-9]{64})$`. The API server rejects other values with its standard
  messages; the suite checks for `should be at least 40 chars long`, `may not be more than 64 bytes`, and a message
  that names `spec.sha`.
- `spec.url` is empty or a valid `http`/`https` URL. Invalid values are rejected with `must be a valid URL`, or a
  pattern error containing `in body should match`.
- `spec.phase` is one of `pending`, `success`, `failure` and defaults to `pending`.
- `spec.publishTo` is a set of `scm` values, defaulting to `["scm"]`. Other values are rejected with a message
  naming `spec.publishTo`.

`spec.publishTo` has three meanings:

| Value | Meaning |
| --- | --- |
| absent | the CRD default `["scm"]` applies |
| contains `scm` | publish to the SCM |
| `[]` (explicit empty list) | keep the status in Kubernetes only; never contact the SCM |

### Evaluation

To *evaluate* a CommitStatus `S`:

- **CS-1** If `S` no longer exists, do nothing.
- **CS-2** *Already published.* Before changing anything, compute `alreadyPublished`. It is true only when all of
  these hold:
  - `S.status.observedGeneration == S.metadata.generation`
  - `S.status.sha == S.spec.sha`
  - `S.status.phase == S.spec.phase`
  - the `Ready` condition exists with status `True`.
- **CS-3** Check the instance ID (rule C-25). On drift the evaluation fails.
- **CS-4** If `spec.sha` or `spec.phase` is empty, the evaluation succeeds at once. Nothing is published, no Event
  is emitted, and `status.sha`/`status.phase`/`status.id` are not changed.
- **CS-5** If `alreadyPublished` is true, skip CS-6 and CS-7. Nothing is sent to the SCM and no Event is emitted.
- **CS-6** *Kubernetes only.* If `spec.publishTo` does not contain `scm` (this includes the explicit `[]`):
  - set `status.sha = spec.sha` and `status.phase = spec.phase`;
  - clear `status.id` (empty or absent);
  - do not read the GitRepository, ScmProvider or Secret. The CommitStatus MUST reach `Ready=True` even if they
    do not exist.
- **CS-7** *Publish.* Otherwise:
  1. Resolve `spec.gitRepositoryRef.name` (a GitRepository in `S`'s namespace) to its ScmProvider or
     ClusterScmProvider and that provider's Secret, as `common.md` C-80 to C-83 describe. If any of them is
     missing or invalid, the evaluation fails. The error description MUST start with
     `failed to get CommitStatus provider: ` (followed by the C-82 description).
  2. Perform `scm.md` "Operation: set commit status" for that provider with: the commit `spec.sha`, the context
     name `spec.name`, the description `spec.description`, the target URL `spec.url`, and the state `spec.phase`.
  3. If the operation fails, the evaluation fails. The error description MUST start with
     `failed to set CommitStatus state for "<S.metadata.name>": `.
  4. On success set `status.sha = spec.sha`. Set `status.phase` to the phase the provider reports back (for most
     providers this is `spec.phase`; see `scm.md` SCM-82). Set `status.id` to the identifier the SCM assigned to
     the status, or leave it empty for providers that assign none (SCM-82).
- **CS-8** If `alreadyPublished` was false, emit a `Normal` Event on `S`. The reason is `CommitStatusSet` and the
  message is `Commit status <S.metadata.name> set to <spec.phase> for hash <spec.sha>`. This also applies to the
  Kubernetes-only path (CS-6).
- **CS-9** The evaluation succeeded. Write the status and the `Ready` condition (rules C-30 to C-34).
- **CS-10** If any step fails, the evaluation fails (rule C-31). `status.sha`, `status.phase` and `status.id` keep
  their previous values.

Note: because of CS-2, a CommitStatus that is already `Ready=True` and published for the current generation is
not sent again. A change to `spec` always increments `metadata.generation`, so it is always published.

### When to evaluate

- **CS-20** Evaluate a CommitStatus soon after it is created, after each change to its `metadata.generation`, and
  for every existing CommitStatus at process start.
- **CS-21** A CommitStatus is not re-evaluated on a timer after a successful evaluation. After a failed evaluation,
  retry as rule C-35 says.
- **CS-22** Status-only changes (including changes this controller made) do not need to trigger an evaluation.

---

## Part 2: Gate conventions

In this part `P` is the gate object (the *parent*), `B` is an environment branch, and `key` is the gate's commit
status key. Each gate file defines what `key` is and which SHA, phase, description and URL to report.

### Child CommitStatus

- **GATE-1** *Stem.* Each gate kind has a stem:

  | Kind | Stem | Parent label key |
  | --- | --- | --- |
  | TimedCommitStatus | `timed` | `promoter.argoproj.io/timed-commit-status` |
  | ArgoCDCommitStatus | `argo-cd` | `promoter.argoproj.io/argo-cd-commit-status` |
  | GitCommitStatus | `git` | `promoter.argoproj.io/git-commit-status` |
  | WebRequestCommitStatus | `web-request` | `promoter.argoproj.io/web-request-commit-status` |
  | ScheduledCommitStatus | `scheduled` | `promoter.argoproj.io/scheduled-commit-status` |
  | DependentsSuccessfulCommitStatus | `dependents-successful` | `promoter.argoproj.io/dependents-successful-commit-status` |

  (The stem is the Kind without the `CommitStatus` suffix, converted from PascalCase to kebab-case. A dash goes
  before an upper-case letter that is not the first character and whose previous character is lower-case, or whose
  next character is lower-case. All letters are then lower-cased. The parent label key is
  `promoter.argoproj.io/<stem>-commit-status`.)
- **GATE-2** *Name.* The child CommitStatus for `(P, B)` is in `P`'s namespace and is named
  `SafeName(P.metadata.name + "-" + B + "-" + stem)` (rule C-50).
- **GATE-3** *Labels.* The child has exactly these labels set by the gate:
  - parent label key (GATE-1): `SafeLabel(P.metadata.name)` (rule C-51)
  - `promoter.argoproj.io/environment`: `SafeLabel(B)`
  - `promoter.argoproj.io/commit-status`: `key` (not shortened)
  - `promoter.argoproj.io/instance-id`: only as rule C-24 says.
- **GATE-4** *Owner.* `metadata.ownerReferences` holds exactly one entry written by the gate:
  `apiVersion: promoter.argoproj.io/v1alpha1`, `kind: <P's Kind>`, `name` and `uid` of `P`, `controller: true`,
  `blockOwnerDeletion: true`.
- **GATE-5** *Spec.*
  - `spec.gitRepositoryRef.name`: the referenced PromotionStrategy's `spec.gitRepositoryRef.name`.
  - `spec.name`: `key + "/" + B`, except where a gate file says otherwise (DependentsSuccessfulCommitStatus uses
    `key` alone).
  - `spec.sha`, `spec.phase`, `spec.description`: as the gate file says. An empty description means the field is
    absent.
  - `spec.url`: only when the gate file says so; otherwise absent.
  - `spec.publishTo`: GATE-7.
- **GATE-6** *Write.* If the child exists, update it to match GATE-2 to GATE-5. Fields those rules do not mention,
  including `status`, MUST be left alone. Server-side apply with forced ownership is the recommended way, with
  field manager `promoter.argoproj.io/<lower-case kind>-controller`:

  | Kind | Field manager |
  | --- | --- |
  | TimedCommitStatus | `promoter.argoproj.io/timedcommitstatus-controller` |
  | ArgoCDCommitStatus | `promoter.argoproj.io/argocdcommitstatus-controller` |
  | GitCommitStatus | `promoter.argoproj.io/gitcommitstatus-controller` |
  | WebRequestCommitStatus | `promoter.argoproj.io/webrequestcommitstatus-controller` |
  | ScheduledCommitStatus | `promoter.argoproj.io/scheduledcommitstatus-controller` |
  | DependentsSuccessfulCommitStatus | `promoter.argoproj.io/dependentssuccessfulcommitstatus-controller` |

  The CommitStatus controller itself uses `promoter.argoproj.io/commitstatus-controller` for status writes.
- **GATE-7** *publishTo.* If `P.spec.publishTo` is present, copy it exactly. An explicit empty list MUST stay an
  explicit empty list `[]` on the child, also when the child held a non-empty list before. (Server-side apply alone
  does not do this: the API server drops the empty list and the CRD default comes back. Follow it with a merge
  patch, or use an update.) If `P.spec.publishTo` is absent, do not set the field, so the CommitStatus CRD default
  applies. Note: every gate CRD defaults `spec.publishTo` to `["scm"]`, so through the API server it is normally
  present. The original implementation fails the "changed to `[]`" case; this spec requires the correct behaviour.
- **GATE-8** *Readiness input.* When a gate applies child readiness (rule C-33), the children are the
  CommitStatuses it wrote (or kept, where the gate file says so) during this evaluation, in the state the API
  server returned from the write. `<Kind>` is `CommitStatus` and the not-ready reason is `CommitStatusesNotReady`.

### Orphans

- **GATE-10** A CommitStatus in `P`'s namespace is an *orphan* of `P` if all of these hold:
  - (a) its controller owner reference has `P`'s `uid`;
  - (b) its parent label (GATE-1) is `SafeLabel(P.metadata.name)`;
  - (c) it is not one of the children written or kept in this evaluation.

  Delete each orphan. A CommitStatus that is already gone is not an error. For each deletion emit a `Normal` Event
  on `P` with reason `OrphanedCommitStatusDeleted` and message `Deleted orphaned CommitStatus <name>`.
  CommitStatuses that fail (a) or (b) MUST NOT be deleted by this rule. (Gate files add legacy clean-up rules that
  match other CommitStatuses.)
- **GATE-11** Orphan deletion runs only after every child of the evaluation was written successfully. If the
  evaluation fails earlier, nothing is deleted.

### Phase-change Event

- **GATE-20** When a gate reports a phase for branch `B` that differs from the *previous phase* for `B`, it emits
  an Event on `P`:
  - `type`: `Warning` if the new phase is `failure`, otherwise `Normal`;
  - `reason`: `CommitStatusPhaseChanged`;
  - `message`: `Commit status "<key>" for environment branch <B> changed from <old> to <new>`, where `<old>` is
    the previous phase, or `<none>` if there is none.

  If the phases are equal, no Event is emitted. Each gate file says where the previous phase comes from (the
  gate's own previous status, or the existing child's `spec.phase`).

### Applicable environments

- **GATE-30** For a PromotionStrategy `PS`, a key `k`, and a side `r` (`proposed` or `active`), the *applicable
  environments* are the entries of `PS.spec.environments`, in order, for which `k` appears as a `key` in either:
  - the global selector list (`PS.spec.proposedCommitStatuses` if `r` is `proposed`, else
    `PS.spec.activeCommitStatuses`), or
  - that environment's own list (`spec.environments[].proposedCommitStatuses` or `.activeCommitStatuses`).

### Watching the PromotionStrategy

- **GATE-40** When a PromotionStrategy changes in a way a gate file names, every gate of that kind in the same
  namespace whose `spec.promotionStrategyRef.name` equals the PromotionStrategy's name MUST be evaluated within
  10 seconds, whatever the requeue settings. Creation and deletion of the PromotionStrategy count as changes,
  unless the gate file says otherwise.

---

## Part 3: Template language

Used by the ControllerConfiguration's pull request templates (`spec.pullRequest.template.title`, `.description`,
`.commitMessage`; `change-transfer-policy.md` CTP-T1), `ArgoCDCommitStatus.spec.url.template`,
`DependentsSuccessfulCommitStatus.spec.url.template`, and `WebRequestCommitStatus` `spec.descriptionTemplate`,
`spec.urlTemplate`, `spec.httpRequest.urlTemplate`, `.methodTemplate`, `.headerTemplates`, `.bodyTemplate`. Each
use defines a *data root* (the value of `.`). This part is the only definition of the language; the uses only
define their data.

The language is Go's `text/template` with a function set taken from the sprig library. Implementations in any
language MUST implement the subset in TPL-1 to TPL-9 with these semantics, and SHOULD implement the rest of
`text/template` and of the function set of TPL-9.

- **TPL-1** *Syntax and semantics.*
  - Text outside `{{ … }}` is copied unchanged. `{{- ` (dash and a space) removes all white space (space, tab,
    CR, LF) right before the action; ` -}}` removes all white space right after it. `{{/* … */}}` is a comment.
  - Operands: `.` (*dot*, the current value), field chains `.A.B` (also after a variable or a parenthesised
    pipeline: `$x.A`, `(index . 0).Sha`), `$` (the data root, at any depth), variables `$name`, string literals
    `"…"` (escapes `\" \\ \n \t \uXXXX`) and raw strings `` `…` ``, integer and float literals, `true`, `false`,
    `nil`.
  - A *command* is an operand or a function call `f a b …`. A *pipeline* `c1 | f b` passes the result of `c1` as
    the last argument of `f`; `( … )` makes a pipeline an operand.
  - Actions: `{{ pipeline }}` prints the value (TPL-5). `{{ $x := pipeline }}` declares a variable and
    `{{ $x = pipeline }}` assigns to a declared one, also one declared in an enclosing block; a variable is visible
    until the `end` of the block that declares it. `{{ if p }} … {{ else if p }} … {{ else }} … {{ end }}`.
    `{{ with p }} … {{ else }} … {{ end }}`: inside the first branch dot is the value of `p`. `{{ range p }} …
    {{ else }} … {{ end }}` over a list (in order) or a map (TPL-2), also as `{{ range $v := p }}` and
    `{{ range $i, $v := p }}` / `{{ range $k, $v := p }}`; dot is the element; `else` runs when there is none.
  - *Truth* (for `if`, `with`, `and`, `or`, `not`, `default`): `false`, `0`, nil, the missing value (TPL-3), the
    empty string, an empty list and an empty map are false; everything else, including any non-nil object, is
    true.
  - Built-in functions:
    - `and a b …` returns the first false argument, or the last; `or a b …` the first true argument, or the last.
      Both stop evaluating arguments at the one they return. `not a` returns a boolean.
    - `eq a b …` is true if `a` equals any of the others; `ne`, `lt`, `le`, `gt`, `ge` take two arguments. They
      compare strings, booleans and numbers; comparing values of different kinds (for example a string with a
      number) is an execution error.
    - `len x`: length of a string (bytes), list or map.
    - `index x k1 k2 …`: element `k` of a list (an integer; out of range is an execution error) or the value
      under key `k` of a map, applied in turn. A missing key gives the zero value of the map's value type, whatever
      the TPL-4 options: `""` for maps of strings; for maps of untyped values nil, which prints `<no value>`.
    - `print a …` and `printf format a …` format like Go's `fmt` package; `printf` MUST support `%s`, `%v` (both
      print as TPL-5), `%d`, `%q` (a quoted string, `common.md` C-62) and `%%`. `print` puts a space between
      two operands when neither is a string. `println` is `print` plus a newline.
    - `slice`, `html`, `js`, `urlquery`, `call`: SHOULD.
  - Field and map access are defined by TPL-3 and TPL-7; printing by TPL-5; errors by TPL-6.
- **TPL-2** In `range` over a map, keys are visited in ascending order. `{{ range $k, $v := … }}`, `$` (the data
  root), `{{ else if … }}` and `{{- … -}}` trimming are used by gate templates and MUST work.
- **TPL-3** *Field access on maps and nil.* `.Name` on a map gives the value under key `Name`; a missing key gives
  the *missing value* (TPL-4). Reading a field of a nil reference to an object (for example
  `{{ .PromotionStrategy.Name }}` when the data has no PromotionStrategy, `change-transfer-policy.md` CTP-T2) is an
  execution error; reading a key of a missing map value gives the missing value again, without error. A field
  that does not exist on an object (`.Spec.NoSuchField`) is an execution error.
- **TPL-4** *Options.* A use may pass a list of options (`ArgoCDCommitStatus` and `DependentsSuccessfulCommitStatus`
  pass `spec.url.options`; WebRequest templates pass none). Supported options:
  - `missingkey=default` or `missingkey=invalid`: a missing map key yields "no value", printed as `<no value>`.
  - `missingkey=zero`: a missing map key yields the zero value of the map's value type: `""` for maps of strings.
    For maps of untyped values the zero value is nil, which still prints `<no value>`.
  - `missingkey=error`: a missing map key makes the render fail.
  - Any other option string makes the render fail. (The original implementation crashes the evaluation instead;
    treat it as an evaluation error.)
- **TPL-5** *Printing.* A printed value is formatted like this:

  | Value | Printed as |
  | --- | --- |
  | string | as is |
  | integer | decimal |
  | float | shortest form that reads back the same: `42`, `1.5`; exponent form for very large or small values (`1e+21`) |
  | bool | `true` / `false` |
  | missing value (TPL-3, TPL-4) | `<no value>` |
  | nil reference to an object | `<nil>` |
  | list | `[a b c]` (elements space-separated) |
  | map | `map[k1:v1 k2:v2]`, keys in ascending order |
  | timestamp | `YYYY-MM-DD HH:MM:SS +0000 UTC` (fractional seconds only if non-zero) |
- **TPL-6** If parsing or executing a template fails, the evaluation that uses it fails. The error is
  `failed to parse template: <cause>` or `failed to execute template: <cause>` (`<cause>` is
  implementation-defined); each use says what it puts in front.
- **TPL-7** *Field names.* Objects (Kubernetes objects and their nested structures) are reached by *Go field
  names*: the JSON field name with its first letter upper-cased (`activeBranch` → `ActiveBranch`, `url` → `Url`,
  `sha` → `Sha`), with the exceptions in the table below. Metadata fields are reached directly on the object:
  `.Name`, `.Namespace`, `.Labels`, `.Annotations`, `.UID`, `.Generation` (not `.Metadata.Name`). Absent optional
  values are the zero value: empty string, `false`, 0, empty list or map. An absent optional *object* is either an
  empty object or a nil reference (TPL-3), as in the Go API types. The nil ones are: `spec.pullRequest`,
  `spec.pullRequest.labels` and `status.pullRequest` of ChangeTransferPolicy and of PromotionStrategy (there
  `status.environments[].pullRequest`); every `note` and every `references[].commit` of a commit state
  (`status.active`, `status.proposed`, and the same inside PromotionStrategy and ChangeTransferPolicyHistory
  entries; the history's `pullRequest` too); and in WebRequestCommitStatus `spec.mode.polling`,
  `spec.mode.trigger`, `spec.mode.trigger.response`, every `variables` and `output` block,
  `spec.httpRequest.httpRequestVariables`, `spec.httpRequest.authentication` and each of its method blocks, and
  `status.promotionStrategyContext`. Other absent objects are empty objects. (Templates in the suite and the default templates never read through a
  nil reference; they guard with `with`/`if`.) Timestamps print as TPL-5.

  | JSON name | Field name |
  | --- | --- |
  | `gitRepositoryRef` | `RepositoryReference` |
  | `id` | `ID` |
  | `prCreationTime` | `PRCreationTime` |
  | `prMergeTime` | `PRMergeTime` |
  | `argocdCommitStatus` | `ArgoCDCommitStatus` |
  | `github` | `GitHub` |
  | `gitlab` | `GitLab` |
  | `httpRequest` | `HTTPRequest` |
  | `httpRequestVariables` | `HTTPRequestVariables` |
  | `oauth2` | `OAuth2` |
  | `projectId` | `ProjectID` |
  | `scmSyncedSpecDigest` | `SCMSyncedSpecDigest` |
  | `tls` | `TLS` |
  | `url` in `ArgoCDCommitStatus.spec` and `DependentsSuccessfulCommitStatus.spec` | `URL` |
  | `urlTemplate` in `spec.httpRequest` | `URLTemplate` |

  These keep the plain rule: `url` in `CommitStatus.spec` and in gate status entries (`Url`), and
  `spec.urlTemplate` of WebRequestCommitStatus (`UrlTemplate`). `.Kind` and `.APIVersion` exist on objects but MAY
  be empty.
- **TPL-8** These sub-objects are *inlined*: their fields appear directly on the parent:
  - the common SCM provider fields in `ScmProvider.spec`;
  - the environment status in `DependentsSuccessfulCommitStatus.status.environments[]` (`Phase`, `Description`,
    `Url`, `ReportedSha` directly on the entry).
- **TPL-9** *Function set.* Besides the built-ins of TPL-1, templates have the "generic" function map of the sprig
  library as packaged by `github.com/go-task/slim-sprig/v3`, **minus** `env`, `expandenv` and `getHostByName`,
  **plus** `urlQueryEscape`. As in sprig, the value being transformed is the **last** argument, so
  `{{ .Sha | trunc 7 }}` works. Implementations MUST provide at least these, with these semantics:

  | Function | Result |
  | --- | --- |
  | `trunc n s` | if `n ≥ 0` and `s` is longer than `n` bytes: its first `n` bytes; if `n < 0` and `s` is longer than `−n` bytes: its last `−n` bytes; otherwise `s` |
  | `trimSuffix suffix s`, `trimPrefix prefix s` | `s` without that suffix / prefix (removed once, if present) |
  | `replace old new s` | `s` with every non-overlapping occurrence of `old` replaced by `new`, left to right |
  | `urlQueryEscape s` | `s` query-escaped: bytes `A`–`Z`, `a`–`z`, `0`–`9`, `-`, `_`, `.`, `~` are kept, a space becomes `+`, every other byte of the UTF-8 encoding becomes `%XX` (upper-case hex). Example: `a b/c` → `a+b%2Fc` |
  | `upper s`, `lower s` | case-mapped `s` |
  | `trim s` | `s` without leading and trailing white space |
  | `contains sub s`, `hasPrefix prefix s`, `hasSuffix suffix s` | booleans |
  | `default d v` | `v` if it is true (TPL-1 *Truth*), else `d` |
  | `quote a …` | each argument printed (TPL-5) and quoted (`common.md` C-62), joined by spaces |
  | `join sep list` | the elements printed (TPL-5) and joined by `sep` |
  | `toJson v` | `v` encoded as compact JSON |
  | `list a …`, `dict k1 v1 …` | a list of the arguments; a map with string keys |

  Other sprig generic functions (for example `split`, `b64enc`, `sha256sum`, `now`, `date`, `has`) SHOULD work as
  sprig defines them.
- **TPL-10** *What the suite exercises.* The default pull request templates (`deploy/base/controllerconfiguration.yaml`,
  installed by the suite) use `if`/`else`/`with`/`range`/`end`, `$x :=`, `$x =`, `$`, trimming, `and`, `or`,
  `not`, `eq`, `index` on a list, `trunc`, `trimSuffix` and `replace`. The suite's gate templates use, in
  addition, `else if`, `range $key, $value :=` over a map of strings, `printf` with `%s`, `urlQueryEscape`,
  `index` on a map of strings, `eq` on strings, and the option `missingkey=zero`. The suite's own pull request
  templates use field chains, `trunc` and `if` on `.PromotionStrategy`, and it checks that a pull request template
  that does not parse fails as TPL-6 says. The rest of TPL-1 to TPL-9 is required all the same.

---

## Part 4: Expression language

Used by `WebRequestCommitStatus` (`spec.success.when.*`, `spec.mode.trigger.*`,
`spec.httpRequest.httpRequestVariables.expression`), `GitCommitStatus.spec.expression`, and the pull request label
expression of `change-transfer-policy.md` (CTP-L1). Each use defines its environment and result type.

The language is expr-lang `expr` v1.17. Implementations MUST implement the subset below with these semantics, and
SHOULD implement the rest of the language and its built-in functions.

### Syntax

- **EXPR-1** Literals: integers (`42`, `1_000`, `0x1F`), floats (`1.5`, `1e3`), strings in `"…"` or `'…'` (with
  `\n \t \" \\ \uXXXX` escapes) or `` `raw` ``, `true`, `false`, `nil`, lists `[a, b]`, maps `{a: 1, "b-c": 2}`
  (keys are identifiers or strings). Trailing commas and newlines inside literals are allowed.
- **EXPR-2** Operators, from lowest to highest precedence:

  | Precedence | Operators | Notes |
  | --- | --- | --- |
  | lowest | `cond ? a : b`, `let x = v; body` | ternary and binding |
  | | `\|` | pipe: `a \| f(b)` means `f(a, b)` |
  | | `or`, `\|\|` | |
  | | `and`, `&&` | |
  | | `==` `!=` `<` `>` `<=` `>=` `in` `not in` `matches` `contains` `startsWith` `endsWith` | non-associative in practice |
  | | `..` | integer range, inclusive |
  | | `+` `-` | |
  | | unary `not` `!` | its operand extends over higher-precedence operators: `!a * b` is `!(a * b)` |
  | | `*` `/` `%` | |
  | | unary `-` `+` | |
  | | `**` `^` | power, right-associative |
  | highest | `??` | nil-coalescing (binds tighter than every other binary operator) |

  Postfix forms bind tightest of all: member access `a.b`, optional member access `a?.b`, index `a[i]`,
  `a?.[i]`, slice `a[i:j]` (either bound may be left out: `a[:50]`, `a[2:]`), calls `f(x)`, and method calls on
  values that have methods (`now().Unix()`, EXPR-17).
- **EXPR-3** Predicates: `{ … }` is a closure for the collection functions. Inside it `#` is the current element and
  `.Field` is shorthand for `#.Field`. The collection functions also accept a bare predicate expression as the
  second argument (`find(list, .Branch == "x")`).

### Semantics

- **EXPR-10** *Member access* `a.b` and `a["b"]`:
  - map: the value under key `b`; a missing key gives the zero value of the map's value type (nil for maps of
    untyped values, `""` for maps of strings, nil for maps of lists).
  - structured object (field names of CTP-T2 and TPL-7): the field `b`. An unknown field is an error (a compile error when the
    environment is typed, EXPR-21; a run-time error otherwise).
  - nil (including a nil reference to an object): **run-time error** (`cannot fetch b from <nil>`).
  - `a?.b` gives nil instead of the error when `a` is nil.
- **EXPR-11** `a ?? b` gives `b` if `a` evaluates to nil, else `a`. It does not catch errors: `Response.X ?? 1`
  still fails when `Response` is nil.
- **EXPR-12** An identifier that is not in the environment evaluates to nil (untyped environments) or is a compile
  error (typed environments, EXPR-21).
- **EXPR-13** Numbers: integers and floats mix freely. `+ - * %` on two integers give an integer, otherwise a float;
  `/` always gives a float (`7 / 2` is `3.5`). `==` compares numbers by value across kinds (`42 == 42.0`).
  Numbers that came from JSON are floats.
- **EXPR-14** `==` and `!=` between values of different non-numeric types give false/true without error. Ordering
  operators (`<` etc.) between incompatible types are a run-time error. `+` on two strings concatenates; `+` between
  a string and a number is an error.
- **EXPR-15** `and`/`or` short-circuit. `!`/`not` need a bool.
- **EXPR-16** `in`: element of a list, or key of a map. `contains`, `startsWith`, `endsWith`: string tests.
  `matches`: the right side is a regular expression (RE2 syntax) searched in the left side.
- **EXPR-17** Built-in functions that MUST work: `len`, `string`, `int` (also parses a string), `float` (also parses
  a string), `trim`, `upper`, `lower`, `split`, `join`, `replace`, `hasPrefix`, `hasSuffix`, `find`, `findIndex`,
  `filter`, `map`, `all`, `any`, `none`, `one`, `count`, `sum`, `first`, `last`, `keys`, `values`, `flatten`,
  `toJSON`, `fromJSON`, `now()`, `duration`, `date`, `abs`, `max`, `min`. `now()` returns the current time; on a
  time value, `.Unix()` returns seconds since the epoch as an integer. The collection functions take a list and a
  predicate (EXPR-3): `find` returns the first element for which it is true, or nil; `findIndex` its index, or
  −1; `filter` the list of such elements; `map` the list of the predicate's results; `all` is true for an empty
  list, `any` false; `count` the number of true results. `flatten(list)` replaces each element that is a list by
  its elements, recursively (`flatten([['a'], ['b', ['c']]])` is `['a', 'b', 'c']`). `len` of a string counts
  Unicode characters.
- **EXPR-18** A compile error or a run-time error is an *expression error*. Each use says what happens then; usually
  the evaluation of the gate fails.
- **EXPR-19** *Indexing.* `a[i]` on a list: `i` must be an integer; a negative `i` counts from the end (`a[-1]` is
  the last element); an index out of range (for example `[0]` on an empty list) is a **run-time error**, in typed
  environments too. `a[i:j]` on a list or string gives the elements (for a string: the bytes, as a string) from `i`
  up to but not including `j`; `i` defaults to 0 and `j` to the length, negative bounds count from the end, and
  bounds are then clamped to `0 … length` (with `i ≤ j`), so slicing never fails. `a["k"]` on a map is member
  access (EXPR-10).

### Environment

- **EXPR-20** The environment is a map from variable names to values. Kubernetes objects in it are structured objects
  with the field names of CTP-T2 and TPL-7; nested maps that came from JSON (HTTP bodies, stored outputs) are maps
  whose keys are the JSON keys as written. Maps returned by expressions keep their keys as written.
- **EXPR-21** *Typed environment.* When a use says the environment is typed, the expression is checked against the
  declared types when it is compiled: unknown variables and unknown fields are compile errors, and the result must
  have the declared type.
- **EXPR-22** Implementations MAY cache compiled expressions keyed by the expression text.
- **EXPR-23** *What the suite exercises.* Literals of every kind in EXPR-1 (including multi-line map literals and
  maps with quoted keys), `? :`, `let … ;` (also several in a row, inside a predicate), `??`, `&&`, `||`, `!`,
  `==`, `!=`, `<`, `>=`, `startsWith`, member access on maps and objects, `a[0]`, `a["k"]`, `a[:50]`, predicates
  with `#` and `.Field`, and the functions `find`, `map`, `all`, `any`, `flatten`, `len`, `string`, `int` (of a
  string), `float` and `now().Unix()`. It checks that `Commit.Invalid..Field` and `Status.Invalid..Field` are
  compile errors and that `Status.Proposed.CommitStatuses[0].Phase` on an empty list is a run-time error. The
  rest of EXPR-1 to EXPR-22 is required all the same.
