#!/usr/bin/env python3
# input: switchover-good injector and simulated source/proxy commands
# output: checks that the live source is frozen, the opposite source promoted, and unverified purged injection is refused
# pos: offline regression for repeated clean switchovers
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class SwitchoverTest(unittest.TestCase):
    def inject(self, current, caught_up=True, lock="held", fault="switchover-good"):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  *"SELECT @@GLOBAL.GTID_EXECUTED"*) echo "11111111-1111-1111-1111-111111111111:1-10" ;;
  *"SELECT GTID_SUBSET"*) echo "$FAKE_CAUGHT_UP" ;;
  *"information_schema.PROCESSLIST"*)
    count=0; [ ! -e "$FAKE_LOCK_COUNT" ] || count=$(cat "$FAKE_LOCK_COUNT")
    count=$((count + 1)); echo "$count" > "$FAKE_LOCK_COUNT"
    case "$FAKE_LOCK" in
      held) echo 123 ;;
      lost) [ "$count" -gt 1 ] || echo 123 ;;
      lost-after-stop) [ "$count" -gt 2 ] || echo 123 ;;
    esac ;;
esac
""")
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_CURL_LOG"
case "$*" in
  */status*) printf '{"source":{"to":"%s"}}\\n' "$FAKE_CURRENT" ;;
esac
""")
            curl.chmod(0o755)
            sleep = fakebin / "sleep"
            sleep.write_text("#!/bin/sh\nexit 0\n")
            sleep.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DOCKER_LOG": str(root / "docker.log"),
                "FAKE_CURL_LOG": str(root / "curl.log"),
                "FAKE_CURRENT": current,
                "FAKE_CAUGHT_UP": "1" if caught_up else "0",
                "FAKE_LOCK": lock,
                "FAKE_LOCK_COUNT": str(root / "lock-count"),
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
            })
            result = subprocess.run(
                ["bash", str(Path(__file__).with_name("inject.sh")), fault, "0"],
                env=env, capture_output=True, text=True, timeout=10,
            )
            def read(name):
                path = root / name
                return path.read_text() if path.exists() else ""
            return result, read("docker.log"), read("curl.log"), read("injections.tsv")

    def test_promotes_the_opposite_source(self):
        for current, target in (("a", "b"), ("b", "a")):
            with self.subTest(current=current):
                result, docker, curl, records = self.inject(current)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"exec -d soak-src-{current} mysql", docker)
                self.assertIn(f"exec soak-src-{current} mysql -uroot -proot -Nse SELECT @@GLOBAL.GTID_EXECUTED", docker)
                self.assertIn(f"exec soak-src-{target} mysql -uroot -proot -Nse SELECT GTID_SUBSET", docker)
                self.assertIn(f"exec soak-src-{target} mysql -uroot -proot -e STOP REPLICA;", docker)
                self.assertIn(f"exec soak-src-{current} mysql -uroot -proot -e KILL 123", docker)
                self.assertIn("ID <> CONNECTION_ID()", docker)
                self.assertIn(f"name=source&to={target}&cut=1", curl)
                self.assertIn("\tswitchover-good\t", records)

    def test_lagging_target_is_not_promoted(self):
        result, docker, curl, records = self.inject("b", caught_up=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("STOP REPLICA", docker)
        self.assertIn("exec soak-src-b mysql -uroot -proot -e KILL 123", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_invalid_current_source_is_not_switched(self):
        result, docker, curl, records = self.inject("unknown")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("FLUSH TABLES WITH READ LOCK", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_unconfirmed_or_expired_lock_is_not_switched(self):
        for lock in ("missing", "lost"):
            with self.subTest(lock=lock):
                result, docker, curl, records = self.inject("a", lock=lock)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("STOP REPLICA", docker)
                self.assertNotIn("name=source", curl)
                self.assertEqual(records, "")

    def test_lock_expiring_during_promotion_is_not_switched(self):
        result, docker, curl, records = self.inject("a", lock="lost-after-stop")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("STOP REPLICA", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_unverified_purged_switch_refuses_before_purging_or_routing(self):
        result, docker, curl, records = self.inject("a", fault="switchover-purged")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("purged", result.stderr)
        self.assertEqual(docker, "")
        self.assertEqual(curl, "")
        self.assertEqual(records, "")


if __name__ == "__main__":
    unittest.main()
