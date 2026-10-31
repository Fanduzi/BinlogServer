#!/usr/bin/env python3
# input: verdict.py and synthetic ordered GTID captures
# output: checks gaps, duplicate ownership, relay overlap and event order
# pos: offline regression for soak GTID comparisons
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import random
import re
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from gtid_intervals import GtidEvents, Intervals


UUID = "11111111-1111-1111-1111-111111111111"


class GTIDVerdictTest(unittest.TestCase):
    def test_mysqlbinlog_parser_preserves_event_order_and_header_ranges(self):
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        output = (f"# Previous-GTIDs\n# {UUID}:1-43200000\n"
                  f"#240101 12:34:56\nSET GTID_NEXT='{UUID}:1';\n"
                  f"SET GTID_NEXT='{UUID}:2';\nSET GTID_NEXT='{UUID}:2';\n")
        module.sh = lambda *args, **kwargs: SimpleNamespace(stdout=output, returncode=0)
        events, timestamp = module.file_gtids("/unused/binlog/bin.1")
        self.assertEqual(events.runs, [(UUID, 1, 2), (UUID, 2, 2)])
        self.assertEqual(timestamp, "240101123456")
        previous = module.file_prev_gtids("/unused/binlog/bin.1")
        self.assertEqual(previous[UUID].ranges, [(1, 43_200_000)])

    def verdict(self, segments, source_end=4):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "baseline").mkdir()
            (root / "baseline" / "gtid.txt").write_text(UUID + ":1")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            files = [str(root / path) for path, _ in segments]
            events = {}
            for (path, nums), file in zip(segments, files):
                series = GtidEvents()
                if isinstance(nums, range) and nums.step == 1 and nums:
                    series.runs.append((UUID, nums.start, nums.stop - 1))
                else:
                    for number in nums:
                        series.append(UUID, number)
                events[file] = series
            module.collect_files = lambda: files
            module.s3_keys = lambda: ["object"]
            module.file_gtids = lambda file: (events[file], file)
            module.file_prev_gtids = lambda file: {}
            module.sql = lambda *args: f"{UUID}:1-{source_end}"
            module.verify_gtid_chain()
            return {check["name"]: check for check in module.checks}

    def test_internal_gap_is_not_excused_as_lag(self):
        checks = self.verdict([("a/bin.1", [1, 2, 4])])
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_same_directory_duplicate_is_not_relay(self):
        checks = self.verdict([("a/bin.1", [1, 2]), ("a/bin.2", [2, 3, 4])])
        self.assertFalse(checks["gtid_no_overlap"]["ok"])

    def test_cross_directory_relay_is_not_overlap(self):
        checks = self.verdict([("a/bin.1", [1, 2]), ("b/bin.1", [1, 2, 3, 4])])
        self.assertTrue(checks["gtid_no_overlap"]["ok"])

    def test_regressing_gtid_order_fails(self):
        checks = self.verdict([("a/bin.1", [1, 3]), ("a/bin.2", [2, 4])])
        self.assertFalse(checks["gtid_monotone_files"]["ok"])

    def test_production_scale_contiguous_gtids_do_not_expand(self):
        checks = self.verdict([("a/bin.1", range(1, 43_200_001))], source_end=43_200_000)
        for name in ("gtid_no_gap", "gtid_no_extra", "gtid_no_overlap",
                     "gtid_capture_lag", "gtid_monotone_files"):
            self.assertTrue(checks[name]["ok"], checks[name]["detail"])

    def test_compact_counts_match_per_event_reference(self):
        rng = random.Random(27)
        for _ in range(100):
            segments = [(f"{directory}/bin.{index}", [rng.randint(1, 12) for _ in range(12)])
                        for directory in ("a", "b") for index in (1, 2)]
            seen, per_dir, dupes, relayed, last, regress = set(), {}, 0, 0, 0, 0
            for path, nums in segments:
                directory = path.split("/")[0]
                seen_here = per_dir.setdefault(directory, set())
                for number in nums:
                    if number in seen:
                        if number in seen_here:
                            dupes += 1
                        else:
                            relayed += 1
                    seen.add(number)
                    seen_here.add(number)
                    if number < last:
                        regress += 1
                    last = max(last, number)
            checks = self.verdict(segments, source_end=12)
            overlap = checks["gtid_no_overlap"]["detail"]
            self.assertEqual(tuple(map(int, re.findall(r"\d+", overlap))), (dupes, relayed))
            self.assertEqual(int(checks["gtid_monotone_files"]["detail"].split()[0]), regress)


if __name__ == "__main__":
    unittest.main()
