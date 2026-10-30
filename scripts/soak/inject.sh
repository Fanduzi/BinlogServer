#!/usr/bin/env bash
# input: inject <fault> <duration_s> against the soak compose topology; API for owner lookup
# output: the fault applied then reverted, and one injections.tsv row (seq fault target start end expect)
# pos: fault-injection layer for scripts/soak/run-soak.sh; every injector logs the finding kinds the verdict should see
# note: if this file changes, update this header and scripts/soak/README.md.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE="${COMPOSE_FILE:-$ROOT_DIR/deploy/soak/docker-compose.yml}"
API="${SOAK_API:-http://127.0.0.1:18080}"
TASK_ID="${SOAK_TASK_ID:-}"
WORK="${SOAK_WORK:-$ROOT_DIR/tmp/soak}"
PROXY_CTRL="${SOAK_PROXY_CTRL:-http://127.0.0.1:29999}"
INJECTIONS="${SOAK_INJECTIONS:-$WORK/injections.tsv}"

dc() { docker compose -f "$COMPOSE" "$@"; }
cex() { docker exec "$@"; }
mc_run() { # minio server image has no mc; run the mc image on the soak network
  docker run --rm --network binlog-soak_default -e MC_HOST_local=http://soak:soakpass1@minio:9000 minio/mc "$@"
}

fault="${1:?fault name}"; dur="${2:-60}"
[[ "$dur" =~ ^[0-9]+$ ]] || { echo "duration must be seconds" >&2; exit 2; }

owner_container() {
  local owner
  owner="$(curl -fsS "$API/api/tasks/$TASK_ID" | jq -r '.owner_worker_id // empty')"
  case "$owner" in
    soak-w1) echo soak-w1 ;;
    soak-w2) echo soak-w2 ;;
    *) echo "no task owner ($owner) for $TASK_ID" >&2; return 1 ;;
  esac
}

target_ip() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }

record() { # expect_kinds_csv
  local seq=1 end_ts
  end_ts="$(date +%s)"
  [[ -s "$INJECTIONS" ]] && seq=$(( $(tail -1 "$INJECTIONS" | cut -f1) + 1 ))
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$seq" "$fault" "${2:-}" "$START_TS" "$end_ts" "$1" >>"$INJECTIONS"
}

START_TS="$(date +%s)"
# A mid-inject failure must not leak a partial fault into the next window:
# reset the proxy's netem/iptables state before reporting the error.
restore_proxy() {
  docker exec soak-proxy sh -c 'tc qdisc del dev eth0 root 2>/dev/null; iptables -F 2>/dev/null' || true
}
trap 'rc=$?; restore_proxy; echo "[inject] $fault failed mid-way (rc=$rc)" >&2; exit $rc' ERR

