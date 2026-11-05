#!/usr/bin/env python3
# input: run-soak.sh preflight, scoped endpoints, cleanup and signal traps
# output: checks isolation, evidence loss, forwarder lifecycle and process cleanup
# pos: isolated orchestrator safety test; does not start Docker or MySQL
# note: if this file changes, update this header and scripts/soak/README.md.
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import tempfile
import time
import unittest


def _diskfull_stub(root):
    (root / "w1data").mkdir(exist_ok=True)
    (root / "w2data").mkdir(exist_ok=True)
    (root / "bin").mkdir(exist_ok=True)
    df = root / "bin" / "df"
    df.write_text("""#!/bin/sh
last=""
for a in "$@"; do last="$a"; done
case "$last" in
  */w1data) dev=/dev/disk91 ;;
  */w2data) dev=/dev/disk92 ;;
  *) dev=/dev/disk3 ;;
esac
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\n'
printf '%s 8388608 1024 8387584 1%% %s\\n' "$dev" "$last"
""")
    df.chmod(0o755)
    return {
        "SOAK_W1_DATA_DIR": str(root / "w1data"),
        "SOAK_W2_DATA_DIR": str(root / "w2data"),
    }


class ShutdownTest(unittest.TestCase):
    def test_isolated_compose_config_must_match_names_and_ports(self):
        keys = ("SOAK_SRC_A_PORT", "SOAK_SRC_B_PORT", "SOAK_S3_PORT", "SOAK_PROXY_CTRL_PORT",
                "SOAK_PROXY_SRC_PORT", "SOAK_PROXY_META_PORT", "SOAK_PROXY_OBJ_PORT",
                "SOAK_API_PORT", "SOAK_W1_HEALTH_PORT", "SOAK_W2_HEALTH_PORT")
        sockets = [socket.socket() for _ in keys]
        try:
            for sock in sockets:
                sock.bind(("127.0.0.1", 0))
            ports = dict(zip(keys, (str(sock.getsockname()[1]) for sock in sockets)))
        finally:
            for sock in sockets:
                sock.close()
        names = ("src-a", "src-b", "meta", "s3mock", "http503", "proxy", "proxy-meta", "cp", "w1", "w2", "restore")
        services = {name: {"container_name": "isolated-" + name} for name in names}
        for worker in ("w1", "w2"):
            services[worker]["environment"] = {"BINLOG_SERVER_CLUSTER_WORKER_ID": "isolated-" + worker}
        for name, target, key in (
            ("src-a", 3306, keys[0]), ("src-b", 3306, keys[1]), ("s3mock", 9090, keys[2]),
            ("proxy", 9999, keys[3]), ("proxy", 23306, keys[4]), ("proxy-meta", 23316, keys[5]),
            ("proxy", 29000, keys[6]), ("cp", 8080, keys[7]),
            ("w1", 8081, keys[8]), ("w2", 8081, keys[9]),
        ):
            services[name].setdefault("ports", []).append(
                {"target": target, "published": ports[key], "host_ip": "127.0.0.1", "protocol": "tcp"}
            )
        config = {"name": "binlog-isolated", "volumes": {}, "services": services,
                  "networks": {"default": {"name": "binlog-isolated_default", "internal": True}}}
        script = Path(__file__).with_name("run-soak.sh")
        for mode in ("valid", "foreign_name", "wrong_port", "public_port", "internal",
                     "internal_public_network", "internal_published_port", "internal_host",
                     "internal_other_network", "internal_h1"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text("""#!/bin/sh
case "$*" in
  *"config --format json") printf '%s\\n' "$FAKE_CONFIG" ;;
  "volume ls --format {{.Name}}"|"network ls --format {{.Name}}"|"ps -a --format {{.Names}}"|"ps -aq --filter "*)
    exit 0 ;;
  *) echo "$*" >> "$FAKE_MUTATIONS"; exit 55 ;;
esac
""")
                docker.chmod(0o755)
                current = json.loads(json.dumps(config))
                if mode == "foreign_name":
                    current["services"]["w1"]["container_name"] = "soak-w1"
                elif mode == "wrong_port":
                    current["services"]["cp"]["ports"][0]["published"] = "18080"
                elif mode == "public_port":
                    current["services"]["cp"]["ports"][0]["host_ip"] = "0.0.0.0"
                elif mode.startswith("internal"):
                    for service in current["services"].values():
                        service.pop("ports", None)
                    if mode == "internal_public_network":
                        current["networks"]["default"]["internal"] = False
                    elif mode == "internal_published_port":
                        current["services"]["cp"]["ports"] = [
                            {"target": 8080, "published": ports["SOAK_API_PORT"],
                             "host_ip": "127.0.0.1", "protocol": "tcp"}
                        ]
                    elif mode == "internal_host":
                        current["services"]["cp"]["network_mode"] = "host"
                    elif mode == "internal_other_network":
                        current["networks"]["shared"] = {"name": "shared", "internal": True}
                env = os.environ.copy()
                env.update(ports)
                env.update({
                    "PATH": str(fakebin) + os.pathsep + env["PATH"],
                    "FAKE_CONFIG": json.dumps(current), "FAKE_MUTATIONS": str(root / "mutations"),
                    "SOAK_WORK": str(root / "work"), "SOAK_CONTAINER_PREFIX": "isolated",
                    "SOAK_FAULT_SET": "smoke", "SOAK_DISKFULL_ISOLATED": "1",
                    "SOAK_PREFLIGHT_ONLY": "1",
                })
                env.update(_diskfull_stub(root))
                if mode.startswith("internal"):
                    env["SOAK_INTERNAL_FORWARD"] = "1"
                    env["SOAK_VERDICT_PROFILE"] = "h1" if mode == "internal_h1" else "smoke"
                result = subprocess.run(["bash", str(script)], env=env,
                                        capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode == 0, mode in ("valid", "internal"), result.stderr)
                self.assertFalse((root / "mutations").exists())
                self.assertFalse((root / "work").exists())

    def test_preflight_only_does_not_start_or_create_evidence(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
case "$*" in
  *"config --format json") printf '{"name":"test-%s","volumes":{},"services":{}}\\n' "$FAKE_ID" ;;
  "volume ls --format {{.Name}}"|"network ls --format {{.Name}}"|"ps -a --format {{.Names}}"|"ps -aq --filter "*)
    exit 0 ;;
  *) echo "$*" >> "$FAKE_MUTATIONS"; exit 55 ;;
