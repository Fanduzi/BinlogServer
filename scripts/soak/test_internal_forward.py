#!/usr/bin/env python3
# input: internal_forward.py and a fake Docker exec binary
# output: checks binary relay, scoped targets, port collisions and process cleanup
# pos: offline safety regression for the internal-network forwarder
# note: if this file changes, update this header and scripts/soak/README.md.
import json
import os
from pathlib import Path
import select
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest


SCRIPT = Path(__file__).with_name("internal_forward.py")


class ForwardTest(unittest.TestCase):
    def ports(self):
        sockets = [socket.socket() for _ in range(8)]
        try:
            for sock in sockets:
                sock.bind(("127.0.0.1", 0))
            return [sock.getsockname()[1] for sock in sockets]
        finally:
            for sock in sockets:
                sock.close()

    def start(self, root, ports):
        fakebin = root / "bin"
        fakebin.mkdir()
        docker = fakebin / "docker"
        docker.write_text("""#!/usr/bin/env python3
import json, os, sys
with open(os.environ["FAKE_LOG"], "a") as f:
    f.write(json.dumps([os.getpid(), sys.argv[1:]]) + "\\n")
try:
    while True:
        data = os.read(0, 65536)
        if not data:
            break
        os.write(1, data)
except OSError:
    pass
""")
        docker.chmod(0o755)
        env = os.environ.copy()
        env.update({"PATH": str(fakebin) + os.pathsep + env["PATH"],
                    "FAKE_LOG": str(root / "docker.log")})
        return subprocess.Popen([sys.executable, str(SCRIPT), "isolated2", *map(str, ports)],
                                env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

    def ready(self, process):
        readable, _, _ = select.select([process.stdout], [], [], 5)
        self.assertTrue(readable, "forwarder did not become ready")
        self.assertEqual(process.stdout.readline().strip(), "READY")

    def test_binary_traffic_reaches_only_expected_targets(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ports = self.ports()
            process = self.start(root, ports)
            try:
                self.ready(process)
                payload = b"binary \x00\xff payload"
                for port in ports:
                    with socket.create_connection(("127.0.0.1", port), timeout=3) as client:
                        client.sendall(payload)
                        received = b""
                        while len(received) < len(payload):
                            received += client.recv(len(payload) - len(received))
                        self.assertEqual(received, payload)
                deadline = time.monotonic() + 5
                log = root / "docker.log"
                while not log.exists() or len(log.read_text().splitlines()) < 8:
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.01)
                calls = [json.loads(line)[1] for line in log.read_text().splitlines()]
                self.assertEqual([call[:3] for call in calls],
                                 [["exec", "-i", "isolated2-proxy"]] * 8)
                self.assertEqual([call[-2:] for call in calls],
                                 [["src-a", "3306"], ["src-b", "3306"], ["s3mock", "9090"],
                                  ["proxy", "9999"], ["proxy", "23306"], ["cp", "8080"],
                                  ["w1", "8081"], ["w2", "8081"]])
            finally:
                process.terminate()
                process.communicate(timeout=8)
            self.assertEqual(process.returncode, 0)

    def test_occupied_port_fails_and_releases_previous_listeners(self):
        with tempfile.TemporaryDirectory() as directory, socket.socket() as occupied:
            ports = self.ports()
            occupied.bind(("127.0.0.1", ports[1]))
            occupied.listen()
            process = self.start(Path(directory), ports)
            stdout, stderr = process.communicate(timeout=5)
            self.assertNotEqual(process.returncode, 0)
            self.assertNotIn("READY", stdout)
            with socket.socket() as check:
                check.bind(("127.0.0.1", ports[0]))

    def test_termination_reaps_active_docker_exec(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ports = self.ports()
            process = self.start(root, ports)
            self.ready(process)
            client = socket.create_connection(("127.0.0.1", ports[0]), timeout=3)
            try:
                client.sendall(b"hold")
                self.assertEqual(client.recv(4), b"hold")
                log = root / "docker.log"
                child_pid = json.loads(log.read_text().splitlines()[0])[0]
                process.send_signal(signal.SIGTERM)
                process.communicate(timeout=8)
                self.assertEqual(process.returncode, 0)
                with self.assertRaises(ProcessLookupError):
                    os.kill(child_pid, 0)
            finally:
                client.close()
                if process.poll() is None:
                    process.kill()
                    process.communicate()


if __name__ == "__main__":
    unittest.main()
