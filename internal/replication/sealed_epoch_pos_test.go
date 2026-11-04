// Package replication provides module-level functionality for replication.
// input: a file/pos dump that seals one source name, a later lease that opens that name again, a third epoch of the same name, a file/pos resume whose first read is MySQL 1236, and a sealed segment left on disk with no catalog row
// output: proof that each sealed epoch's catalog start_pos and end_pos are the first and last event positions in that file, including after failover and a 1236 GTID fallback, that an enroll of a readable sealed file stores that DurableCursor span, that an enroll of a magic-only or torn file leaves both positions unknown and does not enroll a rejected name, and that opening the task directory repairs a historical end_pos of 0 from local events without uploading the object again; the seal helper writes through any file metadata store
// The default async upload must complete before the fixture emits EOF; a watchdog expiry is a failure, not an alternative completion signal.
// pos: regression coverage for issue 189
// note: if this file changes, update this header and module README.md.
package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

const issue189Source = "mysql-bin.000009"

// observeIssue189Upload wraps the runner's DEFAULT sealed handler (not
// WithSealedHandler, which clears the async flag) and signals once the
// matching upload completes through the unchanged path. The default
// uploader stays async-eligible: the queue owns the PUT, the handler still
// does the persist. Original state/checksum assertions still reject failed
// or unverified uploads; a completion signal alone never proves success.
func observeIssue189Upload(runner *MySQLRunner, taskID, source string, epoch int64) <-chan struct{} {
	observed := make(chan struct{})
	original := runner.sealedHandler
	var once sync.Once
	runner.sealedHandler = func(ctx context.Context, meta tasks.BinlogFile) error {
		err := original(ctx, meta)
		if meta.TaskID == taskID && meta.FileName == source &&
			meta.Epoch == epoch {
			once.Do(func() { close(observed) })
		}
		return err
	}
	return observed
}

// TestIssue189_LaterEpochSealedPositions is the failover catalog a DBA reads
// from GET /api/tasks/{id}/files. Epoch 0 seals and uploads the source name.
// A new lease opens that same name as .open.e1, copies events, then seals
// .sealed.e1. A third epoch does it again. start_pos is the first event's
// position and end_pos is the last event's end_log_pos.
func TestIssue189_LaterEpochSealedPositions(t *testing.T) {
	base := t.TempDir()
	catalog := &takeoverCatalog{}
	uploader := &recordingUploader{}
	checkpoints := &memCheckpointStore{}
	const next = "mysql-bin.000010"

	epoch0End := sealEpochFromDump(t, base, catalog, uploader, checkpoints, 0, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: issue189Source, Pos: 4,
	}, next, []string{"INSERT INTO pitr VALUES ('EPOCH0')"}, 1_700_000_000, false)
	assertSealedPositions(t, catalog, 0, issue189Source, 4, epoch0End)
	epoch0 := sealedEpochRow(t, catalog, issue189Source, 0)
	assertSealFacts(t, epoch0)

	// The new lease's checkpoint is still on this source file, so the dump
	// opens mysql-bin.000009.open.e1 beside the uploaded epoch 0 segment.
	setCheckpoint(checkpoints, binlog.Checkpoint{File: issue189Source, Pos: 4})
	epoch1End := sealEpochFromDump(t, base, catalog, uploader, checkpoints, 1, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: issue189Source, Pos: 4,
	}, next, []string{
		"INSERT INTO pitr VALUES ('EPOCH1-A')",
		"INSERT INTO pitr VALUES ('EPOCH1-B')",
	}, 1_700_000_100, true)
	assertSealedPositions(t, catalog, 1, issue189Source+".sealed.e1", 4, epoch1End)
	assertEpochUnchanged(t, catalog, epoch0)

	setCheckpoint(checkpoints, binlog.Checkpoint{File: issue189Source, Pos: 4})
	epoch2End := sealEpochFromDump(t, base, catalog, uploader, checkpoints, 2, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: issue189Source, Pos: 4,
	}, next, []string{
		"INSERT INTO pitr VALUES ('EPOCH2-A')",
		"INSERT INTO pitr VALUES ('EPOCH2-B')",
		"INSERT INTO pitr VALUES ('EPOCH2-C')",
	}, 1_700_000_200, true)
	assertSealedPositions(t, catalog, 2, issue189Source+".sealed.e2", 4, epoch2End)
	assertEpochUnchanged(t, catalog, epoch0)
	row1 := sealedEpochRow(t, catalog, issue189Source, 1)
	if row1.StartPos != 4 || uint32(row1.EndPos) != epoch1End {
		t.Fatalf("epoch 1 changed while sealing epoch 2: %+v", row1)
	}
}