esac
""")
            docker.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_ID": root.name.lower(), "FAKE_MUTATIONS": str(root / "mutations"),
                "SOAK_WORK": str(root / "work"), "SOAK_PREFLIGHT_ONLY": "1",
                "SOAK_FAULT_SET": "smoke", "SOAK_DISKFULL_ISOLATED": "1",
            })
            env.update(_diskfull_stub(root))
            result = subprocess.run(["bash", str(script)], env=env,
                                    capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("disk isolation not yet verified", result.stdout)
            self.assertFalse((root / "mutations").exists())
            self.assertFalse((root / "work").exists())

    def test_stale_worker_state_reported_in_preflight_and_wiped_in_runs(self):
        script = Path(__file__).with_name("run-soak.sh")
        for preflight in (True, False):
            with self.subTest(preflight=preflight), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text("""#!/bin/sh
case "$*" in
  *"config --format json") printf '{"name":"test-%s","volumes":{},"services":{}}\\n' "$FAKE_ID" ;;
  "volume ls --format {{.Name}}"|"network ls --format {{.Name}}"|"ps -a --format {{.Names}}"|"ps -aq --filter "*)
    exit 0 ;;
  *) echo "$*" >> "$FAKE_MUTATIONS"; exit 55 ;;
esac
""")
                docker.chmod(0o755)
                env = os.environ.copy()
                env.update({
                    "PATH": str(fakebin) + os.pathsep + env["PATH"],
                    "FAKE_ID": root.name.lower(), "FAKE_MUTATIONS": str(root / "mutations"),
                    "SOAK_WORK": str(root / "work"),
                    "SOAK_FAULT_SET": "smoke", "SOAK_DISKFULL_ISOLATED": "1",
                })
                if preflight:
                    env["SOAK_PREFLIGHT_ONLY"] = "1"
                env.update(_diskfull_stub(root))
                stale = root / "w2data" / "1" / ".source-chain"
                stale.parent.mkdir(parents=True)
                stale.write_text("3ab2b1bd-d8f9-11f1-a313-8aeb7c775970\n")
                result = subprocess.run(["bash", str(script)], env=env,
                                        capture_output=True, text=True, timeout=5)
                if preflight:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("stale state", result.stdout)
                    self.assertTrue(stale.exists())
                else:
                    self.assertIn("wiping stale state", result.stdout + result.stderr)
                    self.assertFalse(stale.exists())

    def test_isolated_project_rejects_an_occupied_port(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory, socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            port = listener.getsockname()[1]
            others = [str(i) for i in range(34000, 34010) if i != port][:9]
            root = Path(directory)
            env = os.environ.copy()
            env.update({
                "SOAK_CONTAINER_PREFIX": "isolated", "SOAK_WORK": str(root / "work"),
                "SOAK_FAULT_SET": "smoke", "SOAK_DISKFULL_ISOLATED": "1",
                "SOAK_SRC_A_PORT": str(port), "SOAK_SRC_B_PORT": others[0],
                "SOAK_S3_PORT": others[1], "SOAK_PROXY_CTRL_PORT": others[2],
                "SOAK_PROXY_SRC_PORT": others[3], "SOAK_PROXY_META_PORT": others[7],
                "SOAK_PROXY_OBJ_PORT": others[8], "SOAK_API_PORT": others[4],
                "SOAK_W1_HEALTH_PORT": others[5], "SOAK_W2_HEALTH_PORT": others[6],
            })
            env.update(_diskfull_stub(root))
            result = subprocess.run(["bash", str(script)], env=env,
                                    capture_output=True, text=True, timeout=5)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(f"port {port} is unavailable", result.stderr)
            self.assertFalse((root / "work").exists())

    def test_isolated_project_rejects_foreign_endpoints_before_docker(self):
        script = Path(__file__).with_name("run-soak.sh")
        ports = {
            "SOAK_SRC_A_PORT": "34306", "SOAK_SRC_B_PORT": "34307",
            "SOAK_S3_PORT": "30001", "SOAK_PROXY_CTRL_PORT": "30999",
            "SOAK_PROXY_SRC_PORT": "34316", "SOAK_PROXY_META_PORT": "34326",
            "SOAK_PROXY_OBJ_PORT": "30002", "SOAK_API_PORT": "19080",
            "SOAK_W1_HEALTH_PORT": "19081", "SOAK_W2_HEALTH_PORT": "19082",
        }
        for change in ({"SOAK_API_PORT": ""}, {"SOAK_API_PORT": "34306"},
                       {"COMPOSE_PROJECT_NAME": "binlog-soak"},
                       {"SOAK_API": "http://127.0.0.1:18080"},
                       {"SOAK_PROXY_CTRL": "http://127.0.0.1:29999"},
                       {"SOAK_S3_HTTP": "http://127.0.0.1:29001"},
                       {"SOAK_SRC_DSN_HOST": "external.example"},
                       {"SOAK_W1_METRICS": "http://127.0.0.1:18081"}):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text('#!/bin/sh\necho called > "$FAKE_DOCKER_MARKER"\nexit 99\n')
                docker.chmod(0o755)
                env = os.environ.copy()
                env.update(ports)
                env.update({
                    "PATH": str(fakebin) + os.pathsep + env["PATH"],
                    "FAKE_DOCKER_MARKER": str(root / "called"),
                    "SOAK_WORK": str(root / "work"),
                    "SOAK_CONTAINER_PREFIX": "isolated",
                    "SOAK_FAULT_SET": "smoke",
                    "SOAK_DISKFULL_ISOLATED": "1",
                })
                env.update(_diskfull_stub(root))
                env.update(change)
                result = subprocess.run(["bash", str(script)], env=env,
                                        capture_output=True, text=True, timeout=5)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((root / "called").exists())
                self.assertFalse((root / "work").exists())

    def test_existing_compose_resources_are_not_touched(self):
        script = Path(__file__).with_name("run-soak.sh")
        for mode in ("volume", "network", "container", "project", "unavailable"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text("""#!/bin/sh
