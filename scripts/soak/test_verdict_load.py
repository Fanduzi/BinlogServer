#!/usr/bin/env python3
# input: verdict.py, load summaries, run windows and injection records
# output: checks throughput and duration cannot pass using fault-window arithmetic
# pos: offline regression for the H1 load evidence gate
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


class LoadVerdictTest(unittest.TestCase):
    def verdict(self, summary, window="0\t100\n", injections="", rotations="0\n90\n"):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if window is not None:
                (root / "run-window.tsv").write_text(window)
            (root / "load.log").write_text(summary)
            (root / "injections.tsv").write_text(injections)
            (root / "rotations.tsv").write_text(rotations)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.TPS_MIN = 500
            module.MIN_DURATION_SEC = 100
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            module.verify_load_rotate()
            return {check["name"]: check for check in module.checks}

    def test_complete_run_at_threshold_passes(self):
        checks = self.verdict("[load] done committed=50000 failed=0 elapsed=100s avg=500 tps\n")
        self.assertTrue(checks["tps"]["ok"])
        self.assertTrue(checks["duration"]["ok"])

    def test_fault_windows_do_not_inflate_throughput(self):
        checks = self.verdict("[load] done committed=30000 failed=1 elapsed=100s avg=300 tps\n",
                              injections="1\tnetcut\t\t0\t50\tDUMP_STALLED\n")
        self.assertFalse(checks["tps"]["ok"])

    def test_short_zero_or_unverifiable_runs_fail(self):
        for summary, window in (("[load] done committed=50000 failed=0 elapsed=50s avg=1000 tps\n", "0\t100\n"),
                                ("[load] done committed=0 failed=0 elapsed=0s avg=0 tps\n", "0\t100\n"),
                                ("[load] done committed=100000 failed=0 elapsed=200s avg=500 tps\n", "0\t100\n"),
                                ("[load] done committed=50000 failed=0 elapsed=100s avg=500 tps\n" * 2, "0\t100\n"),
                                ("[load] done committed=50000 failed=0 elapsed=100s avg=500 tps\n", None)):
            with self.subTest(summary=summary, window=window):
                checks = self.verdict(summary, window)
                self.assertFalse(checks["duration"]["ok"])

    def test_rotation_evidence_covers_the_entire_run(self):
        summary = "[load] done committed=500000 failed=0 elapsed=1000s avg=500 tps\n"
        self.assertTrue(self.verdict(summary, "0\t1000\n",
                                     rotations="0\n240\n480\n720\n960\n")["rotation"]["ok"])
        for rotations in ("0\n240\n", "0\n320\n640\n960\n",
                          "240\n0\n480\n720\n960\n", "0\ninvalid\n960\n"):
            with self.subTest(rotations=rotations):
                self.assertFalse(self.verdict(summary, "0\t1000\n",
                                              rotations=rotations)["rotation"]["ok"])


if __name__ == "__main__":
    unittest.main()
