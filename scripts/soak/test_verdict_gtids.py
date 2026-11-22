#!/usr/bin/env python3
# input: verdict.py and synthetic ordered GTID captures
# output: checks gaps, duplicate ownership, relay overlap and event order
# pos: offline regression for soak GTID comparisons
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
import io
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
UUID_B = "22222222-2222-2222-2222-222222222222"


class FakeBinlogProcess:
    def __init__(self, output, returncode=0):
        class StreamingOnly(io.StringIO):
            def read(self, *args, **kwargs):
                raise AssertionError("mysqlbinlog output must be streamed")

        self.stdout = StreamingOnly(output)
        self.returncode = returncode

    def __enter__(self):
        return self

    def __exit__(self, *args):
        self.stdout.close()

    def wait(self):
        return self.returncode


class GTIDVerdictTest(unittest.TestCase):
    def test_malformed_gtid_sets_are_rejected(self):
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        for value in ("bad:1", f"{UUID}:0", f"{UUID}:3-1", f"{UUID}:1:bad",
                      f"{UUID}:1\njunk"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                module.gtid_set(value)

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
        with patch.object(module.subprocess, "Popen", return_value=FakeBinlogProcess(output)) as popen:
            events, timestamp, prev = module.file_gtids("/unused/binlog/bin.1")
        self.assertEqual(prev[UUID].ranges, [(1, 43_200_000)])
        self.assertIn("--network=none", popen.call_args.args[0])
        self.assertIn("--pull=never", popen.call_args.args[0])
        self.assertIn("--label", popen.call_args.args[0])
        self.assertIn(module.VERDICT_LABEL, popen.call_args.args[0])
        self.assertEqual(events.runs, [(UUID, 1, 2), (UUID, 2, 2)])
        self.assertEqual(timestamp, "240101123456")
        previous = module.file_prev_gtids("/unused/binlog/bin.1")
        self.assertIn(module.VERDICT_LABEL, module.mysqlbinlog("/replay/bin.1"))
        self.assertEqual(previous[UUID].ranges, [(1, 43_200_000)])

    def test_mysqlbinlog_timestamp_is_zero_padded_for_ordering(self):
        # a40: unpadded "2:03:04" -> "2401012304" sorted every single-digit
        # hour into the 10:xx-19:xx range and scrambled the replay order.
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        for raw, padded in (("#240101 2:03:04\n", "240101020304"),
                            ("#240101 22:08:23\n", "240101220823"),
                            ("#240101 0:59:10\n", "240101005910")):
            output = raw + f"SET GTID_NEXT='{UUID}:1';\n"
            with patch.object(module.subprocess, "Popen",
                              return_value=FakeBinlogProcess(output)):
                _, timestamp, _ = module.file_gtids("/unused/binlog/bin.1")
            self.assertEqual(timestamp, padded)
            self.assertEqual(len(timestamp), 12)

    def test_s3_blob_ordering_uses_object_key_basename(self):
        # a40: store blobs are all named binaryData, so same-second files fell
        # back to random object-uuid directory order and replayed newer GTID
        # segments before older ones (restore "Can't find record").
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        older = "/store/objects/7053840b-aaaa/binaryData"
        newer = "/store/objects/8b6611c0-bbbb/binaryData"
        module.S3_NAMES[older] = "mysql-bin.000011"
        module.S3_NAMES[newer] = "mysql-bin.000012"
        self.assertEqual(module.file_seq(older), 11)
        self.assertEqual(module.file_seq(newer), 12)
        series = GtidEvents()
        series.append(UUID, 100)
        ordered = module.chain_order(
            [(newer, series, "240101045100"), (older, series, "240101045100")])
        self.assertEqual(ordered[0][0], older)
        self.assertEqual(ordered[1][0], newer)

    def test_duplicate_capture_superset_orders_before_subset(self):
        # a40: a partial worker segment and the sealed object of the same file
        # share ts and seq; replaying the subset first loses the rows its
        # tail transactions depend on.
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        full = "/w2/data/mysql-bin.000157"
        partial = "/store/objects/aaaa-bbbb/binaryData"
        module.S3_NAMES[partial] = "uuid.mysql-bin.000157"
        whole = GtidEvents()
        whole.append(UUID, 1448464)
        whole.append(UUID, 1484497)
        part = GtidEvents()
        part.append(UUID, 1460183)
        part.append(UUID, 1484497)
        ordered = module.chain_order(
            [(partial, part, "240101031004"), (full, whole, "240101031004")])
        self.assertEqual(ordered[0][0], full)
        self.assertEqual(ordered[1][0], partial)

    def test_failed_mysqlbinlog_is_not_accepted_as_complete_evidence(self):
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        output = f"SET GTID_NEXT='{UUID}:1';\n"
        module.sh = lambda *args, **kwargs: SimpleNamespace(stdout=output, returncode=1)
        with patch.object(module.subprocess, "Popen", return_value=FakeBinlogProcess(output, 1)):
            with self.assertRaises(ValueError):
                module.file_gtids("/unused/binlog/bin.1")

    def verdict(self, segments, source_end=4, source_a=None, source_b=None,
                final=True, initial_b="", live_a=UUID, live_b=UUID_B,
                baseline_gtid=UUID + ":1", injections="", include_order=False, parse_error=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "baseline").mkdir()
            (root / "baseline" / "gtid.txt").write_text(baseline_gtid)
            (root / "baseline" / "source-a-uuid.txt").write_text(UUID)
            (root / "baseline" / "source-b-uuid.txt").write_text(UUID_B)
            if initial_b is not None:
                (root / "baseline" / "source-b-gtid.txt").write_text(initial_b)
            (root / "injections.tsv").write_text(injections)
            if final:
                (root / "snapshots" / "final").mkdir(parents=True)
                (root / "snapshots" / "final" / "gtid_executed.txt").write_text(
                    f"{UUID}:1-{source_end}" if final is True else final
                )
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.check = lambda name, ok, detail="": module.checks.append(
                {"name": name, "ok": bool(ok), "detail": detail}
            )
            files = [str(root / path) for path, *_ in segments]
            events = {}
            for (path, nums, *_), file in zip(segments, files):
                series = GtidEvents()
                if isinstance(nums, range) and nums.step == 1 and nums:
                    series.runs.append((UUID, nums.start, nums.stop - 1))
                else:
                    for number in nums:
                        series.append(UUID, number)
                events[file] = series
            module.collect_files = lambda: files
            module.s3_keys = lambda: ["object"]
            prev_claims = {}
            for (path, *rest), file in zip(segments, files):
                if len(rest) > 1 and rest[1]:
                    claim = Intervals()
                    claim.update(rest[1])
                    prev_claims[file] = {UUID: claim}
            def file_gtids(file):
                if parse_error:
                    raise ValueError("mysqlbinlog failed")
                return events[file], file, prev_claims.get(file, {})
            module.file_gtids = file_gtids
            module.file_prev_gtids = lambda file: {}
            default = f"{UUID}:1-{source_end}"
            a = default if source_a is None else source_a
            b = default if source_b is None else source_b
            def sql(container, query):
                if "SERVER_UUID" in query:
                    return live_a if container == "soak-src-a" else live_b
                return a if container == "soak-src-a" else b
            module.sql = sql
            ordered, _ = module.verify_gtid_chain()
            checks = {check["name"]: check for check in module.checks}
            return (checks, [Path(file).name for file, _, _ in ordered]) if include_order else checks

    def test_parse_cache_reparses_a_changed_file(self):
        # Worker files are read in place and an open tail keeps growing; a
        # tampered file must be re-decoded too. A path-only cache vouched for
        # whatever the first verdict saw, so a changed file kept its old runs.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "baseline").mkdir()
            (root / "baseline" / "gtid.txt").write_text(f"{UUID}:1\n")
            segment = root / "w1" / "bin.1"
            segment.parent.mkdir()
            segment.write_bytes(b"x" * 10)
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.collect_files = lambda: [str(segment)]
            module.s3_keys = lambda: ["object"]
            module.file_prev_gtids = lambda file: {}
            module.sql = lambda container, query: f"{UUID}:1-4"
            decoded = []

            def file_gtids(file):
                decoded.append(file)
                series = GtidEvents()
                series.runs.append((UUID, 1, 2 if segment.stat().st_size == 10 else 4))
                return series, "261101000000", {}
            module.file_gtids = file_gtids
            module.verify_gtid_chain()
            module.verify_gtid_chain()
            self.assertEqual(1, len(decoded), "an unchanged file is served from the cache")
            with open(segment, "ab") as fh:
                fh.write(b"y" * 5)
            module.checks.clear()
            ordered, _ = module.verify_gtid_chain()
            self.assertEqual(2, len(decoded), "a grown file must be re-decoded")
            self.assertEqual([(UUID, 1, 4)], ordered[0][1].runs)

    def test_internal_gap_is_not_excused_as_lag(self):
        checks = self.verdict([("a/bin.1", [1, 2, 4])])
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_segment_parse_failure_fails_verdict(self):
        checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], parse_error=True)
        self.assertFalse(checks["gtid_files_parse"]["ok"])
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_missing_tail_is_not_excused_by_small_capture_lag(self):
        checks = self.verdict([("a/bin.1", [1, 2, 3])], source_end=4)
        self.assertTrue(checks["gtid_capture_lag"]["ok"])
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_fault_record_does_not_excuse_missing_transactions(self):
        target = f"prefix/{UUID}/mysql-bin.2"
        checks = self.verdict(
            [(f"{UUID}/mysql-bin.1", [1]), (f"{UUID}/mysql-bin.3", [3, 4])],
            injections=f"1\tminio-delete\t{target}\t1\t2\tI6_MISSING_OBJECT\n",
        )
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_fault_record_does_not_exclude_a_present_segment_from_replay(self):
        target = f"prefix/{UUID}/mysql-bin.2"
        _, ordered = self.verdict(
            [(f"{UUID}/mysql-bin.1", [1]), (f"{UUID}/mysql-bin.2", [2, 3, 4])],
            injections=f"1\tminio-tamper\t{target}\t1\t2\tOBJECT_CORRUPT\n",
            include_order=True,
        )
        self.assertIn("mysql-bin.2", ordered)

    def test_missing_source_or_final_gtids_fails_closed(self):
        for options in ({"source_a": ""}, {"source_b": ""}, {"final": False},
                        {"source_a": "bad:1"}, {"source_b": "bad:1"}, {"final": "bad:1"}):
            with self.subTest(options=options):
                checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], **options)
                self.assertFalse(checks["committed_gtids"]["ok"])

    def test_empty_or_malformed_baseline_fails(self):
        for baseline in ("", "bad:1"):
            with self.subTest(baseline=baseline):
                checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], baseline_gtid=baseline)
                self.assertFalse(checks["baseline_gtids"]["ok"])

    def test_entirely_uncaptured_new_source_uuid_fails(self):
        executed = f"{UUID}:1-4,{UUID_B}:1-3"
        checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], source_a=executed,
                              source_b=executed, initial_b=f"{UUID_B}:1-2")
        self.assertFalse(checks["gtid_no_gap"]["ok"])
        self.assertIn(UUID_B, checks["gtid_no_gap"]["detail"])

    def test_preexisting_replica_uuid_is_not_a_gap(self):
        executed = f"{UUID}:1-4,{UUID_B}:1-2"
        checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], source_a=executed,
                              source_b=executed, initial_b=f"{UUID_B}:1-2")
        self.assertTrue(checks["gtid_no_gap"]["ok"])
        self.assertTrue(checks["initial_source_gtids"]["ok"])

    def test_missing_initial_replica_evidence_fails(self):
        checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], initial_b=None)
        self.assertFalse(checks["initial_source_gtids"]["ok"])

    def test_replica_initial_set_does_not_excuse_new_source_a_gtids(self):
        initial = f"{UUID}:1-4,{UUID_B}:1-2"
        checks = self.verdict([("a/bin.1", [1, 4])], initial_b=initial)
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_changed_or_unreadable_source_identity_fails(self):
        for options in ({"live_a": UUID_B}, {"live_b": UUID}, {"live_b": ""}):
            with self.subTest(options=options):
                checks = self.verdict([("a/bin.1", [1, 2, 3, 4])], **options)
                self.assertFalse(checks["source_identity"]["ok"])

    def test_same_directory_duplicate_is_not_relay(self):
        checks = self.verdict([("a/bin.1", [1, 2]), ("a/bin.2", [2, 3, 4])])
        self.assertFalse(checks["gtid_no_overlap"]["ok"])

    def test_cross_directory_relay_is_not_overlap(self):
        checks = self.verdict([("a/bin.1", [1, 2]), ("b/bin.1", [1, 2, 3, 4])])
        self.assertTrue(checks["gtid_no_overlap"]["ok"])

    def test_reordered_gtid_runs_are_diagnostic_not_a_gate(self):
        # ck0024: relayed/parallel-apply content legitimately reorders GTIDs;
        # the count is reported but cannot fail on its own.
        checks = self.verdict([("a/bin.1", [1, 3]), ("a/bin.2", [2, 4])])
        self.assertTrue(checks["gtid_chain_satisfiable"]["ok"],
                        checks["gtid_chain_satisfiable"]["detail"])
        self.assertIn("reordered_runs=1", checks["gtid_chain_satisfiable"]["detail"])

    def test_forged_prev_gtids_claim_fails(self):
        checks = self.verdict([("a/bin.1", [1, 2, 3, 4], [50, 60])])
        self.assertFalse(checks["gtid_chain_satisfiable"]["ok"])

    def test_uncovered_prev_gtids_claim_fails(self):
        checks = self.verdict([("a/bin.1", [1]), ("a/bin.3", [4, 5, 6], [2, 3])],
                              source_end=6)
        self.assertFalse(checks["gtid_chain_satisfiable"]["ok"])
        self.assertFalse(checks["gtid_no_gap"]["ok"])

    def test_baseline_prev_gtids_claim_is_explained(self):
        # ck0026: pre-join history recorded in the baseline is explained loss —
        # e.g. a relay uuid's bootstrap txns asserted by files in a peer-source
        # dir where dir-owner attribution cannot apply.
        checks = self.verdict([("a/bin.2", [2, 3, 4], [1])])
        self.assertTrue(checks["gtid_chain_satisfiable"]["ok"],
                        checks["gtid_chain_satisfiable"]["detail"])

    def test_production_scale_contiguous_gtids_do_not_expand(self):
        checks = self.verdict([("a/bin.1", range(1, 43_200_001))], source_end=43_200_000)
        for name in ("gtid_no_gap", "gtid_no_extra", "gtid_no_overlap",
                     "gtid_capture_lag", "gtid_chain_satisfiable"):
            self.assertTrue(checks[name]["ok"], checks[name]["detail"])

    def test_s3_listing_follows_continuation_token(self):
        # ck0023: a bucket past one page truncates; the token must be followed
        # or the object evidence fails closed as "cannot list objects".
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        page1 = ("<ListBucketResult><Key>a</Key><IsTruncated>true</IsTruncated>"
                 "<NextContinuationToken>tok</NextContinuationToken></ListBucketResult>")
        page2 = "<ListBucketResult><Key>b</Key><IsTruncated>false</IsTruncated></ListBucketResult>"
        calls = []
        def run(args, **kwargs):
            calls.append(args[-1])
            return SimpleNamespace(stdout=page2 if "continuation-token" in args[-1] else page1,
                                   returncode=0)
        with patch.object(module.subprocess, "run", side_effect=run):
            self.assertEqual(module.s3_keys(), ["a", "b"])
        self.assertIn("continuation-token=tok", calls[1])

    def test_s3_listing_stops_on_missing_token(self):
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", "/unused"]):
            spec.loader.exec_module(module)
        page = "<ListBucketResult><Key>a</Key><IsTruncated>true</IsTruncated></ListBucketResult>"
        with patch.object(module.subprocess, "run",
                          return_value=SimpleNamespace(stdout=page, returncode=0)):
            self.assertIsNone(module.s3_keys())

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
            reorders = re.search(r"reordered_runs=(\d+)",
                               checks["gtid_chain_satisfiable"]["detail"])
            self.assertEqual(int(reorders.group(1)), regress)


if __name__ == "__main__":
    unittest.main()
