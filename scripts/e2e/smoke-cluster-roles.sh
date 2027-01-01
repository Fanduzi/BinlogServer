#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE_FILE="$ROOT_DIR/deploy/e2e/docker-compose.yml"
API="${E2E_API:-http://127.0.0.1:18080}"
DATA_DIR="${E2E_DATA_DIR:-$ROOT_DIR/tmp/e2e/data-cluster-roles-$(date +%s)}"
WORKER_ID="${E2E_WORKER_ID:-e2e-worker-1}"
WORKER_OFFLINE_WAIT_SEC="${E2E_WORKER_OFFLINE_WAIT_SEC:-20}"
WORKER_HEALTH_ADDR="${E2E_WORKER_HEALTH_ADDR:-127.0.0.1:18081}"

RUN_TAG="$(date +%s)"
CONTROL_LOG="${E2E_CONTROL_LOG:-/tmp/binlog-server-e2e-control-${RUN_TAG}.log}"
WORKER_LOG="${E2E_WORKER_LOG:-/tmp/binlog-server-e2e-worker-${RUN_TAG}.log}"

CONTROL_PID=""
WORKER_PID=""
CHECKPOINT_HTTP_CODE=""
CHECKPOINT_HTTP_BODY=""
SEALED_PATH=""
STASHED_PATH=""
BACKUP_SEALED_PATH=""

source "$ROOT_DIR/scripts/e2e/lib-migration.sh"
MYSQL57_PORT="$E2E_MYSQL57_PORT"
META_DSN="$(e2e_meta_dsn direct)"

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || { echo "missing command: $1" >&2; exit 1; }
}

need_cmd curl
need_cmd docker
need_cmd jq
e2e_ensure_meta_schema "$ROOT_DIR" "$META_DSN"

cleanup() {
  local rc=$?
  if [[ -n "$BACKUP_SEALED_PATH" && -f "$BACKUP_SEALED_PATH" && -n "$SEALED_PATH" ]]; then
    cp "$BACKUP_SEALED_PATH" "$SEALED_PATH" >/dev/null 2>&1 || true
  fi
  if [[ -n "$STASHED_PATH" && -f "$STASHED_PATH" && -n "$SEALED_PATH" ]]; then
    mv "$STASHED_PATH" "$SEALED_PATH" >/dev/null 2>&1 || true
  fi
  if [[ "$rc" -ne 0 ]]; then
    echo "===== worker log tail =====" >&2
    tail -n 120 "$WORKER_LOG" >&2 2>/dev/null || true
    echo "===== control-plane log tail =====" >&2
    tail -n 60 "$CONTROL_LOG" >&2 2>/dev/null || true
  fi
  if [[ -n "$WORKER_PID" ]]; then
    kill "$WORKER_PID" >/dev/null 2>&1 || true
    wait "$WORKER_PID" >/dev/null 2>&1 || true
  fi
  if [[ -n "$CONTROL_PID" ]]; then
    kill "$CONTROL_PID" >/dev/null 2>&1 || true
    wait "$CONTROL_PID" >/dev/null 2>&1 || true
  fi
  if [[ "$WORKER_TMPFS" == "1" ]]; then
    mountpoint -q "$DATA_DIR/worker" && sudo -n umount -l "$DATA_DIR/worker" || true
  fi
}
trap cleanup EXIT

# The worker's data_dir rides a small tmpfs so the A5 cluster-owner cell can
# fill it. When passwordless sudo is missing the cell is skipped and the
# worker just uses the plain directory.
WORKER_TMPFS=0
if sudo -n true 2>/dev/null; then
  mkdir -p "$DATA_DIR/worker"
  if sudo -n mount -t tmpfs -o "size=30m,uid=$(id -u),gid=$(id -g)" tmpfs "$DATA_DIR/worker" 2>/dev/null; then
    WORKER_TMPFS=1
    echo "[cluster-roles] worker data_dir on a 30MB tmpfs: $DATA_DIR/worker"
  fi
