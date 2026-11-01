#!/usr/bin/env python3
# input: source replica startup block and simulated MySQL status responses
# output: checks modern/legacy healthy replicas start promptly and unhealthy replicas abort
# pos: offline fail-closed regression for soak replica readiness
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class ReplicaStartTest(unittest.TestCase):
    def start_replica(self, status, fail=False):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        start = script.index("# ---------- phase 1: replication + task ----------")
        end = script.index('sql_meta "CREATE DATABASE IF NOT EXISTS soak_meta;"', start)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            shell = r"""
set -euo pipefail
SOAK_CONTAINER_PREFIX=isolated
sql_a() { :; }
log() { printf '%s\n' "$*" >&2; }
sleep() { :; }
docker() {
  case "$*" in
    *"SHOW REPLICA STATUS"*)
      printf 'query\n' >> "$QUERY_LOG"
      [[ "$FAIL_QUERY" != 1 ]] || return 1
      case " $* " in
        *" -N "*) printf 'Yes\nYes\n' ;;
        *) printf '%s\n' "$REPLICA_STATUS" ;;
      esac ;;
  esac
}
""" + script[start:end] + '\nprintf "startup continued\\n"\n'
            env = os.environ.copy()
            env.update({"QUERY_LOG": str(root / "queries"),
                        "REPLICA_STATUS": status, "FAIL_QUERY": "1" if fail else "0"})
            result = subprocess.run(["bash", "-c", shell], env=env,
                                    capture_output=True, text=True, timeout=5)
            queries = (root / "queries").read_text().splitlines()
            return result, len(queries)

    def test_modern_and_legacy_healthy_replicas_are_accepted(self):
        for family in ("Replica", "Slave"):
            with self.subTest(family=family):
                status = f"  {family}_IO_Running: Yes\n  {family}_SQL_Running: Yes"
                result, count = self.start_replica(status)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(count, 1)
                self.assertIn("startup continued", result.stdout)

    def test_missing_stopped_or_unreadable_replica_is_rejected(self):
        for status, fail in (("", False), ("Replica_IO_Running: No\nReplica_SQL_Running: Yes", False),
                             ("Replica_IO_Running: Yes\nReplica_SQL_Running: No", False),
                             ("Slave_IO_Running: Yes", False),
                             ("Replica_IO_Running: Yes\nSlave_IO_Running: No\nReplica_SQL_Running: Yes", False),
                             ("", True)):
            with self.subTest(status=status, fail=fail):
                result, count = self.start_replica(status, fail)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(count, 60)
                self.assertNotIn("startup continued", result.stdout)
                self.assertIn("replica", result.stderr.lower())


if __name__ == "__main__":
    unittest.main()
