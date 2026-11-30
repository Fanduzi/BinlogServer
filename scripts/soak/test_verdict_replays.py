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
    def verdict(self, plan, records, outcome, gtid=GTID, minimum=1, evidence=None,
                replay_points=0, called=None, profile="h1", checksums=None):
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
                    for (lbl, name), value in (evidence or {}).items():
                        if lbl == parts[1] and name not in files and value is not None:
                            (folder / name).write_text(value)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]), \
                    patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "soak"}):
                spec.loader.exec_module(module)
            module.PROFILE = profile
            module.MIN_SNAPSHOTS = minimum
            module.REPLAY_POINTS = replay_points

            def replay_point(*args, **kwargs):
                if called is not None:
                    called.append(args[2])
                return dict(outcome), None
            module.replay_point = replay_point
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

    def test_snapshot_source_attribution(self):
        # Pre-switchover worker segments have plain names (no uuid prefix),
        # so old evidence cannot attribute s1-s3 from checkpoint.json's file
        # field alone (vfy1). The recorded source.txt wins; absent that, a
        # single-uuid checkpoint gtid_set identifies the source; a multi-uuid
        # checkpoint is ambiguous under mutual replication and must stay
        # unattributed (fail closed), never guessed.
        uuid_a = "11111111-1111-1111-1111-111111111111"
        uuid_b = "22222222-2222-2222-2222-222222222222"
        plan = "s1\nlatest\nfinal\n"
        records = ("1\ts1\tbin.1\t4\t123\n"
                   "2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n")
        outcome = {"covered": True, "checksum": "123"}
        checks = self.verdict(plan, records, outcome, evidence={
            ("final", "checkpoint.json"): '{"file":"mysql-bin.000033"}\n',
            ("final", "source.txt"): "src-a\n",
        })
        self.assertTrue(checks["replay_checksums"]["ok"])
        checks = self.verdict(plan, records, outcome, evidence={
            ("final", "checkpoint.json"):
                f'{{"file":"mysql-bin.000033","gtid_set":"{uuid_a}:1-913354"}}\n',
        })
        self.assertTrue(checks["replay_checksums"]["ok"])
        checks = self.verdict(plan, records, outcome, evidence={
            ("final", "checkpoint.json"):
                f'{{"file":"mysql-bin.000033","gtid_set":"{uuid_a}:1-9,{uuid_b}:1-3"}}\n',
        })
        self.assertFalse(checks["replay_checksums"]["ok"])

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

    def test_replay_points_samples_evenly_in_smoke(self):
        # ck0030 spot-check demotion is for smoke/exploratory runs: with
        # SOAK_REPLAY_POINTS=N the replay covers an evenly-spaced sample and
        # the unsampled points are reported, not silently skipped.
        called = []
        checks = self.verdict(
            "s1\nlatest\nfinal\n",
            "1\ts1\tbin.1\t4\t123\n2\tlatest\tbin.1\t5\t123\n3\tfinal\tbin.1\t6\t123\n",
            {"covered": True, "checksum": "123"}, replay_points=2, called=called,
            profile="smoke",
        )
        self.assertEqual(["s1", "final"], called)
        self.assertTrue(checks["replay_checksums"]["ok"])
        self.assertIn("1 unsampled", checks["replay_checksums"]["detail"])

    def test_h1_refuses_sampling_and_catches_a_skipped_point(self):
        # H1 must replay every planned label. The 12-point plan below is the
        # real shape (s1..s10 + latest + final); sampling 10 of its points
        # skipped s4 and s9, so a wrong checksum on s4 still passed.
        labels = [f"s{i}" for i in range(1, 11)] + ["latest", "final"]
        plan = "".join(f"{label}\n" for label in labels)
        records = "".join(f"{i}\t{label}\tbin.1\t{n}\t123\n"
                          for i, (label, n) in enumerate(zip(labels, range(4, 16)), 1))
        called = []
        checks = self.verdict(plan, records, {"covered": True, "checksum": "123"},
                              minimum=10, replay_points=10, called=called)
        self.assertEqual(labels, called)  # h1 replays all 12, not 10
        self.assertTrue(checks["replay_checksums"]["ok"])

        def replay_point(*args, **kwargs):
            label = args[2]
            return {"covered": True, "checksum": "999" if label == "s4" else "123"}, None
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "snapshot-plan.tsv").write_text(plan)
            (root / "snapshots.tsv").write_text(records)
            (root / "baseline").mkdir(parents=True)
            (root / "baseline" / "source-a-uuid.txt").write_text(
                "11111111-1111-1111-1111-111111111111\n")
            (root / "baseline" / "source-b-uuid.txt").write_text(
                "22222222-2222-2222-2222-222222222222\n")
            for line in records.splitlines():
                parts = line.split("\t")
                folder = root / "snapshots" / parts[1]
                folder.mkdir(parents=True)
                (folder / "gtid_executed.txt").write_text(GTID)
                (folder / "owner.txt").write_text("soak-w1\n")
                (folder / "locked.txt").write_text("locked\n")
                (folder / "checkpoint.json").write_text('{"file":"b.1"}\n')
                (folder / "objects.txt").write_text("")
                (folder / "worker-files.txt").write_text("/data:\n")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py"))
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]), \
                    patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "soak"}):
                spec.loader.exec_module(module)
            module.MIN_SNAPSHOTS = 10
            module.REPLAY_POINTS = 10
            module.replay_point = replay_point
            module.verify_replays([], {})
        checks = {c["name"]: c for c in module.checks}
        self.assertFalse(checks["replay_checksums"]["ok"])
        self.assertIn("s4", checks["replay_checksums"]["detail"])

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


