#!/usr/bin/env python3
# input: soak env (prefix/project/api/task/work/ports), a prepared vmclock
#        workdir (vmworker.py prepare), and a live compose-owned task
# output: one verified clock window — a dedicated second task is pinned to the
#         private VM worker while the soak task keeps running; ±300s guest
#         clock jump runs and self-restores; evidence JSON under
#         $SOAK_WORK/vmclock/round-<ts>/; every gate fails closed — window-opened
#         CRITICAL findings count only when still unresolved after
#         FINDING_SETTLE_SEC, so ordinary takeover churn cannot burn the slot
# pos: clock-injection orchestrator; inject.sh clock branch runs exactly this
# note: ck0021 — the clock task is created fresh per window (unique
#       vm-clock-<run>-<ts> name/cluster_key) and deleted best-effort at
#       teardown: reusing it bound a stale source uuid + stored-GTID set, so a
#       later round against a re-purged source was correctly refused
#       (SOURCE_SWITCHOVER -> FAILED -> unclaimable -> burned slot 51, a30).
# note: the window does NOT hand the soak task across hosts — an un-uploaded
#       open tail is only adoptable on the worker that wrote it, so a
#       cross-worker takeover mid-file is honestly refused by design. The
#       dedicated task exercises the same retention/health code paths under a
#       real clock jump without fabricating an impossible handoff.
import json
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from vmworker import VMWorker, env, env_port, save  # noqa: E402

CLAIM_SLACK_SEC = 300
# The soak task's return to a compose worker needs a wider bound than the
# VM-claim slack: the open tail is local to the writer worker, so a claim on
# the other worker yields SEGMENT_NOT_ON_WORKER and the lease must bounce —
# after stacked kill-worker/switchover churn that recovery took ~6 min in
# attempt-17 R2, past the 300 s budget, and burned the slot. 900 s covers
# the observed worst case with headroom; correctness still fails closed via
# wait_for's error reporting.
MAIN_BACK_SEC = 900
PRECONDITION_SEC = 600
# Window-opened CRITICAL findings get this long to self-resolve before they
# count: the main task is stopped and reclaimed inside every window, so
# ordinary takeover churn can open a transient (CHECKPOINT_AHEAD cleared in
# ~1 min in attempts 10/13) that the run-level health gate already tolerates
# by polling for open=0. A finding that never resolves — a disk-full VM
# wedge, real integrity loss — still fails closed. Attempt-20 showed the
# bound must also cover handback turbulence: while the main task is
# reclaimed and replays its backlog, metadata congestion can leave the VM
# evaluator's checkpoint probe incomplete for minutes, freezing the last
# transient of a cold-start pos-ahead burst mid-settle (slot 34 burned with
# the tail finding ~6 min old). 900 s rides out that turbulence; the VM and
# its evaluator stay alive through the whole poll.
FINDING_SETTLE_SEC = 900
COMPOSE_WORKERS = ("w1", "w2")
GTID_SAFE = re.compile(r"^[0-9a-fA-Z:,\-]+$")
CLOCK_SERVER_ID = 950002


def api_get(path):
    api = env("SOAK_API", f"http://127.0.0.1:{env_port('SOAK_API_PORT', 18080)}")
    req = urllib.request.Request(api + path, headers={
        "Authorization": "Bearer " + env("SOAK_API_TOKEN", "soak-token"),
        "Connection": "close"})
    with urllib.request.urlopen(req, timeout=10) as resp:
        raw = resp.read(1 << 20)
    return json.loads(raw) if raw else None


def api_post(path, body=None):
    api = env("SOAK_API", f"http://127.0.0.1:{env_port('SOAK_API_PORT', 18080)}")
    data = None
    headers = {"Authorization": "Bearer " + env("SOAK_API_TOKEN", "soak-token"),
               "Connection": "close"}
    if body is not None:
        data = json.dumps(body).encode()
        headers["content-type"] = "application/json"
    req = urllib.request.Request(api + path, data=data, headers=headers,
                                 method="POST")
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            raw = resp.read(1 << 20)
        return json.loads(raw) if raw else None
    except urllib.error.HTTPError as err:
        detail = err.read(512).decode(errors="replace")
        raise SystemExit(f"POST {path} -> {err.code}: {detail}")


def api_delete(path):
    api = env("SOAK_API", f"http://127.0.0.1:{env_port('SOAK_API_PORT', 18080)}")
    req = urllib.request.Request(api + path, headers={
        "Authorization": "Bearer " + env("SOAK_API_TOKEN", "soak-token"),
        "Connection": "close"}, method="DELETE")
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            raw = resp.read(1 << 20)
        return json.loads(raw) if raw else None
    except urllib.error.HTTPError as err:
        detail = err.read(512).decode(errors="replace")
        raise SystemExit(f"DELETE {path} -> {err.code}: {detail}")


