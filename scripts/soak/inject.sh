#!/usr/bin/env bash
# input: inject <fault> <duration_s>, scoped endpoints, owner API, disk isolation opt-in and capacity limit
# output: fault applied then reverted and one injections.tsv row; disk-full overshoots its dd count to real ENOSPC (APFS "available" outruns writable headroom, so a sized count can finish with GiB still free) and requires a verified floor — low df, task degradation, or a failed probe write — plus verified reclamation (best-effort truncate, unlink, reclaim poll with privileged cache flush); unverified faults fail closed; source-switch cuts wait for a checkpoint-covered marker and repoint at the recorded chain tail; meta-side network faults land on the dedicated proxy-meta forwarder, bulk legs on proxy; timing uses the bash builtin %T printf so a transient spawn failure cannot feed an empty value into (( ))
# pos: fault-injection layer for scripts/soak/run-soak.sh; every injector logs the finding kinds the verdict should see
# note: if this file changes, update this header and scripts/soak/README.md.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE="${COMPOSE_FILE:-$ROOT_DIR/deploy/soak/docker-compose.yml}"
API="${SOAK_API:-http://127.0.0.1:${SOAK_API_PORT:-18080}}"
PREFIX="${SOAK_CONTAINER_PREFIX:-soak}"
[[ "$PREFIX" =~ ^[a-z0-9][a-z0-9_-]*$ && ${#PREFIX} -le 40 ]] || {
  echo "invalid SOAK_CONTAINER_PREFIX" >&2; exit 2
}
export SOAK_CONTAINER_PREFIX="$PREFIX"
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-binlog-$PREFIX}"
TOKEN="${SOAK_API_TOKEN:-soak-token}"
AUTH=(-H "Authorization: Bearer $TOKEN")
TASK_ID="${SOAK_TASK_ID:-}"
WORK="${SOAK_WORK:-$ROOT_DIR/tmp/soak}"
PROXY_CTRL="${SOAK_PROXY_CTRL:-http://127.0.0.1:${SOAK_PROXY_CTRL_PORT:-29999}}"
INJECTIONS="${SOAK_INJECTIONS:-$WORK/injections.tsv}"
if [[ "$PREFIX" != "soak" ]]; then
  [[ "$COMPOSE_PROJECT_NAME" == "binlog-$PREFIX" &&
     "${SOAK_API_PORT:-}" =~ ^[1-9][0-9]{0,4}$ &&
     "${SOAK_PROXY_CTRL_PORT:-}" =~ ^[1-9][0-9]{0,4}$ &&
     "${SOAK_S3_PORT:-}" =~ ^[1-9][0-9]{0,4}$ &&
     "$API" == "http://127.0.0.1:$SOAK_API_PORT" &&
     "$PROXY_CTRL" == "http://127.0.0.1:$SOAK_PROXY_CTRL_PORT" &&
     "${SOAK_S3_HTTP:-http://127.0.0.1:$SOAK_S3_PORT}" == "http://127.0.0.1:$SOAK_S3_PORT" ]] || {
    echo "isolated injector endpoints must use their configured localhost ports" >&2; exit 2
  }
fi

dc() { docker compose -f "$COMPOSE" "$@"; }
cex() { docker exec "$@"; }
if printf '%(%s)T' -1 >/dev/null 2>&1; then
  ts() { printf '%(%s)T\n' -1; }
else
  ts() {
    # bash <4.2 has no %T: retry date briefly so a transient spawn failure never
    # feeds an empty expansion into (( )) — a fatal arithmetic error that would
    # kill the injector mid-fault; 0 degrades the timestamp, not the run
    local t i
    for i in 1 2 3 4 5 6 7 8 9 10; do
      t="$(date +%s 2>/dev/null)" && [[ "$t" =~ ^[0-9]+$ ]] && { printf '%s\n' "$t"; return 0; }
      sleep 0.2
    done
    printf '0\n'
  }
fi
S3_HTTP="${SOAK_S3_HTTP:-http://127.0.0.1:${SOAK_S3_PORT:-29001}}"
BUCKET="binlog-soak"
s3_keys() { # s3mock ignores signatures; unsigned list-type=2 is fine for tooling
  curl -fsS "$S3_HTTP/$BUCKET?list-type=2" | grep -o '<Key>[^<]*' | sed 's/<Key>//'
}
src_now() {
  local current
  current="$(curl -fsS "$PROXY_CTRL/status" | jq -r '.source.to // empty')"
  case "$current" in
    a|b) echo "src-$current" ;;
    *) echo "unknown current source: $current" >&2; return 1 ;;
  esac
}
force_seal() { # rotate the live source so a seal+upload attempt lands inside the window
  cex "$PREFIX-$(src_now)" mysql -uroot -proot -e "FLUSH BINARY LOGS;" || true
}
resync_replica() { # resync_replica <stale-side> <live-side>: replicate stale from live
  local stale="$1" cur="$2"
  # the live side needs a replication account too; create idempotently
  cex "$PREFIX-src-$cur" mysql -uroot -proot -e \
    "CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY 'replpass'; GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'repl'@'%';" || true
  # IDEMPOTENT: a refused cut leaks live-side traffic onto the stale source, so
  # its rows collide with the live stream on replay — overwrite them like a real
  # stale-primary rejoin instead of stalling the applier on 1062 forever
  cex "$PREFIX-src-$stale" mysql -uroot -proot -e \
    "STOP REPLICA; SET GLOBAL replica_exec_mode=IDEMPOTENT; CHANGE REPLICATION SOURCE TO SOURCE_HOST='src-$cur',SOURCE_USER='repl',SOURCE_PASSWORD='replpass',SOURCE_AUTO_POSITION=1,GET_SOURCE_PUBLIC_KEY=1; START REPLICA;" || true
}
uuid_of() { # uuid_of <a|b>: @@server_uuid of that source, lower-cased
  cex "$PREFIX-src-$1" mysql -uroot -proot -Nse "SELECT @@GLOBAL.SERVER_UUID" 2>/dev/null |
    tr -d ' \r\n' | tr 'A-F' 'a-f'
}
gtid_max() { # gtid_max <gtid_set> <uuid>: largest gno recorded for uuid
  printf '%s' "$1" | tr ',' '\n' | grep -i "^$2:" | tail -1 |
    sed "s/^$2://" | tr ':' '\n' | tail -1 | grep -o '[0-9]*$'
}
checkpoint_covers() { # checkpoint_covers <uuid> <gno>: task checkpoint gtid_set reaches uuid:gno
  local body max
  body="$(curl -fsS "${AUTH[@]}" --max-time 5 "$API/api/tasks/$TASK_ID/checkpoint" 2>/dev/null)" || return 1
  max="$(gtid_max "$(printf '%s' "$body" | jq -r '.gtid_set // empty' 2>/dev/null)" "$1")"
  [[ "$max" =~ ^[0-9]+$ && "$max" -ge "$2" ]]
}
chain_tail() { # last identity the task recorded; workers keep it under /data/<task>
  local tail
  for w in "$PREFIX-w1" "$PREFIX-w2"; do
    tail="$(docker exec "$w" sh -c "tail -1 /data/$TASK_ID/.source-chain 2>/dev/null" 2>/dev/null | tr -d ' \r\n')"
    [[ -n "$tail" ]] && { printf '%s' "$tail" | tr 'A-F' 'a-f'; return 0; }
  done
  return 1
}
cut_guard() { # cut_guard <live-side>: commit a marker on the live source and
              # wait until the task's durable checkpoint covers it, so the
              # coverage probe on the promoted side must refuse at the cut —
              # keeping the chain tail on the live side and the recovery real
  local cur="$1" uuid gno covered=0
  uuid="$(uuid_of "$cur")"
  [[ "$uuid" =~ ^[0-9a-f-]+$ ]] || { echo "cannot read src-$cur uuid" >&2; return 1; }
  cex "$PREFIX-src-$cur" mysql -uroot -proot -e \
    "INSERT INTO soak.t(v,u) VALUES ('switch-guard-marker',1),('switch-guard-marker',2);" || return 1
  gno="$(gtid_max "$(cex "$PREFIX-src-$cur" mysql -uroot -proot -r -Nse \
      'SELECT @@GLOBAL.GTID_EXECUTED' 2>/dev/null | tr -d ' \r\n')" "$uuid")"
  [[ "$gno" =~ ^[0-9]+$ ]] || { echo "cannot read src-$cur GTID tip" >&2; return 1; }
  # after a high-TPS switchover the task replays the promoted source's binlog
  # backlog before its checkpoint reaches the marker — that can take tens of
  # minutes, so poll sparsely and long. The worst case is stacked: the stale
  # leg itself burns up to this bound while the task sits on the other side,
  # so the purged leg inherits a coverage debt ≈ the stale window duration
  # plus lease-bounce replay drag — attempt-18 R2 needed >50 min here and the
  # slot refused at the old 300×10s bound. 540×10s = 90 min covers the stale
  # window (~55 min) plus replay margin; refusal still fails closed. The bound
  # is env-tunable so offline tests can exercise the refusal path quickly.
  for _ in $(seq 1 "${SOAK_CUT_GUARD_POLLS:-540}"); do
    checkpoint_covers "$uuid" "$gno" && { covered=1; break; }
    sleep 10
  done
  [[ "$covered" == "1" ]] || {
    echo "task checkpoint never covered the switch marker; refusing to cut" >&2; return 1; }
}
repoint_chain_tail() { # repoint_chain_tail <cur> <stale>: a task resumes only
                       # on the identity that wrote its last chain entry — a
                       # refused cut leaves the tail on <cur>, an accepted
                       # continue moves it to <stale>; repointing at the
                       # pre-fault live side after a continue probes coverage
                       # the other source cannot have and fails permanently
  local cur="$1" stale="$2" tail_uuid stale_uuid
  tail_uuid="$(chain_tail || true)"
  stale_uuid="$(uuid_of "$stale")"
  if [[ -n "$stale_uuid" && "$tail_uuid" == "$stale_uuid" ]]; then
    resync_replica "$stale" "$cur" || true
    return 0   # the promoted side is the new primary; the proxy already points there
  fi
  curl -fsS "$PROXY_CTRL/point?name=source&to=$cur&cut=1" || true
  resync_replica "$stale" "$cur" || true
}
unlock_source() { # end only the FTWRL session identified by this injection
  local source="$1" lid="$2" query="$3" found
  [[ "$lid" =~ ^[0-9]+$ ]] || return 0
  found="$(docker exec "$PREFIX-src-$source" mysql -uroot -proot -Nse \
    "SELECT ID FROM information_schema.PROCESSLIST WHERE ID = $lid AND INFO LIKE '%$query%' LIMIT 1" 2>/dev/null | tr -d ' \r\n')" || return 1
  [[ "$found" == "$lid" ]] || return 0
  docker exec "$PREFIX-src-$source" mysql -uroot -proot -e "KILL $lid" 2>/dev/null
}

