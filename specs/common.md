# Common rules

These rules apply to every GitOps Promoter controller. Feature specs refer to them by ID.

API group and version for every promoter resource: `promoter.argoproj.io/v1alpha1`. The schemas are in
`specs/crds/`.

## Process contract

- **C-1** The program is started with the environment variable `KUBECONFIG` set to the path of a kubeconfig
  file. It MUST connect to the cluster through that file's current context. The file may authenticate with a
  client certificate, a bearer token, or both.
- **C-2** The *controller namespace* is the namespace set in the kubeconfig's current context. The program MUST
  read it from there. If the context sets no namespace, the program MUST exit with a non-zero status.
- **C-3** The program MUST keep running until it receives `SIGTERM` or `SIGINT`, or until rule C-28 makes it
  stop. After the signal it MUST exit within 15 seconds. Errors that happen while it handles resources (API
  errors, missing objects, bad input) MUST NOT stop the process. It records them as described in the feature
  spec, retries, and goes on serving other objects.
- **C-4** The program MUST NOT need a fixed network port other than the webhook receiver's (rule C-7). Metrics
  and health endpoints are optional, and if present they MUST be off by default or bind to a free port.
- **C-5** The program MAY log anything to stdout or stderr. Log text is not checked.
- **C-6** The program watches objects in all namespaces, not only the controller namespace, unless
  `spec.scope` is `Namespace` (rule C-14).
- **C-7** *Webhook receiver address.* The program MUST serve the HTTP webhook receiver (`webhook-receiver.md`)
  on the address in the environment variable `PROMOTER_WEBHOOK_RECEIVER_ADDR` (`host:port`, for example
  `127.0.0.1:41000`; `:port` means all interfaces). If the variable is unset or empty it MUST use `:3333`. The
  receiver is plain HTTP.
- **C-8** *Trusted CAs.* If `SSL_CERT_FILE` is set, the program MUST trust the certificates in that PEM file
  for every outgoing HTTPS connection it makes itself: SCM APIs, web requests of WebRequestCommitStatus, and so
  on (it MAY also trust the system roots; the original trusts only the file). If the file cannot be read, or holds
  no certificate, the program MUST exit with a non-zero status at start-up. Git traffic follows `git.md` (GIT-2):
  `GIT_SSL_CAINFO`, and the proxy variables passed on to `git`. The suite sets both CA variables to the same file.
- **C-9** *Start-up.* Before it starts serving, the program reads the ControllerConfiguration (rules C-10, C-13).
  If that object cannot be read (missing, or the API server unreachable for 15 seconds), the program MUST exit
  with a non-zero status. It MUST read `spec.instanceID` before the webhook receiver accepts its first connection
  (the suite treats an open receiver port as "start-up is done"). The receiver and every controller MUST be
  working within 2 minutes of the start. Several copies of the program may run against the same cluster at the
  same time with different controller namespaces; the program MUST NOT need a lock or lease to work.

## Controller configuration

- **C-10** Settings live in a `ControllerConfiguration` (CC) object named `promoter-controller-configuration` in
  the controller namespace. It exists before the program starts. ControllerConfigurations with any other name,
  or in any other namespace, MUST be ignored.
- **C-11** Apart from the start-up settings of rule C-13, the program MUST use the *current* values of this
  object. A change to such a setting MUST take effect no later than the next re-evaluation that the setting
  affects; a restart MUST NOT be needed. Reading the object again for each evaluation is acceptable, and so is
  watching it. The live settings are every `spec.<section>.workQueue.requeueDuration`,
  `spec.pullRequest.template`, `spec.webRequestCommitStatus.namespaceMetadata` and, for resolving a
  ClusterScmProvider (rule C-81), `spec.clusterScmProvider.mode`.
- **C-12** Durations in this object, and in every promoter resource, are strings in the duration format below
  (rule C-60).
