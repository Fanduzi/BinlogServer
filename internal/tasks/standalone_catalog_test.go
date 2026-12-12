package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/taskrecords"
)

type standaloneObjectMock struct {
	mu      sync.Mutex
	objects map[string][]byte
	heads   map[string]int
}

func newStandaloneObjectMock() *standaloneObjectMock {
	return &standaloneObjectMock{
		objects: make(map[string][]byte),
		heads:   make(map[string]int),
	}
}

func (m *standaloneObjectMock) UploadFile(_ context.Context, _ string, localPath, objectKey string) error {
	raw, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[objectKey] = raw
	m.mu.Unlock()
	return nil
}

func (m *standaloneObjectMock) HeadObject(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.heads[key]++
	raw, ok := m.objects[key]
	if !ok {
		return 0, os.ErrNotExist
	}
	return int64(len(raw)), nil
}

func (m *standaloneObjectMock) OpenObject(_ context.Context, key string) (io.ReadCloser, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.objects[key]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(raw)), int64(len(raw)), nil
}

func (m *standaloneObjectMock) SealedObjectMatches(_ context.Context, localPath, key string) (bool, error) {
	local, err := os.ReadFile(localPath)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	raw, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return false, os.ErrNotExist
	}
	return bytes.Equal(local, raw), nil
}

func (m *standaloneObjectMock) headCount(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heads[key]
}