// TestIssue189_GTIDFallbackSealedPositions seals the same source name after
// file/pos resume gets MySQL 1236 and continues with the stored GTID set.
func TestIssue189_GTIDFallbackSealedPositions(t *testing.T) {
	base := t.TempDir()
	catalog := &takeoverCatalog{}
	uploader := &recordingUploader{}
	checkpoints := &memCheckpointStore{}
	const next = "mysql-bin.000010"
	const purged = "mysql-bin.000008"

	epoch0End := sealEpochFromDump(t, base, catalog, uploader, checkpoints, 0, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: issue189Source, Pos: 4,
	}, next, []string{"INSERT INTO pitr VALUES ('BEFORE-1236')"}, 1_700_000_000, false)
	assertSealedPositions(t, catalog, 0, issue189Source, 4, epoch0End)
	epoch0 := sealedEpochRow(t, catalog, issue189Source, 0)

	removeOpenSegments(t, filepath.Join(base, "task-1"))
	setCheckpoint(checkpoints, binlog.Checkpoint{
		File: purged, Pos: 400, GTIDSet: sampleGTID + ":1-20",
	})
	// The new segment has to extend past the uploaded epoch. A copy that ends
	// inside that span is the already-uploaded file and is not sealed again.
	fallbackEnd := sealEpochFromDump(t, base, catalog, uploader, checkpoints, 1, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: purged, Pos: 400, GTIDSet: sampleGTID + ":1-20",
	}, next, []string{
		"INSERT INTO pitr VALUES ('AFTER-1236-A')",
		"INSERT INTO pitr VALUES ('AFTER-1236-B')",
		"INSERT INTO pitr VALUES ('AFTER-1236-C')",
	}, 1_700_000_300, true, gtidFallbackTo(issue189Source))
	assertSealedPositions(t, catalog, 1, issue189Source+".sealed.e1", 4, fallbackEnd)
	assertEpochUnchanged(t, catalog, epoch0)
	if _, err := os.Stat(filepath.Join(base, "task-1", purged)); !os.IsNotExist(err) {
		t.Fatalf("purged magic-only file still present: %v", err)
	}
}