fault="${1:?fault name}"; dur="${2:-60}"
[[ "$dur" =~ ^[0-9]+$ ]] || { echo "duration must be seconds" >&2; exit 2; }

owner_container() {
  local owner
  owner="$(curl -fsS "${AUTH[@]}" "$API/api/tasks/$TASK_ID" | jq -r '.owner_worker_id // empty')"
  case "$owner" in
    "$PREFIX-w1"|"$PREFIX-w2") echo "$owner" ;;
    *) echo "no task owner ($owner) for $TASK_ID" >&2; return 1 ;;
  esac
}

# virtiofs hands every share the same synthetic device (0:46 here), so a
# guest-side stat -c %d cannot tell two bind mounts on different host
# volumes apart (h1run14 rehearsal2 refused: w1 and w2 both reported 46 on
# distinct APFS images). For bind mounts the host source path's device is
# the real filesystem identity; volume mounts keep the guest-side device.
diskfull_fs_identity() { # container path -> namespaced fs identity, or nothing
  local container="$1" path="$2" mount src
  mount="$(docker inspect -f '{{json .Mounts}}' "$container" 2>/dev/null | jq -c \
    --arg d "$path" '[.[] | select(.Destination == $d) | {Type, Source}] | .[0] // empty' 2>/dev/null)"
  src="$(jq -r '.Source // empty' <<<"${mount:-null}" 2>/dev/null)"
  if [[ "$(jq -r '.Type // empty' <<<"${mount:-null}" 2>/dev/null)" == "bind" &&
        -n "$src" && -d "$src" ]]; then
    df -P "$src" | awk 'NR==2 {print "host:" $1}'
  else
    cex "$container" stat -c '%d' "$path" 2>/dev/null | awk 'NF {print "guest:" $1}'
  fi
}

diskfull_isolated() {
  local owner="$1" owner_dev target container path device
  [[ "${SOAK_DISKFULL_ISOLATED:-0}" == "1" ]] || {
    echo "diskfull requires SOAK_DISKFULL_ISOLATED=1 and a bounded isolated filesystem" >&2
    return 1
  }
  owner_dev="$(diskfull_fs_identity "$owner" /data)"
  [[ -n "$owner_dev" ]] || {
    echo "cannot determine diskfull owner filesystem" >&2; return 1
  }
  for target in "$PREFIX-w1:/data" "$PREFIX-w2:/data" "$PREFIX-cp:/data" \
    "$PREFIX-src-a:/var/lib/mysql" "$PREFIX-src-b:/var/lib/mysql" \
    "$PREFIX-meta:/var/lib/mysql" "$PREFIX-restore:/var/lib/mysql" "$PREFIX-s3mock:/s3mock"; do
    container="${target%%:*}"; path="${target#*:}"
    [[ "$container" == "$owner" ]] && continue
    device="$(diskfull_fs_identity "$container" "$path")"
    [[ -n "$device" ]] || {
      echo "cannot determine filesystem for $target" >&2; return 1
    }
    [[ "$device" != "$owner_dev" ]] || {
      echo "diskfull refused: $owner:/data shares a filesystem with $target" >&2
      return 1
    }
  done
}

diskfull_data_mount() {
  docker inspect -f '{{json .Mounts}}' "$1" | jq -ce '
    [.[] | select(.Destination == "/data") | {Type, Source, Name, RW}] |
    select(length == 1 and .[0].RW == true and
      (.[0].Source | type == "string" and length > 0) and
      (.[0].Type == "bind" or .[0].Type == "volume")) |
    .[0]'
}

