#!/usr/bin/env python3
# input: soak env (prefix/project/api/task/work/ports), a prepared vmclock
#        workdir (vmworker.py prepare), and a live compose-owned task
# output: one verified clock window — compose workers stopped, private VM
#         worker takes over via lease expiry, ±300s guest clock jump runs and
#         self-restores, VM is power-killed, compose workers reclaim; evidence
#         JSON under $SOAK_WORK/vmclock/round-<ts>/; every gate fails closed
# pos: clock-injection orchestrator; inject.sh clock branch runs exactly this
# note: claim determinism comes from a forced seal boundary on BOTH sides of
#       the VM stint — each orphaned open tail is provably zero-event so each
#       takeover is the superseded path (a576449); never weakens it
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

CLAIM_SLACK_SEC = 120
COMPOSE_WORKERS = ("w1", "w2")
GTID_SAFE = re.compile(r"^[0-9a-fA-F:,\-\n ]+$")


def api_get(path):
    api = env("SOAK_API", f"http://127.0.0.1:{env_port('SOAK_API_PORT', 18080)}")
    req = urllib.request.Request(api + path, headers={
        "Authorization": "Bearer " + env("SOAK_API_TOKEN", "soak-token"),
        "Connection": "close"})
    with urllib.request.urlopen(req, timeout=10) as resp:
        raw = resp.read(1 << 20)
    return json.loads(raw) if raw else None


def task_row():
    return api_get(f"/api/tasks/{env('SOAK_TASK_ID')}")


def docker(*args, timeout=60, check=True):
    proc = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=timeout)
    if check and proc.returncode != 0:
        raise SystemExit(f"docker {' '.join(args[:2])} failed: {proc.stderr.strip()[:300]}")
    return proc


def mysql(container, sql):
    proc = docker("exec", container, "mysql", "-uroot", "-proot", "-Nse", sql)
    return proc.stdout.strip()


def src_now(proxy_ctrl):
    req = urllib.request.Request(proxy_ctrl + "/status")
    with urllib.request.urlopen(req, timeout=10) as resp:
        to = json.loads(resp.read())["source"]["to"]
    if to not in ("a", "b"):
        raise SystemExit(f"unknown current source: {to}")
    return f"src-{to}"


def clean_gtid(value):
    value = (value or "").replace("\r", "").replace("\n", "").replace(" ", "")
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
        except (OSError, urllib.error.URLError) as err:
            last = repr(err)
    raise SystemExit(f"timed out waiting for {label} (last={last}); "
                     f"evidence preserved under {evidence}")


def lease_bound():
    ttl = int(env("SOAK_LEASE_TTL_SEC", "15"))
    grace = int(env("SOAK_LEASE_GRACE_SEC", "20"))
    return ttl + grace + CLAIM_SLACK_SEC


