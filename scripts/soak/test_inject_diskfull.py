#!/usr/bin/env python3
# input: inject.sh diskfull path and simulated Docker filesystem identities
# output: checks isolation, helper cleanup and actual space reclamation before recording success
# pos: isolated diskfull safety regression; no real Docker commands are run
# note: if this file changes, update this header and scripts/soak/README.md.
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


class DiskFullSafetyTest(unittest.TestCase):
    def run_injection(self, mode, isolated, interrupt=False, max_kib=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
echo "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
  "inspect -f "*"soak-w1"*)
    printf '%064d /soak-w1 binlog-soak\\n' 1 ;;
  "inspect -f {{.Image}} "*)
    printf 'sha256:%064d\\n' 3 ;;
  "inspect -f {{json .Mounts}} "*)
    case "$FAKE_DEV_MODE" in
      direct-tmpfs) echo '[]' ;;
      mount-changed)
        case "$*" in
          *"$(printf '%064d' 2)") echo '[{"Type":"volume","Name":"other-data","Source":"/other","Destination":"/data","RW":true}]' ;;
          *) echo '[{"Type":"volume","Name":"soak-w1-data","Source":"/var/lib/docker/volumes/soak-w1-data/_data","Destination":"/data","RW":true}]' ;;
        esac ;;
      *) echo '[{"Type":"volume","Name":"soak-w1-data","Source":"/var/lib/docker/volumes/soak-w1-data/_data","Destination":"/data","RW":true}]' ;;
    esac ;;
  "inspect -f "*)
    if [ "$FAKE_DEV_MODE" = identity-changed ]; then
      printf '%064d other-token true\\n' 2
    else
      printf '%064d %s %s\\n' 2 "$(cat "$FAKE_TOKEN_FILE")" "$(cat "$FAKE_HELPER_STATE")"
    fi ;;
  "exec soak-w1 stat -c %d /data") echo 10 ;;
  *"mktemp /data/.soak-fill.XXXXXX") echo /data/.soak-fill.ABC123 ;;
  *"stat -c %b /data/.soak-fill.ABC123")
    [ "$FAKE_DEV_MODE" != stat-fails ] || exit 1
    echo 308000000 ;;
  *"stat -c %d"*)
    case "$FAKE_DEV_MODE" in
      shared) echo 10 ;;
      unavailable) exit 1 ;;
      *) echo 20 ;;
    esac ;;
  "create "*)
    printf '%s' "$*" | sed -n 's/.*binlogserver.soak.diskfill=\\([0-9a-f]*\\).*/\\1/p' > "$FAKE_TOKEN_FILE"
    echo false > "$FAKE_HELPER_STATE"
    printf '%064d\\n' 2 ;;
  "wait "*)
    case "$FAKE_DEV_MODE" in fill-blocks|identity-changed|stop-fails) exec sleep 60 ;; esac
    echo false > "$FAKE_HELPER_STATE"
    [ "$FAKE_DEV_MODE" != enospc-fill ] && echo 0 || echo 1 ;;
  "run --rm --privileged "*) echo removed > "$FAKE_FILL_STATE" ;;
  "stop -t 5 "*) [ "$FAKE_DEV_MODE" != stop-fails ] || exit 1; echo false > "$FAKE_HELPER_STATE" ;;
  "start "*) echo true > "$FAKE_HELPER_STATE"; echo filled > "$FAKE_FILL_STATE" ;;
  *"truncate -s 0"*) [ "$FAKE_DEV_MODE" = flush-reclaims ] || echo removed > "$FAKE_FILL_STATE" ;;
  *"rm -f -- /data/.soak-fill.ABC123") : ;;
  *"df -Pk /data"*)
    if [ "$FAKE_DEV_MODE" = df-fails ]; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 167567320 7567256 160000064 5%% /data\\n'
      exit 1
    elif [ "$FAKE_DEV_MODE" = oversized ]; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 2000000 1000 1999000 1%% /data\\n'
    elif [ "$FAKE_DEV_MODE" = bad-capacity ]; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake unknown 7567256 160000064 5%% /data\\n'
    elif [ "$FAKE_DEV_MODE" = no-fill ]; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 167567320 7567256 160000064 5%% /data\\n'
    elif [ -f "$FAKE_FILL_STATE" ] && { [ "$(cat "$FAKE_FILL_STATE")" = filled ] || [ "$FAKE_DEV_MODE" = no-reclaim ]; }; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 167567320 167534440 32880 100%% /data\\n'
    else
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n/dev/fake 167567320 7567256 160000064 5%% /data\\n'
    fi ;;
