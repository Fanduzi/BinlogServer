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
#       ck0029 — replay selects files by GTID contribution, not dir-owner:
#       a source's executed set holds peer-uuid transactions whose only copy
#       may live in the peer's files (owner-filtered replay starved the
#       inserts a delete needed — h1run21 A:3809691 → 1032). Per-file emit =
#       runs ∩ target ∖ got dedups native+relay copies; got is tracked in
#       Python because --disable-log-bin replay leaves no reliable
#       GTID_EXECUTED on the restore. ck0030 — the parse cache is keyed by
#       path+size+mtime_ns: in-place worker files grow and a path-only key
#       kept a changed file's first parse.
# note: if this file changes, update this header and scripts/soak/README.md.
import concurrent.futures
import glob
import hashlib
import json
import math
import os
import re
import secrets
import shlex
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
# The recovery SLO is 120s. h1_policy must reject any relaxed value: a run that
# judges 300s "bounded" would green a gate the SLO fails.
LATENCY_SLO_SEC = 120
DISK_SLACK_BYTES = int(os.environ.get("SOAK_DISK_SLACK_BYTES", str(4 << 30)))
DISK_PEAK_SLACK_BYTES = int(os.environ.get("SOAK_DISK_PEAK_SLACK", str(4 << 30)))
LAG_SAMPLE_COVERAGE = 0.8
CAPS = {"goroutines": 10000, "rss_bytes": 8 << 30, "fds": 65536}
RESOURCE_NODES = ("cp", "w1", "w2")
RESOURCE_SAMPLE_INTERVAL_SEC = 10
RESOURCE_SAMPLE_COVERAGE = 0.8
RESOURCE_MIN_SAMPLES = 20
RESOURCE_EDGE_TOLERANCE_SEC = 30
# Source-archive event comparison: SOAK_SOURCE_ARCHIVE_DIR points at a
# directory of pre-purge source binlogs (<dir>/<src>/**/mysql-bin.*) archived
# by the harness before MySQL could expire them. SOAK_ARCHIVE_COVERAGE sets
# the minimum fraction of captured GTIDs the archive must cover (0 = report
# only; a run archiving continuously should use ~1.0). SOAK_REPLAY_POINTS
# demotes PITR replay to an evenly-spaced sample (0 = every point).
ARCHIVE_DIR = os.environ.get("SOAK_SOURCE_ARCHIVE_DIR", "")
ARCHIVE_COVERAGE = float(os.environ.get("SOAK_ARCHIVE_COVERAGE", "0"))
REPLAY_POINTS = int(os.environ.get("SOAK_REPLAY_POINTS", "0"))
COMPARE_WORKERS = int(os.environ.get("SOAK_COMPARE_WORKERS", "8"))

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


def gtid_covers(have, want):
    """True when every interval in want is inside have. Comparing per-uuid
    maxima instead reports a covering set while a hole below the maximum is
    still missing, which is exactly the case latency must catch."""
    return all(all(have.get(u, Intervals()).covers_range(lo, hi)
                   for lo, hi in iv.ranges)
               for u, iv in want.items())


def run_intersect(lo, hi, target_iv):
    """The part of [lo,hi] that falls inside target_iv's ranges."""
    out = Intervals()
    for s, e in target_iv.ranges:
        a, b = max(lo, s), min(hi, e)
        if a <= b:
            out.add_range(a, b)
    return out


def emit_gtids(runs, target, got):
    """uuid -> Intervals a file can still deliver for target:
    its parsed GTID runs ∩ target − already-emitted got."""
    out = {}
    for u, lo, hi in runs or []:
        want = target.get(u)
        if want is None:
            continue
        emit = run_intersect(lo, hi, want) - got.get(u, Intervals())
        if emit:
            # mutual replication interleaves uuids, so one uuid recurs as
            # several runs in a file: accumulate, never overwrite (r9 dropped
            # B:6792-32638 of a B,A,B file and 1032'd on the deletes after it)
            out.setdefault(u, Intervals())
            out[u] |= emit
    return out


def gtids_raw(interval_map):
    """{uuid: Intervals} -> the 'uuid:lo-hi:lo,...' string --include-gtids takes."""
    parts = []
    for u, iv in interval_map.items():
        if iv.ranges:
            parts.append(u + "".join(f":{lo}" if lo == hi else f":{lo}-{hi}"
                                     for lo, hi in iv.ranges))
    return ",".join(parts)


def file_contributes(evs, union):
    """Can this file deliver anything in the union target? Parsed runs say so
    directly; an unparsed file cannot be proven useless and stays."""
    runs = getattr(evs, "runs", None)
    if runs is None:
        return True
    for u, lo, hi in runs:
        want = union.get(u)
        if want is None:
            continue
        for s, e in want.ranges:
            if lo <= e and s <= hi:
                return True
    return False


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


# Sources that already live on host-mounted volumes do not need a second copy:
# the a40 verdict died at ENOSPC re-copying 240G that was already host-resident.
# When the env points at a host dir, files are read in place and the directory
# is mounted into the mysqlbinlog containers at its own path (see mount_args()).
INPLACE = []  # host roots mounted into tool containers at their own path
S3_NAMES = {}  # store blob path -> original object-key basename (binlog name)
S3_KEYS = {}   # store blob path -> original object key (uuid is a dir part)
PLAIN_NAMES = {}  # basename -> set of owner uuids (plain-named worker segments borrow it)


def store_blobs(store_root):
    """object key -> binaryData path inside an s3mock store directory."""
    blobs = {}
    bdir = os.path.join(store_root, MINIO_BUCKET)
    try:
        entries = os.listdir(bdir)
    except OSError:
        return blobs
    for oid in entries:
        blob = os.path.join(bdir, oid, "binaryData")
        meta = os.path.join(bdir, oid, "objectMetadata.json")
        try:
            with open(meta) as fh:
                key = json.load(fh)["key"]
        except (OSError, ValueError, KeyError):
            continue
        if os.path.isfile(blob) and not os.path.islink(blob):
            blobs[key] = blob
    return blobs


