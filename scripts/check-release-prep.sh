#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
# Build, then run: `go run` turns every non-zero exit into 1, and the 2 for a
# usage or read error must reach release.yml as 2.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/release-check" ./cmd/release-check || exit 2
"$tmp/release-check" "$@" && rc=0 || rc=$?
exit "$rc"
