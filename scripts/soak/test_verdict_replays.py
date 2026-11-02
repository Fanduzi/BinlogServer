#!/usr/bin/env python3
# input: verdict.py with scoped Docker commands, synthetic snapshots, GTIDs and replay outcomes
# output: checks project-scoped replay and fail-closed snapshot evidence and checksum verdicts
# pos: offline regression for soak replay evidence, without Docker or MySQL
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch


GTID = "11111111-1111-1111-1111-111111111111:1-2"


class ReplayVerdictTest(unittest.TestCase):
    def verdict(self, plan, records, outcome, gtid=GTID, minimum=1, evidence=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if plan is not None:
                (root / "snapshot-plan.tsv").write_text(plan)
            (root / "snapshots.tsv").write_text(records)
            for line in records.splitlines():
                parts = line.split("\t")
                if len(parts) >= 2:
                    folder = root / "snapshots" / parts[1]
                    folder.mkdir(parents=True, exist_ok=True)
                    (folder / "gtid_executed.txt").write_text(gtid)
                    files = {
                        "owner.txt": "soak-w1\n",
                        "locked.txt": "locked snapshot\n",
                        "checkpoint.json": '{"file":"bin.1"}\n',
                        "objects.txt": "",
                        "worker-files.txt": "/data:\n",
                    }
                    for name, text in files.items():
                        value = (evidence or {}).get((parts[1], name), text)
                        if value is not None:
                            (folder / name).write_text(value)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]), \
                    patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "soak"}):
                spec.loader.exec_module(module)
            module.MIN_SNAPSHOTS = minimum
            module.replay_point = lambda *args, **kwargs: (dict(outcome), None)
            module.verify_replays([], {})
            return {check["name"]: check for check in module.checks}

    def test_missing_planned_snapshot_fails(self):
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n",
            {"covered": True, "checksum": "123"},
        )
        self.assertFalse(checks["snapshot_plan"]["ok"])

    def test_missing_or_malformed_plan_fails(self):
        records = "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n"
        for plan in (None, "", "s1\ns1\nlatest\nfinal\n", "s1\nfinal\n", "s2\nlatest\nfinal\n"):
            with self.subTest(plan=plan):
                checks = self.verdict(plan, records, {"covered": True, "checksum": "123"})
                self.assertFalse(checks["snapshot_plan"]["ok"])

    def test_incomplete_or_malformed_records_fail(self):
        plan = "s1\nlatest\nfinal\n"
        for records in (
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tlatest\tbin.1\t6\t123\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\nbad\n",
        ):
            with self.subTest(records=records):
                checks = self.verdict(plan, records, {"covered": True, "checksum": "123"})
                self.assertFalse(checks["snapshot_plan"]["ok"])

    def test_minimum_random_points_is_enforced(self):
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n",
            {"covered": True, "checksum": "123"}, minimum=2,
        )
        self.assertFalse(checks["snapshot_plan"]["ok"])

    def test_complete_snapshots_and_matching_checksums_pass(self):
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n",
            {"covered": True, "checksum": "123"},
        )
        self.assertTrue(checks["snapshot_plan"]["ok"])
        self.assertTrue(checks["replay_checksums"]["ok"])

    def test_incomplete_snapshot_evidence_cannot_pass_even_with_matching_replay(self):
        records = "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n"
        for name, value in (
            ("owner.txt", None), ("owner.txt", "null\n"), ("owner.txt", "other-w1\n"),
            ("locked.txt", None), ("locked.txt", ""), ("checkpoint.json", None),
            ("checkpoint.json", "{bad json"), ("objects.txt", None),
            ("worker-files.txt", None), ("worker-files.txt", ""),
        ):
            with self.subTest(name=name, value=value):
                checks = self.verdict(
                    "s1\nlatest\nfinal\n", records, {"covered": True, "checksum": "123"},
                    evidence={("final", name): value},
                )
                self.assertFalse(checks["snapshot_plan"]["ok"])
                self.assertFalse(checks["replay_checksums"]["ok"])

    def test_covered_matching_checksum_with_replay_errors_fails(self):
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n",
            {"covered": True, "checksum": "123", "errs": ["mysqlbinlog failed"]},
        )
        self.assertFalse(checks["replay_checksums"]["ok"])

    def test_replay_pipeline_checks_both_commands(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            docker = root / "docker"
            docker.write_text("""#!/bin/sh
case "$1" in
  run) case " $* " in *" --network=none "*) : ;; *) exit 10 ;; esac
       case " $* " in *" --pull=never "*) : ;; *) exit 11 ;; esac
       case " $* " in *" --label $VERDICT_LABEL "*) : ;; *) exit 12 ;; esac
       printf 'SELECT 1;\\n'; exit "$BINLOG_RC" ;;
  exec) case " $* " in *" --force "*) exit 9 ;; esac
        test "$3" = "$EXPECTED_RESTORE" || exit 8
        cat >/dev/null; exit "$MYSQL_RC" ;;
  *) exit 99 ;;
esac
""")
            docker.chmod(0o755)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]), \
                    patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "isolated"}):
                spec.loader.exec_module(module)
            for binlog_rc, mysql_rc, expected in ((0, 0, True), (1, 0, False), (0, 1, False)):
                with self.subTest(binlog_rc=binlog_rc, mysql_rc=mysql_rc):
                    env = {"PATH": str(root) + os.pathsep + os.environ["PATH"],
                           "BINLOG_RC": str(binlog_rc), "MYSQL_RC": str(mysql_rc),
                           "EXPECTED_RESTORE": "isolated-restore",
                           "VERDICT_LABEL": module.VERDICT_LABEL}
                    with patch.dict(os.environ, env):
                        ok, _ = module.replay_segment(str(root / "binlog" / "bin.1"), GTID)
                    self.assertEqual(ok, expected)

    def test_replay_logs_do_not_overwrite_previous_attempts(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "baseline").mkdir()
            (root / "baseline" / "baseline.sql").write_text("baseline")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            current = [GTID.replace("1-2", "1")]
            def sql(_container, query, **kwargs):
                if query.startswith("DROP DATABASE"):
                    current[0] = GTID.replace("1-2", "1")
                    return ""
                if query.startswith("CHECKSUM"):
                    return "soak.t 123"
                return current[0]
            def replay(_file, _target):
                current[0] = GTID
                return True, "successful"
            module.sql = sql
            module.sh = lambda *args, **kwargs: SimpleNamespace(returncode=0, stdout="", stderr="")
            module.replay_segment = replay
            files = [(str(root / "binlog" / "mysql-bin.1"), None, None)]
            for _ in range(2):
                result, err = module.replay_point(files, module.gtid_set(GTID), "s1", GTID)
                self.assertIsNone(err)
                self.assertTrue(result["covered"])
            logs = list((root / "logs").glob("replay-s1-*/*.err"))
            self.assertEqual(len(logs), 2)
            self.assertTrue(all(path.read_text() == "successful" for path in logs))

    def test_restore_reset_and_schema_errors_abort_replay(self):
        for failed in ("database", "gtid", "schema"):
            with self.subTest(failed=failed), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "baseline").mkdir()
                (root / "baseline" / "baseline.sql").write_text("baseline")
                spec = importlib.util.spec_from_file_location(
                    "soak_verdict", Path(__file__).with_name("verdict.py")
                )
                module = importlib.util.module_from_spec(spec)
                with patch.object(sys, "argv", ["verdict.py", str(root)]):
                    spec.loader.exec_module(module)
                module.sql = lambda *args, **kwargs: None if failed == "database" else ""
                def sh(command, **kwargs):
                    fail = (failed == "gtid" and "RESET MASTER" in command
                            or failed == "schema" and kwargs.get("input", "").startswith("CREATE TABLE"))
                    return SimpleNamespace(returncode=int(fail), stdout="", stderr="error")
                module.sh = sh
                module.replay_segment = lambda *args: self.fail("replay must not start")
                result, err = module.replay_point([], module.gtid_set(GTID), "s1", GTID)
                self.assertIsNone(result)
                self.assertTrue(err)

    def test_explained_loss_is_not_checksum_success(self):
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n",
            {"covered": False, "lossy": True, "missing_full": {}, "missing": {},
             "checksum": "999", "errs": []},
        )
        self.assertFalse(checks["replay_checksums"]["ok"])

    def test_empty_gtid_or_null_checksum_fails(self):
        for gtid, checksum in (("", "123"), (GTID, "NULL")):
            with self.subTest(gtid=gtid, checksum=checksum):
                checks = self.verdict(
                    "s1\nlatest\nfinal\n",
                    "".join(f"{i}\t{label}\tbin.1\t4\t{checksum}\n"
                            for i, label in enumerate(("s1", "latest", "final"), 1)),
                    {"covered": True, "checksum": checksum}, gtid=gtid,
                )
                self.assertFalse(checks["replay_checksums"]["ok"])


if __name__ == "__main__":
    unittest.main()
