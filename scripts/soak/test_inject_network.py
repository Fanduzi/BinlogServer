#!/usr/bin/env python3
# input: source network and worker faults with simulated Docker/proxy commands
# output: checks faults target the current source and correct isolated project
# pos: offline regression for repeated faults and project scoping
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


class NetworkInjectionTest(unittest.TestCase):
    def inject(self, fault, current, prefix="soak", proxy_ctrl=None, project=None,
               failure="", interrupt=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  *"inspect"*"src-a"*)
    if [ "$FAKE_FAILURE" = bad_ip ]; then echo "10.0.0.1;not-an-ip"; else echo "10.0.0.1"; fi ;;
  *"inspect"*"src-b"*) echo "10.0.0.2" ;;
  *"inspect"*"s3mock"*) echo "10.0.0.3" ;;
  *inspect*) exit 1 ;;
  *"tc qdisc add"*)
    if [ "$FAKE_FAILURE" = install ]; then
      case "$*" in *" && "*) exit 1 ;; esac
    fi ;;
  *"tc qdisc del dev eth0 root"*)
    case "$*" in *"iptables -F"*) : ;; *) [ "$FAKE_FAILURE" != recovery ] || exit 1 ;; esac ;;
  *"iptables -D"*) [ "$FAKE_FAILURE" != recovery ] || exit 1 ;;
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
                "FAKE_FAILURE": failure,
                "SOAK_CONTAINER_PREFIX": prefix,
                "SOAK_API_PORT": "19080",
                "SOAK_PROXY_CTRL_PORT": "30999",
                "SOAK_S3_PORT": "30001",
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
            })
            if proxy_ctrl is not None:
                env["SOAK_PROXY_CTRL"] = proxy_ctrl
            if project is not None:
                env["COMPOSE_PROJECT_NAME"] = project
            log = root / "docker.log"
            command = ["bash", str(Path(__file__).with_name("inject.sh")), fault,
                       "30" if interrupt else "0"]
            if interrupt:
                proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE,
                                        stderr=subprocess.PIPE, text=True, start_new_session=True)
                communicated = False
                try:
                    deadline = time.monotonic() + 5
                    while not log.exists() or ("tc qdisc add" not in log.read_text()
                                               and "iptables -A" not in log.read_text()):
                        self.assertIsNone(proc.poll())
                        self.assertLess(time.monotonic(), deadline)
                        time.sleep(0.01)
                    proc.send_signal(signal.SIGTERM)
                    stdout, stderr = proc.communicate(timeout=5)
                    communicated = True
                    result = subprocess.CompletedProcess(command, proc.returncode, stdout, stderr)
                finally:
                    if not communicated:
                        try:
                            os.killpg(proc.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                        proc.communicate()
            else:
                result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=5)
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

    def test_throttle_rate_limits_the_s3mock_leg(self):
        result, docker, records = self.inject("minio-throttle", "a")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("netem rate 64kbit", docker)
        self.assertIn("10.0.0.3", docker)
        self.assertIn("tc qdisc del", docker)
        self.assertIn("\tminio-throttle\t", records)
        self.assertEqual(records.split("\t")[2], "s3mock")
        self.assertIn("UPLOAD_LATE", records)

    def test_unknown_source_is_not_recorded(self):
        result, docker, records = self.inject("netcut", "unknown")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("iptables -A", docker)
        self.assertEqual(records, "")

    def test_invalid_inspected_address_never_reaches_network_commands(self):
        for fault in ("netem", "netcut", "halfopen"):
            with self.subTest(fault=fault):
                result, docker, records = self.inject(fault, "a", failure="bad_ip")
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("tc qdisc", docker)
                self.assertNotIn("iptables", docker)
                self.assertEqual(records, "")

    def test_failed_install_or_recovery_is_not_recorded(self):
        for fault, failure in (("netem", "install"), ("netem", "recovery"),
                               ("minio-throttle", "install"), ("minio-throttle", "recovery"),
                               ("netcut", "recovery"), ("halfopen", "recovery")):
            with self.subTest(fault=fault, failure=failure):
                result, docker, records = self.inject(fault, "a", failure=failure)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("tc qdisc del" if fault in ("netem", "minio-throttle") else "iptables -D", docker)
                self.assertNotIn("iptables -F", docker)
                self.assertEqual(records, "")

    def test_termination_restores_network_and_does_not_record(self):
        for fault in ("netem", "netcut", "halfopen", "minio-throttle"):
            with self.subTest(fault=fault):
                result, docker, records = self.inject(fault, "a", interrupt=True)
                self.assertEqual(result.returncode, 143)
                self.assertIn("tc qdisc del" if fault in ("netem", "minio-throttle") else "iptables -D", docker)
                self.assertNotIn("iptables -F", docker)
                self.assertEqual(records, "")

    def test_cleanup_reaps_sleep_before_pid_assignment(self):
        source = Path(__file__).with_name("inject.sh").read_text()
        cleanup = source[source.index("network_cleanup() {"):source.index("network_guard() {")]
        with tempfile.TemporaryDirectory() as directory:
            pid_path = Path(directory) / "sleep.pid"
            shell = """
set -euo pipefail
network_restore() { :; }
""" + cleanup + """
trap network_cleanup EXIT
trap 'exit 143' TERM
sleep 60 &
echo "$!" > "$PID_PATH"
wait
"""
            env = os.environ.copy()
            env["PID_PATH"] = str(pid_path)
            proc = subprocess.Popen(["bash", "-c", shell], env=env, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.DEVNULL, start_new_session=True)
            try:
                deadline = time.monotonic() + 5
                while not pid_path.exists():
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.01)
                child = int(pid_path.read_text())
                proc.send_signal(signal.SIGTERM)
                self.assertEqual(proc.wait(timeout=5), 143)
                with self.assertRaises(ProcessLookupError):
                    os.kill(child, 0)
            finally:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()

    def test_fault_targets_only_its_own_named_containers(self):
        result, docker, _ = self.inject("netcut", "b", prefix="isolated")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("isolated-src-b", docker)
        self.assertIn("isolated-proxy", docker)
        self.assertNotIn("soak-src-b", docker)
        self.assertNotIn("soak-proxy", docker)

    def test_foreign_proxy_is_rejected_before_injection(self):
        result, docker, records = self.inject(
            "netcut", "b", prefix="isolated", proxy_ctrl="http://127.0.0.1:29999"
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(docker, "")
        self.assertEqual(records, "")

    def test_foreign_compose_project_is_rejected_before_injection(self):
        result, docker, records = self.inject(
            "netcut", "b", prefix="isolated", project="binlog-soak"
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(docker, "")
        self.assertEqual(records, "")

    def test_killed_worker_restarts_in_its_own_compose_project(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text('#!/bin/sh\nprintf "%s: %s\\n" "$COMPOSE_PROJECT_NAME" "$*" >> "$FAKE_LOG"\n')
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text('#!/bin/sh\necho \'{"owner_worker_id":"isolated-w2"}\'\n')
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "SOAK_CONTAINER_PREFIX": "isolated", "SOAK_API_PORT": "19080",
                "SOAK_PROXY_CTRL_PORT": "30999", "SOAK_S3_PORT": "30001",
                "SOAK_TASK_ID": "1", "SOAK_WORK": str(root), "FAKE_LOG": str(root / "docker.log"),
            })
            result = subprocess.run(
                ["bash", str(Path(__file__).with_name("inject.sh")), "kill-worker", "0"],
                env=env, capture_output=True, text=True, timeout=5,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            log = (root / "docker.log").read_text()
            self.assertIn("binlog-isolated: kill -s KILL isolated-w2", log)
            self.assertIn("binlog-isolated: compose", log)
            self.assertIn("up -d w2", log)
            self.assertNotIn("soak-w2", log)


if __name__ == "__main__":
    unittest.main()