esac
""")
            docker.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text('#!/bin/sh\necho \'{"owner_worker_id":"soak-w1","state":"RUNNING"}\'\n')
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DOCKER_LOG": str(root / "docker.log"),
                "FAKE_DEV_MODE": mode,
                "FAKE_HELPER_STATE": str(root / "helper.state"),
                "FAKE_FILL_STATE": str(root / "fill.state"),
                "FAKE_TOKEN_FILE": str(root / "helper.token"),
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                "SOAK_TASK_ID": "1",
                "SOAK_DISKFULL_ISOLATED": isolated,
            })
            if max_kib is not None:
                env["SOAK_DISKFULL_MAX_KIB"] = max_kib
            else:
                env["SOAK_DISKFULL_MAX_KIB"] = "170000000"
            # Production polls reclaim patiently (~45 tries) because host
            # writeback lags APFS unlink by tens of seconds; the fake df
            # never progresses on its own, so keep the same fail-closed path
            # but at test speed.
            env["DISKFULL_RECLAIM_TRIES"] = "2"
            env["DISKFULL_FILL_TRIES"] = "2"
            log = root / "docker.log"
            command = ["bash", str(Path(__file__).with_name("inject.sh")), "diskfull",
                       "30" if interrupt else "0"]
            if interrupt:
                proc = subprocess.Popen(command, env=env, text=True,
                                        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                        start_new_session=True)
                done = False
                try:
                    deadline = time.monotonic() + 5
                    while not log.exists() or "wait " not in log.read_text():
                        self.assertIsNone(proc.poll(), "injector exited before filling")
                        self.assertLess(time.monotonic(), deadline, "fill did not start")
                        time.sleep(0.01)
                    proc.send_signal(signal.SIGTERM)
                    stdout, stderr = proc.communicate(timeout=10)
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
                result = subprocess.run(command, env=env, text=True, capture_output=True, timeout=30)
            commands = log.read_text() if log.exists() else ""
            records = root / "injections.tsv"
            result.records = records.read_text() if records.exists() else ""
            return result, commands

    def test_bind_fill_lands_outside_share_and_reclaims(self):
        # A bind-mounted worker data dir takes the host-fill path, and the
        # fill file must land at the volume root (the shared dir's sibling),
        # not inside the shared subtree: the VM process opens host files
        # inside the share and then pins them after unlink.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fakebin = root / "bin"
            fakebin.mkdir()
            vol = root / "w1vol"
            data = vol / "data"
            data.mkdir(parents=True)
            docker = fakebin / "docker"
            docker.write_text("""#!/bin/sh
case "$*" in
  "inspect -f "*"soak-w1"*) printf '%064d /soak-w1 binlog-soak\\n' 1 ;;
  "inspect -f {{.Image}} "*) printf 'sha256:%064d\\n' 3 ;;
  "inspect -f {{json .Mounts}} "*)
    case "$*" in
      *soak-w1*|*"$(printf '%064d' 1)"*)
        printf '[{"Type":"bind","Source":"%s","Destination":"/data","RW":true}]\\n' "$FAKE_DATA_SRC" ;;
      *) echo '[]' ;;
    esac ;;
  "inspect -f "*) printf '%064d token true\\n' 2 ;;
  "exec soak-w1 stat -c %d /data") echo 10 ;;
  *"stat -c %d"*) echo 20 ;;
  *"dd if=/dev/zero of=/data/.soak-probe"*) exit 1 ;;
  "exec "*) : ;;
esac
""")
            docker.chmod(0o755)
            df = fakebin / "df"
            df.write_text("""#!/bin/sh
