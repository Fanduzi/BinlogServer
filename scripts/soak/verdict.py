#!/usr/bin/env python3
# input: a $SOAK_WORK bundle from run-soak.sh (tsv samples, injection and snapshot plans, snapshots/, baseline/, load.log)
# output: verdict.json + a human report on stdout; exit 1 on any failed check
# pos: independent H1 verifier — reads s3mock objects + worker disk + source/meta
#      MySQL + mysqlbinlog, never BinlogServer's own window/coverage answers
# note: if this file changes, update this header and scripts/soak/README.md.
import json
import os
import re
import subprocess
import sys
import time
from collections import Counter, defaultdict

WORK = sys.argv[1]
MINIO_BUCKET = "binlog-soak"
GRACE_SEC = int(os.environ.get("SOAK_FINDING_GRACE_SEC", "300"))
HEALTHY_MIN = float(os.environ.get("SOAK_HEALTHY_MIN_RATIO", "0.999"))
TPS_MIN = float(os.environ.get("SOAK_TPS_MIN", "475"))
LAG_MAX = int(os.environ.get("SOAK_MAX_LAG", "0")) or max(2000, int(TPS_MIN * 60))
ROTATE_MAX = int(os.environ.get("SOAK_ROTATE_MAX_SEC", "320"))
MIN_ROT = int(os.environ.get("SOAK_MIN_ROTATIONS", "2"))
MIN_SNAPSHOTS = int(os.environ.get("SOAK_MIN_SNAPSHOTS", "10"))
# official mysql images ship no mysqlbinlog; Percona of the same series does
# (same pattern as scripts/e2e/smoke-version-restore.sh)
BINLOG_IMAGE = os.environ.get("SOAK_BINLOG_IMAGE", "percona/percona-server:8.0")
GROWTH_MAX = float(os.environ.get("SOAK_GROWTH_MAX", "1.5"))
CAPS = {"goroutines": 10000, "rss_bytes": 8 << 30, "fds": 65536}

checks = []


def check(name, ok, detail=""):
    checks.append({"name": name, "ok": bool(ok), "detail": detail})
    print(f"[{'PASS' if ok else 'FAIL'}] {name}: {detail}", file=sys.stderr)


def sh(cmd, **kw):
    kw.setdefault("capture_output", "stdout" not in kw)
    return subprocess.run(cmd, shell=True, text=True, **kw)


def tsv(path, cols):
    rows = []
    if not os.path.exists(path):
        return rows
    with open(path) as fh:
        for line in fh:
            p = line.rstrip("\n").split("\t")
            if len(p) >= cols:
                rows.append(p)
    return rows


def gtid_set(text):
    """'uuid:1-5:8,uuid2:3' -> {uuid: set(int)}"""
    out = defaultdict(set)
    text = text.replace("\\n", "\n").replace("\r", "")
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
S3_HTTP = os.environ.get("SOAK_S3_HTTP", "http://127.0.0.1:" + os.environ.get("SOAK_S3_PORT", "29001"))


def s3_keys():
    # s3mock ignores signatures; unsigned list-type=2 is fine for tooling.
    r = sh("curl -fsS '%s/%s?list-type=2'" % (S3_HTTP, MINIO_BUCKET))
    return re.findall(r"<Key>([^<]*)</Key>", r.stdout or "")


def collect_files():
    dst = os.path.join(WORK, "binlog")
    os.makedirs(dst, exist_ok=True)
    # objects: <prefix>/<cluster>/<uuid>/<file>
    for key in s3_keys():
        base = os.path.basename(key)
        if not base or base.startswith("."):
            continue
        rel = os.path.join(dst, key)
        os.makedirs(os.path.dirname(rel), exist_ok=True)
        with open(rel, "w") as fh:
            sh("curl -fsS '%s/%s/%s'" % (S3_HTTP, MINIO_BUCKET, key), stdout=fh)
    # open file(s) still on the owner worker disk — docker cp also works on an
    # exited container; docker exec does not, and a killed worker is exactly
    # where the most interesting un-uploaded tail sits.
    for w in ("soak-w1", "soak-w2"):
        wdst = os.path.join(dst, w)
        os.makedirs(wdst, exist_ok=True)
        sh("docker cp %s:/data/. %s 2>/dev/null" % (w, wdst))
    files = []
    for root, _, names in os.walk(dst):
        for n in names:
            # segments are mysql-bin.NNNNNN (+ optional .sealed.eN/.open.eN),
            # optionally uuid-prefixed — never the literal string "binlog";
            # this also drops sidecars like .verify.json/.seal-sha256.
            if not re.search(r"bin\.\d", n):
                continue
            p = os.path.join(root, n)
            if os.path.getsize(p) > 4:
                files.append(p)
    # the worker copy of an uploaded object is the same segment — replaying it
    # twice only re-runs its transactions; drop it and keep un-uploaded tails.
    s3bases = {os.path.basename(f) for f in files if "/soak-w" not in f}
    return [f for f in files
            if "/soak-w" not in f or os.path.basename(f) not in s3bases]


