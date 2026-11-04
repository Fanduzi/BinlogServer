#!/usr/bin/env bash
# input: frozen guest/host VM sources and the toolchain pins below
# output: <out>/manifest.json with every produced binary's sha256; nothing else is trusted
# pos: reproducible artifact build for the soak private-VM worker tier
# note: all guest sources are package main; every binary is built from an explicit file list
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OUT="${1:?output directory}"
GO="${SOAK_GO:-go}"
REPO="$(cd "$HERE/../../.." && pwd)"

mkdir -p "$OUT"
GUEST=(GOOS=linux GOARCH=arm64 CGO_ENABLED=0)
declare -A SETS=(
  [worker-agent]="worker_supervisor.go supervisor_core.go fault_core.go"
  [vsock-bridge]="vsock_bridge.go frame.go relay.go"
  [clock-probe]="clock_probe.go supervisor_core.go fault_core.go"
  [diskfull-probe]="diskfull_probe.go diskfull_core.go supervisor_core.go fault_core.go"
)
for name in worker-agent vsock-bridge clock-probe diskfull-probe; do
  env "${GUEST[@]}" "$GO" build -C "$HERE" -trimpath -buildvcs=false \
    -o "$OUT/$name" ${SETS[$name]}
done

# the repo worker binary the guest runs (same commit as the soak compose image)
env GOOS=linux GOARCH=arm64 CGO_ENABLED=0 "$GO" build -C "$REPO" -trimpath \
  -o "$OUT/binlog-server-linux" ./cmd/binlog-server

# macOS Virtualization.framework launcher; adhoc-signed with the VM entitlement
swiftc -O -o "$OUT/GatewayVM" "$HERE/GatewayVM.swift"
codesign -s - --entitlements "$HERE/entitlements.plist" "$OUT/GatewayVM" >/dev/null 2>&1 || {
  echo "codesign entitlement failed" >&2; exit 1; }

python3 - "$OUT" <<'PY'
import hashlib, json, pathlib, sys
out = pathlib.Path(sys.argv[1])
manifest = {}
for name in ("worker-agent", "vsock-bridge", "clock-probe",
             "diskfull-probe", "binlog-server-linux", "GatewayVM"):
    manifest[name] = hashlib.sha256((out / name).read_bytes()).hexdigest()
(out / "manifest.json").write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
PY
printf 'built %s\n' "$OUT/manifest.json"