fi

wait_control_plane_ready() {
  for _ in {1..120}; do
    if curl -fsS "$API/healthz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "control-plane not ready in time" >&2
  cat "$CONTROL_LOG" >&2 || true
  return 1
}

start_control_plane() {
  local cp_data_dir="$DATA_DIR/control-plane"
  mkdir -p "$cp_data_dir"

  BINLOG_SERVER_MODE="cluster" \
  BINLOG_SERVER_CLUSTER_ROLE="control-plane" \
  BINLOG_SERVER_LISTEN_ADDR="127.0.0.1:18080" \
  BINLOG_SERVER_DATA_DIR="$cp_data_dir" \
  BINLOG_SERVER_META_DSN="$META_DSN" \
  BINLOG_SERVER_HEALTH_SWEEP_INTERVAL_SEC="${E2E_HEALTH_SWEEP_SEC:-2}" \
  BINLOG_SERVER_VERIFY_EVERY_SEC="${E2E_VERIFY_EVERY_SEC:-2}" \
  BINLOG_SERVER_VERIFY_ROTATION_PERIODS="1" \
  nohup "$ROOT_DIR/scripts/e2e/run-server.sh" >"$CONTROL_LOG" 2>&1 &
  CONTROL_PID=$!
}

start_worker() {
  local worker_data_dir="$DATA_DIR/worker"
  mkdir -p "$worker_data_dir"

  BINLOG_SERVER_MODE="cluster" \
  BINLOG_SERVER_CLUSTER_ROLE="worker" \
  BINLOG_SERVER_CLUSTER_WORKER_ID="$WORKER_ID" \
  BINLOG_SERVER_CLUSTER_WORKER_HEALTH_LISTEN_ADDR="$WORKER_HEALTH_ADDR" \
  BINLOG_SERVER_DATA_DIR="$worker_data_dir" \
  BINLOG_SERVER_META_DSN="$META_DSN" \
  BINLOG_SERVER_HEALTH_SWEEP_INTERVAL_SEC="${E2E_HEALTH_SWEEP_SEC:-2}" \
  BINLOG_SERVER_HEALTH_REFUSAL_RETRY_CAP_SEC="${E2E_REFUSAL_CAP_SEC:-15}" \
  BINLOG_SERVER_VERIFY_EVERY_SEC="${E2E_VERIFY_EVERY_SEC:-2}" \
  BINLOG_SERVER_VERIFY_ROTATION_PERIODS="1" \
  nohup "$ROOT_DIR/scripts/e2e/run-server.sh" >"$WORKER_LOG" 2>&1 &
  WORKER_PID=$!
}

stop_worker() {
  if [[ -z "$WORKER_PID" ]]; then
    return 0
  fi
  kill "$WORKER_PID" >/dev/null 2>&1 || true
  wait "$WORKER_PID" >/dev/null 2>&1 || true
  WORKER_PID=""
}

wait_worker_online() {
  for _ in {1..60}; do
    local workers
    workers="$(curl -fsS "$API/api/workers?limit=200")"
    if printf '%s' "$workers" | jq -e --arg wid "$WORKER_ID" '.[] | select(.worker_id == $wid and .online == true and (.last_seen_at | tostring | length > 0))' >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "worker did not become online in time: worker_id=$WORKER_ID" >&2
  curl -fsS "$API/api/workers?limit=200" >&2 || true
  cat "$WORKER_LOG" >&2 || true
  return 1
}

wait_worker_offline() {
  for _ in {1..90}; do
    local workers
    workers="$(curl -fsS "$API/api/workers?limit=200")"
    if printf '%s' "$workers" | jq -e --arg wid "$WORKER_ID" '.[] | select(.worker_id == $wid and .online == false)' >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "worker did not become offline in time: worker_id=$WORKER_ID" >&2
  curl -fsS "$API/api/workers?limit=200" >&2 || true
  return 1
}

