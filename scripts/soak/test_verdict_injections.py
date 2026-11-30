#!/usr/bin/env python3
# input: verdict.py, topology identity, injection plans and recorded fault windows
# output: checks invalid topology or missing and malformed injections fail the verdict
# pos: offline regression for the soak scope and injection completeness gates
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch



def inspect_json(root, container_id, named_volume=False, work=None, network="binlog-soak_soaknet",
                 image="mysql:8.0", name="/soak-restore", cmd=None):
    mounts = [{"Type": "bind", "Source": str(work or root), "Destination": "/work"},
              {"Type": "volume", "Name": "f" * 64, "Destination": "/var/lib/mysql"}]
    if named_volume:
        mounts.append({"Type": "volume", "Name": "src-a-data", "Destination": "/data"})
    return json.dumps([{"Id": container_id, "Name": name,
                        "Config": {"Image": image, "Cmd": cmd or ["--server-id=9301"]},
                        "Mounts": mounts,
                        "NetworkSettings": {"Networks": {network: {}}}}])

class InjectionVerdictTest(unittest.TestCase):
    def verdict(self, plan, recorded, profile="smoke", findings="", events="",
                task_id="1", sql_unavailable=False, appmetrics="", lag=""):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if plan is not None:
                (root / "injection-plan.tsv").write_text(plan)
            (root / "injections.tsv").write_text(recorded)
            if appmetrics:
                (root / "appmetrics.tsv").write_text(appmetrics)
            if lag:
                (root / "lag.tsv").write_text(lag)
            if task_id is not None:
                (root / "task-create.json").write_text(json.dumps({"id": task_id}))
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.PROFILE = profile
            module.sql = lambda _container, query, *args, **kwargs: (
                None if sql_unavailable else
                findings if "task_findings" in query else events if "task_events" in query else ""
            )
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

    def test_h1_plan_cannot_omit_required_faults(self):
        checks = self.verdict("netem\t1\n", "1\tnetem\t\t1\t2\tSTABLE\n", profile="h1")
        self.assertFalse(checks["injection_plan"]["ok"])
        self.assertIn("clock", checks["injection_plan"]["detail"])

    def test_running_event_does_not_prove_source_switchover(self):
        plan = "switchover-good\t1\n"
        record = "1\tswitchover-good\t\t1\t10\tSOURCE_SWITCHOVER\n"
        bad = self.verdict(plan, record, events="1\tTASK_RUNNING\tRUNNING\t5\n")
        good = self.verdict(plan, record, events="1\tSOURCE_SWITCHOVER\tchanged\t5\n")
        self.assertFalse(bad["injection_findings"]["ok"])
        self.assertTrue(good["injection_findings"]["ok"])

    def test_fault_finding_must_resolve(self):
        plan = "minio-tamper\t1\n"
        record = "1\tminio-tamper\tobject\t1\t10\tOBJECT_CORRUPT\n"
        opened = self.verdict(plan, record, findings="1\tOBJECT_CORRUPT\tobject\t5\t0\n")
        closed = self.verdict(plan, record, findings="1\tOBJECT_CORRUPT\tobject\t5\t9\n")
        self.assertFalse(opened["injection_findings"]["ok"])
        self.assertTrue(closed["injection_findings"]["ok"])

    def test_tamper_subject_has_no_object_suffix(self):
        plan = "minio-tamper\t1\n"
        record = "1\tminio-tamper\tobject\t1\t10\tOBJECT_CORRUPT\n"
        checks = self.verdict(plan, record, findings="1\tOBJECT_CORRUPT\tobject#object\t5\t9\n")
        self.assertFalse(checks["injection_findings"]["ok"])

    def test_delete_finding_keeps_object_suffix(self):
        plan = "minio-delete\t1\n"
        record = "1\tminio-delete\tprefix/object\t1\t10\tI6_MISSING_OBJECT\n"
        bare = self.verdict(plan, record, findings="1\tI6_MISSING_OBJECT\tobject\t5\t9\n")
        suffixed = self.verdict(plan, record, findings="1\tI6_MISSING_OBJECT\tobject#object\t5\t9\n")
        self.assertFalse(bare["injection_findings"]["ok"])
        self.assertTrue(suffixed["injection_findings"]["ok"])

    def test_other_object_finding_does_not_prove_fault(self):
        plan = "minio-tamper\t1\n"
        record = "1\tminio-tamper\tprefix/object\t1\t10\tOBJECT_CORRUPT\n"
        unrelated = self.verdict(plan, record, findings="1\tOBJECT_CORRUPT\tother\t5\t9\n")
        target = self.verdict(plan, record, findings="1\tOBJECT_CORRUPT\tobject\t5\t9\n")
        self.assertFalse(unrelated["injection_findings"]["ok"])
        self.assertTrue(target["injection_findings"]["ok"])

    def test_other_task_event_does_not_prove_switchover(self):
        plan = "switchover-good\t1\n"
        record = "1\tswitchover-good\t\t1\t10\tSOURCE_SWITCHOVER\n"
        check = self.verdict(plan, record, events="2\tSOURCE_SWITCHOVER\tchanged\t5\n")
        self.assertFalse(check["injection_findings"]["ok"])

    def test_other_task_finding_does_not_prove_object_fault(self):
        plan = "minio-tamper\t1\n"
        record = "1\tminio-tamper\tprefix/object\t1\t10\tOBJECT_CORRUPT\n"
        checks = self.verdict(plan, record, findings="2\tOBJECT_CORRUPT\tobject\t5\t9\n")
        self.assertFalse(checks["injection_findings"]["ok"])

    def test_metric_counter_rise_counts_despite_higher_history(self):
        plan = "minio-throttle\t1\n"
        record = "1\tminio-throttle\t\t100\t110\tMETRIC:binlog_server_upload_failures_total\n"
        series = ("0\tbinlog_server_upload_failures_total\t2\n"
                  "50\tbinlog_server_upload_failures_total\t0\n"
                  "105\tbinlog_server_upload_failures_total\t1\n")
        checks = self.verdict(plan, record, appmetrics=series)
        self.assertTrue(checks["injection_findings"]["ok"])

    def test_metric_counter_without_in_window_rise_fails(self):
        plan = "minio-throttle\t1\n"
        record = "1\tminio-throttle\t\t100\t110\tMETRIC:binlog_server_upload_failures_total\n"
        series = ("0\tbinlog_server_upload_failures_total\t2\n"
                  "50\tbinlog_server_upload_failures_total\t5\n"
                  "105\tbinlog_server_upload_failures_total\t5\n")
        checks = self.verdict(plan, record, appmetrics=series)
        self.assertFalse(checks["injection_findings"]["ok"])

    def test_capture_lag_backlog_counts_for_degraded_link(self):
        # netem slows the stream without cutting it, so no finding/event fires
        # and replication_lag_seconds stays ~0; the honest evidence is the
        # independently sampled source-vs-checkpoint txn backlog.
        plan = "netem\t1\n"
        record = "1\tnetem\t\t100\t160\tLAG_TXN_GT:20000\n"
        uuid = "aaaaaaaa-0000-0000-0000-000000000001"
        lag = (f"90\tsrc-a\t{uuid}:1-100000\t{uuid}:1-90000\n"
               f"120\tsrc-a\t{uuid}:1-160000\t{uuid}:1-130000\n"
               f"200\tsrc-a\t{uuid}:1-200000\t{uuid}:1-190000\n")
        checks = self.verdict(plan, record, lag=lag)
        self.assertTrue(checks["injection_findings"]["ok"])

    def test_capture_lag_below_bound_does_not_prove_fault(self):
        plan = "netem\t1\n"
        record = "1\tnetem\t\t100\t160\tLAG_TXN_GT:20000\n"
        uuid = "aaaaaaaa-0000-0000-0000-000000000001"
        lag = (f"120\tsrc-a\t{uuid}:1-160000\t{uuid}:1-159000\n"
               f"200\tsrc-a\t{uuid}:1-200000\t{uuid}:1-195000\n")
        checks = self.verdict(plan, record, lag=lag)
        self.assertFalse(checks["injection_findings"]["ok"])

    def test_cluster_metadata_finding_can_prove_metadata_fault(self):
        plan = "meta-cut\t1\n"
        record = "1\tmeta-cut\t\t1\t10\tMETA_UNREACHABLE\n"
        checks = self.verdict(plan, record, findings="_cluster\tMETA_UNREACHABLE\tnode\t5\t9\n")
        self.assertTrue(checks["injection_findings"]["ok"])

    def test_missing_task_or_unreadable_metadata_fails(self):
        plan = "netem\t1\n"
        record = "1\tnetem\t\t1\t2\tSTABLE\n"
        for kwargs in ({"task_id": None}, {"sql_unavailable": True}):
            with self.subTest(kwargs=kwargs):
                checks = self.verdict(plan, record, **kwargs)
                self.assertFalse(checks["injection_findings"]["ok"])

    def test_malformed_metadata_fails(self):
        plan = "netem\t1\n"
        record = "1\tnetem\t\t1\t2\tSTABLE\n"
        for kwargs in ({"findings": "1\tbroken\n"}, {"events": "1\tbroken\n"}):
            with self.subTest(kwargs=kwargs):
                self.assertFalse(self.verdict(plan, record, **kwargs)["injection_findings"]["ok"])

    def test_h1_plan_requires_three_of_every_adr_fault(self):
        faults = ("netem", "netcut", "halfopen", "minio-down", "minio-503",
                  "minio-tamper", "minio-delete", "minio-throttle", "diskfull",
                  "meta-ro", "meta-cut", "switchover-good", "switchover-stale",
                  "switchover-purged", "kill-worker", "kill-meta", "clock")
        plan = "".join(f"{fault}\t3\n" for fault in faults)
        records = "".join(f"{i}\t{fault}\t\t1\t2\tSTABLE\n"
                          for i, fault in enumerate((f for f in faults for _ in range(3)), 1))
        self.assertTrue(self.verdict(plan, records, profile="h1")["injection_plan"]["ok"])
        incomplete_plan = plan.replace("minio-throttle\t3\n", "")
        incomplete_records = "".join(f"{i}\t{fault}\t\t1\t2\tSTABLE\n" for i, fault in
                                     enumerate((f for f in faults if f != "minio-throttle"
                                                for _ in range(3)), 1))
        check = self.verdict(incomplete_plan, incomplete_records, profile="h1")["injection_plan"]
        self.assertFalse(check["ok"])
        self.assertIn("minio-throttle", check["detail"])

    def test_missing_latency_and_disk_evidence_cannot_pass(self):
        with tempfile.TemporaryDirectory() as directory:
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", directory]):
                spec.loader.exec_module(module)
            module.verify_disk_growth()
            module.verify_source_latency()
            module.verify_acceptance_scope()
            checks = {check["name"]: check for check in module.checks}
            self.assertFalse(checks["disk_growth_bounded"]["ok"])
            self.assertFalse(checks["source_latency_bounded"]["ok"])

    def test_h1_policy_counts_every_planned_point(self):
        # The plan carries s1..s10 + latest + final = 12 required points. A
        # 10-point sample drops two of them, so the policy must fail even
        # though 10 clears the configured floor.
        plan = "".join(f"s{i}\n" for i in range(1, 11)) + "latest\nfinal\n"
        cases = (({"SOAK_REPLAY_POINTS": "10"}, False),
                 ({"SOAK_REPLAY_POINTS": "12", "SOAK_ARCHIVE_COVERAGE": "1"}, True),
                 ({"SOAK_ARCHIVE_COVERAGE": "1"}, True))
        for env, want in cases:
            with self.subTest(env=env), tempfile.TemporaryDirectory() as directory:
                Path(directory, "snapshot-plan.tsv").write_text(plan)
                for key in ("SOAK_LATENCY_MAX_SEC", "SOAK_REPLAY_POINTS",
                            "SOAK_MIN_SNAPSHOTS", "SOAK_ARCHIVE_COVERAGE"):
                    os.environ.pop(key, None)
                spec = importlib.util.spec_from_file_location(
                    "soak_verdict", Path(__file__).with_name("verdict.py"))
                module = importlib.util.module_from_spec(spec)
                with patch.object(sys, "argv", ["verdict.py", directory]), \
                        patch.dict(os.environ, env):
                    spec.loader.exec_module(module)
                module.checks.clear()
                module.verify_acceptance_scope()
                checks = {c["name"]: c for c in module.checks}
                self.assertEqual(checks["h1_policy"]["ok"], want, checks["h1_policy"]["detail"])

    def test_h1_policy_requires_full_archive_coverage(self):
        # Coverage 0 means "report only": an archive that verifies no
        # transaction could green an H1 run. The frozen short run set
        # SOAK_ARCHIVE_COVERAGE=1 explicitly, so the floor must be enforced.
        plan = "".join(f"s{i}\n" for i in range(1, 11)) + "latest\nfinal\n"
        cases = (({}, False), ({"SOAK_ARCHIVE_COVERAGE": "0.5"}, False),
                 ({"SOAK_ARCHIVE_COVERAGE": "1"}, True))
        for env, want in cases:
            with self.subTest(env=env), tempfile.TemporaryDirectory() as directory:
                Path(directory, "snapshot-plan.tsv").write_text(plan)
                for key in ("SOAK_LATENCY_MAX_SEC", "SOAK_REPLAY_POINTS",
                            "SOAK_MIN_SNAPSHOTS", "SOAK_ARCHIVE_COVERAGE"):
                    os.environ.pop(key, None)
                spec = importlib.util.spec_from_file_location(
                    "soak_verdict", Path(__file__).with_name("verdict.py"))
                module = importlib.util.module_from_spec(spec)
                with patch.object(sys, "argv", ["verdict.py", directory]), \
                        patch.dict(os.environ, env):
                    spec.loader.exec_module(module)
                module.checks.clear()
                module.verify_acceptance_scope()
                checks = {c["name"]: c for c in module.checks}
                self.assertEqual(checks["h1_policy"]["ok"], want, checks["h1_policy"]["detail"])

    def test_h1_policy_rejects_relaxed_latency_and_sampled_replays(self):
        # The 120s SLO is the gate. A verdict that greens 300s or a 3-of-10
        # replay sample would certify a run the SLO fails.
        cases = (({"SOAK_ARCHIVE_COVERAGE": "1"}, True),
                 ({"SOAK_LATENCY_MAX_SEC": "121", "SOAK_ARCHIVE_COVERAGE": "1"}, False),
                 ({"SOAK_LATENCY_MAX_SEC": "300", "SOAK_ARCHIVE_COVERAGE": "1"}, False),
                 ({"SOAK_REPLAY_POINTS": "3", "SOAK_ARCHIVE_COVERAGE": "1"}, False))
        for env, want in cases:
            with self.subTest(env=env), tempfile.TemporaryDirectory() as directory:
                for key in ("SOAK_LATENCY_MAX_SEC", "SOAK_REPLAY_POINTS",
                            "SOAK_MIN_SNAPSHOTS", "SOAK_ARCHIVE_COVERAGE"):
                    os.environ.pop(key, None)
                spec = importlib.util.spec_from_file_location(
                    "soak_verdict", Path(__file__).with_name("verdict.py")
                )
                module = importlib.util.module_from_spec(spec)
                with patch.object(sys, "argv", ["verdict.py", directory]), \
                        patch.dict(os.environ, env):
                    spec.loader.exec_module(module)
                module.checks.clear()
                module.verify_acceptance_scope()
                checks = {c["name"]: c for c in module.checks}
                self.assertEqual(checks["h1_policy"]["ok"], want, checks["h1_policy"]["detail"])

    def test_smoke_pass_is_explicitly_not_h1(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "baseline").mkdir()
            (root / "baseline" / "gtid.txt").write_text("baseline-evidence")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            module.PROFILE = "smoke"
            with patch.multiple(module, verify_gtid_chain=lambda: ([], {}),
                                verify_replays=lambda *args: None,
                                verify_injections=lambda: None, verify_health=lambda: None,
                                verify_resources=lambda: None, verify_load_rotate=lambda: None,
                                verify_disk_growth=lambda: None, verify_source_latency=lambda: None,
                                verify_topology=lambda: True):
                with self.assertRaises(SystemExit) as result:
                    module.main()
            self.assertEqual(result.exception.code, 0)
            report = json.loads((root / "verdict.json").read_text())
            self.assertTrue(report["ok"])
            self.assertEqual(report["profile"], "smoke")
            self.assertFalse(report["h1_eligible"])
            original = (root / "verdict.json").read_bytes()
            with patch.multiple(module, verify_gtid_chain=lambda: ([], {}),
                                verify_replays=lambda *args: None,
                                verify_injections=lambda: None, verify_health=lambda: None,
                                verify_resources=lambda: None, verify_load_rotate=lambda: None,
                                verify_disk_growth=lambda: None, verify_source_latency=lambda: None,
                                verify_topology=lambda: True):
                with self.assertRaises(SystemExit):
                    module.main()
            self.assertEqual((root / "verdict.json").read_bytes(), original)
            reruns = list(root.glob("verdict-*.json"))
            self.assertEqual(len(reruns), 1)
            self.assertFalse(json.loads(reruns[0].read_text())["h1_eligible"])

    def test_verdict_refuses_mismatched_restore_before_replay(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "topology.json").write_text(json.dumps({
                "prefix": "soak", "project": "binlog-soak",
                "s3_http": "http://127.0.0.1:29001",
            }))
            (root / "restore-container.id").write_text("a" * 64 + "\n")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            result = SimpleNamespace(returncode=0, stdout=inspect_json(root, "b" * 64), stderr="")
            with patch.object(module.subprocess, "run", return_value=result), \
                    patch.object(module, "verify_replays", side_effect=AssertionError("unsafe replay")):
                with self.assertRaises(SystemExit) as exited:
                    module.main()
            self.assertNotEqual(exited.exception.code, 0)
            report = json.loads((root / "verdict.json").read_text())
            self.assertFalse(report["ok"])
            self.assertFalse(next(c for c in report["checks"] if c["name"] == "topology_identity")["ok"])

    def test_recorded_topology_and_restore_identity_must_match(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            topology = {"prefix": "soak", "project": "binlog-soak",
                        "s3_http": "http://127.0.0.1:29001"}
            (root / "topology.json").write_text(json.dumps(topology))
            (root / "restore-container.id").write_text("a" * 64 + "\n")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)
            good = SimpleNamespace(returncode=0, stdout=inspect_json(root, "a" * 64), stderr="")
            with patch.object(module.subprocess, "run", return_value=good) as inspect:
                self.assertTrue(module.verify_topology())
                inspect.assert_called_once_with(
                    ["docker", "inspect", "soak-restore"],
                    capture_output=True, text=True,
                )
            topology["project"] = "other-project"
            (root / "topology.json").write_text(json.dumps(topology))
            with patch.object(module.subprocess, "run") as inspect:
                self.assertFalse(module.verify_topology())
                inspect.assert_not_called()

    def test_rebound_restore_needs_record_and_dedicated_shape(self):
        # The restore holds no evidence (replay resets it), so a destroyed
        # original may be replaced — but only by a pre-recorded rebind to a
        # container that is still a dedicated scratch replay target of THIS
        # run. Any data-holding or foreign instance must keep failing: replay
        # DROPs its database and RESETs its GTIDs.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "topology.json").write_text(json.dumps(
                {"prefix": "soak", "project": "binlog-soak",
                 "s3_http": "http://127.0.0.1:29001"}))
            (root / "restore-container.id").write_text("a" * 64 + "\n")
            spec = importlib.util.spec_from_file_location(
                "soak_verdict", Path(__file__).with_name("verdict.py")
            )
            module = importlib.util.module_from_spec(spec)
            with patch.object(sys, "argv", ["verdict.py", str(root)]):
                spec.loader.exec_module(module)

            def verify(**changes):
                out = SimpleNamespace(returncode=0, stdout=inspect_json(root, "b" * 64, **changes),
                                      stderr="")
                with patch.object(module.subprocess, "run", return_value=out):
                    return module.verify_topology()

            self.assertFalse(verify(), "no rebind record: a replaced restore must fail")
            record = {"old_id": "a" * 64, "new_id": "b" * 64, "reason": "stack destroyed"}
            (root / "restore-rebind.json").write_text(json.dumps(record))
            self.assertTrue(verify())
            for changes in ({"named_volume": True}, {"work": "/elsewhere"},
                            {"network": "other_soaknet"}, {"image": "mysql:8.4"},
                            {"name": "/src-a"}, {"cmd": ["--server-id=1"]}):
                with self.subTest(changes=changes):
                    self.assertFalse(verify(**changes))
            for bad in ({**record, "old_id": "c" * 64}, {**record, "new_id": "c" * 64},
                        {**record, "reason": " "}):
                with self.subTest(record=bad):
                    (root / "restore-rebind.json").write_text(json.dumps(bad))
                    self.assertFalse(verify())


if __name__ == "__main__":
    unittest.main()
