// Package tasks provides module-level functionality for tasks.
// input: local open segments and stored checkpoints
// output: proof that NextResumePosition matches the position Start continues from, that a magic-only or header-only open file on this worker is resumed from the saved checkpoint instead of being reported missing, that a readable catalog path outside this worker's data_dir is Missing (#421 sc1) while a path under data_dir continues including when data_dir is relative and the catalog path absolute (or the reverse), and that a dead worker's unreachable open tail is superseded when the durable checkpoint makes it redundant yet stays Missing when it may hold uncovered committed events
// pos: regression coverage for the operator-visible resume identity
// note: if this file changes, update this header and module README.md.
package tasks

import (
	"os"
	"path/filepath"
	"reflect"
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

	// A gone open row whose recorded committed span is empty on the
	// checkpoint's own file supersedes: the file held at most regenerable
	// preamble and the durable checkpoint already reached its recorded end.
	missing := filepath.Join(taskDir, "gone.open.e1")
	decision = ResolveTakeover(dir, task, cp, true, row(missing))
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("gone empty-span row supersedes: %+v", decision)
	}

	// A gone open row with a recorded committed span still may hold events
	// that exist nowhere else and stays an honest Missing.
	goneCommitted := []BinlogFile{{
		TaskID: "1", FileName: source, FilePath: missing,
		Epoch: 1, State: "OPEN", StartPos: 197, EndPos: 400, UploadState: "LOCAL_ONLY",
	}}
	decision = ResolveTakeover(dir, task, cp, true, goneCommitted)
	if decision.Apply || decision.Missing == "" {
		t.Fatalf("gone committed tail: %+v", decision)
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

	// A torn open segment whose recorded committed span is empty supersedes
	// the same way: the corruption can only touch regenerable preamble.
	torn := append(append([]byte{}, magic...), 1, 2, 3, 4, 5)
	if err := os.WriteFile(openPath, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	decision = ResolveTakeover(dir, task, cp, true, row(openPath))
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("torn empty-span tail supersedes: %+v", decision)
	}

	// The same torn file with a recorded committed span stays Missing:
	// catalog bounds cannot prove the committed bytes redundant.
	tornCommitted := []BinlogFile{{
		TaskID: "1", FileName: source, FilePath: openPath,
		Epoch: 1, State: "OPEN", StartPos: 197, EndPos: 400, UploadState: "LOCAL_ONLY",
	}}
	decision = ResolveTakeover(dir, task, cp, true, tornCommitted)
	if decision.Apply || decision.Missing == "" {
		t.Fatalf("torn committed tail: %+v", decision)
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

	// A non-empty open row for a source file newer than the checkpoint file
	// may hold committed events; file-name ordering alone proves nothing.
	newer := orphan
	newer.FileName = "mysql-bin.000006"
	newer.FilePath = filepath.Join(foreign, "mysql-bin.000006.open.e1")
	newer.StartPos = 4
	newer.EndPos = 600
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, newer})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("newer file open row must stay missing: %+v", decision)
	}

	// Same-source checkpoint rows that are not the empty 4..4 case, or whose
	// recorded range is unknown/reversed, stay Missing.
	for _, tc := range []struct {
		name  string
		cp    binlog.Checkpoint
		start int64
		end   int64
	}{
		{"mid-file covered range", binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4}, 4, 600},
		{"zero checkpoint pos", binlog.Checkpoint{File: "mysql-bin.000005", Pos: 0}, 4, 4},
		{"zero start", binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4}, 0, 4},
		{"zero end", binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4}, 4, 0},
		{"reversed range", binlog.Checkpoint{File: "mysql-bin.000005", Pos: 4}, 8, 4},
	} {
		row := orphan
		row.StartPos = FilePos(tc.start)
		row.EndPos = FilePos(tc.end)
		got := ResolveTakeover(dir, task, tc.cp, true, []BinlogFile{sealed, row})
		if got.Missing == "" || got.Apply {
			t.Fatalf("%s must stay missing: %+v", tc.name, got)
		}
	}
}