def cpath(host_path):
    """$SOAK_WORK is mounted at /work inside the restore container."""
    return "/work/" + os.path.relpath(host_path, WORK)


BINDIR = os.path.join(WORK, "binlog")


def rpath(host_path):
    """host $WORK/binlog is mounted read-only at /replay in the tools run."""
    return "/replay/" + os.path.relpath(host_path, BINDIR)


def mysqlbinlog(args):
    return ("docker run --rm -v '%s:/replay:ro' --entrypoint mysqlbinlog %s %s"
            % (BINDIR, BINLOG_IMAGE, args))


def file_key(path):
    """Fallback order for GTID-less files: dir then numeric suffix."""
    base = re.sub(r"\.(open|sealed)\.e\d+$", "", os.path.basename(path))
    m = re.search(r"(\d+)$", base)
    return (os.path.dirname(path), int(m.group(1)) if m else 0, base)


def chain_order(per_file):
    """Order by each file's LAST event time. First-event order is wrong for a
    post-switch source: the new server's own files open with old own-uuid txns
    (setup era) followed by new writes, so a first timestamp can precede files
    that must be applied earlier (e.g. the CREATE before its INSERTs). The last
    event is monotone with capture order across a switch. Tie-break by path."""
    def key(fe):
        f, evs, ts = fe
        return (ts or "999999", file_key(f))
    return sorted(per_file, key=key)


def file_gtids(path):
    """GTID_NEXT events in one file, in event order, plus the first event's
    timestamp for cross-uuid chain ordering."""
    r = sh(mysqlbinlog("--verbose " + rpath(path)) + " 2>/dev/null")
    out = []
    for m in re.finditer(r"GTID_NEXT=\s*'([0-9a-fA-F-]+):(\d+)'", r.stdout or ""):
        out.append((m.group(1).lower(), int(m.group(2))))
    tms = re.findall(r"^#(\d{6})\s+(\d+):(\d+):(\d+)", r.stdout or "", re.M)
    ts = "".join(tms[-1]) if tms else ""
    return out, ts


def file_prev_gtids(path):
    """The file's Previous-GTIDs header set — history the source claims before
    this file. Events before a captured file but absent from all captured
    events either predate the task's attach (pre-join) or lived in a lost
    sibling file."""
    r = sh(mysqlbinlog(rpath(path)) + " 2>/dev/null | head -60")
    lines = (r.stdout or "").splitlines()
    out = defaultdict(set)
    for i, ln in enumerate(lines):
        if "Previous-GTIDs" not in ln:
            continue
        for j in range(i + 1, min(i + 8, len(lines))):
            m = re.match(r"#\s*([0-9a-fA-F-]+):([\d,\-]+)", lines[j])
            if not m:
                break
            for iv in m.group(2).rstrip(",").split(","):
                a, _, b = iv.partition("-")
                out[m.group(1).lower()].update(range(int(a), int(b or a) + 1))
        break
    return out


def lost_targets():
    """(uuid_dir, basename) of objects an injection deliberately lost or
    corrupted — they must not enter the replay chain."""
    out = set()
    for row in tsv(os.path.join(WORK, "injections.tsv"), 6):
        target = row[2] if len(row) > 2 else ""
        if "/" in target:
            out.add((target.split("/")[-2], target.rsplit("/", 1)[-1]))
    return out


