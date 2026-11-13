#!/usr/bin/env python3
# input: a $SOAK_WORK bundle, recorded topology and restore ID, matching prefix and endpoint env
# output: verdict.json (or a unique rerun verdict) + human report; exit 1 on failed checks
# pos: independent H1 verifier — reads s3mock objects + worker disk + source/meta
#      MySQL + mysqlbinlog, never BinlogServer's own window/coverage answers
# note: ck0023 — s3_keys follows list-type=2 continuation tokens; a >1000-key
#       bucket truncated one page and failed closed as "cannot list objects"
#       (a31: 1851 objects). ck0024 — strict per-uuid order cannot gate a
#       mutual-replication capture (parallel-applier ±1 swaps + interleaved
#       uuids are upstream order, proven on byte-identical disk+S3 copies);
#       the reorder total is diagnostic and the gate is now
#       gtid_chain_satisfiable: every file's Previous-GTIDs claim must be
#       committed history and covered or explained.
#       ck0026 — recorded baseline GTIDs are merged into `explained`, so a
#       prev-claim on pre-join history is explained loss even where dir-owner
#       attribution cannot exempt it (bare-named peer-uuid dirs).
# note: if this file changes, update this header and scripts/soak/README.md.
import glob
import hashlib
import json
import math
import os
import re
import secrets
import subprocess
import sys
import tempfile
import time
from collections import Counter, defaultdict
from urllib.parse import quote
import xml.etree.ElementTree as ET

from gtid_intervals import GtidEvents, Intervals

WORK = sys.argv[1]
VERDICT_TOKEN = os.environ.get("SOAK_VERDICT_TOKEN") or secrets.token_hex(16)
if not re.fullmatch(r"[0-9a-f]{32}", VERDICT_TOKEN):
    raise SystemExit("invalid SOAK_VERDICT_TOKEN")
VERDICT_LABEL = "binlogserver.soak.verdict=" + VERDICT_TOKEN
PREFIX = os.environ.get("SOAK_CONTAINER_PREFIX", "soak")
if not re.fullmatch(r"[a-z0-9][a-z0-9_-]{0,39}", PREFIX):
    raise SystemExit("invalid SOAK_CONTAINER_PREFIX")
MINIO_BUCKET = "binlog-soak"
PROFILE = os.environ.get("SOAK_VERDICT_PROFILE", "h1")
H1_REQUIRED_FAULTS = frozenset({
    "netem", "netcut", "halfopen", "minio-down", "minio-503",
    "minio-tamper", "minio-delete", "minio-throttle", "diskfull",
    "meta-ro", "meta-cut", "switchover-good", "switchover-stale",
    "switchover-purged", "kill-worker", "kill-meta", "clock",
})
H1_MIN_FAULT_ROUNDS = 3
GRACE_SEC = int(os.environ.get("SOAK_FINDING_GRACE_SEC", "300"))
HEALTHY_MIN = float(os.environ.get("SOAK_HEALTHY_MIN_RATIO", "0.999"))
TPS_MIN = float(os.environ.get("SOAK_TPS_MIN", "500"))
MIN_DURATION_SEC = int(os.environ.get("SOAK_MIN_DUR_SEC", "86400"))
LAG_MAX = int(os.environ.get("SOAK_MAX_LAG", "0")) or max(2000, int(TPS_MIN * 60))
ROTATE_MAX = int(os.environ.get("SOAK_ROTATE_MAX_SEC", "300"))
MIN_ROT = int(os.environ.get("SOAK_MIN_ROTATIONS", "2"))
MIN_SNAPSHOTS = int(os.environ.get("SOAK_MIN_SNAPSHOTS", "10"))
# official mysql images ship no mysqlbinlog; Percona of the same series does
# (same pattern as scripts/e2e/smoke-version-restore.sh)
BINLOG_IMAGE = os.environ.get("SOAK_BINLOG_IMAGE", "percona/percona-server:8.0")
GROWTH_MAX = float(os.environ.get("SOAK_GROWTH_MAX", "1.5"))
LATENCY_MAX_SEC = int(os.environ.get("SOAK_LATENCY_MAX_SEC", "120"))
DISK_SLACK_BYTES = int(os.environ.get("SOAK_DISK_SLACK_BYTES", str(4 << 30)))
DISK_PEAK_SLACK_BYTES = int(os.environ.get("SOAK_DISK_PEAK_SLACK", str(4 << 30)))
LAG_SAMPLE_COVERAGE = 0.8
CAPS = {"goroutines": 10000, "rss_bytes": 8 << 30, "fds": 65536}
RESOURCE_NODES = ("cp", "w1", "w2")
RESOURCE_SAMPLE_INTERVAL_SEC = 10
RESOURCE_SAMPLE_COVERAGE = 0.8
RESOURCE_MIN_SAMPLES = 20
RESOURCE_EDGE_TOLERANCE_SEC = 30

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
    """'uuid:1-5:8,uuid2:3' -> {uuid: compact intervals}"""
    out = defaultdict(Intervals)
    text = text.replace("\\n", "\n").replace("\r", "")
    for part in re.split(r"[,\n]", text.strip()):
        part = part.strip()
        if not part:
            continue
        uuid, _, ranges = part.partition(":")
        if not re.fullmatch(r"[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}", uuid) or not ranges:
            raise ValueError("invalid GTID UUID or missing interval")
        uuid = uuid.lower()
        for r in ranges.split(":"):
            if not re.fullmatch(r"[0-9]+(?:-[0-9]+)?", r):
                raise ValueError("invalid GTID interval")
            if "-" in r:
                a, b = r.split("-", 1)
                start, end = int(a), int(b)
            else:
                start = end = int(r)
            if start < 1 or end < start:
                raise ValueError("invalid GTID interval bounds")
            out[uuid].add_range(start, end)
    return out


def gtid_subtract(a, b):
    return {u: (a.get(u, set()) - b.get(u, set())) for u in a}


def gtid_or_empty(text):
    try:
        return gtid_set(text)
    except ValueError:
        return {}


def sql(container, q, opt="-N -B", failure=""):
    r = sh(f"docker exec {container} mysql -uroot -proot {opt} -e \"{q}\"")
    return r.stdout.strip() if r.returncode == 0 else failure


# ---------- collect archived + live binlog files ----------
S3_HTTP = os.environ.get("SOAK_S3_HTTP", "http://127.0.0.1:" + os.environ.get("SOAK_S3_PORT", "29001"))


