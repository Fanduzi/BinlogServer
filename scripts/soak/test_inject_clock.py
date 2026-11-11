#!/usr/bin/env python3
# input: inject.sh clock fault and a simulated Docker command
# output: checks that an unprovisioned clock fault refuses before any docker call
# pos: offline safety regression for the clock injection
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).with_name("vmworker")))
import clock_window  # noqa: E402


class ClockSafetyTest(unittest.TestCase):
    def test_clock_task_name_is_unique_per_window(self):
        # ck0021: a reused clock task keeps its recorded source uuid and
        # stored GTID coverage, so a later round switching to a source that
        # re-purged transactions the stale task lacks is correctly refused to
        # FAILED before any claim. The name doubles as cluster_key, so it
        # must differ across window invocations.
        first = clock_window.clock_task_name("h1run9", 1794384007)
        second = clock_window.clock_task_name("h1run9", 1794402139)
        self.assertNotEqual(first, second)
        for name in (first, second):
            self.assertTrue(name.startswith("vm-clock-h1run9-"))

    def test_clock_refuses_without_changing_time(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text('#!/bin/sh\necho "$*" >> "$FAKE_DOCKER_LOG"\n')
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text('#!/bin/sh\necho \'{"owner_worker_id":"soak-w1"}\'\n')
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DOCKER_LOG": str(root / "docker.log"),
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                "SOAK_TASK_ID": "1",
            })
            result = subprocess.run(
                ["bash", str(Path(__file__).with_name("inject.sh")), "clock", "0"],
                env=env, capture_output=True, text=True, timeout=5,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("SOAK_VM_BASE", result.stderr)
            self.assertFalse((root / "docker.log").exists())
            self.assertFalse((root / "injections.tsv").exists())


if __name__ == "__main__":
    unittest.main()