// TestIssue189_ResumeCursorDoesNotReplaceContainedSpan seals a later epoch
// whose open file already holds a complete binlog. The dump cursor is the
// last event, which is what an earlier epoch recorded as a point. The sealed
// row has to name the first event in the file, and the uploaded epoch 0 row
// keeps the end_pos it was stored with.
func TestIssue189_ResumeCursorDoesNotReplaceContainedSpan(t *testing.T) {
	base := t.TempDir()
	const taskID = "task-1"
	taskDir := filepath.Join(base, taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(taskDir, issue189Source)
	if err := os.WriteFile(plain, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	openPath := filepath.Join(taskDir, issue189Source+".open.e1")
	_, end := writeSealedBinlog(t, openPath, "INSERT INTO pitr VALUES ('ALREADY-ON-DISK')")
	const objectKey = "prefix/cluster-a/11111111-1111-1111-1111-111111111111/" + issue189Source
	catalog := &takeoverCatalog{rows: []tasks.BinlogFile{{
		TaskID: taskID, FileName: issue189Source, FilePath: plain,
		Epoch: 0, State: "SEALED", StartPos: 4, EndPos: 0,
		SizeBytes: 4, UploadState: "UPLOADED", ObjectKey: objectKey, Checksum: tasks.ChecksumMatch,
	}}}
	uploader := &recordingUploader{}
	checkpoints := &memCheckpointStore{}
	runner := NewMySQLRunner(base,
		WithCheckpointStore(checkpoints),
		WithFileMetaStore(catalog),
		WithUploader(uploader, "prefix"),
	)
	runner.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000099", Pos: 9000},
		serverUUID: "11111111-1111-1111-1111-111111111111",
	}
	events := []*goreplication.BinlogEvent{
		preambleEvent(0, time.Unix(1_700_000_000, 0).UTC()),
		artificialRotateAt("mysql-bin.000010", 4),
	}
	task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeLatest})
	task.Epoch = 1
	task.OwnerWorkerID = "worker-a"
	if !runner.asyncUpload {
		t.Fatal("fixture must exercise the default async uploader")
	}
	observed := observeIssue189Upload(runner, task.ID, issue189Source, task.Epoch)
	runCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := &fakeStreamer{results: []streamResult{
		{event: events[0]}, {event: events[1]}, {err: context.Canceled},
	}}
	stream.onCall = func(call int) {
		if call == 3 {
			select {
			case <-observed:
			case <-runCtx.Done():
			}
		}
	}
	runner.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer {
		return &fakeSyncer{streamer: stream}
	}
	if err := runner.Run(runCtx, task); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if runCtx.Err() != nil {
		t.Fatalf("fixture ended on its watchdog, not completed upload: %v", runCtx.Err())
	}
	select {
	case <-observed:
	default:
		t.Fatal("fixture ended without observing the matching upload")
	}
	assertSealedPositions(t, catalog, 1, issue189Source+".sealed.e1", 4, end)
	kept := sealedEpochRow(t, catalog, issue189Source, 0)
	if kept.EndPos != 0 || kept.UploadState != "UPLOADED" || kept.Checksum != tasks.ChecksumMatch || kept.FilePath != plain || kept.ObjectKey != objectKey {
		t.Fatalf("historical epoch 0 row rewritten: %+v", kept)
	}
}

// TestIssue189_EnrollSealedSegmentUsesEventPositions is a sealed file the
// retry set does not yet name. Enroll must record the positions in the file,
// not start_pos 4 and end_pos 0.
func TestIssue189_EnrollSealedSegmentUsesEventPositions(t *testing.T) {
	base := t.TempDir()
	const taskID = "task-1"
	taskDir := filepath.Join(base, taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const name = "mysql-bin.000011.sealed.e1"
	_, end := writeSealedBinlog(t, filepath.Join(taskDir, name), "INSERT INTO pitr VALUES ('ENROLL')")
	catalog := &takeoverCatalog{}
	uploader := &recordingUploader{}
	checkpoints := &memCheckpointStore{cp: binlog.Checkpoint{File: "mysql-bin.000012", Pos: 4}, ok: true}
	sealEpochFromDump(t, base, catalog, uploader, checkpoints, 1, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: "mysql-bin.000012", Pos: 4,
	}, "mysql-bin.000013", nil, 0, false)
	row := sealedEpochRow(t, catalog, "mysql-bin.000011", 1)
	if row.State != "SEALED" || row.UploadState != "UPLOAD_FAILED" {
		t.Fatalf("enroll row %+v", row)
	}
	if row.StartPos != 4 || uint32(row.EndPos) != end || row.EndPos == 0 {
		t.Fatalf("enroll positions start=%d end=%d, want 4..%d", row.StartPos, row.EndPos, end)
	}
	cursor, _, _, cursorOK := binlog.DurableCursor(row.FilePath)
	if !cursorOK || uint32(row.EndPos) != cursor {
		t.Fatalf("enroll end %d, DurableCursor %d ok=%v", row.EndPos, cursor, cursorOK)
	}
	if filepath.Base(row.FilePath) != name {
		t.Fatalf("enroll path %s", row.FilePath)
	}
}