diskfull_stop_helper() {
  local identity
  [[ -n "${diskfull_helper_id:-}" ]] || return 0
  identity="$(docker inspect -f '{{.Id}} {{index .Config.Labels "binlogserver.soak.diskfill"}} {{.State.Running}}' "$diskfull_helper_id" 2>/dev/null || true)"
  case "$identity" in
    "$diskfull_helper_id $diskfull_token false") return 0 ;;
    "$diskfull_helper_id $diskfull_token true") ;;
    *) echo "diskfull helper identity is unverified" >&2; return 1 ;;
  esac
  docker stop -t 5 "$diskfull_helper_id" >/dev/null || return 1
  identity="$(docker inspect -f '{{.Id}} {{index .Config.Labels "binlogserver.soak.diskfill"}} {{.State.Running}}' "$diskfull_helper_id" 2>/dev/null || true)"
  [[ "$identity" == "$diskfull_helper_id $diskfull_token false" ]]
}

# df/stat on the fill path must read the HOST side of the bind mount when one
# exists: statfs through virtiofs can lag the real filesystem by minutes, so a
# worker-side df may report GiB free while the APFS volume is already at its
# ENOSPC floor (blocker ck0019, attempt-28 round 1). Likewise a deleted fill
# file stays block-pinned by fds the guest VM keeps on stale inodes, so the
# reclaim check must watch the host's view of the volume.
diskfull_host_path() {
  [[ "$diskfull_mount_type" == "bind" && "$diskfull_mount_src" == /* &&
     -d "$diskfull_mount_src" ]] && echo "$diskfull_mount_src"
}
diskfull_df_line() {
  local src; src="$(diskfull_host_path)"
  if [[ -n "$src" ]]; then df -Pk "$src" | awk 'NR==2';
  else cex "$diskfull_id" df -Pk /data | awk 'NR==2'; fi
}
diskfull_df_avail() {
  diskfull_df_line | awk '{print $4}'
}
diskfull_fill_blocks() {
  if [[ -n "${diskfull_host_file:-}" ]]; then stat -f %b "$diskfull_host_file";
  else cex "$diskfull_id" stat -c '%b' "$diskfull_path"; fi
}

diskfull_release_fill() {
  local blocks before after attempt
  [[ -n "${diskfull_path:-}" || -n "${diskfull_host_file:-}" ]] || return 0
  blocks="$(diskfull_fill_blocks)" || return 1
  before="$(diskfull_df_avail)" || return 1
  [[ "$blocks" =~ ^[0-9]+$ && "$before" =~ ^[0-9]+$ ]] || return 1
  if [[ -n "${diskfull_host_file:-}" ]]; then
    # The fill file lives outside the virtiofs share root, so the VM process
    # could never open it and a host-side rm frees its blocks immediately.
    # A file inside the share — host-created or guest-created alike — ends
    # up fd-pinned by the Virtualization.framework VM for ~10min after
    # unlink (a34 legs 50/51; rehearsal1 leg 9; h1run13 probe 2026-11-15):
    # the volume stays at real ENOSPC long past the recorded leg end.
    rm -f -- "$diskfull_host_file" || return 1
    diskfull_host_file=""
  else
    # Truncate first when there is headroom: it frees the extents on the host
    # filesystem immediately and leaves no blocks for a host fd to pin. On a
    # truly full filesystem the truncate itself gets ENOSPC, so it is best
    # effort only; the unlink still works (it needs no data blocks) and the
    # reclaim poll below decides.
    cex "$diskfull_id" sh -c "truncate -s 0 -- $diskfull_path 2>/dev/null; rm -f -- $diskfull_path" || return 1
  fi
  diskfull_path=""
  # Host-side dd without direct I/O leaves tens of GiB in writeback: the
  # unlink frees the file logically but APFS does not commit the reclaim
  # until the flush lands — a ~4s window is far too short (a41 r1/r2 both
  # failed here after genuinely reaching ENOSPC). Poll patiently and let
  # the host flush; the guest drop_caches pass only matters for guest-side
  # fills whose fds virtiofs pins.
  for attempt in $(seq 1 "${DISKFULL_RECLAIM_TRIES:-45}"); do
    after="$(diskfull_df_avail)" || return 1
    [[ "$after" =~ ^[0-9]+$ ]] || return 1
    (( blocks < 4 || after >= before + blocks / 4 )) && return 0
    (( attempt == ${DISKFULL_RECLAIM_TRIES:-45} )) && break
    sync 2>/dev/null || true
    docker run --rm --privileged --entrypoint sh "$diskfull_image" \
      -c 'sync; echo 3 > /proc/sys/vm/drop_caches' >/dev/null 2>&1 || true
    sleep 4
  done
  echo "diskfull fill file was unlinked but its space was not reclaimed" >&2
  return 1
}

diskfull_cleanup() {
  local rc=$? pid
  trap - EXIT
  for pid in $(jobs -pr); do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  if ! diskfull_stop_helper; then
    echo "could not stop diskfull helper; preserving fill file" >&2
    exit 1
  fi
  if ! diskfull_release_fill; then
    echo "failed to verify diskfull temporary file cleanup" >&2
    (( rc == 0 )) && rc=1
  fi
  exit "$rc"
}

restore_object() {
  local current code
  [[ "${object_dirty:-0}" == "1" ]] || return 0
  current="$(mktemp "$WORK/object-current.XXXXXX")"
  code="$(curl -sS --max-time 10 -o "$current" -w '%{http_code}' "$object_url")" || return 1
  if [[ "$code" == "200" ]] && cmp -s "$current" "$object_original"; then
    object_dirty=0
    return 0
  fi
  if [[ "$fault" == "minio-tamper" && "$code" == "200" ]] && cmp -s "$current" "$object_modified"; then
    :
  elif [[ "$fault" == "minio-delete" && "$code" == "404" ]]; then
    :
  else
    echo "object changed concurrently or is unreadable; original preserved at $object_original" >&2
    return 1
  fi
  curl -fsS --max-time 30 -X PUT --data-binary "@$object_original" "$object_url" >/dev/null || return 1
  code="$(curl -sS --max-time 10 -o "$current" -w '%{http_code}' "$object_url")" || return 1
  [[ "$code" == "200" ]] && cmp -s "$current" "$object_original" || return 1
  object_dirty=0
}

object_cleanup() {
  local rc=$?
  trap - EXIT
  if [[ -n "${object_wait_pid:-}" ]]; then
    kill "$object_wait_pid" 2>/dev/null || true
    wait "$object_wait_pid" 2>/dev/null || true
  fi
  if ! restore_object; then
    echo "object restoration failed; original preserved at $object_original" >&2
    (( rc == 0 )) && rc=1
  fi
  exit "$rc"
}

wait_object_finding() {
  local kind="$1" obj="$2" wait_sec="${SOAK_OBJECT_WAIT_SEC:-1800}"
  local poll_sec="${SOAK_OBJECT_POLL_SEC:-5}" deadline earliest now observed=0 body
  [[ "$wait_sec" =~ ^[1-9][0-9]*$ && "$poll_sec" =~ ^[1-9][0-9]*$ ]] || {
    echo "invalid object finding wait or poll interval" >&2; return 1
  }
  (( wait_sec >= dur )) || { echo "object finding wait is shorter than fault duration" >&2; return 1; }
  now="$(ts)"
  deadline=$(( now + wait_sec ))
  earliest=$(( now + dur ))
  while (( $(ts) <= deadline )); do
    body="$(curl -fsS "${AUTH[@]}" --max-time 10 "$API/api/findings?limit=500" 2>/dev/null)" || body=""
    if jq -e --arg task "$TASK_ID" --arg kind "$kind" --arg base "${obj##*/}" \
      'any(.[]; (.task_id | tostring) == $task and .kind == $kind and
        (.subject == $base or .subject == $base + "#object") and .resolved_at == null)' \
      <<<"$body" >/dev/null 2>&1; then
      observed=1
    fi
    (( observed && $(ts) >= earliest )) && return 0
    sleep "$poll_sec" &
    object_wait_pid=$!
    wait "$object_wait_pid" 2>/dev/null || true
    object_wait_pid=""
  done
  echo "$kind for $obj was not observed in time" >&2
  return 1
}