- **C-13** *Start-up settings.* These are read once at start-up. Later changes MAY be ignored until the
  program is restarted (the original ignores them), except `spec.instanceID`, whose change stops the program
  (rule C-28).

  | Field | Effect |
  | --- | --- |
  | `spec.instanceID` | the instance ID (rule C-20) |
  | `spec.scope` | rule C-14 |
  | `spec.clusterScmProvider.mode` | `Disabled` at start-up: the ClusterScmProvider controller does not run (`scm-provider.md`) |
  | `spec.argocdCommitStatus.watchLocalApplications` | rule C-72 |
  | `spec.<section>.workQueue.rateLimiter` | rule C-15 |
  | `spec.<section>.workQueue.maxConcurrentReconciles` | the most evaluations of that kind that may run at once; MAY be ignored, but evaluations of one object MUST NOT overlap |

- **C-14** *Scope.* `spec.scope` is `Cluster` (the CRD default) or `Namespace`. With `Namespace` the program
  MUST act only on namespaced objects in the controller namespace: namespaced objects elsewhere are treated as if
  they did not exist, as in rule C-21. Cluster-scoped kinds (ClusterScmProvider, Namespace) are not affected.
- **C-15** *Retry back-off.* For each kind in the table below, a failed evaluation (rule C-35) is retried after
  the delay `L(n)` given by that section's `workQueue.rateLimiter`, where `n` is the number of consecutive failed
  evaluations of that object so far (1 for the first failure). A successful evaluation resets `n`. The retry
  MUST start no later than `L(n)` plus 1 second, and SHOULD NOT start more than 1 second before `L(n)`. The suite
  relies on this: in some runs it sets every `slowDelay` to `5s` and expects retries at that pace. Evaluations
  triggered for other reasons (a watched change, a webhook, the periodic re-evaluation) are not held back by the
  pending retry.

  | Rate limiter | `L(n)` |
  | --- | --- |
  | `fastSlow` | `fastDelay` while `n ≤ maxFastAttempts`, then `slowDelay` |
  | `exponentialFailure` | `baseDelay × 2^(n−1)`, at most `maxDelay` |
  | `bucket` | a token bucket shared by every object of that kind: `bucket` tokens, refilled at `qps` per second; `L(n)` is the wait for the next token (0 while tokens remain) |
  | `maxOf` | the largest `L(n)` of the listed limiters |

  | Section | Kind evaluated |
  | --- | --- |
  | `promotionStrategy` | PromotionStrategy |
  | `changeTransferPolicy` | ChangeTransferPolicy |
  | `changeTransferPolicyHistory` | ChangeTransferPolicyHistory |
  | `pullRequest` | PullRequest |
  | `commitStatus` | CommitStatus |
  | `argocdCommitStatus` | ArgoCDCommitStatus |
  | `dependentsSuccessfulCommitStatus` | DependentsSuccessfulCommitStatus |
  | `gitCommitStatus` | GitCommitStatus |
  | `restoreActiveCommit` | RestoreActiveCommit |
  | `scheduledCommitStatus` | ScheduledCommitStatus |
  | `timedCommitStatus` | TimedCommitStatus |
  | `webRequestCommitStatus` | WebRequestCommitStatus |

  Kinds with no section (ControllerConfiguration, ScmProvider, ClusterScmProvider, GitRepository) use rule
  C-35's bounds.
- **C-16** `spec.metrics` configures metrics only. An implementation without metrics MAY ignore it.
- **C-17** If the ControllerConfiguration cannot be read while the program runs (for example it was deleted),
  every evaluation that needs a live setting fails (rule C-31) with an error description that contains
  `failed to get global promotion configuration`. The process MUST keep running.

## Instance-ID partitioning

Several controller instances can share one cluster. Each one manages only its own share of the objects, chosen
by the label `promoter.argoproj.io/instance-id`.

- **C-20** At start-up the program reads `spec.instanceID` from the ControllerConfiguration (rule C-10). This
  is the *instance ID* for the life of the process. It may be absent, meaning there is no instance ID.
- **C-21** With no instance ID, the program MUST act only on promoter objects that do **not** carry the label
  `promoter.argoproj.io/instance-id`. Objects with that label, whatever its value, MUST be treated as if they
  did not exist: never evaluated, never written, never used as input.
- **C-22** With instance ID `<id>`, the program MUST act only on promoter objects whose label
  `promoter.argoproj.io/instance-id` equals `<id>`. All others MUST be treated as if they did not exist.