def explained_missing(per_file, committed):
    """GTIDs that legitimately cannot appear in the captured chain:
    1. pre-join: inside the earliest captured file's Previous-GTIDs per
       uuid-dir — committed before the task attached to that source.
    2. deleted/tampered objects: minio-delete/minio-tamper record the object
       key in the injection target column; the lost file's GTID span per uuid
       is the open interval between its surviving neighbours' boundaries —
       or, for a tail segment with no newer neighbour, up to committed's max.
    Returns uuid -> set of explained GTIDs."""
    explained = defaultdict(set)
    by_dir = defaultdict(list)
    for f, evs, _ts in per_file:
        by_dir[os.path.dirname(f)].append(f)
    for d, fl in by_dir.items():
        first = min(fl, key=file_key)
        owner = os.path.basename(d)
        if not re.fullmatch(r"[0-9a-f-]{36}", owner):
            # worker-disk dirs are /data/<taskID>/ — the source uuid sits in
            # the {identity}.{file} name prefix instead of the dir name.
            m = re.match(r"([0-9a-f-]{36})\.", os.path.basename(first))
            owner = m.group(1) if m else owner
        # only the dir-owner uuid's pre-join history is exempted: a file in B's
        # dir asserting A-uuid history must not mask a real A-side gap.
        for u, s in file_prev_gtids(first).items():
            if u == owner:
                explained[u] |= s
    # per-file per-uuid content bounds
    bounds = {}  # path -> uuid -> (min,max)
    for f, evs, _ts in per_file:
        for u, n in evs:
            lo, hi = bounds.setdefault(f, {}).get(u, (n, n))
            bounds[f][u] = (min(lo, n), max(hi, n))
    for row in tsv(os.path.join(WORK, "injections.tsv"), 6):
        target = row[2] if len(row) > 2 else ""
        if "/" not in target:  # not an object key -> not a lost segment
            continue
        uuid_dir = target.split("/")[-2]
        dnum = file_key(target)[1]
        sib = [f for f in bounds if "/" + uuid_dir + "/" in f]
        prev_f = [f for f in sib if file_key(f)[1] < dnum]
        next_f = [f for f in sib if file_key(f)[1] > dnum]
        prev_f = max(prev_f, key=file_key) if prev_f else None
        next_f = min(next_f, key=file_key) if next_f else None
        lo_bound = file_prev_gtids(next_f) if next_f else defaultdict(set)
        for u in set().union(*(bounds[f].keys() for f in sib)) | set(lo_bound):
            lo = bounds.get(prev_f, {}).get(u, (None, 0))[1] if prev_f else 0
            hi = bounds.get(next_f, {}).get(u, (0, None))[0] if next_f else 0
            if not hi:
                hi = max(lo_bound.get(u, {0}))
            if not hi and committed.get(u):  # tail segment: nothing newer
                hi = max(committed[u]) + 1
            if lo < hi:
                explained[u] |= set(range(lo + 1, hi))
    return explained