wait_worker_health_ready() {
  local health_api="http://$WORKER_HEALTH_ADDR"
  for _ in {1..60}; do
    if curl -fsS "$health_api/healthz" >/dev/null 2>&1 && curl -fsS "$health_api/readyz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "worker health probe not ready in time: addr=$WORKER_HEALTH_ADDR" >&2
  cat "$WORKER_LOG" >&2 || true
  return 1
}

assert_worker_health_api_blocked() {
  local health_api="http://$WORKER_HEALTH_ADDR"
  local http_code
  http_code="$(curl -sS -o /tmp/e2e-worker-health-api-${RUN_TAG}.resp -w '%{http_code}' "$health_api/api/tasks")"
  if [[ "$http_code" != "404" ]]; then
    echo "expected worker health probe to block /api/*, got http=$http_code body=$(cat /tmp/e2e-worker-health-api-${RUN_TAG}.resp)" >&2
    return 1
  fi
}

create_task() {
  local sid
  sid=$((360000 + RANDOM % 10000))

  local resp
  resp="$(curl -fsS -X POST "$API/api/tasks" \
    -H 'Content-Type: application/json' \
    -d "{\"name\":\"e2e-cluster-roles-${RUN_TAG}\",\"cluster_key\":\"e2e-cluster-roles-${RUN_TAG}\",\"source\":{\"host\":\"$E2E_SOURCE_HOST\",\"port\":${MYSQL57_PORT},\"user\":\"$E2E_SOURCE_USER\",\"password\":\"$E2E_SOURCE_PASS\",\"flavor\":\"mysql\",\"server_id\":${sid}},\"start\":{\"mode\":\"LATEST\"},\"storage\":{\"retention_days\":7}}")"

  local id
  id="$(printf '%s' "$resp" | jq -r '.id // empty')"
  if [[ -z "$id" || "$id" == "null" ]]; then
    echo "create task failed: $resp" >&2
    exit 1
  fi
  printf '%s' "$id"
}

start_task() {
  local task_id="$1"
  local http_code
  http_code="$(curl -sS -o /tmp/e2e-cluster-start-${RUN_TAG}.resp -w '%{http_code}' -X POST "$API/api/tasks/$task_id/start")"
  if [[ "$http_code" != "204" ]]; then
    echo "start task failed: http=$http_code body=$(cat /tmp/e2e-cluster-start-${RUN_TAG}.resp)" >&2
    return 1
  fi
}

task_state() {
  local task_id="$1"
  curl -fsS "$API/api/tasks/$task_id" | jq -r '.state // empty'
}

wait_task_running() {
  local task_id="$1"
  for _ in {1..120}; do
    if [[ "$(task_state "$task_id")" == "RUNNING" ]]; then
      return 0
    fi
    sleep 1
  done
  echo "task did not become RUNNING in time: task_id=$task_id" >&2
  curl -fsS "$API/api/tasks/$task_id" >&2 || true
  return 1
}

checkpoint_fetch() {
  local task_id="$1"
  local raw
  raw="$(curl -sS -w $'\n%{http_code}' "$API/api/tasks/$task_id/checkpoint")"
  CHECKPOINT_HTTP_CODE="${raw##*$'\n'}"
  CHECKPOINT_HTTP_BODY="${raw%$'\n'*}"
}

wait_checkpoint_ready() {
  local task_id="$1"
  for _ in {1..120}; do
    checkpoint_fetch "$task_id"
    if [[ "$CHECKPOINT_HTTP_CODE" == "200" ]] && printf '%s' "$CHECKPOINT_HTTP_BODY" | jq -e '.file != null and (.file | tostring | length > 0) and (.pos // 0) >= 0' >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "checkpoint not ready in time: task_id=$task_id http=$CHECKPOINT_HTTP_CODE body=$CHECKPOINT_HTTP_BODY" >&2
  return 1
}

checkpoint_file() {
  printf '%s' "$CHECKPOINT_HTTP_BODY" | jq -r '.file // ""'
}

