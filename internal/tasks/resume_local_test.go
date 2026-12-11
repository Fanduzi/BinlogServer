package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"binlog_server/internal/binlog"
)

func durableEventBytes(endPos byte) []byte {
	raw := []byte{0xfe, 'b', 'i', 'n'}
	hdr := make([]byte, 19)
	hdr[9] = 19
	hdr[13] = endPos
	return append(raw, hdr...)
}

func TestResolveTakeover_SameDirKill9Windows(t *testing.T) {
	t.Run("local renamed sealed file reconciles stale OPEN row", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sealedPath := filepath.Join(taskDir, "mysql-bin.000003")
		if err := os.WriteFile(sealedPath, durableEventBytes(197), 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000003",
			FilePath:    filepath.Join(taskDir, "mysql-bin.000003.open.e1"),
			Epoch:       1,
			State:       "OPEN",
			StartPos:    4,
			EndPos:      197,
			UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 197}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != taskDir || got.Checkpoint != cp {
			t.Fatalf("renamed sealed local file: got %+v", got)
		}
	})

	t.Run("zero-byte open segment created before magic write resumes at checkpoint", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		openPath := filepath.Join(taskDir, "mysql-bin.000003.open.e1")
		if err := os.WriteFile(openPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000003", FilePath: openPath,
			Epoch: 1, State: "OPEN", StartPos: 197, EndPos: 197, UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 197}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != taskDir || got.Checkpoint != cp {
			t.Fatalf("zero-byte open file: got %+v", got)
		}
	})

	t.Run("orphaned discarded empty OPEN row for older source does not block current preamble", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		curOpen := filepath.Join(taskDir, "mysql-bin.000004.open.e1")
		if err := os.WriteFile(curOpen, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{
			{
				TaskID: "1", FileName: "mysql-bin.000003",
				FilePath:    filepath.Join(taskDir, "mysql-bin.000003.open.e1"), // removed by discardEmpty
				Epoch:       1,
				State:       "OPEN",
				StartPos:    197,
				EndPos:      197,
				UploadState: "LOCAL_ONLY",
			},
			{
				TaskID: "1", FileName: "mysql-bin.000004", FilePath: curOpen,
				Epoch: 1, State: "OPEN", StartPos: 120, EndPos: 120, UploadState: "LOCAL_ONLY",
			},
		}
		cp := binlog.Checkpoint{File: "mysql-bin.000004", Pos: 120}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != taskDir || got.Checkpoint != cp {
			t.Fatalf("discarded older empty OPEN row: got %+v", got)
		}
	})

	t.Run("on-disk preamble without catalog row yet resumes at checkpoint", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "mysql-bin.000003.open.e1"), []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
			t.Fatal(err)
		}
		cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 197}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1"}, cp, true, nil)
		if got.Missing != "" || !got.Apply || got.Dir != taskDir || got.Checkpoint != cp {
			t.Fatalf("on-disk preamble without catalog row: got %+v", got)
		}
	})

	t.Run("empty catalog with local source-chain anchor resumes at checkpoint", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, sourceChainFileName), []byte("11111111-1111-1111-1111-111111111111\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 197}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1", Start: StartConfig{Mode: StartModeLatest}}, cp, true, nil)
		if got.Missing != "" || !got.Apply || got.Checkpoint != cp {
			t.Fatalf("local source-chain anchor: got %+v", got)
		}
	})

	t.Run("local unuploaded sealed segment covering checkpoint resumes", func(t *testing.T) {
		dir := t.TempDir()
		taskDir := filepath.Join(dir, "1")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sealedPath := filepath.Join(taskDir, "mysql-bin.000003")
		if err := os.WriteFile(sealedPath, durableEventBytes(197), 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000003", FilePath: sealedPath,
			Epoch: 1, State: "SEALED", StartPos: 4, EndPos: 197, UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 197}
		got := ResolveTakeover(dir, Task{ID: "1", Epoch: 3, OwnerWorkerID: "w1"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != taskDir || got.Checkpoint != cp {
			t.Fatalf("local unuploaded sealed segment: got %+v", got)
		}
	})
}

func TestResolveTakeover_CopiedDirTakeoverAndIntegrity(t *testing.T) {
	t.Run("copied header-only open tail succeeds even when catalog names dead owner path", func(t *testing.T) {
		workerB := t.TempDir()
		localDir := filepath.Join(workerB, "1")
		if err := os.MkdirAll(localDir, 0o755); err != nil {
			t.Fatal(err)
		}
		header := append([]byte{0xfe, 'b', 'i', 'n'}, logPosZeroHeader("COPIED-HEADER")...)
		if err := os.WriteFile(filepath.Join(localDir, "mysql-bin.000005.open.e1"), header, 0o644); err != nil {
			t.Fatal(err)
		}
		// Catalog still points at non-existent /worker1 path.
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000005",
			FilePath:    "/worker1/data/1/mysql-bin.000005.open.e1",
			Epoch:       1,
			State:       "OPEN",
			StartPos:    197,
			EndPos:      197,
			UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 197}
		got := ResolveTakeover(workerB, Task{ID: "1", Epoch: 2, OwnerWorkerID: "w2"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != localDir || got.Checkpoint != cp {
			t.Fatalf("copied preamble open: got %+v, want Apply Dir=%q", got, localDir)
		}
	})

	t.Run("copied unuploaded sealed file verified by size and sha256 succeeds", func(t *testing.T) {
		workerA := t.TempDir()
		workerB := t.TempDir()
		aDir := filepath.Join(workerA, "1")
		bDir := filepath.Join(workerB, "1")
		if err := os.MkdirAll(aDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(bDir, 0o755); err != nil {
			t.Fatal(err)
		}
		content := durableEventBytes(197)
		sum := sha256.Sum256(content)
		sumHex := hex.EncodeToString(sum[:])

		foreignPath := filepath.Join(aDir, "mysql-bin.000005")
		if err := os.WriteFile(foreignPath, content, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bDir, "mysql-bin.000005"), content, 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000005", FilePath: foreignPath,
			Epoch: 1, State: "SEALED", SizeBytes: int64(len(content)), SHA256: sumHex,
			StartPos: 4, EndPos: 197, UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 197}
		got := ResolveTakeover(workerB, Task{ID: "1", Epoch: 2, OwnerWorkerID: "w2"}, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Dir != bDir || got.Checkpoint != cp {
			t.Fatalf("copied verified sealed: got %+v, want Apply Dir=%q", got, bDir)
		}

		// Corrupt SHA256 must be refused.
		files[0].SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
		got = ResolveTakeover(workerB, Task{ID: "1", Epoch: 2, OwnerWorkerID: "w2"}, cp, true, files)
		if got.Apply || got.Missing == "" {
			t.Fatalf("mismatched sha256 copy must be refused: got %+v", got)
		}

		// Corrupt size must be refused.
		files[0].SHA256 = sumHex
		files[0].SizeBytes = int64(len(content) + 10)
		got = ResolveTakeover(workerB, Task{ID: "1", Epoch: 2, OwnerWorkerID: "w2"}, cp, true, files)
		if got.Apply || got.Missing == "" {
			t.Fatalf("mismatched size copy must be refused: got %+v", got)
		}
	})

	t.Run("copied corrupt torn open tail is refused", func(t *testing.T) {
		workerB := t.TempDir()
		bDir := filepath.Join(workerB, "1")
		if err := os.MkdirAll(bDir, 0o755); err != nil {
			t.Fatal(err)
		}
		torn := []byte{0xfe, 'b', 'i', 'n', 1, 2, 3, 4, 5}
		if err := os.WriteFile(filepath.Join(bDir, "mysql-bin.000005.open.e1"), torn, 0o644); err != nil {
			t.Fatal(err)
		}
		files := []BinlogFile{{
			TaskID: "1", FileName: "mysql-bin.000005",
			FilePath:    "/worker1/data/1/mysql-bin.000005.open.e1",
			Epoch:       1,
			State:       "OPEN",
			StartPos:    197,
			EndPos:      197,
			UploadState: "LOCAL_ONLY",
		}}
		cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 197}
		got := ResolveTakeover(workerB, Task{ID: "1", Epoch: 2, OwnerWorkerID: "w2"}, cp, true, files)
		if got.Apply || got.Missing == "" {
			t.Fatalf("corrupt copied open tail must be refused: got %+v", got)
		}
	})
}