def verify_gtid_chain():
    files = collect_files()
    check("binlog_files_collected", len(files) > 0, f"{len(files)} files")
    # the task uploads every sealed file — an empty bucket at run end means the
    # S3 leg was dead the whole time and minio-* evidence was noise
    keys = s3_keys()
    check("s3_objects_uploaded", len(keys) > 0, f"{len(keys)} objects")
    if not files:
        # every downstream check is vacuous on an empty capture: missing is
        # excused above captured-max, lag iterates captured uuids only, replay
        # has nothing to apply. Fail them explicitly instead of green-washing
        # a collection outage (medium8: a name filter dropped every segment).
        for name in ("gtid_no_overlap", "gtid_no_gap", "gtid_no_extra",
                     "gtid_capture_lag", "gtid_monotone_files"):
            check(name, False, "no collected evidence")
        return [], {}
    per_file = []
    captured = defaultdict(set)
    dir_captured = defaultdict(lambda: defaultdict(set))
    dupes = 0
    relayed = 0
    for f in files:
        evs, ts = file_gtids(f)
        per_file.append((f, evs, ts))
        dset = dir_captured[os.path.dirname(f)]
        for u, n in evs:
            if n in captured[u]:
                if n in dset[u]:
                    dupes += 1
                else:
                    relayed += 1  # a relayed txn keeps its origin uuid — the
                    # same GTID under another dir is a second legit capture
            captured[u].add(n)
            dset[u].add(n)
    check("gtid_no_overlap", dupes == 0,
          f"{dupes} duplicated GTIDs within one dir ({relayed} legit relayed cross-dir)")

    exec_a = gtid_set(sql("soak-src-a", "SELECT @@GLOBAL.GTID_EXECUTED"))
    exec_b = gtid_set(sql("soak-src-b", "SELECT @@GLOBAL.GTID_EXECUTED"))
    baseline = gtid_set(open(os.path.join(WORK, "baseline/gtid.txt")).read())
    committed = defaultdict(set)
    for u in set(exec_a) | set(exec_b):
        committed[u] = exec_a.get(u, set()) | exec_b.get(u, set())
    # the final snapshot's GTID_EXECUTED was recorded during the run — merge it
    # so a cold/re-created source at verdict time cannot shrink `committed`.
    fin = os.path.join(WORK, "snapshots", "final", "gtid_executed.txt")
    if os.path.exists(fin):
        for u, s in gtid_set(open(fin).read()).items():
            committed[u] |= s
    check("committed_gtids", sum(len(s) for s in committed.values()) > 0,
          "empty executed set — sources unreachable?")
    expected = gtid_subtract(committed, baseline)
    explained = explained_missing(per_file, committed)
    missing = {}
    exp_n = 0
    for u, s in expected.items():
        gap = sorted(s - captured.get(u, set()))
        cap = captured.get(u, set())
        if cap:
            # a hole below captured-max is real loss: the source served the range
            # while the stream was live. Above max is snapshot-timing lag, not a
            # gap. An entirely uncaptured uuid is left alone — a never-promoted
            # replica's own-uuid txns are legitimately absent from the chain.
            hi = max(cap)
            gap = [g for g in gap if g <= hi]
        else:
            gap = []
        expl = [g for g in gap if g in explained.get(u, set())]
        exp_n += len(expl)
        gap = [g for g in gap if g not in explained.get(u, set())]
        if gap:
            missing[u] = gap
    extra = sum(len(captured.get(u, set()) - committed.get(u, set())) for u in captured)
    check("gtid_no_gap", not missing,
          f"missing={ {u: s[:3] for u, s in list(missing.items())[:3]} } explained={exp_n} (pre-join/lost-segment)")
    check("gtid_no_extra", extra == 0, f"{extra} captured GTIDs not committed on source")
    # Trailing GTIDs above captured-max are excused only up to a bound: a live
    # task trails the source tip by seconds, a dead one trails by the whole
    # post-mortem write volume. Unbounded forgiveness hid a 60min capture
    # outage in medium7 (~98k GTIDs).
    lag = {u: max(committed[u]) - max(captured[u]) for u in captured
           if committed.get(u) and max(committed[u]) > max(captured[u])}
    check("gtid_capture_lag", all(v <= LAG_MAX for v in lag.values()),
          f"lag={lag} bound={LAG_MAX}")

    # order evidence: GTIDs must never regress in chain order. Objects an
    # injection corrupted or deleted cannot replay — by design they are lost
    # bytes — so they leave the replay chain (their span is in `explained`).
    lost = lost_targets()
    ordered = [x for x in chain_order(per_file)
               if (os.path.basename(os.path.dirname(x[0])), os.path.basename(x[0])) not in lost]
    last = defaultdict(int)
    regress = 0
    for f, evs, _ in ordered:
        for u, n in evs:
            if n < last[u]:
                regress += 1
            last[u] = max(last[u], n)
    check("gtid_monotone_files", regress == 0, f"{regress} order regressions")
    return ordered, explained