checkpoint_pos() {
  printf '%s' "$CHECKPOINT_HTTP_BODY" | jq -r '.pos // 0'
}

wait_checkpoint_progress() {
  local task_id="$1"
  local before_file="$2"
  local before_pos="$3"

  for _ in {1..180}; do
    checkpoint_fetch "$task_id"
    if [[ "$CHECKPOINT_HTTP_CODE" != "200" ]]; then
      sleep 1
      continue
    fi

    local current_file current_pos
    current_file="$(checkpoint_file)"
    current_pos="$(checkpoint_pos)"
    if [[ "$current_file" != "$before_file" ]]; then
      return 0
    fi
    if [[ "$current_pos" =~ ^[0-9]+$ && "$before_pos" =~ ^[0-9]+$ && "$current_pos" -gt "$before_pos" ]]; then
      return 0
    fi
    sleep 1
  done

  echo "checkpoint did not progress: before=${before_file}:${before_pos} after=${CHECKPOINT_HTTP_BODY}" >&2
  return 1
}

write_source_data() {
  local value="$1"
  docker compose -f "$COMPOSE_FILE" exec -T mysql57 mysql -uroot -proot \
    -e "INSERT INTO binlog_e2e_57.t1(v) VALUES('${value}');"
}

mysql57() {
  docker compose -f "$COMPOSE_FILE" exec -T mysql57 mysql -uroot -proot -Nse "$1" | tr -d '\r'
}

health_code() {
  curl -sS -o /dev/null -w '%{http_code}' "$API/api/health"
}

wait_health() {
  local want="$1" secs="${2:-90}" i
  for i in $(seq 1 "$secs"); do
    if [[ "$(health_code)" == "$want" ]]; then
      return 0
    fi
    sleep 1
  done
  echo "/api/health not $want in time (last=$(health_code))" >&2
  curl -fsS "$API/api/findings?limit=500" >&2 || true
  return 1
}

open_crit() {
  curl -fsS "$API/api/findings?limit=500" \
    | jq -e --arg t "$1" --arg k "$2" '[.[] | select(.task_id == $t and .kind == $k and .severity == "CRITICAL" and (.resolved_at == null))] | length >= 1' >/dev/null
}

wait_finding_open() {
  local id="$1" kind="$2" secs="${3:-90}" i
  for i in $(seq 1 "$secs"); do
    if open_crit "$id" "$kind"; then
      return 0
    fi
    sleep 1
  done
  echo "$kind never opened CRITICAL on task $id" >&2
  curl -fsS "$API/api/findings?limit=500" >&2 || true
  return 1
}

wait_finding_closed() {
  local id="$1" kind="$2" secs="${3:-90}" i
  for i in $(seq 1 "$secs"); do
    if ! open_crit "$id" "$kind"; then
      return 0
    fi
    sleep 1
  done
  echo "$kind still open on task $id" >&2
  curl -fsS "$API/api/findings?limit=500" >&2 || true
  return 1
}

# wait_sealed_file prints the catalog file_path of the first SEALED segment
# whose local file exists on the worker's disk.
wait_sealed_file() {
  local id="$1" i path
  for i in $(seq 1 60); do
    path="$(curl -fsS "$API/api/tasks/$id/files" \
      | jq -r '[.[] | select(.state == "SEALED" and (.file_path | length > 0))][0].file_path // empty')"
    if [[ -n "$path" && -f "$path" ]]; then
      printf '%s' "$path"
      return 0
    fi
    sleep 1
  done
  echo "no sealed segment with a local file for task $id" >&2
  curl -fsS "$API/api/tasks/$id/files" >&2 || true
  return 1
}

echo "[cluster-roles] start control-plane process"
start_control_plane
wait_control_plane_ready
echo "[cluster-roles] control-plane ready pid=$CONTROL_PID"

