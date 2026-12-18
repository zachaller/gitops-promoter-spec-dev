# GitOps Promoter, spec-first

[GitOps Promoter](https://github.com/argoproj-labs/gitops-promoter) promotes changes between environments of a
GitOps repository through pull requests, gated by commit statuses. This repository defines it by **specification**
instead of by code:

| Directory | What it is |
| --- | --- |
| [`specs/`](specs) | The source of truth: what the controller does as seen from outside the process, in Markdown with RFC 2119 rules that have IDs (`C-9`, `CTP-12`, ...). [`specs/crds/`](specs/crds) holds the API (CustomResourceDefinitions). Start with [`specs/README.md`](specs/README.md). |
| [`conformance/`](conformance) | A black-box test suite (Ginkgo, 261 scenarios) that starts any implementation as a process, with only the permissions of the shipped ClusterRole, against real Kubernetes API servers (envtest) and a fake SCM server that speaks GitHub, GitLab, Azure DevOps, Bitbucket Cloud and Data Center, Gitea and Forgejo. |
| [`implementations/go`](implementations/go) | A controller in Go, written from the specs alone. |
| [`implementations/rust`](implementations/rust) | A controller in Rust, written from the specs alone. |
| [`deploy/`](deploy) | Kustomize manifests: `deploy/base` (CRDs, RBAC, ControllerConfiguration, Deployment) and one overlay per implementation. |
| [`build/`](build) | The container image shared by the implementations. |

Both implementations were written by AI agents from the specs, the CRDs and the suite's development environment
(`make devcluster`), without the original project's code or the suite's test code, and both pass the whole suite.
The original project passes it too.

## Install

From a release (replace the version; `install-rust.yaml` for the Rust implementation):

```sh
release=https://github.com/zachaller/gitops-promoter-spec-dev/releases/download/v0.1.0
kubectl apply --server-side -f $release/crds.yaml
kubectl wait --for=condition=Established crd --all
kubectl apply --server-side -f $release/install-go.yaml
```

From a checkout: `kubectl apply --server-side -k specs/crds`, wait as above, then
`kubectl apply --server-side -k deploy/overlays/go`. (The CRDs go first because the install also creates a
ControllerConfiguration, which the API server only accepts once its CRD is established.) Either installs into `promoter-system`. The
configuration is the ControllerConfiguration `promoter-system/promoter-controller-configuration`
([`specs/controller-configuration.md`](specs/controller-configuration.md)); the SCM webhook receiver is the Service
`promoter-system/promoter-webhook-receiver` on port 3333. Images:
`ghcr.io/zachaller/gitops-promoter-spec-dev/promoter-go` and `.../promoter-rust`, for linux/amd64 and
linux/arm64, signed with cosign (keyless, this repository's workflows).

The resources (PromotionStrategy, GitRepository, ScmProvider, the commit-status gates) are those of GitOps
Promoter; its [documentation](https://gitops-promoter.readthedocs.io/) applies.

## Develop

Requirements: Go 1.27, Rust 1.97 (for the Rust implementation), git, Python 3 with PyYAML (spec checks), Docker and
kind (images and smoke tests only).

```sh
make help                      # every target
make check-specs               # rule IDs unique, every cited rule exists, generated files current
make build test lint           # both implementations
make conformance-go            # the conformance suite against an implementation (also conformance-rust)
make conformance-go GINKGO_ARGS=--focus=TimedCommitStatus
make conformance IMPL='<command that starts your controller>'   # any program, any language
make devcluster                # the suite's environment (3 API servers + SCM server) to develop against by hand
make image-go kind-smoke-go    # container image, then install it into a kind cluster and check it runs
```

A conformance run starts three API servers, the SCM server and the implementation per Ginkgo process; allow about
2 CPUs and 2 GB of memory per process (`CONFORMANCE_PROCS`, default 2 in the Makefile). A full run takes about
7 minutes with 2 processes.

### Changing behaviour

1. Change the spec in `specs/` (and the CRD in `specs/crds/` if the API changes). Give new rules new IDs; never
   reuse an ID.
2. Change or add scenarios in `conformance/controllers/` so the suite observes the new behaviour.
3. Change every implementation until `make conformance-<impl>` passes. Record choices the spec leaves open in the
   implementation's `DESIGN.md`.

The spec wins over the implementations: when an implementation and the spec disagree, the implementation has the
bug, unless the spec is fixed first. [`AGENTS.md`](AGENTS.md) has the rules for AI agents working here, including
how to write a new implementation from the specs.

### Adding an implementation

Create `implementations/<name>/` with an executable `build.sh` (builds the program) and `run.sh` (starts it,
passing the environment through), plus a README. Then `make conformance IMPL=implementations/<name>/run.sh`.
To add it to CI and releases, add `<name>` to the `impl` matrices in `.github/workflows/` and to `IMPLS` in the
Makefile, a `deploy/overlays/<name>`, and a case for it in `.github/workflows/images.yaml`.

## CI and releases

- `ci.yaml` (pushes and pull requests to `main`): spec checks; lint, unit tests and build of each implementation;
  the conformance suite against each implementation; a kind smoke test of each image. On `main`, images tagged
  `main` and `sha-<commit>` are pushed.
- `release.yaml` (push a tag `vX.Y.Z`, or publish a release with a new tag `vX.Y.Z` from the GitHub web page): the
  conformance suite gates the release; then binaries for linux/amd64 and
  linux/arm64, signed multi-arch images (`:vX.Y.Z`, `:latest`), SBOMs, `install-<impl>.yaml` and a signed
  `checksums.txt` are published as a GitHub release.
- `conformance.yaml` can be started by hand for one implementation.

## License

Apache 2.0, see [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
