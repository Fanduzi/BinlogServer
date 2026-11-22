#!/usr/bin/env python3
# input: prepared VM base dir (SOAK_VM_BASE), built artifact dir (SOAK_VM_ARTIFACTS),
#        soak env (prefix/ports/task), and a subcommand
# output: private-VM worker lifecycle evidence under $SOAK_WORK/vmclock/ and
#         a verified clock-injection window (ADR 0009 时钟 row: ±5min jump,
#         no false findings/retention harm); every gate fails closed
# pos: soak-side private VM worker driver; inject.sh's clock branch delegates here
# note: the VM has no NIC — guest TCP ports map to host loopback ports via
#       vsock (GatewayVM + /bin/vsock-bridge); the compose task row and worker
#       config name the host "proxy", which guest /etc/hosts binds to 127.0.0.1
import hashlib
import json
import os
import re
import secrets
import shutil
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent

# ---- frozen provenance pins -------------------------------------------------
# initramfs tree digest over sorted "sha256  relpath" lines (base probe assets)
INITRAMFS_TREE_SHA = "215ea71af92091457e017a900385b215c5d0582585c0a0270b9f2fe78a5f11eb"
GUEST_ROOT_SHA = "e7a21338231d09230d075696eb02ef721c57ba37c2b422b5914c1bab8ab1b94e"
# e2fs tools image, pinned by manifest digest so it stays reproducible AND
# recoverable: `docker pull debian@sha256:734a…` restores it. The previous
# bare image-ID pin (sha256:4be4…) was unrecoverable once pruned — an image ID
# cannot be pulled or rebuilt.
TOOLS_IMAGE = "debian@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc"
ROOT_DISK_BYTES = 128 << 20
# data partitions must absorb the clock task's live ingest (the soak rate) for
# the whole window plus takeover copies, across every round in a run — a
# 128 MiB disk ENOSPCs ~100 s into a 600 tps claim (attempt-13, round-1794051488).
# GatewayVM requireImage bounds DISK_A/B at 128 MiB..2 GiB — 2 GiB is the max.
DATA_DISK_BYTES = 2 << 30
VM_MEMORY_BYTES = 512 << 20
VM_CPUS = 1
CLOCK_OFFSET_SEC = 300
# guest TCP port -> guest vsock channel; port numbers equal the literal ports in
# the shared task row / worker config so one name "proxy" works on both planes
GUEST_PORTS = {"23306": 40001, "23316": 40002, "29000": 40003}
AGENT_VSOCK, API_VSOCK = 40080, 40081
VM_WORKER_SUFFIX = "wvm"


def env(name, default=None):
    value = os.environ.get(name, default)
    if value is None or value == "":
        raise SystemExit(f"missing required env {name}")
    return value


def env_port(name, default):
    value = os.environ.get(name, str(default))
    if not value.isdigit() or not 1 <= int(value) <= 65535:
        raise SystemExit(f"invalid port env {name}={value}")
    return int(value)