def seal_boundary(prefix, src_container, task_id, work, while_locked):
    """Deterministic takeover boundary: hold FLUSH TABLES WITH READ LOCK on the
    live source (writes freeze, so the open tail cannot gain committed events),
    FLUSH BINARY LOGS to a fresh file, wait until the owning worker has opened a
    provably zero-event row (end_pos <= start_pos) on that newest file, then run
    `while_locked` (worker stop / VM kill) before releasing the lock. Without
    the write freeze the open tail races ahead of the seal and a576449's
    superseded path honestly reports Missing instead."""
    lock = subprocess.Popen(
        ["docker", "exec", "-i", src_container, "mysql", "-uroot", "-proot"],
        stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        lock.stdin.write(b"FLUSH TABLES WITH READ LOCK;\nFLUSH BINARY LOGS;\n")
        lock.stdin.flush()
        time.sleep(1)
        logs = mysql(src_container, "SHOW BINARY LOGS")
        newest = logs.splitlines()[-1].split("\t")[0].strip()
        frozen = clean_gtid(mysql(src_container, "SELECT @@GLOBAL.GTID_EXECUTED"))
        if not newest or not frozen:
            raise SystemExit("could not freeze source binlog boundary under lock")

        def zero_tail():
            rows = mysql(f"{prefix}-meta",
                         "SELECT file_name,state,start_pos,end_pos FROM soak_meta.binlog_files "
                         f"WHERE task_id='{task_id}' AND state='OPEN'")
            for line in rows.splitlines():
                parts = line.split("\t")
                if len(parts) == 4 and parts[0] == newest and float(parts[3]) <= float(parts[2]):
                    return {"file": newest, "open": line, "frozen": frozen}
            return None
        boundary = wait_for(zero_tail, "zero-event open tail on " + newest, 180, work)
        while_locked()
        return boundary
    finally:
        if lock.stdin:
            try:
                lock.stdin.close()
            except (BrokenPipeError, OSError):
                pass
        try:
            lock.wait(timeout=15)
        except subprocess.TimeoutExpired:
            lock.kill()


def window():
    prefix = env("SOAK_CONTAINER_PREFIX")
    task_id = env("SOAK_TASK_ID")
    work = Path(env("SOAK_WORK")) / "vmclock"
    base_vm = VMWorker(work)
    if not base_vm.state.get("prepared"):
        raise SystemExit("vmclock workdir not prepared; run vmworker.py prepare first")
    compose = [f"{prefix}-{name}" for name in COMPOSE_WORKERS]
    proxy_ctrl = env("SOAK_PROXY_CTRL",
                     f"http://127.0.0.1:{env_port('SOAK_PROXY_CTRL_PORT', 29999)}")
    meta = f"{prefix}-meta"

    row = task_row()
    owner = row.get("owner_worker_id") or ""
    if owner not in compose or row.get("state") != "RUNNING":
        raise SystemExit(f"task {task_id} not owned by a compose worker "
                         f"(state={row.get('state')} owner={owner}); refusing clock window")
    start = int(time.time())
    evidence = work / f"round-{start}"
    vm = VMWorker(work, evidence)

    cur = src_now(proxy_ctrl)
    src_container = f"{prefix}-{cur}"
    cp_before = seal_boundary(prefix, src_container, task_id, evidence,
                              while_locked=lambda: docker("stop", *compose, timeout=90))
    stopped_at = int(time.time())
    vm.boot()

    vm_id = vm.state["worker_id"]

    def claimed():
        row = task_row()
        if row.get("owner_worker_id") == vm_id and row.get("state") == "RUNNING":
            return row
        return None
    wait_for(claimed, f"expired-lease claim by {vm_id}", lease_bound(), evidence)
    claimed_at = int(time.time())

    probe = vm.inject_clock()

    # second boundary on the VM stint: the reclaimed open tail on the dead VM
    # disk must be zero-event too, or compose takeover is honestly refused
    cp_after = seal_boundary(prefix, src_container, task_id, evidence,
                             while_locked=vm.kill)
    dc = docker("compose", "-f", env("COMPOSE_FILE"), "up", "-d",
                *COMPOSE_WORKERS, timeout=120, check=False)
    if dc.returncode != 0:
        docker("start", *compose, timeout=90)

    def reclaimed():
        row = task_row()
        if row.get("owner_worker_id") in compose and row.get("state") == "RUNNING":
            return row
        return None
    row = wait_for(reclaimed, "compose reclaim after VM power loss", lease_bound(), evidence)
    end = int(time.time())

    # ADR 0009 时钟 row: no false findings. Any CRITICAL row opened inside the
    # window fails the injection — transient WARNINGs are recorded, not hidden.
    findings = mysql(meta,
                     "SELECT kind,severity,UNIX_TIMESTAMP(first_seen),"
                     "COALESCE(UNIX_TIMESTAMP(resolved_at),0) FROM soak_meta.task_findings "
                     f"WHERE task_id='{task_id}' AND first_seen >= FROM_UNIXTIME({start - 5})")
    opened = []
    for line in findings.splitlines():
        parts = line.split("\t")
        if len(parts) == 4:
            opened.append({"kind": parts[0], "severity": parts[1],
                           "first": int(float(parts[2])), "resolved": int(float(parts[3]))})
    critical = [f["kind"] for f in opened if f["severity"] == "CRITICAL"]

    result = {"task_id": task_id, "window": {"start": start, "end": end},
              "compose_workers": compose, "vm_worker": vm_id,
              "boundary_before": cp_before, "boundary_after": cp_after,
              "compose_stopped_at": stopped_at, "claimed_at": claimed_at,
              "reclaimed_owner": row.get("owner_worker_id"),
              "clock_probe": probe, "window_findings": opened,
              "critical_findings": critical}
    save(evidence, "window.json", result)
    if critical:
        raise SystemExit("CRITICAL findings opened during clock window: " +
                         ",".join(critical))
    print(f"[clock-window] probe ok; reclaim={row.get('owner_worker_id')} "
          f"window={end - start}s findings={len(opened)}")


if __name__ == "__main__":
    window()
