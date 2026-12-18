#!/usr/bin/env bash
# Run the black-box controller conformance suite against an implementation.
#
# Usage: conformance/run.sh '<command that starts the implementation>' [ginkgo flags...]
#   e.g. conformance/run.sh implementations/go/run.sh
#        conformance/run.sh implementations/rust/run.sh --focus=TimedCommitStatus
#
# The implementation command is run with `bash -c` from the repository root, once per Ginkgo process
# (plus extra copies for instance-ID scenarios). It gets KUBECONFIG, PROMOTER_WEBHOOK_RECEIVER_ADDR,
# SSL_CERT_FILE and GIT_SSL_CAINFO; see controllers/harness_test.go and specs/common.md.
#
# Env:
#   CONFORMANCE_PROCS      Ginkgo processes (default 1). Each runs three API servers, the SCM server and the
#                          implementation, so allow about 2 CPUs and 2 GB of memory per process.
#   CONFORMANCE_LOG_DIR    implementation, SCM server and Ginkgo logs (default: a new temporary directory).
#   CONFORMANCE_ROLE       1 (default) starts the implementation with only the permissions of deploy/base/role.yaml
#                          (specs/common.md C-85, see with-role.sh); 0 gives it the suite's admin credentials.
#   CONFORMANCE_NETNS      1 runs the suite in its own network namespace (netns.sh; needs root), so several
#                          runs can share a machine. Default: 1 when running as root, else 0.
#   KUBEBUILDER_ASSETS     etcd and kube-apiserver (default: bin/k8s/<version>-<os>-<arch>, see `make envtest`).
#   PROMOTER_TEST_SCM_PROVIDER  SCM provider the scenarios use (default github).
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
impl="${1:?usage: conformance/run.sh '<impl command>' [ginkgo flags...]}"
shift
# Paths given relative to the caller's directory stay valid after the cd below.
if [[ -n "${KUBEBUILDER_ASSETS:-}" ]]; then KUBEBUILDER_ASSETS="$(cd "$KUBEBUILDER_ASSETS" && pwd)"; fi
cd "$root/conformance"

mkdir -p "$root/bin"
go build -o "$root/bin/scm-server" ./cmd/scm-server
export CONFORMANCE_SCMSERVER_BIN="$root/bin/scm-server"
if [[ "${CONFORMANCE_ROLE:-1}" == 1 ]]; then
  impl="$root/conformance/with-role.sh bash -c $(printf '%q' "$impl")"
fi
export CONFORMANCE_IMPL="$impl"
export CONFORMANCE_LOG_DIR="${CONFORMANCE_LOG_DIR:-$(mktemp -d)}"
if [[ -z "${KUBEBUILDER_ASSETS:-}" ]]; then
  KUBEBUILDER_ASSETS="$(ls -d "$root"/bin/k8s/*-"$(go env GOOS)"-"$(go env GOARCH)" 2>/dev/null | sort -V | tail -1 || true)"
  [[ -n "$KUBEBUILDER_ASSETS" ]] || { echo "no envtest binaries: run 'make envtest' or set KUBEBUILDER_ASSETS" >&2; exit 1; }
fi
export KUBEBUILDER_ASSETS
mkdir -p "$CONFORMANCE_LOG_DIR"
echo "conformance logs: $CONFORMANCE_LOG_DIR" >&2

go tool ginkgo build ./controllers/ >/dev/null
netns="${CONFORMANCE_NETNS:-$([[ $(id -u) == 0 ]] && echo 1 || echo 0)}"
wrap=()
[[ "$netns" == 1 ]] && wrap=("$root/conformance/netns.sh")
exec "${wrap[@]}" go tool ginkgo -procs="${CONFORMANCE_PROCS:-1}" -v --timeout 120m \
  --output-dir="$CONFORMANCE_LOG_DIR" --json-report=report.json "$@" ./controllers/
