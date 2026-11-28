#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

: "${GITHUB_SHA:?GITHUB_SHA must be set}"
version="$(jq -er '.version' dist/metadata.json)"
if [[ "${RELEASE_IDENTITY_SNAPSHOT:-}" != "true" && "${GITHUB_REF_TYPE:-}" == "tag" && "$version" != "${GITHUB_REF_NAME#v}" ]]; then
  echo "[release-identity] error: goreleaser built version ${version}, tag is ${GITHUB_REF_NAME}" >&2
  exit 1
fi
archive="dist/binlog-server_${version}_linux_amd64.tar.gz"
echo "[release-identity] expect Version: ${version}, Commit: ${GITHUB_SHA}"
EXPECT_VERSION="$version" EXPECT_COMMIT="$GITHUB_SHA" ./scripts/check-linux-release-archive.sh "$archive"