def collect_files():
    bindir = os.path.join(WORK, "binlog")
    os.makedirs(bindir, exist_ok=True)
    dst = tempfile.mkdtemp(prefix="collection-", dir=bindir)
    errors = []
    s3paths = set()
    s3names = {}
    failed = set()
    files = []
    # objects: <prefix>/<cluster>/<uuid>/<file>
    keys = s3_keys()
    if keys is None:
        errors.append("cannot list objects")
    store = store_blobs(os.environ["SOAK_S3MOCK_DATA_DIR"]) if os.environ.get("SOAK_S3MOCK_DATA_DIR") else None
    if store is not None:
        INPLACE.append(os.environ["SOAK_S3MOCK_DATA_DIR"])
    for key in keys or []:
        if (not re.fullmatch(r"[A-Za-z0-9._~/-]+", key)
                or any(part in ("", ".", "..") for part in key.split("/"))):
            errors.append(f"unsafe object key: {key}")
            continue
        owner = next((u for u in source_uuids() if u and u in key.split("/")),
                     None)
        if owner:
            PLAIN_NAMES.setdefault(os.path.basename(key), set()).add(owner)
        if store is not None:
            if not re.search(r"bin\.\d", os.path.basename(key)):
                continue
            blob = store.get(key)
            if blob is None:
                errors.append(f"object missing from store: {key}")
                continue
            s3paths.add(blob)
            s3names[blob] = os.path.basename(key)
            S3_NAMES[blob] = os.path.basename(key)
            S3_KEYS[blob] = key
            files.append(blob)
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
    for tag, w in (("W1", f"{PREFIX}-w1"), ("W2", f"{PREFIX}-w2")):
        wdir = os.environ.get(f"SOAK_{tag}_DATA_DIR")
        if wdir and os.path.isdir(wdir):
            INPLACE.append(wdir)
            for root, directories, names in os.walk(wdir):
                for name in directories:
                    if os.path.islink(os.path.join(root, name)):
                        errors.append(f"symlink in binlog evidence: {os.path.join(root, name)}")
                for n in names:
                    if not re.search(r"bin\.\d", n):
                        continue
                    p = os.path.join(root, n)
                    if os.path.islink(p):
                        errors.append(f"symlink in binlog evidence: {p}")
                        continue
                    try:
                        if os.path.getsize(p) > 4:
                            files.append(p)
                    except OSError as err:
                        errors.append(f"cannot inspect evidence: {err}")
            continue
        wdst = os.path.join(dst, "workers", w)
        os.makedirs(wdst, exist_ok=True)
        try:
            result = subprocess.run(["docker", "cp", f"{w}:/data/.", wdst],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            if result.returncode:
                errors.append(f"cannot copy {w} data")
        except OSError as err:
            errors.append(f"cannot copy {w} data: {err}")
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
            s3bases[s3names.get(f, os.path.basename(f))].append(f)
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


def mount_list():
    """BINDIR rides /replay; in-place host roots ride their own paths."""
    mounts = ["-v", f"{BINDIR}:/replay:ro"]
    for root in INPLACE:
        mounts += ["-v", f"{root}:{root}:ro"]
    return mounts


def mount_args():
    return " ".join(f"'{m}'" if not m.startswith("-") else m for m in mount_list())


def rpath(host_path):
    """host $WORK/binlog is mounted read-only at /replay in the tools run;
    in-place sources are mounted at their own host path, so they pass through."""
    host_path = os.path.abspath(host_path)
    if host_path.startswith(BINDIR + os.sep):
        return "/replay/" + os.path.relpath(host_path, BINDIR)
    return host_path


def mysqlbinlog(args):
    return ("docker run --rm --pull=never --network=none --label %s %s --entrypoint mysqlbinlog %s %s"
            % (VERDICT_LABEL, mount_args(), BINLOG_IMAGE, args))


def file_name(path):
    """The binlog name a path was collected under: s3 store blobs are named
    binaryData on disk, so ordering must resolve the object key's basename."""
    return S3_NAMES.get(path, os.path.basename(path))


def file_key(path):
    """Fallback order for GTID-less files: dir then numeric suffix."""
    base = re.sub(r"\.(open|sealed)\.e\d+$", "", file_name(path))
    m = re.search(r"(\d+)$", base)
    return (os.path.dirname(path), int(m.group(1)) if m else 0, base)


def chain_order(per_file):
    """Order by each file's LAST event time. First-event order is wrong for a
    post-switch source: the new server's own files open with old own-uuid txns
    (setup era) followed by new writes, so a first timestamp can precede files
    that must be applied earlier (e.g. the CREATE before its INSERTs). The last
    event is monotone with capture order across a switch. Equal timestamps are
    broken by sequence number, not directory: a same-second INSERT in one
    worker's file can depend on a row written by the other's same-numbered
    rotation, and sorting by directory applied the dependent file first
    (a31 replay 'Can't find record')."""
    def key(fe):
        f, evs, ts = fe
        # Same-ts same-seq pairs are duplicate captures of one source file
        # (a40: a partial worker segment vs the sealed object): the copy that
        # starts earlier covers more predecessors and must replay first.
        first = evs.runs[0][1] if evs.runs else 0
        return (ts or "999999", file_seq(f), first, file_key(f))
    return sorted(per_file, key=key)


def file_seq(path):
    """The rotation sequence in a binlog basename, else 0 so non-binlog names
    keep the timestamp order only."""
    m = re.search(r"\.(\d+)(\.(open|sealed)\.e\d+)?$", file_name(path))
    return int(m.group(1)) if m else 0


def file_gtids(path):
    """GTID_NEXT events in one file, in event order, plus the last event's
    timestamp for cross-uuid chain ordering and the file's Previous-GTIDs
    header claim (same span rules as file_prev_gtids)."""
    out = GtidEvents()
    prev = defaultdict(Intervals)
    ts = ""
    prev_left = 0
    args = ["docker", "run", "--rm", "--pull=never", "--network=none", "--label", VERDICT_LABEL] + mount_list() + [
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
                            ts = m.group(1) + "".join(g.zfill(2) for g in m.groups()[1:])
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


# ---------- source-archive event-level comparison ----------
# The PITR replay oracle rebuilt cross-source state by file-timestamp order,
# which is causally unsafe (ck0030: a delete replays while its insert sat in a
# differently-ordered file). The authoritative check instead compares the
# captured stream against the source's own pre-purge archive TRANSACTION BY
# TRANSACTION: decode both to row images, canonicalize, and digest each GTID's
# payload. Ordering never enters — a transaction either matches or it does not.
#
# Framing noise a faithful copy legitimately rewrites is stripped: byte
# offsets, server ids, Xids, session-env blocks, commit-timestamp markers,
# isolation/version trailers, decoder-added ROLLBACK/DELIMITER lines. Left in:
# GTID_NEXT, SET TIMESTAMP, BEGIN/COMMIT, statements and row images.
GTID_NEXT_RE = re.compile(r"GTID_NEXT=\s*'([0-9a-fA-F-]+):(\d+)'")
CANON_RES = tuple(re.compile(p) for p in (
    r"^# at \d+",                     # byte-offset comments
    r"^#[0-9]{6} \d",                 # '#YYMMDD h:m:s server id … end_log_pos'
    r"^#(?!##).*\bserver id\b",       # residual server-id HEADER comments only:
    # row images print as '###   @2=...' and may contain that text as data,
    # so excluding ### keeps payload bytes in the digest.
    r"^#.*commit_timestamp",          # original/immediate commit stamps
    r"^Xid\b",                        # per-server xid counter
    r"^use `",                        # db-context echo; mysqlbinlog emits it by
    # in-file context, so a mid-stream copy prints `use` where the full file
    # suppresses it. The schema stays visible on qualified statements.
    r"^SET @@session",                # session env block (relays rewrite it)
    r"^/\*!\\C ",                     # charset env marker
    r"^/\*!(5\d{4}|80001|80011|80014)\b",  # decoder/relay trailers: 50003
    # COMPLETION_TYPE, 50530 PSEUDO_SLAVE_MODE, 50718 isolation, plus
    # commit-ts and server-version markers
    r"^# End of log file",            # decoder trailer at physical EOF
    r"^DELIMITER",                    # client framing
    # Decoder-added framing only. Unanchored, this matched a DDL comment such
    # as COMMENT='added by mysqlbinlog' and dropped the whole statement, so
    # CREATE TABLE with id INT and with id BIGINT digested identically.
    r"^(?:ROLLBACK|DELIMITER)[^;]*added by mysqlbinlog",
    # mysqlbinlog closes a captured file with 'SET @@SESSION.GTID_NEXT=
    # 'AUTOMATIC' /* added by mysqlbinlog */'. The same transaction sits
    # mid-file in the source archive, so keeping this line made every
    # file-tail transaction mismatch.
    r"^SET @@SESSION\.GTID_NEXT= 'AUTOMATIC'",
))

USE_RE = re.compile(r"^use `([^`]+)`")
# Unqualified table references need the session's default database to mean
# anything: CREATE TABLE t under db1 and under db2 are different statements.
TABLE_STMT_RE = re.compile(
    r"\b(?:CREATE|ALTER|DROP|TRUNCATE|RENAME)\s+TABLE\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?"
    r"`?([A-Za-z0-9_$]+)", re.IGNORECASE)
DML_STMT_RE = re.compile(
    r"\b(?:INSERT\s+INTO|REPLACE\s+INTO|UPDATE|DELETE\s+FROM)\s+`?([A-Za-z0-9_$]+)",
    re.IGNORECASE)


INDEX_ON_RE = re.compile(r"\bON\s+`?([A-Za-z0-9_$]+)", re.IGNORECASE)
RENAME_TO_RE = re.compile(r"\bTO\s+`?([A-Za-z0-9_$]+)", re.IGNORECASE)
MULTI_TABLE_RE = re.compile(r"\b(?:DROP|RENAME)\s+TABLE\s+(.*)$", re.IGNORECASE)
IDENT_RE = re.compile(r"`?([A-Za-z0-9_$]+)")
# DROP TABLE IF EXISTS a, b: the guard belongs to the statement, not to the
# name, so it must come off before the first item is read as a table.
IF_PREFIX_RE = re.compile(r"^(?:IF\s+(?:NOT\s+)?EXISTS\s+)+", re.IGNORECASE)
# CREATE TABLE x LIKE template copies a table, so the template is a second
# reference and an unqualified one resolves through the default schema.
LIKE_RE = re.compile(r"\bLIKE\s+`?([A-Za-z0-9_$]+)", re.IGNORECASE)
LITERAL_RE = re.compile(r"'(?:[^'\\]|\\.)*'|\"(?:[^\"\\]|\\.)*\"")


def strip_literals(line):
    """Drop string-literal bodies so text inside COMMENT='…' is never read as
    a table reference."""
    return LITERAL_RE.sub("''", line)


def _unqualified_at(line, end):
    rest = line[end:]
    if rest.startswith("`"):
        rest = rest[1:]
    return not rest.startswith(".")


def unqualified_table(line):
    """True when any table the statement touches lacks a schema qualifier.

    Every reference counts, not just the first: RENAME TABLE moves a named
    table to an unqualified target, and CREATE INDEX creates its index on the
    table after ON, so both depend on the session default database."""
    line = strip_literals(line)
    multi = MULTI_TABLE_RE.search(line)
    if multi:
        # DROP TABLE a, b and RENAME TABLE a TO x, b TO y touch every item;
        # both pairs' effect depends on the default schema.
        for item in multi.group(1).split(","):
            item = IF_PREFIX_RE.sub("", item.strip().rstrip(";"))
            m = IDENT_RE.match(item)
            if m and _unqualified_at(item, m.end()):
                return True
    checks = [(TABLE_STMT_RE, True), (DML_STMT_RE, False), (INDEX_ON_RE, False),
              (LIKE_RE, False)]
    for rx, is_rename in checks:
        for m in rx.finditer(line):
            if _unqualified_at(line, m.end()):
                return True
            if is_rename:
                for to in RENAME_TO_RE.finditer(line, m.end()):
                    if _unqualified_at(line, to.end()):
                        return True
    return False


def canonical_line(line):
    """None when the line is framing noise a faithful copy may rewrite.
    Row images ('###   @2=...') are payload and never filtered: a value whose
    text happens to contain 'server id', 'commit_timestamp' or the decoder's
    own phrasing would otherwise digest identically to a different value."""
    if line.startswith("###"):
        return line
    return None if any(rx.search(line) for rx in CANON_RES) else line


def txn_digests(lines, conflicts=None):
    """{uuid: {gno: digest}} of canonical transaction payloads in a decoded
    mysqlbinlog -v stream. The digest covers GTID_NEXT through the next
    GTID boundary, minus framing noise.

    conflicts, when a list is passed, receives 'uuid:gno' for every GTID that
    appears twice in this stream with different payloads. Returning only the
    last digest would silently accept a corrupted copy."""
    out = defaultdict(dict)
    uuid = gno = None
    h = None
    db = ""
    db_marked = False
    for line in lines:
        m = GTID_NEXT_RE.search(line)
        if m:
            if h is not None:
                digest = h.digest()[:16]
                if uuid in out and gno in out[uuid] and out[uuid][gno] != digest:
                    if conflicts is not None:
                        conflicts.append(f"{uuid}:{gno}")
                out[uuid][gno] = digest
            uuid, gno = m.group(1).lower(), int(m.group(2))
            h = hashlib.sha256()
            db_marked = False
        use = USE_RE.match(line)
        if use:
            db = use.group(1)
        if h is None:
            continue
        keep = canonical_line(line)
        if keep is not None:
            # Only statements that rely on the default schema carry it, so a
            # mid-stream copy that echoes `use` where the origin does not
            # still matches for fully qualified statements (a41).
            if not db_marked and db and unqualified_table(keep):
                h.update(f"DB:{db}".encode() + b"\x00")
                db_marked = True
            h.update(keep.encode("utf-8", "replace") + b"\x00")
    if h is not None:
        digest = h.digest()[:16]
        if uuid in out and gno in out[uuid] and out[uuid][gno] != digest:
            if conflicts is not None:
                conflicts.append(f"{uuid}:{gno}")
        out[uuid][gno] = digest
    return out


def event_digest_args(path):
    """docker argv decoding one binlog to row-image text. Source archives are
    stored gzipped (run-soak.sh archive loop); mysqlbinlog cannot read gzip,
    so .gz files decode through `zcat | mysqlbinlog -` inside the tool image
    (stdin verified against percona 8.0.46)."""
    inner = rpath(path)
    if path.endswith(".gz"):
        return ["docker", "run", "--rm", "--pull=never", "--network=none",
                "--label", VERDICT_LABEL] + mount_list() + [
                "--entrypoint", "sh", BINLOG_IMAGE, "-c",
                "zcat %s | mysqlbinlog -v --base64-output=DECODE-ROWS -"
                % shlex.quote(inner)]
    return ["docker", "run", "--rm", "--pull=never", "--network=none",
            "--label", VERDICT_LABEL] + mount_list() + [
            "--entrypoint", "mysqlbinlog", BINLOG_IMAGE,
            "-v", "--base64-output=DECODE-ROWS", inner]


def file_event_digests(path, conflicts=None):
    """txn_digests for one binlog file, decoded to row-image text.

    conflicts receives GTIDs this file carries more than once with different
    payloads: the gate must not keep the last copy and call it consistent."""
    args = event_digest_args(path)
    try:
        with tempfile.TemporaryFile() as stderr:
            with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=stderr, text=True) as process:
                out = txn_digests(process.stdout, conflicts)
                code = process.wait()
            if code:
                stderr.seek(0)
                detail = stderr.read(1024).decode("utf-8", errors="replace").strip()
                raise ValueError(f"{os.path.basename(path)}: mysqlbinlog exited {code}: {detail}")
    except OSError as err:
        raise ValueError(f"{os.path.basename(path)}: cannot run mysqlbinlog: {err}") from err
    return out


def digest_file_set(paths):
    """Merge per-file txn digests; same GTID appearing in several files (a
    relayed copy, an open+sealed pair) must digest identically."""
    merged = defaultdict(dict)
    errors = []
    divergent = []
    def digest_one(p):
        found = []
        out = file_event_digests(p, found)
        return out, [f"{os.path.basename(p)}:{c}" for c in found]
    with concurrent.futures.ThreadPoolExecutor(max_workers=COMPARE_WORKERS) as pool:
        futs = {pool.submit(digest_one, p): p for p in paths}
        for fut in concurrent.futures.as_completed(futs):
            path = futs[fut]
            try:
                per, intra = fut.result()
                divergent += intra
            except ValueError as err:
                errors.append(str(err))
                continue
            for u, gmap in per.items():
                tgt = merged[u]
                for g, d in gmap.items():
                    old = tgt.setdefault(g, d)
                    if old != d:
                        divergent.append(f"{u}:{g} {os.path.basename(path)}")
    return merged, errors, divergent


def archive_files():
    """{subdir: [paths]} of source binlogs under SOAK_SOURCE_ARCHIVE_DIR.
    Each first-level directory is one source's stream — mutual replication
    with replica_exec_mode=IDEMPOTENT lets one GTID carry different payloads
    in the two streams (a replayed INSERT rewrites to UPDATE on a duplicate),
    so streams are digested and compared separately, never merged."""
    out = {}
    for name in sorted(os.listdir(ARCHIVE_DIR)):
        d = os.path.join(ARCHIVE_DIR, name)
        if not os.path.isdir(d):
            continue
        paths = sorted(
            os.path.join(root, n)
            for root, _, names in os.walk(d)
            for n in names if re.fullmatch(r"(?:.*[-~])?mysql-bin\.\d+(?:\.gz)?", n))
        if paths:
            out[name] = paths
    return out


def owner_stream(path):
    """The archive subdir naming the source stream a captured file was read
    from: 'src-a'/'src-b' mapped from the object-key/dir owner uuid."""
    owner = file_source(path)
    for name, u in zip(("src-a", "src-b"), source_uuids()):
        if u and owner == u:
            return name
    return None


def verify_source_compare(ordered, explained):
    """Compare each captured stream against the archive of the SAME source
    stream, transaction by transaction. A captured GTID must digest-match
    its source's archived copy; archive GTIDs absent from every captured
    stream are a loss modulo the explained set; a GTID whose source-side
    copy was purged before archiving is unverifiable, not a failure.
    Same-GTID digest disagreement WITHIN one stream's files is evidence
    inconsistency and fails."""
    if PROFILE == "smoke":
        return
    if not ARCHIVE_DIR or not os.path.isdir(ARCHIVE_DIR):
        check("source_event_compare", False,
              "SOAK_SOURCE_ARCHIVE_DIR absent — no pre-purge source archive to compare")
        return
    arch_sets = archive_files()
    if not arch_sets:
        check("source_event_compare", False, f"no mysql-bin.* under {ARCHIVE_DIR}")
        return
    INPLACE.append(os.path.abspath(ARCHIVE_DIR))
    errors = []
    divergent = []
    arch = {}
    for name, paths in arch_sets.items():
        arch[name], errs, divs = digest_file_set(paths)
        errors += [f"archive:{e}" for e in errs]
        divergent += [f"archive:{d}" for d in divs]
    groups = defaultdict(list)
    for f, _, _ in ordered:
        stream = owner_stream(f)
        if stream is None:
            errors.append(f"unattributed captured file: {file_name(f)}")
        else:
            groups[stream].append(f)
    cap = {}
    for name, paths in groups.items():
        cap[name], errs, divs = digest_file_set(paths)
        errors += [f"capture:{e}" for e in errs]
        divergent += [f"capture:{d}" for d in divs]
    cap_any = defaultdict(dict)
    for cmap in cap.values():
        for u, gmap in cmap.items():
            cap_any[u].update(gmap)
    # Union the streams per uuid. A dict comprehension over streams kept only
    # the last stream's transactions, so a GTID archived solely in the peer's
    # copy was never required to appear in any captured stream.
    arch_any = defaultdict(dict)
    for cmap in arch.values():
        for u, gmap in cmap.items():
            arch_any[u].update(gmap)
    missing = []
    for u, gmap in arch_any.items():
        unexplained = (explained or {}).get(u, Intervals())
        for g in gmap:
            if g not in cap_any.get(u, {}) and g not in unexplained:
                missing.append(f"{u}:{g}")
    mismatch = []
    matched = 0
    cap_total = 0
    for name, cmap in cap.items():
        amap = arch.get(name, {})
        for u, gmap in cmap.items():
            for g, d in gmap.items():
                cap_total += 1
                ad = amap.get(u, {}).get(g)
                if ad is None:
                    continue
                matched += 1
                if ad != d:
                    mismatch.append(f"{name}:{u}:{g}")
    coverage = matched / cap_total if cap_total else 0.0
    ok = (not errors and not divergent and not mismatch and not missing
          and coverage >= ARCHIVE_COVERAGE)
    detail = (f"matched={matched}/{cap_total} coverage={coverage:.3f} "
              f"unverifiable={cap_total - matched} "
              f"missing={missing[:3]}{'…' if len(missing) > 3 else ''} "
              f"mismatch={mismatch[:3]}{'…' if len(mismatch) > 3 else ''} "
              f"divergent={divergent[:3]}{'…' if len(divergent) > 3 else ''} "
              f"errors={errors[:2]}{'…' if len(errors) > 2 else ''}")
    check("source_event_compare", ok, detail)


def explained_missing(per_file, committed, prevs=None):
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
        for u, s in ((prevs or {}).get(first) or file_prev_gtids(first)).items():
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
        lo_bound = ((prevs or {}).get(next_f) or file_prev_gtids(next_f)) if next_f else defaultdict(Intervals)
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
    # per-file parse cache: keeps a verdict re-run from re-decoding ~2h of
    # binlog. An entry is reused only while the file's size and mtime still
    # match: worker files are read in place (an open tail keeps growing) and
    # a changed file must be re-decoded, never vouched for by an old parse.
    # Only successful parses are stored; errors always retry.
    cache_path = os.path.join(WORK, "logs", "file-parse.json")
    try:
        with open(cache_path) as fh:
            cached = json.load(fh)
    except (OSError, ValueError):
        cached = {}
    for f in files:
        try:
            st = os.stat(f)
            stamp = [st.st_size, st.st_mtime_ns]
        except OSError:
            stamp = None
        ent = cached.get(f)
        if ent is not None and stamp is not None and ent.get("stamp") == stamp:
            evs = GtidEvents()
            evs.runs = [tuple(r) for r in ent["runs"]]
            ts = ent["ts"]
            prev = defaultdict(Intervals)
            for u, ivs in ent["prev"].items():
                iv = Intervals()
                iv.ranges = [tuple(x) for x in ivs]
                prev[u] = iv
        else:
            try:
                evs, ts, prev = file_gtids(f)
            except ValueError as err:
                parse_errors.append(str(err))
                continue
            if stamp is not None:
                cached[f] = {"runs": [list(r) for r in evs.runs], "ts": ts,
                             "prev": {u: iv.ranges for u, iv in prev.items()},
                             "stamp": stamp}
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
    try:
        os.makedirs(os.path.dirname(cache_path), exist_ok=True)
        with open(cache_path, "w") as fh:
            json.dump(cached, fh)
    except OSError:
        pass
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
    explained = explained_missing(per_file, committed, prevs)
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
    decoder = ["docker", "run", "--rm", "--pull=never", "--network=none", "--label", VERDICT_LABEL] + mount_list() + [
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


def source_uuids():
    """(uuid_a, uuid_b) from the recorded baseline — '' when unreadable."""
    uuids = []
    for name in ("source-a-uuid.txt", "source-b-uuid.txt"):
        try:
            with open(os.path.join(WORK, "baseline", name)) as fh:
                uuids.append(fh.read().strip().lower())
        except OSError:
            uuids.append("")
    return tuple(uuids)


def file_source(path):
    """The source that produced this file. Object keys are
    <prefix>/<cluster>/<uuid>/<file> — the uuid is a key *component* (some
    objects keep plain `mysql-bin.NNNNNN` basenames), and worker segments
    carry the uuid as a basename prefix."""
    key = S3_KEYS.get(path)
    if key is not None:
        for u in source_uuids():
            if u and u in key.split("/"):
                return u
        return None  # a recorded object key lacking an owner uuid is broken
    name = file_name(path)
    for u in source_uuids():
        if u and (name.startswith(u + ".") or name.startswith(u + "~")):
            return u
    for u in source_uuids():  # collection copies keep the key as a path
        if u and u in path.split("/"):
            return u
    owners = PLAIN_NAMES.get(name)  # plain-named worker segment: borrow the
    if owners and len(owners) == 1:  # same-named object's recorded owner dir
        return next(iter(owners))
    return None


def snapshot_source(label):
    """The source whose table the snapshot checksummed. Preferred evidence is
    the recorded source.txt written at snapshot time; older evidence falls
    back to the checkpoint file name's uuid prefix, then to a checkpoint
    gtid_set that covers exactly one source uuid (a task reading a single
    source can only carry that source's transactions). Under mutual
    replication a multi-uuid checkpoint is genuinely ambiguous — the two
    executed sets mirror each other — so it stays unattributed."""
    snap_dir = os.path.join(WORK, "snapshots", label)
    try:
        with open(os.path.join(snap_dir, "source.txt")) as fh:
            sc = fh.read().strip()
        if sc == "src-a":
            return source_uuids()[0] or None
        if sc == "src-b":
            return source_uuids()[1] or None
    except OSError:
        pass
    try:
        with open(os.path.join(snap_dir, "checkpoint.json")) as fh:
            ck = json.load(fh)
    except (OSError, ValueError):
        return None
    name = re.sub(r"\.(open|sealed)\.e\d+$", "", ck.get("file", "") or "")
    for u in source_uuids():
        if u and (name.startswith(u + ".") or name.startswith(u + "~")):
            return u
    try:
        ck_gtids = gtid_set(ck.get("gtid_set", "") or "")
        owners = [u for u in source_uuids() if u and ck_gtids.get(u)]
        return owners[0] if len(owners) == 1 else None
    except ValueError:
        return None


def replay_setup(source=""):
    """Reset the restore instance once and return its executed GTID set.
    Snapshot GTID sets are monotone (executed only grows), so one baseline
    serves every point: each replays with its own --include-gtids target and
    the server skips already-executed transactions, leaving exactly that
    point's committed state. `source` seeds that source's recorded baseline
    GTID_PURGED so its pre-join history stays explained."""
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
    # baseline.sql carries source-a's purge; a source-b replay needs its own
    # recorded initial set so its pre-join GTIDs stay explained.
    uuid_a, uuid_b = source_uuids()
    if source and source == uuid_b:
        try:
            with open(os.path.join(WORK, "baseline/source-b-gtid.txt")) as fh:
                init_b = re.sub(r"\\n|\s+", "", fh.read())
        except OSError:
            return None, "source-b baseline GTIDs unreadable"
        seed = sh(f"docker exec {PREFIX}-restore mysql -uroot -proot "
                  f"-e 'RESET MASTER; SET @@GLOBAL.GTID_PURGED=\"{init_b}\";'")
        if seed.returncode:
            return None, "source-b baseline seed failed"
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
    return gtid_set(initial_gtids), None


def replay_point(files_ordered, target_gtids, label, explained=None, got=None, source=""):
    """Replay files until the emitted GTID set covers target_gtids; returns
    checksum. Each file decodes with --include-gtids = its own runs ∩ target
    − already-emitted got, so a transaction reaching the restore through a
    second (relayed) copy never re-applies. got=None resets the restore
    first; a carried got continues cumulative replay onto the next point."""
    if got is None:
        got, err = replay_setup(source)
        if err:
            return None, err
    applied = 0
    skipped = 0
    errs = []
    log_root = os.path.join(WORK, "logs")
    os.makedirs(log_root, exist_ok=True)
    replay_logs = tempfile.mkdtemp(prefix=f"replay-{label}-", dir=log_root)
    with open(os.path.join(replay_logs, "order.tsv"), "x") as om:
        for f, _, _ in files_ordered:
            om.write(f + "\n")
    for f, evs, _ in files_ordered:
        missing = gtid_subtract(target_gtids, got)
        if not any(missing.values()):
            break
        # per-file emit: parsed runs ∩ target − already-emitted. A transaction
        # that reaches the restore twice (own file plus a relayed copy in the
        # peer's stream) re-applies on the second copy — the emit set, not the
        # server, must dedup because --disable-log-bin replay does not leave a
        # reliable GTID_EXECUTED trail to lean on.
        runs = evs.runs if evs else None
        if runs is None:
            emit = {u: s for u, s in missing.items() if s}
        else:
            emit = emit_gtids(runs, target_gtids, got)
        if not emit:
            skipped += 1
            continue
        ok, detail = replay_segment(f, gtids_raw(emit))
        if ok:
            for u, iv in emit.items():
                got.setdefault(u, Intervals())
                got[u] |= iv
        else:
            errs.append(os.path.basename(f) + ":" + detail[:300])
        ep = os.path.join(replay_logs, f"{applied:06d}-{os.path.basename(f)}.err")
        with open(ep, "x") as fh:
            fh.write(detail)
        applied += 1
    missing = gtid_subtract(target_gtids, got)
    covered = not any(missing.values())
    unexpl = {u: s - (explained or {}).get(u, Intervals()) for u, s in missing.items()}
    unexpl = {u: s for u, s in unexpl.items() if s}
    chk = sql(f"{PREFIX}-restore", "CHECKSUM TABLE soak.t")
    chk_val = chk.split()[-1] if chk else ""
    return {"files": applied, "skipped": skipped, "covered": covered,
            "lossy": not unexpl, "got": got,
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
    targets = []
    for ts, label, mfile, mpos, chk in snaps:
        gpath = os.path.join(WORK, "snapshots", label, "gtid_executed.txt")
        if not os.path.exists(gpath):
            details.append(f"{label}:no-gtid")
            targets.append(None)
            continue
        if not re.fullmatch(r"[0-9]+", chk):
            details.append(f"{label}:invalid-checksum")
            targets.append(None)
            continue
        with open(gpath) as fh:
            gtid_text = fh.read()
        try:
            target = gtid_set(gtid_text)
        except ValueError:
            details.append(f"{label}:invalid-gtid")
            targets.append(None)
            continue
        if not any(target.values()):
            details.append(f"{label}:empty-gtid")
            targets.append(None)
            continue
        raw = re.sub(r"\\n|\s+", "", gtid_text)  # mysql client prints GTID_EXECUTED's newline as literal \n
        targets.append((label, target, raw))
    # Spot-check demotion (ck0030): ts-ordered cross-source PITR replay is
    # causally unsafe, so source_event_compare is the authoritative gate.
    # SOAK_REPLAY_POINTS replays an evenly-spaced sample of points instead of
    # all of them; unsampled points are covered by the event comparison.
    labels = [row[1] for row in snaps]
    # H1 is the release gate: every planned point must be replayed, so the
    # spot-check demotion is refused outright. Sampling stays available for
    # smoke/exploratory work, which is not what certifies a release.
    if PROFILE == "h1":
        sampled = set(labels)
    elif REPLAY_POINTS and REPLAY_POINTS < len(snaps):
        step = max(1, REPLAY_POINTS - 1)
        sampled = {labels[round(i * (len(snaps) - 1) / step)]
                   for i in range(REPLAY_POINTS)}
    else:
        sampled = set(labels)
    # Snapshot GTID sets are chronological and monotone, so one restore serves
    # all points cumulatively: replay with each point's own --include-gtids and
    # the server skips executed transactions, leaving exactly that point's
    # committed state. A non-monotone target would make the carried state a
    # superset and is rejected back to per-point reset.
    monotone = all(a is None or b is None or
                   all(u not in a[1] or (u in b[1] and b[1][u].covers_range(lo, hi))
                       for u in a[1] for lo, hi in a[1][u].ranges)
                   for a, b in zip(targets, targets[1:]))
    # A snapshot's checksum was taken on one source's table; replay that
    # source's committed GTID set into its own restore — but select replayed
    # FILES by GTID contribution, not by which source produced them. An
    # own-uuid hole in the captured stream (e.g. a switchover-purged span
    # whose files only survive as relayed copies in the peer's binlog) is
    # rebuilt from those copies, and transactions the peer originated but
    # this source executed live only in the peer's files. The per-file emit
    # (runs ∩ target − got) applies each transaction exactly once.
    uuid_a, uuid_b = source_uuids()
    results = {}
    for source in (uuid_a, uuid_b):
        if not source:
            continue
        union = defaultdict(Intervals)
        for label, target, _raw in (t for t in targets if t):
            if label in sampled and snapshot_source(label) == source:
                for u, iv in target.items():
                    union[u] |= iv
        files_u = [fe for fe in ordered if file_contributes(fe[1], union)]
        got = None
        for label, entry in zip([row[1] for row in snaps], targets):
            if entry is None or label not in sampled or snapshot_source(label) != source:
                continue
            label, target, _raw = entry
            res, err = replay_point(files_u, target, label, explained,
                                    got=got if monotone else None, source=source)
            if res:
                got = res.get("got", got)
            results[label] = (res, err)
    # A sampled point must verify: one with an unreadable GTID record or a
    # null checksum stays in the denominator so it can never green the check.
    expected = len(sampled)
    for row, (label, entry) in zip(snaps, zip([row[1] for row in snaps], targets)):
        if entry is None or label not in sampled:
            continue
        chk = row[4]
        res, err = results.get(label, (None, f"{label}:unattributed-source"))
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
        elif not res:
            details.append(f"{label}:replay-failed {err}")
        else:
            details.append(f"{label}:MISMATCH exp={chk} got={res and res['checksum']}")
    suffix = f" ({len(snaps) - expected} unsampled)" if expected < len(snaps) else ""
    check("replay_checksums", ok_n == expected,
          f"{ok_n}/{expected} points verified{suffix} " + ";".join(details[:5]))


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
    # Prefer the live meta DB; fall back to the settle-time dump — the verdict
    # runs hours after the run ends and the meta container may not outlive it
    # (a34: injection_findings read dead meta → "cannot read"). The dump holds
    # the same query output in the same column order.
    def _meta_dump(name):
        try:
            with open(os.path.join(WORK, "db-dump", name)) as fh:
                return fh.read().strip()
        except OSError:
            return None
    rows = sql(f"{PREFIX}-meta", "SELECT task_id,kind,subject,UNIX_TIMESTAMP(first_seen),COALESCE(UNIX_TIMESTAMP(resolved_at),0) FROM soak_meta.task_findings", "-N -B", failure=None)
    if rows is None:
        rows = _meta_dump("task_findings.tsv")
    events = sql(f"{PREFIX}-meta", "SELECT task_id,event_type,message,UNIX_TIMESTAMP(event_time) FROM soak_meta.task_events WHERE event_type IN ('FINDING_REPORTED','FINDING_RESOLVED','SOURCE_SWITCHOVER','TASK_START_DISPATCHED','TASK_START_REQUESTED','STARTED','RUNNING','TASK_RUNNER_ERROR','TASK_RETRYING','TASK_FAILED','TASK_LEASE_DEGRADED','TASK_LEASE_LOST','TASK_RUNNING')", "-N -B", failure=None)
    if events is None:
        events = _meta_dump("task_events.tsv")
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
            if p[0] == task_id or (p[0] == "_cluster"
                                   and p[1] in ("FINDING_REPORTED", "FINDING_RESOLVED")):
                evts.append({"type": p[1], "msg": p[2], "ts": int(float(p[3]))})
    except (ValueError, OverflowError) as err:
        check("injection_findings", False, str(err))
        return
    appm = {}
    for ts, name, val in tsv(os.path.join(WORK, "appmetrics.tsv"), 3):
        appm.setdefault(name, []).append((int(ts), float(val or 0)))
    # lag.tsv capture backlog per sample: for every uuid present in both the
    # source gtid set and the durable checkpoint set, the uncovered txn count.
    lag_rows = []
    for row in tsv(os.path.join(WORK, "lag.tsv"), 4):
        if row[2] == "?" or row[3] == "?":
            continue
        src_g, ck_g = gtid_or_empty(row[2]), gtid_or_empty(row[3])
        if not src_g or not ck_g:
            continue
        smax = {u: s.maximum() for u, s in src_g.items() if len(s)}
        cmax = {u: s.maximum() for u, s in ck_g.items() if len(s)}
        lag_rows.append((int(float(row[0])),
                         sum(max(0, smax.get(u, 0) - cmax.get(u, 0))
                             for u in smax if u in cmax)))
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
        fkinds = [k for k in kinds
                  if not k.startswith(("EVT:", "METRIC:", "LAG_TXN_GT:"))]
        ekinds = [k[4:] for k in kinds if k.startswith("EVT:")]
        mkinds = [k[7:] for k in kinds if k.startswith("METRIC:")]
        lkinds = [k[11:] for k in kinds if k.startswith("LAG_TXN_GT:")]
        opened = [f for f in finds if f["kind"] in fkinds and start - 60 <= f["first"] <= end + GRACE_SEC]
        if fault in ("minio-tamper", "minio-delete"):
            # "#object" is the I6 object-missing subject suffix; OBJECT_CORRUPT
            # reports the plain segment name. Requiring the suffix for tamper
            # legs rejects the finding they actually open (rehearsal1 leg6:
            # OBJECT_CORRUPT mysql-bin.000042 fired inside the window).
            suffix = "#object" if fault == "minio-delete" else ""
            subject = os.path.basename(target) + suffix if target else ""
            opened = [f for f in opened if subject and f["subject"] == subject]
        if not opened and ekinds:
            hit = [e for e in evts if e["type"] in ekinds and start - 30 <= e["ts"] <= end + GRACE_SEC]
            if hit:
                continue  # event-level evidence: real signal fired inside the window
        if not opened and mkinds:
            for mname in mkinds:
                # "Rose inside the window" = a sample above its own previous
                # sample. These counters reset when their process or task
                # restarts, so a pre-window maximum masks every later rise
                # once any leg has pushed the counter higher (rehearsal1
                # leg8: in-window 0->1 rejected because an earlier leg
                # peaked at 2).
                prev = None
                for t, v in sorted(appm.get(mname, [])):
                    if prev is not None and start - 30 <= t <= end + GRACE_SEC and v > prev:
                        opened = [1]
                        break
                    prev = v
                if opened:
                    break
            if opened:
                continue
        if not opened and lkinds:
            # Capture-lag evidence for degradations that produce no hard
            # finding (netem slows the stream instead of cutting it, so
            # LastEventAt stays fresh and replication_lag_seconds reads ~0):
            # the independent lag.tsv backlog must exceed the bound in-window.
            try:
                thresh = max(int(k) for k in lkinds)
            except ValueError:
                thresh = 0
            if any(start - 30 <= t <= end + GRACE_SEC and lag > thresh
                   for t, lag in lag_rows):
                continue
        if not opened:
            # task_findings is a latest-state projection: a re-opened
            # (kind,subject) rewrites first_seen and masks the earlier window
            # (a40 kill-meta#16/#33: leg 50's META_UNREACHABLE row overwrote
            # theirs). The append-only audit is task_events — a RESOLVED event
            # naming the kind inside the window proves open+clear; a REPORTED
            # event without its RESOLVED is an unresolved finding.
            hit = [e for e in evts
                   if e["type"] in ("FINDING_REPORTED", "FINDING_RESOLVED")
                   and any(e["msg"] == k or e["msg"].startswith(k + " ")
                           for k in fkinds)
                   and start - 60 <= e["ts"] <= end + GRACE_SEC]
            if fault in ("minio-tamper", "minio-delete") and target:
                suffix = "#object" if fault == "minio-delete" else ""
                subject = os.path.basename(target) + suffix
                hit = [e for e in hit if subject in e["msg"]]
            if hit:
                if not any(e["type"] == "FINDING_RESOLVED" for e in hit):
                    fails.append(f"{fault}#{seq}:finding not resolved in time "
                                 f"({hit[0]['msg'].split()[0]})")
                continue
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
        wdir = os.environ.get(f"SOAK_{w.rsplit('-', 1)[-1].upper()}_DATA_DIR")
        dirs = [wdir] if wdir and os.path.isdir(wdir) else glob.glob(os.path.join(BINDIR, "collection-*", "workers", w))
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
        # A diskfull leg fills the worker filesystem on purpose, so samples
        # inside its window (plus grace) are explained growth. Growth that
        # lingers past grace — pinned deleted inodes, leaked temp files —
        # still counts against both bounds.
        full_windows = [(int(r[3]), int(r[4]) + GRACE_SEC)
                        for r in tsv(os.path.join(WORK, "injections.tsv"), 6)
                        if r[1] == "diskfull"]
        vals = [series[w][t] for t in times
                if not any(a <= t <= b for a, b in full_windows)]
        if not vals:
            fails.append(f"{w}: no disk samples outside diskfull windows")
            continue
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
    checkpoint gtid_set covers it. A source reading stands on its own even
    when the checkpoint read at that instant failed, so a single failed read
    cannot hide a transaction that waited past the bound. Samples inside
    injection windows are excluded; an uncovered tail sample only fails when
    its proven lower bound already exceeds the limit."""
    try:
        start, end = read_run_window()
    except (OSError, ValueError) as err:
        check("source_latency_bounded", False, str(err))
        return
    inj = [(int(r[3]), int(r[4]) + GRACE_SEC)
           for r in tsv(os.path.join(WORK, "injections.tsv"), 6)]
    fails = []
    pairs = []        # both sides parsed: the sampling-coverage denominator
    sources = []      # every row with a source reading, even if the checkpoint read failed
    ck_readings = []  # every valid checkpoint read, paired or not: when coverage began
    for row in tsv(os.path.join(WORK, "lag.tsv"), 4):
        try:
            t = int(row[0])
        except ValueError:
            fails.append("malformed lag timestamp")
            continue
        if not start <= t < end:
            continue
        if row[2] == "?" and row[3] == "?":
            continue
        src = gtid_or_empty(row[2]) if row[2] != "?" else {}
        ck = gtid_or_empty(row[3]) if row[3] != "?" else {}
        if (row[2] != "?" and not src) or (row[3] != "?" and not ck):
            fails.append("unparseable lag gtid sample")
            continue
        # A failed checkpoint read must not erase a valid source reading: the
        # source already proves a transaction was waiting, and any later
        # checkpoint dates the moment it stopped waiting.
        if src:
            sources.append((t, src))
        if ck:
            ck_readings.append((t, ck))
        if src and ck:
            pairs.append((t, src, ck))
    pairs.sort()
    sources.sort()
    ck_readings.sort()
    # Coverage counts only rows where both sides parsed. Counting every
    # in-window timestamp first let one real reading plus thousands of "?"
    # rows pass the sampling gate.
    buckets = {(t - start) // RESOURCE_SAMPLE_INTERVAL_SEC
               for t, _s, _c in pairs}
    times = [t for t, _s, _c in pairs]
    minimum = max(RESOURCE_MIN_SAMPLES, math.ceil(
        (end - start) / RESOURCE_SAMPLE_INTERVAL_SEC * LAG_SAMPLE_COVERAGE))
    if (not times or len(buckets) < minimum
            or times[0] > start + RESOURCE_EDGE_TOLERANCE_SEC
            or times[-1] < end - RESOURCE_EDGE_TOLERANCE_SEC):
        fails.append(f"incomplete lag samples ({len(buckets)}/{minimum})")
    latencies, censored, evaluated = [], 0, 0
    for t, smax in sources:
        if any(a <= t < b for a, b in inj):
            continue
        evaluated += 1
        # A checkpoint read at t still proves coverage at t when the source
        # read failed: using only paired rows reported a 120s catch-up as 130s.
        later = next((tc for tc, ck in ck_readings if tc >= t and gtid_covers(ck, smax)), None)
        if later is not None:
            latencies.append(later - t)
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
            or LATENCY_MAX_SEC > LATENCY_SLO_SEC or DISK_SLACK_BYTES > 8 << 30):
        gaps.append("verdict thresholds below H1")
    # Compare against the plan's own labels, not the configured floor: a plan
    # with s1..s10 + latest + final has 12 required points, and sampling 10 of
    # them silently drops two the release gate must check.
    plan_points = None
    try:
        with open(os.path.join(WORK, "snapshot-plan.tsv")) as fh:
            plan_points = len([line for line in fh.read().splitlines() if line.strip()])
    except OSError:
        pass
    # H1 certifies fidelity against the pre-purge archive, so it must verify
    # transaction content, not merely count transactions whose archive copy
    # happened to be missing. The default floor is 0 (report only) for smoke.
    if ARCHIVE_COVERAGE < 1.0:
        gaps.append(f"archive coverage floor {ARCHIVE_COVERAGE:.2f} below 1.0")
    if REPLAY_POINTS and (not plan_points or REPLAY_POINTS < plan_points):
        gaps.append(f"replay samples {REPLAY_POINTS} of {plan_points or 'unknown'} planned points")
    check("h1_policy", not gaps, "; ".join(gaps) or
          f"H1 thresholds enabled: latency<={LATENCY_SLO_SEC}s, all {MIN_SNAPSHOTS} snapshots replayed")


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
        result = subprocess.run(["docker", "inspect", f"{PREFIX}-restore"],
                                capture_output=True, text=True)
        if result.returncode:
            raise ValueError("restore container missing")
        current = json.loads(result.stdout)[0]
        if current.get("Id", "").lower() != restore_id:
            rebound = restore_rebind(restore_id, current, topology["project"])
            check("topology_identity", True,
                  f"recorded topology matches; restore rebound {restore_id[:12]}->"
                  f"{current['Id'][:12]} ({rebound})")
            return True
    except (OSError, ValueError, TypeError, KeyError, IndexError) as err:
        check("topology_identity", False, str(err))
        return False
    check("topology_identity", True, "recorded topology and restore container match")
    return True


def restore_rebind(recorded_id, current, project):
    """The recorded restore container is gone (a40: the run's own exit path
    composed the stack down). The restore holds no evidence — replay resets it
    — so the gate's job is only to prove replay targets a dedicated scratch
    instance of THIS run. A replacement passes only when restore-rebind.json,
    written before the verdict, names both IDs, and the live container still
    has the compose spec's dedicated-restore shape: same name, MySQL 8.0,
    the restore server-id, this run's workdir as its only bind mount, no
    named volume (data dir is anonymous scratch) and this project's network."""
    with open(os.path.join(WORK, "restore-rebind.json")) as fh:
        rec = json.load(fh)
    if (str(rec.get("old_id", "")).lower() != recorded_id
            or str(rec.get("new_id", "")).lower() != current["Id"].lower()
            or not str(rec.get("reason", "")).strip()):
        raise ValueError("restore container does not match recorded run")
    cfg = current["Config"]
    mounts = current.get("Mounts") or []
    binds = [m for m in mounts if m.get("Type") == "bind"]
    named = [m for m in mounts if m.get("Type") == "volume"
             and not re.fullmatch(r"[0-9a-f]{64}", m.get("Name", ""))]
    shape = (current.get("Name", "").lstrip("/") == f"{PREFIX}-restore"
             and cfg.get("Image", "").startswith("mysql:8.0")
             and "--server-id=9301" in (cfg.get("Cmd") or [])
             and len(binds) == 1 and binds[0].get("Destination") == "/work"
             and os.path.realpath(binds[0].get("Source", "")) == os.path.realpath(WORK)
             and not named
             and list((current.get("NetworkSettings") or {}).get("Networks") or {})
             == [f"{project}_soaknet"])
    if not shape:
        raise ValueError("rebound restore is not a dedicated replay instance")
    return rec["reason"].strip()[:120]


def main():
    check("profile", PROFILE in ("h1", "smoke"), f"profile={PROFILE}")
    # Degraded re-verification: when a post-run verdict attempt destroyed the
    # recorded stack (a40: collection ENOSPC -> run exit -> compose down), the
    # topology gate can never pass again on the same workdir. With the env set,
    # its honest FAIL is still recorded and the remaining data gates evaluate —
    # H1 stays NOT MET on this gate, but the data evidence is not suppressed.
    topo = verify_topology()
    if topo or os.environ.get("SOAK_VERDICT_DEGRADED"):
        base = os.path.join(WORK, "baseline/gtid.txt")
        check("baseline_present", os.path.exists(base) and os.path.getsize(base) > 10, "")
        ordered, explained = verify_gtid_chain()
        verify_source_compare(ordered, explained)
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