case "$fault" in
  netem) # 30% loss + 2s delay on the proxy->src leg
    ip="$(target_ip soak-src-a)"
    cex soak-proxy sh -c "tc qdisc add dev eth0 root handle 1: prio; tc qdisc add dev eth0 parent 1:3 handle 30: netem delay 2000ms loss 30%; tc filter add dev eth0 protocol ip parent 1:0 u32 match ip dst $ip flowid 1:3"
    sleep "$dur"
    cex soak-proxy sh -c "tc qdisc del dev eth0 root" || true
    record "DUMP_STALLED,SOURCE_UNREACHABLE" ;;
  netcut) # both directions to the source dropped
    ip="$(target_ip soak-src-a)"
    cex soak-proxy iptables -A OUTPUT -d "$ip" -j DROP
    cex soak-proxy iptables -A INPUT -s "$ip" -j DROP
    sleep "$dur"
    cex soak-proxy iptables -D OUTPUT -d "$ip" -j DROP || true
    cex soak-proxy iptables -D INPUT -s "$ip" -j DROP || true
    record "SOURCE_UNREACHABLE,DUMP_STALLED" ;;
  halfopen) # proxy->src only: requests enter a blackhole, client stalls
    ip="$(target_ip soak-src-a)"
    cex soak-proxy iptables -A OUTPUT -d "$ip" -j DROP
    sleep "$dur"
    cex soak-proxy iptables -D OUTPUT -d "$ip" -j DROP || true
    record "DUMP_STALLED" ;;
  diskfull)
    c="$(owner_container)"
    avail="$(cex "$c" df -Pk /data | awk 'NR==2 {print $4}')"
    leave=$(( 20 * 1024 ))
    (( avail > leave + 1024 )) || { echo "not enough space to fill" >&2; exit 1; }
    cex "$c" sh -c "dd if=/dev/zero of=/data/.soak-fill bs=1M count=$(( (avail - leave) / 1024 )) oflag=direct 2>/dev/null || dd if=/dev/zero of=/data/.soak-fill bs=1M count=$(( (avail - leave) / 1024 ))"
    sleep "$dur"
    cex "$c" rm -f /data/.soak-fill
    record "DISK_LIST_FAILED,TASK_PERSIST_FAILED,EVENT_PERSIST_FAILED,FINDINGS_PERSIST_FAILED,LEASE_DEGRADED" ;;
  minio-down)
    dc stop minio
    sleep "$dur"
    dc start minio
    record "UPLOAD_FAILED,UPLOAD_LATE,UPLOAD_UNVERIFIED,UPLOAD_RECORD_FAILED" ;;
  minio-503)
    curl -fsS "$PROXY_CTRL/point?name=minio&to=http503&cut=1"
    sleep "$dur"
    curl -fsS "$PROXY_CTRL/point?name=minio&to=minio&cut=1"
    record "UPLOAD_FAILED,UPLOAD_LATE,UPLOAD_UNVERIFIED,UPLOAD_RECORD_FAILED" ;;
  minio-tamper)
    obj="$(mc_run ls --recursive local/binlog-soak | tail -1 | awk '{print $NF}')"
    [[ -n "$obj" ]] || { echo "no object to tamper" >&2; exit 1; }
    tmp="$WORK/tamper.bin"
    mc_run cat "local/binlog-soak/$obj" >"$tmp"
    printf 'X' | dd of="$tmp" bs=1 seek=13 conv=notrunc 2>/dev/null
    docker run --rm --network binlog-soak_default -e MC_HOST_local=http://soak:soakpass1@minio:9000 \
      -v "$tmp:/tmp/t.bin" minio/mc cp /tmp/t.bin "local/binlog-soak/$obj"
    record "OBJECT_CORRUPT,VERIFY_FAILED,SEGMENT_UNREADABLE" ;;
  minio-delete)
    obj="$(mc_run ls --recursive local/binlog-soak | tail -1 | awk '{print $NF}')"
    [[ -n "$obj" ]] || { echo "no object to delete" >&2; exit 1; }
    mc_run rm "local/binlog-soak/$obj"
    record "SEGMENT_MISSING" ;;
  switchover-good)
    curl -fsS "$PROXY_CTRL/point?name=source&to=b&cut=1"
    sleep "$dur"
    record "SOURCE_SWITCHOVER" ;;
  switchover-stale)
    cex soak-src-b mysql -uroot -proot -e "STOP REPLICA;"
    sleep 3
    cex soak-src-a mysql -uroot -proot -e "CREATE DATABASE IF NOT EXISTS soak; INSERT INTO soak.t(v,u) VALUES ('stale-switch-marker',1),( 'stale-switch-marker',2);"
    curl -fsS "$PROXY_CTRL/point?name=source&to=b&cut=1"
    sleep "$dur"
    # restore: fresh replication on B, repoint back to A.
    cex soak-src-b mysql -uroot -proot -e "START REPLICA;" || true
    curl -fsS "$PROXY_CTRL/point?name=source&to=a&cut=1" || true
    record "STORAGE_INCONSISTENT,STREAM_REGRESSION,TASK_FAILED,SOURCE_UNREACHABLE,DUMP_STALLED" ;;
  switchover-purged)
    cex soak-src-b mysql -uroot -proot -e "STOP REPLICA IO_THREAD; FLUSH BINARY LOGS; PURGE BINARY LOGS BEFORE DATE_ADD(NOW(), INTERVAL 1 HOUR);" || true
    curl -fsS "$PROXY_CTRL/point?name=source&to=b&cut=1"
    sleep "$dur"
    cex soak-src-b mysql -uroot -proot -e "START REPLICA;" || true
    curl -fsS "$PROXY_CTRL/point?name=source&to=a&cut=1" || true
    record "TASK_FAILED,SOURCE_UNREACHABLE,STORAGE_INCONSISTENT,DUMP_STALLED" ;;
  kill-worker)
    c="$(owner_container)"
    docker kill -s KILL "$c"
    sleep "$dur"
    dc up -d "$(basename "$c" | sed 's/^soak-//')" >/dev/null 2>&1 || docker start "$c" >/dev/null
    record "TAKEOVER,RUNNING" ;;
  kill-meta)
    docker kill -s KILL soak-meta
    sleep "$dur"
    dc start meta
    record "META_UNREACHABLE,TASK_PERSIST_FAILED,METADATA_WRITE_BLOCKED,FINDINGS_PERSIST_FAILED" ;;
  meta-ro)
    cex soak-meta mysql -uroot -proot -e "SET GLOBAL read_only=ON; SET GLOBAL super_read_only=ON;"
    sleep "$dur"
    cex soak-meta mysql -uroot -proot -e "SET GLOBAL super_read_only=OFF; SET GLOBAL read_only=OFF;"
    record "TASK_PERSIST_FAILED,METADATA_WRITE_BLOCKED,FINDINGS_PERSIST_FAILED,EVENT_PERSIST_FAILED" ;;
  meta-cut)
    ip="$(target_ip soak-meta)"
    cex soak-proxy iptables -A OUTPUT -d "$ip" -j DROP
    cex soak-proxy iptables -A INPUT -s "$ip" -j DROP
    sleep "$dur"
    cex soak-proxy iptables -D OUTPUT -d "$ip" -j DROP || true
    cex soak-proxy iptables -D INPUT -s "$ip" -j DROP || true
    record "META_UNREACHABLE,TASK_PERSIST_FAILED,HEALTH_STORE_UNAVAILABLE" ;;
  clock)
    c="$(owner_container)"
    cex "$c" date -s "+300 seconds" >/dev/null || { echo "date -s refused on $c (no SYS_TIME); skipping" >&2; exit 3; }
    sleep "$dur"
    cex "$c" date -s "-300 seconds" >/dev/null || true
    record "STABLE" ;;
  *)
    echo "unknown fault: $fault" >&2; exit 2 ;;
esac
END_TS="$(date +%s)"
printf '[inject] %s applied ts=%s..%s\n' "$fault" "$START_TS" "$END_TS"