- **C-23** Rules C-21 and C-22 do not apply to the ControllerConfiguration. It is always read.
- **C-24** With an instance ID, every promoter object the program creates or updates MUST carry the label
  `promoter.argoproj.io/instance-id: <id>`. With no instance ID it MUST NOT add that label.
- **C-25** Each time it evaluates a resource of any kind other than ControllerConfiguration, the program MUST
  check that the ControllerConfiguration's current `spec.instanceID` is still the start-up value (two absent
  values count as equal). If not, the evaluation fails with an error (rule C-31) and changes nothing else. The
  error description MUST contain the current value, and SHOULD be
  `controller instance ID is not stable: ControllerConfiguration.spec.instanceID drifted since startup (cached <start-up value>, live <current value>)`,
  with `<unset>` for an absent value. The process then stops as rule C-28 says; this rule covers the
  evaluations that run before it does.
- **C-26** *Adoption.* Child objects the program writes are found by name (each feature spec gives the names).
  If such an object exists but rules C-21/C-22 hide it (for example it carries no label, or another instance's
  label), the program does not see it, writes it as if new, and so takes it over: the write sets the label of
  rule C-24 (or removes it) and the spec fields the feature spec says. The program MUST NOT delete or otherwise
  change objects outside its partition. (The suite migrates an install from no instance ID to `wave-0` this
  way: it labels only the top objects and expects the children to follow.)
- **C-27** Rules C-21 and C-22 also apply to Secrets the program reads (SCM credentials, kubeconfig Secrets of
  rule C-70) and to out-of-tree gate objects named by `orderCommitStatusRef`. They do not apply to Namespaces,
  Argo CD Applications or the ControllerConfiguration.
- **C-28** *Shutdown on drift.* *Drift* is when the ControllerConfiguration of rule C-10 exists and its
  `spec.instanceID` differs from the start-up value. Absent equals absent; absent differs from any value; values
  are compared as exact strings. When the program sees drift (on its own start-up or after any change to that
  object), it MUST stop serving and exit within 30 seconds. It SHOULD first write the ControllerConfiguration's
  status (`controller-configuration.md`), and SHOULD exit with status `0`. It MUST NOT exit because of any other
  change: a change that keeps the value (including a patch that sets the same value), a change to another field,
  the object being deleted, or ControllerConfigurations with another name or namespace.

## The Ready condition

Every promoter resource the program evaluates reports its state in `status.conditions`, a list of standard
Kubernetes conditions (`type`, `status`, `reason`, `message`, `observedGeneration`, `lastTransitionTime`).

- **C-30** After each evaluation the program MUST write the resource's status (through the `status`
  subresource), including exactly one condition of type `Ready`, with `observedGeneration` equal to the
  `metadata.generation` it evaluated. It MUST also set `status.observedGeneration` to that generation, and set
  `status.instanceID` to the instance ID (rule C-20), or leave it out when there is none.
- **C-31** If the evaluation failed: `status: "False"`, `reason: ReconciliationError`, `message:
  "Reconciliation failed: <error description>"`. The error description SHOULD name the object that caused it. The
  feature spec may require it to.
- **C-32** If the evaluation succeeded and the feature spec has a *child readiness* rule, that rule decides
  (rule C-33). Otherwise: `status: "True"`, `reason: ReconciliationSuccess`, `message: "Reconciliation successful"`.
- **C-33** *Child readiness.* Take the child objects named by the feature spec, sorted by `metadata.name`
  (byte order). The first child that matches one of these cases decides; if none matches, rule C-32's success
  values apply:
  1. The child has no `Ready` condition: `status: "Unknown"`, `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" Ready condition is missing"`.
  2. The child's `Ready` condition has an `observedGeneration` other than the child's `metadata.generation`:
     `status: "Unknown"`, `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" Ready condition is not up to date"`.
  3. The child's `Ready` status is not `"True"`: the child's status (`"False"` or `"Unknown"`),
     `reason: <not-ready reason>`,
     `message: "<Kind> \"<child name>\" is not Ready because \"<child reason>\": <child message>"`.

  The feature spec gives `<not-ready reason>` and the child kind.
- **C-34** `lastTransitionTime`: if the previous `Ready` condition had the same `status`, keep its
  `lastTransitionTime`. Otherwise use the current time.
