# Rust implementation

A GitOps Promoter controller in Rust, written from [`specs/`](../../specs) and the CRDs alone. It passes the full
conformance suite (`make conformance-rust` from the repository root).

```sh
./build.sh            # -> bin/promoter (cargo build --release --locked; CARGO_BUILD_TARGET, OUT=path, PROMOTER_VERSION=...)
./run.sh              # starts bin/promoter with the environment of specs/common.md C-1 to C-9
cargo test            # unit tests (crates/gitscm/tests also run against a live SCM server, see below)
```

It needs `git` on `PATH` at run time. Logging: `PROMOTER_LOG` (an env-filter, default `info`). `--version`
prints the version.

- [`ARCHITECTURE.md`](ARCHITECTURE.md): crates, the core runtime, controller conventions.
- [`DESIGN.md`](DESIGN.md): design choices, and every spec ambiguity with the choice made.

Stack: kube-rs and k8s-openapi, tokio, hyper (webhook receiver), reqwest with rustls (SCM APIs and web
requests). The template language (Go `text/template` with the sprig subset of the specs), the expression language
(expr-lang subset) and the cron parser are implemented in `crates/core`. Kubernetes objects are given their Go
field names (specs TPL-7) from the CRD schemas in `crates/core/schemas`, generated from `specs/crds` by
`hack/gen-rust-schemas.py` (`make generate`; CI checks they are current).

`crates/gitscm/tests/scm_server.rs` exercises every SCM provider against the conformance suite's SCM server when
one is reachable (`PROMOTER_SCM_ADMIN`, default `http://127.0.0.1:9200`; start one with
`make devcluster DEVCLUSTER_ARGS='-scm-port-base 9200'`) and is skipped otherwise.