def s3_keys():
    # s3mock ignores signatures; unsigned list-type=2 is fine for tooling.
    # A bucket past one page (>1000 keys) truncates with a continuation
    # token — follow it; a partial listing must never pass as complete
    # (a31: 1851 objects, single-page request read 1000 -> cannot list).
    keys, token = [], ""
    while True:
        url = f"{S3_HTTP}/{MINIO_BUCKET}?list-type=2"
        if token:
            url += "&continuation-token=" + quote(token, safe="")
        try:
            r = subprocess.run(["curl", "-fsS", url], capture_output=True, text=True)
            if r.returncode:
                return None
            root = ET.fromstring(r.stdout)
        except (OSError, ET.ParseError):
            return None
        keys.extend(item.text for item in root.findall(".//{*}Key") if item.text)
        truncated = root.findtext("{*}IsTruncated")
        if truncated is None:
            return None
        if truncated.strip().lower() != "true":
            return keys
        token = root.findtext("{*}NextContinuationToken") or ""
        if not token:
            return None


def collect_files():
    bindir = os.path.join(WORK, "binlog")
    os.makedirs(bindir, exist_ok=True)
    dst = tempfile.mkdtemp(prefix="collection-", dir=bindir)
    errors = []
    s3paths = set()
    failed = set()
    # objects: <prefix>/<cluster>/<uuid>/<file>
    keys = s3_keys()
    if keys is None:
        errors.append("cannot list objects")
    for key in keys or []:
        if (not re.fullmatch(r"[A-Za-z0-9._/-]+", key)
                or any(part in ("", ".", "..") for part in key.split("/"))):
            errors.append(f"unsafe object key: {key}")
            continue
        rel = os.path.join(dst, "objects", key)
        os.makedirs(os.path.dirname(rel), exist_ok=True)
        try:
            with open(rel, "xb") as fh:
                result = subprocess.run(
                    ["curl", "-fsS", f"{S3_HTTP}/{MINIO_BUCKET}/{quote(key, safe='/')}"],
                    stdout=fh, stderr=subprocess.PIPE,
                )
            if result.returncode:
                errors.append(f"cannot download object: {key}")
                failed.add(rel)
            else:
                s3paths.add(rel)
        except OSError as err:
            errors.append(f"cannot collect {key}: {err}")
            failed.add(rel)
    # open file(s) still on the owner worker disk — docker cp also works on an
    # exited container; docker exec does not, and a killed worker is exactly
    # where the most interesting un-uploaded tail sits.
    for w in (f"{PREFIX}-w1", f"{PREFIX}-w2"):
        wdst = os.path.join(dst, "workers", w)
        os.makedirs(wdst, exist_ok=True)
        try:
            result = subprocess.run(["docker", "cp", f"{w}:/data/.", wdst],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            if result.returncode:
                errors.append(f"cannot copy {w} data")
        except OSError as err:
            errors.append(f"cannot copy {w} data: {err}")
    files = []
    for root, directories, names in os.walk(dst):
        for name in directories:
            if os.path.islink(os.path.join(root, name)):
                errors.append(f"symlink in binlog evidence: {os.path.join(root, name)}")
        for n in names:
            # segments are mysql-bin.NNNNNN (+ optional .sealed.eN/.open.eN),
            # optionally uuid-prefixed — never the literal string "binlog";
            # this also drops sidecars like .verify.json/.seal-sha256.
            if not re.search(r"bin\.\d", n):
                continue
            p = os.path.join(root, n)
            if os.path.islink(p):
                errors.append(f"symlink in binlog evidence: {p}")
                continue
            if p in failed:
                continue
            try:
                if os.path.getsize(p) > 4:
                    files.append(p)
            except OSError as err:
                errors.append(f"cannot inspect evidence: {err}")
    s3bases = defaultdict(list)
    for f in files:
        if f in s3paths:
            s3bases[os.path.basename(f)].append(f)
    digests = {}

    def digest(path):
        if path not in digests:
            h = hashlib.sha256()
            with open(path, "rb") as fh:
                for chunk in iter(lambda: fh.read(1024 * 1024), b""):
                    h.update(chunk)
            digests[path] = h.digest()
        return digests[path]

    result = []
    for f in files:
        copies = s3bases.get(os.path.basename(f), []) if f not in s3paths else []
        try:
            if copies and any(digest(f) == digest(other) for other in copies):
                continue
            if copies:
                errors.append(f"conflicting object and worker copies: {os.path.basename(f)}")
        except OSError as err:
            errors.append(f"cannot compare evidence: {err}")
        result.append(f)
    check("binlog_collection", not errors, "; ".join(errors[:6]) or f"collected in {dst}")
    return result


def cpath(host_path):
    """$SOAK_WORK is mounted at /work inside the restore container."""
    return "/work/" + os.path.relpath(host_path, WORK)


BINDIR = os.path.abspath(os.path.join(WORK, "binlog"))


def rpath(host_path):
    """host $WORK/binlog is mounted read-only at /replay in the tools run."""
    return "/replay/" + os.path.relpath(host_path, BINDIR)


def mysqlbinlog(args):
    return ("docker run --rm --pull=never --network=none --label %s -v '%s:/replay:ro' --entrypoint mysqlbinlog %s %s"
            % (VERDICT_LABEL, BINDIR, BINLOG_IMAGE, args))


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
    """GTID_NEXT events in one file, in event order, plus the last event's
    timestamp for cross-uuid chain ordering and the file's Previous-GTIDs
    header claim (same span rules as file_prev_gtids)."""
    out = GtidEvents()
    prev = defaultdict(Intervals)
    ts = ""
    prev_left = 0
    args = ["docker", "run", "--rm", "--pull=never", "--network=none", "--label", VERDICT_LABEL, "-v", f"{BINDIR}:/replay:ro",
            "--entrypoint", "mysqlbinlog", BINLOG_IMAGE, "--verbose", rpath(path)]
    try:
        with tempfile.TemporaryFile() as stderr:
            with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=stderr, text=True) as process:
                for line in process.stdout:
                    if "Previous-GTIDs" in line:
                        prev_left = 7
                    elif prev_left > 0:
                        m = re.match(r"#\s*([0-9a-fA-F-]+):([\d,\-]+)", line)
                        if m:
                            for iv in m.group(2).rstrip(",").split(","):
                                a, _, b = iv.partition("-")
                                prev[m.group(1).lower()].update(range(int(a), int(b or a) + 1))
                        else:
                            prev_left = 0
                        prev_left -= 1
                    if "GTID_NEXT" in line:
                        for m in re.finditer(r"GTID_NEXT=\s*'([0-9a-fA-F-]+):(\d+)'", line):
                            out.append(sys.intern(m.group(1).lower()), int(m.group(2)))
                    if line.startswith("#"):
                        m = re.match(r"^#(\d{6})\s+(\d+):(\d+):(\d+)", line)
                        if m:
                            ts = "".join(m.groups())
                code = process.wait()
            if code:
                stderr.seek(0)
                detail = stderr.read(1024).decode("utf-8", errors="replace").strip()
                raise ValueError(f"{os.path.basename(path)}: mysqlbinlog exited {code}: {detail}")
    except OSError as err:
        raise ValueError(f"{os.path.basename(path)}: cannot run mysqlbinlog: {err}") from err
    return out, ts, prev


