# Go implementation

A GitOps Promoter controller in Go, written from [`specs/`](../../specs) and the CRDs alone. It passes the full
conformance suite (`make conformance-go` from the repository root).

```sh
./build.sh            # -> bin/promoter (CGO_ENABLED=0; GOOS/GOARCH cross-compile, OUT=path, VERSION=...)
./run.sh              # starts bin/promoter with the environment of specs/common.md C-1 to C-9
go test ./...         # unit tests
```

It needs `git` on `PATH` at run time. Flags: `-v N` (log verbosity), `-version`.

- [`ARCHITECTURE.md`](ARCHITECTURE.md): packages, the shared runtime, how a controller is written.
- [`DESIGN.md`](DESIGN.md): design choices, and every spec ambiguity with the choice made.

Stack: controller-runtime and client-go, `expr-lang/expr` for expressions, `text/template` with slim-sprig for
templates, `robfig/cron/v3` for schedules. The API types in `api/v1alpha1` are hand-written to match
`specs/crds`; after changing them run `make generate` in the repository root (deepcopy).