echo "[cluster-roles] start worker process"
start_worker
wait_worker_online
wait_worker_health_ready
assert_worker_health_api_blocked
echo "[cluster-roles] worker online worker_id=$WORKER_ID pid=$WORKER_PID"

echo "[cluster-roles] create + start task via control-plane api"
TASK_ID="$(create_task)"
start_task "$TASK_ID"

# 在线 worker 应该在常驻状态下直接接管 STARTING 任务，无需重启。
wait_task_running "$TASK_ID"
echo "[cluster-roles] task running task_id=$TASK_ID"

wait_checkpoint_ready "$TASK_ID"
BEFORE_FILE="$(checkpoint_file)"
BEFORE_POS="$(checkpoint_pos)"
echo "[cluster-roles] checkpoint before write: ${BEFORE_FILE}:${BEFORE_POS}"

echo "[cluster-roles] write source data and verify checkpoint progress"
write_source_data "cluster-roles-before-failover-${RUN_TAG}"
wait_checkpoint_progress "$TASK_ID" "$BEFORE_FILE" "$BEFORE_POS"
wait_checkpoint_ready "$TASK_ID"
AFTER_FILE="$(checkpoint_file)"
AFTER_POS="$(checkpoint_pos)"
echo "[cluster-roles] checkpoint after write: ${AFTER_FILE}:${AFTER_POS}"

echo "[cluster-roles] stop worker and wait offline detection"
stop_worker
sleep "$WORKER_OFFLINE_WAIT_SEC"
wait_worker_offline
echo "[cluster-roles] worker offline confirmed"

wait_checkpoint_ready "$TASK_ID"
RECOVER_BEFORE_FILE="$(checkpoint_file)"
RECOVER_BEFORE_POS="$(checkpoint_pos)"

echo "[cluster-roles] restart worker and verify recovery"
start_worker
wait_worker_online
wait_worker_health_ready
wait_task_running "$TASK_ID"
write_source_data "cluster-roles-after-recover-${RUN_TAG}"
wait_checkpoint_progress "$TASK_ID" "$RECOVER_BEFORE_FILE" "$RECOVER_BEFORE_POS"
wait_checkpoint_ready "$TASK_ID"
RECOVER_AFTER_FILE="$(checkpoint_file)"
RECOVER_AFTER_POS="$(checkpoint_pos)"
echo "[cluster-roles] checkpoint after recovery: ${RECOVER_AFTER_FILE}:${RECOVER_AFTER_POS}"

if [[ "$WORKER_TMPFS" == "1" ]]; then
  echo "[cluster-roles] A5: fill the owner data_dir under a running task"
  checkpoint_fetch "$TASK_ID"
  FULL_BEFORE_FILE="$(checkpoint_file)"
  FULL_BEFORE_POS="$(checkpoint_pos)"
  dd if=/dev/zero of="$DATA_DIR/worker/fill" bs=1M count=64 2>/dev/null || true
  echo "[cluster-roles] worker data_dir full: $(df -h "$DATA_DIR/worker" | tail -1 | awk '{print $5}')"

  # An idle task touches no local bytes: source writes plus a rotation force
  # appends/open() onto the full disk so the ENOSPC actually lands.
  write_source_data "cluster-roles-diskfull-${RUN_TAG}"
  docker compose -f "$COMPOSE_FILE" exec -T mysql57 mysql -uroot -proot -e "FLUSH BINARY LOGS;" 2>/dev/null || true

  # ADR 0011 §4.2 row 15: ENOSPC is an epoch loss — desired stays RUN, the
  # row never writes FAILED, and the control plane must admit degraded.
  for i in $(seq 1 120); do
    st="$(task_state "$TASK_ID")"
    [[ "$st" == "FAILED" ]] && { echo "task FAILED on owner disk full" >&2; exit 1; }
    [[ "$st" != "RUNNING" ]] && break
    (( i % 15 == 0 )) && echo "[cluster-roles] full-disk wait ${i}s: state=$st" >&2
    sleep 1
  done
  if [[ "$(task_state "$TASK_ID")" == "RUNNING" ]]; then
    curl -fsS "$API/api/tasks/$TASK_ID" >&2 || true
    echo "task stayed RUNNING with a full disk" >&2
    exit 1
  fi
  for _ in $(seq 1 150); do
    health_code="$(curl -sS -o /dev/null -w '%{http_code}' "$API/api/health")"
    [[ "$health_code" == "503" ]] && break
    sleep 1
  done
  [[ "$health_code" == "503" ]] \
    || { echo "/api/health=$health_code on owner disk full, want 503" >&2; exit 1; }
  echo "[cluster-roles] owner disk full: state=$(task_state "$TASK_ID"), /api/health 503"

  rm -f "$DATA_DIR/worker/fill"
  wait_task_running "$TASK_ID"
  wait_checkpoint_progress "$TASK_ID" "$FULL_BEFORE_FILE" "$FULL_BEFORE_POS"
  for _ in $(seq 1 150); do
    health_code="$(curl -sS -o /dev/null -w '%{http_code}' "$API/api/health")"
    [[ "$health_code" == "200" ]] && break
    sleep 1
  done
  [[ "$health_code" == "200" ]] \
    || { echo "/api/health=$health_code after the disk freed, want 200" >&2; exit 1; }
  echo "[cluster-roles] owner disk freed: RUNNING, checkpoint past ${FULL_BEFORE_FILE}:${FULL_BEFORE_POS}, /api/health ok"