// TestResolveTakeover_OrphanedOpenTailEmptySpan: an unreachable open row whose
// recorded committed span is empty (start_pos == end_pos, e.g. the post-header
// 197..197 boundary a rotated-in segment opens at) on the checkpoint's own file
// holds at most regenerable preamble once the durable checkpoint reaches its
// end. It supersedes like the literal 4..4 preamble instead of wedging the
// lease. The same empty span on another file, or a checkpoint behind the
// recorded end, stays Missing.
func TestResolveTakeover_OrphanedOpenTailEmptySpan(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(t.TempDir(), "worker", "1")
	task := Task{ID: "1", Epoch: 7, OwnerWorkerID: "worker-b"}
	cp := binlog.Checkpoint{File: "mysql-bin.000010", Pos: 197, GTIDSet: "uuid:1-38317"}
	sealed := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000009", FilePath: filepath.Join(foreign, "mysql-bin.000009"),
		Epoch: 6, State: "SEALED", StartPos: 4, EndPos: 244,
		UploadState: "UPLOADED", ObjectKey: "k9",
	}
	orphan := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000010", FilePath: filepath.Join(foreign, "mysql-bin.000010.open.e6"),
		Epoch: 6, State: "OPEN", StartPos: 197, EndPos: 197, UploadState: "LOCAL_ONLY",
	}
	decision := ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, orphan})
	if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
		t.Fatalf("empty recorded span at the checkpoint boundary supersedes: %+v", decision)
	}

	// A checkpoint ahead of the empty span cannot prove the skipped region is
	// preamble: the row's committed span starts below the checkpoint, so the
	// takeover stays honest Missing.
	ahead := cp
	ahead.Pos = 400
	decision = ResolveTakeover(dir, task, ahead, true, []BinlogFile{sealed, orphan})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("checkpoint ahead of the recorded span start must stay missing: %+v", decision)
	}

	// An empty span on a file other than the checkpoint's is not proven by
	// this rule and stays Missing.
	other := orphan
	other.FileName = "mysql-bin.000011"
	other.FilePath = filepath.Join(foreign, "mysql-bin.000011.open.e6")
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, other})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("empty span on another file must stay missing: %+v", decision)
	}

	// A checkpoint behind the recorded end cannot prove the span redundant.
	behind := cp
	behind.Pos = 4
	decision = ResolveTakeover(dir, task, behind, true, []BinlogFile{sealed, orphan})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("checkpoint behind the recorded end must stay missing: %+v", decision)
	}

	// A non-empty recorded span on the checkpoint file still needs an
	// uploaded cover; the empty-span rule does not help it.
	nonempty := orphan
	nonempty.EndPos = 500
	decision = ResolveTakeover(dir, task, cp, true, []BinlogFile{sealed, nonempty})
	if decision.Missing == "" || decision.Apply {
		t.Fatalf("uncovered non-empty tail must stay missing: %+v", decision)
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
	task := Task{ID: "1", Epoch: 3, OwnerWorkerID: "worker-b"}
	cp := binlog.Checkpoint{File: "mysql-bin.000005", Pos: 400}
	// The sealed cover must be a LATER epoch of the same task and source with
	// a verified checksum: a same-epoch pair is an impossible catalog shape.
	sealed5 := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.sealed.e2"),
		Epoch: 2, State: "SEALED", StartPos: 4, EndPos: 500,
		UploadState: "UPLOADED", ObjectKey: "k5", Checksum: "match",
	}
	orphan := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.open.e1"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 400, UploadState: "LOCAL_ONLY",
	}
	for _, order := range [2][]BinlogFile{{sealed5, orphan}, {orphan, sealed5}} {
		decision := ResolveTakeover(dir, task, cp, true, order)
		if decision.Missing != "" || !decision.Apply || decision.Checkpoint != cp {
			t.Fatalf("covered checkpoint: %+v", decision)
		}
		if decision.Covering == nil ||
			decision.Covering.FileName != "mysql-bin.000005" ||
			decision.Covering.State != "SEALED" || decision.Covering.Epoch != 2 ||
			decision.Covering.ObjectKey != sealed5.ObjectKey {
			t.Fatalf("materializes the sealed cover: %+v", decision.Covering)
		}
	}

	// Every coverage defect keeps the open row honest Missing.
	neg := []struct {
		name string
		mut  func(c, o *BinlogFile)
	}{
		{"cover short", func(c, o *BinlogFile) { c.EndPos = 500; o.EndPos = 600 }},
		{"cover starts late", func(c, o *BinlogFile) { c.StartPos = 200 }},
		{"checksum empty", func(c, o *BinlogFile) { c.Checksum = "" }},
		{"checksum mismatch", func(c, o *BinlogFile) { c.Checksum = "mismatch" }},
		{"not uploaded", func(c, o *BinlogFile) { c.UploadState = "UPLOAD_FAILED" }},
		{"empty object key", func(c, o *BinlogFile) { c.ObjectKey = "" }},
		{"wrong task", func(c, o *BinlogFile) { c.TaskID = "2" }},
		{"wrong source", func(c, o *BinlogFile) { c.FileName = "mysql-bin.000004.sealed.e2" }},
		{"same epoch", func(c, o *BinlogFile) { c.Epoch = 1 }},
		{"lower epoch", func(c, o *BinlogFile) { c.Epoch = 0 }},
		{"cover still open", func(c, o *BinlogFile) { c.State = "OPEN" }},
	}
	for _, tc := range neg {
		c := sealed5
		o := orphan
		tc.mut(&c, &o)
		got := ResolveTakeover(dir, task, cp, true, []BinlogFile{c, o})
		if got.Missing == "" || got.Apply {
			t.Fatalf("%s must stay missing: %+v", tc.name, got)
		}
	}
}

