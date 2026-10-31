#!/usr/bin/env python3
# input: inject.sh diskfull path and simulated Docker filesystem identities
# output: checks that unisolated or unverifiable filesystems are never filled
# pos: isolated diskfull safety regression; no real Docker commands are run
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


class DiskFullSafetyTest(unittest.TestCase):
    def run_injection(self, mode, isolated, interrupt=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  "exec soak-w1 stat -c %d /data") echo 10 ;;
  "exec soak-w1 mktemp /data/.soak-fill.XXXXXX") echo /data/.soak-fill.ABC123 ;;
  *"stat -c %d"*)
    case "$FAKE_DEV_MODE" in
      shared) echo 10 ;;
      unavailable) exit 1 ;;
      *) echo 20 ;;
    esac ;;
  *fallocate*)
    test "$FAKE_DEV_MODE" != fill-fails || exit 1 ;;
  *"df -Pk /data"*)
    printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 20000 1000 19000 5%% /data\\n' ;;
esac
""")
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text('#!/bin/sh\necho \'{"owner_worker_id":"soak-w1"}\'\n')
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DOCKER_LOG": str(root / "docker.log"),
                "FAKE_DEV_MODE": mode,
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                "SOAK_TASK_ID": "1",
                "SOAK_DISKFULL_ISOLATED": isolated,
            })
            log = root / "docker.log"
            command = ["bash", str(Path(__file__).with_name("inject.sh")), "diskfull",
                       "1" if interrupt else "0"]
            if interrupt:
                proc = subprocess.Popen(command, env=env, text=True,
                                        stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                try:
                    deadline = time.monotonic() + 5
                    while not log.exists() or "fallocate" not in log.read_text():
                        self.assertIsNone(proc.poll(), "injector exited before filling")
                        self.assertLess(time.monotonic(), deadline, "fill did not start")
                        time.sleep(0.01)
                    proc.send_signal(signal.SIGTERM)
                    stdout, stderr = proc.communicate(timeout=5)
                    result = subprocess.CompletedProcess(command, proc.returncode, stdout, stderr)
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.communicate()
            else:
                result = subprocess.run(command, env=env, text=True, capture_output=True, timeout=5)
            commands = log.read_text() if log.exists() else ""
            return result, commands

    def test_shared_filesystem_is_not_filled(self):
        result, commands = self.run_injection("shared", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("shares", result.stderr)
        self.assertNotIn("fallocate", commands)

    def test_explicit_isolation_is_required(self):
        result, commands = self.run_injection("isolated", "0")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("fallocate", commands)

    def test_unverifiable_filesystem_is_not_filled(self):
        result, commands = self.run_injection("unavailable", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("fallocate", commands)

    def test_verified_distinct_device_reaches_injection(self):
        result, commands = self.run_injection("isolated", "1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("fallocate", commands)
        self.assertIn("mktemp /data/.soak-fill.XXXXXX", commands)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)

    def test_failed_fill_removes_only_the_created_file(self):
        result, commands = self.run_injection("fill-fails", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("mktemp /data/.soak-fill.XXXXXX", commands)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)

    def test_interrupted_fill_removes_only_the_created_file(self):
        result, commands = self.run_injection("isolated", "1", interrupt=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)


if __name__ == "__main__":
    unittest.main()
