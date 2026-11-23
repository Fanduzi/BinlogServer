#!/usr/bin/env python3
# input: a frozen golden-fixture work dir plus the s3mock store and worker
#        data dirs that produced it; logs/file-parse.json must already exist
#        (run verdict.py on the pristine evidence once first)
# output: three fail-closed proofs for the verdict — a dropped segment must
#         break GTID coverage, a tampered byte must break parsing, a forged
#         snapshot checksum must break replay. Every mutation runs against
#         scratch copies of the evidence and is reverted afterwards, so the
#         golden fixture survives for later regression reruns
# pos: scripts/soak verdict QA — the golden fixture proves the verdict passes
#      honest evidence; this proves it still fails dishonest evidence
# note: if this file changes, update this header and module README.md.
"""Usage: verdict_fixture.py <workdir> <s3dir> <w1dir> <w2dir>

The four args must point at scratch COPIES of the golden evidence (the golden
fixture itself is never touched). The verdict runs need the same env as a
verdict rerun: SOAK_CONTAINER_PREFIX, COMPOSE_PROJECT_NAME, SOAK_S3_HTTP.
Each mutation's verdict lands beside the work dir as verdict-<name>.json.
"""
import json
import os
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))


def run_verdict(work, name, scratch):
    # A verdict.json left over from an earlier run must never be mistaken for
    # this run's result: delete it first, and treat a nonzero exit or a
    # missing verdict.json as a crash (which is fail-closed, but report it as
    # a crash, not as a clean FAIL).
    stale = os.path.join(work, "verdict.json")
    if os.path.exists(stale):
        os.remove(stale)
    env = dict(os.environ)
    env["SOAK_S3MOCK_DATA_DIR"] = scratch["s3dir"]
    env["SOAK_W1_DATA_DIR"] = scratch["w1dir"]
    env["SOAK_W2_DATA_DIR"] = scratch["w2dir"]
    proc = subprocess.run(
        [sys.executable, os.path.join(HERE, "verdict.py"), work],
        capture_output=True, text=True, env=env)
    vpath = os.path.join(work, "verdict.json")
    # verdict.py exits nonzero on a FAILING verdict — that is the clean
    # fail-closed path this script exists to prove. Only a missing or
    # unreadable verdict.json means the run actually crashed.
    if not os.path.exists(vpath):
        tail = (proc.stderr or proc.stdout or "").strip().splitlines()[-3:]
        raise RuntimeError(
            f"verdict {name} crashed rc={proc.returncode}: {' | '.join(tail)}")
    with open(vpath) as fh:
        verdict = json.load(fh)
    dest = os.path.join(os.path.dirname(work.rstrip("/")) or ".",
                        f"verdict-{name}.json")
    with open(dest, "w") as fh:
        json.dump(verdict, fh, indent=1)
    return verdict


def evidence_names(s3dir, w1dir, w2dir):
    """Path -> binlog basename for every segment copy in the evidence:
    s3mock blobs via their object key, worker files by filename."""
    names = {}
    bdir = os.path.join(s3dir, "binlog-soak")
    for oid in os.listdir(bdir):
        meta = os.path.join(bdir, oid, "objectMetadata.json")
        blob = os.path.join(bdir, oid, "binaryData")
        try:
            with open(meta) as fh:
                names[blob] = os.path.basename(json.load(fh)["key"])
        except (OSError, ValueError, KeyError):
            continue
    for base in (w1dir, w2dir):
        for root, _dirs, files in os.walk(base):
            for f in files:
                if "mysql-bin" in f and not f.endswith(".aside"):
                    names[os.path.join(root, f)] = f
    return names


def cache_basename(path):
    """The binlog basename a file-parse cache entry belongs to: the cache is
    keyed by the path the ORIGINAL run used, which need not exist under the
    scratch copies' prefix, so derive the name from the file itself."""
    if os.path.basename(path) == "binaryData":
        try:
            with open(os.path.join(os.path.dirname(path),
                                   "objectMetadata.json")) as fh:
                return os.path.basename(json.load(fh)["key"])
        except (OSError, ValueError, KeyError):
            return path
    return os.path.basename(path)