def load_verdict(directory):
    spec = importlib.util.spec_from_file_location(
        "soak_verdict", Path(__file__).with_name("verdict.py")
    )
    module = importlib.util.module_from_spec(spec)
    with patch.object(sys, "argv", ["verdict.py", str(directory)]), \
            patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "soak"}):
        spec.loader.exec_module(module)
    return module


UUID_A = "11111111-1111-1111-1111-111111111111"


class CanonicalDigestTest(unittest.TestCase):
    """Framing noise must not move the digest; payload must. The noise list
    was proven on real streams: a relayed copy rewrites positions, server
    ids, Xids, env blocks, commit stamps and decoder trailers, while row
    images stay verbatim (vfy1: 5066/5066 origin==relay, 10676/10676
    origin==capture)."""

    def module(self):
        with tempfile.TemporaryDirectory() as d:
            return load_verdict(d)

    def stream(self, uuid, gno, noise, tail=""):
        lines = [f"SET @@SESSION.GTID_NEXT= '{uuid}:{gno}'/*!*/;"]
        lines += noise.splitlines()
        lines += ["SET TIMESTAMP=1/*!*/;", "BEGIN", "/*!*/;",
                  "### UPDATE `soak`.`t`", "### WHERE", "###   @1=5",
                  "COMMIT/*!*/;"]
        lines += tail.splitlines()
        return lines

    def test_framing_noise_does_not_move_digest(self):
        m = self.module()
        variants = [
            "# at 4\n#261123  6:40:22 server id 9101  end_log_pos 84 CRC32 0x1 \tQuery",
            "# at 999\n#261124 16:00:00 server id 9202  end_log_pos 1234 CRC32 0x2 \tQuery",
            "SET @@session.pseudo_thread_id=7/*!*/;\n/*!50718 SET TRANSACTION ISOLATION LEVEL READ COMMITTED*//*!*/;\n# original_commit_timestamp=1\n/*!80001 SET @@session.original_commit_timestamp=1*//*!*/;\n/*!80014 SET @@session.original_server_version=80046*//*!*/;",
        ]
        digests = [m.txn_digests(self.stream(UUID_A, 9, v))[UUID_A][9] for v in variants]
        self.assertEqual(digests[0], digests[1])
        self.assertEqual(digests[0], digests[2])

    def test_use_context_line_does_not_move_digest(self):
        # mysqlbinlog emits `use` per in-file db context: a capture that
        # starts mid-stream prints it where the origin's full file suppresses
        # it. a41: A:5583461 diverged across two capture copies solely on
        # `use `soak``; A:3716716 mismatched capture-vs-archive likewise.
        m = self.module()
        clean = m.txn_digests(self.stream(UUID_A, 9, ""))[UUID_A][9]
        used = m.txn_digests(self.stream(UUID_A, 9, "use `soak`/*!*/;"))[UUID_A][9]
        self.assertEqual(clean, used)

    def test_decoder_eof_trailer_does_not_move_digest(self):
        # The last transaction in a file absorbs mysqlbinlog's EOF trailer;
        # the same transaction mid-file carries none (vfy1: relay digest
        # drifted on src-a/mysql-bin.000241's tail txn).
        m = self.module()
        tail = "# End of log file\n/*!50003 SET COMPLETION_TYPE=@OLD_COMPLETION_TYPE*/;\n/*!50530 SET @@SESSION.PSEUDO_SLAVE_MODE=0*/;"
        clean = m.txn_digests(self.stream(UUID_A, 9, "n"))[UUID_A][9]
        dirty = m.txn_digests(self.stream(UUID_A, 9, "n", tail))[UUID_A][9]
        self.assertEqual(clean, dirty)

    def test_row_image_value_containing_server_id_moves_digest(self):
        # mysqlbinlog prints row images as '###   @2=...'. A payload whose
        # text contains "server id" was matched by the header-comment filter
        # and dropped, so two different values digested identically.
        m = self.module()
        def payload(value):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    "### UPDATE `soak`.`t`", "### WHERE", "###   @1=5",
                    f"###   @2='{value}'", "COMMIT/*!*/;"]
        a = m.txn_digests(payload("server id A"))[UUID_A][9]
        b = m.txn_digests(payload("server id B"))[UUID_A][9]
        self.assertNotEqual(a, b)

    def test_row_image_text_matching_noise_patterns_is_still_payload(self):
        # Header-noise patterns (commit_timestamp, the decoder's own phrasing)
        # also appear inside row values. Filtering a row-image line on them
        # made two different payloads digest identically.
        m = self.module()
        def payload(value):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    "### UPDATE `soak`.`t`", "### WHERE", "###   @1=5",
                    f"###   @2='{value}'", "COMMIT/*!*/;"]
        for prefix in ("commit_timestamp", "added by mysqlbinlog"):
            with self.subTest(prefix=prefix):
                a = m.txn_digests(payload(f"{prefix} A"))[UUID_A][9]
                b = m.txn_digests(payload(f"{prefix} B"))[UUID_A][9]
                self.assertNotEqual(a, b)

    def test_ddl_statement_is_payload_even_with_decoder_text(self):
        # Two CREATE TABLE statements differing only in the column type, each
        # carrying COMMENT='added by mysqlbinlog'. The unanchored decoder
        # pattern dropped the whole statement, so they digested identically.
        m = self.module()
        def ddl(column):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    "use `soak`/*!*/;",
                    f"CREATE TABLE `t` (id {column}) COMMENT='added by mysqlbinlog'/*!*/;",
                    "COMMIT/*!*/;"]
        self.assertNotEqual(m.txn_digests(ddl("INT"))[UUID_A][9],
                            m.txn_digests(ddl("BIGINT"))[UUID_A][9])

    def test_decoder_automatic_tail_does_not_move_digest(self):
        # mysqlbinlog ends a captured file with GTID_NEXT='AUTOMATIC' added by
        # itself. The transaction is mid-file in the archive, so keeping the
        # line made every file-tail transaction mismatch.
        m = self.module()
        clean = m.txn_digests(self.stream(UUID_A, 9, "n"))[UUID_A][9]
        tail = "SET @@SESSION.GTID_NEXT= 'AUTOMATIC' /* added by mysqlbinlog */ /*!*/;"
        self.assertEqual(clean, m.txn_digests(self.stream(UUID_A, 9, "n", tail))[UUID_A][9])

    def test_rename_target_and_index_on_carry_the_default_database(self):
        # RENAME TABLE common_db.t TO t2 moves into the default schema, and
        # CREATE INDEX ... ON t creates on it; only the first table token was
        # inspected, so db1 and db2 digested identically.
        m = self.module()
        def stmt(db, sql):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    f"use `{db}`/*!*/;", sql, "COMMIT/*!*/;"]
        for sql in ("RENAME TABLE common_db.t TO t2/*!*/;",
                    "CREATE INDEX idx ON t (id)/*!*/;"):
            with self.subTest(sql=sql):
                self.assertNotEqual(
                    m.txn_digests(stmt("db1", sql))[UUID_A][9],
                    m.txn_digests(stmt("db2", sql))[UUID_A][9])

    def test_if_exists_guard_and_like_template(self):
        # DROP TABLE IF EXISTS a: the guard is not the table name, so a
        # qualified drop must not depend on whether `use` was echoed. And
        # CREATE TABLE x LIKE template copies a table, so an unqualified
        # template resolves through the default schema.
        m = self.module()
        def dg(db, sql, use=True):
            lines = [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;"]
            if use:
                lines.append(f"use `{db}`/*!*/;")
            return m.txn_digests(lines + [sql, "COMMIT/*!*/;"])[UUID_A][9]
        drop = "DROP TABLE IF EXISTS soak.ddl_0/*!*/;"
        self.assertEqual(dg("soak", drop, use=True), dg("soak", drop, use=False))
        like = "CREATE TABLE common_db.dst LIKE template/*!*/;"
        self.assertNotEqual(dg("db1", like), dg("db2", like))

    def test_multi_table_ddl_and_string_literals(self):
        # DROP TABLE a, b and RENAME TABLE a TO x, b TO y touch every item, and
        # text inside COMMENT='...' is not a table reference. Scanning only the
        # first keyword missed t2, while scanning literals invented a reference
        # that made a mid-file `use` echo look like a schema difference.
        m = self.module()
        def dg(db, sql, use=True):
            lines = [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;"]
            if use:
                lines.append(f"use `{db}`/*!*/;")
            return m.txn_digests(lines + [sql, "COMMIT/*!*/;"] )[UUID_A][9]
        for sql in ("DROP TABLE common_db.t, t2/*!*/;",
                    "RENAME TABLE common_db.t TO common_db.x, t2 TO common_db.y/*!*/;"):
            with self.subTest(sql=sql):
                self.assertNotEqual(dg("db1", sql), dg("db2", sql))
        q = "CREATE TABLE `common_db`.`t` (id INT) COMMENT='index on foo'/*!*/;"
        self.assertEqual(dg("db1", q, use=True), dg("db1", q, use=False))

    def test_lowercase_ddl_and_rename_carry_the_default_database(self):
        m = self.module()
        def stmt(db, sql):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    f"use `{db}`/*!*/;", sql, "COMMIT/*!*/;"]
        for sql in ("create table t (id INT)/*!*/;", "RENAME TABLE t TO t2/*!*/;"):
            with self.subTest(sql=sql):
                self.assertNotEqual(
                    m.txn_digests(stmt("db1", sql))[UUID_A][9],
                    m.txn_digests(stmt("db2", sql))[UUID_A][9])

    def test_unqualified_ddl_carries_the_default_database(self):
        # CREATE TABLE t means db1.t or db2.t depending on the session. With
        # the `use` line dropped, both digested identically.
        m = self.module()
        def ddl(db):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:9'/*!*/;", "BEGIN", "/*!*/;",
                    f"use `{db}`/*!*/;", "CREATE TABLE `t` (id INT)/*!*/;", "COMMIT/*!*/;"]
        self.assertNotEqual(m.txn_digests(ddl("db1"))[UUID_A][9],
                            m.txn_digests(ddl("db2"))[UUID_A][9])

    def test_same_gtid_twice_in_one_file_with_different_payloads_conflicts(self):
        # A file that carries GTID 9 twice with different row images is
        # corrupt evidence, not "the last copy wins".
        m = self.module()
        lines = self.stream(UUID_A, 9, "n")
        lines += [l.replace("@1=5", "@1=6") if "@1=5" in l else l
                  for l in self.stream(UUID_A, 9, "n")]
        conflicts = []
        m.txn_digests(lines, conflicts)
        self.assertEqual(conflicts, [f"{UUID_A}:9"])
        same = self.stream(UUID_A, 9, "n") * 2
        conflicts = []
        m.txn_digests(same, conflicts)
        self.assertEqual(conflicts, [])

    def test_payload_change_moves_digest(self):
        m = self.module()
        lines = self.stream(UUID_A, 9, "noise")
        changed = [l.replace("@1=5", "@1=6") if "@1=5" in l else l for l in lines]
        self.assertNotEqual(m.txn_digests(lines)[UUID_A][9],
                            m.txn_digests(changed)[UUID_A][9])


