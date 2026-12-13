#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
LANDING_DIR="$ROOT_DIR/docs/landing"
HTML_FILE="$LANDING_DIR/index.html"

if [[ ! -f "$HTML_FILE" ]]; then
  echo "[landing-assets] error: landing page not found: $HTML_FILE" >&2
  exit 1
fi

if ! command -v node >/dev/null 2>&1; then
  echo "[landing-assets] error: node is required to inspect landing page asset references" >&2
  exit 1
fi

echo "[landing-assets] inspecting images and videos referenced in $HTML_FILE"

# Include the localized poster and MP4 paths assigned by the inline player.
landing_asset_references() {
  node - "$HTML_FILE" <<'NODE'
const fs = require("fs");
const html = fs.readFileSync(process.argv[2], "utf8");
const matches = [
  ...html.matchAll(/(?:src|href)="([^"]+\.(?:png|jpe?g|gif|webp|svg|mp4))"/gi),
  ...html.matchAll(/\bfilm(?:Poster|File):\s*['"]([^'"]+)['"]/g),
].map(m => m[1]);
const unique = Array.from(new Set(matches));
if (unique.length === 0) {
  console.error("No media assets referenced in landing HTML");
  process.exit(1);
}
for (const ref of unique) {
  console.log(ref);
}
NODE
}

has_media_signature() {
  local sig
  sig="$(head -c 8 "$1" | od -An -tx1 | tr -d ' \n')"
  case "$1" in
    *.png) [[ "$sig" == 89504e470d0a1a0a ]] ;;
    *.jpg|*.jpeg) [[ "$sig" == ffd8ff* ]] ;;
    *.mp4) [[ "$sig" == ????????66747970 ]] ;; # ftyp box
    *) return 0 ;;
  esac
}

failed=0
asset_refs="$(landing_asset_references)"

while IFS= read -r ref; do
  # Ignore absolute external URLs if any
  if [[ "$ref" =~ ^https?:// ]]; then
    continue
  fi

  target_path="$LANDING_DIR/$ref"

  if [[ ! -f "$target_path" ]]; then
    echo "[landing-assets] error: referenced asset does not exist: $ref -> $target_path" >&2
    failed=1
    continue
  fi

  if [[ ! -s "$target_path" ]]; then
    echo "[landing-assets] error: asset is zero bytes: $ref -> $target_path" >&2
    failed=1
    continue
  fi

  if ! has_media_signature "$target_path"; then
    echo "[landing-assets] error: unexpected file signature (possibly text/html fallback): $ref" >&2
    failed=1
    continue
  fi

  echo "[landing-assets] ok: $ref ($(wc -c < "$target_path" | tr -d ' ') bytes)"
done <<< "$asset_refs"

if [[ "$failed" -ne 0 ]]; then
  echo "[landing-assets] FAILED: landing page assets check failed" >&2
  exit 1
fi

echo "[landing-assets] OK: landing page images and videos checked"
