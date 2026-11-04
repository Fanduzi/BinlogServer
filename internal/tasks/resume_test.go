// Package tasks provides module-level functionality for tasks.
// input: local open segments and stored checkpoints
// output: proof that NextResumePosition matches the position Start continues from, that a magic-only or header-only open file on this worker is resumed from the saved checkpoint instead of being reported missing, that a readable catalog path outside this worker's data_dir is Missing (#421 sc1) while a path under data_dir continues including when data_dir is relative and the catalog path absolute (or the reverse), and that a dead worker's unreachable open tail is superseded when the durable checkpoint makes it redundant yet stays Missing when it may hold uncovered committed events
// pos: regression coverage for the operator-visible resume identity
// note: if this file changes, update this header and module README.md.
package tasks

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"binlog_server/internal/binlog"
)

func TestNextResumePosition_LocalEventAndCheckpointGTID(t *testing.T) {
	dir := t.TempDir()
	taskDir := filepath.Join(dir, "1")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// One complete event. The header layout matches binlog.DurableCursor.
	raw := []byte{0xfe, 'b', 'i', 'n'}
	hdr := make([]byte, 19)
	hdr[9] = 19
	hdr[13] = 154
	raw = append(raw, hdr...)
	if err := os.WriteFile(filepath.Join(taskDir, "mysql-bin.000003.open.e2"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 10, 4, 1, 2, 3, 0, time.UTC)
	stored := binlog.Checkpoint{
		File:      "mysql-bin.000003",
		Pos:       154,
		GTIDSet:   "24bc785e-9a61-11e1-8a5d-080027635ef5:1-20",
		UpdatedAt: when,
	}
	task := Task{ID: "1", Epoch: 2, Start: StartConfig{Mode: StartModeLatest}}

	got, ok := NextResumePosition(dir, task, stored, true)
	if !ok || got.File != "mysql-bin.000003" || got.Pos != 154 || got.GTIDSet != stored.GTIDSet || !got.UpdatedAt.Equal(when) {
		t.Fatalf("matching checkpoint: ok=%v %+v", ok, got)
	}

	stored.Pos = 999
	got, ok = NextResumePosition(dir, task, stored, true)
	if !ok || got.File != "mysql-bin.000003" || got.Pos != 154 || got.GTIDSet != "" {
		t.Fatalf("local event wins: ok=%v %+v", ok, got)
	}

	adopted := task
	adopted.KeepLocalSegments = true
	got, ok = NextResumePosition(dir, adopted, binlog.Checkpoint{}, false)
	if ok {
		t.Fatalf("adopted task must keep its saved start, got %+v", got)
	}

	noLocal := Task{ID: "missing", Epoch: 2}
	cp := binlog.Checkpoint{File: "mysql-bin.000008", Pos: 400, GTIDSet: "uuid:1-2"}
	got, ok = NextResumePosition(dir, noLocal, cp, true)
	if !ok || got.File != "mysql-bin.000008" || got.Pos != 4 || got.GTIDSet != "" {
		t.Fatalf("takeover rewind drops the later gtid: ok=%v %+v", ok, got)
	}

	stopped := noLocal
	stopped.Epoch = 0
	got, ok = NextResumePosition(dir, stopped, cp, true)
	if !ok || got.Pos != 400 || got.GTIDSet != "uuid:1-2" {
		t.Fatalf("stopped epoch keeps the stored pos: ok=%v %+v", ok, got)
	}
}

// TestResolveTakeover_PreambleOpenKeepsAnchor is #222.
// Epoch climbed past an open file that has no complete event. The file is
// still on this worker. The saved LATEST anchor must be kept.
func TestResolveTakeover_PreambleOpenKeepsAnchor(t *testing.T) {
	dir := t.TempDir()
	taskDir := filepath.Join(dir, "1")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const source = "mysql-bin.000010"
	openPath := filepath.Join(taskDir, source+".open.e1")
	magic := []byte{0xfe, 'b', 'i', 'n'}
	if err := os.WriteFile(openPath, magic, 0o644); err != nil {
		t.Fatal(err)
	}
	cp := binlog.Checkpoint{File: source, Pos: 197}
	row := func(path string) []BinlogFile {
		return []BinlogFile{{
			TaskID: "1", FileName: source, FilePath: path,
			Epoch: 1, State: "OPEN", StartPos: 197, EndPos: 197, UploadState: "LOCAL_ONLY",
		}}
	}
	task := Task{ID: "1", Epoch: 3, OwnerWorkerID: "worker-a"}

	decision := ResolveTakeover(dir, task, cp, true, row(openPath))
	if decision.Missing != "" || !decision.Apply || decision.Dir != taskDir || decision.Checkpoint != cp {
		t.Fatalf("magic-only: %+v", decision)
	}

	header := append([]byte(nil), magic...)
	header = append(header, logPosZeroHeader("HEADER-ONLY")...)
	if err := os.WriteFile(openPath, header, 0o644); err != nil {
		t.Fatal(err)
	}
	decision = ResolveTakeover(dir, task, cp, true, row(openPath))
	if decision.Missing != "" || !decision.Apply || decision.Dir != taskDir || decision.Checkpoint != cp {
		t.Fatalf("header-only: %+v", decision)
	}

	withGTID := cp
	withGTID.GTIDSet = "24bc785e-9a61-11e1-8a5d-080027635ef5:1-20"
	decision = ResolveTakeover(dir, task, withGTID, true, row(openPath))
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != withGTID {
		t.Fatalf("stored gtid: %+v", decision)
	}

	missing := filepath.Join(taskDir, "gone.open.e1")
	decision = ResolveTakeover(dir, task, cp, true, row(missing))
	if decision.Apply || decision.Missing == "" {
		t.Fatalf("missing file: %+v", decision)
	}

	other := filepath.Join(taskDir, "mysql-bin.000009.open.e1")
	if err := os.WriteFile(other, magic, 0o644); err != nil {
		t.Fatal(err)
	}
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{{
		TaskID: "1", FileName: "mysql-bin.000009", FilePath: other,
		Epoch: 1, State: "OPEN", UploadState: "LOCAL_ONLY",
	}})
	if decision.Apply || decision.Missing != source {
		t.Fatalf("different source file: %+v", decision)
	}

	torn := append(append([]byte{}, magic...), 1, 2, 3, 4, 5)
	if err := os.WriteFile(openPath, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	decision = ResolveTakeover(dir, task, cp, true, row(openPath))
	if decision.Apply || decision.Missing != source {
		t.Fatalf("torn tail: %+v", decision)
	}
}

func logPosZeroHeader(body string) []byte {
	raw := make([]byte, 19+len(body))
	raw[4] = 15 // FORMAT_DESCRIPTION_EVENT
	raw[9] = byte(len(raw))
	copy(raw[19:], body)
	return raw
}

// TestResolveTakeover_ForeignReadablePathIsMissing is #421 sc1.
// A catalog file_path that is readable but not under this worker's data_dir
// must not become TakeoverResume.Dir.
func TestResolveTakeover_ForeignReadablePathIsMissing(t *testing.T) {
	workerB := t.TempDir()
	workerA := t.TempDir()
	const taskID = "1"
	aDir := filepath.Join(workerA, taskID)
	if err := os.MkdirAll(aDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// One complete event so DurableResumeDir would succeed if we allowed foreign dirs.
	raw := []byte{0xfe, 'b', 'i', 'n'}
	hdr := make([]byte, 19)
	hdr[9] = 19
	hdr[13] = 154
	raw = append(raw, hdr...)
	openPath := filepath.Join(aDir, "mysql-bin.000003.open.e1")
	if err := os.WriteFile(openPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 154}
	files := []BinlogFile{{
		TaskID: taskID, FileName: "mysql-bin.000003", FilePath: openPath,
		Epoch: 1, State: "OPEN", EndPos: 154, UploadState: "LOCAL_ONLY",
	}}
	task := Task{ID: taskID, Epoch: 2, OwnerWorkerID: "worker-b"}

	decision := ResolveTakeover(workerB, task, cp, true, files)
	if decision.Apply || decision.Dir != "" || decision.Covering != nil {
		t.Fatalf("foreign readable path must not continue: %+v", decision)
	}
	if decision.Missing != openPath {
		t.Fatalf("Missing=%q, want %q", decision.Missing, openPath)
	}

	// Magic-only open under this worker's data_dir: DurableResume does not
	// see a complete event, so ResolveTakeover applies the saved checkpoint
	// with Dir under data_dir (same contract as #222).
	localDir := filepath.Join(workerB, taskID)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(localDir, "mysql-bin.000003.open.e1")
	if err := os.WriteFile(localPath, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	localFiles := []BinlogFile{{
		TaskID: taskID, FileName: "mysql-bin.000003", FilePath: localPath,
		Epoch: 1, State: "OPEN", StartPos: 154, EndPos: 154, UploadState: "LOCAL_ONLY",
	}}
	decision = ResolveTakeover(workerB, task, cp, true, localFiles)
	if decision.Missing != "" || !decision.Apply || decision.Dir != localDir {
		t.Fatalf("under data_dir: %+v", decision)
	}
	if decision.Checkpoint != cp {
		t.Fatalf("checkpoint %+v, want %+v", decision.Checkpoint, cp)
	}
}

// TestResolveTakeover_UploadedForeignLocalMaterializes covers UPLOADED rows whose
// local file_path is readable outside data_dir: resume via Covering, not Dir.
func TestResolveTakeover_UploadedForeignLocalMaterializes(t *testing.T) {
	workerB := t.TempDir()
	foreign := t.TempDir()
	const taskID = "1"
	raw := []byte{0xfe, 'b', 'i', 'n'}
	hdr := make([]byte, 19)
	hdr[9] = 19
	hdr[13] = 154
	raw = append(raw, hdr...)
	foreignPath := filepath.Join(foreign, "mysql-bin.000003")
	if err := os.WriteFile(foreignPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 154}
	row := BinlogFile{
		TaskID: taskID, FileName: "mysql-bin.000003", FilePath: foreignPath,
		State: "SEALED", EndPos: 154, UploadState: "UPLOADED", ObjectKey: "obj/k",
	}
	task := Task{ID: taskID, Epoch: 2}
	decision := ResolveTakeover(workerB, task, cp, true, []BinlogFile{row})
	if decision.Missing != "" || !decision.Apply || decision.Dir != "" || decision.Covering == nil {
		t.Fatalf("want Covering materialize, got %+v", decision)
	}
	if decision.Covering.ObjectKey != "obj/k" {
		t.Fatalf("covering %+v", decision.Covering)
	}

	localDir := filepath.Join(workerB, taskID)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(localDir, "mysql-bin.000003")
	if err := os.WriteFile(localPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	row.FilePath = localPath
	decision = ResolveTakeover(workerB, task, cp, true, []BinlogFile{row})
	if decision.Missing != "" || !decision.Apply || decision.Dir != localDir || decision.Covering != nil {
		t.Fatalf("local under data_dir should Apply+Dir: %+v", decision)
	}
}

// TestPathUnderDataDir_RelativeDataDir: a relative data_dir and an absolute
// catalog path (or the reverse) naming the same directory are this worker's
// own; ownership compares resolved absolute paths, not spellings.
func TestPathUnderDataDir_RelativeDataDir(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "data", "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	absBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	ownAbs := filepath.Join(absBase, "data", "1", "mysql-bin.000001.open.e1")
	foreign := t.TempDir()
	cases := []struct {
		path, dataDir string
		want          bool
	}{
		{ownAbs, "data", true},
		{filepath.Join(absBase, "data", "1"), "./data", true},
		{filepath.Join("data", "1", "mysql-bin.000001"), filepath.Join(absBase, "data"), true},
		{filepath.Join("data", "1"), "data", true},
		{filepath.Join(foreign, "1", "mysql-bin.000001"), "data", false},
		{filepath.Join(absBase, "other", "1"), "data", false},
		{filepath.Join("..", "data", "1"), "data", false},
	}
	for _, c := range cases {
		if got := pathUnderDataDir(c.path, c.dataDir); got != c.want {
			t.Errorf("pathUnderDataDir(%q, %q) = %v, want %v", c.path, c.dataDir, got, c.want)
		}
	}
}

// TestResolveTakeover_RelativeDataDirOwnSegment: with data_dir "data" and a
// catalog row holding the absolute path of the segment under it, the
// takeover continues this worker's own segment instead of reporting it
// SEGMENT_NOT_ON_WORKER.
func TestResolveTakeover_RelativeDataDirOwnSegment(t *testing.T) {
	base := t.TempDir()
	const taskID = "1"
	localDir := filepath.Join(base, "data", taskID)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	localPath := filepath.Join(localDir, "mysql-bin.000003.open.e1")
	if err := os.WriteFile(localPath, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	cp := binlog.Checkpoint{File: "mysql-bin.000003", Pos: 154}
	files := []BinlogFile{{
		TaskID: taskID, FileName: "mysql-bin.000003", FilePath: localPath,
		Epoch: 1, State: "OPEN", StartPos: 154, EndPos: 154, UploadState: "LOCAL_ONLY",
	}}
	decision := ResolveTakeover("data", Task{ID: taskID, Epoch: 2, OwnerWorkerID: "worker-b"}, cp, true, files)
	if decision.Missing != "" || !decision.Apply || decision.Dir != localDir || decision.Checkpoint != cp {
		t.Fatalf("relative data_dir, own segment: %+v", decision)
	}
}

// TestResolveTakeover_OrphanedOpenTailSuperseded is #tk0001: a dead worker
// leaves an OPEN catalog row that only lives on its unreachable data dir.
// When the durable checkpoint is a file-start boundary (pos<=4) the open tail
// holds no committed events, so lease takeover must continue from the stored
// checkpoint instead of refusing with SEGMENT_NOT_ON_WORKER.
func TestResolveTakeover_OrphanedOpenTailSuperseded(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(t.TempDir(), "worker", "1")
	task := Task{ID: "1", Epoch: 2, OwnerWorkerID: "worker-b"}
	cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4, GTIDSet: "uuid:1-34"}

	sealed := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000004", FilePath: filepath.Join(foreign, "mysql-bin.000004"),
		Epoch: 1, State: "SEALED", StartPos: 4, EndPos: 8319,
		UploadState: "UPLOADED", ObjectKey: "k4",
	}
	orphan := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.open.e1"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 4, UploadState: "LOCAL_ONLY",
	}
	decision := ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, orphan})
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("file-start checkpoint: %+v", decision)
	}

	// A row for a source file newer than the checkpoint file commits nothing.
	newer := orphan
	newer.FileName = "mysql-bin.000006"
	newer.FilePath = filepath.Join(foreign, "mysql-bin.000006.open.e1")
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, newer})
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("newer source file: %+v", decision)
	}
}

