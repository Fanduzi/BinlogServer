#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
CONSOLE_DIR="$ROOT_DIR/console"
CLASSIC_DIR="$ROOT_DIR/frontend"
UI_STATIC_DIR="$ROOT_DIR/internal/ui/static"
UI_CLASSIC_DIR="$ROOT_DIR/internal/ui/classic"

ensure_deps() {
  if [[ ! -x "$1/node_modules/.bin/vite" ]]; then
    echo "[ui] vite not found in $1; running npm ci"
    (cd "$1" && npm ci)
  fi
}

echo "[ui] check locales (console/src/locales) and build classic console (base=/ui-classic/)"
ensure_deps "$CLASSIC_DIR"
(
  cd "$CLASSIC_DIR"
  npm run test:locales
  VITE_BASE=/ui-classic/ npm run build
)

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
sync_dist "$CLASSIC_DIR/dist" "$UI_CLASSIC_DIR"

"$ROOT_DIR/scripts/check-ui-bundle.sh"

echo "[ui] done: /ui/ serves the Console, /ui-classic/ the classic console"
