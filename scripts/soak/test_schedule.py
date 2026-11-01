#!/usr/bin/env python3
# input: soak fault scheduling loop and simulated time, task and health responses
# output: checks cooldown and health gating without running Docker or faults
# pos: offline regression for the orchestrator's fault schedule
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class FaultScheduleTest(unittest.TestCase):
    def run_schedule(self, unhealthy_until=0):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        loop = script[script.index("# ---------- phase 3:"):script.index("# ---------- phase 4:")]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "logs").mkdir()
            setup = r"""
set -euo pipefail
NOW=0 DUR=100 SNAP_N=0 END_TS=45 GAP=10 FAULT_ROUNDS=1 FORWARD_INTERNAL=0
FLIST=(first second)
ROOT_DIR=/unused TASK_ID=1 API=http://unused
AUTH=()
ts() { echo "$NOW"; }
sleep() { NOW=$((NOW + $1)); }
pause_run() { sleep "$1"; }
api() { echo '{"state":"RUNNING"}'; }
jq() { cat >/dev/null; echo RUNNING; }
curl() { if (( NOW < UNHEALTHY_UNTIL )); then printf 503; else printf 200; fi; }
bash() { echo "$NOW" >> "$TIMES"; }
snapshot() { :; }
log() { :; }
"""
            env = os.environ.copy()
            env.update({
                "SOAK_WORK": str(root), "SOAK_WARMUP_SEC": "0",
                "TIMES": str(root / "times"), "UNHEALTHY_UNTIL": str(unhealthy_until),
            })
            result = subprocess.run(
                ["bash", "-c", setup + loop], env=env, text=True, capture_output=True, timeout=5
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            times = root / "times"
            return [int(line) for line in times.read_text().splitlines()] if times.exists() else []

    def test_running_task_does_not_skip_minimum_cooldown(self):
        times = self.run_schedule()
        self.assertEqual(len(times), 2)
        self.assertGreaterEqual(times[1] - times[0], 10)

    def test_unhealthy_task_blocks_injection(self):
        times = self.run_schedule(unhealthy_until=8)
        self.assertEqual(len(times), 2)
        self.assertGreaterEqual(times[0], 8)

    def test_health_never_recovers_no_injection_runs(self):
        self.assertEqual(self.run_schedule(unhealthy_until=100), [])


if __name__ == "__main__":
    unittest.main()