else
  echo "[cluster-roles] A5 owner disk-full cell skipped: no tmpfs (sudo mount unavailable)"
fi

echo "[cluster-roles] seal a segment, move it away, expect SEGMENT_MISSING + health 503"
wait_health 200
mysql57 "FLUSH BINARY LOGS;" >/dev/null
write_source_data "cluster-roles-post-rotate-${RUN_TAG}"
SEALED_PATH="$(wait_sealed_file "$TASK_ID")"
STASHED_PATH="$DATA_DIR/stash/$(basename "$SEALED_PATH")"
mkdir -p "$DATA_DIR/stash"
mv "$SEALED_PATH" "$STASHED_PATH"
wait_finding_open "$TASK_ID" SEGMENT_MISSING 120
[[ "$(health_code)" == "503" ]] || { echo "/api/health not 503 while SEGMENT_MISSING open" >&2; exit 1; }
echo "[cluster-roles] SEGMENT_MISSING open for $(basename "$SEALED_PATH"), /api/health=503"

mv "$STASHED_PATH" "$SEALED_PATH"
STASHED_PATH=""
wait_finding_closed "$TASK_ID" SEGMENT_MISSING 120
wait_health 200
echo "[cluster-roles] segment restored: finding closed by EVAL, /api/health=200"

echo "[cluster-roles] stop task and verify cluster per_node coverage/restore-plan + STOPPED periodic verify"
stop_code="$(curl -sS -o /tmp/e2e-cluster-stop-${RUN_TAG}.resp -w '%{http_code}' -X POST "$API/api/tasks/$TASK_ID/stop")"
[[ "$stop_code" == "204" ]] || { echo "stop task failed: http=$stop_code body=$(cat /tmp/e2e-cluster-stop-${RUN_TAG}.resp)" >&2; exit 1; }
for _ in $(seq 1 60); do
  if [[ "$(task_state "$TASK_ID")" == "STOPPED" ]]; then
    break
  fi
  sleep 0.5
done
[[ "$(task_state "$TASK_ID")" == "STOPPED" ]] || { echo "task did not reach STOPPED" >&2; exit 1; }