def file_prev_gtids(path):
    """The file's Previous-GTIDs header set — history the source claims before
    this file. Events before a captured file but absent from all captured
    events either predate the task's attach (pre-join) or lived in a lost
    sibling file."""
    r = sh(mysqlbinlog(rpath(path)) + " 2>/dev/null | head -60")
    lines = (r.stdout or "").splitlines()
    out = defaultdict(Intervals)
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


def explained_missing(per_file, committed):
    """GTIDs that legitimately cannot appear in the captured chain:
    1. pre-join: inside the earliest captured file's Previous-GTIDs per
       uuid-dir — committed before the task attached to that source.
    2. deleted/tampered objects: minio-delete/minio-tamper record the object
       key in the injection target column; the lost file's GTID span per uuid
       is the open interval between its surviving neighbours' boundaries —
       or, for a tail segment with no newer neighbour, up to committed's max.
    Returns uuid -> intervals of explained GTIDs."""
    explained = defaultdict(Intervals)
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
        for u, first, last in evs.runs:
            lo, hi = bounds.setdefault(f, {}).get(u, (first, last))
            bounds[f][u] = (min(lo, first), max(hi, last))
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
        lo_bound = file_prev_gtids(next_f) if next_f else defaultdict(Intervals)
        for u in set().union(*(bounds[f].keys() for f in sib)) | set(lo_bound):
            lo = bounds.get(prev_f, {}).get(u, (None, 0))[1] if prev_f else 0
            hi = bounds.get(next_f, {}).get(u, (0, None))[0] if next_f else 0
            if not hi and lo_bound.get(u):
                hi = lo_bound[u].maximum()
            if not hi and committed.get(u):  # tail segment: nothing newer
                hi = committed[u].maximum() + 1
            if lo < hi:
                explained[u].add_range(lo + 1, hi - 1)
    return explained