last=""
for a in "$@"; do last="$a"; done
blocks=98304
case "$last" in
  *w1vol*|*/w1vol/*) dev=/dev/fake91 ;;
  *) dev=/dev/disk3 ;;
esac
for f in "$FAKE_VOL"/.soak-fill.*; do
  [ -f "$f" ] && { blocks=32768; echo "$f" >> "$FAKE_SEEN"; }
done
for f in "$FAKE_DATA_SRC"/.soak-fill.*; do
  [ -f "$f" ] && echo "INSIDE-SHARE $f" >> "$FAKE_SEEN"
done
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\n'
printf '%s 131072 0 %s 1%% %s\\n' "$dev" "$blocks" "$last"
""")
            df.chmod(0o755)
            curl = fakebin / "curl"
            curl.write_text("""#!/bin/sh
case "$*" in
  *findings*) echo '[{"kind":"DISK_LIST_FAILED"}]' ;;
  *) echo '{"state":"RUNNING","owner_worker_id":"soak-w1"}' ;;
esac
""")
            curl.chmod(0o755)
            env = os.environ.copy()
            env.update({
                "PATH": str(fakebin) + os.pathsep + env["PATH"],
                "FAKE_DATA_SRC": str(data),
                "FAKE_VOL": str(vol),
                "FAKE_SEEN": str(root / "seen.log"),
                "SOAK_WORK": str(root),
                "SOAK_INJECTIONS": str(root / "injections.tsv"),
                "SOAK_TASK_ID": "1",
                "SOAK_DISKFULL_ISOLATED": "1",
                "SOAK_DISKFULL_MAX_KIB": "170000000",
            })
            result = subprocess.run(
                ["bash", str(Path(__file__).with_name("inject.sh")), "diskfull", "0"],
                env=env, text=True, capture_output=True, timeout=60)
            self.assertEqual(result.returncode, 0,
                             f"bind diskfull failed: {result.stderr}")
            seen = (root / "seen.log").read_text().splitlines()
            self.assertTrue(seen, "df never observed the fill file")
            self.assertTrue(all(
                line.startswith(str(vol) + "/.soak-fill.") for line in seen),
                f"fill file escaped the volume root: {seen}")
            self.assertEqual(list(data.glob(".soak-fill.*")), [])
            self.assertEqual(list(vol.glob(".soak-fill.*")), [])
            records = (root / "injections.tsv").read_text()
            self.assertIn("diskfull", records)

    def test_shared_filesystem_is_not_filled(self):
        result, commands = self.run_injection("shared", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("shares", result.stderr)
        self.assertNotIn("dd if=/dev/zero of=/data/.soak-fill", commands)

    def test_explicit_isolation_is_required(self):
        result, commands = self.run_injection("isolated", "0")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("dd if=/dev/zero of=/data/.soak-fill", commands)

    def test_unverifiable_filesystem_is_not_filled(self):
        result, commands = self.run_injection("unavailable", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("dd if=/dev/zero of=/data/.soak-fill", commands)

    def test_unshareable_direct_tmpfs_is_not_filled(self):
        result, commands = self.run_injection("direct-tmpfs", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("dd if=/dev/zero of=/data/.soak-fill", commands)

    def test_oversized_or_unverifiable_capacity_is_not_filled(self):
        for mode in ("oversized", "bad-capacity", "df-fails"):
            with self.subTest(mode=mode):
                result, commands = self.run_injection(mode, "1", max_kib="1048576")
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("mktemp /data/.soak-fill", commands)
                self.assertNotIn("dd if=/dev/zero of=/data/.soak-fill", commands)
                self.assertEqual(result.records, "")

    def test_configured_capacity_limit_is_enforced(self):
        for limit, succeeds in (("170000000", True), ("160000000", False), ("0", False), ("bad", False)):
            with self.subTest(limit=limit):
                result, commands = self.run_injection("isolated", "1", max_kib=limit)
                self.assertEqual(result.returncode == 0, succeeds, result.stderr)
                self.assertEqual("dd if=/dev/zero of=/data/.soak-fill" in commands, succeeds)

    def test_mismatched_helper_mount_is_never_started(self):
        result, commands = self.run_injection("mount-changed", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("start ", commands)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)

    def test_verified_distinct_device_reaches_injection(self):
        result, commands = self.run_injection("isolated", "1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("dd if=/dev/zero of=/data/.soak-fill", commands)
        self.assertIn("mktemp /data/.soak-fill.XXXXXX", commands)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)
        self.assertNotIn("run --rm --privileged", commands)

    def test_enospc_terminated_fill_is_recorded(self):
        # The fill dd commonly ends on ENOSPC because the workload keeps
        # consuming space; a nonzero helper exit only matters when the
        # filesystem did not actually fill, which the df check below arbiters.
        result, commands = self.run_injection("enospc-fill", "1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotEqual(result.records, "")
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)

    def test_pinned_space_is_reclaimed_after_cache_flush(self):
        # virtiofs pins host fds on guest-unlinked files until the guest
        # evicts the inode; the privileged drop_caches helper must release it.
        result, commands = self.run_injection("flush-reclaims", "1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("run --rm --privileged", commands)
        self.assertNotEqual(result.records, "")

    def test_interrupted_fill_removes_only_the_created_file(self):
        result, commands = self.run_injection("isolated", "1", interrupt=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)

    def test_interrupting_inflight_fill_stops_only_helper_before_removal(self):
        result, commands = self.run_injection("fill-blocks", "1", interrupt=True)
        self.assertNotEqual(result.returncode, 0)
        helper = f"{2:064d}"
        worker = f"{1:064d}"
        stop = commands.index(f"stop -t 5 {helper}")
        remove = commands.index("rm -f -- /data/.soak-fill.ABC123", stop)
        self.assertLess(stop, remove)
        self.assertNotIn(f"stop -t 5 {worker}", commands)
        self.assertNotIn(f"start {worker}", commands)

    def test_unverifiable_helper_cleanup_preserves_fill_file(self):
        for mode in ("identity-changed", "stop-fails"):
            with self.subTest(mode=mode):
                result, commands = self.run_injection(mode, "1", interrupt=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("rm -f -- /data/.soak-fill.ABC123", commands)
                if mode == "identity-changed":
                    self.assertNotIn("stop -t 5 ", commands)

    def test_unlinked_file_without_reclaimed_space_still_records_leg(self):
        # Release-verify failure is post-window hygiene (a41 r1/r2: the fault
        # was applied and verified, only the host writeback reclaim lagged) —
        # it warns but must not eat the leg's record.
        result, commands = self.run_injection("no-reclaim", "1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)
        self.assertIn("space was not reclaimed", result.stderr)
        self.assertNotEqual(result.records, "")

    def test_helper_success_without_full_disk_is_not_success(self):
        result, commands = self.run_injection("no-fill", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("rm -f -- /data/.soak-fill.ABC123", commands)
        self.assertEqual(result.records, "")

    def test_unverifiable_file_allocation_preserves_fill_file(self):
        result, commands = self.run_injection("stat-fails", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("rm -f -- /data/.soak-fill.ABC123", commands)
        self.assertEqual(result.records, "")


if __name__ == "__main__":
    unittest.main()
