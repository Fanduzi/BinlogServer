#!/usr/bin/env python3
# input: switchover-good, switchover-stale and switchover-purged injectors with simulated source/proxy/task commands
# output: checks that the live source is frozen, the opposite source promoted, a marker must reach the durable checkpoint before a stale or purged cut, the recovery repoints at the recorded chain tail rather than the pre-fault side, and unverified states are refused
# pos: offline regression for clean, refused and recovered source switchovers
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

UUID_A = "11111111-1111-1111-1111-111111111111"
UUID_B = "22222222-2222-2222-2222-222222222222"


class SwitchoverTest(unittest.TestCase):
    def inject(self, current, caught_up=True, lock="held", fault="switchover-good",
               ckpt=None, chain_tail=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  *"SELECT @@GLOBAL.SERVER_UUID"*)
    case "$*" in *src-a*) echo "$FAKE_UUID_A" ;; *src-b*) echo "$FAKE_UUID_B" ;; esac ;;
  *"SELECT @@GLOBAL.GTID_EXECUTED"*)
    case "$*" in
      *src-a*) echo "$FAKE_UUID_A:1-10" ;;
      *src-b*) echo "$FAKE_UUID_B:1-9" ;;
      *) echo "$FAKE_UUID_A:1-10" ;;
    esac ;;
  *"SELECT GTID_SUBSET"*) echo "$FAKE_CAUGHT_UP" ;;
  *.source-chain*) echo "$FAKE_CHAIN_TAIL" ;;
  *"information_schema.PROCESSLIST"*)
    count=0; [ ! -e "$FAKE_LOCK_COUNT" ] || count=$(cat "$FAKE_LOCK_COUNT")
    count=$((count + 1)); echo "$count" > "$FAKE_LOCK_COUNT"
    case "$FAKE_LOCK" in
      held) echo 123 ;;
      lost) [ "$count" -gt 1 ] || echo 123 ;;
      lost-after-stop) [ "$count" -gt 2 ] || echo 123 ;;
    esac ;;
  *"SHOW BINARY LOGS"*) printf 'mysql-bin.000001\t154\nmysql-bin.000002\t154\nmysql-bin.000003\t154\n' ;;
esac
""")
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_CURL_LOG"
case "$*" in
  */status*) printf '{"source":{"to":"%s"}}\\n' "$FAKE_CURRENT" ;;
  */checkpoint*) printf '{"gtid_set":"%s"}\\n' "$FAKE_CKPT" ;;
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
                "FAKE_UUID_A": UUID_A,
                "FAKE_UUID_B": UUID_B,
                "FAKE_CKPT": ckpt if ckpt is not None else f"{UUID_A}:1-10,{UUID_B}:1-9",
                "FAKE_CHAIN_TAIL": chain_tail if chain_tail is not None else UUID_A,
                "SOAK_TASK_ID": "1",
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                # production polls up to 540×10s for marker coverage; the fake
                # sleep is instant but 540 subprocess rounds still outlive the
                # 10s test timeout — the refusal path only needs a few
                "SOAK_CUT_GUARD_POLLS": "3",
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
                self.assertIn(f"exec soak-src-{current} mysql -uroot -proot -r -Nse SELECT @@GLOBAL.GTID_EXECUTED", docker)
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

    def test_stale_cut_requires_the_checkpoint_to_own_a_marker(self):
        result, docker, curl, records = self.inject("a", fault="switchover-stale")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("switch-guard-marker", docker)
        self.assertIn("/checkpoint", curl)
        self.assertIn("name=source&to=b&cut=1", curl)
        # refused cut: tail stays on a, so the recovery repoints back to a
        self.assertIn("name=source&to=a&cut=1", curl)
        self.assertIn("/start", curl)
        self.assertIn("\tswitchover-stale\t", records)

    def test_stale_cut_refuses_when_checkpoint_never_covers_the_marker(self):
        result, docker, curl, records = self.inject(
            "a", fault="switchover-stale", ckpt=f"{UUID_A}:1-3")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("refusing to cut", result.stderr)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_stale_recovery_stays_on_the_promoted_side_after_a_continue(self):
        # an accepted continue moved the chain tail to b: repointing back at a
        # probes coverage a cannot have and permanently fails the task — the
        # recovery must leave the proxy on b and resync it from a.
        result, docker, curl, records = self.inject(
            "a", fault="switchover-stale", chain_tail=UUID_B)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("name=source&to=b&cut=1", curl)
        self.assertNotIn("name=source&to=a", curl)
        self.assertIn("CHANGE REPLICATION SOURCE TO SOURCE_HOST='src-a'", docker)
        # a rejoin after leaked client writes must absorb row conflicts, not stall
        self.assertIn("replica_exec_mode=IDEMPOTENT", docker)
        self.assertIn("/start", curl)
        self.assertIn("\tswitchover-stale\t", records)

    def test_purged_switch_purges_then_cuts_then_recovers(self):
        for current, stale in (("a", "b"), ("b", "a")):
            with self.subTest(current=current):
                tail = UUID_A if current == "a" else UUID_B
                result, docker, curl, records = self.inject(
                    current, fault="switchover-purged", chain_tail=tail)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"exec soak-src-{stale} mysql -uroot -proot -e STOP REPLICA;", docker)
                self.assertIn(f"exec soak-src-{stale} mysql -uroot -proot -Nse SELECT GTID_SUBSET", docker)
                self.assertIn("replica_exec_mode=IDEMPOTENT", docker)
                self.assertIn("switch-guard-marker", docker)
                self.assertIn(f"exec soak-src-{stale} mysql -uroot -proot -e FLUSH BINARY LOGS;", docker)
                self.assertIn(f"exec soak-src-{stale} mysql -uroot -proot -e PURGE BINARY LOGS TO 'mysql-bin.000002';", docker)
                self.assertIn(f"name=source&to={stale}&cut=1", curl)
                self.assertIn(f"name=source&to={current}&cut=1", curl)
                self.assertIn("/start", curl)
                self.assertIn("\tswitchover-purged\t", records)
                self.assertEqual(records.split("\t")[2], f"src-{stale}")
                self.assertIn("SOURCE_SWITCHOVER", records)

    def test_purged_cut_refuses_when_checkpoint_never_covers_the_marker(self):
        result, docker, curl, records = self.inject(
            "a", fault="switchover-purged", ckpt=f"{UUID_A}:1-3")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("refusing to cut", result.stderr)
        self.assertNotIn("PURGE", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_lagging_stale_source_refuses_before_purging_or_routing(self):
        result, docker, curl, records = self.inject("a", caught_up=False, fault="switchover-purged")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("never caught up", result.stderr)
        self.assertNotIn("PURGE", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")

    def test_unknown_current_source_refuses_before_purging_or_routing(self):
        result, docker, curl, records = self.inject("unknown", fault="switchover-purged")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("PURGE", docker)
        self.assertNotIn("name=source", curl)
        self.assertEqual(records, "")


if __name__ == "__main__":
    unittest.main()