def verify_gtid_chain():
    files = collect_files()
    check("binlog_files_collected", len(files) > 0, f"{len(files)} files")
    # the task uploads every sealed file — an empty bucket at run end means the
    # S3 leg was dead the whole time and minio-* evidence was noise
    keys = s3_keys()
    check("s3_objects_uploaded", bool(keys), f"{len(keys or [])} objects" if keys is not None else "object list unavailable")
    if not files:
        # every downstream check is vacuous on an empty capture: missing is
        # not comparable, lag iterates captured uuids only, replay has nothing
        # to apply. Fail them explicitly instead of green-washing a collection
        # outage (medium8: a name filter dropped every segment).
        for name in ("gtid_files_parse", "gtid_no_overlap", "gtid_no_gap", "gtid_no_extra",
                     "gtid_capture_lag", "gtid_chain_satisfiable"):
            check(name, False, "no collected evidence")
        return [], {}
    per_file = []
    prevs = {}
    captured = defaultdict(Intervals)
    dir_captured = defaultdict(lambda: defaultdict(Intervals))
    dupes = 0
    relayed = 0
    parse_errors = []
    for f in files:
        try:
            evs, ts, prev = file_gtids(f)
        except ValueError as err:
            parse_errors.append(str(err))
            continue
        per_file.append((f, evs, ts))
        prevs[f] = prev
        dset = dir_captured[os.path.dirname(f)]
        for u, first, last in evs.runs:
            run = Intervals()
            run.add_range(first, last)
            same_dir = len(run) - len(run - dset[u])
            dupes += same_dir
            relayed += len(run) - len(run - captured[u]) - same_dir
            captured[u].add_range(first, last)
            dset[u].add_range(first, last)
    check("gtid_files_parse", not parse_errors, "; ".join(parse_errors[:4]) or "all files parsed")
    check("gtid_no_overlap", dupes == 0,
          f"{dupes} duplicated GTIDs within one dir ({relayed} legit relayed cross-dir)")

    exec_a = gtid_or_empty(sql(f"{PREFIX}-src-a", "SELECT @@GLOBAL.GTID_EXECUTED"))
    exec_b = gtid_or_empty(sql(f"{PREFIX}-src-b", "SELECT @@GLOBAL.GTID_EXECUTED"))
    try:
        with open(os.path.join(WORK, "baseline/gtid.txt")) as fh:
            baseline = gtid_set(fh.read())
    except (OSError, ValueError):
        baseline = defaultdict(Intervals)
    check("baseline_gtids", any(baseline.values()),
          "baseline GTIDs available" if any(baseline.values()) else "baseline GTIDs missing or invalid")
    uuid_a = uuid_b = ""
    try:
        with open(os.path.join(WORK, "baseline/source-a-uuid.txt")) as fh:
            uuid_a = fh.read().strip().lower()
        with open(os.path.join(WORK, "baseline/source-b-uuid.txt")) as fh:
            uuid_b = fh.read().strip().lower()
        with open(os.path.join(WORK, "baseline/source-b-gtid.txt")) as fh:
            initial_b_text = fh.read().strip()
        uuid_pattern = r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
        if (not re.fullmatch(uuid_pattern, uuid_a) or not re.fullmatch(uuid_pattern, uuid_b)
                or uuid_a == uuid_b):
            raise ValueError("invalid or duplicate source UUIDs")
        initial_b = gtid_set(initial_b_text)
        if initial_b_text and not any(initial_b.values()):
            raise ValueError("invalid initial replica GTID set")
    except (OSError, ValueError) as err:
        check("initial_source_gtids", False, str(err))
    else:
        baseline[uuid_b] |= initial_b.get(uuid_b, Intervals())
        check("initial_source_gtids", True, "source UUIDs and initial replica GTIDs recorded")
    live_a = sql(f"{PREFIX}-src-a", "SELECT @@GLOBAL.SERVER_UUID").strip().lower()
    live_b = sql(f"{PREFIX}-src-b", "SELECT @@GLOBAL.SERVER_UUID").strip().lower()
    identity_ok = bool(uuid_a and uuid_b and uuid_a != uuid_b
                       and live_a == uuid_a and live_b == uuid_b)
    check("source_identity", identity_ok,
          "source UUIDs match baseline" if identity_ok else "source UUIDs changed or are unreadable")
    committed = defaultdict(Intervals)
    for u in set(exec_a) | set(exec_b):
        committed[u] = exec_a.get(u, Intervals()) | exec_b.get(u, Intervals())
    # the final snapshot's GTID_EXECUTED was recorded during the run — merge it
    # so a cold/re-created source at verdict time cannot shrink `committed`.
    fin = os.path.join(WORK, "snapshots", "final", "gtid_executed.txt")
    final_exec = {}
    if os.path.exists(fin):
        with open(fin) as fh:
            final_exec = gtid_or_empty(fh.read())
        for u, s in final_exec.items():
            committed[u] |= s
    missing_sources = [name for name, values in
                       (("src-a", exec_a), ("src-b", exec_b), ("final", final_exec))
                       if not any(values.values())]
    check("committed_gtids", not missing_sources,
          f"missing, empty or invalid: {', '.join(missing_sources)}" if missing_sources
          else "both sources and final snapshot are readable")
    expected = gtid_subtract(committed, baseline)
    explained = explained_missing(per_file, committed)
    # ck0026: baseline GTIDs are the authoritative pre-join record — a
    # Previous-GTIDs claim covering baseline history (e.g. a relay uuid's
    # bootstrap txns inside a peer-source dir, where dir-owner attribution
    # cannot apply) is explained loss, not an uncovered assertion.
    for u, s in baseline.items():
        explained[u] |= s
    missing = {}
    exp_n = 0
    for u, s in expected.items():
        gap = s - captured.get(u, Intervals())
        unexplained = gap - explained.get(u, Intervals())
        exp_n += len(gap) - len(unexplained)
        if gap:
            missing[u] = gap.first(3)
    extra = sum(len(captured[u] - committed.get(u, Intervals())) for u in captured)
    check("gtid_no_gap", not missing,
          f"missing={ {u: s[:3] for u, s in list(missing.items())[:3]} } explained={exp_n} (pre-join/lost-segment)")
    check("gtid_no_extra", extra == 0, f"{extra} captured GTIDs not committed on source")
    # Report lag separately for diagnostics; it does not excuse missing GTIDs.
    lag = {u: committed[u].maximum() - captured[u].maximum() for u in captured
           if committed.get(u) and committed[u].maximum() > captured[u].maximum()}
    check("gtid_capture_lag", all(v <= LAG_MAX for v in lag.values()),
          f"lag={lag} bound={LAG_MAX}")

    # A fault record does not prove a present object is still damaged: replay
    # every collected segment, including one that may have since been repaired.
    ordered = chain_order(per_file)
    last = defaultdict(int)
    reorders = 0
    for f, evs, _ in ordered:
        for u, first, end in evs.runs:
            if first < last[u]:
                reorders += min(end, last[u] - 1) - first + 1
            last[u] = max(last[u], end)
    # ck0024: strict per-uuid ordering cannot be a gate under mutual
    # replication — a replica's parallel applier logs GTIDs slightly out of
    # order inside one file and relayed files interleave both uuids, so
    # timestamp-ordered files legitimately fill lower coverage holes after
    # later ranges (a31: byte-identical disk+S3 copies of mysql-bin.000449
    # carry ±1 swaps; the order is upstream MySQL's own). The reorder total
    # stays as a diagnostic. The fail-closed replacement checks what replay
    # actually needs: every file's Previous-GTIDs claim must be satisfiable
    # from history a source committed (a forged/mis-collected segment fails)
    # and covered by the capture or an explained hole (a lost asserted prefix
    # fails; gaps inside coverage are gtid_no_gap's job).
    forged = {}
    uncovered = {}
    for f, evs, _ in per_file:
        for u, s in prevs.get(f, {}).items():
            bad = s - committed.get(u, Intervals())
            if bad:
                forged.setdefault(u, []).append((os.path.basename(f), bad.first(3)))
            lost = s - captured[u] - explained.get(u, Intervals())
            if lost:
                uncovered.setdefault(u, []).append((os.path.basename(f), lost.first(3)))
    detail = (f"forged_claims={dict(list(forged.items())[:3])} "
              f"uncovered_claims={dict(list(uncovered.items())[:3])} "
              f"reordered_runs={reorders} (diagnostic)")
    check("gtid_chain_satisfiable", not forged and not uncovered, detail)
    return ordered, explained


# ---------- replay into restore instance, cumulative over snapshot points ----------
def replay_segment(path, target_raw):
    decoder = ["docker", "run", "--rm", "--pull=never", "--network=none", "--label", VERDICT_LABEL, "-v", f"{BINDIR}:/replay:ro",
               "--entrypoint", "mysqlbinlog", BINLOG_IMAGE, "--disable-log-bin"]
    if target_raw:
        decoder.append("--include-gtids=" + target_raw)
    decoder.append(rpath(path))
    restore = ["docker", "exec", "-i", f"{PREFIX}-restore", "mysql", "-uroot", "-proot", "--binary-mode"]
    try:
        with tempfile.TemporaryFile() as decoder_error, tempfile.TemporaryFile() as restore_output:
            with subprocess.Popen(decoder, stdout=subprocess.PIPE, stderr=decoder_error) as source:
                try:
                    with subprocess.Popen(restore, stdin=source.stdout, stdout=restore_output,
                                          stderr=subprocess.STDOUT) as destination:
                        source.stdout.close()
                        restore_code = destination.wait()
                except OSError:
                    source.stdout.close()
                    raise
                decoder_code = source.wait()
            decoder_error.seek(0)
            restore_output.seek(0)
            detail = (decoder_error.read(4096) + restore_output.read(4096)).decode("utf-8", errors="replace")
        return decoder_code == 0 and restore_code == 0, (
            f"mysqlbinlog={decoder_code} mysql={restore_code} {detail}"
        )
    except OSError as err:
        return False, str(err)