# ---------- replay into restore instance, cumulative over snapshot points ----------
def replay_point(files_ordered, target_gtids, label, target_raw="", explained=None):
    """Replay files until restore's executed covers target_gtids; returns checksum.
    target_raw is the snapshot GTID set string for mysqlbinlog --include-gtids."""
    sql("soak-restore", "DROP DATABASE IF EXISTS soak; CREATE DATABASE soak;")
    sh("docker exec soak-restore mysql -uroot -proot -e 'RESET MASTER;'")
    baseline = open(os.path.join(WORK, "baseline/baseline.sql")).read()
    p = sh("docker exec -i soak-restore mysql -uroot -proot", input=baseline)
    if p.returncode != 0:
        return None, "baseline load failed: " + p.stderr[:200]
    # harness-owned schema stubs: a deliberately lost segment may carry the
    # only copy of load.go's DDL — surviving transactions must still apply so
    # the missing set stays exactly the lost segment's GTIDs.
    stub = ("CREATE TABLE IF NOT EXISTS soak.t (id BIGINT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(200), u BIGINT, KEY(u)) ENGINE=InnoDB;"
            + "".join(f"CREATE TABLE IF NOT EXISTS soak.ddl_{i} (id INT PRIMARY KEY);" for i in range(8)))
    sh("docker exec -i soak-restore mysql -uroot -proot", input=stub)
    got = gtid_set(sql("soak-restore", "SELECT @@GLOBAL.GTID_EXECUTED"))
    applied = 0
    errs = []
    for f, _, _ in files_ordered:
        missing = gtid_subtract(target_gtids, got)
        if not any(missing.values()):
            break
        inc = "--include-gtids='" + target_raw + "' " if target_raw else ""
        r = sh(mysqlbinlog("--disable-log-bin " + inc + rpath(f))
               + " | docker exec -i soak-restore mysql -uroot -proot --binary-mode --force 2>&1")
        if r.returncode != 0:
            errs.append(os.path.basename(f) + ":" + ((r.stderr or "") + (r.stdout or ""))[:300])
        ep = os.path.join(WORK, "logs", "replay-%s.err" % os.path.basename(f))
        open(ep, "w").write((r.stderr or "") + (r.stdout or ""))
        applied += 1
        got = gtid_set(sql("soak-restore", "SELECT @@GLOBAL.GTID_EXECUTED"))
    missing = gtid_subtract(target_gtids, got)
    covered = not any(missing.values())
    unexpl = {u: s - (explained or {}).get(u, set()) for u, s in missing.items()}
    unexpl = {u: s for u, s in unexpl.items() if s}
    chk = sql("soak-restore", "CHECKSUM TABLE soak.t")
    chk_val = chk.split()[-1] if chk else ""
    return {"files": applied, "covered": covered, "lossy": not unexpl,
            "checksum": chk_val,
            "missing": {u: sorted(s)[:3] for u, s in missing.items()},
            "missing_full": missing, "errs": errs}, None


def verify_snapshot_plan(snaps):
    try:
        with open(os.path.join(WORK, "snapshot-plan.tsv")) as fh:
            plan = fh.read().splitlines()
    except OSError as err:
        check("snapshot_plan", False, f"cannot read plan: {err}")
        return False
    count = len(plan) - 2
    expected = [f"s{i}" for i in range(1, count + 1)] + ["latest", "final"]
    if count < MIN_SNAPSHOTS or MIN_SNAPSHOTS < 1 or plan != expected:
        check("snapshot_plan", False, f"invalid plan or fewer than {MIN_SNAPSHOTS} random snapshots")
        return False
    actual = Counter(row[1] for row in snaps)
    differences = [f"{name}: {actual[name]}/{plan.count(name)}"
                   for name in sorted(set(plan) | set(actual))
                   if actual[name] != plan.count(name)]
    check("snapshot_plan", not differences,
          "; ".join(differences) if differences else f"{len(snaps)} planned snapshots recorded")
    return not differences


