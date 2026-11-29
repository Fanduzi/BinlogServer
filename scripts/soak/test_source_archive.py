import gzip
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class SourceArchiveTest(unittest.TestCase):
    def test_writer_and_archive_poller_finish_before_final_snapshot_is_read(self):
        script = Path(__file__).with_name('run-soak.sh').read_text()
        archive = script[script.index('archive_source_files() {'):script.index('mkdir -p "$SOAK_WORK/source-archive')]
        settle = script[script.index('log "phase4: settle"'):script.index('# Durable metadata snapshot:')]
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            for src in ('a', 'b'):
                store = root / ('test-src-' + src)
                store.mkdir()
                (store / 'mysql-bin.index').write_text('mysql-bin.000001\nmysql-bin.000002\n')
                (store / 'mysql-bin.000001').write_bytes(b'sealed')
                (store / 'mysql-bin.000002').write_bytes(b'first')
                (root / 'source-archive' / ('src-' + src)).mkdir(parents=True)
            (root / 'logs').mkdir()
            (root / 'load.log').touch()
            docker = root / 'docker'
            docker.write_text('''#!/bin/sh
set -eu
[ "$1" = exec ]
if [ "$3" = mysql ]; then exit 0; fi
[ "$3" = cat ]
exec cat "$SOAK_WORK/$2/${4##*/}"
''')
            docker.chmod(0o755)
            run = '''set -euo pipefail
log() { :; }; src_now() { echo src-a; }; snapshot() { :; }
archive_source_files closed
for src in a b; do
  test -s "$SOAK_WORK/source-archive/src-$src/mysql-bin.000001.gz"
  test ! -e "$SOAK_WORK/source-archive/src-$src/mysql-bin.000002.gz"
  printf 'mysql-bin.000002\\n' > "$SOAK_WORK/test-src-$src/mysql-bin.index"
done
(sleep .1; for src in a b; do echo -n last >> "$SOAK_WORK/test-src-$src/mysql-bin.000002"; done) & LOAD_PID=$!
(sleep .2; touch "$SOAK_WORK/poll-finished") & ARCHIVE_PID=$!
'''
            verify = '''test -f "$SOAK_WORK/poll-finished"
for src in a b; do
  test "$(gzip -cd "$SOAK_WORK/source-archive/src-$src/mysql-bin.000002.gz")" = firstlast
done
printf 'mysql-bin.000003\\n' > "$SOAK_WORK/test-src-b/mysql-bin.index"
if archive_source_files final; then exit 4; fi
test ! -e "$SOAK_WORK/source-archive/src-b/mysql-bin.000003.gz"
test ! -e "$SOAK_WORK/source-archive/src-b/mysql-bin.000003.gz.tmp"
'''
            env = dict(os.environ, PATH=str(root) + os.pathsep + os.environ['PATH'],
                       SOAK_WORK=str(root), SOAK_CONTAINER_PREFIX='test', SOAK_SETTLE_SEC='0')
            result = subprocess.run(['bash', '-c', archive + run + settle + verify],
                                    env=env, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            for src in ('a', 'b'):
                first = root / 'source-archive' / ('src-' + src) / 'mysql-bin.000001.gz'
                self.assertEqual(gzip.decompress(first.read_bytes()), b'sealed')