- **C-35** A failed evaluation (rule C-31) MUST be retried. For the kinds in rule C-15's table the back-off is
  the configured one. For the other kinds it is of the implementer's choice, starting at no more than 1 second
  and growing to no more than 5 minutes.
- **C-36** Conditions of other types already in `status.conditions` SHOULD be kept.
- **C-37** *Rejected status write.* If the API server rejects the full status write of rule C-30 for a reason
  other than "not found" (for example a CEL rule in the CRD), the program MUST write only the `Ready` condition
  instead, leaving every other status field, including `status.observedGeneration`, as stored. That condition has
  `status: "False"`, `reason: ReconciliationError`, and the message `Reconciliation failed: <error description>`
  if the evaluation failed, else `Reconciliation succeeded but failed to apply status: <api error>`. The
  evaluation then counts as failed (rules C-35, C-15). If the object no longer exists, no status is written.
- **C-38** A status write that would change nothing SHOULD leave the object unchanged (same
  `metadata.resourceVersion`).

## Events

- **C-40** Events are standard Kubernetes Events (core `v1` Events or `events.k8s.io/v1` Events; either is
  fine, but the suite reads core `v1` Events, which the API server also serves for `events.k8s.io/v1` ones).
  Each one names the resource it is about as its involved/regarding object and has a `type` (`Normal` or
  `Warning`), a `reason` and a `message` (called `note` in `events.k8s.io/v1`).
- **C-41** Events are best-effort. An implementation MAY fold repeated Events with the same reason about the
  same object into one (a count or series). It MUST NOT emit an Event that the rules do not call for.
- **C-42** *Ready transition Event.* After writing the status (rules C-30, C-37), if the stored `Ready`
  condition's `status` or `reason` differs from the previous `Ready` condition (or there was none), emit an Event
  with `reason` = the new condition's reason and `message` = the new condition's message. Its `type` is `Warning`
  if the new status is `"False"`, otherwise `Normal`. No Event when no status was written. An implementation MAY
  skip the Event when the failure was an API write conflict (the original does).
- **C-43** *Deletion blocked.* When rule C-55 keeps an object, emit a `Warning` Event on it with reason
  `DeletionBlocked` and the message of rule C-55.
- **C-44** *Gate phase change.* The `CommitStatusPhaseChanged` Event of the gate controllers is defined in
  `commit-status.md` (GATE-20).

## Names and labels

- **C-50** *Safe unique name* `SafeName(s)`, used for names of objects the program creates. It always gives a
  valid DNS-1123 subdomain of at most 253 characters, and different inputs almost never collide:
  1. `stem` = `s` with every maximal run of characters outside `[a-zA-Z0-9]` replaced by one `-`, then
     lower-cased.
  2. `hash` = the 32-bit FNV-1a hash of the UTF-8 bytes of `stem`, written in lower-case hexadecimal with no
     leading zeros and no prefix (`0` if the hash is zero).
  3. `budget` = 253 − len(`hash`) − 1.
  4. Strip leading and trailing `-` from `stem`. If that leaves it empty, `stem` = `x`.
  5. Keep the first `budget` characters of `stem` (it is ASCII by now), then strip trailing `-`. If that leaves
     it empty, `stem` = `x`.
  6. Result: `stem + "-" + hash`.

  Examples (note that the hash is taken before step 4 strips the dashes):

  | Input | SafeName(input) |
  | --- | --- |
  | `a` | `a-e40c292c` |
  | `my-tcs-environment/development-timed` | `my-tcs-environment-development-timed-5e50204a` |
  | `--Hello World!!` | `hello-world-d01d498` |
  | `abcdefghij` × 30, then `/x` | the first 244 characters of the stem, then `-e355a22c` (253 characters) |

  FNV-1a 32-bit: start at 2166136261; for each byte, XOR it in, then multiply by 16777619 modulo 2^32.