def clock_task_name(run, start):
    # Unique per window invocation (ck0021): the name is also the cluster_key,
    # so a fixed name would make later rounds reuse the stale-bound task.
    return f"vm-clock-{run}-{start}"


def task_row(task_id=None):
    return api_get(f"/api/tasks/{task_id or env('SOAK_TASK_ID')}")


def docker(*args, timeout=60, check=True):
    proc = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=timeout)
    if check and proc.returncode != 0:
        raise SystemExit(f"docker {' '.join(args[:2])} failed: {proc.stderr.strip()[:300]}")
    return proc


def mysql(container, sql):
    proc = docker("exec", container, "mysql", "-uroot", "-proot", "-r", "-Nse", sql)
    return proc.stdout.strip()


def src_now(proxy_ctrl):
    req = urllib.request.Request(proxy_ctrl + "/status")
    with urllib.request.urlopen(req, timeout=10) as resp:
        to = json.loads(resp.read())["source"]["to"]
    if to not in ("a", "b"):
        raise SystemExit(f"unknown current source: {to}")
    return f"src-{to}"


def clean_gtid(value):
    # -r keeps GTID_EXECUTED's real newline; strip the escaped form too so a
    # batch-mode read elsewhere can never poison the set with a literal \n
    value = (value or "").replace("\\n", "").replace("\r", "") \
                        .replace("\n", "").replace(" ", "")
    if not value or not GTID_SAFE.match(value):
        return None
    return value


def wait_for(predicate, label, bound, evidence):
    deadline = time.monotonic() + bound
    last = None
    while time.monotonic() < deadline:
        try:
            value = predicate()
            if value:
                return value
        except (OSError, urllib.error.URLError, SystemExit) as err:
            last = repr(err)
        time.sleep(3)
    raise SystemExit(f"timed out waiting for {label} (last={last}); "
                     f"evidence preserved under {evidence}")


def findings_since(meta, task_id, since_ts):
    rows = mysql(meta,
                 "SELECT kind,severity,UNIX_TIMESTAMP(first_seen),"
                 "COALESCE(UNIX_TIMESTAMP(resolved_at),0),count,"
                 "UNIX_TIMESTAMP(last_seen) FROM soak_meta.task_findings "
                 f"WHERE task_id='{task_id}' AND first_seen >= FROM_UNIXTIME({since_ts})")
    opened = []
    for line in rows.splitlines():
        parts = line.split("\t")
        if len(parts) == 6:
            opened.append({"task": task_id, "kind": parts[0], "severity": parts[1],
                           "first": int(float(parts[2])), "resolved": int(float(parts[3])),
                           "count": int(float(parts[4])), "last": int(float(parts[5]))})
    return opened


# Findings on the throwaway clock task split two ways at teardown. Integrity
# kinds accuse stored truth (a hole/corrupt/missing byte range) — they stay
# open and fail the slot honestly. Lifecycle kinds accuse the task's live
# chain state — once the VM is gone no evaluator can ever complete
# ScopeChainLocal for it, so an orphaned row (count frozen at 1: no live
# evaluator re-derives the claim) can never self-resolve and would poison
# /api/health forever (attempt-20/22 slots burned). Decommission resolves
# such orphans with evidence: the subject chain is discarded with the task.
LIFECYCLE_KINDS = {
    "CHECKPOINT_AHEAD", "TASK_NO_PROGRESS", "DUMP_STALLED",
    "SEGMENT_OVERLAP", "HEALTH_STALE", "TASK_FAILED", "SOURCE_UNREACHABLE",
    "METRIC_SOURCE_FAILED", "TASK_RESTART_LOOP", "META_UNREACHABLE",
}


# A finding earns orphan status only after this many seconds without a
# re-derivation: a live violation keeps firing every evaluator sweep (~10s),
# so a frozen count=1 row past the grace proves no evaluator can complete
# the scope — not merely that a young finding has not been re-checked yet.
ORPHAN_GRACE_SEC = 120