def replay_point(files_ordered, target_gtids, label, target_raw="", explained=None):
    """Replay files until restore's executed covers target_gtids; returns checksum.
    target_raw is the snapshot GTID set string for mysqlbinlog --include-gtids."""
    if sql(f"{PREFIX}-restore", "DROP DATABASE IF EXISTS soak; CREATE DATABASE soak;", failure=None) is None:
        return None, "restore database reset failed"
    reset = sh(f"docker exec {PREFIX}-restore mysql -uroot -proot -e 'RESET MASTER;'")
    if reset.returncode:
        return None, "restore GTID reset failed"
    with open(os.path.join(WORK, "baseline/baseline.sql")) as fh:
        baseline = fh.read()
    p = sh(f"docker exec -i {PREFIX}-restore mysql -uroot -proot", input=baseline)
    if p.returncode != 0:
        return None, "baseline load failed: " + p.stderr[:200]
    # harness-owned schema stubs: a deliberately lost segment may carry the
    # only copy of load.go's DDL — surviving transactions must still apply so
    # the missing set stays exactly the lost segment's GTIDs.
    stub = ("CREATE TABLE IF NOT EXISTS soak.t (id BIGINT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(200), u BIGINT, KEY(u)) ENGINE=InnoDB;"
            + "".join(f"CREATE TABLE IF NOT EXISTS soak.ddl_{i} (id INT PRIMARY KEY);" for i in range(8)))
    if sh(f"docker exec -i {PREFIX}-restore mysql -uroot -proot", input=stub).returncode:
        return None, "restore schema setup failed"
    initial_gtids = sql(f"{PREFIX}-restore", "SELECT @@GLOBAL.GTID_EXECUTED", failure=None)
    if initial_gtids is None:
        return None, "restore GTID query failed"
    got = gtid_set(initial_gtids)
    applied = 0
    errs = []
    log_root = os.path.join(WORK, "logs")
    os.makedirs(log_root, exist_ok=True)
    replay_logs = tempfile.mkdtemp(prefix=f"replay-{label}-", dir=log_root)
    for f, _, _ in files_ordered:
        missing = gtid_subtract(target_gtids, got)
        if not any(missing.values()):
            break
        ok, detail = replay_segment(f, target_raw)
        if not ok:
            errs.append(os.path.basename(f) + ":" + detail[:300])
        ep = os.path.join(replay_logs, f"{applied:06d}-{os.path.basename(f)}.err")
        with open(ep, "x") as fh:
            fh.write(detail)
        applied += 1
        current_gtids = sql(f"{PREFIX}-restore", "SELECT @@GLOBAL.GTID_EXECUTED", failure=None)
        if current_gtids is None:
            return None, "restore GTID query failed"
        got = gtid_set(current_gtids)
    missing = gtid_subtract(target_gtids, got)
    covered = not any(missing.values())
    unexpl = {u: s - (explained or {}).get(u, Intervals()) for u, s in missing.items()}
    unexpl = {u: s for u, s in unexpl.items() if s}
    chk = sql(f"{PREFIX}-restore", "CHECKSUM TABLE soak.t")
    chk_val = chk.split()[-1] if chk else ""
    return {"files": applied, "covered": covered, "lossy": not unexpl,
            "checksum": chk_val,
            "missing": {u: s.first(3) for u, s in missing.items()},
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
    if not differences:
        for name in plan:
            path = os.path.join(WORK, "snapshots", name)
            try:
                with open(os.path.join(path, "owner.txt")) as fh:
                    owner = fh.read().strip()
                if owner not in (f"{PREFIX}-w1", f"{PREFIX}-w2"):
                    raise ValueError("invalid worker owner")
                for filename in ("locked.txt", "worker-files.txt"):
                    if os.path.getsize(os.path.join(path, filename)) == 0:
                        raise ValueError(f"empty {filename}")
                with open(os.path.join(path, "checkpoint.json")) as fh:
                    checkpoint = json.load(fh)
                if not isinstance(checkpoint, dict) or not checkpoint:
                    raise ValueError("invalid checkpoint")
                if not os.path.isfile(os.path.join(path, "objects.txt")):
                    raise ValueError("missing objects.txt")
            except (OSError, ValueError) as err:
                differences.append(f"{name}: incomplete evidence ({err})")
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
            unexplained = {u: s - explained.get(u, Intervals())
                           for u, s in res["missing_full"].items()}
            unexplained = {u: s.first(5) for u, s in unexplained.items() if s}
            res["lossy"] = not unexplained
            res["unexplained"] = unexplained
        good = res and res["covered"] and not res.get("errs") and str(res["checksum"]) == str(chk)
        ok_n += 1 if good else 0
        if res and res["covered"] and good:
            details.append(f"{label}:ok")
        elif res and res.get("errs"):
            details.append(f"{label}:replay-error {res['errs'][0]}")
        elif res and not res["covered"] and res["lossy"]:
            details.append(f"{label}:LOSSY missing={res['missing']} (inside lost segment or its cascade; checksum not verified)")
        elif res and not res["covered"]:
            details.append(f"{label}:UNCOVERED missing={res['missing']} unexplained={res.get('unexplained')} errs={res['errs'][:1]}")
        else:
            details.append(f"{label}:MISMATCH exp={chk} got={res and res['checksum']}")
    check("replay_checksums", ok_n == len(snaps), f"{ok_n}/{len(snaps)} points verified " + ";".join(details[:5]))


# ---------- injection -> finding cross-evidence (meta read directly) ----------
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
    if PROFILE == "h1":
        differences.extend(f"{name}: H1 requires {H1_MIN_FAULT_ROUNDS}, planned {expected.get(name, 0)}"
                           for name in sorted(H1_REQUIRED_FAULTS)
                           if expected.get(name, 0) < H1_MIN_FAULT_ROUNDS)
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
    try:
        with open(os.path.join(WORK, "task-create.json")) as fh:
            task_id = json.load(fh).get("id")
        if isinstance(task_id, bool) or not isinstance(task_id, (str, int)) or not str(task_id).strip():
            raise ValueError("invalid task identity")
        task_id = str(task_id)
    except (OSError, ValueError, AttributeError) as err:
        check("injection_findings", False, f"missing task identity: {err}")
        return
    rows = sql(f"{PREFIX}-meta", "SELECT task_id,kind,subject,UNIX_TIMESTAMP(first_seen),COALESCE(UNIX_TIMESTAMP(resolved_at),0) FROM soak_meta.task_findings", "-N -B", failure=None)
    events = sql(f"{PREFIX}-meta", "SELECT task_id,event_type,message,UNIX_TIMESTAMP(event_time) FROM soak_meta.task_events WHERE event_type IN ('FINDING_REPORTED','FINDING_RESOLVED','SOURCE_SWITCHOVER','TASK_START_DISPATCHED','TASK_START_REQUESTED','STARTED','RUNNING','TASK_RUNNER_ERROR','TASK_RETRYING','TASK_FAILED','TASK_LEASE_DEGRADED','TASK_LEASE_LOST','TASK_RUNNING')", "-N -B", failure=None)
    if rows is None or events is None:
        check("injection_findings", False, "cannot read metadata findings or events")
        return
    finds = []
    evts = []
    try:
        for line in rows.splitlines():
            p = line.split("\t")
            if len(p) != 5:
                raise ValueError("malformed finding")
            if p[0] == task_id or (p[0] == "_cluster" and p[1] in ("META_UNREACHABLE", "HEALTH_STORE_UNAVAILABLE")):
                finds.append({"kind": p[1], "subject": p[2], "first": int(float(p[3])), "resolved": int(float(p[4]))})
        for line in events.splitlines():
            p = line.split("\t")
            if len(p) != 4:
                raise ValueError("malformed event")
            if p[0] == task_id:
                evts.append({"type": p[1], "msg": p[2], "ts": int(float(p[3]))})
    except (ValueError, OverflowError) as err:
        check("injection_findings", False, str(err))
        return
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
                   (e["type"] == kinds[0] or (kinds[0] == "RUNNING" and e["type"] == "TASK_RUNNING"))]
            if not hit:
                fails.append(f"{fault}#{seq}:no {kinds[0]} event")
            continue
        fkinds = [k for k in kinds if not k.startswith(("EVT:", "METRIC:"))]
        ekinds = [k[4:] for k in kinds if k.startswith("EVT:")]
        mkinds = [k[7:] for k in kinds if k.startswith("METRIC:")]
        opened = [f for f in finds if f["kind"] in fkinds and start - 60 <= f["first"] <= end + GRACE_SEC]
        if fault in ("minio-tamper", "minio-delete"):
            subject = os.path.basename(target) + "#object" if target else ""
            opened = [f for f in opened if subject and f["subject"] == subject]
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
        unresolved = {f["kind"] for f in opened
                      if not f["first"] <= f["resolved"] <= end + GRACE_SEC or f["resolved"] == 0}
        if unresolved:
            fails.append(f"{fault}#{seq}:finding not resolved in time ({','.join(sorted(unresolved))})")
    check("injection_findings", not fails, f"{len(inj)} injections; " + ";".join(fails[:4]))