- **C-51** *Safe label value* `SafeLabel(s)`, used for label values derived from names: replace every maximal run
  of characters outside `[a-zA-Z0-9]` with one `-` (case is kept); if the result is longer than 63 characters,
  keep only its **last** 63; then strip leading and trailing `-`. The empty string stays empty.
  Examples: `environment/development` → `environment-development`; `--Hello World!!` → `Hello-World`;
  `prefix/` + `abcdefghij` × 7 + `/env` → `bcdefghij` + `abcdefghij` × 5 + `-env`.
- **C-52** *Label keys.* All under the prefix `promoter.argoproj.io/`. Feature specs say which objects carry
  which; values derived from names use `SafeLabel` (rule C-51).

  | Key | Value |
  | --- | --- |
  | `instance-id` | the instance ID (rule C-24) |
  | `promotion-strategy` | `SafeLabel(<PromotionStrategy name>)` |
  | `change-transfer-policy` | `SafeLabel(<ChangeTransferPolicy name>)` |
  | `environment` | `SafeLabel(<environment branch>)` |
  | `commit-status` | the gate's commit status key (`commit-status.md` GATE-3) |
  | `<stem>-commit-status` | `SafeLabel(<gate name>)` (`commit-status.md` GATE-1) |
  | `webrequestcommitstatus-access` | see `web-request-commit-status.md` |

- **C-53** *Gate CommitStatuses.* The CommitStatus objects that gate controllers write (names, labels, owner
  reference, spec, orphan clean-up) follow `commit-status.md` (GATE-1 to GATE-11).
- **C-54** *Finalizers* the program adds, and the specs that own them:

  | Finalizer | On | Spec |
  | --- | --- | --- |
  | `scmprovider.promoter.argoproj.io/finalizer` | ScmProvider | `scm-provider.md` |
  | `clusterscmprovider.promoter.argoproj.io/finalizer` | ClusterScmProvider | `scm-provider.md` |
  | `scmprovider.promoter.argoproj.io/secret-finalizer` | Secret | `scm-provider.md` |
  | `clusterscmprovider.promoter.argoproj.io/secret-finalizer` | Secret | `scm-provider.md` |
  | `gitrepository.promoter.argoproj.io/finalizer` | GitRepository | `git-repository.md` |
  | `pullrequest.promoter.argoproj.io/finalizer` | PullRequest | `pull-request.md` |
  | `changetransferpolicy.promoter.argoproj.io/finalizer` | ChangeTransferPolicy | `change-transfer-policy.md` |
  | `changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer` | PullRequest | `change-transfer-policy.md` |
  | `restoreactivecommit.promoter.argoproj.io/finalizer` | RestoreActiveCommit | `restore-active-commit.md` (RAC-2, RAC-3) |

  The program MUST NOT remove finalizers it does not own.
- **C-55** *Deletion with dependents.* Some kinds (ScmProvider, ClusterScmProvider, GitRepository) have a
  finalizer that keeps the object while *dependents* reference it; the feature spec defines the dependents.
  Terminating dependents (with `metadata.deletionTimestamp`) still count. While the object is being deleted:
  - with no dependents, the program does its cleanup (feature spec), then removes its finalizer, so the API
    server deletes the object;
  - otherwise it keeps the finalizer, emits rule C-43's Event, and the evaluation fails (rule C-31) with the
    description `<Kind> <namespace>/<name> still has dependent resource: <first>` for one dependent, or
    `<Kind> <namespace>/<name> still has dependent resource <first> and <count−1> more` for several, where
    `<first>` is the first of the dependents' names (as the feature spec writes them) in byte order. For a
    cluster-scoped object the prefix is `<Kind> <name>`. Dependents hidden by rules C-14, C-21 and C-22 do not
    count.

  The program MUST re-evaluate the object, and remove the finalizer, within 10 seconds of the last dependent
  disappearing from the API server.
- **C-56** *Field managers.* When the program writes with server-side apply, the field manager SHOULD be
  `promoter.argoproj.io/<kind in lower case>-controller` (for example
  `promoter.argoproj.io/pullrequest-controller`), and `…-controller-fallback` for rule C-37's write. Field
  managers are not checked by the suite.

## Durations

- **C-60** Durations are strings made of one or more `<number><unit>` parts with no separators, for example
  `10s`, `1h30m`, `1.5h`, `500ms`, `2h45m30.5s`. Units: `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`. A number may
  have a decimal fraction. A leading `-` makes the duration negative. `0` alone means zero. The program MUST
  accept every such string.