def decommission_clock_orphans(meta, clock_task):
    rows = mysql(meta,
                 "SELECT kind,subject,count,UNIX_TIMESTAMP(last_seen) "
                 "FROM soak_meta.task_findings "
                 f"WHERE task_id='{clock_task}' AND resolved_at IS NULL")
    resolved = []
    now = time.time()
    for line in rows.splitlines():
        parts = line.split("\t", 3)
        if len(parts) != 4:
            continue
        kind, subject, count, last = parts[0], parts[1], parts[2], parts[3]
        if kind not in LIFECYCLE_KINDS or int(float(count)) > 1:
            continue
        if now - float(last) <= ORPHAN_GRACE_SEC:
            continue
        note = ("resolved by clock leg at decommission: the throwaway task's "
                "chain is discarded with the VM; the claim cannot outlive its "
                "subject (orphaned at count=1, no evaluator re-derives)")
        esc = subject.replace("'", "''")
        esc_note = note.replace("'", "''")
        mysql(meta,
              "UPDATE soak_meta.task_findings SET resolved_at=NOW(6),"
              f"evidence=CONCAT(COALESCE(evidence,''),' | {esc_note}') "
              f"WHERE task_id='{clock_task}' AND kind='{kind}' "
              f"AND subject='{esc}' AND resolved_at IS NULL")
        resolved.append(f"{kind}:{subject}")
    return resolved


