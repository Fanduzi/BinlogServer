#!/usr/bin/env python3
# input: object 503 injection and simulated proxy, source and sleep commands
# output: checks routing, recovery, interruption and incomplete-injection refusal
# pos: offline safety regression for the smoke object-storage outage
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


class ObjectOutageTest(unittest.TestCase):
    def inject(self, initial="minio", failure="", interrupt=False, concurrent=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            state = root / "state"
            state.write_text(initial)
            curl = fakebin / "curl"
            curl.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_CURL_LOG"
case "$*" in
  */status*) printf '{"source":{"to":"a"},"minio":{"to":"%s"}}\\n' "$(cat "$FAKE_STATE")" ;;
  *"name=minio&to=http503"*)
    echo http503 > "$FAKE_STATE"
    owner=$(printf '%s' "$*" | sed -n 's/.*[?&]owner=\\([0-9a-f]*\\).*/\\1/p')
    [ "$FAKE_FAILURE" != other_actor ] || owner=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
    echo "$owner" > "$FAKE_OWNER"
    [ "$FAKE_FAILURE" != switch ] && [ "$FAKE_FAILURE" != other_actor ] ;;
  *"name=minio&to=minio"*)
    [ "$FAKE_FAILURE" != restore ] || exit 1
    if [ "$FAKE_FAILURE" = race_restore ]; then
      echo gone > "$FAKE_STATE"
      case "$*" in *"&if=http503"*) exit 1 ;; esac
    fi
    expected=$(printf '%s' "$*" | sed -n 's/.*[?&]if_owner=\\([0-9a-f]*\\).*/\\1/p')
    [ -z "$expected" ] || [ "$expected" = "$(cat "$FAKE_OWNER")" ] || exit 1
    echo minio > "$FAKE_STATE" ;;
  */capabilities*)
    [ "$FAKE_FAILURE" != old_proxy ] || exit 1
    printf '{"conditional_switch":true,"conditional_switch_owner":true}\\n' ;;
esac
""")
            curl.chmod(0o755)
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
[ "$FAKE_FAILURE" != seal ]
""")
            docker.chmod(0o755)
            sleeper = fakebin / "sleep"
            sleeper.write_text('#!/bin/sh\n[ "$FAKE_INTERRUPT" = 1 ] && exec /bin/sleep "$1"\nexit 0\n')
            sleeper.chmod(0o755)
            env = os.environ.copy()
            env.update({"PATH": str(fakebin) + os.pathsep + env["PATH"],
                        "FAKE_CURL_LOG": str(root / "curl.log"), "FAKE_STATE": str(state),
                        "FAKE_OWNER": str(root / "owner"),
                        "FAKE_DOCKER_LOG": str(root / "docker.log"), "FAKE_FAILURE": failure,
                        "FAKE_INTERRUPT": "1" if interrupt else "0",
                        "SOAK_WORK": str(root), "SOAK_INJECTIONS": str(root / "injections.tsv")})
            command = ["bash", str(Path(__file__).with_name("inject.sh")), "minio-503",
                       "30" if interrupt else "5"]
            if interrupt:
                proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE,
                                        stderr=subprocess.PIPE, text=True, start_new_session=True)
                done = False
                try:
                    deadline = time.monotonic() + 5
                    while state.read_text().strip() != "http503":
                        self.assertIsNone(proc.poll())
                        self.assertLess(time.monotonic(), deadline)
                        time.sleep(0.01)
                    if concurrent:
                        state.write_text("gone")
                    proc.send_signal(signal.SIGTERM)
                    stdout, stderr = proc.communicate(timeout=5)
                    done = True
                    result = subprocess.CompletedProcess(command, proc.returncode, stdout, stderr)
                finally:
                    if not done:
                        try:
                            os.killpg(proc.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                        proc.communicate()
            else:
                result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=5)
            def read(name):
                path = root / name
                return path.read_text() if path.exists() else ""
            return result, state.read_text().strip(), read("curl.log"), read("injections.tsv")

    def test_success_restores_original_target(self):
        result, state, _, records = self.inject()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(state, "minio")
        self.assertIn("\tminio-503\t", records)

    def test_unknown_original_target_is_not_overwritten(self):
        result, state, calls, records = self.inject(initial="gone")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state, "gone")
        self.assertNotIn("name=minio&to=", calls)
        self.assertEqual(records, "")

    def test_old_proxy_is_refused_before_routing(self):
        result, state, calls, records = self.inject(failure="old_proxy")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state, "minio")
        self.assertNotIn("name=minio&to=", calls)
        self.assertEqual(records, "")

    def test_failed_switch_or_seal_restores_without_record(self):
        for failure in ("switch", "seal"):
            with self.subTest(failure=failure):
                result, state, _, records = self.inject(failure=failure)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(state, "minio")
                self.assertEqual(records, "")

    def test_failed_recovery_is_not_recorded(self):
        result, state, _, records = self.inject(failure="restore")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state, "http503")
        self.assertEqual(records, "")

    def test_route_changed_during_recovery_is_not_overwritten(self):
        result, state, _, records = self.inject(failure="race_restore")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state, "gone")
        self.assertEqual(records, "")

    def test_another_injector_owns_same_503_route(self):
        result, state, _, records = self.inject(failure="other_actor")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state, "http503")
        self.assertEqual(records, "")

    def test_termination_restores_and_concurrent_change_is_preserved(self):
        for concurrent in (False, True):
            with self.subTest(concurrent=concurrent):
                result, state, _, records = self.inject(interrupt=True, concurrent=concurrent)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(state, "gone" if concurrent else "minio")
                self.assertEqual(records, "")

    def test_cleanup_reaps_sleep_even_before_its_pid_is_assigned(self):
        source = Path(__file__).with_name("inject.sh").read_text()
        cleanup = source[source.index("minio_route_cleanup() {"):source.index('case "$fault" in')]
        with tempfile.TemporaryDirectory() as directory:
            pid_path = Path(directory) / "sleep.pid"
            shell = """
set -euo pipefail
restore_minio_route() { :; }
""" + cleanup + """
trap minio_route_cleanup EXIT
trap 'exit 143' TERM
sleep 60 &
echo "$!" > "$PID_PATH"
wait
"""
            env = os.environ.copy()
            env["PID_PATH"] = str(pid_path)
            proc = subprocess.Popen(["bash", "-c", shell], env=env, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.DEVNULL, start_new_session=True)
            child = None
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


if __name__ == "__main__":
    unittest.main()