func TestFileCatalogStore_StandaloneUploadPersistsAndVerifierHeadsObject(t *testing.T) {
	dir := t.TempDir()
	catalog := NewFileCatalogStore(dir)
	mockObj := newStandaloneObjectMock()

	sched := NewScheduler(
		WithDataDir(dir),
		WithFileStore(catalog),
		WithFileUploader(mockObj),
		WithFindingStore(NewFileFindingStore(filepath.Join(dir, FindingFileName))),
	)
	task, err := sched.CreateTask("standalone-s3", "standalone-s3")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskDir := filepath.Join(dir, task.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	segName := "mysql-bin.000001"
	segPath := filepath.Join(taskDir, segName)
	raw := []byte{0xfe, 'b', 'i', 'n'}
	hdr := make([]byte, 19)
	hdr[9] = 19
	hdr[13] = 23
	raw = append(raw, hdr...)
	if err := os.WriteFile(segPath, raw, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sum := sha256.Sum256(raw)
	objKey := "prefix/standalone-s3/uuid/" + segName
	row := BinlogFile{
		TaskID:    task.ID,
		FileName:  segName,
		FilePath:  segPath,
		Epoch:     1,
		State:     "SEALED",
		SizeBytes: int64(len(raw)),
		StartPos:  4,
		EndPos:    23,
		SealedAt:  time.Now().UTC(),
		ObjectKey: objKey,
		SHA256:    hex.EncodeToString(sum[:]),
	}

	updated, err := ApplySealedUpload(context.Background(), mockObj, catalog, row)
	if err != nil {
		t.Fatalf("ApplySealedUpload: %v", err)
	}
	if updated.UploadState != "UPLOADED" || updated.Checksum != ChecksumMatch {
		t.Fatalf("unexpected uploaded row: %+v", updated)
	}

	files, err := sched.ListFiles(task.ID, 10)
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(files) != 1 || files[0].UploadState != "UPLOADED" || files[0].ObjectKey != objKey || files[0].Location != "both" {
		t.Fatalf("catalog did not reflect uploaded state: %+v", files)
	}

	// Simulate restart with a fresh FileCatalogStore instance on the same data_dir.
	catalog2 := NewFileCatalogStore(dir)
	sched2 := NewScheduler(
		WithDataDir(dir),
		WithFileStore(catalog2),
		WithFileUploader(mockObj),
		WithFindingStore(NewFileFindingStore(filepath.Join(dir, FindingFileName))),
	)
	// Even before adopt/restore, leftover directory listing preserves UPLOADED state.
	filesBeforeAdopt, err := sched2.ListFiles(task.ID, 10)
	if err != nil {
		t.Fatalf("ListFiles before adopt: %v", err)
	}
	if len(filesBeforeAdopt) != 1 || filesBeforeAdopt[0].UploadState != "UPLOADED" || filesBeforeAdopt[0].ObjectKey != objKey {
		t.Fatalf("leftover listing lost uploaded state: %+v", filesBeforeAdopt)
	}
	// Restore the task on sched2 (mirroring task_records restore) and verify object HEAD.
	sched2.mu.Lock()
	sched2.tasks[task.ID] = task
	sched2.mu.Unlock()
	files2, err := sched2.ListFiles(task.ID, 10)
	if err != nil {
		t.Fatalf("ListFiles after restart: %v", err)
	}
	if len(files2) != 1 || files2[0].UploadState != "UPLOADED" || files2[0].ObjectKey != objKey {
		t.Fatalf("uploaded catalog state did not survive restart: %+v", files2)
	}

	// Verifier must read the UPLOADED catalog row and HEAD the remote object.
	headsBefore := mockObj.headCount(objKey)
	verifier := NewVerifier(sched2, VerifierConfig{
		DataDir:           dir,
		BudgetBytesPerSec: -1,
		Objects:           NewObjectStore(mockObj),
		ObjectBucket:      "test-bucket",
	})
	verifier.Pass(context.Background(), time.Now().UTC())
	if got := mockObj.headCount(objKey); got <= headsBefore {
		t.Fatalf("expected verifier to HEAD uploaded object %s, head calls before=%d after=%d", objKey, headsBefore, got)
	}

	// After split local retention deletes the local copy, catalog retains the bucket row.
	if err := catalog2.MarkRetentionRemoved(context.Background(), task.ID, segName, 1, time.Now().UTC()); err != nil {
		t.Fatalf("MarkRetentionRemoved: %v", err)
	}
	if err := os.Remove(segPath); err != nil {
		t.Fatalf("Remove local segment: %v", err)
	}
	filesAfterRetention, err := sched2.ListFiles(task.ID, 10)
	if err != nil {
		t.Fatalf("ListFiles after retention: %v", err)
	}
	if len(filesAfterRetention) != 1 || filesAfterRetention[0].Location != "bucket" || filesAfterRetention[0].UploadState != "UPLOADED" {
		t.Fatalf("expected bucket-only row after local retention, got %+v", filesAfterRetention)
	}
}

func TestMemoryCheckpointStore_StandaloneRestartKeepsPosAndExposesCheckpoint(t *testing.T) {
	dir := t.TempDir()
	cpStore := NewMemoryCheckpointStore()
	sched := NewScheduler(WithDataDir(dir), WithCheckpointReader(cpStore))
	task, err := sched.CreateTask("standalone-restart", "standalone-restart")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Simulate a standalone task resumed from disk records (KeepLocalSegments=true, Epoch=2).
	sched.mu.Lock()
	cur := sched.tasks[task.ID]
	cur.KeepLocalSegments = true
	cur.StartFromDisk = true
	cur.Epoch = 2
	cur.State = StateRunning
	sched.tasks[task.ID] = cur
	sched.mu.Unlock()

	if err := cpStore.UpsertCheckpoint(context.Background(), task.ID, binlog.Checkpoint{
		File:    "binlog.000007",
		Pos:     159349,
		GTIDSet: "24bc785e-9a61-11e1-8a5d-080027635ef5:1-50",
	}); err != nil {
		t.Fatalf("UpsertCheckpoint: %v", err)
	}

	got, ok, err := sched.ResumePosition(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("ResumePosition: %v", err)
	}
	if !ok {
		t.Fatal("expected ResumePosition hit after standalone restart, got miss")
	}
	if got.File != "binlog.000007" || got.Pos != 159349 {
		t.Fatalf("expected resumed checkpoint binlog.000007:159349 without pos-4 rewind, got %s:%d", got.File, got.Pos)
	}
	if got.GTIDSet != "24bc785e-9a61-11e1-8a5d-080027635ef5:1-50" {
		t.Fatalf("expected GTIDSet preserved, got %q", got.GTIDSet)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("expected non-zero UpdatedAt stamped by MemoryCheckpointStore")
	}
}

func TestBackgroundUploadRetry_SkipsForeignDataDirFiles(t *testing.T) {
	localRoot := t.TempDir()
	foreignRoot := t.TempDir()
	store := newRetryTestFileStore()
	uploader := &checksumRetryUploader{}
	sched := NewScheduler(WithFileStore(store), WithFileUploader(uploader), WithDataDir(localRoot))
	task, err := sched.CreateTask("shared-meta", "shared-meta")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	foreignDir := filepath.Join(foreignRoot, task.ID)
	localDir := filepath.Join(localRoot, task.ID)
	if err := os.MkdirAll(foreignDir, 0o755); err != nil {
		t.Fatalf("MkdirAll foreign: %v", err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatalf("MkdirAll local: %v", err)
	}
	foreignPath := filepath.Join(foreignDir, "mysql-bin.000005")
	localPath := filepath.Join(localDir, "mysql-bin.000006")
	if err := os.WriteFile(foreignPath, []byte("foreign-segment"), 0o644); err != nil {
		t.Fatalf("WriteFile foreign: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("local-segment"), 0o644); err != nil {
		t.Fatalf("WriteFile local: %v", err)
	}

	store.files[task.ID] = []BinlogFile{
		{
			TaskID:      task.ID,
			FileName:    "mysql-bin.000005",
			FilePath:    foreignPath,
			State:       "SEALED",
			SealedAt:    time.Now().UTC(),
			UploadState: "UPLOAD_FAILED",
			UploadError: "tls: first record does not look like a TLS handshake",
			ObjectKey:   "prefix/shared-meta/uuid/mysql-bin.000005",
		},
		{
			TaskID:      task.ID,
			FileName:    "mysql-bin.000006",
			FilePath:    localPath,
			State:       "SEALED",
			SealedAt:    time.Now().UTC(),
			UploadState: "UPLOAD_FAILED",
			UploadError: "temporary error",
			ObjectKey:   "prefix/shared-meta/uuid/mysql-bin.000006",
		},
	}

	stats, err := sched.retryFailedUploads(task.ID, 10, retryUploadOptions{skipMissingLocal: true})
	if err != nil {
		t.Fatalf("retryFailedUploads: %v", err)
	}
	if stats.Skipped != 1 || stats.Succeeded != 1 || stats.Failed != 0 {
		t.Fatalf("unexpected retry stats %+v, want skipped=1 succeeded=1 failed=0", stats)
	}
	foreignRow, ok := store.get(task.ID, "mysql-bin.000005")
	if !ok || foreignRow.UploadState != "UPLOAD_FAILED" {
		t.Fatalf("foreign row must remain UPLOAD_FAILED untouched, got %+v", foreignRow)
	}
	localRow, ok := store.get(task.ID, "mysql-bin.000006")
	if !ok || localRow.UploadState != "UPLOADED" {
		t.Fatalf("local row should be uploaded, got %+v", localRow)
	}
}

func TestFileCatalogStore_MovedDataDirRebasesFailedUploadPaths(t *testing.T) {
	oldRoot := t.TempDir()
	newRoot := t.TempDir()
	const (
		taskID  = "1"
		segName = "mysql-bin.000007"
	)
	oldTaskDir := filepath.Join(oldRoot, taskID)
	if err := os.MkdirAll(oldTaskDir, 0o755); err != nil {
		t.Fatalf("MkdirAll old: %v", err)
	}
	oldSegPath := filepath.Join(oldTaskDir, segName)
	if err := os.WriteFile(oldSegPath, []byte("moved-segment-bytes"), 0o644); err != nil {
		t.Fatalf("WriteFile old segment: %v", err)
	}
	oldCatalog := NewFileCatalogStore(oldRoot)
	if err := oldCatalog.UpsertBinlogFile(context.Background(), BinlogFile{
		TaskID:      taskID,
		FileName:    segName,
		FilePath:    oldSegPath,
		Epoch:       1,
		State:       "SEALED",
		SealedAt:    time.Now().UTC(),
		UploadState: "UPLOAD_FAILED",
		UploadError: "network timeout",
		ObjectKey:   "prefix/cluster/uuid/" + segName,
	}); err != nil {
		t.Fatalf("UpsertBinlogFile: %v", err)
	}

	// Move the entire task directory to a new data_dir and restart.
	newTaskDir := filepath.Join(newRoot, taskID)
	if err := os.Rename(oldTaskDir, newTaskDir); err != nil {
		t.Fatalf("Rename task dir: %v", err)
	}

	newCatalog := NewFileCatalogStore(newRoot)
	uploader := &checksumRetryUploader{}
	sched := NewScheduler(WithFileStore(newCatalog), WithFileUploader(uploader), WithDataDir(newRoot))
	sched.mu.Lock()
	sched.tasks[taskID] = Task{ID: taskID, Name: "moved-standalone", ClusterKey: "moved-standalone", State: StateRunning}
	sched.mu.Unlock()

	stats, err := sched.retryFailedUploads(taskID, 10, retryUploadOptions{skipMissingLocal: true})
	if err != nil {
		t.Fatalf("retryFailedUploads after move: %v", err)
	}
	if stats.Succeeded != 1 || stats.Skipped != 0 || stats.Failed != 0 {
		t.Fatalf("expected moved failed upload to succeed, got stats=%+v", stats)
	}
	rows, err := newCatalog.ListBinlogFiles(context.Background(), taskID, 10)
	if err != nil {
		t.Fatalf("ListBinlogFiles: %v", err)
	}
	if len(rows) != 1 || rows[0].UploadState != "UPLOADED" {
		t.Fatalf("expected moved row UPLOADED, got %+v", rows)
	}
}

func TestStandaloneRestart_StoppedTaskExposesDiskResumePosition(t *testing.T) {
	dir := recordDir(t)
	key := recordKey(t, 7)
	sched1 := NewScheduler(WithDataDir(dir), WithTaskRecords(taskrecords.Open(dir, key, nil), nil))
	task, err := sched1.CreateTask("stopped-standalone", "stopped-standalone")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched1.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	taskDir := filepath.Join(dir, task.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeDiskSegment(t, filepath.Join(taskDir, "mysql-bin.000001.open.e1"), 369367)

	// Restore into a fresh scheduler while the task stays STOPPED (no runner started).
	cpStore := NewMemoryCheckpointStore()
	sched2 := NewScheduler(WithDataDir(dir), WithTaskRecords(taskrecords.Open(dir, key, nil), nil), WithCheckpointReader(cpStore))
	if err := sched2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	// GetCheckpoint must still not invent a stored checkpoint row from disk.
	if _, ok, err := sched2.GetCheckpoint(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("GetCheckpoint must stay miss on disk-only stopped task, ok=%v err=%v", ok, err)
	}
	// ResumePosition (used by GET /api/tasks/{id}/checkpoint) exposes the validated disk position.
	got, ok, err := sched2.ResumePosition(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("ResumePosition: %v", err)
	}
	if !ok || got.File != "mysql-bin.000001" || got.Pos != 369367 {
		t.Fatalf("expected disk resume position mysql-bin.000001:369367 for stopped task, got ok=%v cp=%+v", ok, got)
	}
}
