#!/usr/bin/env python3
# input: object fault injector and a simulated object store and finding API
# output: checks observation, restoration and refusal to overwrite concurrent changes
# pos: offline safety regression for temporary object corruption and deletion
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest


KEY = "prefix/11111111-1111-1111-1111-111111111111/mysql-bin.000001"
ORIGINAL = b"0123456789abcdefghijklmnopqrstuv"


class ObjectInjectionTest(unittest.TestCase):
    def inject(self, fault, finding=True, concurrent=False, interrupt=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            store = root / "object"
            store.write_bytes(ORIGINAL)
            curl = fakebin / "curl"
            curl.write_text(f"#!{sys.executable}\n" + r"""
import json, os, pathlib, sys
args = sys.argv[1:]
key = os.environ["FAKE_KEY"]
store = pathlib.Path(os.environ["FAKE_STORE"])
with open(os.environ["FAKE_LOG"], "a") as log:
    log.write(" ".join(args) + "\n")
if any("list-type=2" in arg for arg in args):
    print("<Key>" + key + "</Key>")
elif any("/api/findings" in arg for arg in args):
    kind = os.environ["FAKE_KIND"]
    print(json.dumps([{"task_id": "1", "kind": kind, "resolved_at": None,
                       "subject": os.environ["FAKE_SUBJECT"]}]
                     if os.environ["FAKE_FINDING"] == "1" else []))
elif "-X" in args and args[args.index("-X") + 1] == "PUT":
    data = pathlib.Path(args[args.index("--data-binary") + 1][1:]).read_bytes()
    if os.environ["FAKE_CONCURRENT"] == "1":
        data = b"another writer's version"
    store.write_bytes(data)
elif "-X" in args and args[args.index("-X") + 1] == "DELETE":
    store.unlink()
elif "-o" in args:
    code = "200" if store.exists() else "404"
    pathlib.Path(args[args.index("-o") + 1]).write_bytes(store.read_bytes() if store.exists() else b"")
    print(code, end="")
else:
    if not store.exists():
        sys.exit(22)
    sys.stdout.buffer.write(store.read_bytes())
""")
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_KEY": KEY,
                "FAKE_STORE": str(store),
                "FAKE_LOG": str(root / "curl.log"),
                "FAKE_KIND": ("WRONG_KIND" if finding == "wrong-kind" else
                              ("OBJECT_CORRUPT" if fault == "minio-tamper" else "I6_MISSING_OBJECT")),
                "FAKE_SUBJECT": ("other#object" if finding == "wrong-subject" else
                                 KEY.rsplit("/", 1)[-1] + ("" if fault == "minio-tamper" else "#object")),
                "FAKE_FINDING": "1" if finding else "0",
                "FAKE_CONCURRENT": "1" if concurrent else "0",
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                "SOAK_TASK_ID": "1",
                "SOAK_OBJECT_WAIT_SEC": "1",
                "SOAK_OBJECT_POLL_SEC": "1",
            })
            command = ["bash", str(Path(__file__).with_name("inject.sh")), fault,
                       "20" if interrupt else "0"]
            if interrupt:
                env.update({"SOAK_OBJECT_WAIT_SEC": "40", "SOAK_OBJECT_POLL_SEC": "10"})
                proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE,
                                        stderr=subprocess.PIPE, text=True, start_new_session=True)
                try:
                    deadline = time.monotonic() + 5
                    while not (root / "curl.log").exists() or "/api/findings" not in (root / "curl.log").read_text():
                        self.assertIsNone(proc.poll(), "injector exited before observing finding")
                        self.assertLess(time.monotonic(), deadline, "finding was not queried")
                        time.sleep(0.01)
                    time.sleep(0.1)
                    proc.send_signal(signal.SIGTERM)
                    stdout, stderr = proc.communicate(timeout=3)
                    result = subprocess.CompletedProcess(command, proc.returncode, stdout, stderr)
                finally:
                    if proc.poll() is None:
                        os.killpg(proc.pid, signal.SIGKILL)
                        proc.communicate()
            else:
                result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=10)
            records = root / "injections.tsv"
            return (result, store.read_bytes() if store.exists() else None,
                    records.read_text() if records.exists() else "",
                    (root / "curl.log").read_text())

    def test_corruption_and_deletion_are_observed_then_restored(self):
        for fault, kind in (("minio-tamper", "OBJECT_CORRUPT"),
                            ("minio-delete", "I6_MISSING_OBJECT")):
            with self.subTest(fault=fault):
                result, stored, records, log = self.inject(fault)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(stored, ORIGINAL)
                self.assertIn("/api/findings", log)
                self.assertIn(kind, records)
                self.assertIn(KEY, records)

    def test_unobserved_fault_restores_without_success_record(self):
        for fault in ("minio-tamper", "minio-delete"):
            with self.subTest(fault=fault):
                result, stored, records, _ = self.inject(fault, finding=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(stored, ORIGINAL)
                self.assertEqual(records, "")

    def test_detected_object_change_is_not_overwritten(self):
        result, stored, records, _ = self.inject("minio-tamper", concurrent=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(stored, b"another writer's version")
        self.assertEqual(records, "")

    def test_unrelated_finding_does_not_count(self):
        for finding in ("wrong-kind", "wrong-subject"):
            with self.subTest(finding=finding):
                result, stored, records, _ = self.inject("minio-tamper", finding=finding)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(stored, ORIGINAL)
                self.assertEqual(records, "")

    def test_interruption_restores_and_reaps_waiter(self):
        for fault in ("minio-tamper", "minio-delete"):
            with self.subTest(fault=fault):
                result, stored, records, _ = self.inject(fault, interrupt=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(stored, ORIGINAL)
                self.assertEqual(records, "")


if __name__ == "__main__":
    unittest.main()