// TestResolveTakeover_LaterEpochCoverVerifiedOnly: a verified sealed cover
// removes an older orphan only while the cover exists; the older row is not
// permanently retired — losing the cover again refuses takeover.
func TestResolveTakeover_LaterEpochCoverVerifiedOnly(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(t.TempDir(), "worker", "1")
	task := Task{ID: "1", Epoch: 4, OwnerWorkerID: "worker-b"}
	cp := binlog.Checkpoint{File: "mysql-bin.000006", Pos: 4}
	old5 := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.open.e1"),
		Epoch: 1, State: "OPEN", StartPos: 4, EndPos: 4, UploadState: "LOCAL_ONLY",
	}
	sealed5 := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000005", FilePath: filepath.Join(foreign, "mysql-bin.000005.sealed.e2"),
		Epoch: 2, State: "SEALED", StartPos: 4, EndPos: 1000,
		UploadState: "UPLOADED", ObjectKey: "k5", Checksum: "match",
	}
	current := BinlogFile{
		TaskID: "1", FileName: "mysql-bin.000006", FilePath: filepath.Join(foreign, "mysql-bin.000006.open.e3"),
		Epoch: 3, State: "OPEN", StartPos: 4, EndPos: 4, UploadState: "LOCAL_ONLY",
	}
	files := []BinlogFile{old5, sealed5, current}
	for i := 0; i < 2; i++ {
		got := ResolveTakeover(dir, task, cp, true, files)
		if got.Missing != "" || !got.Apply || got.Checkpoint != cp {
			t.Fatalf("verified cover must apply (iter %d): %+v", i, got)
		}
		if got.Covering != nil &&
			(got.Covering.State != "SEALED" || got.Covering.Epoch != 2) {
			t.Fatalf("unexpected cover: %+v", got.Covering)
		}
	}
	if !reflect.DeepEqual(files, []BinlogFile{old5, sealed5, current}) {
		t.Fatalf("input catalog mutated: %+v", files)
	}
	// Removing the verified cover returns the honest Missing refusal.
	got := ResolveTakeover(dir, task, cp, true, []BinlogFile{old5, current})
	if got.Missing == "" || got.Apply {
		t.Fatalf("lost coverage must refuse again: %+v", got)
	}
}
