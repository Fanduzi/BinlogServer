#!/usr/bin/env python3
# input: verdict.py with synthetic snapshot plans, GTID snapshots and replay outcomes
# output: checks that missing snapshots, lossy replays and invalid checksums fail closed
# pos: offline regression for soak replay evidence, without Docker or MySQL
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


GTID = "11111111-1111-1111-1111-111111111111:1-2"


class ReplayVerdictTest(unittest.TestCase):
    def verdict(self, plan, records, outcome, gtid=GTID, minimum=1):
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
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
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
