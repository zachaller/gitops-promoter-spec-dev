#!/usr/bin/env bash
# Builds the controller into bin/promoter (next to this script). Works from any working directory.
# Env: GOOS / GOARCH to cross-compile; OUT to write the binary elsewhere; GOFLAGS as usual.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
export CGO_ENABLED=0
out="${OUT:-bin/promoter}"
mkdir -p "$(dirname "$out")"
go build -trimpath -ldflags="-s -w -X main.version=${VERSION:-dev}" -o "$out.tmp" ./cmd/promoter
mv -f "$out.tmp" "$out"
echo "built $out"