- **C-61** When the program writes a duration, or puts one in a message, it MUST use the *canonical form*:
  - zero is `0s`;
  - under one second: one number with a unit of `ns`, `µs` or `ms` (the largest unit that keeps the number at
    least 1), with a decimal fraction if needed, trailing zeros removed (for example `1.5ms`, `250µs`);
  - otherwise `[<h>h][<m>m]<s>s`, where `<h>` is whole hours (left out when zero), `<m>` whole minutes 0–59
    (left out only when the hours are also left out and the minutes are zero), and `<s>` seconds 0–59 with
    up to nine decimal places, trailing zeros removed and the decimal point removed if nothing follows it;
  - a negative duration has a leading `-`.

  Examples: `1h0m0s`, `24h0m0s`, `1h30m0s`, `2m5s`, `10s`, `1.5s`, `59m59.25s`, `0s`.

## Quoted strings

- **C-62** Where a message shows `"<x>"` and the spec calls it a *quoted* (or *Go-quoted*) string, `<x>` is
  written as a double-quoted string literal: `"` becomes `\"`, `\` becomes `\\`, the control characters
  U+0007–U+000D become `\a \b \t \n \v \f \r`, other non-printable characters become `\xNN` (below U+0080) or
  `\uNNNN` / `\UNNNNNNNN`, and every other character (including non-ASCII letters) is kept as is. Names allowed
  by the CRDs (branches, object names, keys) contain none of the escaped characters, so in practice the result is
  `<x>` between double quotes.

- **C-64** Where a spec says a value is written as a *JSON string literal*, it is written between double quotes
  with these escapes and no others: `"` becomes `\"`, `\` becomes `\\`, U+0008, U+0009, U+000A, U+000C and
  U+000D become `\b \t \n \f \r`, the other characters below U+0020 become `\u00XX` (lower-case hex), `<`, `>`
  and `&` become `\u003c \u003e \u0026`, U+2028 and U+2029 become `\u2028 \u2029`, and every other character
  (including non-ASCII letters) is kept as is. (This is the output of Go's `encoding/json` with its default HTML
  escaping.) A reader of such a value MUST accept any valid JSON string literal.

## Reading JSON

- **C-63** Where a spec lists the fields the program reads from a JSON object (the hydrator metadata file and
  notes in `git.md`, commit trailers, SCM API responses, webhook payloads), a key matches a field name
  *case-insensitively*: `drySHA`, `DrySha` and `drysha` all set `drySha`. When several keys of one object match
  the same field, the last of them in the object wins. Keys that match no field are ignored. This does not apply
  where a JSON object is handed on as data with its keys as written (for example a web request's response body
  given to an expression, `web-request-commit-status.md`).

  Writers of the hydrator metadata file use `drySHA` as well as `drySha`; both MUST be read.

## Remote clusters

ArgoCDCommitStatus (`argocd-commit-status.md`) reads Argo CD Applications from other clusters. This section is
the one definition of how clusters are found; `argocd-commit-status.md` ACS-1 to ACS-3 refer to it.

- **C-70** A *kubeconfig Secret* is a Secret in the controller namespace with the label
  `sigs.k8s.io/multicluster-runtime-kubeconfig: "true"` and a non-empty data key `kubeconfig` holding a
  kubeconfig file. Rule C-27 applies to it. The *cluster name* is the Secret's `metadata.name`. Secrets without
  the label or key are ignored.
- **C-71** For each kubeconfig Secret the program connects to that cluster through the kubeconfig's current
  context, within 30 seconds of the Secret appearing. When the `kubeconfig` value changes, it reconnects with the
  new one. When the Secret is deleted, starts terminating, or loses the label, the cluster is dropped. A cluster that cannot be reached does not stop
  the program or the other clusters.
- **C-72** In each remote cluster the program reads `argoproj.io/v1alpha1` Applications in all namespaces,
  whatever their labels. In the program's own cluster (cluster name: the empty string) it reads them too, but
  only if `spec.argocdCommitStatus.watchLocalApplications` was `true` at start-up and the Application CRD was
  installed at start-up. Changes to Applications MUST trigger the evaluations `argocd-commit-status.md` names.

