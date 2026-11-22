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
            (root / "baseline").mkdir(parents=True, exist_ok=True)
            (root / "baseline" / "source-a-uuid.txt").write_text(
                "11111111-1111-1111-1111-111111111111\n")
            (root / "baseline" / "source-b-uuid.txt").write_text(
                "22222222-2222-2222-2222-222222222222\n")
            for line in records.splitlines():
                parts = line.split("\t")
                if len(parts) >= 2:
                    folder = root / "snapshots" / parts[1]
                    folder.mkdir(parents=True, exist_ok=True)
                    (folder / "gtid_executed.txt").write_text(gtid)
                    files = {
                        "owner.txt": "soak-w1\n",
                        "locked.txt": "locked snapshot\n",
                        "checkpoint.json": '{"file":"11111111-1111-1111-1111-111111111111.bin.1"}\n',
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

    def test_replay_uses_gtid_contributing_files(self):
        # A snapshot checksums ONE source's table — but that source's executed
        # GTID set contains peer-uuid transactions, and its own-uuid copies may
        # have been purged so the only surviving copy sits in the peer's files
        # (h1run21: src-a needed inserts logged only in src-b's binlog). Files
        # must be selected by GTID contribution, never by which directory or
        # which source they belong to; this test would pass trivially under
        # the old file-owner filter that produced the 1032s.
        uuid_a = "11111111-1111-1111-1111-111111111111"
        uuid_b = "22222222-2222-2222-2222-222222222222"

        def evs(*runs):
            return SimpleNamespace(runs=list(runs))

        ordered = [
            # the source's own file carrying target transactions
            (f"objects/soak/{uuid_a}/{uuid_a}.mysql-bin.000001",
             evs((uuid_a, 1, 3)), 0.0),
            # a PEER file carrying the same source's transactions — the only
            # surviving copy of a purged span; must be replayed
            (f"objects/soak/{uuid_b}/{uuid_b}.mysql-bin.000009",
             evs((uuid_a, 4, 5)), 0.0),
            # peer-origin transactions the snapshot source also executed
            (f"objects/soak/{uuid_b}/{uuid_b}.mysql-bin.000010",
             evs((uuid_b, 1, 3)), 0.0),
            # a peer file whose runs never touch the target — excluded
            (f"objects/soak/{uuid_b}/{uuid_b}.mysql-bin.000011",
             evs((uuid_b, 90, 99)), 0.0),
            # parsed-empty file contributes nothing — excluded
            (f"objects/soak/{uuid_a}/{uuid_a}.mysql-bin.000012", evs(), 0.0),
            # an entry with no parse info stays (conservative)
            ("worker/mystery", None, 0.0),
        ]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "snapshot-plan.tsv").write_text("s1\nlatest\nfinal\n")
            records = ("1\ts1\tbin.1\t4\t123\n"
                       "2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n")
            (root / "snapshots.tsv").write_text(records)
            (root / "baseline").mkdir(parents=True)
            (root / "baseline" / "source-a-uuid.txt").write_text(uuid_a + "\n")
            (root / "baseline" / "source-b-uuid.txt").write_text(uuid_b + "\n")
            for label in ("s1", "latest", "final"):
                folder = root / "snapshots" / label
                folder.mkdir(parents=True)
                (folder / "gtid_executed.txt").write_text(
                    f"{uuid_a}:1-5,{uuid_b}:1-3\n")
                (folder / "owner.txt").write_text("soak-w1\n")
                (folder / "locked.txt").write_text("locked snapshot\n")
                (folder / "checkpoint.json").write_text(
                    f'{{"file":"{uuid_a}.bin.1"}}\n')
                (folder / "objects.txt").write_text("")
                (folder / "worker-files.txt").write_text("/data:\n")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]), \
                    patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "soak"}):
                spec.loader.exec_module(module)
            module.MIN_SNAPSHOTS = 1
            seen = []
            module.replay_point = lambda files, *a, **k: (
                {"covered": True, "checksum": "123", "errs": []},
                seen.append([f[0] for f in files]),
            )
            module.verify_replays(ordered, {})
        self.assertTrue(seen)
        for files in seen:
            self.assertEqual(
                [f"objects/soak/{uuid_a}/{uuid_a}.mysql-bin.000001",
                 f"objects/soak/{uuid_b}/{uuid_b}.mysql-bin.000009",
                 f"objects/soak/{uuid_b}/{uuid_b}.mysql-bin.000010",
                 "worker/mystery"],
                files,
                "replay_point must receive every file contributing target GTIDs")

    def test_duplicate_transaction_copies_emit_once(self):
        # The same GTID often exists as a native copy and a relayed copy in a
        # peer-owned file. Re-applying a committed transaction is exactly the
        # 1062/1032 the verdict exists to rule out, so a second copy must emit
        # nothing rather than "let the server dedup" — restore GTID_EXECUTED
        # is not a reliable applied set under --disable-log-bin replay.
        uuid = "11111111-1111-1111-1111-111111111111"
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
            emitted = []
            module.replay_segment = lambda _f, raw: (emitted.append(raw), (True, ""))[1]
            module.sql = lambda *a, **k: "soak.t 123" if str(a).find("CHECKSUM") >= 0 else ""
            module.sh = lambda *a, **k: SimpleNamespace(returncode=0, stdout="", stderr="")
            evs = lambda *runs: SimpleNamespace(runs=list(runs))
            files = [
                (str(root / "binlog" / "native.1"), evs((uuid, 1, 3)), 0.0),
                (str(root / "binlog" / "relay-copy.2"), evs((uuid, 1, 3)), 0.0),
                (str(root / "binlog" / "rest.3"), evs((uuid, 1, 3), (uuid, 4, 5)), 0.0),
            ]
            result, err = module.replay_point(
                files, module.gtid_set(f"{uuid}:1-5"), "s1",
                got=module.gtid_set(f"{uuid}:6-9"))
            self.assertIsNone(err)
            self.assertTrue(result["covered"])
            # file 1 emits 1-3; the relay copy of 1-3 emits nothing and is
            # never decoded; file 3 emits only the still-missing 4-5.
            self.assertEqual(
                [f"{uuid}:1-3", f"{uuid}:4-5"], emitted)
            self.assertEqual(1, result["skipped"])

    def test_interleaved_runs_of_one_uuid_all_emit(self):
        # Mutual replication writes B,A,B runs into one file. Every run of a
        # uuid inside the target must be emitted; keeping only the last one
        # silently skips the earlier transactions and the replay 1032s later
        # (a40 r9: B:6792-32638 dropped from a B,A,B segment).
        a = "11111111-1111-1111-1111-111111111111"
        b = "22222222-2222-2222-2222-222222222222"
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(sys, "argv", ["verdict.py", directory]):
            spec.loader.exec_module(module)
        target = module.gtid_set(f"{a}:1-10,{b}:1-100")
        emit = module.emit_gtids([(b, 10, 20), (a, 3, 4), (b, 21, 30), (b, 40, 50)],
                                 target, module.gtid_set(f"{b}:15-16"))
        self.assertEqual({a: [(3, 4)], b: [(10, 14), (17, 30), (40, 50)]},
                         {u: iv.ranges for u, iv in emit.items()})
        self.assertEqual(f"{b}:10-14:17-30:40-50,{a}:3-4",
                         module.gtids_raw(emit))

    def test_never_copied_target_stays_missing(self):
        # A target GTID that no collected file carries must stay missing —
        # coverage is what files emitted, not what the filter hoped for, or
        # a lossy stream would read as a pass.
        uuid = "11111111-1111-1111-1111-111111111111"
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
            module.replay_segment = lambda _f, _raw: (True, "")
            module.sql = lambda *a, **k: "soak.t 1" if "CHECKSUM" in a[-1] else ""
            module.sh = lambda *a, **k: SimpleNamespace(returncode=0, stdout="", stderr="")
            files = [
                (str(root / "binlog" / "f.1"),
                 SimpleNamespace(runs=[(uuid, 1, 3)]), 0.0),
            ]
            result, err = module.replay_point(
                files, module.gtid_set(f"{uuid}:1-5"), "s1",
                got=module.gtid_set(""))
            self.assertIsNone(err)
            self.assertFalse(result["covered"])
            self.assertEqual([[(4, 5)]], [iv.ranges for iv in
                                          result["missing_full"].values()])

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
                result, err = module.replay_point(files, module.gtid_set(GTID), "s1")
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
                result, err = module.replay_point([], module.gtid_set(GTID), "s1")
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
