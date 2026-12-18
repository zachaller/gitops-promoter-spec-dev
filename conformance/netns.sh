#!/usr/bin/env bash
# Run a command in its own network namespace with only loopback up, so test suites that bind fixed
# local ports (the controller suite uses 5000+N and 3333+N) can run concurrently without colliding.
# The command has no outside network: build/download anything it needs before calling this.
#
# envtest: a namespace with only loopback has no default route, and kube-apiserver refuses to start
# without one (it auto-detects its advertise address from the default route) and refuses to
# advertise a loopback address while its endpoint reconciler is on. If KUBEBUILDER_ASSETS is set,
# it is replaced by a directory whose kube-apiserver wrapper adds
# `--advertise-address=127.0.0.1 --endpoint-reconciler-type=none`; etcd and kubectl are linked as-is.
# Usage: conformance/netns.sh <command> [args...]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
if [[ -n "${KUBEBUILDER_ASSETS:-}" ]]; then
  real="$(cd "$KUBEBUILDER_ASSETS" && pwd)"
  wrap="${TMPDIR:-/tmp}/conformance-envtest-$(echo "$real" | cksum | cut -d' ' -f1)"
  if [[ ! -x "$wrap/kube-apiserver" ]]; then
    mkdir -p "$wrap"
    for b in etcd kubectl; do [[ -e "$real/$b" ]] && ln -sfn "$real/$b" "$wrap/$b"; done
    printf '#!/bin/sh\nexec "%s/kube-apiserver" --advertise-address=127.0.0.1 --endpoint-reconciler-type=none "$@"\n' "$real" > "$wrap/kube-apiserver.tmp"
    chmod +x "$wrap/kube-apiserver.tmp" && mv "$wrap/kube-apiserver.tmp" "$wrap/kube-apiserver"
  fi
  export KUBEBUILDER_ASSETS="$wrap"
fi
# Commit signing configured for this machine (commit.gpgsign with an external signer) talks to a local service
# that is unreachable from the new namespace, which makes every `git commit` in tests fail; disable it here.
i="${GIT_CONFIG_COUNT:-0}"
export "GIT_CONFIG_KEY_$i=commit.gpgsign" "GIT_CONFIG_VALUE_$i=false"
export "GIT_CONFIG_KEY_$((i+1))=tag.gpgsign" "GIT_CONFIG_VALUE_$((i+1))=false"
export GIT_CONFIG_COUNT=$((i+2))
exec unshare -n bash -c 'python3 -I "$0" && exec "$@"' "$here/lo_up.py" "$@"