class EventDigestArgsTest(unittest.TestCase):
    """Source archives now land gzipped (run-soak.sh archive loop); the
    decoder must route .gz through zcat|mysqlbinlog - and keep raw files on
    the direct mysqlbinlog path."""

    def module(self):
        with tempfile.TemporaryDirectory() as d:
            return load_verdict(d)

    def test_gz_archive_decodes_via_zcat_pipe(self):
        m = self.module()
        args = m.event_digest_args("/data/src-a/mysql-bin.000123.gz")
        self.assertEqual(args[args.index("--entrypoint") + 1], "sh")
        self.assertIn("zcat", args[-1])
        self.assertIn("mysqlbinlog -v --base64-output=DECODE-ROWS -", args[-1])

    def test_plain_binlog_decodes_directly(self):
        m = self.module()
        args = m.event_digest_args("/data/src-a/mysql-bin.000123")
        self.assertEqual(args[args.index("--entrypoint") + 1], "mysqlbinlog")
        self.assertNotIn("zcat", " ".join(args))

    def test_archive_files_accepts_gz_suffix(self):
        m = self.module()
        with tempfile.TemporaryDirectory() as arc:
            os.makedirs(os.path.join(arc, "src-a"))
            for n in ("mysql-bin.000001", "mysql-bin.000002.gz", "notes.txt"):
                open(os.path.join(arc, "src-a", n), "w").close()
            m.ARCHIVE_DIR = arc
            self.assertEqual(
                m.archive_files(),
                {"src-a": [os.path.join(arc, "src-a", "mysql-bin.000001"),
                           os.path.join(arc, "src-a", "mysql-bin.000002.gz")]})


