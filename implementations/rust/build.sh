#!/usr/bin/env bash
# Builds the controller into bin/promoter (next to this script). Works from any working directory.
# Env: CARGO_BUILD_TARGET to cross-compile; CARGO_BUILD_JOBS to limit parallelism; PROMOTER_VERSION is
# compiled in (default: the crate version); OUT to write the binary elsewhere.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
cargo build --release --locked
dir=target/release
[[ -n "${CARGO_BUILD_TARGET:-}" ]] && dir="target/$CARGO_BUILD_TARGET/release"
out="${OUT:-bin/promoter}"
mkdir -p "$(dirname "$out")"
cp -f "$dir/promoter" "$out"
echo "built $out"
