#!/usr/bin/env python3
# input: a $SOAK_WORK bundle from run-soak.sh (tsv samples, snapshots/, baseline/, load.log)
# output: verdict.json + a human report on stdout; exit 1 on any failed check
# pos: independent H1 verifier — reads minio objects + worker disk + source/meta
#      MySQL + mysqlbinlog, never BinlogServer's own window/coverage answers
# note: if this file changes, update this header and scripts/soak/README.md.
import json
import os
import re
import subprocess
import sys
import time
from collections import defaultdict

WORK = sys.argv[1]
MINIO_BUCKET = "binlog-soak"
GRACE_SEC = int(os.environ.get("SOAK_FINDING_GRACE_SEC", "300"))
HEALTHY_MIN = float(os.environ.get("SOAK_HEALTHY_MIN_RATIO", "0.999"))
TPS_MIN = float(os.environ.get("SOAK_TPS_MIN", "475"))
ROTATE_MAX = int(os.environ.get("SOAK_ROTATE_MAX_SEC", "320"))
GROWTH_MAX = float(os.environ.get("SOAK_GROWTH_MAX", "1.5"))
CAPS = {"goroutines": 10000, "rss_bytes": 8 << 30, "fds": 65536}

checks = []


def check(name, ok, detail=""):
    checks.append({"name": name, "ok": bool(ok), "detail": detail})
    print(f"[{'PASS' if ok else 'FAIL'}] {name}: {detail}", file=sys.stderr)


def sh(cmd, **kw):
    return subprocess.run(cmd, shell=True, capture_output=True, text=True, **kw)


def tsv(path, cols):
    rows = []
    if not os.path.exists(path):
        return rows
    for line in open(path):
        p = line.rstrip("\n").split("\t")
        if len(p) >= cols:
            rows.append(p)
    return rows


def gtid_set(text):
    """'uuid:1-5:8,uuid2:3' -> {uuid: set(int)}"""
    out = defaultdict(set)
    for part in re.split(r"[,\n]", text.strip()):
        part = part.strip()
        if ":" not in part:
            continue
        uuid, _, ranges = part.partition(":")
        for r in ranges.split(":"):
            if not r:
                continue
            if "-" in r:
                a, b = r.split("-", 1)
                out[uuid].update(range(int(a), int(b) + 1))
            else:
                out[uuid].add(int(r))
    return out


def gtid_subtract(a, b):
    return {u: (a.get(u, set()) - b.get(u, set())) for u in a}


def sql(container, q, opt="-N -B"):
    r = sh(f"docker exec {container} mysql -uroot -proot {opt} -e \"{q}\"")
    return r.stdout.strip() if r.returncode == 0 else ""


# ---------- collect archived + live binlog files ----------
MC = ("docker run --rm --network binlog-soak_default "
      "-e MC_HOST_local=http://soak:soakpass1@minio:9000 minio/mc")


def collect_files():
    dst = os.path.join(WORK, "binlog")
    os.makedirs(dst, exist_ok=True)
    # minio objects: <prefix>/<cluster>/<uuid>/<file>
    r = sh(MC + " ls --recursive --json local/%s" % MINIO_BUCKET)
    for line in (r.stdout or "").splitlines():
        try:
            o = json.loads(line)
        except json.JSONDecodeError:
            continue
        key = o.get("key", "")
        base = os.path.basename(key)
        if not base or base.startswith("."):
            continue
        rel = os.path.join(dst, key)
        os.makedirs(os.path.dirname(rel), exist_ok=True)
        with open(rel, "w") as fh:
            sh(MC + " cat local/%s/%s" % (MINIO_BUCKET, key), stdout=fh)
    # open file(s) still on the owner worker disk
    for w in ("soak-w1", "soak-w2"):
        r = sh("docker exec %s sh -c 'find /data -type f -name \"*binlog*\" | grep -v json' 2>/dev/null" % w)
        for f in (r.stdout or "").split():
            rel = os.path.join(dst, w + f)
            os.makedirs(os.path.dirname(rel), exist_ok=True)
            sh("docker cp %s:%s %s" % (w, f, rel))
    files = []
    for root, _, names in os.walk(dst):
        for n in names:
            p = os.path.join(root, n)
            if os.path.getsize(p) > 4:
                files.append(p)
    return files


