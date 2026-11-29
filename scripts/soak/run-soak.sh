#!/usr/bin/env bash
# input: soak duration, load, fault set, evidence directory, prefix, ports, optional internal forwarder and an optional periodic guest cache flush (SOAK_CACHE_FLUSH_SEC)
# output: a soak evidence bundle or read-only preflight; full H1 runs only when a prepared clock VM
#         (SOAK_VM_BASE/SOAK_VM_ARTIFACTS) exists and both worker data dirs are dedicated bounded
#         filesystems (SOAK_W1_DATA_DIR/SOAK_W2_DATA_DIR mount points on distinct devices, required
#         whenever diskfull is in the fault set; stale contents are wiped so a fresh task id cannot
#         adopt the previous run's task state); owned background jobs stop on exit; evidence loss
#         interrupts the run; timestamps come from the bash builtin %T printf so a transient
#         spawn failure can never feed an empty value into (( )) and kill a sampler mid-run;
#         background loops run set +e so one bad tick degrades to a row, never to an exit
# pos: orchestrator for ADR 0009 §6; load/inject/sample/rotate run concurrently, verdict.py scores at the end
# note: if this file changes, update this header and scripts/soak/README.md.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE="${COMPOSE_FILE:-$ROOT_DIR/deploy/soak/docker-compose.yml}"
export SOAK_WORK="${SOAK_WORK:-$ROOT_DIR/tmp/soak}"
export SOAK_CONTAINER_PREFIX="${SOAK_CONTAINER_PREFIX:-soak}"
[[ "$SOAK_CONTAINER_PREFIX" =~ ^[a-z0-9][a-z0-9_-]*$ && ${#SOAK_CONTAINER_PREFIX} -le 40 ]] || {
  echo "invalid SOAK_CONTAINER_PREFIX" >&2; exit 1
}
FORWARD_INTERNAL="${SOAK_INTERNAL_FORWARD:-0}"
[[ "$FORWARD_INTERNAL" == "0" || "$FORWARD_INTERNAL" == "1" ]] || {
  echo "invalid SOAK_INTERNAL_FORWARD" >&2; exit 1
}
[[ "$FORWARD_INTERNAL" != "1" || "$SOAK_CONTAINER_PREFIX" != "soak" ]] || {
  echo "internal forwarding requires an isolated container prefix" >&2; exit 1
}
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-binlog-$SOAK_CONTAINER_PREFIX}"
export SOAK_API="${SOAK_API:-http://127.0.0.1:${SOAK_API_PORT:-18080}}"
export SOAK_PROXY_CTRL="${SOAK_PROXY_CTRL:-http://127.0.0.1:${SOAK_PROXY_CTRL_PORT:-29999}}"
API="$SOAK_API"
if [[ "$SOAK_CONTAINER_PREFIX" != "soak" ]]; then
  [[ "$COMPOSE_PROJECT_NAME" == "binlog-$SOAK_CONTAINER_PREFIX" ]] || {
    echo "isolated project must be named binlog-$SOAK_CONTAINER_PREFIX" >&2; exit 1
  }
  ports=":"
  for key in SOAK_SRC_A_PORT SOAK_SRC_B_PORT SOAK_S3_PORT SOAK_PROXY_CTRL_PORT \
    SOAK_PROXY_SRC_PORT SOAK_PROXY_META_PORT SOAK_PROXY_OBJ_PORT \
    SOAK_API_PORT SOAK_W1_HEALTH_PORT SOAK_W2_HEALTH_PORT; do
    port="${!key:-}"
    [[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] && (( port <= 65535 )) && [[ "$ports" != *":$port:"* ]] || {
      echo "isolated project requires an explicit, distinct valid $key" >&2; exit 1
    }
    ports+="$port:"
  done
  [[ "$SOAK_API" == "http://127.0.0.1:$SOAK_API_PORT" &&
     "$SOAK_PROXY_CTRL" == "http://127.0.0.1:$SOAK_PROXY_CTRL_PORT" &&
     "${SOAK_S3_HTTP:-http://127.0.0.1:$SOAK_S3_PORT}" == "http://127.0.0.1:$SOAK_S3_PORT" &&
     "${SOAK_SRC_DSN_HOST:-127.0.0.1}" == "127.0.0.1" &&
     "${SOAK_W1_METRICS:-http://127.0.0.1:$SOAK_W1_HEALTH_PORT}" == "http://127.0.0.1:$SOAK_W1_HEALTH_PORT" &&
     "${SOAK_W2_METRICS:-http://127.0.0.1:$SOAK_W2_HEALTH_PORT}" == "http://127.0.0.1:$SOAK_W2_HEALTH_PORT" ]] || {
    echo "isolated project endpoints must use their configured localhost ports" >&2; exit 1
  }
  python3 - "$SOAK_SRC_A_PORT" "$SOAK_SRC_B_PORT" "$SOAK_S3_PORT" "$SOAK_PROXY_CTRL_PORT" \
    "$SOAK_PROXY_SRC_PORT" "$SOAK_PROXY_META_PORT" "$SOAK_PROXY_OBJ_PORT" \
    "$SOAK_API_PORT" "$SOAK_W1_HEALTH_PORT" "$SOAK_W2_HEALTH_PORT" <<'PY'
import socket
import sys

for port in map(int, sys.argv[1:]):
    try:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", port))
    except OSError as err:
        sys.exit(f"isolated project port {port} is unavailable: {err}")
PY
fi
SRC_DSN_HOST="${SOAK_SRC_DSN_HOST:-127.0.0.1}"; SRC_DSN_PORT="${SOAK_PROXY_SRC_PORT:-33316}"
TASK_ID="soak-task-1"
DUR="${SOAK_DUR_SEC:-86400}"
TPS="${SOAK_TPS:-500}"
ROTATE_SEC="${SOAK_ROTATE_SEC:-240}"
SNAP_N="${SOAK_SNAPSHOTS:-10}"
FAULT_SET="${SOAK_FAULT_SET:-full}"
KEEP_UP="${SOAK_KEEP_UP:-0}"
FAULTS_FULL=(netem netcut halfopen minio-down minio-503 minio-tamper minio-delete minio-throttle diskfull meta-ro meta-cut switchover-good switchover-stale switchover-purged kill-worker kill-meta clock)
FAULTS_SMOKE=(netem minio-503 switchover-good diskfull meta-ro kill-worker)
GAP="${SOAK_INJECT_GAP_SEC:-360}"
FAULT_ROUNDS="${SOAK_FAULT_ROUNDS:-3}"
declare -a FLIST
case "$FAULT_SET" in
  full) FLIST=("${FAULTS_FULL[@]}") ;;
  smoke) FLIST=("${FAULTS_SMOKE[@]}") ;;
  *,*)
    # Comma list for targeted rehearsals: every name must be a known fault,
    # so a typo cannot silently shrink the injected coverage.
    IFS=',' read -ra FLIST <<<"$FAULT_SET"
    for f in "${FLIST[@]}"; do
      [[ " ${FAULTS_FULL[*]} " == *" $f "* ]] || {
        echo "unknown fault in set: $f" >&2; exit 1
      }
    done ;;
  *) echo "unknown fault set: $FAULT_SET" >&2; exit 1 ;;
