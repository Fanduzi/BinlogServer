#!/usr/bin/env python3
# input: verdict.py and synthetic injection plans and recorded fault windows
# output: checks that missing or malformed planned injections fail the verdict
# pos: offline regression for the soak injection completeness gate
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


class InjectionVerdictTest(unittest.TestCase):
    def verdict(self, plan, recorded):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if plan is not None:
                (root / "injection-plan.tsv").write_text(plan)
            (root / "injections.tsv").write_text(recorded)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.sql = lambda *args, **kwargs: ""
            module.verify_injections()
            return {check["name"]: check for check in module.checks}

    def test_missing_fault_fails_even_if_recorded_findings_pass(self):
        checks = self.verdict("netem\t1\nclock\t1\n", "1\tnetem\t\t1\t2\tSTABLE\n")
        self.assertFalse(checks["injection_plan"]["ok"])
        self.assertIn("clock", checks["injection_plan"]["detail"])

    def test_missing_or_malformed_plan_fails_closed(self):
        for plan in (None, "", "netem\t0\n", "netem\t1\ninvalid\n", "netem\t1\nnetem\t1\n"):
            with self.subTest(plan=plan):
                checks = self.verdict(plan, "1\tnetem\t\t1\t2\tSTABLE\n")
                self.assertFalse(checks["injection_plan"]["ok"])

    def test_complete_plan_passes(self):
        checks = self.verdict(
            "netem\t2\nclock\t1\n",
            "1\tnetem\t\t1\t2\tSTABLE\n2\tclock\t\t3\t4\tSTABLE\n"
            "3\tnetem\t\t5\t6\tSTABLE\n",
        )
        self.assertTrue(checks["injection_plan"]["ok"])
        self.assertTrue(checks["injection_findings"]["ok"])

    def test_unplanned_or_duplicate_injection_fails(self):
        checks = self.verdict(
            "netem\t1\n", "1\tnetem\t\t1\t2\tSTABLE\n2\tclock\t\t3\t4\tSTABLE\n"
        )
        self.assertFalse(checks["injection_plan"]["ok"])

    def test_malformed_or_duplicate_records_fail(self):
        for recorded in (
            "1\tnetem\t\t1\t2\tSTABLE\ntruncated\n",
            "1\tnetem\t\t1\t2\tSTABLE\n1\tnetem\t\t3\t4\tSTABLE\n",
            "1\tnetem\t\t2\t1\tSTABLE\n",
        ):
            with self.subTest(recorded=recorded):
                checks = self.verdict("netem\t1\n", recorded)
                self.assertFalse(checks["injection_plan"]["ok"])


if __name__ == "__main__":
    unittest.main()
