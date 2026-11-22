#!/usr/bin/env python3
# input: verdict.py, synthetic disk rows and copied worker content dirs
# output: checks unbounded, unexplained, sparse and ambiguous disk usage fails
# pos: offline regression for the H1 retention-bounded disk gate
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

SLACK = 4 << 30


class DiskVerdictTest(unittest.TestCase):
    def verdict(self, metrics, collections=1, file_bytes=1000, window="0\t200\n",
                injections=""):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if window is not None:
                (root / "run-window.tsv").write_text(window)
            if metrics is not None:
                (root / "metrics.tsv").write_text(metrics)
            if injections:
                (root / "injections.tsv").write_text(injections)
            for i in range(collections):
                for w in ("soak-w1", "soak-w2"):
                    d = root / "binlog" / f"collection-x{i}" / "workers" / w
                    d.mkdir(parents=True, exist_ok=True)
                    (d / "mysql-bin.000001").write_bytes(b"x" * file_bytes)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            module.verify_disk_growth()
            return {check["name"]: check for check in module.checks}

    def series(self, count=20, du=1000, nodes=("soak-w1", "soak-w2")):
        rows = []
        for i in range(count):
            for node in nodes:
                rows.append(f"{i * 10}\tdisk\t{node}\t{du}")
        return "\n".join(rows) + "\n"

    def test_bounded_usage_passes(self):
        self.assertTrue(self.verdict(self.series())["disk_growth_bounded"]["ok"])

    def test_unexplained_growth_fails(self):
        # du reports 9GiB but only 1000 bytes of real content was copied.
        self.assertFalse(self.verdict(self.series(du=9 << 30))
                         ["disk_growth_bounded"]["ok"])

    def test_missing_or_sparse_evidence_fails(self):
        for metrics, window in ((None, "0\t200\n"), ("", "0\t200\n"),
                                (self.series(count=10), "0\t200\n"),
                                (self.series(), "0\t2000\n"),
                                (self.series(nodes=("soak-w1",)), "0\t200\n"),
                                (self.series(), None)):
            with self.subTest(metrics=metrics is None, window=window):
                self.assertFalse(self.verdict(metrics, window=window)
                                 ["disk_growth_bounded"]["ok"])

    def test_ambiguous_or_missing_collection_fails(self):
        self.assertFalse(self.verdict(self.series(), collections=0)
                         ["disk_growth_bounded"]["ok"])
        self.assertFalse(self.verdict(self.series(), collections=2)
                         ["disk_growth_bounded"]["ok"])

    def test_malformed_and_unknown_rows_fail(self):
        bad = self.series() + "100\tdisk\tsoak-w1\tnotanint\n"
        self.assertFalse(self.verdict(bad)["disk_growth_bounded"]["ok"])
        bad = self.series() + "100\tdisk\tsoak-w9\t1000\n"
        self.assertFalse(self.verdict(bad)["disk_growth_bounded"]["ok"])

    def test_peak_over_bound_fails(self):
        rows = self.series().splitlines()
        rows[5] = f"50\tdisk\tsoak-w1\t{SLACK + (5 << 30)}"
        self.assertFalse(self.verdict("\n".join(rows) + "\n")
                         ["disk_growth_bounded"]["ok"])

    def test_diskfull_window_peak_is_explained_growth(self):
        # t=50 sits inside the diskfull window [40,60+grace]: the fill file is
        # expected and must not trip the peak bound.
        rows = self.series(count=60).splitlines()
        rows[10] = f"50\tdisk\tsoak-w1\t{SLACK + (5 << 30)}"
        injections = "1\tdiskfull\t\t40\t60\tSTABLE\n"
        checks = self.verdict("\n".join(rows) + "\n", window="0\t600\n",
                              injections=injections)
        self.assertTrue(checks["disk_growth_bounded"]["ok"])

    def test_growth_lingering_past_diskfull_grace_fails(self):
        # t=400 is outside the diskfull window's grace [40,360]: unexplained.
        rows = self.series(count=60).splitlines()
        rows[80] = f"400\tdisk\tsoak-w1\t{SLACK + (5 << 30)}"
        injections = "1\tdiskfull\t\t40\t60\tSTABLE\n"
        checks = self.verdict("\n".join(rows) + "\n", window="0\t600\n",
                              injections=injections)
        self.assertFalse(checks["disk_growth_bounded"]["ok"])


if __name__ == "__main__":
    unittest.main()
