#!/usr/bin/env python3
# input: verdict.py, run windows, health samples and fault windows
# output: checks missing or fully exempted health minutes fail closed
# pos: offline regression for H1 health evidence coverage
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


class HealthVerdictTest(unittest.TestCase):
    def verdict(self, rows, window="0\t180\n", injections=""):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if window is not None:
                (root / "run-window.tsv").write_text(window)
            (root / "health.tsv").write_text(rows)
            (root / "injections.tsv").write_text(injections)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            module.verify_health()
            return {check["name"]: check for check in module.checks}["healthy_minutes"]

    def test_each_eligible_minute_has_a_healthy_sample(self):
        self.assertTrue(self.verdict("0\t200\t0\tRUNNING\n60\t200\t0\tRUNNING\n"
                                     "120\t200\t0\tRUNNING\n")["ok"])

    def test_missing_minutes_or_window_fail(self):
        for rows, window in (("0\t200\t0\tRUNNING\n", "0\t180\n"),
                             ("0\t200\t0\tRUNNING\n60\t200\t0\tRUNNING\n"
                              "120\t200\t0\tRUNNING\n", None)):
            with self.subTest(window=window):
                self.assertFalse(self.verdict(rows, window)["ok"])

    def test_entirely_exempted_run_is_not_a_pass(self):
        self.assertFalse(self.verdict("0\t200\t0\tRUNNING\n", injections=
                                      "1\tnetem\t\t0\t180\tSTABLE\n")["ok"])

    def test_fault_minutes_are_excluded_but_other_minutes_are_required(self):
        check = self.verdict("0\t200\t0\tRUNNING\n60\t200\t0\tRUNNING\n",
                             window="0\t300\n",
                             injections="1\tnetem\t\t120\t130\tSTABLE\n")
        self.assertTrue(check["ok"])
        self.assertIn("2/2", check["detail"])

    def test_malformed_health_rows_fail(self):
        rows = "0\t200\t0\tRUNNING\n60\t200\t0\tRUNNING\n120\t200\t0\tRUNNING\n"
        self.assertFalse(self.verdict(rows + "121\t200\n")["ok"])


if __name__ == "__main__":
    unittest.main()