// TestResolveTakeover_OrphanedOpenTailStillMissing is the negative side of
// #tk0001: an unreachable open tail that may hold committed events which are
// not covered by an uploaded sealed copy stays an honest Missing.
func TestResolveTakeover_OrphanedOpenTailStillMissing(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(t.TempDir(), "worker", "1")
	task := Task{ID: "1", Epoch: 2, OwnerWorkerID: "worker-b"}
	sealed := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000004", FilePath: filepath.Join(foreign, "mysql-bin.000004"),
		Epoch: 1, State: "SEALED", StartPos: 4, EndPos: 8319,
		UploadState: "UPLOADED", ObjectKey: "k4",
	}

	// Checkpoint mid-file with no uploaded sealed cover: the open tail may
	// hold committed events that exist nowhere else.
	mid := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.open.e1"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 400, UploadState: "LOCAL_ONLY",
	}
	midcp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 400}
	decision := ResolveTakeover(dir, task, midcp, true, []BinlogFile{sealed, mid})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("uncovered committed tail must stay missing: %+v", decision)
	}

	// An older-source open tail without any uploaded sealed copy of its file
	// is not redundant either.
	older := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000004", FilePath: filepath.Join(foreign, "mysql-bin.000004.open.e0"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 9000, UploadState: "LOCAL_ONLY",
	}
	cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4}
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{older})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("uncovered older tail must stay missing: %+v", decision)
	}

	// Without a durable checkpoint no open row can be superseded.
	decision = ResolveTakeover(dir, task, cp, false, []BinlogFile{sealed, mid})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("no checkpoint stays missing: %+v", decision)
	}
}

// TestResolveTakeover_OrphanedOpenTailCoveredByUpload: an unreachable open
// tail for the checkpoint's own file is superseded when a sealed UPLOADED
// copy of the same source file reaches the checkpoint position.
func TestResolveTakeover_OrphanedOpenTailCoveredByUpload(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(t.TempDir(), "worker", "1")
	task := Task{ID: "1", Epoch: 2, OwnerWorkerID: "worker-b"}
	cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 400}
	sealed5 := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005"),
		Epoch: 1, State: "SEALED", StartPos: 4, EndPos: 500,
		UploadState: "UPLOADED", ObjectKey: "k5",
	}
	orphan := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.open.e1"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 400, UploadState: "LOCAL_ONLY",
	}
	decision := ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed5, orphan})
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("covered checkpoint: %+v", decision)
	}
	if decision.Covering == nil || decision.Covering.FileName != "mysql-bin.000005" {
		t.Fatalf("materializes the uploaded cover: %+v", decision.Covering)
	}
}