# Keep the recorded window open until the product reports healthy/drained:
# legs that leave aftermath tails (health-probe 503s, capture-lag backlog)
# would otherwise end while recovery is still running, so the tail samples
# land in steady state and count as unexplained bad minutes / lag.
wait_health_200() {
  local budget="${1:-600}" deadline code misses=0
  deadline=$(( $(date +%s) + budget ))
  while (( $(date +%s) < deadline )); do
    code="$(curl -fsS "${AUTH[@]}" -o /dev/null -w '%{http_code}' --max-time 6 "$API/api/health" 2>/dev/null || true)"
    case "$code" in
      200) return 0 ;;
      [1-9][0-9][0-9]) misses=0; sleep 10 ;; # answered but unhealthy: keep waiting
      *) # unreachable/garbage (000, empty, non-HTTP): unmeasurable — do not
         # block the window on a guess; the verdict judges the escaping tail.
        (( ++misses >= 3 )) && return 0
        sleep 1 ;;
    esac
  done
  return 0
}

wait_lag_txn_below() {
  # Hold the window open until the capture backlog drains. The product's
  # delay_seconds comes from runner progress samples that are absent when the
  # runner restarts (rehearsal3: NO_PROGRESS at near-tip), so measure the
  # backlog the same way lag.tsv does: source GTID_EXECUTED minus the durable
  # checkpoint's covered gno, same uuid.
  local bound="${1:-54000}" budget="${2:-1200}" deadline cur uuid sgno cgno body lag prev
  deadline=$(( $(date +%s) + budget ))
  cur="$(src_now 2>/dev/null || true)"
  uuid="$(uuid_of "$cur" 2>/dev/null || true)"
  # unmeasurable (proxy unreachable / stub env): record now and let the
  # verdict judge whatever tail escapes grace — never block on a guess.
  [[ "$cur" =~ ^[ab]$ && "$uuid" =~ ^[0-9a-f-]+$ ]] || return 0
  # Backlog still rises for a while after release (the frozen checkpoint sees
  # source keep writing), so a single below-bound sample would end the window
  # right before the peak. Require a non-increasing below-bound sample —
  # prev=0 forces at least two reads and blocks every rising edge.
  prev=0
  while (( $(date +%s) < deadline )); do
    sgno="$(gtid_max "$(cex "$PREFIX-src-$cur" mysql -uroot -proot -r -Nse \
        'SELECT @@GLOBAL.GTID_EXECUTED' 2>/dev/null | tr -d ' \r\n')" "$uuid")"
    body="$(curl -fsS "${AUTH[@]}" --max-time 5 "$API/api/tasks/$TASK_ID/checkpoint" 2>/dev/null)"
    cgno="$(gtid_max "$(printf '%s' "$body" | jq -r '.gtid_set // empty' 2>/dev/null)" "$uuid")"
    [[ "$sgno" =~ ^[0-9]+$ && "$cgno" =~ ^[0-9]+$ ]] || { sleep 10; continue; }
    lag=$(( 10#$sgno - 10#$cgno ))
    (( lag <= bound && lag <= prev )) && return 0
    prev=$lag
    sleep 10
  done
  return 0
}

target_ip() {
  local address octet
  local -a octets
  address="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1")" || return 1
  [[ "$address" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || {
    echo "invalid target IPv4 address" >&2; return 1
  }
  IFS=. read -r -a octets <<<"$address"
  for octet in "${octets[@]}"; do
    (( 10#$octet <= 255 )) || { echo "invalid target IPv4 address" >&2; return 1; }
  done
  echo "$address"
}

record() { # expect_kinds_csv
  local seq=1 end_ts
  # A leg's window covers the fault AND its recovery tail: any health-503 or
  # capture backlog still open at record time would bleed into steady state
  # and count as unexplained bad minutes / >120s lag (a35: kill-worker 503
  # tail, clock 259k-txn drain). Both waits are bounded and fail-soft, so a
  # leg that cannot verify recovery still records — the verdict judges the
  # escaping tail.
  wait_health_200 600
  wait_lag_txn_below 54000 1200
  end_ts="$(ts)"
  [[ -s "$INJECTIONS" ]] && seq=$(( $(tail -1 "$INJECTIONS" | cut -f1) + 1 ))
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$seq" "$fault" "${2:-}" "$START_TS" "$end_ts" "$1" >>"$INJECTIONS"
}

START_TS="$(ts)"
# A mid-inject failure must not leak a partial fault into the next window:
# reset the proxy's netem/iptables state before reporting the error. The
# meta leg lives on its own forwarder (meta-cut iptables land there).
restore_proxy() {
  docker exec "$PREFIX-proxy" sh -c 'tc qdisc del dev eth0 root 2>/dev/null; iptables -F 2>/dev/null' || true
  docker exec "$PREFIX-proxy-meta" sh -c 'iptables -F 2>/dev/null' || true
}
trap 'rc=$?; restore_proxy; echo "[inject] $fault failed mid-way (rc=$rc)" >&2; exit $rc' ERR

network_restore() {
  local failed=0
  if [[ "${network_qdisc:-0}" == "1" ]]; then
    if cex "$PREFIX-proxy" tc qdisc del dev eth0 root; then
      network_qdisc=0
    else
      echo "failed to remove network qdisc" >&2
      failed=1
    fi
  fi
  if [[ "${network_input:-0}" == "1" ]]; then
    if cex "$PREFIX-proxy" iptables -D INPUT -s "$ip" -j DROP; then
      network_input=0
    else
      echo "failed to remove network input rule" >&2
      failed=1
    fi
  fi
  if [[ "${network_output:-0}" == "1" ]]; then
    if cex "$PREFIX-proxy" iptables -D OUTPUT -d "$ip" -j DROP; then
      network_output=0
    else
      echo "failed to remove network output rule" >&2
      failed=1
    fi
  fi
  (( failed == 0 ))
}

network_cleanup() {
  local rc=$? pid
  trap - EXIT
  for pid in $(jobs -pr); do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  network_restore || rc=1
  exit "$rc"
}

network_guard() {
  trap network_cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
}

fault_pause() {
  sleep "$1" &
  local pid=$!
  wait "$pid" || true
}

minio_target() {
  curl -fsS --max-time 10 "$PROXY_CTRL/status" | jq -er '.minio.to // empty'
}

restore_minio_route() {
  local current
  [[ "${minio_route_dirty:-0}" == "1" ]] || return 0
  current="$(minio_target)" || { echo "cannot read object proxy target" >&2; return 1; }
  case "$current" in
    minio) minio_route_dirty=0; return 0 ;;
    http503) ;;
    *) echo "object proxy target changed concurrently; not overwriting it" >&2; return 1 ;;
  esac
  curl -fsS --max-time 10 "$PROXY_CTRL/point?name=minio&to=minio&cut=1&if=http503&if_owner=$minio_owner" >/dev/null || return 1
  [[ "$(minio_target)" == "minio" ]] || { echo "object proxy recovery not confirmed" >&2; return 1; }
  minio_route_dirty=0
}

minio_route_cleanup() {
  local rc=$? pid
  trap - EXIT
  for pid in $(jobs -pr); do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  restore_minio_route || rc=1
  exit "$rc"
}

case "$fault" in
  netem) # 30% loss + 2s delay on the proxy->src leg
    trap - ERR
    network_guard
    current_src="$(src_now)"
    ip="$(target_ip "$PREFIX-$current_src")"
    network_qdisc=1
    cex "$PREFIX-proxy" sh -c "tc qdisc add dev eth0 root handle 1: prio && tc qdisc add dev eth0 parent 1:3 handle 30: netem delay 2000ms loss 30% && tc filter add dev eth0 protocol ip parent 1:0 u32 match ip dst $ip flowid 1:3"
    fault_pause "$dur"
    network_restore
    trap - EXIT INT TERM
    record "DUMP_STALLED,SOURCE_UNREACHABLE,EVT:TASK_RUNNER_ERROR,METRIC:binlog_server_replication_lag_seconds,LAG_TXN_GT:20000" "$current_src" ;;
  netcut) # both directions to the source dropped
    trap - ERR
    network_guard
    current_src="$(src_now)"
    ip="$(target_ip "$PREFIX-$current_src")"
    network_output=1
    cex "$PREFIX-proxy" iptables -A OUTPUT -d "$ip" -j DROP
    network_input=1
    cex "$PREFIX-proxy" iptables -A INPUT -s "$ip" -j DROP
    fault_pause "$dur"
    network_restore
    trap - EXIT INT TERM
    record "SOURCE_UNREACHABLE,DUMP_STALLED,EVT:TASK_RUNNER_ERROR" "$current_src" ;;
  halfopen) # proxy->src only: requests enter a blackhole, client stalls
    trap - ERR
    network_guard
    current_src="$(src_now)"
    ip="$(target_ip "$PREFIX-$current_src")"
    network_output=1
    cex "$PREFIX-proxy" iptables -A OUTPUT -d "$ip" -j DROP
    fault_pause "$dur"
    network_restore
    trap - EXIT INT TERM
    record "DUMP_STALLED,EVT:TASK_RUNNER_ERROR" "$current_src" ;;
  diskfull)
    trap - ERR
    c="$(owner_container)"
    if ! diskfull_isolated "$c"; then exit 1; fi
    identity="$(docker inspect -f '{{.Id}} {{.Name}} {{index .Config.Labels "com.docker.compose.project"}}' "$c")"
    diskfull_id="${identity%% *}"
    [[ "$diskfull_id" =~ ^[0-9a-f]{64}$ && "$identity" == "$diskfull_id /$c $COMPOSE_PROJECT_NAME" ]] || {
      echo "invalid diskfull worker identity" >&2; exit 1
    }
    diskfull_mount="$(diskfull_data_mount "$diskfull_id")" || {
      echo "diskfull requires a shareable bind mount or volume at /data" >&2; exit 1
    }
    diskfull_mount_type="$(jq -r '.Type' <<<"$diskfull_mount")"
    diskfull_mount_src="$(jq -r 'if .Type == "volume" then .Name else .Source end' <<<"$diskfull_mount")"
    [[ "$diskfull_mount_src" != *","* && "$diskfull_mount_src" != *$'\n'* && "$diskfull_mount_src" != *$'\r'* &&
       ( "$diskfull_mount_type" == "bind" && "$diskfull_mount_src" == /* ||
         "$diskfull_mount_type" == "volume" && "$diskfull_mount_src" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ) ]] || {
      echo "invalid diskfull mount source" >&2; exit 1
    }
    diskfull_image="$(docker inspect -f '{{.Image}}' "$diskfull_id")"
    [[ "$diskfull_image" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "invalid worker image identity" >&2; exit 1; }
    diskfull_max_kib="${SOAK_DISKFULL_MAX_KIB:-1048576}"
    [[ "$diskfull_max_kib" =~ ^[1-9][0-9]{0,9}$ ]] || {
      echo "invalid SOAK_DISKFULL_MAX_KIB" >&2; exit 1
    }
    diskfull_df="$(diskfull_df_line)" || { echo "cannot read diskfull capacity" >&2; exit 1; }
    diskfull_stats="$(awk '{capacity=$2; free=$4} END {if (NR!=1) exit 1; print capacity, free}' <<<"$diskfull_df")" || {
      echo "invalid diskfull capacity output" >&2; exit 1
    }
    read -r diskfull_capacity avail <<<"$diskfull_stats"
    [[ "$diskfull_capacity" =~ ^[1-9][0-9]{0,12}$ && "$avail" =~ ^[0-9]{1,13}$ ]] &&
      (( diskfull_capacity <= diskfull_max_kib && avail <= diskfull_capacity )) || {
      echo "diskfull filesystem capacity is invalid or exceeds the configured limit" >&2; exit 1
    }
    # verified-full slack: APFS bottoms out near ~32MiB reserved even at
    # ENOSPC, so "filled" must tolerate a floor well above a few MiB; 64MiB
    # still leaves the workload only tens of seconds of runway.
    leave=$(( 64 * 1024 ))
    # The acceptance floor is separate from the dd target: on a 160GiB
    # APFS-in-sparseimage volume ENOSPC lands at ~230-300MiB avail (a34 R2/R3
    # filled to 159.77GiB yet failed the old leave+1MiB check). 512MiB still
    # proves the volume hit its own bottom — it cannot be faked with a few
    # MiB of real free space — without pretending a filesystem's reserve is
    # smaller than it is.
    floor_slack=$(( 512 * 1024 ))
    (( avail > leave + 1024 )) || { echo "not enough space to fill" >&2; exit 1; }
    diskfull_host_file=""
    if diskfull_src_dir="$(diskfull_host_path)"; then
      # Bind mount reachable from the host: create the fill file on the host
      # side, but OUTSIDE the shared subtree. The VM process opens host files
      # that live inside the share (a host-created fill under the shared dir
      # still ends up fd-pinned after unlink, h1run13 probe 2026-11-15), so
      # inside-share host fills share the guest-created fill's ~10min stale
      # ENOSPC aftermath. A sibling file at the volume root is unreachable
      # from the guest, fills the same statfs, and a host-side rm reclaims
      # its blocks immediately.
      diskfull_host_dir="$(dirname "$diskfull_src_dir")"
      [[ "$(df -P "$diskfull_host_dir" | awk 'NR==2 {print $1}')" == \
         "$(df -P "$diskfull_src_dir" | awk 'NR==2 {print $1}')" ]] || {
        echo "diskfull data dir has no same-filesystem sibling outside the share (use a data/ subdirectory inside the isolated volume)" >&2; exit 1
      }
      diskfull_host_file="$(mktemp "$diskfull_host_dir/.soak-fill.XXXXXX")" || {
        echo "cannot create diskfull temporary file on host" >&2; exit 1
      }
      [[ "$diskfull_host_file" =~ ^.*/\.soak-fill\.[[:alnum:]]{6}$ ]] || {
        echo "invalid diskfull temporary file path" >&2; exit 1
      }
      # No guest path: the fill file lives outside the share root.
      diskfull_path=""
    else
      diskfull_path="$(cex "$diskfull_id" mktemp /data/.soak-fill.XXXXXX)"
      [[ "$diskfull_path" =~ ^/data/\.soak-fill\.[[:alnum:]]{6}$ ]] || {
        echo "invalid diskfull temporary file path" >&2; exit 1
      }
    fi
    trap diskfull_cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    if [[ -n "$diskfull_host_file" ]]; then
      # Same contract as the container helper below: dd writes real blocks or
      # dies on ENOSPC, and count overshoots to the volume capacity because
      # APFS "available" outruns real writable headroom. Runs as a job so the
      # EXIT trap's jobs cleanup kills a still-running fill on abort.
      dd if=/dev/zero of="$diskfull_host_file" bs=1m \
        count=$(( diskfull_capacity / 1024 )) 2>/dev/null &
      wait "$!" && diskfull_rc=0 || diskfull_rc=$?
    else
      diskfull_token="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
      diskfull_helper_id="$(docker create --network none --cap-drop ALL --memory 64m --pids-limit 32 \
        --label "binlogserver.soak.diskfill=$diskfull_token" \
        --mount "type=$diskfull_mount_type,src=$diskfull_mount_src,dst=/data" \
        --entrypoint sh "$diskfull_image" -c \
        `# never fallocate: on virtiofs-backed APFS it can "succeed" with a ` \
        `# sparse file (logical size, ~0 blocks), faking the fill without ever ` \
        `# producing ENOSPC (blocker ck0018, attempt-27 round 3); dd writes real ` \
        `# blocks or dies on ENOSPC, both of which the df/degrade arbiters read` \
        `# count deliberately overshoots to the volume capacity: APFS "available"` \
        `# outruns real writable headroom (a34: dd completed avail-64MiB with ` \
        `# ~14GiB still free), so only an ENOSPC death proves the floor` \
        "dd if=/dev/zero of=$diskfull_path bs=1M count=$(( diskfull_capacity / 1024 )) oflag=direct 2>/dev/null || dd if=/dev/zero of=$diskfull_path bs=1M count=$(( diskfull_capacity / 1024 ))")"
      [[ "$diskfull_helper_id" =~ ^[0-9a-f]{64}$ ]] || { echo "invalid diskfull helper identity" >&2; exit 1; }
      [[ "$(diskfull_data_mount "$diskfull_helper_id")" == "$diskfull_mount" ]] || {
        echo "diskfull helper mount does not match worker" >&2; exit 1
      }
      docker start "$diskfull_helper_id" >/dev/null
      diskfull_exit="$(mktemp "$WORK/diskfill-exit.XXXXXX")"
      docker wait "$diskfull_helper_id" >"$diskfull_exit" &
      wait "$!" || true
      diskfull_rc="$(cat "$diskfull_exit")"
    fi
    [[ "$diskfull_rc" =~ ^[0-9]+$ ]] || { echo "diskfull fill result is unreadable" >&2; exit 1; }
    # The workload keeps consuming /data while the fill runs, so the dd
    # commonly terminates on ENOSPC before finishing its count; the df check
    # below is the arbiter of whether the filesystem actually filled.
    (( diskfull_rc == 0 )) || echo "diskfull fill exited rc=$diskfull_rc; verifying fill via df" >&2
    # statfs through virtiofs can lag or diverge from the host-side floor —
    # the guest may report GiB free while writes already hit real ENOSPC —
    # so the product's own reaction is a second arbiter: a degraded task
    # state or a disk finding during the window proves the fill even when
    # df never reports the floor. Poll both for up to ~90s.
    diskfull_low=""; diskfull_degraded=0
    for diskfull_poll in $(seq 1 "${DISKFULL_FILL_TRIES:-45}"); do
      diskfull_read="$(diskfull_df_avail)"
      [[ "$diskfull_read" =~ ^[0-9]+$ ]] || { echo "cannot read post-fill space" >&2; exit 1; }
      [[ -z "$diskfull_low" || "$diskfull_read" -lt "$diskfull_low" ]] && diskfull_low="$diskfull_read"
      diskfull_st="$(curl -fsS "${AUTH[@]}" --max-time 4 "$API/api/tasks/$TASK_ID" 2>/dev/null | jq -r '.state // "?"' 2>/dev/null)"
      diskfull_open="$(curl -fsS "${AUTH[@]}" --max-time 4 "$API/api/findings?status=open&limit=50" 2>/dev/null)"
      if [[ -n "$diskfull_st" && "$diskfull_st" != "RUNNING" ]] ||
         grep -Eq 'DISK_LIST_FAILED|CHECKPOINT_AHEAD|OPEN_TAIL_CUT_FAILED' <<<"$diskfull_open"; then
        diskfull_degraded=1; break
      fi
      (( diskfull_low <= leave + 1024 )) && break
      sleep 2
    done
    # Probe arbiter: try to land 16MiB on the volume through the worker.
    # "writes still succeed" is the one signal that cannot lie about whether
    # the filesystem is full — df floors and task degradation are heuristics
    # whose timing varies, an ENOSPC on a real write is not.
    diskfull_probe_rc="$(cex "$diskfull_id" sh -c \
      'dd if=/dev/zero of=/data/.soak-probe bs=1M count=16 oflag=direct 2>/dev/null; rc=$?; rm -f /data/.soak-probe; exit $rc' \
      >/dev/null 2>&1; echo $?)"
    diskfull_blocks="$(diskfull_fill_blocks)"
    [[ "$diskfull_low" =~ ^[0-9]+$ && "$diskfull_blocks" =~ ^[0-9]+$ ]] &&
      (( diskfull_blocks / 2 >= (avail - leave) / 2 )) &&
      (( diskfull_low <= floor_slack + 1024 || diskfull_degraded == 1 || diskfull_probe_rc != 0 )) || {
      echo "diskfull helper did not fill the expected capacity (low=${diskfull_low:-?} blocks=${diskfull_blocks:-?} degraded=$diskfull_degraded probe_rc=$diskfull_probe_rc avail=$avail leave=$leave floor_slack=$floor_slack)" >&2; exit 1
    }
    fault_pause "$dur"
    diskfull_stop_helper
    # The fault window is already applied at this point; a reclaim-verify
    # failure is a harness hygiene issue, not proof the leg never ran —
    # surface it but let record() write the leg (a41 r1/r2 ate the row).
    diskfull_release_fill || \
      echo "diskfull release verification failed (fault window was applied)" >&2
    trap - EXIT INT TERM
    # cluster: local-disk-full makes binlog writes fail -> runner error events and
    # a LEASE_DEGRADED/RETRY cycle + possible lease handoff to the peer worker.
    # Persist-failed findings are for meta writes, not local disk.
    record "DISK_LIST_FAILED,EVT:TASK_RUNNER_ERROR" ;;
  minio-down)
    dc stop s3mock
    sleep 5
    force_seal
    sleep "$((dur - 5))"
    dc start s3mock
    record "UPLOAD_LATE,UPLOAD_UNVERIFIED,UPLOAD_RECORD_FAILED,METRIC:binlog_server_upload_failures_total" ;;
  minio-503)
    (( dur >= 5 )) || { echo "object outage duration must be at least 5 seconds" >&2; exit 1; }
    curl -fsS --max-time 10 "$PROXY_CTRL/capabilities" | jq -e '.conditional_switch == true and .conditional_switch_owner == true' >/dev/null || {
      echo "object proxy lacks conditional switching" >&2; exit 1
    }
    [[ "$(minio_target)" == "minio" ]] || { echo "object proxy is not at its original target" >&2; exit 1; }
    minio_owner="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
    trap - ERR
    trap minio_route_cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    minio_route_dirty=1
    curl -fsS "$PROXY_CTRL/point?name=minio&to=http503&cut=1&if=minio&owner=$minio_owner" >/dev/null
    [[ "$(minio_target)" == "http503" ]] || { echo "object 503 routing was not confirmed" >&2; exit 1; }
    fault_pause 5
    cex "$PREFIX-$(src_now)" mysql -uroot -proot -e "FLUSH BINARY LOGS;"
    fault_pause "$((dur - 5))"
    [[ "$(minio_target)" == "http503" ]] || { echo "object 503 routing changed during injection" >&2; exit 1; }
    restore_minio_route
    trap - EXIT INT TERM
    record "UPLOAD_LATE,UPLOAD_UNVERIFIED,UPLOAD_RECORD_FAILED,METRIC:binlog_server_upload_failures_total" ;;
  minio-tamper|minio-delete)
    # newest sealed object: the verify pass hashes the recent tier first, so an
    # old object may sit beyond the wait budget; a corrupt newest object is
    # still an honest OBJECT_CORRUPT signal on uploaded data.
    obj="$(s3_keys | awk '{k=$0; sub(/\.(open|sealed)\.e[0-9]+$/,"",k); n=k; sub(/.*\./,"",n); if(n+0>m){m=n+0; line=$0}} END{print line}')"
    if [[ "$fault" == "minio-tamper" ]]; then
      kind="OBJECT_CORRUPT"
    else
      kind="I6_MISSING_OBJECT"
    fi
    [[ -n "$obj" ]] || { echo "no object for $fault" >&2; exit 1; }
    object_url="$S3_HTTP/$BUCKET/$obj"
    object_original="$(mktemp "$WORK/object-original.XXXXXX")"
    curl -fsS "$object_url" >"$object_original"
    object_modified=""
    if [[ "$fault" == "minio-tamper" ]]; then
      (( $(wc -c <"$object_original") > 13 )) || { echo "object too short to tamper" >&2; exit 1; }
      object_modified="$(mktemp "$WORK/object-modified.XXXXXX")"
      cp "$object_original" "$object_modified"
      printf 'X' | dd of="$object_modified" bs=1 seek=13 conv=notrunc 2>/dev/null
      if cmp -s "$object_original" "$object_modified"; then
        printf 'Y' | dd of="$object_modified" bs=1 seek=13 conv=notrunc 2>/dev/null
      fi
    fi
    object_dirty=1
    trap object_cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    if [[ "$fault" == "minio-tamper" ]]; then
      curl -fsS -X PUT --data-binary "@$object_modified" "$object_url" >/dev/null
    else
      curl -fsS -X DELETE "$object_url" >/dev/null
    fi
    wait_object_finding "$kind" "$obj"
    restore_object
    trap - EXIT INT TERM
    record "$kind" "$obj" ;;
  minio-throttle) # rate-limit the proxy->s3mock leg: uploads queue behind a 64kbit pipe
    trap - ERR
    network_guard
    ip="$(target_ip "$PREFIX-s3mock")"
    network_qdisc=1
    cex "$PREFIX-proxy" sh -c "tc qdisc add dev eth0 root handle 1: prio && tc qdisc add dev eth0 parent 1:3 handle 30: netem rate 64kbit && tc filter add dev eth0 protocol ip parent 1:0 u32 match ip dst $ip flowid 1:3"
    fault_pause "$dur"
    network_restore
    trap - EXIT INT TERM
    record "UPLOAD_LATE,UPLOAD_UNVERIFIED,UPLOAD_RECORD_FAILED,METRIC:binlog_server_upload_failures_total" "s3mock" ;;
  switchover-good)
    # A clean promotion must hand the task a new primary that covers everything
    # already captured — otherwise the server's stale-primary guard correctly
    # fails the task. Freeze commits on the current source under FTWRL, wait
    # until the other source has applied the frozen set, then cut.
    cur="$(curl -fsS "$PROXY_CTRL/status" | jq -r '.source.to // empty')"
    case "$cur" in a) next=b ;; b) next=a ;; *) echo "unknown current source: $cur" >&2; exit 1 ;; esac
    lock_query="DO SLEEP(120 + 0 * $$)"
    lid=""
    trap 'unlock_source "$cur" "$lid" "$lock_query"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    docker exec -d "$PREFIX-src-$cur" mysql -uroot -proot -e "FLUSH TABLES WITH READ LOCK; $lock_query;"
    for _ in $(seq 1 15); do
      lid="$(docker exec "$PREFIX-src-$cur" mysql -uroot -proot -Nse \
        "SELECT ID FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() AND INFO LIKE '%$lock_query%' LIMIT 1" 2>/dev/null | tr -d ' \r\n')" || lid=""
      [[ "$lid" =~ ^[0-9]+$ ]] && break
      sleep 1
    done
    [[ "$lid" =~ ^[0-9]+$ ]] || { echo "source lock was not confirmed; refusing to cut" >&2; exit 1; }
    covered=0
    for _ in $(seq 1 120); do
      current_exec="$(docker exec "$PREFIX-src-$cur" mysql -uroot -proot -r -Nse "SELECT @@GLOBAL.GTID_EXECUTED" 2>/dev/null | tr -d ' \r\n')"
      [[ -n "$current_exec" ]] || { sleep 1; continue; }
      covered="$(docker exec "$PREFIX-src-$next" mysql -uroot -proot -Nse "SELECT GTID_SUBSET('$current_exec', @@GLOBAL.GTID_EXECUTED)" 2>/dev/null | tr -d ' \r\n')"
      [[ "$covered" == "1" ]] && break
      sleep 2
    done
    if [[ "$covered" != "1" ]]; then
      echo "src-$next never caught up to src-$cur; refusing to cut" >&2
      exit 1
    fi
    live_lid="$(docker exec "$PREFIX-src-$cur" mysql -uroot -proot -Nse \
      "SELECT ID FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() AND INFO LIKE '%$lock_query%' LIMIT 1" 2>/dev/null | tr -d ' \r\n')"
    [[ "$live_lid" == "$lid" ]] || { lid=""; echo "source lock expired; refusing to cut" >&2; exit 1; }
    docker exec "$PREFIX-src-$next" mysql -uroot -proot -e "STOP REPLICA;" # detach before clients move
    live_lid="$(docker exec "$PREFIX-src-$cur" mysql -uroot -proot -Nse \
      "SELECT ID FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() AND INFO LIKE '%$lock_query%' LIMIT 1" 2>/dev/null | tr -d ' \r\n')"
    [[ "$live_lid" == "$lid" ]] || { lid=""; echo "source lock expired during promotion; refusing to cut" >&2; exit 1; }
    curl -fsS "$PROXY_CTRL/point?name=source&to=$next&cut=1"
    unlock_source "$cur" "$lid" "$lock_query"
    lid=""
    trap - EXIT INT TERM
    sleep "$dur"
    # mutual resync: each side keeps pulling the other so no committed GTID
    # ever sits uncovered on one source — otherwise a later promotion meets a
    # primary whose purged set the backup cannot span and is rightly refused
    resync_replica "$cur" "$next" || true
    resync_replica "$next" "$cur" || true
    record "SOURCE_SWITCHOVER" ;;
  switchover-stale)
    # the stale side is whichever backend is NOT live: it lacks the live side's
    # latest commits, so the server's stale-primary guard should refuse it.
    cur="$(curl -fsS "$PROXY_CTRL/status" | jq -r '.source.to')"
    stale="b"; [[ "$cur" == "b" ]] && stale="a"
    cex "$PREFIX-src-$stale" mysql -uroot -proot -e "STOP REPLICA;" || true
    sleep 3
    # a cut before the checkpoint owns a live-side marker lets the stale side
    # pass the coverage probe (it replicates everything the backup has) — the
    # task then continues onto the stale side, moves the chain tail there,
    # and no repoint can ever bring it back. Wait for coverage first.
    cut_guard "$cur"
    curl -fsS "$PROXY_CTRL/point?name=source&to=$stale&cut=1"
    sleep "$dur"
    repoint_chain_tail "$cur" "$stale"
    resync_replica "$cur" "$stale" || true
    curl -fsS "${AUTH[@]}" -X POST "$API/api/tasks/$TASK_ID/start" >/dev/null 2>&1 || true
    record "STORAGE_INCONSISTENT,STREAM_REGRESSION,EVT:TASK_FAILED,SOURCE_UNREACHABLE,DUMP_STALLED" ;;
  switchover-purged)
    # Fabricate the mixed state the sp0001 cell proved must be refused: the
    # non-live source has applied every required GTID, but its early binlog
    # FILES are purged — part of the checkpoint-required transactions are
    # unrecoverable while later ones are still readable. Refuse to inject when
    # that state cannot be proven first; never pretend the gap exists.
    cur="$(curl -fsS "$PROXY_CTRL/status" | jq -r '.source.to // empty')"
    case "$cur" in a) stale=b ;; b) stale=a ;; *) echo "unknown current source: $cur" >&2; exit 1 ;; esac
    resync_replica "$stale" "$cur"
    covered=0
    for _ in $(seq 1 300); do
      current_exec="$(cex "$PREFIX-src-$cur" mysql -uroot -proot -r -Nse "SELECT @@GLOBAL.GTID_EXECUTED" 2>/dev/null | tr -d ' \r\n')"
      [[ -n "$current_exec" ]] || { sleep 1; continue; }
      covered="$(cex "$PREFIX-src-$stale" mysql -uroot -proot -Nse "SELECT GTID_SUBSET('$current_exec', @@GLOBAL.GTID_EXECUTED)" 2>/dev/null | tr -d ' \r\n')"
      [[ "$covered" == "1" ]] && break
      sleep 2
    done
    [[ "$covered" == "1" ]] || { echo "src-$stale never caught up to src-$cur; refusing purged cut" >&2; exit 1; }
    # freeze the stale side, then let the task's checkpoint own one more live
    # transaction: the coverage probe must refuse the cut itself, so the chain
    # tail stays on the live side and repointing back is a real recovery.
    cex "$PREFIX-src-$stale" mysql -uroot -proot -e "STOP REPLICA;" || true
    cut_guard "$cur"
    # two flush boundaries, then purge to the second-newest file: the pre-flush
    # tail keeps the newest required transactions readable while everything
    # earlier is purged — a real mixed state, not an all-missing one.
    cex "$PREFIX-src-$stale" mysql -uroot -proot -e "FLUSH BINARY LOGS; FLUSH BINARY LOGS;"
    keep="$(cex "$PREFIX-src-$stale" mysql -uroot -proot -Nse 'SHOW BINARY LOGS;' | tail -2 | head -1 | cut -f1 | tr -d ' \r\n')"
    [[ "$keep" =~ ^[-A-Za-z0-9._]+$ ]] || { echo "cannot read the stale binlog inventory" >&2; exit 1; }
    cex "$PREFIX-src-$stale" mysql -uroot -proot -e "PURGE BINARY LOGS TO '$keep';"
    curl -fsS "$PROXY_CTRL/point?name=source&to=$stale&cut=1"
    sleep "$dur"
    repoint_chain_tail "$cur" "$stale"
    resync_replica "$cur" "$stale" || true
    curl -fsS "${AUTH[@]}" -X POST "$API/api/tasks/$TASK_ID/start" >/dev/null 2>&1 || true
    record "SOURCE_SWITCHOVER" "src-$stale" ;;
  kill-worker)
    c="$(owner_container)"
    docker kill -s KILL "$c"
    sleep "$dur"
    dc up -d "${c#"$PREFIX"-}" >/dev/null 2>&1 || docker start "$c" >/dev/null
    record "EVT:TASK_START_DISPATCHED,EVT:TASK_RUNNER_ERROR,EVT:TASK_RUNNING,DUMP_STALLED" ;;
  kill-meta)
    # stop, not kill: meta has restart=unless-stopped so docker would heal a
    # kill mid-window; stop marks intent and keeps the fault in place.
    dc stop -t 2 meta
    sleep "$dur"
    dc start meta
    record "META_UNREACHABLE,TASK_PERSIST_FAILED,METADATA_WRITE_BLOCKED,FINDINGS_PERSIST_FAILED,HEALTH_STALE" ;;
  meta-ro)
    cex "$PREFIX-meta" mysql -uroot -proot -e "SET GLOBAL read_only=ON; SET GLOBAL super_read_only=ON;"
    sleep "$dur"
    cex "$PREFIX-meta" mysql -uroot -proot -e "SET GLOBAL super_read_only=OFF; SET GLOBAL read_only=OFF;"
    record "TASK_PERSIST_FAILED,METADATA_WRITE_BLOCKED,FINDINGS_PERSIST_FAILED,EVENT_PERSIST_FAILED,META_UNREACHABLE,HEALTH_STALE,EVT:TASK_RUNNER_ERROR" ;;
  meta-cut)
    # meta traffic rides the dedicated proxy-meta forwarder — the DROP rules
    # belong on its eth0, not the bulk proxy's
    ip="$(target_ip "$PREFIX-meta")"
    cex "$PREFIX-proxy-meta" iptables -A OUTPUT -d "$ip" -j DROP
    cex "$PREFIX-proxy-meta" iptables -A INPUT -s "$ip" -j DROP
    sleep "$dur"
    cex "$PREFIX-proxy-meta" iptables -D OUTPUT -d "$ip" -j DROP || true
    cex "$PREFIX-proxy-meta" iptables -D INPUT -s "$ip" -j DROP || true
    record "META_UNREACHABLE,TASK_PERSIST_FAILED,HEALTH_STORE_UNAVAILABLE,EVT:TASK_LEASE_DEGRADED" ;;
  clock)
    # ADR 0009 时钟: a ±5min guest clock jump on a real running task inside a
    # private no-NIC VM. clock_window.py boots the VM worker, creates a
    # dedicated vm-clock-<run> task on the same proxy source with its own
    # server_id (cross-host takeover of an un-uploaded open tail is honestly
    # refused by SEGMENT_NOT_ON_WORKER, so the window never moves task 1),
    # operator-stops task 1 and the compose workers so the claim lands on the
    # VM deterministically, verifies the probe and zero CRITICAL findings,
    # then power-kills the VM; the compose workers and task 1 are restarted
    # afterwards — evidence under $SOAK_WORK/vmclock/.
    [[ -n "${SOAK_VM_BASE:-}" && -n "${SOAK_VM_ARTIFACTS:-}" && -n "${SOAK_RUN_ID:-}" ]] || {
      echo "clock requires SOAK_VM_BASE, SOAK_VM_ARTIFACTS and SOAK_RUN_ID" >&2; exit 3; }
    COMPOSE_FILE="$COMPOSE" python3 "$ROOT_DIR/scripts/soak/vmworker/clock_window.py"
    record "EVT:TASK_START_DISPATCHED,EVT:TASK_LEASE_LOST,EVT:TASK_LEASE_DEGRADED" ;;
  *)
    echo "unknown fault: $fault" >&2; exit 2 ;;
esac
END_TS="$(ts)"
printf '[inject] %s applied ts=%s..%s\n' "$fault" "$START_TS" "$END_TS"
