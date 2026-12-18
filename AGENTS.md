# AGENTS.md

Instructions for AI coding agents (and humans) working in this repository. `CLAUDE.md` links here.

## What this repository is

GitOps Promoter defined by specification. `specs/` is the source of truth, `conformance/` checks a program
against it from the outside, and `implementations/<lang>/` are independent programs that satisfy it. See
`README.md` for the layout and `specs/README.md` for how the specs are written.

The order of authority is: `specs/` (with `specs/crds/`) > `conformance/` > `implementations/`. If the suite
and a spec disagree, the suite has a bug or the spec is unclear: fix the one that is wrong, never an
implementation alone to match the other.

## Ground rules

- **Spec first.** A behaviour change starts in `specs/*.md`, then the suite (`conformance/controllers/`), then
  every implementation. Do not change an implementation's observable behaviour without a spec rule that requires
  it. Internal refactors that keep the suite green need no spec change.
- **Rule IDs are permanent.** A rule is a list item that starts with its bold ID: `- **CTP-12** ...`. New rules
  get new IDs (the next free number with the file's prefix). Never renumber or reuse an ID; to remove a rule,
  delete it and its citations. Cite rules by ID in code comments next to the code that implements them, and in
  test names or comments.
- **Spec style.** RFC 2119 keywords. Describe only what can be observed from outside the process (Kubernetes
  objects and Events, git and SCM traffic, webhook answers, process start-up and exit). Strings in `code` font are
  exact. Say what happens on errors, with the exact message. Prefer a table or a numbered procedure to prose.
  Keep each rule in one file and cite it elsewhere.
- **Implementations stay independent.** Each implementation is written from `specs/` and `specs/crds/`. When you
  implement or fix behaviour in one implementation, work from the spec: do not read or port code from another
  implementation or from the original project (argoproj-labs/gitops-promoter), and do not read the suite's test
  code to work out what to build. If the spec is not enough to decide, the spec is the bug: fix the spec, then
  implement from it. This is what makes "two implementations pass" evidence that the spec is complete.
  Exception: build, packaging and CI files may be shared freely.
- **Record decisions.** Where a spec leaves a choice open, implement a reasonable choice and add it to that
  implementation's `DESIGN.md` (spec file, rule ID, choice). When the spec is later made precise, remove the entry.
- **Suite changes keep logic and loosen only form.** Scenarios check behaviour, not incidental text: when an
  exact string is not part of a spec rule, match the part the spec fixes. A scenario must not depend on one
  implementation's timing or internals. Fix flaky scenarios at the cause (for example the conflict-prone patch in
  `instanceid_migration_test.go`), never by adding sleeps or retries around assertions that the spec says must
  hold.
- **Generated files.** `specs/crds/` is the API. After changing it run `make generate` (Go deepcopy in
  `implementations/go/api` and `conformance/api`, Rust schemas in `implementations/rust/crates/core/schemas`) and
  update the hand-written types of each implementation. `make check-specs` fails if the Rust schemas are stale.

## Commands

```sh
make check-specs                     # spec lint: IDs unique, citations resolve, generated schemas current
make build test lint                 # every implementation (Go: gofmt + vet; Rust: rustfmt + clippy)
make conformance-go                  # full suite against an implementation (also conformance-rust)
make conformance-rust GINKGO_ARGS='--focus=ChangeTransferPolicy'   # a subset while iterating
make conformance IMPL='<cmd>'        # any program that starts a controller
make devcluster                      # API servers + SCM server for manual runs; prints the env to export
make image-go kind-smoke-go          # image + install into kind (needs docker and kind)
```

- The suite needs envtest binaries: `make envtest` downloads them into `bin/k8s/`. `conformance/run.sh` builds
  `bin/scm-server` itself.
