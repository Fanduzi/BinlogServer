#!/usr/bin/env python3
# input: source network faults and simulated Docker/proxy commands
# output: checks faults target the currently active source in either direction
# pos: offline regression for repeated network fault rounds
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class NetworkInjectionTest(unittest.TestCase):
    def inject(self, fault, current):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  *"inspect"*"soak-src-a"*) echo "10.0.0.1" ;;
  *"inspect"*"soak-src-b"*) echo "10.0.0.2" ;;
  *inspect*) exit 1 ;;
esac
""")
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text("""#!/bin/sh
printf '{"source":{"to":"%s"}}\\n' "$FAKE_CURRENT"
""")
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DOCKER_LOG": str(root / "docker.log"),
                "FAKE_CURRENT": current,
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
            })
            result = subprocess.run(
                ["bash", str(Path(__file__).with_name("inject.sh")), fault, "0"],
                env=env, capture_output=True, text=True, timeout=5,
            )
            log = root / "docker.log"
            records = root / "injections.tsv"
            return (result, log.read_text() if log.exists() else "",
                    records.read_text() if records.exists() else "")

    def test_each_fault_targets_current_source(self):
        for fault in ("netem", "netcut", "halfopen"):
            for current, expected_ip in (("a", "10.0.0.1"), ("b", "10.0.0.2")):
                with self.subTest(fault=fault, current=current):
                    result, docker, records = self.inject(fault, current)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn(f"soak-src-{current}", docker)
                    self.assertIn(expected_ip, docker)
                    self.assertIn(f"\t{fault}\t", records)
                    self.assertEqual(records.split("\t")[2], f"src-{current}")

    def test_unknown_source_is_not_recorded(self):
        result, docker, records = self.inject("netcut", "unknown")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("iptables -A", docker)
        self.assertEqual(records, "")


if __name__ == "__main__":
    unittest.main()