def cpath(host_path):
    """$SOAK_WORK is mounted at /work inside the restore container."""
    return "/work/" + os.path.relpath(host_path, WORK)


def file_key(path):
    """Fallback order for GTID-less files: dir then numeric suffix."""
    base = re.sub(r"\.open\.e\d+$", "", os.path.basename(path))
    m = re.search(r"(\d+)$", base)
    return (os.path.dirname(path), int(m.group(1)) if m else 0, base)


def chain_order(per_file):
    """Order by content, not names: after a switchover the new server's files
    carry the old uuid's continuing GTID sequence, so min-GTID is the only
    honest ordering across uuid dirs."""
    def key(fe):
        f, evs = fe
        return (min(n for _, n in evs) if evs else 1 << 62, file_key(f))
    return sorted(per_file, key=key)


def file_gtids(path):
    """GTID_NEXT events in one file, in event order."""
    r = sh("docker exec soak-restore mysqlbinlog --verbose %s 2>/dev/null" % cpath(path))
    out = []
    for m in re.finditer(r"GTID_NEXT=\s*'([0-9a-fA-F-]+):(\d+)'", r.stdout or ""):
        out.append((m.group(1).lower(), int(m.group(2))))
    return out


def verify_gtid_chain():
    files = collect_files()
    check("binlog_files_collected", len(files) > 0, f"{len(files)} files")
    per_file = []
    captured = defaultdict(set)
    dupes = 0
    for f in files:
        evs = file_gtids(f)
        per_file.append((f, evs))
        for u, n in evs:
            if n in captured[u]:
                dupes += 1
            captured[u].add(n)
    check("gtid_no_overlap", dupes == 0, f"{dupes} duplicated GTIDs across files")

    exec_a = gtid_set(sql("soak-src-a", "SELECT @@GLOBAL.GTID_EXECUTED"))
    exec_b = gtid_set(sql("soak-src-b", "SELECT @@GLOBAL.GTID_EXECUTED"))
    baseline = gtid_set(open(os.path.join(WORK, "baseline/gtid.txt")).read())
    committed = defaultdict(set)
    for u in set(exec_a) | set(exec_b):
        committed[u] = exec_a.get(u, set()) | exec_b.get(u, set())
    expected = gtid_subtract(committed, baseline)
    missing = {u: sorted(s - captured.get(u, set())) for u, s in expected.items()}
    missing = {u: s for u, s in missing.items() if s}
    extra = sum(len(captured.get(u, set()) - committed.get(u, set())) for u in captured)
    check("gtid_no_gap", not missing, f"missing={ {u: s[:3] for u, s in list(missing.items())[:3]} }")
    check("gtid_no_extra", extra == 0, f"{extra} captured GTIDs not committed on source")

    # order evidence: GTIDs must never regress in chain order.
    ordered = chain_order(per_file)
    last = defaultdict(int)
    regress = 0
    for f, evs in ordered:
        for u, n in evs:
            if n < last[u]:
                regress += 1
            last[u] = max(last[u], n)
    check("gtid_monotone_files", regress == 0, f"{regress} order regressions")
    return ordered


# ---------- replay into restore instance, cumulative over snapshot points ----------
def replay_point(files_ordered, target_gtids, label):
    """Replay files until restore's executed covers target_gtids; returns checksum."""
    sql("soak-restore", "DROP DATABASE IF EXISTS soak; CREATE DATABASE soak;")
    sh("docker exec soak-restore mysql -uroot -proot -e 'RESET MASTER;'")
    baseline = open(os.path.join(WORK, "baseline/baseline.sql")).read()
    p = sh("docker exec -i soak-restore mysql -uroot -proot", input=baseline)
    if p.returncode != 0:
        return None, "baseline load failed: " + p.stderr[:200]
    got = gtid_set(sql("soak-restore", "SELECT @@GLOBAL.GTID_EXECUTED"))
    applied = 0
    for f, _ in files_ordered:
        missing = gtid_subtract(target_gtids, got)
        if not any(missing.values()):
            break
        r = sh("docker exec soak-restore sh -c 'mysqlbinlog --disable-log-bin %s | mysql -uroot -proot' 2>/dev/null" % cpath(f))
        applied += 1
        got = gtid_set(sql("soak-restore", "SELECT @@GLOBAL.GTID_EXECUTED"))
    missing = gtid_subtract(target_gtids, got)
    covered = not any(missing.values())
    chk = sql("soak-restore", "CHECKSUM TABLE soak.t")
    chk_val = chk.split()[-1] if chk else ""
    return {"files": applied, "covered": covered, "checksum": chk_val}, None