class SourceEventCompareTest(unittest.TestCase):
    """verify_source_compare: each captured stream vs the archive of the
    SAME source stream, transaction by transaction."""

    def module(self, archive, captured, explained=None, stream_of=None):
        """archive: {subdir: {path: digestmap}}; captured: {path: digestmap};
        stream_of: {captured_path: 'src-a'|'src-b'} (default all 'src-a')."""
        with tempfile.TemporaryDirectory() as d:
            m = load_verdict(d)
        m.ARCHIVE_DIR = tempfile.mkdtemp()
        m.archive_files = lambda: {n: sorted(fs) for n, fs in archive.items()}
        fake = {p: dm for fs in archive.values() for p, dm in fs.items()}
        fake.update(captured)
        m.file_event_digests = lambda p, conflicts=None: fake[p]
        m.owner_stream = lambda p: (stream_of or {}).get(p, "src-a")
        ordered = [(p, None, None) for p in captured]
        m.verify_source_compare(ordered, explained or {})
        return {c["name"]: c for c in m.checks}

    def test_matching_streams_pass(self):
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16, 3: b"z" * 16}}}
        checks = self.module(arch, cap)
        self.assertTrue(checks["source_event_compare"]["ok"])
        self.assertIn("matched=2/3", checks["source_event_compare"]["detail"])

    def test_missing_unset_archive_fails_closed(self):
        with tempfile.TemporaryDirectory() as d:
            m = load_verdict(d)
        m.ARCHIVE_DIR = ""
        m.verify_source_compare([], {})
        checks = {c["name"]: c for c in m.checks}
        self.assertFalse(checks["source_event_compare"]["ok"])

    def test_intra_file_conflict_fails_the_formal_gate(self):
        # The formal comparator must fail when one file carries the same GTID
        # twice with different payloads, on either side, and must still pass
        # when the repeated copies agree.
        def stub(payload):
            def read(path, conflicts=None):
                if conflicts is not None and payload is not None:
                    conflicts.append(payload)
                return {UUID_A: {1: b"x" * 16}}
            return read
        for side in ("capture", "archive"):
            with self.subTest(side=side), tempfile.TemporaryDirectory() as d:
                m = load_verdict(d)
                m.ARCHIVE_DIR = tempfile.mkdtemp()
                m.archive_files = lambda: {"src-a": ["a/bin.1"]}
                m.file_event_digests = stub(f"{UUID_A}:1") if side == "archive" else stub(None)
                if side == "capture":
                    m.file_event_digests = stub(f"{UUID_A}:1")
                m.owner_stream = lambda path: "src-a"
                m.verify_source_compare([("c/bin.1", None, None)], {})
                checks = {c["name"]: c for c in m.checks}
                self.assertFalse(checks["source_event_compare"]["ok"], checks["source_event_compare"]["detail"])
                self.assertIn("divergent", checks["source_event_compare"]["detail"])
        with tempfile.TemporaryDirectory() as d:
            m = load_verdict(d)
            m.ARCHIVE_DIR = tempfile.mkdtemp()
            m.archive_files = lambda: {"src-a": ["a/bin.1"]}
            m.file_event_digests = stub(None)
            m.owner_stream = lambda path: "src-a"
            m.verify_source_compare([("c/bin.1", None, None)], {})
            self.assertTrue({c["name"]: c for c in m.checks}["source_event_compare"]["ok"])

    def test_row_value_text_matching_noise_is_a_mismatch(self):
        # End to end through the real digest and the real comparison: two
        # payloads that differ only inside a row value whose text matches a
        # header-noise pattern must report a mismatch.
        def payload(value):
            return [f"SET @@SESSION.GTID_NEXT= '{UUID_A}:1'/*!*/;", "BEGIN", "/*!*/;",
                    "### UPDATE `soak`.`t`", "### WHERE", "###   @1=5",
                    f"###   @2='{value}'", "COMMIT/*!*/;"]
        for prefix in ("commit_timestamp", "added by mysqlbinlog"):
            with self.subTest(prefix=prefix), tempfile.TemporaryDirectory() as d:
                m = load_verdict(d)
                m.ARCHIVE_DIR = tempfile.mkdtemp()
                m.archive_files = lambda: {"src-a": ["a/bin.1"]}
                arch = m.txn_digests(payload(f"{prefix} A"))
                cap = m.txn_digests(payload(f"{prefix} B"))
                m.file_event_digests = lambda path, conflicts=None: arch if path == "a/bin.1" else cap
                m.owner_stream = lambda path: "src-a"
                m.verify_source_compare([("c/bin.1", None, None)], {})
                checks = {c["name"]: c for c in m.checks}
                self.assertFalse(checks["source_event_compare"]["ok"])
                self.assertIn("mismatch=[", checks["source_event_compare"]["detail"])

    def test_payload_mismatch_fails(self):
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"y" * 16}}}
        self.assertFalse(self.module(arch, cap)["source_event_compare"]["ok"])

    def test_archive_gtid_missing_from_capture_fails(self):
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16}}}
        checks = self.module(arch, cap)
        self.assertFalse(checks["source_event_compare"]["ok"])
        self.assertIn("missing=[", checks["source_event_compare"]["detail"])

    def test_explained_missing_is_not_a_loss(self):
        # Pre-join archive history was committed before the task attached:
        # never captured, legitimately (same rule as gtid_no_gap).
        from gtid_intervals import Intervals
        iv = Intervals(); iv.update(range(1, 3))
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {3: b"z" * 16}}}
        checks = self.module(arch, cap, explained={UUID_A: iv})
        self.assertTrue(checks["source_event_compare"]["ok"])

    def test_gtid_only_in_one_archive_stream_is_still_required(self):
        # src-b's archive holds txn 1 only, src-a's holds 1 and 2. Collecting
        # archive maps by uuid kept the last stream's transactions, so capture
        # with just txn 1 passed although txn 2 was never captured.
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16}}},
                "src-b": {"b/bin.1": {UUID_A: {1: b"x" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16}}}
        checks = self.module(arch, cap)
        self.assertFalse(checks["source_event_compare"]["ok"])
        self.assertIn("missing=[", checks["source_event_compare"]["detail"])

    def test_divergent_copies_within_one_stream_fail(self):
        # One GTID, two different payloads inside ONE stream — evidence
        # inconsistency, never averageable to a pass.
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16}},
               "c/bin.2": {UUID_A: {1: b"y" * 16}}}
        checks = self.module({"src-a": {"a/bin.1": {}}}, cap)
        self.assertFalse(checks["source_event_compare"]["ok"])
        self.assertIn("divergent", checks["source_event_compare"]["detail"])

    def test_cross_stream_payload_drift_is_not_divergence(self):
        # replica_exec_mode=IDEMPOTENT legitimately rewrites a relayed
        # INSERT into UPDATE on a duplicate (vfy1: A:3373375). The same
        # GTID may therefore digest differently in the two streams; each
        # captured copy is judged only against ITS OWN stream's archive.
        cap = {"c/bin.1": {UUID_A: {1: b"y" * 16}}}
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16}}},
                "src-b": {"b/bin.9": {UUID_A: {1: b"y" * 16}}}}
        checks = self.module(arch, cap, stream_of={"c/bin.1": "src-b"})
        self.assertTrue(checks["source_event_compare"]["ok"])
        self.assertIn("matched=1/1", checks["source_event_compare"]["detail"])

    def test_gtid_captured_via_peer_stream_is_not_missing(self):
        # Task attached to src-a sees B's txn only as relayed: it is in
        # cap[src-a] but not cap[src-b]. arch[src-b]'s origin copy is still
        # covered — "missing" means absent from EVERY captured stream.
        arch = {"src-b": {"b/bin.9": {UUID_A: {1: b"y" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"y" * 16}}}
        checks = self.module(arch, cap, stream_of={"c/bin.1": "src-a"})
        self.assertTrue(checks["source_event_compare"]["ok"])

    def test_unattributed_capture_fails_closed(self):
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16}}}
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16}}}}
        checks = self.module(arch, cap, stream_of={"c/bin.1": None})
        self.assertFalse(checks["source_event_compare"]["ok"])
        self.assertIn("unattributed", checks["source_event_compare"]["detail"])

    def test_coverage_below_threshold_fails(self):
        arch = {"src-a": {"a/bin.1": {UUID_A: {1: b"x" * 16}}}}
        cap = {"c/bin.1": {UUID_A: {1: b"x" * 16, 2: b"y" * 16, 3: b"z" * 16}}}
        with tempfile.TemporaryDirectory() as d:
            m = load_verdict(d)
        m.ARCHIVE_DIR = tempfile.mkdtemp(); m.ARCHIVE_COVERAGE = 0.9
        m.archive_files = lambda: {"src-a": ["a/bin.1"]}
        fake = dict(arch["src-a"]) | dict(cap)
        m.file_event_digests = lambda p, conflicts=None: fake[p]
        m.owner_stream = lambda p: "src-a"
        m.verify_source_compare([(p, None, None) for p in cap], {})
        checks = {c["name"]: c for c in m.checks}
        self.assertFalse(checks["source_event_compare"]["ok"])
        self.assertIn("coverage=0.333", checks["source_event_compare"]["detail"])


if __name__ == "__main__":
    unittest.main()