## SCM provider resolution

Controllers that talk to an SCM (pull requests, commit status reporting, git access) find the provider and its
credentials for an object `O` in namespace `N` the same way.

- **C-80** Read the GitRepository named by `O`'s `gitRepositoryRef.name` in `N`. Then read the provider named by
  the GitRepository's `spec.scmProviderRef`: `kind` is `ScmProvider` (the CRD default; a ScmProvider in `N`) or
  `ClusterScmProvider`. Then read the Secret named by the provider's `spec.secretRef.name`: in `N` for a
  ScmProvider, in the controller namespace for a ClusterScmProvider. Objects hidden by rules C-14, C-21, C-22
  and C-27 count as missing.
- **C-81** A ClusterScmProvider may be used only while the *current* `spec.clusterScmProvider.mode` is not
  `Disabled`.
- **C-82** Resolution fails with these error descriptions. `<api error>` is the API server's error text for the
  read, which names the object (for example `secrets "my-secret" not found`). `<Kind>` is `ScmProvider` or
  `ClusterScmProvider`.

  | Cause | Error description |
  | --- | --- |
  | GitRepository missing or unreadable | `failed to get GitRepository: <api error>` |
  | ScmProvider missing or unreadable | `failed to get ScmProvider: <api error>` |
  | ClusterScmProvider missing or unreadable | `failed to get ClusterScmProvider: <api error>` |
  | ClusterScmProvider referenced but disabled (C-81) | `GitRepository "<repo>" references ClusterScmProvider "<name>", but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)` |
  | `scmProviderRef.kind` is something else | `unsupported ScmProvider kind: <kind>` |
  | The GitRepository's provider block (`spec.github`, `spec.gitlab`, …) is not the one the provider has | `wrong ScmProvider configured for Repository` |
  | Provider has no `spec.secretRef` (and is not Azure DevOps with workload identity) | `<Kind> "<name>" has no secretRef` |
  | Secret missing | `secret from <Kind> not found: <api error>` |
  | Secret unreadable for another reason | `failed to get Secret from <Kind>: <api error>` |

  The feature spec says what prefix the evaluation error puts in front.
- **C-83** A ClusterScmProvider with `spec.azureDevOps.workloadIdentity` has no Secret; resolution succeeds with
  empty credentials. Which Secret keys each provider type needs, and the errors when they are missing, are in
  `scm.md` (SCM-5, SCM-6) and `git.md` (GIT-5, GIT-7).
- **C-84** The program MUST NOT change Secrets except their `metadata.finalizers` (`scm-provider.md`). It MUST
  NOT create or delete Secrets.

## Permissions

- **C-85** The program MUST work with the Kubernetes permissions of `deploy/base/role.yaml`, granted
  cluster-wide to its identity, and MUST NOT need others. Those are: `get`, `list`, `watch`, `create`, `update`,
  `patch` and `delete` on the `promoter.argoproj.io` resources; `get`, `update` and `patch` on their `status` and
  `finalizers` subresources; `get`, `list`, `watch`, `update` and `patch` on Secrets; `get`, `list` and `watch` on
  Namespaces and on `argoproj.io` Applications; `create`, `update` and `patch` on Events (core and
  `events.k8s.io`). The suite starts the program with exactly these permissions, through a service account token
  (`conformance/with-role.sh`).

## Notes on the original

- In the original, other controllers keep evaluating for the short time between the drift and the exit of rule
  C-28, so resources may briefly show rule C-25's error in their `Ready` condition. The suite does not rely on
  this.
- The original's ScmProvider, ClusterScmProvider, GitRepository and ControllerConfiguration controllers use a
  per-object exponential back-off from 5 milliseconds up to 1000 seconds combined with a shared bucket of 100
  tokens at 10 per second. Rule C-35's bounds are stricter on purpose.
- With `spec.argocdCommitStatus.watchLocalApplications: true` and no Application CRD installed, the original
  exits at start-up (`no matches for kind "Application" in version "argoproj.io/v1alpha1"`). Rules C-72 and C-9
  require it to start and read no Applications from its own cluster instead; the suite checks this, and the
  original fails that scenario.
