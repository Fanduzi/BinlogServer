#!/usr/bin/env python3
# input: verdict.py, archived objects and simulated scoped worker disk copies
# output: checks collection targets the right workers, preserves evidence and fails on incomplete copies
# pos: offline regression for independent binlog evidence collection
# note: if this file changes, update this header and scripts/soak/README.md.
import importlib.util
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


KEY = "prefix/source/mysql-bin.000001"
CONTENT = b"binlog bytes"


class CollectionVerdictTest(unittest.TestCase):
    def module(self, root):
        spec = importlib.util.spec_from_file_location(
            "soak_verdict", Path(__file__).with_name("verdict.py")
        )
        module = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["verdict.py", str(root)]):
            spec.loader.exec_module(module)
        module.check = lambda name, ok, detail="": module.checks.append(
            {"name": name, "ok": bool(ok), "detail": detail}
        )
        return module

    def collect(self, root, keys=(KEY,), fail_curl=False, fail_worker=False, worker_content=None):
        module = self.module(root)
        module.s3_keys = lambda: list(keys) if keys is not None else None

        def run(args, **kwargs):
            if isinstance(args, list) and args[0] == "curl":
                kwargs["stdout"].write(CONTENT)
                return subprocess.CompletedProcess(args, 1 if fail_curl else 0)
            if isinstance(args, list) and args[:2] == ["docker", "cp"]:
                if worker_content is not None and args[2].startswith("soak-w1:"):
                    (Path(args[3]) / "mysql-bin.000001").write_bytes(worker_content)
                return subprocess.CompletedProcess(args, 1 if fail_worker else 0)
            raise AssertionError(f"unexpected command: {args!r}")

        with patch.object(module.subprocess, "run", side_effect=run):
            files = module.collect_files()
        checks = {check["name"]: check for check in module.checks}
        return files, checks

    def test_repeated_collection_preserves_previous_files(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            old = root / "binlog" / KEY
            old.parent.mkdir(parents=True)
            old.write_bytes(b"previous evidence")
            first, checks1 = self.collect(root)
            second, checks2 = self.collect(root)
            self.assertEqual(old.read_bytes(), b"previous evidence")
            self.assertNotEqual(first, second)
            self.assertTrue(checks1["binlog_collection"]["ok"])
            self.assertTrue(checks2["binlog_collection"]["ok"])

    def test_failed_download_or_worker_copy_fails_collection(self):
        for options in ({"fail_curl": True}, {"fail_worker": True}, {"keys": None}):
            with self.subTest(options=options), tempfile.TemporaryDirectory() as directory:
                _, checks = self.collect(Path(directory), **options)
                self.assertFalse(checks["binlog_collection"]["ok"])

    def test_traversal_and_conflicting_copies_fail_collection(self):
        for options in ({"keys": ("../escape/mysql-bin.000001",)},
                        {"worker_content": b"different worker bytes"}):
            with self.subTest(options=options), tempfile.TemporaryDirectory() as directory:
                _, checks = self.collect(Path(directory), **options)
                self.assertFalse(checks["binlog_collection"]["ok"])

    def test_identical_worker_copy_is_deduplicated(self):
        with tempfile.TemporaryDirectory() as directory:
            files, checks = self.collect(Path(directory), worker_content=CONTENT)
            self.assertTrue(checks["binlog_collection"]["ok"])
            self.assertEqual(len(files), 1)

    def test_unreadable_or_truncated_object_list_fails_closed(self):
        with tempfile.TemporaryDirectory() as directory:
            module = self.module(Path(directory))
            for text, expected in (
                ("<ListBucketResult><IsTruncated>false</IsTruncated><Contents>"
                 "<Key>prefix/a&amp;b</Key></Contents></ListBucketResult>", ["prefix/a&b"]),
                ("<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>", None),
                ("<ListBucketResult/>", None),
                ("not xml", None),
            ):
                with self.subTest(text=text):
                    result = subprocess.CompletedProcess(["curl"], 0, stdout=text)
                    with patch.object(module.subprocess, "run", return_value=result):
                        self.assertEqual(module.s3_keys(), expected)

    def test_collection_uses_the_named_workers(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(os.environ, {"SOAK_CONTAINER_PREFIX": "isolated"}):
            root = Path(directory)
            module = self.module(root)
            module.s3_keys = lambda: []
            calls = []
            def run(args, **kwargs):
                calls.append(args)
                return subprocess.CompletedProcess(args, 0)
            with patch.object(module.subprocess, "run", side_effect=run):
                module.collect_files()
            self.assertEqual([args[2] for args in calls if args[:2] == ["docker", "cp"]],
                             ["isolated-w1:/data/.", "isolated-w2:/data/."])


if __name__ == "__main__":
    unittest.main()
