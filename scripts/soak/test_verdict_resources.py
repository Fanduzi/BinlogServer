#!/usr/bin/env python3
# input: verdict.py and synthetic resource samples with a run window
# output: checks missing, sparse, malformed and over-cap resource evidence fails
# pos: offline regression for the H1 resource bound and coverage gate
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


class ResourceVerdictTest(unittest.TestCase):
    def verdict(self, metrics, window="0\t200\n"):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if window is not None:
                (root / "run-window.tsv").write_text(window)
            if metrics is not None:
                (root / "metrics.tsv").write_text(metrics)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            module.verify_resources()
            return {check["name"]: check for check in module.checks}

    def samples(self, nodes=("cp", "w1", "w2"), count=20, spike=False, malformed=False):
        rows = []
        for timestamp in range(0, count * 10, 10):
            for node in nodes:
                rss = str(9 << 30) if spike and timestamp == 50 and node == "w1" else "1000000"
                goroutines = "nan" if malformed and timestamp == 50 and node == "w1" else "10"
                rows.append(f"{timestamp}\t{node}\t{goroutines}\t{rss}\t10")
        return "\n".join(rows) + "\n"

    def test_complete_bounded_samples_pass(self):
        self.assertTrue(self.verdict(self.samples())["resource_bounded"]["ok"])

    def test_missing_sparse_or_short_window_fails(self):
        for metrics, window in ((None, "0\t200\n"), (self.samples(nodes=("cp", "w1")), "0\t200\n"),
                                (self.samples(count=10), "0\t200\n"),
                                (self.samples(), "0\t1000\n"), (self.samples(), None)):
            with self.subTest(metrics=metrics is None, window=window):
                self.assertFalse(self.verdict(metrics, window)["resource_bounded"]["ok"])

    def test_any_over_cap_or_malformed_sample_fails(self):
        for metrics in (self.samples(spike=True), self.samples(malformed=True),
                        self.samples() + "200\tw1\t10\n",
                        self.samples() + "200\tw1\t10\t1000000\t10\textra\n"):
            self.assertFalse(self.verdict(metrics)["resource_bounded"]["ok"])

    def test_duplicate_timestamps_do_not_inflate_coverage(self):
        metrics = self.samples(count=1) * 20 + self.samples(count=20).splitlines()[-3] + "\n"
        self.assertFalse(self.verdict(metrics)["resource_bounded"]["ok"])


if __name__ == "__main__":
    unittest.main()