def verify_replays(ordered):
    snaps = tsv(os.path.join(WORK, "snapshots.tsv"), 5)
    if not snaps:
        check("replay_points", False, "no snapshots recorded")
        return
    ok_n = 0
    details = []
    for ts, label, mfile, mpos, chk in snaps:
        gpath = os.path.join(WORK, "snapshots", label, "gtid_executed.txt")
        if not os.path.exists(gpath):
            details.append(f"{label}:no-gtid")
            continue
        target = gtid_set(open(gpath).read())
        res, err = replay_point(ordered, target, label)
        good = res and res["covered"] and str(res["checksum"]) == str(chk)
        ok_n += 1 if good else 0
        details.append(f"{label}:{'ok' if good else 'MISMATCH exp=' + str(chk) + ' got=' + str(res and res['checksum'])}")
    check("replay_checksums", ok_n == len(snaps), f"{ok_n}/{len(snaps)} points verified " + ";".join(details[:5]))


# ---------- injection -> finding cross-evidence (meta read directly) ----------
def verify_injections():
    inj = tsv(os.path.join(WORK, "injections.tsv"), 6)
    if not inj:
        check("injections_recorded", False, "no injections")
        return
    rows = sql("soak-meta", "SELECT kind,subject,UNIX_TIMESTAMP(first_seen),UNIX_TIMESTAMP(COALESCE(resolved_at,0)) FROM soak_meta.task_findings", "-N -B")
    events = sql("soak-meta", "SELECT event_type,message,UNIX_TIMESTAMP(event_time) FROM soak_meta.task_events WHERE event_type IN ('FINDING_REPORTED','FINDING_RESOLVED','SOURCE_SWITCHOVER','TAKEOVER','STARTED','RUNNING')", "-N -B")
    finds = []
    for line in rows.splitlines():
        p = line.split("\t")
        if len(p) >= 4:
            finds.append({"kind": p[0], "subject": p[1], "first": int(p[2] or 0), "resolved": int(p[3] or 0)})
    evts = []
    for line in events.splitlines():
        p = line.split("\t")
        if len(p) >= 3:
            evts.append({"type": p[0], "msg": p[1], "ts": int(p[2] or 0)})
    fails = []
    for seq, fault, target, start, end, expect in inj:
        start, end = int(start), int(end)
        kinds = [k for k in expect.split(",") if k]
        if expect == "STABLE":
            opened = [f for f in finds if start - 30 <= f["first"] <= end + GRACE_SEC]
            if opened:
                fails.append(f"{fault}#{seq}:unexpected finding {opened[0]['kind']}")
            continue
        if kinds[0] in ("SOURCE_SWITCHOVER", "TAKEOVER", "RUNNING"):
            hit = [e for e in evts if start - 30 <= e["ts"] <= end + GRACE_SEC and
                   (e["type"] == "SOURCE_SWITCHOVER" or e["type"] == "TAKEOVER" or "RUNNING" in e["msg"])]
            if not hit:
                fails.append(f"{fault}#{seq}:no {kinds[0]} event")
            continue
        opened = [f for f in finds if f["kind"] in kinds and start - 60 <= f["first"] <= end + GRACE_SEC]
        if not opened:
            fails.append(f"{fault}#{seq}:expected one of {expect} opened")
            continue
        if all(f["resolved"] == 0 for f in opened):
            fails.append(f"{fault}#{seq}:finding still open")
    check("injection_findings", not fails, f"{len(inj)} injections; " + ";".join(fails[:4]))