cov_code="$(curl -sS -o /tmp/e2e-cluster-cov-${RUN_TAG}.json -w '%{http_code}' -G "$API/api/tasks/$TASK_ID/coverage" --data-urlencode "at=2025-01-01T00:00:00Z")"
[[ "$cov_code" == "200" ]] || { echo "cluster coverage expected 200, got $cov_code: $(cat /tmp/e2e-cluster-cov-${RUN_TAG}.json)" >&2; exit 1; }
jq -e --arg wid "$WORKER_ID" '.covered == false and (.window.breaks | length >= 1) and ([.window.breaks[].reason] | join(" ") | contains($wid))' /tmp/e2e-cluster-cov-${RUN_TAG}.json >/dev/null \
  || { echo "cluster per_node coverage did not report truthful worker break: $(cat /tmp/e2e-cluster-cov-${RUN_TAG}.json)" >&2; exit 1; }

src_cov_code="$(curl -sS -o /tmp/e2e-cluster-src-cov-${RUN_TAG}.json -w '%{http_code}' -G "$API/api/coverage" --data-urlencode "source=${E2E_SOURCE_HOST}:${MYSQL57_PORT}" --data-urlencode "at=2025-01-01T00:00:00Z")"
[[ "$src_cov_code" == "200" ]] || { echo "cluster source coverage expected 200, got $src_cov_code" >&2; exit 1; }
jq -e --arg id "$TASK_ID" '.tasks[] | select(.task_id == $id)' /tmp/e2e-cluster-src-cov-${RUN_TAG}.json >/dev/null \
  || { echo "cluster source coverage missing task $TASK_ID: $(cat /tmp/e2e-cluster-src-cov-${RUN_TAG}.json)" >&2; exit 1; }

plan_code="$(curl -sS -o /tmp/e2e-cluster-plan-${RUN_TAG}.json -w '%{http_code}' -X POST "$API/api/tasks/$TASK_ID/restore-plan" -H 'Content-Type: application/json' -d '{"latest":true}')"
[[ "$plan_code" == "200" ]] || { echo "cluster restore-plan expected 200, got $plan_code: $(cat /tmp/e2e-cluster-plan-${RUN_TAG}.json)" >&2; exit 1; }
jq -e '.prechecks[] | select(.id == "window" and .result == "red")' /tmp/e2e-cluster-plan-${RUN_TAG}.json >/dev/null \
  || { echo "cluster per_node restore-plan unexpected prechecks: $(cat /tmp/e2e-cluster-plan-${RUN_TAG}.json)" >&2; exit 1; }
echo "[cluster-roles] cluster per_node /coverage and /restore-plan verified (HTTP 200, truthful break)"

# Corrupt the sealed segment on the verified chain_owner worker while the task is STOPPED.
# The periodic verifier must detect VERIFY_FAILED without acquiring a replication lease.
BACKUP_SEALED_PATH="$DATA_DIR/stash/$(basename "$SEALED_PATH").bak"
cp "$SEALED_PATH" "$BACKUP_SEALED_PATH"
printf '\xfe\x62\x69\x6e\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00' >"$SEALED_PATH"
wait_finding_open "$TASK_ID" VERIFY_FAILED 60
[[ "$(health_code)" == "503" ]] || { echo "/api/health not 503 while STOPPED task has VERIFY_FAILED" >&2; exit 1; }
stopped_row="$(curl -fsS "$API/api/tasks/$TASK_ID")"
jq -e '.state == "STOPPED" and .desired_run == "STOP" and ((.owner_worker_id // "") == "")' <<<"$stopped_row" >/dev/null \
  || { echo "STOPPED task ownership mutated during periodic verify: $stopped_row" >&2; exit 1; }
echo "[cluster-roles] STOPPED task periodic verify detected VERIFY_FAILED + /api/health=503 with zero lease mutation"

cp "$BACKUP_SEALED_PATH" "$SEALED_PATH"
rm -f "$BACKUP_SEALED_PATH"
BACKUP_SEALED_PATH=""
wait_finding_closed "$TASK_ID" VERIFY_FAILED 60
wait_health 200
echo "[cluster-roles] STOPPED task segment restored: VERIFY_FAILED closed, /api/health=200"

echo "[cluster-roles] success"