def pick_hole_segment(work, names):
    """A basename whose GTID runs are carried ONLY by copies of that same
    basename, so removing all its copies leaves a real coverage hole (a
    relayed duplicate under another basename would keep the chain whole)."""
    cache = json.load(open(os.path.join(work, "logs", "file-parse.json")))
    runs_by_name = {}
    for path, ent in cache.items():
        for uuid, lo, hi in ent["runs"]:
            runs_by_name.setdefault(cache_basename(path), []).append(
                (uuid, lo, hi))
    carriers = {}
    for name, runs in runs_by_name.items():
        for uuid, lo, hi in runs:
            carriers.setdefault(uuid, []).append((name, lo, hi))
    for name, runs in sorted(runs_by_name.items(), key=lambda kv: -len(kv[1])):
        others = {n for uuid, lo, hi in runs
                  for n, lo2, hi2 in carriers.get(uuid, [])
                  if n != name and lo <= hi2 and lo2 <= hi}
        if not others:
            return name
    return None


def expect_fail(name, verdict):
    if verdict["ok"]:
        return "VERDICT PASSED — fail-closed BROKEN"
    bad = [c["name"] for c in verdict["checks"] if not c["ok"]]
    return f"verdict failed as required: {bad[:4]}"


def main():
    work, s3dir, w1dir, w2dir = sys.argv[1:5]
    results = {}
    names = evidence_names(s3dir, w1dir, w2dir)

    # --- mutation 1: drop every copy of one needed segment ---------------
    seg = pick_hole_segment(work, names)
    if seg is None:
        results["lose-segment"] = "SKIPPED: no uniquely-carried segment"
    else:
        moved = [(p, p + ".aside") for p, n in names.items() if n == seg]
        for src, dst in moved:
            os.rename(src, dst)
        try:
            results["lose-segment"] = (f"removed {seg} ({len(moved)} copies): "
                                       + expect_fail("lose-segment",
                                                     run_verdict(
                                                         work, "lose-segment",
                                                         {"s3dir": s3dir,
                                                          "w1dir": w1dir,
                                                          "w2dir": w2dir})))
        finally:
            for src, dst in moved:
                os.rename(dst, src)

    # --- mutation 2: corrupt bytes inside an s3 blob ----------------------
    # With SOAK_S3MOCK_DATA_DIR the verdict parses store blobs in place, so a
    # worker-side copy may never be read — corrupt the blob it actually
    # collects. A single interior flip can land in a row payload whose event
    # still parses; every binlog event carries a CRC32, so flips spread
    # across the file are guaranteed to break one.
    target = next((p for p in names if p.startswith(s3dir)), None)
    if target is None:
        results["flip-byte"] = "SKIPPED: no store blob"
    else:
        size = os.path.getsize(target)
        offs = [size * i // 11 for i in range(1, 10)]
        kept = []
        with open(target, "r+b") as fh:
            for off in offs:
                fh.seek(off)
                b = fh.read(1)
                kept.append((off, b))
                fh.seek(off)
                fh.write(bytes([b[0] ^ 0xFF]))
        try:
            results["flip-byte"] = (f"flipped {len(offs)} bytes in "
                                    f"{names[target]}: "
                                    + expect_fail("flip-byte",
                                                  run_verdict(
                                                      work, "flip-byte",
                                                      {"s3dir": s3dir,
                                                       "w1dir": w1dir,
                                                       "w2dir": w2dir})))
        finally:
            with open(target, "r+b") as fh:
                for off, b in kept:
                    fh.seek(off)
                    fh.write(b)

    # --- mutation 3: forge a snapshot checksum ----------------------------
    # snapshots.tsv rows are ts,label,file,pos,checksum — col 4 is what
    # replay_checksums compares against CHECKSUM TABLE on the restore.
    snaps = os.path.join(work, "snapshots.tsv")
    rows = [l.split("\t") for l in open(snaps) if l.strip()]
    if len(rows) < 1 or len(rows[0]) < 5 or not rows[0][4].strip().isdigit():
        results["forge-checksum"] = "SKIPPED: no checksum column"
    else:
        backup = rows[0][4].strip()
        forged = str((int(backup) + 1) % 2**32)
        rows[0][4] = forged + "\n"
        with open(snaps, "w") as fh:
            fh.writelines("\t".join(r) for r in rows)
        try:
            results["forge-checksum"] = (f"{rows[0][1]} checksum {backup}->{forged}: "
                                         + expect_fail("forge-checksum",
                                                       run_verdict(
                                                           work, "forge-checksum",
                                                           {"s3dir": s3dir,
                                                            "w1dir": w1dir,
                                                            "w2dir": w2dir})))
        finally:
            rows[0][4] = backup + "\n"
            with open(snaps, "w") as fh:
                fh.writelines("\t".join(r) for r in rows)

    for k in ("lose-segment", "flip-byte", "forge-checksum"):
        print(f"{k}: {results.get(k, 'not run')}")
    if any("SKIPPED" in r or "BROKEN" in r or r is None
           for r in results.values()) or len(results) < 3:
        sys.exit(1)


if __name__ == "__main__":
    main()