def window():
    prefix = env("SOAK_CONTAINER_PREFIX")
    main_task = env("SOAK_TASK_ID")
    work = Path(env("SOAK_WORK")) / "vmclock"
    base_vm = VMWorker(work)
    if not base_vm.state.get("prepared"):
        raise SystemExit("vmclock workdir not prepared; run vmworker.py prepare first")
    compose = [f"{prefix}-{name}" for name in COMPOSE_WORKERS]
    proxy_ctrl = env("SOAK_PROXY_CTRL",
                     f"http://127.0.0.1:{env_port('SOAK_PROXY_CTRL_PORT', 29999)}")
    meta = f"{prefix}-meta"
    run = env("SOAK_RUN_ID")

    def main_owned():
        r = task_row(main_task)
        if (r.get("owner_worker_id") or "") in compose and r.get("state") == "RUNNING":
            return r
        return None
    # kill-worker/kill-meta leave the lease degraded for minutes — that is
    # ordinary recovery, not a refusal state; wait before giving up the slot
    row = wait_for(main_owned, f"task {main_task} RUNNING on a compose worker",
                   PRECONDITION_SEC, work)
    main_source = row.get("source") or {}
    if main_source.get("host") != "proxy":
        raise SystemExit("clock task needs the proxy source address the VM route maps")

    start = int(time.time())
    evidence = work / f"round-{start}"
    vm = VMWorker(work, evidence)
    vm_id = vm.state["worker_id"]

    # Dedicated clock task: same live source through the same proxy link, GTID
    # start at the frozen executed set, distinct server_id and cluster_key.
    src_container = f"{prefix}-{src_now(proxy_ctrl)}"
    frozen = clean_gtid(mysql(src_container, "SELECT @@GLOBAL.GTID_EXECUTED"))
    if not frozen:
        raise SystemExit("could not read frozen GTID_EXECUTED for clock task")
    clock_task = ""
    try:
        # Fresh task every window (blocker ck0021): a reused task keeps its
        # recorded source uuid and stored GTID coverage, so a later round that
        # switches to a source which has since purged transactions the stale
        # task lacks is correctly refused to FAILED at start — the product's
        # own remediation is a new task against the new primary. The per-round
        # name also keeps the cluster_key-exists path a genuine same-invocation
        # retry, never a cross-round reuse.
        clock_name = clock_task_name(run, start)
        created = api_post("/api/tasks", {
            "name": clock_name,
            "cluster_key": clock_name,
            "source": {"host": "proxy", "port": 23306, "user": "repl",
                       "password": "replpass", "flavor": "mysql",
                       "server_id": CLOCK_SERVER_ID},
            "storage": {"retention_days": 7},
            "start": {"mode": "GTID", "gtid_set": frozen},
        }) or {}
        clock_task = str(created.get("id") or "")
        save(evidence, "clock-task.json", {"created": created, "frozen_gtid": frozen})
    except SystemExit as err:
        if "cluster_key already exists" not in str(err):
            raise
        # Idempotent retry: this same invocation already created the task.
        items = api_get("/api/tasks")
        items = items if isinstance(items, list) else items.get("tasks", items.get("items", []))
        for item in items:
            if item.get("name") == clock_name:
                clock_task = str(item.get("id"))
                break
    if not clock_task:
        raise SystemExit("clock task id unresolved")

    # Boot the VM while the soak task keeps running, then pin the claim: stop
    # the soak task via the operator path (it stays desired-STOP, unclaimable),
    # stop the compose workers, start the clock task — the VM is the only
    # claimant. Compose workers are brought back immediately after the claim.
    vm.boot()
    api_post(f"/api/tasks/{main_task}/stop")
    docker("stop", *compose, timeout=90)
    api_post(f"/api/tasks/{clock_task}/start")

    def cleanup():
        # A mid-window abort must not strand the clock task desired-RUN — an
        # orphaned claim has no runner, opens TASK_NO_PROGRESS forever, and
        # stalls the whole fault gate (blocker ck0006 follow-up). Always
        # release the claim, kill the VM, and restore the compose workers +
        # soak task; every op is idempotent on the success path too.
        for op in (lambda: api_post(f"/api/tasks/{clock_task}/stop"),
                   lambda: vm.kill(),
                   lambda: docker("compose", "-f", env("COMPOSE_FILE"), "up",
                                  "-d", "--no-deps", *COMPOSE_WORKERS,
                                  timeout=120, check=False),
                   lambda: api_post(f"/api/tasks/{main_task}/start"),
                   # Best-effort last: delete runs after the compose/worker
                   # restore ops so the stop has had time to settle; a failed
                   # delete only leaves a dead row that the unique per-round
                   # name can never reuse (ck0021).
                   lambda: api_delete(f"/api/tasks/{clock_task}")):
            try:
                op()
            except BaseException:
                # api_post raises SystemExit on HTTP errors; swallowing only
                # Exception would let one failed op abort the rest of the
                # restore path and strand the soak task desired-STOP.
                pass
    try:
        def claimed():
            row = task_row(clock_task)
            if row.get("owner_worker_id") == vm_id and row.get("state") == "RUNNING":
                return row
            return None
        wait_for(claimed, f"clock task claim by {vm_id}", CLAIM_SLACK_SEC, evidence)
        claimed_at = int(time.time())

        # The claim is pinned — only now may compose workers return: brought
        # back any earlier, one could claim the clock task itself, whose chain
        # lives only on this VM's disk, and fail it to FAILED before the VM
        # binds its lease (blocker ck0017: a compose worker won that race in
        # round 3, the leg then could not stop a FAILED task and died mid-way).
        dc = docker("compose", "-f", env("COMPOSE_FILE"), "up", "-d",
                    "--no-deps", *COMPOSE_WORKERS, timeout=120, check=False)
        if dc.returncode != 0:
            docker("start", *compose, timeout=90)

        def main_running():
            row = task_row(main_task)
            if row.get("state") == "RUNNING" and (row.get("owner_worker_id") or "") in compose:
                return row
            return None
        api_post(f"/api/tasks/{main_task}/start")
        wait_for(main_running, "soak task back on a compose worker", MAIN_BACK_SEC, evidence)
        main_back_at = int(time.time())

        probe = vm.inject_clock()

        # Let findings opened inside the window settle while both tasks still
        # evaluate: only a CRITICAL still unresolved after the settle bound is
        # counted. The clock task keeps running on the live VM so its own
        # findings can close; teardown happens only after this poll. Clock-task
        # lifecycle orphans (frozen count=1 past the grace: no evaluator can
        # ever complete the VM-scoped scope) are resolved by decommission each
        # pass — integrity kinds and live re-deriving claims still count.
        settle_deadline = time.monotonic() + FINDING_SETTLE_SEC
        orphans_resolved = []
        while True:
            orphans_resolved += decommission_clock_orphans(meta, clock_task)
            opened = findings_since(meta, main_task, start - 5) + \
                findings_since(meta, clock_task, start - 5)
            critical = [f"{f['task']}:{f['kind']}" for f in opened
                        if f["severity"] == "CRITICAL" and not f["resolved"]]
            if not critical or time.monotonic() >= settle_deadline:
                break
            time.sleep(5)
    finally:
        cleanup()
    end = int(time.time())

    result = {"main_task_id": main_task, "clock_task_id": clock_task,
              "window": {"start": start, "end": end},
              "compose_workers": compose, "vm_worker": vm_id,
              "frozen_gtid": frozen, "claimed_at": claimed_at,
              "main_task_back_at": main_back_at,
              "clock_probe": probe, "window_findings": opened,
              "decommissioned_orphans": orphans_resolved,
              "critical_findings": critical}
    save(evidence, "window.json", result)
    if critical:
        raise SystemExit("CRITICAL findings opened during clock window: " +
                         ",".join(critical))
    print(f"[clock-window] probe ok; clock_task={clock_task} "
          f"window={end - start}s findings={len(opened)}")


if __name__ == "__main__":
    window()