# ---------- healthy-minute ratio outside injection windows ----------
def verify_health():
    rows = tsv(os.path.join(WORK, "health.tsv"), 4)
    if not rows:
        check("healthy_minutes", False, "no health samples")
        return
    inj = [(int(r[3]), int(r[4]) + GRACE_SEC) for r in tsv(os.path.join(WORK, "injections.tsv"), 6)]
    good = bad = 0
    for minute, samples in __import__("itertools").groupby(rows, lambda r: int(r[0]) // 60):
        minute_start = minute * 60
        if any(s - 60 < minute_start < e for s, e in inj):
            continue
        ok = all(r[1] == "200" and r[3] == "RUNNING" and r[2] == "0" for r in samples)
        good, bad = good + ok, bad + (not ok)
    total = good + bad
    ratio = good / total if total else 0
    check("healthy_minutes", total > 0 and ratio >= HEALTHY_MIN,
          f"{good}/{total} minutes healthy = {ratio:.4f} (need {HEALTHY_MIN})")


# ---------- resource bounds ----------
def verify_resources():
    rows = tsv(os.path.join(WORK, "metrics.tsv"), 5)
    per = defaultdict(lambda: defaultdict(list))
    for ts, name, g, r, f in rows:
        if name == "disk":
            continue
        per[name]["g"].append(float(g or 0)); per[name]["r"].append(float(r or 0)); per[name]["f"].append(float(f or 0))
    fails = []
    for name, m in per.items():
        for k, series in m.items():
            if len(series) < 20:
                continue
            head = sorted(series[: len(series) // 10 or 1])[-1]
            tail = sorted(series[-len(series) // 10 or 1:])[-1]
            cap = {"g": CAPS["goroutines"], "r": CAPS["rss_bytes"], "f": CAPS["fds"]}[k]
            if tail > cap:
                fails.append(f"{name}.{k} tail {tail:.0f} > cap {cap}")
            elif head > 0 and tail > head * GROWTH_MAX and tail - head > {"g": 200, "r": 512 << 20, "f": 100}[k]:
                fails.append(f"{name}.{k} grew {head:.0f}->{tail:.0f}")
    check("resource_bounded", not fails, ";".join(fails[:6]) or "all series bounded")


def verify_load_rotate():
    log = open(os.path.join(WORK, "load.log")).read() if os.path.exists(os.path.join(WORK, "load.log")) else ""
    m = re.search(r"avg=(\d+) tps", log)
    check("tps", m and float(m.group(1)) >= TPS_MIN, f"avg={m.group(1) if m else '?'} need>={TPS_MIN}")
    rots = [int(r[0]) for r in tsv(os.path.join(WORK, "rotations.tsv"), 1)]
    if len(rots) > 1:
        max_gap = max(b - a for a, b in zip(rots, rots[1:]))
        check("rotation", max_gap <= ROTATE_MAX, f"{len(rots)} rotations max gap {max_gap}s (<=300 required)")
    else:
        check("rotation", False, f"only {len(rots)} rotations")


def main():
    base = os.path.join(WORK, "baseline/gtid.txt")
    check("baseline_present", os.path.exists(base) and os.path.getsize(base) > 10, "")
    ordered = verify_gtid_chain()
    verify_replays(ordered)
    verify_injections()
    verify_health()
    verify_resources()
    verify_load_rotate()
    verdict = {"generated_at": int(time.time()), "checks": checks,
               "ok": all(c["ok"] for c in checks)}
    with open(os.path.join(WORK, "verdict.json"), "w") as fh:
        json.dump(verdict, fh, indent=2)
    print("\n=== SOAK VERDICT ===")
    for c in checks:
        print(f"[{'PASS' if c['ok'] else 'FAIL'}] {c['name']}: {c['detail']}")
    print("verdict:", "PASS" if verdict["ok"] else "FAIL")
    sys.exit(0 if verdict["ok"] else 1)


if __name__ == "__main__":
    main()