def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def new_file(path):
    path = Path(path)
    if path.exists():
        raise SystemExit(f"refusing to overwrite existing evidence {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    return path


def save(workdir, name, obj):
    path = new_file(Path(workdir) / name)
    path.write_text(json.dumps(obj, indent=2, sort_keys=True) + "\n")
    return path


def run_logged(workdir, label, argv, timeout=120, check=True):
    proc = subprocess.run(argv, capture_output=True, text=True, timeout=timeout)
    save(workdir, f"{label}.json",
         {"argv": [str(a) for a in argv], "rc": proc.returncode,
          "stdout": proc.stdout[-65536:], "stderr": proc.stderr[-65536:]})
    if check and proc.returncode != 0:
        raise SystemExit(f"{label} failed rc={proc.returncode}: {proc.stderr.strip()[:400]}")
    return proc


class VMWorker:
    def __init__(self, workdir, evidence=None):
        self.workdir = Path(workdir)
        self.workdir.mkdir(parents=True, exist_ok=True)
        # per-round lifecycle artifacts (guest/host logs, boot/kill/probe JSON)
        # go to evidence so repeated clock rounds never overwrite frozen proof
        self.evidence = Path(evidence) if evidence else self.workdir
        self.evidence.mkdir(parents=True, exist_ok=True)
        self.state = json.loads((self.workdir / "state.json").read_text()) \
            if (self.workdir / "state.json").exists() else {}
        self.vm = None

    def _save_state(self):
        (self.workdir / "state.json").write_text(
            json.dumps(self.state, indent=2, sort_keys=True) + "\n")

    # ---------- prepare: rootfs + disks + configs ----------
    def prepare(self, run):
        if not re.fullmatch(r"[A-Za-z0-9]{6}", run):
            raise SystemExit(f"run id must match [A-Za-z0-9]{{6}} (GatewayVM contract): {run!r}")
        base = Path(env("SOAK_VM_BASE"))
        artifacts = Path(env("SOAK_VM_ARTIFACTS"))
        manifest = json.loads((artifacts / "manifest.json").read_text())
        need = lambda cond, msg: (_ for _ in ()).throw(SystemExit(msg)) if not cond else None
        for name, sha in sorted(manifest.items()):
            path = artifacts / name
            need(path.is_file(), f"artifact missing: {name}")
            need(digest(path) == sha, f"artifact sha mismatch: {name}")
        need((base / "guest-root.ext4").is_file() and
             digest(base / "guest-root.ext4") == GUEST_ROOT_SHA,
             "VM base guest-root.ext4 missing or changed")
        tree_lines = []
        for entry in sorted((base / "initramfs").rglob("*")):
            rel = entry.relative_to(base / "initramfs")
            if entry.is_symlink():
                tree_lines.append(f"LINK:{os.readlink(entry)}  {rel}")
            elif entry.is_file():
                tree_lines.append(f"{digest(entry)}  {rel}")
        need(hashlib.sha256(("\n".join(tree_lines) + "\n").encode()).hexdigest() == INITRAMFS_TREE_SHA,
             "VM base initramfs tree changed")
        tools = subprocess.run(["docker", "image", "inspect", TOOLS_IMAGE, "--format", "{{.Os}}/{{.Architecture}}"],
                               capture_output=True, text=True)
        need(tools.returncode == 0 and tools.stdout.strip() == "linux/arm64",
             "e2fs tools image missing or wrong arch")

        token = secrets.token_hex(32)
        prefix = env("SOAK_CONTAINER_PREFIX")
        worker_id = f"{prefix}-{VM_WORKER_SUFFIX}"
        src_port = env_port("SOAK_PROXY_SRC_PORT", 33316)
        meta_port = env_port("SOAK_PROXY_META_PORT", 33326)
        obj_port = env_port("SOAK_PROXY_OBJ_PORT", 29002)
        agent_port = env_port("SOAK_VM_AGENT_PORT", 39080)
        api_port = env_port("SOAK_VM_API_PORT", 39081)
        api_token = env("SOAK_API_TOKEN", "soak-token")

        rootfs = self.workdir / "rootfs"
        shutil.copytree(base / "initramfs", rootfs, symlinks=True)
        for rel in ("bin", "etc/soak", "etc", "data-a"):
            (rootfs / rel).mkdir(parents=True, exist_ok=True)
        for name, target in (("worker-agent", "worker-agent"), ("vsock-bridge", "vsock-bridge"),
                             ("clock-probe", "clock-probe"), ("diskfull-probe", "diskfull-probe"),
                             ("binlog-server-linux", "binlog-server")):
            shutil.copy2(artifacts / name, rootfs / "bin" / target)
            os.chmod(rootfs / "bin" / target, 0o755)
        init = ("#!/bin/sh\n"
                "/bin/busybox mount -t proc proc /proc\n"
                "/bin/busybox mount -t sysfs sysfs /sys\n"
                "/bin/busybox mount -t devtmpfs devtmpfs /dev\n"
                "/bin/busybox ip link set lo up\n"
                "/bin/busybox mkdir -p /dev/shm\n"
                "/bin/busybox mount -t tmpfs -o size=32m tmpfs /dev/shm\n"
                "/bin/worker-agent\nrc=$?\n"
                'echo "SOAK_WORKER_INIT_EXIT=$rc"\n'
                "/bin/busybox poweroff -f\n")
        (rootfs / "init").write_text(init)
        os.chmod(rootfs / "init", 0o755)
        # the compose task row and worker.yaml all name the single hop "proxy";
        # inside the no-NIC guest it is loopback, bridged out over vsock
        (rootfs / "etc" / "hosts").write_text("127.0.0.1 localhost proxy\n::1 localhost\n")
        os.chmod(rootfs / "etc" / "hosts", 0o444)

        lease_ttl = env("SOAK_LEASE_TTL_SEC", "15")
        lease_renew = env("SOAK_LEASE_RENEW_SEC", "5")
        lease_grace = env("SOAK_LEASE_GRACE_SEC", "20")
        worker_yaml = {
            "mode": "cluster",
            "listen_addr": "127.0.0.1:8080",
            "data_dir": "/data-a/worker",
            "log": {"level": "info", "file": "/data-a/worker.log"},
            "meta_dsn": "root:root@tcp(proxy:23316)/soak_meta?parseTime=true",
            "cluster": {"role": "worker", "worker_id": worker_id,
                        "lease_ttl_sec": int(lease_ttl),
                        "lease_renew_interval_sec": int(lease_renew),
                        "lease_grace_sec": int(lease_grace),
                        "worker_health_listen_addr": "127.0.0.1:8081"},
            "api": {"auth": {"enabled": True, "mode": "bearer",
                             "bearer_token": api_token,
                             "protect_api": True, "protect_metrics": True}},
            "upload": {"endpoint": "proxy:29000", "bucket": "binlog-soak",
                       "prefix": "soak/", "access_key": "soak", "secret_key": "soakpass1",
                       "region": "us-east-1", "use_ssl": False,
                       "grace_sec": int(env("SOAK_UPLOAD_GRACE_SEC", "120"))},
            "health": {"sweep_interval_sec": int(env("SOAK_SWEEP_SEC", "10")),
                       "object_list_interval_sec": int(env("SOAK_OBJ_LIST_SEC", "60")),
                       "upload_late_critical_after_sec": int(env("SOAK_UPLOAD_LATE_SEC", "300"))},
            "verify": {"every_sec": int(env("SOAK_VERIFY_SEC", "300")),
                       "rotation_periods": int(env("SOAK_VERIFY_ROT", "4"))},
        }
        vsock = {"run": run, "outbound": {p: v for p, v in GUEST_PORTS.items()},
                 "inbound": {str(AGENT_VSOCK): 8082, str(API_VSOCK): 8081},
                 "max_connections": 64}
        routes = {"outbound": {"40001": src_port, "40002": meta_port, "40003": obj_port},
                  "inbound": {str(agent_port): AGENT_VSOCK, str(api_port): API_VSOCK},
                  "timeout_seconds": int(env("SOAK_VM_TIMEOUT_SEC", "900")),
                  "max_connections": 64}
        agent = {"run": run, "token": token, "fault": "clock"}
        for name, obj in (("worker.yaml", worker_yaml), ("vsock.json", vsock),
                          ("agent.json", agent), ("gateway-routes.json", routes)):
            path = save(self.workdir, name, obj)
            if name != "gateway-routes.json":
                shutil.copy2(path, rootfs / "etc" / "soak" / name)
                os.chmod(rootfs / "etc" / "soak" / name, 0o444)

        stage = self.workdir / "staging"
        stage.mkdir(exist_ok=True)
        for name in ("root.ext4", "data-a.ext4", "data-b.ext4"):
            size = ROOT_DISK_BYTES if name == "root.ext4" else DATA_DISK_BYTES
            with open(stage / name, "wb") as fh:
                fh.truncate(size)
            os.chmod(stage / name, 0o666)
        fmt = ("for img in root; do /usr/sbin/mke2fs -q -F -t ext4 -m 0 "
               "-E lazy_itable_init=0,lazy_journal_init=0 -d /rootfs /stage/root.ext4; done; "
               "for part in a b; do /usr/sbin/mke2fs -q -F -t ext4 -m 0 "
               "-E lazy_itable_init=0,lazy_journal_init=0 "
               f'-L "SOAK-{run}-$(echo "$part" | tr ab AB)" /stage/data-"$part".ext4; done')
        project = env("COMPOSE_PROJECT_NAME")
        run_logged(self.workdir, "format",
                   ["docker", "run", "--rm", "--pull=never", "--network=none", "--read-only",
                    "--cap-drop=ALL", "--memory=256m", "--pids-limit=32",
                    "--name", f"{project}-vmclock-format", "--label", f"binlogserver.soak.vmclock={run}",
                    "--mount", f"type=bind,src={rootfs},dst=/rootfs,readonly",
                    "--mount", f"type=bind,src={stage},dst=/stage",
                    "--entrypoint", "/bin/sh", TOOLS_IMAGE, "-eu", "-c", fmt])
        for name in ("root.ext4", "data-a.ext4", "data-b.ext4"):
            os.chmod(stage / name, 0o600)
            # Same-filesystem rename: a copy would realise every hole and
            # store DATA_DISK_BYTES of zeros as evidence.
            os.replace(stage / name, self.workdir / name)
        self.state.update({"run": run, "token": token, "worker_id": worker_id,
                           "agent_port": agent_port, "api_port": api_port,
                           "prepared": True})
        self._save_state()
        save(self.workdir, "prepare.json",
             {"run": run, "worker_id": worker_id, "manifest": manifest,
              "initramfs_tree_sha256": INITRAMFS_TREE_SHA,
              "guest_root_sha256": GUEST_ROOT_SHA,
              "disks": {"root.ext4": digest(self.workdir / "root.ext4"),
                        "data-a.ext4": digest(self.workdir / "data-a.ext4"),
                        "data-b.ext4": digest(self.workdir / "data-b.ext4")},
              "routes": routes})
        print(f"[vmworker] prepared run={run} worker={worker_id}")

    # ---------- lifecycle ----------
    def agent_http(self, method, path, body=None):
        port = self.state["agent_port"]
        payload = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", data=payload,
                                     method=method,
                                     headers={"Authorization": "Bearer " + self.state["token"],
                                              "Connection": "close"})
        with urllib.request.urlopen(req, timeout=8) as resp:
            raw = resp.read(1 << 20)
        return json.loads(raw) if raw else None

    def api_http(self, path):
        port = self.state["api_port"]
        token = env("SOAK_API_TOKEN", "soak-token")
        req = urllib.request.Request(f"http://127.0.0.1:{port}{path}",
                                     headers={"Authorization": "Bearer " + token,
                                              "Connection": "close"})
        with urllib.request.urlopen(req, timeout=8) as resp:
            raw = resp.read(1 << 20)
        return json.loads(raw) if raw else None

    def boot(self):
        kernel = env("SOAK_VM_KERNEL",
                     "/Applications/Docker.app/Contents/Resources/linuxkit/kernel")
        for path in (kernel, self.workdir / "root.ext4", self.workdir / "data-a.ext4",
                     self.workdir / "data-b.ext4", self.workdir / "gateway-routes.json"):
            if not Path(path).exists():
                raise SystemExit(f"VM input missing: {path}")
        guest = open(new_file(self.evidence / "guest.log"), "wb")
        host = open(new_file(self.evidence / "host.log"), "wb")
        argv = [str(Path(env("SOAK_VM_ARTIFACTS")) / "GatewayVM"), kernel,
                str(self.workdir / "root.ext4"), str(self.workdir / "data-a.ext4"),
                str(self.workdir / "data-b.ext4"), self.state["run"],
                str(self.workdir / "gateway-routes.json")]
        save(self.evidence, "vm-command.json", {"argv": argv,
                                                "kernel_sha256": digest(kernel)})
        self.vm = subprocess.Popen(argv, stdout=guest, stderr=host,
                                   start_new_session=True)
        self.state["vm_pid"] = self.vm.pid
        self._save_state()
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            if self.vm.poll() is not None:
                raise SystemExit(f"VM exited during boot rc={self.vm.returncode}")
            try:
                status = self.agent_http("GET", "/status")
                if status and status.get("ready") and status.get("worker_running") \
                        and status.get("run") == self.state["run"]:
                    self.state["booted"] = True
                    self._save_state()
                    save(self.evidence, "boot.json", {"pid": self.vm.pid, "status": status})
                    print(f"[vmworker] VM ready pid={self.vm.pid}")
                    return
            except (OSError, urllib.error.URLError):
                pass
            time.sleep(1)
        raise SystemExit("VM agent did not report ready within 120s")

    def running(self):
        if self.vm is None and self.state.get("vm_pid"):
            try:
                os.kill(self.state["vm_pid"], 0)
            except ProcessLookupError:
                return False
            return True
        return self.vm is not None and self.vm.poll() is None

    def kill(self):
        pid = self.state.get("vm_pid")
        if not pid:
            raise SystemExit("no recorded VM pid")
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
                time.sleep(1)
            except ProcessLookupError:
                break
        save(self.evidence, "kill.json", {"pid": pid, "signal": "SIGKILL"})
        self.state.pop("vm_pid", None)
        self._save_state()

    def shutdown(self):
        self.agent_http("POST", "/shutdown")
        pid = self.state.get("vm_pid")
        if pid:
            deadline = time.monotonic() + 90
            while time.monotonic() < deadline:
                try:
                    os.kill(pid, 0)
                    time.sleep(1)
                except ProcessLookupError:
                    break
        self.state.pop("vm_pid", None)
        self._save_state()

    # ---------- clock fault ----------
    def inject_clock(self):
        status = self.agent_http("GET", "/faults/clock")
        if status and (status.get("started") or status.get("running")):
            raise SystemExit("clock fault already armed; refusing second jump")
        self.agent_http("POST", "/faults/clock")
        deadline = time.monotonic() + 300
        final = None
        while time.monotonic() < deadline:
            if not self.running():
                raise SystemExit("VM exited during clock probe")
            try:
                status = self.agent_http("GET", "/faults/clock")
            except (OSError, urllib.error.URLError):
                time.sleep(2)
                continue
            if (status or {}).get("exit_code") is not None:
                final = status
                break
            time.sleep(2)
        if final is None:
            raise SystemExit("clock probe did not finish within 300s")
        if final.get("exit_code") != 0 or final.get("error"):
            raise SystemExit(f"clock probe failed: {json.dumps(final)[:400]}")
        guest = (self.evidence / "guest.log").read_text(errors="replace")
        passed = "SOAK_CLOCK_RESULT" in guest and \
            '"passed":true' in guest.replace(" ", "")
        events_ok = "SOAK_CLOCK_EVENT" in guest and \
            '"stage":"restored"' in guest.replace(" ", "")
        evidence = {"job": final, "probe_pass": passed, "events": events_ok}
        save(self.evidence, "clock-fault.json", evidence)
        if not passed or not events_ok:
            raise SystemExit("clock probe markers missing: " + json.dumps(evidence))
        return evidence


def main():
    workdir = Path(env("SOAK_WORK")) / "vmclock"
    cmd = sys.argv[1] if len(sys.argv) > 1 else ""
    vm = VMWorker(workdir)
    if cmd == "prepare":
        vm.prepare(env("SOAK_RUN_ID"))
    elif cmd == "boot":
        vm.boot()
    elif cmd == "status":
        print(json.dumps(vm.agent_http("GET", "/status"), indent=2))
    elif cmd == "clock":
        vm.inject_clock()
    elif cmd == "kill":
        vm.kill()
    elif cmd == "shutdown":
        vm.shutdown()
    else:
        raise SystemExit("usage: vmworker.py prepare|boot|status|clock|kill|shutdown")


if __name__ == "__main__":
    main()