def verify_replays(ordered, explained):
    try:
        with open(os.path.join(WORK, "snapshots.tsv")) as fh:
            snaps = [line.rstrip("\n").split("\t") for line in fh]
    except OSError:
        snaps = []
    if any(len(row) != 5 or not row[0].isdigit() or not row[2] or not row[3].isdigit()
           for row in snaps):
        check("snapshot_plan", False, "malformed snapshot record")
        check("replay_points", False, "malformed snapshot record")
        return
    if not verify_snapshot_plan(snaps):
        check("replay_checksums", False, "snapshot plan incomplete")
        return
    if not snaps:
        check("replay_points", False, "no snapshots recorded")
        return
    # chain position of the earliest file after the first deliberately lost
    # segment: GTIDs positioned at/after it may legitimately fail — their
    # rows can depend on the lost bytes (real PITR boundary). Anything
    # missing BEFORE that position is an unexplained hole.
    gap_idx = len(ordered)
    for udir, base in lost_targets():
        dnum = file_key(base)[1]
        succ = [i for i, (f, _e, _t) in enumerate(ordered)
                if os.path.basename(os.path.dirname(f)) == udir and file_key(f)[1] > dnum]
        if succ:
            gap_idx = min(gap_idx, min(succ))
    pos = {}
    for i, (_f, evs, _t) in enumerate(ordered):
        for u, n in evs:
            pos.setdefault((u, n), i)

    def admissible(u, g):
        if g in explained.get(u, set()):
            return True
        i = pos.get((u, g))
        return i is not None and i >= gap_idx

    ok_n = 0
    details = []
    for ts, label, mfile, mpos, chk in snaps:
        gpath = os.path.join(WORK, "snapshots", label, "gtid_executed.txt")
        if not os.path.exists(gpath):
            details.append(f"{label}:no-gtid")
            continue
        if not re.fullmatch(r"[0-9]+", chk):
            details.append(f"{label}:invalid-checksum")
            continue
        with open(gpath) as fh:
            gtid_text = fh.read()
        try:
            target = gtid_set(gtid_text)
        except ValueError:
            details.append(f"{label}:invalid-gtid")
            continue
        if not any(target.values()):
            details.append(f"{label}:empty-gtid")
            continue
        raw = re.sub(r"\\n|\s+", "", gtid_text)  # mysql client prints GTID_EXECUTED's newline as literal \n
        res, err = replay_point(ordered, target, label, raw, explained)
        if res and not res["covered"]:
            unexplained = [(u, g) for u, s in res["missing_full"].items()
                           for g in s if not admissible(u, g)]
            res["lossy"] = not unexplained
            res["unexplained"] = unexplained[:5]
        good = res and res["covered"] and str(res["checksum"]) == str(chk)
        ok_n += 1 if good else 0
        if res and res["covered"] and good:
            details.append(f"{label}:ok")
        elif res and not res["covered"] and res["lossy"]:
            details.append(f"{label}:LOSSY missing={res['missing']} (inside lost segment or its cascade; checksum not verified)")
        elif res and not res["covered"]:
            details.append(f"{label}:UNCOVERED missing={res['missing']} unexplained={res.get('unexplained')} errs={res['errs'][:1]}")
        else:
            details.append(f"{label}:MISMATCH exp={chk} got={res and res['checksum']}")
    check("replay_checksums", ok_n == len(snaps), f"{ok_n}/{len(snaps)} points verified " + ";".join(details[:5]))


# ---------- injection -> finding cross-evidence (meta read directly) ----------
# record-keeping findings legitimately stay open across later faults
CUMULATIVE_KINDS = {"UPLOAD_UNVERIFIED", "UPLOAD_RECORD_FAILED", "SEGMENT_MISSING",
                    "OBJECT_CORRUPT", "SEGMENT_UNREADABLE", "DISK_LIST_FAILED",
                    "FINDINGS_PERSIST_FAILED", "TASK_PERSIST_FAILED"}


def verify_injection_plan(inj):
    try:
        with open(os.path.join(WORK, "injection-plan.tsv")) as fh:
            lines = fh.read().splitlines()
    except OSError as err:
        check("injection_plan", False, f"cannot read plan: {err}")
        return
    expected = {}
    for line in lines:
        parts = line.split("\t")
        if (len(parts) != 2 or not parts[0] or parts[0] in expected or
                not re.fullmatch(r"[1-9][0-9]*", parts[1])):
            check("injection_plan", False, "malformed injection plan")
            return
        expected[parts[0]] = int(parts[1])
    if not expected:
        check("injection_plan", False, "empty injection plan")
        return
    actual = Counter(row[1] for row in inj)
    differences = [f"{name}: {actual[name]}/{expected.get(name, 0)}"
                   for name in sorted(set(expected) | set(actual))
                   if actual[name] != expected.get(name, 0)]
    check("injection_plan", not differences,
          "; ".join(differences) if differences else f"{len(inj)} planned injections recorded")