case "$*" in
  *"config --format json")
    [ "$FAKE_MODE" != unavailable ] || exit 1
    echo '{"name":"test-project","volumes":{"data":{"name":"test-volume"}},"networks":{"default":{"name":"test-network"}},"services":{"src":{"container_name":"test-container"}}}' ;;
  "volume ls --format {{.Name}}")
    [ "$FAKE_MODE" != volume ] || echo test-volume ;;
  "network ls --format {{.Name}}")
    [ "$FAKE_MODE" != network ] || echo test-network ;;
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
                env.update(_diskfull_stub(root))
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

    def test_full_fault_set_refuses_unprovisioned_clock_vm_before_start(self):
        script = Path(__file__).with_name("run-soak.sh")
        base = Path("/nonexistent-vm-base")
        cases = [
            ({"SOAK_VM_BASE": "", "SOAK_VM_ARTIFACTS": ""}, "SOAK_VM_BASE"),
            ({"SOAK_VM_BASE": str(base), "SOAK_VM_ARTIFACTS": ""}, "SOAK_VM_ARTIFACTS"),
        ]
        for envvars, marker in cases:
            with self.subTest(marker=marker), tempfile.TemporaryDirectory() as directory:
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
                env.update(_diskfull_stub(root))
                env.update(envvars)
                result = subprocess.run(
                    ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("clock injection requires", result.stderr)
                self.assertFalse((root / "called").exists())
                self.assertFalse((root / "work").exists())

    def test_clock_fault_set_refuses_missing_vm_ports(self):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "vmbase").mkdir()
            (root / "vmbase" / "guest-root.ext4").write_text("x")
            (root / "artifacts").mkdir()
            (root / "artifacts" / "manifest.json").write_text("{}")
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
                "SOAK_VM_BASE": str(root / "vmbase"),
                "SOAK_VM_ARTIFACTS": str(root / "artifacts"),
                "FAKE_DOCKER_MARKER": str(root / "called"),
            })
            env.update(_diskfull_stub(root))
            result = subprocess.run(
                ["bash", str(script)], env=env, capture_output=True, text=True, timeout=5
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("SOAK_VM_AGENT_PORT", result.stderr)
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
        self.assert_orchestrator_reaps_load("term")

    def test_missing_evidence_interrupts_running_injection(self):
        for missing in ("directory", "metrics", "snapshot_plan", "baseline", "source", "sampler", "warmup"):
            with self.subTest(missing=missing):
                self.assert_orchestrator_reaps_load(missing)

    def assert_orchestrator_reaps_load(self, trigger):
        script = Path(__file__).with_name("run-soak.sh")
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            if trigger == "source":
                source = tmp / "repo" / "scripts" / "soak"
                source.mkdir(parents=True)
                (source / "run-soak.sh").write_text(script.read_text())
                (source / "inject.sh").write_text("# fake injector\n")
                (source / "verdict.py").write_text("# fake verifier\n")
                script = source / "run-soak.sh"
            fakebin = tmp / "bin"
            fakebin.mkdir()
            commands = {
                "docker": """#!/bin/sh
case "$*" in
  *"config --format json") printf '{"name":"%s","volumes":{},"services":{}}\\n' "$FAKE_PROJECT" ;;
  *mysqldump*) echo "GTID_PURGED='test-uuid:1';" ;;
  *"SHOW REPLICA STATUS"*) printf 'Replica_IO_Running: Yes\\nReplica_SQL_Running: Yes\\n' ;;
  *"inspect -f"*"soak-restore"*) printf '%064d\\n' 1 ;;
  *"inspect -f"*"soak-src-a"*) printf '%064d\\n' 2 ;;
  *"inspect -f"*"soak-src-b"*) printf '%064d\\n' 3 ;;
  *"inspect -f"*"soak-meta"*) printf '%064d\\n' 4 ;;
  *"soak-src-a"*"SELECT @@GLOBAL.SERVER_UUID"*) echo "11111111-1111-1111-1111-111111111111" ;;
  *"soak-src-b"*"SELECT @@GLOBAL.SERVER_UUID"*) echo "22222222-2222-2222-2222-222222222222" ;;
  *"SELECT @@GLOBAL.GTID_EXECUTED"*) echo "11111111-1111-1111-1111-111111111111:1" ;;
esac
""",
                "curl": """#!/bin/sh
case "$*" in
  *"/api/health"*) printf 200 ;;
  *"/metrics"*) printf 'go_goroutines 10\\nprocess_resident_memory_bytes 100\\nprocess_open_fds 5\\nbinlog_server_upload_failures_total 0\\nbinlog_server_source_switchovers_total 0\\n' ;;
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
                "SOAK_WARMUP_SEC": "60" if trigger == "warmup" else "0",
                "SOAK_FAULT_SET": "smoke",
                "SOAK_FAULT_ROUNDS": "1",
                "SOAK_DISKFULL_ISOLATED": "1",
            })
            env.update(_diskfull_stub(tmp))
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
                if trigger != "warmup":
                    while not (tmp / "inject.pid").exists():
                        if proc.poll() is not None or time.monotonic() >= deadline:
                            log.flush()
                            log.seek(0)
                            self.fail(f"injector did not start: {log.read()}")
                        time.sleep(0.05)
                    inject_pid = int((tmp / "inject.pid").read_text())
                else:
                    while "phase3:" not in (tmp / "work" / "logs" / "orchestrator.log").read_text():
                        self.assertLess(time.monotonic(), deadline, "warmup did not start")
                        time.sleep(0.05)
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
                if trigger == "term":
                    proc.send_signal(signal.SIGTERM)
                    self.assertEqual(proc.wait(timeout=10), 143)
                else:
                    if trigger == "sampler":
                        output = (tmp / "work" / "logs" / "orchestrator.log").read_text()
                        sample_line = next(line for line in output.splitlines() if "sampler_pid=" in line)
                        sampler_pid = int(sample_line.split("sampler_pid=")[1].split()[0])
                        os.kill(sampler_pid, signal.SIGTERM)
                    else:
                        paths = {
                            "directory": tmp / "work",
                            "warmup": tmp / "work",
                            "metrics": tmp / "work" / "metrics.tsv",
                            "snapshot_plan": tmp / "work" / "snapshot-plan.tsv",
                            "baseline": tmp / "work" / "baseline" / "gtid.txt",
                            "source": tmp / "repo",
                        }
                        path = paths[trigger]
                        path.rename(path.with_name(path.name + ".removed"))
                    try:
                        self.assertNotEqual(proc.wait(timeout=8), 0)
                    except subprocess.TimeoutExpired:
                        self.fail(f"orchestrator continued after {trigger} disappeared")
                    log.flush()
                    log.seek(0)
                    self.assertIn("evidence", log.read().lower())
                with self.assertRaises(ProcessLookupError, msg="load survived orchestrator"):
                    os.kill(load_pid, 0)
                if inject_pid is not None:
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
sleep 60 & FORWARD_PID=$!
printf '%s %s %s %s %s\\n' "$LOAD_PID" "$SAMPLE_PID" "$ROT_PID" "$INJECT_PID" "$FORWARD_PID"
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
            self.assertEqual(len(children), 5)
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

    def test_term_during_verdict_stops_only_its_docker_processes(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            token = "a" * 32
            restore_id = "b" * 64
            helper_id = "c" * 12
            src_a_id = "d" * 64
            src_b_id = "e" * 64
            meta_id = "f" * 64
            log = root / "docker.log"
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$DOCKER_LOG"
case "$1" in
  ps) echo "$HELPER_ID" ;;
  inspect) case "$*" in
    *"$RESTORE_ID"*) echo '/isolated-restore binlog-isolated' ;;
    *"$SRC_A_ID"*) echo '/isolated-src-a binlog-isolated' ;;
    *"$SRC_B_ID"*) echo '/isolated-src-b binlog-isolated' ;;
    *"$META_ID"*) echo '/isolated-meta binlog-isolated' ;;
  esac ;;
esac
""")
            docker.chmod(0o755)
            shell = """
set -euo pipefail
KEEP_UP=1 SOAK_CONTAINER_PREFIX=isolated project=binlog-isolated
VERDICT_TOKEN="$TOKEN" restore_id="$RESTORE_ID"
src_a_id="$SRC_A_ID" src_b_id="$SRC_B_ID" meta_id="$META_ID"
dc() { return 1; }
""" + cleanup + """
sleep 60 & VERDICT_PID=$!
echo ready
wait "$VERDICT_PID"
"""
            env = os.environ.copy()
            env.update({"PATH": str(fakebin) + os.pathsep + env["PATH"],
                        "DOCKER_LOG": str(log), "TOKEN": token,
                        "RESTORE_ID": restore_id, "HELPER_ID": helper_id,
                        "SRC_A_ID": src_a_id, "SRC_B_ID": src_b_id, "META_ID": meta_id})
            proc = subprocess.Popen(["bash", "-c", shell], env=env,
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                self.assertEqual(proc.stdout.readline().strip(), "ready")
                proc.send_signal(signal.SIGTERM)
                self.assertEqual(proc.wait(timeout=5), 143)
                commands = log.read_text().splitlines()
                self.assertIn(f"ps -q --filter label=binlogserver.soak.verdict={token}", commands)
                self.assertTrue(any(helper_id in line and line.startswith("stop ") for line in commands))
                for cid in (restore_id, src_a_id, src_b_id, meta_id):
                    self.assertTrue(any(cid in line and line.startswith("stop ") for line in commands), cid)
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()
                proc.stdout.close()
                proc.stderr.close()

    def test_helper_cleanup_failure_cannot_preserve_success(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        shell = """
set -euo pipefail
KEEP_UP=1 VERDICT_TOKEN=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
docker() {
  case "$1" in ps) echo cccccccccccc ;; stop) return 1 ;; esac
}
dc() { return 1; }
""" + cleanup + "\nexit 0\n"
        result = subprocess.run(["bash", "-c", shell], capture_output=True, text=True, timeout=5)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("could not stop verdict helper", result.stderr)

    def test_interrupted_verdict_refuses_changed_restore_identity(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        shell = """
set -euo pipefail
KEEP_UP=1 SOAK_CONTAINER_PREFIX=isolated project=binlog-isolated
restore_id=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
docker() {
  case "$1" in inspect) echo '/different-restore another-project' ;; stop) exit 9 ;; esac
}
dc() { return 1; }
""" + cleanup + """
sleep 60 & VERDICT_PID=$!
echo ready
wait "$VERDICT_PID"
"""
        proc = subprocess.Popen(["bash", "-c", shell], stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True)
        try:
            self.assertEqual(proc.stdout.readline().strip(), "ready")
            proc.send_signal(signal.SIGTERM)
            _, stderr = proc.communicate(timeout=5)
            self.assertEqual(proc.returncode, 143)
            self.assertIn("identity changed; not stopping it", stderr)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()

    def test_term_during_verdict_stops_replay_process_group(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        verdict = script[script.index('log "phase5: verdict"'):]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            work = root / "work"
            work.mkdir()
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("#!/bin/sh\nexit 0\n")
            docker.chmod(0o755)
            soak = root / "scripts" / "soak"
            soak.mkdir(parents=True)
            (soak / "verdict.py").write_text("""\
import os
import subprocess
import sys
import time
open(os.environ["PROBE_VERDICT_PID"], "w").write(str(os.getpid()))
subprocess.Popen([sys.executable, "-c", '''import os, time
open(os.environ["PROBE_CHILD_PID"], "w").write(str(os.getpid()))
time.sleep(60)'''])
time.sleep(60)
""")
            shell = """
set -euo pipefail
KEEP_UP=1
log() { :; }
dc() { return 1; }
""" + cleanup + verdict
            env = os.environ.copy()
            env.update({
                "ROOT_DIR": str(root), "SOAK_WORK": str(work),
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "PROBE_VERDICT_PID": str(root / "verdict.pid"),
                "PROBE_CHILD_PID": str(root / "child.pid"),
            })
            proc = subprocess.Popen(
                ["bash", "-c", shell], env=env, stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE, text=True, start_new_session=True,
            )
            pids = []
            try:
                deadline = time.monotonic() + 5
                markers = (root / "verdict.pid", root / "child.pid")
                while not all(path.exists() and path.stat().st_size for path in markers):
                    self.assertIsNone(proc.poll(), "verdict exited before replay started")
                    self.assertLess(time.monotonic(), deadline, "replay did not start")
                    time.sleep(0.05)
                pids = [int(path.read_text()) for path in markers]
                proc.send_signal(signal.SIGTERM)
                try:
                    self.assertEqual(proc.wait(timeout=5), 143)
                except subprocess.TimeoutExpired:
                    self.fail("orchestrator did not interrupt replay on TERM")
                deadline = time.monotonic() + 3
                for pid in pids:
                    while True:
                        status = subprocess.run(
                            ["ps", "-p", str(pid), "-o", "stat="],
                            capture_output=True, text=True,
                        ).stdout.strip()
                        if not status or status.startswith("Z"):
                            break
                        self.assertLess(time.monotonic(), deadline, f"replay PID {pid} survived")
                        time.sleep(0.05)
            finally:
                for pid in pids:
                    try:
                        if os.getpgid(pid) == pid:
                            os.killpg(pid, signal.SIGKILL)
                        else:
                            os.kill(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()
                proc.stderr.close()

    def test_verdict_killed_by_signal_still_reaps_replay_group(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        verdict = script[script.index('log "phase5: verdict"'):]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            work = root / "work"
            work.mkdir()
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("#!/bin/sh\nexit 0\n")
            docker.chmod(0o755)
            soak = root / "scripts" / "soak"
            soak.mkdir(parents=True)
            (soak / "verdict.py").write_text("""\
import os, signal, subprocess, sys, time
subprocess.Popen([sys.executable, "-c", '''import os, time
open(os.environ["PROBE_CHILD_PID"], "w").write(str(os.getpid()))
time.sleep(60)'''])
while not os.path.exists(os.environ["PROBE_CHILD_PID"]):
    time.sleep(0.01)
print("partial report", flush=True)
os.kill(os.getpid(), signal.SIGKILL)
""")
            shell = """
set -euo pipefail
KEEP_UP=1
log() { :; }
dc() { return 1; }
""" + cleanup + verdict
            env = os.environ.copy()
            env.update({"ROOT_DIR": str(root), "SOAK_WORK": str(work),
                        "PATH": str(fakebin) + os.pathsep + env["PATH"],
                        "PROBE_CHILD_PID": str(root / "child.pid")})
            proc = subprocess.Popen(["bash", "-c", shell], env=env, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.PIPE, text=True, start_new_session=True)
            child = None
            try:
                deadline = time.monotonic() + 5
                while not (root / "child.pid").exists():
                    self.assertLess(time.monotonic(), deadline, "replay did not start")
                    time.sleep(0.01)
                child = int((root / "child.pid").read_text())
                self.assertEqual(proc.wait(timeout=5), 137)
                self.assertIn("partial report", (work / "report.md").read_text())
                with self.assertRaises(ProcessLookupError, msg="replay survived killed verifier"):
                    os.kill(child, 0)
            finally:
                if child is not None:
                    try:
                        os.kill(child, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()
                proc.stderr.close()

    def test_verdict_exit_status_and_report_are_preserved(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        verdict = script[script.index('log "phase5: verdict"'):]
        for exit_code in (0, 7):
            with self.subTest(exit_code=exit_code), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                work = root / "work"
                work.mkdir()
                fakebin = root / "bin"
                fakebin.mkdir()
                docker = fakebin / "docker"
                docker.write_text("#!/bin/sh\nexit 0\n")
                docker.chmod(0o755)
                soak = root / "scripts" / "soak"
                soak.mkdir(parents=True)
                (soak / "verdict.py").write_text(
                    f'print("replay report")\nraise SystemExit({exit_code})\n'
                )
                shell = """
set -euo pipefail
KEEP_UP=1
log() { :; }
dc() { return 1; }
""" + cleanup + verdict
                env = os.environ.copy()
                env.update({"ROOT_DIR": str(root), "SOAK_WORK": str(work),
                            "PATH": str(fakebin) + os.pathsep + env["PATH"]})
                result = subprocess.run(
                    ["bash", "-c", shell], env=env, text=True,
                    capture_output=True, timeout=5,
                )
                self.assertEqual(result.returncode, exit_code, result.stderr)
                self.assertEqual(result.stdout, "replay report\n")
                self.assertEqual((work / "report.md").read_text(), result.stdout)

    def test_internal_forwarder_is_reaped_when_orchestrator_exits(self):
        script = Path(__file__).with_name("run-soak.sh").read_text()
        cleanup = script[script.index("cleanup() {"):script.index("# ---------- phase 0:")]
        start = script.index("# ---------- phase 0: topology ----------")
        setup = script[start:script.index('log "phase0: compose up (infra)"', start)]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "scripts" / "soak").mkdir(parents=True)
            (root / "logs").mkdir()
            helper = root / "scripts" / "soak" / "internal_forward.py"
            helper.write_text("import time\nprint('READY', flush=True)\ntime.sleep(60)\n")
            env = os.environ.copy()
            env.update({
                "ROOT_DIR": str(root), "SOAK_WORK": str(root), "SOAK_CONTAINER_PREFIX": "isolated",
                "SOAK_SRC_A_PORT": "34306", "SOAK_SRC_B_PORT": "34307", "SOAK_S3_PORT": "30001",
                "SOAK_PROXY_CTRL_PORT": "30999", "SOAK_PROXY_SRC_PORT": "34316",
                "SOAK_API_PORT": "19080", "SOAK_W1_HEALTH_PORT": "19081", "SOAK_W2_HEALTH_PORT": "19082",
            })
            shell = r"""
set -euo pipefail
KEEP_UP=1
FORWARD_INTERNAL=1
log() { :; }
dc() { return 1; }
""" + cleanup + setup + r"""
printf '%s\n' "$FORWARD_PID"
wait "$FORWARD_PID"
"""
            process = subprocess.Popen(["bash", "-c", shell], env=env,
                                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            forward_pid = None
            try:
                forward_pid = int(process.stdout.readline())
                process.send_signal(signal.SIGTERM)
                self.assertEqual(process.wait(timeout=5), 143)
                with self.assertRaises(ProcessLookupError):
                    os.kill(forward_pid, 0)
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait()
                if forward_pid is not None:
                    try:
                        os.kill(forward_pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                process.stdout.close()
                process.stderr.close()


if __name__ == "__main__":
    unittest.main()