// TestEnrollPartialFileLeavesUnknownEnd is a sealed name whose bytes have no
// complete event. Enroll records the row and leaves both positions unknown.
// A rejected name in the same directory is not a binlog row.
func TestEnrollPartialFileLeavesUnknownEnd(t *testing.T) {
	base := t.TempDir()
	const taskID = "task-1"
	taskDir := filepath.Join(base, taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	magicName := "mysql-bin.000008.sealed.e1"
	if err := os.WriteFile(filepath.Join(taskDir, magicName), []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	torn := filepath.Join(taskDir, "mysql-bin.000007")
	if err := os.WriteFile(torn, append([]byte{0xfe, 'b', 'i', 'n'}, 1, 2, 3, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".takeover-dead", "notes.txt", "mysql-bin.000014.open.e1"} {
		if err := os.WriteFile(filepath.Join(taskDir, name), []byte("skip"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	catalog := &takeoverCatalog{}
	uploader := &recordingUploader{}
	checkpoints := &memCheckpointStore{cp: binlog.Checkpoint{File: "mysql-bin.000012", Pos: 4}, ok: true}
	sealEpochFromDump(t, base, catalog, uploader, checkpoints, 1, tasks.StartConfig{
		Mode: tasks.StartModeFilePos, File: "mysql-bin.000012", Pos: 4,
	}, "mysql-bin.000013", nil, 0, false)

	magic := sealedEpochRow(t, catalog, "mysql-bin.000008", 1)
	if magic.State != "SEALED" || magic.StartPos != 0 || magic.EndPos != 0 {
		t.Fatalf("partial enroll %+v", magic)
	}
	plain := sealedEpochRow(t, catalog, "mysql-bin.000007", 1)
	if plain.StartPos != 0 || plain.EndPos != 0 {
		t.Fatalf("torn enroll %+v", plain)
	}
	files, err := catalog.ListBinlogFiles(context.Background(), taskID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range files {
		baseName := filepath.Base(row.FilePath)
		if baseName == ".takeover-dead" || baseName == "notes.txt" || strings.HasSuffix(baseName, ".open.e1") && row.FileName == "mysql-bin.000014" {
			t.Fatalf("rejected or open name enrolled: %+v", row)
		}
	}
}

// TestRepairHistoricalEndPosOnOpen fills a stored end of 0 from local events
// when the worker opens the task directory. An object-only row and a magic-only
// uploaded file stay unknown. The object is not uploaded again.
func TestRepairHistoricalEndPosOnOpen(t *testing.T) {
	base := t.TempDir()
	const taskID = "task-1"
	taskDir := filepath.Join(base, taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	readable := filepath.Join(taskDir, "mysql-bin.000009")
	_, end := writeSealedBinlog(t, readable, "INSERT INTO pitr VALUES ('REPAIR')")
	magic := filepath.Join(taskDir, "mysql-bin.000010")
	if err := os.WriteFile(magic, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	pointPath := filepath.Join(taskDir, "mysql-bin.000011")
	writeSealedBinlog(t, pointPath, "INSERT INTO pitr VALUES ('POINT')")
	const objectKey = "prefix/cluster-a/uuid/mysql-bin.000009"
	const magicKey = "prefix/cluster-a/uuid/mysql-bin.000010"
	const remoteKey = "prefix/cluster-a/uuid/mysql-bin.000012"
	catalog := &takeoverCatalog{rows: []tasks.BinlogFile{
		{
			TaskID: taskID, FileName: "mysql-bin.000009", FilePath: readable,
			Epoch: 0, State: "SEALED", StartPos: 0, EndPos: 0,
			SizeBytes: 4, UploadState: "UPLOADED", ObjectKey: objectKey, Checksum: tasks.ChecksumMatch,
		},
		{
			TaskID: taskID, FileName: "mysql-bin.000010", FilePath: magic,
			Epoch: 0, State: "SEALED", EndPos: 0,
			UploadState: "UPLOADED", ObjectKey: magicKey, Checksum: tasks.ChecksumMatch,
		},
		{
			TaskID: taskID, FileName: "mysql-bin.000011", FilePath: pointPath,
			Epoch: 0, State: "SEALED", StartPos: 4, EndPos: 4,
			UploadState: "UPLOADED", ObjectKey: "prefix/point", Checksum: tasks.ChecksumMatch,
		},
		{
			TaskID: taskID, FileName: "mysql-bin.000012",
			FilePath: filepath.Join(t.TempDir(), "other-worker", "mysql-bin.000012"),
			Epoch:    0, State: "SEALED", EndPos: 0,
			UploadState: "UPLOADED", ObjectKey: remoteKey, Checksum: tasks.ChecksumMatch,
		},
	}}
	uploader := &recordingUploader{}
	runner := NewMySQLRunner(base, WithFileMetaStore(catalog), WithUploader(uploader, "prefix"))
	task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000099", Pos: 4})
	task.Epoch = 1
	f, _, _, err := runner.openBinlogWriter(context.Background(), task, "mysql-bin.000099", 4, "11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		f.Close()
	}
	repaired := sealedEpochRow(t, catalog, "mysql-bin.000009", 0)
	if repaired.StartPos != 4 || uint32(repaired.EndPos) != end {
		t.Fatalf("repaired positions %+v, want 4..%d", repaired, end)
	}
	if repaired.UploadState != "UPLOADED" || repaired.ObjectKey != objectKey || repaired.Checksum != tasks.ChecksumMatch || repaired.FilePath != readable {
		t.Fatalf("uploaded row rewritten: %+v", repaired)
	}
	if uploader.callCount() != 0 {
		t.Fatalf("repair uploaded the object %d times", uploader.callCount())
	}
	keptMagic := sealedEpochRow(t, catalog, "mysql-bin.000010", 0)
	if keptMagic.EndPos != 0 || keptMagic.UploadState != "UPLOADED" || keptMagic.ObjectKey != magicKey {
		t.Fatalf("magic-only row changed: %+v", keptMagic)
	}
	point := sealedEpochRow(t, catalog, "mysql-bin.000011", 0)
	if point.StartPos != 4 || point.EndPos != 4 {
		t.Fatalf("resume-cursor point repaired: %+v", point)
	}
	remote := sealedEpochRow(t, catalog, "mysql-bin.000012", 0)
	if remote.EndPos != 0 || remote.ObjectKey != remoteKey {
		t.Fatalf("object-only row changed: %+v", remote)
	}
}

type gtidOpen struct {
	file string
}

func gtidFallbackTo(file string) *gtidOpen { return &gtidOpen{file: file} }

func sealEpochFromDump(
	t *testing.T,
	base string,
	catalog FileMetaStore,
	uploader *recordingUploader,
	checkpoints *memCheckpointStore,
	epoch int64,
	start tasks.StartConfig,
	next string,
	sqls []string,
	ts uint32,
	zeroCursor bool,
	fallback ...*gtidOpen,
) uint32 {
	t.Helper()
	events, end := issue189Events(start.File, next, sqls, ts, zeroCursor)
	openName := start.File
	if len(fallback) == 1 && fallback[0] != nil {
		events, end = issue189Events(fallback[0].file, next, sqls, ts, zeroCursor)
		events = append([]*goreplication.BinlogEvent{artificialRotateAt(fallback[0].file, 4)}, events...)
		openName = fallback[0].file
	}
	var syncer binlogSyncer
	results := make([]streamResult, 0, len(events)+1)
	for _, ev := range events {
		results = append(results, streamResult{event: ev})
	}
	results = append(results, streamResult{err: context.Canceled})
	stream := &fakeStreamer{results: results}
	if len(fallback) == 1 && fallback[0] != nil {
		purged := &gomysql.MyError{Code: 1236, State: "HY000", Message: "Could not find first log file name in binary log index file"}
		syncer = &purgeFileSyncer{
			streamer:     &fakeStreamer{results: []streamResult{{err: purged}}},
			gtidStreamer: stream,
		}
	} else {
		syncer = &fakeSyncer{streamer: stream}
	}
	task := newRunnerTask(start)
	task.Epoch = epoch
	task.OwnerWorkerID = "worker-a"
	runner := NewMySQLRunner(base,
		WithCheckpointStore(checkpoints),
		WithFileMetaStore(catalog),
		WithUploader(uploader, "prefix"),
	)
	runner.fetcher = &fakeSourceMetaFetcher{serverUUID: "11111111-1111-1111-1111-111111111111"}
	runner.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer { return syncer }
	if !runner.asyncUpload {
		t.Fatal("fixture must exercise the default async uploader")
	}
	var observed <-chan struct{}
	if len(sqls) > 0 {
		observed = observeIssue189Upload(runner, task.ID, openName, epoch)
	}
	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	// The fake EOF previously ended the run before the async worker finished
	// the sealed PUT; wait for the observed completion on the final call.
	stream.onCall = func(call int) {
		if observed != nil && call == len(results) {
			select {
			case <-observed:
			case <-runCtx.Done():
			}
		}
	}
	if err := runner.Run(runCtx, task); err != nil {
		t.Fatalf("epoch %d (%s) Run: %v", epoch, openName, err)
	}
	if runCtx.Err() != nil {
		t.Fatalf("fixture ended on its watchdog, not completed upload: %v", runCtx.Err())
	}
	if observed != nil {
		select {
		case <-observed:
		default:
			t.Fatal("fixture ended without observing the matching upload")
		}
	}
	return end
}

// issue189Events is a format description and the queries, then an optional
// same-file artificial rotate whose position is 0, then an artificial rotate
// onto the next file. The same-file rotate is what a dump sends for the
// current file. Position 0 is not a binlog position. The next-file rotate is
// the source-restart rotate that seals without being written.
func issue189Events(source, next string, sqls []string, ts uint32, zeroCursor bool) ([]*goreplication.BinlogEvent, uint32) {
	if len(sqls) == 0 {
		return nil, 0
	}
	pos := uint32(4)
	fde, pos := crcFormatDescription(ts, pos)
	out := []*goreplication.BinlogEvent{fde}
	var end uint32
	for i, sql := range sqls {
		ev, nextPos := crcQueryEvent("t", sql, ts+uint32(i)+1, pos)
		pos = nextPos
		end = nextPos
		out = append(out, ev)
	}
	if zeroCursor {
		out = append(out, artificialRotateAt(source, 0))
	}
	out = append(out, artificialRotateAt(next, 4))
	return out, end
}

func artificialRotateAt(next string, pos uint64) *goreplication.BinlogEvent {
	name := []byte(next)
	body := make([]byte, 8+len(name))
	binary.LittleEndian.PutUint64(body[:8], pos)
	copy(body[8:], name)
	size := uint32(goreplication.EventHeaderSize + len(body))
	raw := make([]byte, size)
	raw[4] = byte(goreplication.ROTATE_EVENT)
	binary.LittleEndian.PutUint32(raw[5:9], 1)
	binary.LittleEndian.PutUint32(raw[9:13], size)
	binary.LittleEndian.PutUint16(raw[17:19], goreplication.LOG_EVENT_ARTIFICIAL_F)
	return &goreplication.BinlogEvent{
		Header: &goreplication.EventHeader{
			EventType: goreplication.ROTATE_EVENT,
			ServerID:  1,
			EventSize: size,
			Flags:     goreplication.LOG_EVENT_ARTIFICIAL_F,
		},
		Event:   &goreplication.RotateEvent{Position: pos, NextLogName: append([]byte(nil), name...)},
		RawData: raw,
	}
}

func writeSealedBinlog(t *testing.T, path, sql string) (start, end uint32) {
	t.Helper()
	ts := uint32(1_700_000_000)
	fde, pos := crcFormatDescription(ts, 4)
	query, pos := crcQueryEvent("t", sql, ts+1, pos)
	var buf bytes.Buffer
	buf.Write(binlogMagic)
	buf.Write(fde.RawData)
	buf.Write(query.RawData)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return 4, pos
}

func assertSealedPositions(t *testing.T, catalog *takeoverCatalog, epoch int64, baseName string, start, end uint32) {
	t.Helper()
	row := sealedEpochRow(t, catalog, issue189Source, epoch)
	if row.State != "SEALED" || row.UploadState != "UPLOADED" || row.Checksum != tasks.ChecksumMatch {
		t.Fatalf("epoch %d files API row %+v", epoch, row)
	}
	if filepath.Base(row.FilePath) != baseName {
		t.Fatalf("epoch %d path %s, want %s", epoch, row.FilePath, baseName)
	}
	if uint32(row.StartPos) != start || uint32(row.EndPos) != end {
		t.Fatalf("epoch %d start_pos=%d end_pos=%d size=%d, want %d..%d", epoch, row.StartPos, row.EndPos, row.SizeBytes, start, end)
	}
	body, err := os.ReadFile(row.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, artificialRotateAt(issue189Source, 0).RawData) || bytes.Contains(body, artificialRotateAt("mysql-bin.000010", 4).RawData) {
		t.Fatalf("epoch %d sealed segment contains an artificial rotate", epoch)
	}
	assertChecksumSegment(t, row.FilePath, "", nil)
	fileStart, fileEnd, ok := containedEventSpan(row.FilePath)
	if !ok || fileStart != start || fileEnd != end {
		t.Fatalf("epoch %d file span %d..%d ok=%v, catalog %d..%d", epoch, fileStart, fileEnd, ok, start, end)
	}
}

func assertEpochUnchanged(t *testing.T, catalog *takeoverCatalog, before tasks.BinlogFile) {
	t.Helper()
	row := sealedEpochRow(t, catalog, before.FileName, before.Epoch)
	if row.StartPos != before.StartPos || row.EndPos != before.EndPos || row.FilePath != before.FilePath ||
		row.UploadState != before.UploadState || row.Checksum != before.Checksum || row.ObjectKey != before.ObjectKey ||
		row.SizeBytes != before.SizeBytes || row.State != before.State {
		t.Fatalf("epoch %d row changed\nbefore %+v\nafter  %+v", before.Epoch, before, row)
	}
}

func sealedEpochRow(t *testing.T, catalog *takeoverCatalog, name string, epoch int64) tasks.BinlogFile {
	t.Helper()
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	for _, row := range catalog.rows {
		if row.FileName == name && row.Epoch == epoch {
			return row
		}
	}
	t.Fatalf("no catalog row %s epoch %d in %+v", name, epoch, catalog.rows)
	return tasks.BinlogFile{}
}

func setCheckpoint(store *memCheckpointStore, cp binlog.Checkpoint) {
	store.mu.Lock()
	store.cp = cp
	store.ok = true
	store.mu.Unlock()
}

func removeOpenSegments(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || !named.Open {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// containedEventSpan is the first and last binlog position in path.
// Events with end log_pos 0 are skipped. A gap stops the walk backward, so a
// leading format description does not pull a later event's start back to 4.
func containedEventSpan(path string) (start, end uint32, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, false
	}
	size := info.Size()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || string(magic) != string(binlogMagic) {
		return 0, 0, false
	}
	type span struct{ start, end uint32 }
	var events []span
	offset := int64(4)
	hdr := make([]byte, goreplication.EventHeaderSize)
	for offset+int64(goreplication.EventHeaderSize) <= size {
		if _, err := io.ReadFull(f, hdr); err != nil {
			break
		}
		eventSize := binary.LittleEndian.Uint32(hdr[9:13])
		logPos := binary.LittleEndian.Uint32(hdr[13:17])
		if eventSize < uint32(goreplication.EventHeaderSize) || offset+int64(eventSize) > size {
			break
		}
		if _, err := f.Seek(int64(eventSize)-int64(goreplication.EventHeaderSize), io.SeekCurrent); err != nil {
			break
		}
		offset += int64(eventSize)
		if logPos == 0 || logPos < eventSize {
			continue
		}
		events = append(events, span{start: logPos - eventSize, end: logPos})
	}
	if len(events) == 0 {
		return 0, 0, false
	}
	last := events[len(events)-1]
	start = last.start
	for i := len(events) - 2; i >= 0; i-- {
		if events[i].end < start {
			break
		}
		if events[i].start < start {
			start = events[i].start
		}
	}
	return start, last.end, true
}

// assertSealFacts checks the ADR 0009 P1-4 seal facts on a sealed row: the
// sealed file's event-time span and SHA-256.
func assertSealFacts(t *testing.T, row tasks.BinlogFile) {
	t.Helper()
	want, err := binlog.ReadSealFacts(row.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if want.SHA256 == "" || row.SHA256 != want.SHA256 {
		t.Fatalf("sealed row sha256 %q, file %q", row.SHA256, want.SHA256)
	}
	if !want.HasSpan || row.FirstEventAt == nil || row.LastEventAt == nil ||
		!row.FirstEventAt.Equal(want.First) || !row.LastEventAt.Equal(want.Last) {
		t.Fatalf("sealed row span %v..%v, file %+v", row.FirstEventAt, row.LastEventAt, want)
	}
}