esac
if [[ "$FORWARD_INTERNAL" == "1" ]]; then
  [[ "$FAULT_SET" == "smoke" && "${SOAK_VERDICT_PROFILE:-h1}" == "smoke" ]] || {
    echo "internal forwarding is for smoke runs only" >&2; exit 1
  }
fi
[[ "$FAULT_ROUNDS" =~ ^[1-9][0-9]*$ ]] || { echo "invalid fault rounds: $FAULT_ROUNDS" >&2; exit 1; }
[[ "$SNAP_N" =~ ^[1-9][0-9]*$ ]] || { echo "invalid snapshot count: $SNAP_N" >&2; exit 1; }
[[ "$GAP" =~ ^[0-9]+$ ]] || { echo "invalid injection gap: $GAP" >&2; exit 1; }
if [[ -e "$SOAK_WORK" ]]; then
  [[ -d "$SOAK_WORK" && -r "$SOAK_WORK" ]] || { echo "cannot read work directory: $SOAK_WORK" >&2; exit 1; }
  [[ -z "$(ls -A "$SOAK_WORK")" ]] || { echo "work directory is not empty: $SOAK_WORK" >&2; exit 1; }
fi
CLOCK_IN_SET=0
case " ${FLIST[*]} " in *" clock "*) CLOCK_IN_SET=1 ;; esac
if (( CLOCK_IN_SET )); then
  [[ -n "${SOAK_VM_BASE:-}" && -d "${SOAK_VM_BASE:-}" &&
     -f "${SOAK_VM_BASE:-}/guest-root.ext4" &&
     -n "${SOAK_VM_ARTIFACTS:-}" && -f "${SOAK_VM_ARTIFACTS:-}/manifest.json" ]] || {
    echo "clock injection requires SOAK_VM_BASE (prepared VM base) and " \
         "SOAK_VM_ARTIFACTS (build.sh output with manifest.json)" >&2
    exit 1
  }
  for key in SOAK_VM_AGENT_PORT SOAK_VM_API_PORT; do
    [[ "${!key:-}" =~ ^[1-9][0-9]{0,4}$ ]] || {
      echo "clock injection requires an explicit, valid $key" >&2; exit 1; }
  done
  [[ "${SOAK_RUN_ID:-}" =~ ^[A-Za-z0-9]{6}$ ]] || {
    echo "clock injection requires SOAK_RUN_ID matching [A-Za-z0-9]{6}" >&2; exit 1; }