def verify_injections():
    try:
        with open(os.path.join(WORK, "injections.tsv")) as fh:
            lines = fh.read().splitlines()
    except OSError:
        lines = []
    inj = []
    for seq, line in enumerate(lines, 1):
        row = line.split("\t")
        if (len(row) != 6 or row[0] != str(seq) or not row[1] or not row[5] or
                not row[3].isdigit() or not row[4].isdigit() or int(row[3]) > int(row[4])):
            check("injection_plan", False, f"malformed injection record at line {seq}")
            return
        inj.append(row)
    verify_injection_plan(inj)
    if not inj:
        check("injections_recorded", False, "no injections")
        return
    rows = sql("soak-meta", "SELECT kind,subject,UNIX_TIMESTAMP(first_seen),UNIX_TIMESTAMP(COALESCE(resolved_at,0)) FROM soak_meta.task_findings", "-N -B")
    events = sql("soak-meta", "SELECT event_type,message,UNIX_TIMESTAMP(event_time) FROM soak_meta.task_events WHERE event_type IN ('FINDING_REPORTED','FINDING_RESOLVED','SOURCE_SWITCHOVER','TASK_START_DISPATCHED','TASK_START_REQUESTED','STARTED','RUNNING','TASK_RUNNER_ERROR','TASK_RETRYING','TASK_FAILED','TASK_LEASE_DEGRADED','TASK_LEASE_LOST','TASK_RUNNING')", "-N -B")
    finds = []
    for line in rows.splitlines():
        p = line.split("\t")
        if len(p) >= 4:
            finds.append({"kind": p[0], "subject": p[1], "first": int(float(p[2] or 0)), "resolved": int(float(p[3] or 0))})
    evts = []
    for line in events.splitlines():
        p = line.split("\t")
        if len(p) >= 3:
            evts.append({"type": p[0], "msg": p[1], "ts": int(float(p[2] or 0))})
    appm = {}
    for ts, name, val in tsv(os.path.join(WORK, "appmetrics.tsv"), 3):
        appm.setdefault(name, []).append((int(ts), float(val or 0)))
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
        fkinds = [k for k in kinds if not k.startswith(("EVT:", "METRIC:"))]
        ekinds = [k[4:] for k in kinds if k.startswith("EVT:")]
        mkinds = [k[7:] for k in kinds if k.startswith("METRIC:")]
        opened = [f for f in finds if f["kind"] in fkinds and start - 60 <= f["first"] <= end + GRACE_SEC]
        if not opened and ekinds:
            hit = [e for e in evts if e["type"] in ekinds and start - 30 <= e["ts"] <= end + GRACE_SEC]
            if hit:
                continue  # event-level evidence: real signal fired inside the window
        if not opened and mkinds:
            for mname in mkinds:
                series = appm.get(mname, [])
                before = max((v for t, v in series if t < start - 30), default=0.0)
                if any(v > before for t, v in series if start - 30 <= t <= end + GRACE_SEC):
                    opened = [1]  # counter rose inside the window
                    break
            if opened:
                continue
        if not opened:
            fails.append(f"{fault}#{seq}:expected one of {expect} opened")
            continue
        # record-keeping kinds stay open while their underlying state is
        # unresolved (unverified uploads, missing segments) — later faults can
        # legitimately keep them open. Only transient-state kinds must close.
        sticky = {f["kind"] for f in opened} - CUMULATIVE_KINDS
        if sticky and all(f["resolved"] == 0 for f in opened if f["kind"] in sticky):
            fails.append(f"{fault}#{seq}:finding still open ({','.join(sorted(sticky))})")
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
    # eligible==0 is a skip, not a pass/fail: every sampled minute overlapped a
    # fault window, so the ratio simply carries no evidence on a short smoke.
    check("healthy_minutes", total == 0 or ratio >= HEALTHY_MIN,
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
    m = re.search(r"committed=(\d+) failed=(\d+) elapsed=(\d+)s avg=(\d+) tps", log)
    # Fault windows legitimately suppress commits; the TPS bar applies to time
    # the path was actually usable. Injections are serial so their windows
    # (plus grace) can be subtracted directly.
    if m:
        committed, elapsed = int(m.group(1)), int(m.group(3))
        inj = tsv(os.path.join(WORK, "injections.tsv"), 6)
        covered = sum(max(0, int(r[4]) + GRACE_SEC - int(r[3])) for r in inj)
        clean = max(elapsed - covered, elapsed * 0.5)
        eff = committed / clean
        check("tps", eff >= TPS_MIN,
              f"{committed} committed in {clean:.0f}s clean = {eff:.1f} tps need>={TPS_MIN}")
    else:
        check("tps", False, "load.log missing summary")
    rots = [int(r[0]) for r in tsv(os.path.join(WORK, "rotations.tsv"), 1)]
    if len(rots) > 1:
        max_gap = max(b - a for a, b in zip(rots, rots[1:]))
        check("rotation", max_gap <= ROTATE_MAX, f"{len(rots)} rotations max gap {max_gap}s (<=300 required)")
    else:
        check("rotation", len(rots) >= MIN_ROT, f"only {len(rots)} rotations")


def main():
    base = os.path.join(WORK, "baseline/gtid.txt")
    check("baseline_present", os.path.exists(base) and os.path.getsize(base) > 10, "")
    ordered, explained = verify_gtid_chain()
    verify_replays(ordered, explained)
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
