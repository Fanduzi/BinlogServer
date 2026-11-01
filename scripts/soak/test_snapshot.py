#!/usr/bin/env python3
# input: soak snapshot helper and simulated source, owner and object storage
# output: checks failed captures are not recorded and evidence is not overwritten or deleted
# pos: offline safety regression for snapshot collection
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class SnapshotSafetyTest(unittest.TestCase):
    def snapshot_helper(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        return script[script.index("# ---------- snapshot helper ----------"):
                      script.index("# ---------- phase 3:")]

    def test_fallback_does_not_recursively_delete_evidence(self):
        self.assertNotIn("rm -rf", self.snapshot_helper())

    def test_duplicate_snapshot_is_refused_without_overwriting(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "snapshots").mkdir()
            shell = r"""
set -euo pipefail
TASK_ID=1
src_now() { echo src-a; }
ts() { echo 100; }
log() { :; }
api() { echo '{"owner_worker_id":"soak-w1"}'; }
s3_keys() { echo object; }
docker() {
  case "$*" in
    *mysql*) printf '11111111-1111-1111-1111-111111111111:1-4\nmysql-bin.000001\t100\nsoak.t\t123\n' ;;
    "exec soak-w1 "*) return 1 ;;
    "cp "*) printf worker > "$3/worker.bin" ;;
  esac
}
""" + self.snapshot_helper() + r"""
snapshot s1
test "$(cat "$SOAK_WORK/snapshots/s1/owner.txt")" = soak-w1
test "$(wc -l < "$SOAK_WORK/snapshots.tsv")" -eq 1
printf sentinel > "$SOAK_WORK/snapshots/s1/locked.txt"
if snapshot s1; then exit 9; fi
test "$(cat "$SOAK_WORK/snapshots/s1/locked.txt")" = sentinel
"""
            env = os.environ.copy()
            env["SOAK_WORK"] = str(root)
            env["SOAK_CONTAINER_PREFIX"] = "soak"
            result = subprocess.run(["bash", "-c", shell], env=env, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            copies = list((root / "snapshots" / "s1").glob("wfiles.*/worker.bin"))
            self.assertEqual(len(copies), 1)
            self.assertEqual(copies[0].read_text(), "worker")

    def test_incomplete_capture_never_records_a_successful_snapshot(self):
        for failure in ("owner", "worker", "checkpoint", "objects"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "snapshots").mkdir()
                shell = r"""
set -euo pipefail
TASK_ID=1
src_now() { echo src-a; }
ts() { echo 100; }
log() { :; }
api() {
  case "$1" in
    */checkpoint) [[ "$FAILURE" != checkpoint ]] || return 1; echo '{"file":"bin.1"}' ;;
    *) if [[ "$FAILURE" == owner ]]; then echo '{"owner_worker_id":null}'; else echo '{"owner_worker_id":"soak-w1"}'; fi ;;
  esac
}
s3_keys() { [[ "$FAILURE" != objects ]] || return 1; echo object; }
docker() {
  case "$*" in
    *mysql*) printf '11111111-1111-1111-1111-111111111111:1-4\nmysql-bin.000001\t100\nsoak.t\t123\n' ;;
    "exec soak-w1 "*) [[ "$FAILURE" != worker ]] || return 1; echo worker ;;
    "cp "*) return 1 ;;
  esac
}
""" + self.snapshot_helper() + r"""
if snapshot s1; then exit 9; fi
test ! -s "$SOAK_WORK/snapshots.tsv"
"""
                env = os.environ.copy()
                env.update(SOAK_WORK=str(root), SOAK_CONTAINER_PREFIX="soak", FAILURE=failure)
                result = subprocess.run(["bash", "-c", shell], env=env, capture_output=True,
                                        text=True, timeout=5)
                self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