- Resource use: each Ginkgo process runs three API servers, the SCM server and the implementation (about 2 CPUs and
  2 GB). On a small machine use `CONFORMANCE_PROCS=1` and do not run two suites or two Rust builds at once
  (`CARGO_BUILD_JOBS=2` helps). Stop processes you started (devcluster, scm-server, controllers) by PID when done.
- The suite starts implementations with only the permissions of `deploy/base/role.yaml` (C-85, via
  `conformance/with-role.sh`). A `forbidden` error in an implementation's log means it needs a permission the
  role lacks: widen the role and C-85 together, or avoid the call.
- A run's logs (implementation, SCM server, `report.json`) are in `CONFORMANCE_LOG_DIR`, printed at the start.
  The implementation's log for a failed scenario is the first thing to read.
- Before pushing: `make check-specs lint test`, and the conformance suite for every implementation you touched
  (CI runs all of them).

## Where things are

| Path | Contents |
| --- | --- |
| `specs/README.md` | Spec index, reading order, conventions, how to run the suite. |
| `specs/common.md` | Process contract (C-1..C-9: KUBECONFIG, namespace, webhook port, start-up, exit) and shared rules. |
| `specs/crds/` | CRDs (also a kustomize base). |
| `conformance/controllers/` | The suite (Ginkgo). `harness_test.go` starts the implementation; `suite_test.go` the API servers. |
| `conformance/cmd/devcluster`, `conformance/cmd/scm-server`, `conformance/scmserver` | Development environment and fake SCM (`conformance/SCM_SERVER.md` documents its admin API). |
| `conformance/api`, `conformance/internal` | Test-only copies of the API types and helpers the scenarios use. Not for implementations. |
| `implementations/<lang>/` | `build.sh`, `run.sh`, `README.md`, `ARCHITECTURE.md`, `DESIGN.md`, sources. |
| `deploy/` | Kustomize: `base` (CRDs, RBAC, ControllerConfiguration, Deployment, Service), `overlays/<lang>` (image). |
| `build/` | `Dockerfile` and `entrypoint.sh` (writes the in-cluster kubeconfig the process contract requires). |
| `hack/` | `check-specs.py`, `gen-rust-schemas.py`, `kind-smoke.sh`. |
| `conformance/run.sh`, `conformance/with-role.sh`, `conformance/netns.sh` | Suite runner, RBAC wrapper, network-namespace wrapper. |
| `.github/workflows/` | `ci.yaml`, `conformance.yaml` (reusable), `images.yaml` (reusable), `release.yaml`. |

## Process contract in one paragraph

An implementation is a program started with `KUBECONFIG` (its current context's namespace is the controller
namespace), `PROMOTER_WEBHOOK_RECEIVER_ADDR` (default `:3333`), and `SSL_CERT_FILE` / `GIT_SSL_CAINFO` (CAs to
trust for SCM APIs and git). It reads the ControllerConfiguration `promoter-controller-configuration` first, opens
the webhook port once start-up is done (the suite and the Deployment's readiness probe wait for it), needs no
leader election, and exits on SIGTERM. It runs `git` from `PATH`. The details are `specs/common.md` C-1 to C-9.
In a cluster, `build/entrypoint.sh` turns the pod's service account into that kubeconfig.

## Adding an implementation

Write it from the specs (see "Implementations stay independent"), in `implementations/<name>/` with executable
`build.sh` and `run.sh`, a `README.md` and a `DESIGN.md`. Iterate with `make devcluster` and
`make conformance IMPL=implementations/<name>/run.sh GINKGO_ARGS=--focus=...` until the full suite passes. Then add
it to `IMPLS` in the Makefile, the `impl` matrices in `.github/workflows/ci.yaml` and `release.yaml`, a case in
`.github/workflows/images.yaml`, and `deploy/overlays/<name>`.

## Commits and pull requests

- One logical change per commit; say which rule IDs a change adds or affects.
- A spec change and the suite change that checks it go in the same pull request as the implementation changes
  that make the suite pass again, so `main` stays green.