# ---------- sampling evidence ----------
def read_run_window():
    with open(os.path.join(WORK, "run-window.tsv")) as fh:
        window = [line.rstrip("\n").split("\t") for line in fh]
    if len(window) != 1 or len(window[0]) != 2 or not all(x.isdigit() for x in window[0]):
        raise ValueError("invalid run window")
    start, end = map(int, window[0])
    if start >= end:
        raise ValueError("invalid run window")
    return start, end


# ---------- healthy-minute ratio outside injection windows ----------
def verify_health():
    try:
        start, end = read_run_window()
        with open(os.path.join(WORK, "health.tsv")) as fh:
            rows = [line.rstrip("\n").split("\t") for line in fh]
        if any(len(row) != 4 or not row[0].isdigit() for row in rows):
            raise ValueError("malformed health sample")
        inj = [(int(r[3]), int(r[4]) + GRACE_SEC) for r in tsv(os.path.join(WORK, "injections.tsv"), 6)]
    except (OSError, ValueError) as err:
        check("healthy_minutes", False, str(err))
        return
    per_minute = defaultdict(list)
    for row in rows:
        timestamp = int(row[0])
        if start <= timestamp < end:
            per_minute[timestamp // 60].append(row)
    good = bad = missing = 0
    for minute in range(start // 60, (end - 1) // 60 + 1):
        minute_start = minute * 60
        if any(minute_start < fault_end and minute_start + 60 > fault_start
               for fault_start, fault_end in inj):
            continue
        samples = per_minute[minute]
        if not samples:
            missing += 1
        ok = bool(samples) and all(r[1] == "200" and r[3] == "RUNNING" and r[2] == "0" for r in samples)
        good, bad = good + ok, bad + (not ok)
    total = good + bad
    ratio = good / total if total else 0
    check("healthy_minutes", total > 0 and ratio >= HEALTHY_MIN,
          f"{good}/{total} minutes healthy = {ratio:.4f} (need {HEALTHY_MIN}); {missing} unsampled")


# ---------- resource bounds ----------
def verify_resources():
    try:
        start, end = read_run_window()
    except (OSError, ValueError) as err:
        check("resource_bounded", False, str(err))
        return

    try:
        with open(os.path.join(WORK, "metrics.tsv")) as fh:
            rows = [line.rstrip("\n").split("\t") for line in fh]
    except OSError as err:
        check("resource_bounded", False, str(err))
        return
    per = defaultdict(lambda: defaultdict(list))
    times = defaultdict(set)
    fails = []
    for row in rows:
        if len(row) >= 2 and row[1] == "disk":
            continue
        if len(row) != 5:
            fails.append("malformed resource row")
            continue
        ts, name, g, r, f = row
        if name not in RESOURCE_NODES:
            fails.append(f"unknown resource node: {name}")
            continue
        try:
            t = int(ts)
            values = [float(value) for value in (g, r, f)]
            if not all(math.isfinite(value) and value > 0 for value in values):
                raise ValueError("invalid metric")
        except ValueError:
            fails.append(f"{name}: malformed sample")
            continue
        if not start <= t < end:
            continue
        times[name].add(t)
        for key, value in zip(("g", "r", "f"), values):
            per[name][key].append(value)
    minimum = max(RESOURCE_MIN_SAMPLES, math.ceil(
        (end - start) / RESOURCE_SAMPLE_INTERVAL_SEC * RESOURCE_SAMPLE_COVERAGE))
    for name in RESOURCE_NODES:
        samples = sorted(times[name])
        buckets = {(t - start) // RESOURCE_SAMPLE_INTERVAL_SEC for t in samples}
        if (len(buckets) < minimum or not samples
                or samples[0] > start + RESOURCE_EDGE_TOLERANCE_SEC
                or samples[-1] < end - RESOURCE_EDGE_TOLERANCE_SEC):
            fails.append(f"{name}: incomplete samples ({len(buckets)}/{minimum})")
            continue
        m = per[name]
        for k, series in m.items():
            head = sorted(series[: len(series) // 10 or 1])[-1]
            tail = sorted(series[-len(series) // 10 or 1:])[-1]
            cap = {"g": CAPS["goroutines"], "r": CAPS["rss_bytes"], "f": CAPS["fds"]}[k]
            if max(series) > cap:
                fails.append(f"{name}.{k} peak {max(series):.0f} > cap {cap}")
            elif head > 0 and tail > head * GROWTH_MAX and tail - head > {"g": 200, "r": 512 << 20, "f": 100}[k]:
                fails.append(f"{name}.{k} grew {head:.0f}->{tail:.0f}")
    check("resource_bounded", not fails, ";".join(fails[:6]) or "all series bounded")


def verify_disk_growth():
    """Retention-bounded disk usage: each worker's sampled du must stay within
    the bytes the verdict itself copied off that worker plus slack. Anything
    larger is unexplained growth (leaked temp files, duplicated segments,
    unbounded catalog/WAL) that retention cannot account for."""
    try:
        start, end = read_run_window()
    except (OSError, ValueError) as err:
        check("disk_growth_bounded", False, str(err))
        return
    fails = []
    series = defaultdict(dict)
    for row in tsv(os.path.join(WORK, "metrics.tsv"), 4):
        if len(row) != 4 or row[1] != "disk":
            continue
        try:
            t, size = int(row[0]), int(row[3])
        except ValueError:
            fails.append("malformed disk sample")
            continue
        if start <= t < end and size > 0:
            series[row[2]][t] = size
    expected = {f"{PREFIX}-w1", f"{PREFIX}-w2"}
    unknown = set(series) - expected
    if unknown:
        fails.append("unknown disk node(s): " + ",".join(sorted(unknown)))
    worker_bytes = {}
    for w in sorted(expected):
        dirs = glob.glob(os.path.join(BINDIR, "collection-*", "workers", w))
        if len(dirs) != 1:
            fails.append(f"{w}: copied content unavailable ({len(dirs)} dirs)")
            continue
        total = 0
        for root, _ds, names in os.walk(dirs[0]):
            for n in names:
                p = os.path.join(root, n)
                if os.path.islink(p):
                    continue
                try:
                    total += os.path.getsize(p)
                except OSError:
                    fails.append(f"{w}: unreadable copied file")
        worker_bytes[w] = total
    minimum = max(RESOURCE_MIN_SAMPLES, math.ceil(
        (end - start) / RESOURCE_SAMPLE_INTERVAL_SEC * RESOURCE_SAMPLE_COVERAGE))
    for w in sorted(expected):
        times = sorted(series.get(w, {}))
        buckets = {(t - start) // RESOURCE_SAMPLE_INTERVAL_SEC for t in times}
        if (not times or len(buckets) < minimum
                or times[0] > start + RESOURCE_EDGE_TOLERANCE_SEC
                or times[-1] < end - RESOURCE_EDGE_TOLERANCE_SEC):
            fails.append(f"{w}: incomplete disk samples ({len(buckets)}/{minimum})")
            continue
        if w not in worker_bytes:
            continue
        vals = [series[w][t] for t in times]
        bound = worker_bytes[w] + DISK_SLACK_BYTES
        tail = max(vals[-max(1, len(vals) // 10):])
        peak = max(vals)
        if tail > bound:
            fails.append(f"{w}: end usage {tail} > content {worker_bytes[w]}+slack")
        if peak > bound + DISK_PEAK_SLACK_BYTES:
            fails.append(f"{w}: peak {peak} > content bound {bound}")
    check("disk_growth_bounded", not fails,
          ";".join(fails[:6]) or "disk usage within copied-content bound")


def verify_source_latency():
    """Capture latency, measured independently of the product's delay_seconds:
    for every sampled source gtid_executed, the time until a later durable
    checkpoint gtid_set covers it. Samples inside injection windows are
    excluded; an uncovered tail sample only fails when its proven lower bound
    already exceeds the limit."""
    try:
        start, end = read_run_window()
    except (OSError, ValueError) as err:
        check("source_latency_bounded", False, str(err))
        return
    inj = [(int(r[3]), int(r[4]) + GRACE_SEC)
           for r in tsv(os.path.join(WORK, "injections.tsv"), 6)]
    fails = []
    seen = set()
    samples = []  # (ts, {uuid: max}, {uuid: max})
    for row in tsv(os.path.join(WORK, "lag.tsv"), 4):
        try:
            t = int(row[0])
        except ValueError:
            fails.append("malformed lag timestamp")
            continue
        if not start <= t < end:
            continue
        seen.add(t)
        if row[2] == "?" or row[3] == "?":
            continue
        src, ck = gtid_or_empty(row[2]), gtid_or_empty(row[3])
        if not src or not ck:
            fails.append("unparseable lag gtid sample")
            continue
        samples.append((t, {u: s.maximum() for u, s in src.items() if len(s)},
                        {u: s.maximum() for u, s in ck.items() if len(s)}))
    samples.sort()
    buckets = {(t - start) // RESOURCE_SAMPLE_INTERVAL_SEC for t in seen}
    times = sorted(seen)
    minimum = max(RESOURCE_MIN_SAMPLES, math.ceil(
        (end - start) / RESOURCE_SAMPLE_INTERVAL_SEC * LAG_SAMPLE_COVERAGE))
    if (not times or len(buckets) < minimum
            or times[0] > start + RESOURCE_EDGE_TOLERANCE_SEC
            or times[-1] < end - RESOURCE_EDGE_TOLERANCE_SEC):
        fails.append(f"incomplete lag samples ({len(buckets)}/{minimum})")
    latencies, censored, evaluated = [], 0, 0
    for i, (t, smax, _ck) in enumerate(samples):
        if any(a <= t < b for a, b in inj):
            continue
        evaluated += 1
        j = i
        while j < len(samples) and not all(
                samples[j][2].get(u, 0) >= m for u, m in smax.items()):
            j += 1
        if j < len(samples):
            latencies.append(samples[j][0] - t)
        elif end - t >= LATENCY_MAX_SEC:
            fails.append(f"t={t} not captured within {LATENCY_MAX_SEC}s")
        else:
            censored += 1
    over = [l for l in latencies if l > LATENCY_MAX_SEC]
    if over:
        fails.append(f"{len(over)} samples exceeded {LATENCY_MAX_SEC}s (max {max(over)}s)")
    if evaluated == 0:
        fails.append("no evaluable lag sample outside fault windows")
    detail = (f"{len(latencies)} evaluated, max={max(latencies) if latencies else 0}s "
              f"bound={LATENCY_MAX_SEC}s, {censored} censored near end")
    check("source_latency_bounded", not fails, ";".join(fails[:4]) or detail)


def verify_load_rotate():
    try:
        with open(os.path.join(WORK, "load.log")) as fh:
            log = fh.read()
    except OSError:
        log = ""
    matches = re.findall(r"^\[load\] done committed=(\d+) failed=(\d+) elapsed=(\d+)s avg=(\d+) tps$",
                         log, re.MULTILINE)
    if len(matches) == 1:
        committed, failed, elapsed, _ = map(int, matches[0])
        rate = committed / elapsed if elapsed else 0
        check("tps", elapsed > 0 and rate >= TPS_MIN,
              f"{committed} committed, {failed} failed in {elapsed}s = {rate:.1f} tps need>={TPS_MIN}")
        try:
            start, end = read_run_window()
            duration_ok = elapsed >= MIN_DURATION_SEC and elapsed <= end - start + 5
            detail = f"load={elapsed}s planned={end - start}s need>={MIN_DURATION_SEC}s"
        except (OSError, ValueError) as err:
            duration_ok, detail = False, str(err)
        check("duration", duration_ok, detail)
    else:
        check("tps", False, "load.log missing summary")
        check("duration", False, "load.log missing or ambiguous summary")
    try:
        start, end = read_run_window()
        with open(os.path.join(WORK, "rotations.tsv")) as fh:
            lines = [line.rstrip("\n") for line in fh]
        if not all(line.isdigit() for line in lines):
            raise ValueError("malformed rotation sample")
        rots = [int(line) for line in lines]
        if (len(rots) < MIN_ROT or any(a >= b for a, b in zip(rots, rots[1:]))
                or not all(start <= t <= end for t in rots)):
            raise ValueError("incomplete or unordered rotation evidence")
        gaps = [rots[0] - start, end - rots[-1]]
        gaps.extend(b - a for a, b in zip(rots, rots[1:]))
        max_gap = max(gaps)
        check("rotation", max_gap <= ROTATE_MAX,
              f"{len(rots)} rotations max gap {max_gap}s (limit {ROTATE_MAX}s)")
    except (OSError, ValueError) as err:
        check("rotation", False, str(err))


def verify_acceptance_scope():
    if PROFILE != "h1":
        return
    gaps = []
    if TPS_MIN < 500 or MIN_DURATION_SEC < 86400:
        gaps.append("load thresholds below H1")
    if (MIN_SNAPSHOTS < 10 or HEALTHY_MIN < 0.999 or ROTATE_MAX > 300 or GROWTH_MAX > 1.5
            or LATENCY_MAX_SEC > 300 or DISK_SLACK_BYTES > 8 << 30):
        gaps.append("verdict thresholds below H1")
    check("h1_policy", not gaps, "; ".join(gaps) or "H1 thresholds enabled")


def verify_topology():
    try:
        with open(os.path.join(WORK, "topology.json")) as fh:
            topology = json.load(fh)
        expected = {"prefix": PREFIX, "project": os.environ.get("COMPOSE_PROJECT_NAME", f"binlog-{PREFIX}"),
                    "s3_http": S3_HTTP}
        if topology != expected:
            raise ValueError("topology does not match the recorded run")
        with open(os.path.join(WORK, "restore-container.id")) as fh:
            restore_id = fh.read().strip().lower()
        if not re.fullmatch(r"[0-9a-f]{64}", restore_id):
            raise ValueError("invalid recorded restore container ID")
        result = subprocess.run(["docker", "inspect", "-f", "{{.Id}}", f"{PREFIX}-restore"],
                                capture_output=True, text=True)
        if result.returncode or result.stdout.strip().lower() != restore_id:
            raise ValueError("restore container does not match recorded run")
    except (OSError, ValueError, TypeError) as err:
        check("topology_identity", False, str(err))
        return False
    check("topology_identity", True, "recorded topology and restore container match")
    return True


def main():
    check("profile", PROFILE in ("h1", "smoke"), f"profile={PROFILE}")
    if verify_topology():
        base = os.path.join(WORK, "baseline/gtid.txt")
        check("baseline_present", os.path.exists(base) and os.path.getsize(base) > 10, "")
        ordered, explained = verify_gtid_chain()
        verify_replays(ordered, explained)
        verify_injections()
        verify_health()
        verify_resources()
        verify_disk_growth()
        verify_source_latency()
        verify_load_rotate()
        verify_acceptance_scope()
    passed = all(c["ok"] for c in checks)
    verdict = {"generated_at": int(time.time()), "profile": PROFILE,
               "h1_eligible": PROFILE == "h1" and passed, "checks": checks, "ok": passed}
    try:
        fh = open(os.path.join(WORK, "verdict.json"), "x")
    except FileExistsError:
        fh = tempfile.NamedTemporaryFile(mode="w", prefix="verdict-", suffix=".json",
                                         dir=WORK, delete=False)
    with fh:
        json.dump(verdict, fh, indent=2)
    print("\n=== SOAK VERDICT ===")
    for c in checks:
        print(f"[{'PASS' if c['ok'] else 'FAIL'}] {c['name']}: {c['detail']}")
    print("verdict:", "PASS" if verdict["ok"] else "FAIL")
    print("verdict file:", fh.name)
    if PROFILE == "smoke":
        print("H1: NOT ASSESSED (smoke profile)")
    sys.exit(0 if verdict["ok"] else 1)


if __name__ == "__main__":
    main()