fi
[[ "${SOAK_DISKFULL_ISOLATED:-0}" == "1" ]] || {
  echo "diskfull is in the fault set; configure isolated storage and set SOAK_DISKFULL_ISOLATED=1" >&2
  exit 1
}
for key in SOAK_W1_DATA_DIR SOAK_W2_DATA_DIR; do
  dir="${!key:-}"
  [[ "$dir" == /* && -d "$dir" ]] || {
    echo "diskfull requires $key as an absolute path to a dedicated bounded filesystem" >&2
    exit 1
  }
done
diskfull_dev1="$(df -P "$SOAK_W1_DATA_DIR" | awk 'NR==2 {print $1}')"
diskfull_dev2="$(df -P "$SOAK_W2_DATA_DIR" | awk 'NR==2 {print $1}')"
diskfull_root_dev="$(df -P / | awk 'NR==2 {print $1}')"
[[ -n "$diskfull_dev1" && -n "$diskfull_dev2" && -n "$diskfull_root_dev" &&
   "$diskfull_dev1" != "$diskfull_dev2" &&
   "$diskfull_dev1" != "$diskfull_root_dev" && "$diskfull_dev2" != "$diskfull_root_dev" ]] || {
  echo "diskfull data dirs must be mount points on dedicated filesystems distinct from each other and from /" >&2
  exit 1
}
# Dedicated scratch disks outlive a run: `dc down` does not clear a bind
# mount, so a fresh task id can adopt the previous run's task directory,
# .source-chain and checkpoint and fail closed on a phantom source switch.
# Wipe both filesystems now that their dedicated-device checks have passed;
# a read-only preflight only reports the staleness it would clear.
for key in SOAK_W1_DATA_DIR SOAK_W2_DATA_DIR; do
  dir="${!key}"
  if [[ -n "$(ls -A "$dir" 2>/dev/null)" ]]; then
    if [[ "${SOAK_PREFLIGHT_ONLY:-0}" == "1" ]]; then
      echo "note: $key=$dir holds stale state that a real run will wipe"
    else
      echo "wiping stale state from $key=$dir"
      find "$dir" -mindepth 1 -delete || { echo "cannot wipe $dir" >&2; exit 1; }
    fi
  fi
done

compose_config="$(docker compose -f "$COMPOSE" config --format json)" || { echo "cannot read compose config" >&2; exit 1; }
project="$(jq -er '.name | select(type == "string" and length > 0)' <<<"$compose_config")" || { echo "invalid compose project" >&2; exit 1; }
if [[ "$SOAK_CONTAINER_PREFIX" != "soak" ]]; then
  jq -e --arg prefix "$SOAK_CONTAINER_PREFIX" '
    .services as $services |
    (["src-a", "src-b", "meta", "s3mock", "http503", "proxy", "proxy-meta", "cp", "w1", "w2", "restore"] |
      all(.[]; $services[.].container_name == ($prefix + "-" + .))) and
    ($services.w1.environment.BINLOG_SERVER_CLUSTER_WORKER_ID == ($prefix + "-w1")) and
    ($services.w2.environment.BINLOG_SERVER_CLUSTER_WORKER_ID == ($prefix + "-w2"))
  ' <<<"$compose_config" >/dev/null || {
    echo "compose services do not match SOAK_CONTAINER_PREFIX" >&2; exit 1
  }
  if [[ "$FORWARD_INTERNAL" == "1" ]]; then
    jq -e --arg project "$project" '
      (.networks.default.internal == true) and
      ([.networks[]? | select(.internal != true or .external == true or
                               ((.name // "") | startswith($project + "_") | not))] | length == 0) and
      ([.services[].ports[]?] | length == 0) and
      ([.services[] | select((.network_mode // "") != "" and .network_mode != "none")] | length == 0)
    ' <<<"$compose_config" >/dev/null || {
      echo "internal forwarding requires private project networks and no published ports" >&2; exit 1
    }
  else
    jq -e --arg a "$SOAK_SRC_A_PORT" --arg b "$SOAK_SRC_B_PORT" --arg s3 "$SOAK_S3_PORT" \
    --arg ctrl "$SOAK_PROXY_CTRL_PORT" --arg src "$SOAK_PROXY_SRC_PORT" --arg api "$SOAK_API_PORT" \
    --arg meta "$SOAK_PROXY_META_PORT" --arg obj "$SOAK_PROXY_OBJ_PORT" \
    --arg w1 "$SOAK_W1_HEALTH_PORT" --arg w2 "$SOAK_W2_HEALTH_PORT" '
    .services as $s |
    def bound($name; $target; $port):
      [$s[$name].ports[]? | select(.target == $target and .published == $port and
                                  .host_ip == "127.0.0.1" and .protocol == "tcp")] | length == 1;
    bound("src-a"; 3306; $a) and bound("src-b"; 3306; $b) and bound("s3mock"; 9090; $s3) and
    bound("proxy"; 9999; $ctrl) and bound("proxy"; 23306; $src) and
    bound("proxy-meta"; 23316; $meta) and bound("proxy"; 29000; $obj) and
    bound("cp"; 8080; $api) and
    bound("w1"; 8081; $w1) and bound("w2"; 8081; $w2) and
    ([$s[].ports[]? | select(.host_ip != "127.0.0.1")] | length == 0)
    ' <<<"$compose_config" >/dev/null || {
      echo "compose published ports do not match isolated localhost endpoints" >&2; exit 1
    }
  fi
fi
[[ "$project" =~ ^[a-z0-9][a-z0-9_-]*$ && -d /tmp && -w /tmp ]] || { echo "invalid project or lock directory" >&2; exit 1; }
RUN_LOCK="/tmp/binlogserver-soak-${project}.lock"
if ! mkdir "$RUN_LOCK" 2>/dev/null; then
  echo "active or stale soak lock: $RUN_LOCK" >&2; exit 1
fi
trap 'rmdir "$RUN_LOCK" 2>/dev/null || true' EXIT
existing_volumes="$(docker volume ls --format '{{.Name}}')" || { echo "cannot list docker volumes" >&2; exit 1; }
declared_volumes="$(jq -r '(.volumes // {})[] | .name // empty' <<<"$compose_config")"
while IFS= read -r name; do
  [[ -n "$name" ]] || continue
  if grep -Fxq -- "$name" <<<"$existing_volumes"; then
    echo "refusing to reuse existing volume: $name" >&2; exit 1
  fi
done <<<"$declared_volumes"
existing_networks="$(docker network ls --format '{{.Name}}')" || { echo "cannot list docker networks" >&2; exit 1; }
declared_networks="$(jq -r '(.networks // {})[] | .name // empty' <<<"$compose_config")"
while IFS= read -r name; do
  [[ -n "$name" ]] || continue
  if grep -Fxq -- "$name" <<<"$existing_networks"; then
    echo "refusing to reuse existing network: $name" >&2; exit 1
  fi
done <<<"$declared_networks"
project_containers="$(docker ps -aq --filter "label=com.docker.compose.project=$project")" || { echo "cannot list compose containers" >&2; exit 1; }
[[ -z "$project_containers" ]] || { echo "refusing to reuse compose project: $project" >&2; exit 1; }
existing_containers="$(docker ps -a --format '{{.Names}}')" || { echo "cannot list docker containers" >&2; exit 1; }
declared_containers="$(jq -r '(.services // {})[] | .container_name // empty' <<<"$compose_config")"
while IFS= read -r name; do
  [[ -n "$name" ]] || continue
  if grep -Fxq -- "$name" <<<"$existing_containers"; then
    echo "refusing to reuse existing container: $name" >&2; exit 1
  fi
done <<<"$declared_containers"

if [[ "${SOAK_PREFLIGHT_ONLY:-0}" == "1" ]]; then
  echo "preflight passed: project=$project prefix=$SOAK_CONTAINER_PREFIX; disk isolation not yet verified"
  exit 0
fi

mkdir -p "$SOAK_WORK"/{snapshots,baseline,logs,restore}
jq -n --arg prefix "$SOAK_CONTAINER_PREFIX" --arg project "$project" \
  --arg s3 "${SOAK_S3_HTTP:-http://127.0.0.1:${SOAK_S3_PORT:-29001}}" \
  '{prefix: $prefix, project: $project, s3_http: $s3}' >"$SOAK_WORK/topology.json"
: >"$SOAK_WORK/metrics.tsv"; : >"$SOAK_WORK/appmetrics.tsv"; : >"$SOAK_WORK/health.tsv"; : >"$SOAK_WORK/injections.tsv"
: >"$SOAK_WORK/rotations.tsv"; : >"$SOAK_WORK/snapshots.tsv"; : >"$SOAK_WORK/checksums.tsv"; : >"$SOAK_WORK/lag.tsv"
for f in "${FLIST[@]}"; do printf '%s\t%s\n' "$f" "$FAULT_ROUNDS"; done >"$SOAK_WORK/injection-plan.tsv"
{ for ((i=1; i<=SNAP_N; i++)); do printf 's%s\n' "$i"; done; printf 'latest\nfinal\n'; } >"$SOAK_WORK/snapshot-plan.tsv"

dc() { docker compose -f "$COMPOSE" "$@"; }
S3_HTTP="${SOAK_S3_HTTP:-http://127.0.0.1:${SOAK_S3_PORT:-29001}}"
s3_keys() { # s3mock ignores signatures; unsigned list-type=2 is fine for tooling
  curl -fsS "$S3_HTTP/binlog-soak?list-type=2" | grep -o '<Key>[^<]*' | sed 's/<Key>//'
}
sql_a() { docker exec "$SOAK_CONTAINER_PREFIX-src-a" mysql -uroot -proot -N -B -e "$1"; }
src_now() { # the MySQL container the source link currently points at
  curl -fsS "$SOAK_PROXY_CTRL/status" | jq -r '.source.to' | sed 's/^a$/src-a/;s/^b$/src-b/'
}
sql_meta() { docker exec "$SOAK_CONTAINER_PREFIX-meta" mysql -uroot -proot -N -B -e "$1"; }
if printf '%(%s)T' -1 >/dev/null 2>&1; then
  ts() { printf '%(%s)T\n' -1; }
else
  ts() {
    # bash <4.2 has no %T: retry date briefly so a transient spawn failure never
    # feeds an empty expansion into (( )) — a fatal arithmetic error that would
    # silently kill a sampler and abort the run; 0 degrades the row, not the run
    local t i
    for i in 1 2 3 4 5 6 7 8 9 10; do
      t="$(date +%s 2>/dev/null)" && [[ "$t" =~ ^[0-9]+$ ]] && { printf '%s\n' "$t"; return 0; }
      sleep 0.2
    done
    printf '0\n'
  }
fi
log() { printf '[soak %s] %s\n' "$(date +%H:%M:%S)" "$*" | tee -a "$SOAK_WORK/logs/orchestrator.log"; }
TOKEN="${SOAK_API_TOKEN:-soak-token}"
AUTH=(-H "Authorization: Bearer $TOKEN")
api() { curl -fsS "${AUTH[@]}" "$API$1"; }
pause_run() {
  sleep "$1" &
  PAUSE_PID=$!
  wait "$PAUSE_PID" || true
  PAUSE_PID=""
}

cleanup() {
  rc=$?
  trap - EXIT INT TERM
  if [[ -n "${VERDICT_PID:-}" ]]; then
    kill -TERM -- "-$VERDICT_PID" 2>/dev/null || true
  fi
  for pid in $(jobs -pr); do
    case "$pid" in
      "${LOAD_PID:-}"|"${SAMPLE_PID:-}"|"${ROT_PID:-}"|"${INJECT_PID:-}"|"${FORWARD_PID:-}"|"${EVIDENCE_WATCH_PID:-}"|"${PAUSE_PID:-}"|"${VERDICT_PID:-}"|"${FLUSH_PID:-}") kill "$pid" 2>/dev/null || true ;;
    esac
  done
  for pid in "${LOAD_PID:-}" "${SAMPLE_PID:-}" "${ROT_PID:-}" "${INJECT_PID:-}" "${FORWARD_PID:-}" "${EVIDENCE_WATCH_PID:-}" "${PAUSE_PID:-}" "${VERDICT_PID:-}" "${FLUSH_PID:-}"; do
    [[ -z "$pid" ]] || wait "$pid" 2>/dev/null || true
  done
  if [[ "${VERDICT_TOKEN:-}" =~ ^[0-9a-f]{32}$ ]]; then
    if helpers="$(docker ps -q --filter "label=binlogserver.soak.verdict=$VERDICT_TOKEN")"; then
      for helper in $helpers; do
        [[ "$helper" =~ ^[0-9a-f]{12,64}$ ]] || continue
        docker stop -t 5 "$helper" >/dev/null || {
          echo "could not stop verdict helper $helper" >&2
          (( rc != 0 )) || rc=1
        }
      done
    else
      echo "could not list verdict helpers" >&2
      (( rc != 0 )) || rc=1
    fi
  fi
  if [[ -n "${VERDICT_PID:-}" ]]; then
    for role in restore src-a src-b meta; do
      case "$role" in
        restore) cid="${restore_id:-}" ;;
        src-a) cid="${src_a_id:-}" ;;
        src-b) cid="${src_b_id:-}" ;;
        meta) cid="${meta_id:-}" ;;
      esac
      [[ "$cid" =~ ^[0-9a-f]{64}$ ]] || continue
      identity="$(docker inspect -f '{{.Name}} {{index .Config.Labels "com.docker.compose.project"}}' "$cid" 2>/dev/null || true)"
      if [[ "$identity" == "/${SOAK_CONTAINER_PREFIX}-${role} ${project}" ]]; then
        docker stop -t 5 "$cid" >/dev/null || {
          echo "could not stop interrupted $role container" >&2
          (( rc != 0 )) || rc=1
        }
      else
        echo "$role container identity changed; not stopping it" >&2
      fi
    done
  fi
  [[ -z "${LOAD_BIN:-}" ]] || rm -f -- "$LOAD_BIN"
  if [[ "$KEEP_UP" != "1" ]]; then
    dc logs --no-color --tail=2000 cp w1 w2 >"$SOAK_WORK/logs/servers.log" 2>/dev/null || true
    dc down >/dev/null 2>&1 || true
  fi
  [[ -z "${RUN_LOCK:-}" ]] || rmdir "$RUN_LOCK" 2>/dev/null || true
  exit $rc
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# ---------- phase 0: topology ----------
# servers boot-validate the meta schema and exit while it is absent, so infra
# comes up first, migrate runs, and only then cp/w1/w2 start.
if [[ "$FORWARD_INTERNAL" == "1" ]]; then
  python3 "$ROOT_DIR/scripts/soak/internal_forward.py" "$SOAK_CONTAINER_PREFIX" \
    "$SOAK_SRC_A_PORT" "$SOAK_SRC_B_PORT" "$SOAK_S3_PORT" "$SOAK_PROXY_CTRL_PORT" \
    "$SOAK_PROXY_SRC_PORT" "$SOAK_API_PORT" "$SOAK_W1_HEALTH_PORT" "$SOAK_W2_HEALTH_PORT" \
    >"$SOAK_WORK/logs/internal-forward.log" 2>&1 &
  FORWARD_PID=$!
  forward_ready=0
  for _ in $(seq 1 50); do
    if grep -Fxq READY "$SOAK_WORK/logs/internal-forward.log"; then forward_ready=1; break; fi
    kill -0 "$FORWARD_PID" 2>/dev/null || break
    sleep 0.1
  done
  (( forward_ready )) || { log "internal forwarder failed to start"; exit 1; }
  log "internal forwarder ready"
fi
log "phase0: compose up (infra)"
dc up -d --build --wait src-a src-b meta s3mock proxy proxy-meta http503 restore
curl -fsS -X PUT "$S3_HTTP/binlog-soak" >/dev/null 2>&1 || true # create if absent; s3mock ignores auth
curl -fsS "$S3_HTTP/binlog-soak?list-type=2" >/dev/null || { log "s3mock bucket probe failed"; exit 1; }
curl -fsS "$SOAK_PROXY_CTRL/status" | tee "$SOAK_WORK/proxy-status.json"

# ---------- phase 1: replication + task ----------
log "phase1: source schema, src-b replica, meta migrate, baseline dump"
sql_a "CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY 'replpass'; GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'repl'@'%'; CREATE DATABASE IF NOT EXISTS soak;"
docker exec "$SOAK_CONTAINER_PREFIX-src-b" mysql -uroot -proot -e "CHANGE REPLICATION SOURCE TO SOURCE_HOST='src-a',SOURCE_USER='repl',SOURCE_PASSWORD='replpass',SOURCE_AUTO_POSITION=1,GET_SOURCE_PUBLIC_KEY=1; START REPLICA;"
replica_ready=0
for i in $(seq 1 60); do
  if state="$(docker exec "$SOAK_CONTAINER_PREFIX-src-b" mysql -uroot -proot -e "SHOW REPLICA STATUS\G" 2>/dev/null)" &&
    awk '
      $1 ~ /^(Replica|Slave)_IO_Running:$/ { io++; if (NF != 2 || $2 != "Yes") bad=1 }
      $1 ~ /^(Replica|Slave)_SQL_Running:$/ { sql++; if (NF != 2 || $2 != "Yes") bad=1 }
      END { exit !(io == 1 && sql == 1 && !bad) }
    ' <<<"$state"; then
    replica_ready=1
    break
  fi
  sleep 2
done
(( replica_ready )) || { log "source-b replica IO/SQL threads did not become ready"; exit 1; }

sql_meta "CREATE DATABASE IF NOT EXISTS soak_meta;"
# s3mock has no auto-create: without the bucket every upload fails with
# NoSuchBucket and the minio-* fault evidence degenerates to noise.
curl -fsS -X PUT "${SOAK_S3_HTTP:-http://127.0.0.1:${SOAK_S3_PORT:-29001}}/binlog-soak" >/dev/null 2>&1 || true
dc run --rm -T --entrypoint migrate -v "$ROOT_DIR/migrations:/migrations:ro" cp up --path /migrations --dsn "root:root@tcp(meta:3306)/soak_meta?parseTime=true" >>"$SOAK_WORK/logs/migrate.log" 2>&1
log "phase1b: servers up"
dc up -d --build --wait cp w1 w2
restore_id="$(docker inspect -f '{{.Id}}' "$SOAK_CONTAINER_PREFIX-restore")"
[[ "$restore_id" =~ ^[[:xdigit:]]{64}$ ]] || { log "invalid restore container identity"; exit 1; }
src_a_id="$(docker inspect -f '{{.Id}}' "$SOAK_CONTAINER_PREFIX-src-a")"
src_b_id="$(docker inspect -f '{{.Id}}' "$SOAK_CONTAINER_PREFIX-src-b")"
meta_id="$(docker inspect -f '{{.Id}}' "$SOAK_CONTAINER_PREFIX-meta")"
for cid in "$src_a_id" "$src_b_id" "$meta_id"; do
  [[ "$cid" =~ ^[0-9a-f]{64}$ ]] || { log "invalid source or metadata container identity"; exit 1; }
done
printf '%s\n' "$restore_id" >"$SOAK_WORK/restore-container.id"

# baseline PITR point: --set-gtid-purged embeds the consistent start GTID in
# the dump itself; the verdict restores from this exact point.
docker exec "$SOAK_CONTAINER_PREFIX-src-a" mysqldump -uroot -proot --single-transaction --source-data=2 \
  --set-gtid-purged=ON --databases soak >"$SOAK_WORK/baseline/baseline.sql"
BASE_GTID="$(grep -oE "GTID_PURGED=[^;]+" "$SOAK_WORK/baseline/baseline.sql" | head -1 | sed "s/.*'\(.*\)'.*/\1/;s/GTID_PURGED=//;s/'//g")"
[[ -n "$BASE_GTID" ]] || { log "no baseline GTID in dump"; exit 1; }
printf '%s\n' "$BASE_GTID" >"$SOAK_WORK/baseline/gtid.txt"
for source in a b; do
  uuid="$(docker exec "$SOAK_CONTAINER_PREFIX-src-$source" mysql -uroot -proot -Nse "SELECT @@GLOBAL.SERVER_UUID" | tr -d ' \r\n' | tr '[:upper:]' '[:lower:]')"
  [[ "$uuid" =~ ^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$ ]] || {
    log "invalid source-$source UUID"; exit 1
  }
  printf '%s\n' "$uuid" >"$SOAK_WORK/baseline/source-$source-uuid.txt"
done
[[ "$(cat "$SOAK_WORK/baseline/source-a-uuid.txt")" != "$(cat "$SOAK_WORK/baseline/source-b-uuid.txt")" ]] || {
  log "source UUIDs are not distinct"; exit 1
}
docker exec "$SOAK_CONTAINER_PREFIX-src-b" mysql -uroot -proot -r -Nse "SELECT @@GLOBAL.GTID_EXECUTED" \
  >"$SOAK_WORK/baseline/source-b-gtid.txt"

# GTID start at the baseline point: the task captures every transaction the
# baseline lacks, so baseline dump + captured binlogs replay exactly. LATEST
# would leave an unverifiable hole between baseline and task start.
log "create task (source via proxy:23306, GTID from baseline)"
GTID_JSON="$(printf '%s' "$BASE_GTID" | tr -d ' \n\r')"
RESP="$(curl -fsS "${AUTH[@]}" -X POST "$API/api/tasks" -H 'content-type: application/json' -d "{
  \"cluster_key\": \"soak\",
  \"name\": \"soak\",
  \"source\": {\"host\": \"proxy\", \"port\": 23306, \"user\": \"repl\", \"password\": \"replpass\", \"flavor\": \"mysql\", \"server_id\": 950001},
  \"storage\": {\"retention_days\": 7},
  \"start\": {\"mode\": \"GTID\", \"gtid_set\": \"$GTID_JSON\"}
}")"
printf '%s\n' "$RESP" >"$SOAK_WORK/task-create.json"
TASK_ID="$(printf '%s' "$RESP" | jq -r '.id // empty')"
[[ -n "$TASK_ID" ]] || { log "task create failed: $RESP"; exit 1; }
curl -fsS "${AUTH[@]}" -X POST "$API/api/tasks/$TASK_ID/start" >/dev/null
export SOAK_TASK_ID="$TASK_ID" SOAK_INJECTIONS="$SOAK_WORK/injections.tsv"
for i in $(seq 1 90); do
  st="$(api "/api/tasks/$TASK_ID" | jq -r '.state // "?"')"
  [[ "$st" == "RUNNING" ]] && break
  sleep 2
done
[[ "$st" == "RUNNING" ]] || { log "task never ran ($st)"; exit 1; }
log "task RUNNING owner=$(api "/api/tasks/$TASK_ID" | jq -r .owner_worker_id)"

# clock injection owns a private VM worker: build its rootfs/disks/configs once
# so each clock round only boots, injects, and powers off — artifacts are the
# verified manifest + pinned base; prepare fails closed before phase3 starts
if (( CLOCK_IN_SET )); then
  export SOAK_RUN_ID="${SOAK_RUN_ID:-$(openssl rand -hex 3)}"
  python3 "$ROOT_DIR/scripts/soak/vmworker/vmworker.py" prepare || {
    log "clock VM preparation failed"; exit 1; }
  log "clock VM prepared (run=$SOAK_RUN_ID)"
fi

# ---------- phase 2: load + background samplers ----------
log "phase2: load tps=$TPS conns=${SOAK_CONNS:-32} until +${DUR}s"
LOAD_BIN="$(mktemp "${TMPDIR:-/tmp}/binlog-soak-load.XXXXXX")"
( cd "$ROOT_DIR" && go build -o "$LOAD_BIN" ./scripts/soak/load.go )
LOAD_START="$(ts)"
END_TS=$(( LOAD_START + DUR ))
printf '%s\t%s\n' "$LOAD_START" "$END_TS" >"$SOAK_WORK/run-window.tsv"
EVIDENCE_MARKER="$(mktemp "$SOAK_WORK/.soak-evidence.XXXXXX")"
# -until overshoots the window by 5s: the driver exits the instant Unix()
# reaches its target, so an exact -until reports elapsed=DUR-1 and the
# duration gate sees a shortfall that never existed (a34). 5s of extra load
# lands inside the settle margin and costs nothing.
"$LOAD_BIN" -dsn "root:root@tcp($SRC_DSN_HOST:$SRC_DSN_PORT)/soak" \
  -tps "$TPS" -conns "${SOAK_CONNS:-32}" -maxrows 100000 -ddl_every 45s -until "$((END_TS + 5))" \
  >"$SOAK_WORK/load.log" 2>&1 &
LOAD_PID=$!

# resource + health sampler, 10s cadence. set +e: a single failed tick (empty
# grep result, exec failure under load) must degrade to a bad row, not exit —
# the watchdog reads any subshell death as lost evidence and aborts the run.
# Each tick's work runs in parallel branches and the loop sleeps to the next
# wall-clock 10s boundary: serial work + trailing sleep drifted cadence to
# ~12-15s and a34 lost ~15% of coverage buckets (fail-closed on sampling).
# df replaces `du -sb`: walking a ~90GiB /data inside the container took
# seconds-to-minutes under load; statfs answers instantly with the same
# growth signal.
( set +e
  while (( $(ts) < END_TS )); do
    now="$(ts)"
    (
      for node in "cp:$API/metrics" "w1:${SOAK_W1_METRICS:-http://127.0.0.1:${SOAK_W1_HEALTH_PORT:-18081}}/metrics" "w2:${SOAK_W2_METRICS:-http://127.0.0.1:${SOAK_W2_HEALTH_PORT:-18082}}/metrics"; do
        (
          name="${node%%:*}"; url="${node#*:}"
          m="$(curl -fsS "${AUTH[@]}" --max-time 6 "$url" 2>/dev/null || true)"
          [[ -z "$m" ]] && exit 0
          g="$(grep -E '^go_goroutines ' <<<"$m" | awk '{print $2}')"
          r="$(grep -E '^process_resident_memory_bytes ' <<<"$m" | awk '{print $2}')"
          f="$(grep -E '^process_open_fds ' <<<"$m" | awk '{print $2}')"
          printf '%s\t%s\t%s\t%s\t%s\n' "$now" "$name" "${g:-}" "${r:-}" "${f:-}" >>"$SOAK_WORK/metrics.tsv"
          if [[ "$name" == "cp" ]]; then
            # monotonic app counters: durable fault evidence even after recovery
            uf="$(grep -E '^binlog_server_upload_failures_total' <<<"$m" | awk '{s+=$NF} END{print s+0}')"
            sw="$(grep -E '^binlog_server_source_switchovers' <<<"$m" | awk '{s+=$NF} END{print s+0}')"
            # replication_lag_seconds (now - LastEventAt) is the honest signal
            # for a degraded-but-alive source link: netem slows the dump and
            # the lag gauge rises without any hard-failure finding firing.
            lg="$(grep -E '^binlog_server_replication_lag_seconds' <<<"$m" | awk '{s+=$NF} END{print s+0}')"
            printf '%s\tbinlog_server_upload_failures_total\t%s\n' "$now" "${uf:-0}" >>"$SOAK_WORK/appmetrics.tsv"
            printf '%s\tbinlog_server_source_switchovers\t%s\n' "$now" "${sw:-0}" >>"$SOAK_WORK/appmetrics.tsv"
            printf '%s\tbinlog_server_replication_lag_seconds\t%s\n' "$now" "${lg:-0}" >>"$SOAK_WORK/appmetrics.tsv"
          fi
        ) &
      done
      for w in "$SOAK_CONTAINER_PREFIX-w1" "$SOAK_CONTAINER_PREFIX-w2"; do
        (
          du="$(docker exec "$w" sh -c 'df -B1 /data 2>/dev/null | awk "NR==2{print \$3}"' 2>/dev/null || true)"
          [[ "$du" =~ ^[0-9]+$ ]] || exit 0
          printf '%s\tdisk\t%s\t%s\n' "$now" "$w" "$du" >>"$SOAK_WORK/metrics.tsv"
        ) &
      done
      wait
    ) &
    (
      h="$(curl -fsS "${AUTH[@]}" -o /dev/null -w '%{http_code}' --max-time 6 "$API/api/health" 2>/dev/null || echo 000)"
      open_crit="$(curl -fsS "${AUTH[@]}" --max-time 6 "$API/api/findings?status=open&severity=CRITICAL&limit=200" 2>/dev/null | jq '[.[] | select(.severity=="CRITICAL")] | length' 2>/dev/null || echo -1)"
      st_now="$(curl -fsS "${AUTH[@]}" --max-time 6 "$API/api/tasks/$TASK_ID" 2>/dev/null | jq -r '.state // "?"' 2>/dev/null || echo '?')"
      printf '%s\t%s\t%s\t%s\n' "$now" "$h" "$open_crit" "$st_now" >>"$SOAK_WORK/health.tsv"
    ) &
    (
      # capture lag evidence: source gtid_executed vs durable checkpoint
      # gtid_set. Independent of the product's own delay_seconds — verdict
      # derives the catch-up time from this series.
      lag_src="$(src_now || true)"
      lag_sg="$(docker exec "$SOAK_CONTAINER_PREFIX-$lag_src" mysql -uroot -proot -r -N -B \
        -e 'SELECT @@GLOBAL.GTID_EXECUTED' 2>/dev/null | tr -d '[:space:]' || true)"
      lag_cg="$(api "/api/tasks/$TASK_ID/checkpoint" 2>/dev/null | jq -rj '.gtid_set // ""' 2>/dev/null | tr -d '[:space:]' || true)"
      printf '%s\t%s\t%s\t%s\n' "$now" "$lag_src" "${lag_sg:-?}" "${lag_cg:-?}" >>"$SOAK_WORK/lag.tsv"
    ) &
    wait
    # wake at the next wall-clock 10s boundary (10-(ts%10) ∈ 1..10)
    sleep $(( 10 - ($(ts) % 10) ))
  done
) &
SAMPLE_PID=$!

# binlog rotation <= every 5 min per ADR. set +e for the same reason as the sampler.
( set +e
  while (( $(ts) < END_TS )); do
    # retry inside the period: a transient FLUSH failure (e.g. ERROR 1040 under
    # connection pressure) must not fabricate a rotation gap — only a full
    # period without a successful FLUSH counts against the checker.
    ok=0
    deadline=$(( $(ts) + ROTATE_SEC ))
    while (( ok == 0 && $(ts) < deadline )); do
      docker exec "$SOAK_CONTAINER_PREFIX-$(src_now)" mysql -uroot -proot \
        -e "FLUSH BINARY LOGS;" >/dev/null 2>&1 && ok=1 || sleep 10
    done
    (( ok )) && printf '%s\n' "$(ts)" >>"$SOAK_WORK/rotations.tsv"
    sleep "$ROTATE_SEC"
  done
) &
ROT_PID=$!

# Source binlog archive: copy each source's completed files before MySQL can
# purge them (expire policy or the switchover-purged fault), gzipped — a 24h
# run archives ~150GiB raw and gzip keeps it near a third of that on the
# host disk (a41's diskfull lesson). The verdict's source_event_compare reads
# SOAK_WORK/source-archive — captured content is proven faithful against the
# source's own bytes, not a PITR replay model (ck0030); verdict.py decodes
# .gz through zcat|mysqlbinlog -. The index's last entry is the active file
# and is skipped; the post-run sweep copies it once the load has stopped. A
# file purged between polls is reported unverifiable by the coverage
# fraction, never guessed.
ARCHIVE_SEC="${SOAK_ARCHIVE_SEC:-5}"
export SOAK_SOURCE_ARCHIVE_DIR="$SOAK_WORK/source-archive"
( set +e
  mkdir -p "$SOAK_WORK/source-archive/src-a" "$SOAK_WORK/source-archive/src-b"
  while (( $(ts) < END_TS )); do
    for s in a b; do
      idx="$SOAK_CONTAINER_PREFIX-src-$s"
      docker exec "$idx" sh -c 'head -n -1 /var/lib/mysql/mysql-bin.index 2>/dev/null' |
        while read -r f; do
          b="$(basename "$f")"; d="$SOAK_WORK/source-archive/src-$s/$b.gz"
          [[ -s "$d" ]] && continue
          docker exec "$idx" cat "/var/lib/mysql/$b" 2>/dev/null | gzip >"$d.tmp" \
            && mv -f "$d.tmp" "$d" || rm -f "$d.tmp"
        done
    done
    sleep "$ARCHIVE_SEC"
  done
  # final sweep: load has stopped, so overwrite every file still in the
  # source index with its final bytes. The in-loop archive only wrote each
  # name once (the active file then was still growing), which left the last
  # file short and forced source_event_compare to report the post-archive
  # tail as unverifiable. Purged files are no longer in the index, so their
  # earlier archive copy is kept as the only evidence.
  for s in a b; do
    idx="$SOAK_CONTAINER_PREFIX-src-$s"
    docker exec "$idx" sh -c 'cat /var/lib/mysql/mysql-bin.index 2>/dev/null' |
      while read -r f; do
        b="$(basename "$f")"; d="$SOAK_WORK/source-archive/src-$s/$b.gz"
        docker exec "$idx" cat "/var/lib/mysql/$b" 2>/dev/null | gzip >"$d.tmp" \
          && mv -f "$d.tmp" "$d" || rm -f "$d.tmp"
      done
  done
) &
ARCHIVE_PID=$!

# optional: periodically flush the guest page/inode caches so virtiofs releases
# the host-side fds it pins on guest-deleted files; without this, worker disks
# backed by sparse dmgs fill with phantom usage over a long run. Off by
# default; native filesystems and named volumes do not need it.
FLUSH_IMAGE="$(docker inspect -f '{{.Image}}' "$SOAK_CONTAINER_PREFIX-w1" 2>/dev/null || true)"
if [[ "${SOAK_CACHE_FLUSH_SEC:-0}" =~ ^[1-9][0-9]*$ && "$FLUSH_IMAGE" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  ( set +e
    while (( $(ts) < END_TS )); do
      sleep "$SOAK_CACHE_FLUSH_SEC"
      docker run --rm --privileged --entrypoint sh "$FLUSH_IMAGE" \
        -c 'sync; echo 3 > /proc/sys/vm/drop_caches' >/dev/null 2>&1 || true
    done
  ) &
  FLUSH_PID=$!
  log "virtiofs cache flusher pid=$FLUSH_PID every ${SOAK_CACHE_FLUSH_SEC}s"
fi
log "background load_pid=$LOAD_PID sampler_pid=$SAMPLE_PID rotation_pid=$ROT_PID"

# Append-only evidence files are identity-checked, not just existence-checked:
# a deleted file can be recreated by the next sampler append inside one
# watchdog interval, hiding the loss of every sample written before it.
for rel in metrics.tsv appmetrics.tsv health.tsv injections.tsv rotations.tsv \
  lag.tsv snapshots.tsv load.log; do
  [[ -f "$SOAK_WORK/$rel" ]] || : >"$SOAK_WORK/$rel"
done
EVIDENCE_INODES="$(
  for rel in metrics.tsv appmetrics.tsv health.tsv injections.tsv rotations.tsv \
    lag.tsv snapshots.tsv load.log; do
    printf '%s %s\n' "$(stat -f %i "$SOAK_WORK/$rel")" "$rel"
  done
)"

ORCHESTRATOR_PID=$$
( set +e
  while (( $(ts) < END_TS )); do
    for path in "$EVIDENCE_MARKER" "$SOAK_WORK/topology.json" "$SOAK_WORK/restore-container.id" \
      "$SOAK_WORK/run-window.tsv" "$SOAK_WORK/injection-plan.tsv" "$SOAK_WORK/snapshot-plan.tsv" \
      "$SOAK_WORK/baseline/baseline.sql" "$SOAK_WORK/baseline/gtid.txt" \
      "$SOAK_WORK/baseline/source-a-uuid.txt" "$SOAK_WORK/baseline/source-b-uuid.txt" \
      "$SOAK_WORK/baseline/source-b-gtid.txt" "$SOAK_WORK/metrics.tsv" "$SOAK_WORK/appmetrics.tsv" \
      "$SOAK_WORK/health.tsv" "$SOAK_WORK/injections.tsv" "$SOAK_WORK/rotations.tsv" "$SOAK_WORK/lag.tsv" \
      "$SOAK_WORK/snapshots.tsv" "$SOAK_WORK/load.log" "$SOAK_WORK/logs/orchestrator.log" \
      "$ROOT_DIR/scripts/soak/run-soak.sh" "$ROOT_DIR/scripts/soak/inject.sh" \
      "$ROOT_DIR/scripts/soak/verdict.py"; do
      if [[ ! -f "$path" ]]; then
        printf 'evidence or harness file missing during run: %s\n' "$path" >&2
        kill -TERM "$LOAD_PID" 2>/dev/null || true
        kill -TERM "$ORCHESTRATOR_PID" 2>/dev/null || true
        exit 1
      fi
    done
    if [[ ! -d "$SOAK_WORK/snapshots" ]]; then
      printf 'evidence snapshots directory missing during run\n' >&2
      kill -TERM "$LOAD_PID" 2>/dev/null || true
      kill -TERM "$ORCHESTRATOR_PID" 2>/dev/null || true
      exit 1
    fi
    while read -r ino rel; do
      [[ -n "$ino" && -n "$rel" ]] || continue
      if [[ "$(stat -f %i "$SOAK_WORK/$rel" 2>/dev/null)" != "$ino" ]]; then
        printf 'append-only evidence file replaced during run: %s\n' "$rel" >&2
        kill -TERM "$LOAD_PID" 2>/dev/null || true
        kill -TERM "$ORCHESTRATOR_PID" 2>/dev/null || true
        exit 1
      fi
    done <<<"$EVIDENCE_INODES"
    for pid in "$LOAD_PID" "$SAMPLE_PID" "$ROT_PID"; do
      if ! kill -0 "$pid" 2>/dev/null; then
        printf 'evidence collection process exited during run: %s\n' "$pid" >&2
        kill -TERM "$LOAD_PID" 2>/dev/null || true
        kill -TERM "$ORCHESTRATOR_PID" 2>/dev/null || true
        exit 1
      fi
    done
    sleep 2
  done
) &
EVIDENCE_WATCH_PID=$!

# ---------- snapshot helper ----------
snapshot() { # label
  local n="$1"
  local out="$SOAK_WORK/snapshots/$n"
  mkdir "$out" || { log "snapshot $n already exists or cannot be created"; return 1; }
  local sc; sc="$(src_now)"
  docker exec "$SOAK_CONTAINER_PREFIX-$sc" mysql -uroot -proot -N -B -e "
    FLUSH TABLES WITH READ LOCK;
    SELECT @@GLOBAL.GTID_EXECUTED;
    SHOW MASTER STATUS;
    CHECKSUM TABLE soak.t;
    UNLOCK TABLES;" >"$out/locked.txt" 2>"$out/locked.err" || { log "snapshot $n lock failed"; return 1; }
  printf '%s\n' "$sc" >"$out/source.txt"
  local master_file master_pos gset chk
  gset="$(sed -n 1p "$out/locked.txt")"
  master_file="$(awk 'NR==2{print $1}' "$out/locked.txt")"
  master_pos="$(awk 'NR==2{print $2}' "$out/locked.txt")"
  chk="$(awk 'NR==3{print $NF}' "$out/locked.txt")"
  local snapshot_ts; snapshot_ts="$(ts)"
  printf '%s\n' "$gset" >"$out/gtid_executed.txt"
  api "/api/tasks/$TASK_ID/checkpoint" >"$out/checkpoint.json" 2>/dev/null || {
    log "snapshot $n checkpoint unavailable"; return 1
  }
  s3_keys >"$out/objects.txt" 2>/dev/null || {
    log "snapshot $n object listing unavailable"; return 1
  }
  local owner wfiles
  owner="$(api "/api/tasks/$TASK_ID" | jq -er '.owner_worker_id | strings')" || {
    log "snapshot $n owner unavailable"; return 1
  }
  case "$owner" in "$SOAK_CONTAINER_PREFIX-w1"|"$SOAK_CONTAINER_PREFIX-w2") ;; *) log "invalid snapshot owner $owner"; return 1 ;; esac
  if ! { docker exec "$owner" sh -c 'ls -lR /data' 2>/dev/null \
    || { wfiles="$(mktemp -d "$out/wfiles.XXXXXX")" && docker cp "$owner:/data/." "$wfiles" 2>/dev/null && ls -lR "$wfiles"; }; } >"$out/worker-files.txt" 2>/dev/null; then
    log "snapshot $n worker files unavailable"; return 1
  fi
  printf '%s\n' "$owner" >"$out/owner.txt"
  printf '%s\t%s\t%s\t%s\t%s\n' "$snapshot_ts" "$n" "$master_file" "$master_pos" "$chk" >>"$SOAK_WORK/snapshots.tsv"
  log "snapshot $n at $master_file:$master_pos checksum=$chk"
}

# ---------- phase 3: timed snapshots + fault schedule ----------
snapshot_times=()
if (( DUR >= 1800 )); then
  step=$(( (DUR - 600) / (SNAP_N + 1) ))
  for i in $(seq 1 "$SNAP_N"); do
    jitter=$(( RANDOM % (step / 4 + 1) ))
    snapshot_times+=($(( $(ts) + i * step + jitter )))
  done
fi

next_fault_idx=0; next_fault_at=0
log "phase3: run for ${DUR}s; faults=${#FLIST[@]}x$FAULT_ROUNDS gap=${GAP}s snaps=$SNAP_N"
pause_run "${SOAK_WARMUP_SEC:-120}"

while (( $(ts) < END_TS )); do
  if [[ "$FORWARD_INTERNAL" == "1" ]] && ! kill -0 "$FORWARD_PID" 2>/dev/null; then
    log "internal forwarder exited during the run"; exit 1
  fi
  now=$(ts)
  if ((${#snapshot_times[@]} > 0)) && (( now >= snapshot_times[0] )); then
    # never freeze evidence mid-clock-window: while the task is owned by the
    # private VM worker, docker-exec/cp paths cannot reach it — defer the slot
    owner_now="$(api "/api/tasks/$TASK_ID" | jq -r '.owner_worker_id // ""' 2>/dev/null || echo '')"
    case "$owner_now" in
      "$SOAK_CONTAINER_PREFIX-w1"|"$SOAK_CONTAINER_PREFIX-w2")
        idx=$(( SNAP_N - ${#snapshot_times[@]} + 1 ))
        snapshot "s$idx" || true
        snapshot_times=("${snapshot_times[@]:1}")
        continue ;;
      *) log "snapshot deferred: owner ${owner_now:-none}" ;;
    esac
  fi
  if (( next_fault_idx < ${#FLIST[@]} * FAULT_ROUNDS && now >= next_fault_at )); then
    st="$(api "/api/tasks/$TASK_ID" | jq -r '.state // "?"' 2>/dev/null || echo '?')"
    h="$(curl -fsS "${AUTH[@]}" -o /dev/null -w '%{http_code}' --max-time 4 "$API/api/health" 2>/dev/null || echo 000)"
    if [[ "$st" != "RUNNING" || "$h" != "200" ]]; then
      pause_run 10
      continue
    fi
    f="${FLIST[$(( next_fault_idx % ${#FLIST[@]} ))]}"
    log "inject $f (round $(( next_fault_idx / ${#FLIST[@]} + 1 )))"
    bash "$ROOT_DIR/scripts/soak/inject.sh" "$f" "${SOAK_FAULT_DUR_SEC:-60}" >>"$SOAK_WORK/logs/inject.log" 2>&1 &
    INJECT_PID=$!
    if wait "$INJECT_PID"; then
      :
    else
      log "inject $f failed (rc=$?)"
    fi
    INJECT_PID=""
    next_fault_at=$(( $(ts) + GAP ))
    (( next_fault_idx++ )) || true
    continue
  fi
  pause_run 15
done
snapshot "latest" || true

# ---------- phase 4: settle + verdict ----------
log "phase4: settle"
wait "$LOAD_PID" || true
tail -3 "$SOAK_WORK/load.log" | tee -a "$SOAK_WORK/logs/orchestrator.log"
docker exec "$SOAK_CONTAINER_PREFIX-$(src_now)" mysql -uroot -proot -e "FLUSH BINARY LOGS;"
sleep "${SOAK_SETTLE_SEC:-90}"
snapshot "final" || true
# Durable metadata snapshot: the verdict may run hours after settle and the
# meta container can die in between (a34 read task_findings live and got
# "cannot read"). Dump the same rows the verdict queries, after the settle
# window so late-resolving findings are captured; it prefers live but falls
# back to these files.
mkdir -p "$SOAK_WORK/db-dump"
docker exec "$SOAK_CONTAINER_PREFIX-meta" mysql -uroot -proot -N -B -e \
  "SELECT task_id,kind,subject,UNIX_TIMESTAMP(first_seen),COALESCE(UNIX_TIMESTAMP(resolved_at),0) FROM soak_meta.task_findings" \
  >"$SOAK_WORK/db-dump/task_findings.tsv" 2>/dev/null || true
docker exec "$SOAK_CONTAINER_PREFIX-meta" mysql -uroot -proot -N -B -e \
  "SELECT task_id,event_type,message,UNIX_TIMESTAMP(event_time) FROM soak_meta.task_events WHERE event_type IN ('FINDING_REPORTED','FINDING_RESOLVED','SOURCE_SWITCHOVER','TASK_START_DISPATCHED','TASK_START_REQUESTED','STARTED','RUNNING','TASK_RUNNER_ERROR','TASK_RETRYING','TASK_FAILED','TASK_LEASE_DEGRADED','TASK_LEASE_LOST','TASK_RUNNING')" \
  >"$SOAK_WORK/db-dump/task_events.tsv" 2>/dev/null || true
kill "$SAMPLE_PID" "$ROT_PID" 2>/dev/null || true

log "phase5: verdict"
# Isolate replay descendants so an interrupt can stop the whole verifier.
VERDICT_TOKEN="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
export SOAK_VERDICT_TOKEN="$VERDICT_TOKEN"
python3 -c 'import os, sys; os.setsid(); os.execv(sys.executable, [sys.executable, "-u", *sys.argv[1:]])' \
  "$ROOT_DIR/scripts/soak/verdict.py" "$SOAK_WORK" >"$SOAK_WORK/report.md" &
VERDICT_PID=$!
if wait "$VERDICT_PID"; then rc=0; else rc=$?; fi
# A verifier killed by a signal may leave Docker clients or replay children alive.
(( rc >= 128 )) || VERDICT_PID=""
cat "$SOAK_WORK/report.md"
log "done rc=$rc work=$SOAK_WORK"
exit "$rc"
