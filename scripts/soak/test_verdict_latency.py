#!/usr/bin/env python3
# input: verdict.py and synthetic lag.tsv series with a run window
# output: checks missing, sparse, over-bound and uncaught capture latency fails
# pos: offline regression for the H1 source-latency evidence gate
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

UUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"


class LatencyVerdictTest(unittest.TestCase):
    def verdict(self, lag, injections="", window="0\t200\n"):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if window is not None:
                (root / "run-window.tsv").write_text(window)
            if lag is not None:
                (root / "lag.tsv").write_text(lag)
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
            module.verify_source_latency()
            return {check["name"]: check for check in module.checks}

    def series(self, count=20, caught=0, uncaught=(), marks=()):
        rows = []
        for i in range(count):
            t = i * 10
            src = f"{UUID}:1-{100 + i * 10}"
            ck = "?" if i in marks else f"{UUID}:1-{80 + i * 10 + caught}"
            if i in uncaught:
                ck = f"{UUID}:1-5"
            rows.append(f"{t}\tsrc-a\t{src}\t{ck}")
        return "\n".join(rows) + "\n"

    def test_bounded_catchup_passes(self):
        # checkpoint trails source by ~20s then covers it: latency <= 120.
        self.assertTrue(self.verdict(self.series())["source_latency_bounded"]["ok"])

    def test_missing_or_sparse_evidence_fails(self):
        for lag, window in ((None, "0\t200\n"), ("", "0\t200\n"),
                            (self.series(count=10), "0\t200\n"),
                            (self.series(), "0\t2000\n"), (self.series(), None)):
            with self.subTest(lag=lag is None, window=window):
                self.assertFalse(self.verdict(lag, window=window)
                                 ["source_latency_bounded"]["ok"])

    def test_uncaught_sample_far_from_end_fails(self):
        # ck frozen at 1-5 forever; t=0 is 200s from end > 120s bound.
        self.assertFalse(self.verdict(self.series(uncaught=range(20)))
                         ["source_latency_bounded"]["ok"])

    def test_over_bound_catchup_fails(self):
        # source jumps ahead at t=0, checkpoint needs 150s to cover it.
        rows = [f"0\tsrc-a\t{UUID}:1-500\t{UUID}:1-5"]
        for i in range(1, 20):
            ck = f"{UUID}:1-500" if i >= 15 else f"{UUID}:1-5"
            rows.append(f"{i * 10}\tsrc-a\t{UUID}:1-{500 + i * 10}\t{ck}")
        self.assertFalse(self.verdict("\n".join(rows) + "\n")
                         ["source_latency_bounded"]["ok"])

    def test_uncaught_tail_sample_is_censored_not_failed(self):
        # only the last sample (t=190, 10s from end) stays uncovered.
        rows = self.series(uncaught=(19,)).splitlines()
        self.assertTrue(self.verdict("\n".join(rows) + "\n")
                        ["source_latency_bounded"]["ok"])

    def test_fault_window_samples_are_skipped(self):
        # everything uncaught but inside an injection window -> no evaluation,
        # which must fail as "no evaluable sample" rather than silently pass.
        inj = f"1\tnetcut\tsrc\t0\t200\treconnect\n"
        check = self.verdict(self.series(uncaught=range(20)), injections=inj)
        self.assertFalse(check["source_latency_bounded"]["ok"])

    def test_hole_below_checkpoint_max_is_not_coverage(self):
        # Checkpoint reaches sequence 200 but never has 100. Comparing maxima
        # called this covered at t=0 and reported 0s latency; the hole is an
        # uncaptured transaction, so every sample stays uncovered.
        rows = [f"{i * 10}\tsrc-a\t{UUID}:1-100\t{UUID}:1-99:101-200" for i in range(20)]
        check = self.verdict("\n".join(rows) + "\n")["source_latency_bounded"]
        self.assertFalse(check["ok"])

    def test_invalid_rows_do_not_count_toward_coverage(self):
        # 8640 timestamps, one real reading: coverage must count parsed rows,
        # not every row the sampler emitted.
        rows = ["0\tsrc-a\t" + f"{UUID}:1-100" + "\t" + f"{UUID}:1-100"]
        rows += [f"{i * 10}\tsrc-a\t?\t?" for i in range(1, 8640)]
        check = self.verdict("\n".join(rows) + "\n", window="0\t86400\n")["source_latency_bounded"]
        self.assertFalse(check["ok"])
        self.assertIn("incomplete lag samples", check["detail"])

    def test_source_reading_survives_a_failed_checkpoint_read(self):
        # t=10 records source 1-101 while the checkpoint read fails; every
        # later read is 1-100, so 101 never arrives. Dropping the row with the
        # failed read hid the transaction and this series passed.
        rows = []
        for i in range(40):
            t = i * 10
            src = f"{UUID}:1-101" if i == 1 else f"{UUID}:1-100"
            ck = "?" if i == 1 else f"{UUID}:1-100"
            rows.append(f"{t}\tsrc-a\t{src}\t{ck}")
        check = self.verdict("\n".join(rows) + "\n", window="0\t400\n")["source_latency_bounded"]
        self.assertFalse(check["ok"])
        self.assertIn("not captured within 120s", check["detail"])

    def test_checkpoint_read_at_the_bound_counts_without_a_source_reading(self):
        # t=0 source has 101. The t=120 row's checkpoint already covers it but
        # its source read failed, so timing from paired rows only reported
        # 130s and failed a catch-up that met the bound exactly.
        rows = []
        for i in range(40):
            t = i * 10
            if t < 120:
                rows.append(f"{t}\tsrc-a\t{UUID}:1-101\t{UUID}:1-100")
            elif t == 120:
                rows.append(f"{t}\tsrc-a\t?\t{UUID}:1-101")
            else:
                rows.append(f"{t}\tsrc-a\t{UUID}:1-101\t{UUID}:1-101")
        check = self.verdict("\n".join(rows) + "\n", window="0\t400\n")["source_latency_bounded"]
        self.assertTrue(check["ok"], check["detail"])
        self.assertIn("max=120s", check["detail"])

    def test_malformed_rows_fail(self):
        bad = self.series() + f"xx\tsrc-a\t{UUID}:1-9\t{UUID}:1-9\n"
        self.assertFalse(self.verdict(bad)["source_latency_bounded"]["ok"])
        bad = self.series() + f"100\tsrc-a\tnot-a-gtid\t{UUID}:1-9\n"
        self.assertFalse(self.verdict(bad)["source_latency_bounded"]["ok"])


if __name__ == "__main__":
    unittest.main()
