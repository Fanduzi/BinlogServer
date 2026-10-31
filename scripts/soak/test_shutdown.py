#!/usr/bin/env python3
# input: run-soak.sh cleanup and signal traps
# output: regression checks for orphaned load, sampler, rotator and injector jobs on exit
# pos: isolated orchestrator shutdown test; does not start Docker or MySQL
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


class ShutdownTest(unittest.TestCase):
    def test_existing_compose_resources_are_not_touched(self):
        script = Path(__file__).with_name("run-soak.sh")
        for mode in ("volume", "container", "project", "unavailable"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text("""#!/bin/sh
case "$*" in
  *"config --format json")
    [ "$FAKE_MODE" != unavailable ] || exit 1
    echo '{"name":"test-project","volumes":{"data":{"name":"test-volume"}},"services":{"src":{"container_name":"test-container"}}}' ;;
  "volume ls --format {{.Name}}")
    [ "$FAKE_MODE" != volume ] || echo test-volume ;;
  "ps -aq --filter label=com.docker.compose.project=test-project")
    [ "$FAKE_MODE" != project ] || echo existing-id ;;
  "ps -a --format {{.Names}}")
    [ "$FAKE_MODE" != container ] || echo test-container ;;
  *) echo "$*" >> "$FAKE_MUTATIONS"; exit 55 ;;
esac
""")
                docker.chmod(0o755)
                env = os.environ.copy()
                env.update({
                    "PATH": str(fakebin) + os.pathsep + env["PATH"],
                    "FAKE_MODE": mode,
                    "FAKE_MUTATIONS": str(root / "mutations"),
                    "SOAK_WORK": str(root / "work"),
                    "SOAK_DISKFULL_ISOLATED": "1",
                    "SOAK_FAULT_SET": "smoke",
                })
                result = subprocess.run(
                    ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((root / "mutations").exists())
                self.assertFalse((root / "work").exists())

    def test_isolation_opt_in_required_before_start(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text('#!/bin/sh\necho called > "$FAKE_DOCKER_MARKER"\nexit 1\n')
            docker.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "SOAK_WORK": str(root / "work"),
                "SOAK_DISKFULL_ISOLATED": "0",
                "SOAK_FAULT_SET": "smoke",
                "FAKE_DOCKER_MARKER": str(root / "called"),
            })
            result = subprocess.run(
                ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("SOAK_DISKFULL_ISOLATED", result.stderr)
            self.assertFalse((root / "called").exists())
            self.assertFalse((root / "work").exists())

    def test_full_fault_set_refuses_unsafe_clock_before_start(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text('#!/bin/sh\necho called > "$FAKE_DOCKER_MARKER"\nexit 1\n')
            docker.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "SOAK_WORK": str(root / "work"),
                "SOAK_FAULT_SET": "full",
                "SOAK_DISKFULL_ISOLATED": "1",
                "FAKE_DOCKER_MARKER": str(root / "called"),
            })
            result = subprocess.run(
                ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("clock", result.stderr)
            self.assertFalse((root / "called").exists())
            self.assertFalse((root / "work").exists())

    def test_existing_evidence_is_not_truncated(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory) / "work"
            work.mkdir()
            metrics = work / "metrics.tsv"
            metrics.write_text("existing evidence\n")
            fakebin = Path(directory) / "bin"
            fakebin.mkdir()
            for command in ("docker", "curl"):
                fake = fakebin / command
                fake.write_text('#!/bin/sh\necho called > "$FAKE_COMMAND_MARKER"\nexit 99\n')
                fake.chmod(0o755)
            env = os.environ.copy()
            env["SOAK_WORK"] = str(work)
            env["PATH"] = str(fakebin) + os.pathsep + env["PATH"]
            env["FAKE_COMMAND_MARKER"] = str(Path(directory) / "called")
            result = subprocess.run(
                ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(metrics.read_text(), "existing evidence\n")
            self.assertIn("not empty", result.stderr)
            self.assertFalse((Path(directory) / "called").exists())

    def test_cleanup_preserves_volumes(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "logs").mkdir()
            shell = """
KEEP_UP=0
dc() { printf '%s\\n' "$*" >> "$DC_LOG"; }
""" + cleanup + "\nexit 0\n"
            env = os.environ.copy()
            env.update({"SOAK_WORK": str(root), "DC_LOG": str(root / "dc.log")})
            result = subprocess.run(["bash", "-c", shell], env=env, capture_output=True, timeout=5)
            self.assertEqual(result.returncode, 0)
            commands = (root / "dc.log").read_text().splitlines()
            self.assertIn("down", commands)
            self.assertFalse(any("--volumes" in cmd or "down -v" in cmd for cmd in commands))

    def test_running_orchestrator_reaps_load_on_term(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            fakebin = tmp / "bin"
            fakebin.mkdir()
            commands = {
                "docker": """#!/bin/sh
case "$*" in
  *"config --format json") printf '{"name":"%s","volumes":{},"services":{}}\\n' "$FAKE_PROJECT" ;;
  *mysqldump*) echo "GTID_PURGED='test-uuid:1';" ;;
  *"SHOW REPLICA STATUS"*) echo "Slave_IO_Running: Yes" ;;
  *"soak-src-a"*"SELECT @@GLOBAL.SERVER_UUID"*) echo "11111111-1111-1111-1111-111111111111" ;;
  *"soak-src-b"*"SELECT @@GLOBAL.SERVER_UUID"*) echo "22222222-2222-2222-2222-222222222222" ;;
  *"SELECT @@GLOBAL.GTID_EXECUTED"*) echo "11111111-1111-1111-1111-111111111111:1" ;;
esac
""",
                "curl": """#!/bin/sh
case "$*" in
  *"/api/health"*) printf 200 ;;
  *) echo '{"id":"1","state":"RUNNING","owner_worker_id":"soak-w1"}' ;;
esac
""",
                "bash": """#!/bin/sh
case "$1" in
  */scripts/soak/inject.sh) echo $$ > "$FAKE_INJECT_PID"; exec sleep 60 ;;
  *) exec /bin/bash "$@" ;;
esac
""",
                "go": """#!/bin/sh
test "$1" = build && test "$2" = -o || exit 1
cp "$FAKE_LOAD_SCRIPT" "$3"
chmod +x "$3"
""",
            }
            for name, body in commands.items():
                path = fakebin / name
                path.write_text(body)
                path.chmod(0o755)
            fake_load = tmp / "load"
            fake_load.write_text('#!/bin/sh\necho $$ > "$FAKE_LOAD_PID"\nexec sleep 60\n')
            fake_load.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_LOAD_SCRIPT": str(fake_load),
                "FAKE_LOAD_PID": str(tmp / "load.pid"),
                "FAKE_INJECT_PID": str(tmp / "inject.pid"),
                "FAKE_PROJECT": "test-" + tmp.name.lower(),
                "SOAK_WORK": str(tmp / "work"),
                "SOAK_KEEP_UP": "1",
                "SOAK_DUR_SEC": "600",
                "SOAK_WARMUP_SEC": "0",
                "SOAK_FAULT_SET": "smoke",
                "SOAK_FAULT_ROUNDS": "1",
                "SOAK_DISKFULL_ISOLATED": "1",
            })
            log = (tmp / "runner.log").open("w+")
            proc = subprocess.Popen(
                ["bash", str(script)],
                stdout=log,
                stderr=subprocess.STDOUT,
                env=env,
                start_new_session=True,
            )
            load_pid = inject_pid = None
            try:
                deadline = time.monotonic() + 10
                while not (tmp / "load.pid").exists():
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        log.flush()
                        log.seek(0)
                        self.fail(f"load did not start: {log.read()}")
                    time.sleep(0.05)
                load_pid = int((tmp / "load.pid").read_text())
                plan = tmp / "work" / "injection-plan.tsv"
                while not plan.exists() or "kill-worker\t1\n" not in plan.read_text():
                    self.assertLess(time.monotonic(), deadline, "plan did not appear")
                    time.sleep(0.05)
                self.assertEqual(len(plan.read_text().splitlines()), 6)
                snapshots = (tmp / "work" / "snapshot-plan.tsv").read_text().splitlines()
                self.assertEqual(snapshots, [f"s{i}" for i in range(1, 11)] + ["latest", "final"])
                baseline = tmp / "work" / "baseline"
                self.assertEqual((baseline / "source-a-uuid.txt").read_text().strip(),
                                 "11111111-1111-1111-1111-111111111111")
                self.assertEqual((baseline / "source-b-uuid.txt").read_text().strip(),
                                 "22222222-2222-2222-2222-222222222222")
                self.assertEqual((baseline / "source-b-gtid.txt").read_text().strip(),
                                 "11111111-1111-1111-1111-111111111111:1")
                start, end = map(int, (tmp / "work" / "run-window.tsv").read_text().split())
                self.assertEqual(end - start, 600)
                while not (tmp / "inject.pid").exists():
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        log.flush()
                        log.seek(0)
                        self.fail(f"injector did not start: {log.read()}")
                    time.sleep(0.05)
                inject_pid = int((tmp / "inject.pid").read_text())
                other_env = env.copy()
                other_env["SOAK_WORK"] = str(tmp / "other-work")
                other_env["FAKE_LOAD_PID"] = str(tmp / "other-load.pid")
                other = subprocess.Popen(
                    ["bash", str(script)], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                    env=other_env, text=True, start_new_session=True,
                )
                try:
                    try:
                        _, stderr = other.communicate(timeout=3)
                    except subprocess.TimeoutExpired:
                        self.fail("second orchestrator was not refused")
                    self.assertNotEqual(other.returncode, 0)
                    self.assertIn("lock", stderr)
                    self.assertFalse((tmp / "other-load.pid").exists())
                finally:
                    try:
                        os.killpg(other.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                    other.communicate()
                proc.send_signal(signal.SIGTERM)
                self.assertEqual(proc.wait(timeout=10), 143)
                with self.assertRaises(ProcessLookupError, msg="load survived orchestrator"):
                    os.kill(load_pid, 0)
                with self.assertRaises(ProcessLookupError, msg="injector survived orchestrator"):
                    os.kill(inject_pid, 0)
            finally:
                for pid in (load_pid, inject_pid):
                    if pid is None:
                        continue
                    try:
                        os.kill(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()
                log.close()

    def test_term_stops_background_jobs(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        shell = """
KEEP_UP=1
LOAD_BIN=
dc() { echo "unexpected Docker call" >&2; return 1; }
""" + cleanup + """
sleep 60 & LOAD_PID=$!
sleep 60 & SAMPLE_PID=$!
sleep 60 & ROT_PID=$!
sleep 60 & INJECT_PID=$!
printf '%s %s %s %s\\n' "$LOAD_PID" "$SAMPLE_PID" "$ROT_PID" "$INJECT_PID"
wait "$INJECT_PID"
"""
        proc = subprocess.Popen(
            ["bash", "-c", shell],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        children = []
        try:
            children = [int(pid) for pid in proc.stdout.readline().split()]
            self.assertEqual(len(children), 4)
            proc.send_signal(signal.SIGTERM)
            exit_code = proc.wait(timeout=5)
            for pid in children:
                with self.assertRaises(ProcessLookupError, msg=f"job {pid} survived"):
                    os.kill(pid, 0)
            self.assertEqual(exit_code, 143)
        finally:
            for pid in children:
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
            if proc.poll() is None:
                proc.kill()
                proc.wait()
            proc.stdout.close()
            proc.stderr.close()


if __name__ == "__main__":
    unittest.main()
