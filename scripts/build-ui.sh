#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
CONSOLE_DIR="$ROOT_DIR/console"
UI_STATIC_DIR="$ROOT_DIR/internal/ui/static"

ensure_deps() {
  if [[ ! -x "$1/node_modules/.bin/vite" ]]; then
    echo "[ui] vite not found in $1; running npm ci"
    (cd "$1" && npm ci)
  fi
}

echo "[ui] test and build Console (base=/ui/)"
ensure_deps "$CONSOLE_DIR"
(
  cd "$CONSOLE_DIR"
  npm test
  VITE_BASE=/ui/ npm run build
)

# Keep the module READMEs while replacing the generated files with Vite's output.
sync_dist() {
  local dist="$1" target="$2"
  echo "[ui] sync ${dist#$ROOT_DIR/} -> ${target#$ROOT_DIR/}"
  mkdir -p "$target"
  find "$target" -depth -mindepth 1 ! -path "$target/README.md" \
    ! -path "$target/assets" ! -path "$target/assets/README.md" -delete
  cp -R "$dist/." "$target/"
}

sync_dist "$CONSOLE_DIR/dist" "$UI_STATIC_DIR"

"$ROOT_DIR/scripts/check-ui-bundle.sh"

echo "[ui] done: /ui/ serves the Console"
