// Package replication provides module-level functionality for replication.
// input: deterministic queue/store/uploader/fence test doubles
// output: shared helpers for the run upload queue regression cases
// pos: test-only doubles for the metadata-backed upload queue contract
// note: if this file changes, update this header and module README.md.
package replication

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/tasks"
)

// queueStore is a thread-safe in-memory FileMetaStore/FileStore double.
type queueStore struct {
	mu       sync.Mutex
	rows     map[string]tasks.BinlogFile
	onUpsert func(tasks.BinlogFile)
	validate func(context.Context, tasks.BinlogFile) error
}

func newQueueStore() *queueStore { return &queueStore{rows: map[string]tasks.BinlogFile{}} }

func queueRowKey(row tasks.BinlogFile) string {
	return fmt.Sprintf("%s/%s/%d", row.TaskID, row.FileName, row.Epoch)
}

func (s *queueStore) UpsertBinlogFile(ctx context.Context, row tasks.BinlogFile) error {
	if s.validate != nil {
		if err := s.validate(ctx, row); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[queueRowKey(row)] = row
	if s.onUpsert != nil {
		s.onUpsert(row)
	}
	return nil
}

func (s *queueStore) ListBinlogFiles(_ context.Context, taskID string, limit int) ([]tasks.BinlogFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tasks.BinlogFile, 0, len(s.rows))
	for _, r := range s.rows {
		if r.TaskID == taskID {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *queueStore) ListFailedUploadBinlogFiles(_ context.Context, taskID string, limit int) ([]tasks.BinlogFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tasks.BinlogFile, 0)
	for _, r := range s.rows {
		if r.TaskID == taskID && r.UploadState == "UPLOAD_FAILED" {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *queueStore) state(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.FileName == name {
			return r.UploadState
		}
	}
	return ""
}

func (s *queueStore) stateFor(taskID, name string, epoch int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[queueRowKey(tasks.BinlogFile{TaskID: taskID, FileName: name, Epoch: epoch})].UploadState
}

// rejectingStore accepts pending rows but refuses the UPLOADED transition.
type rejectingStore struct {
	*queueStore
	sentinel error
}

func (s *rejectingStore) UpsertBinlogFile(ctx context.Context, row tasks.BinlogFile) error {
	if row.UploadState == "UPLOADED" {
		return s.sentinel
	}
	return s.queueStore.UpsertBinlogFile(ctx, row)
}

// queueUploader holds the first PUT until released; releases record bytes.
type queueUploader struct {
	started  chan struct{}
	release  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	uploaded map[string][]byte
	calls    int
}

func newQueueUploader() *queueUploader {
	return &queueUploader{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		uploaded: map[string][]byte{},
	}
}

func releaseQueueTestGate(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (u *queueUploader) UploadFile(ctx context.Context, _, path, key string) error {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	u.once.Do(func() { close(u.started) })
	select {
	case <-u.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.uploaded[key] = data
	u.mu.Unlock()
	return nil
}

func (u *queueUploader) SealedObjectMatches(_ context.Context, path, key string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	remote, ok := u.uploaded[key]
	return ok && bytes.Equal(data, remote), nil
}

// successUploader completes every PUT immediately and records bytes.
type successUploader struct {
	mu       sync.Mutex
	uploaded map[string][]byte
}

func (u *successUploader) UploadFile(_ context.Context, _, path, key string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.uploaded[key] = data
	u.mu.Unlock()
	return nil
}

// keyGateUploader holds PUTs only for listed object keys.
type keyGateUploader struct {
	hold     map[string]chan struct{}
	started  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	uploaded map[string][]byte
}

func (u *keyGateUploader) UploadFile(ctx context.Context, _, path, key string) error {
	u.once.Do(func() { close(u.started) })
	u.mu.Lock()
	gate, ok := u.hold[key]
	u.mu.Unlock()
	if ok {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.uploaded[key] = data
	u.mu.Unlock()
	return nil
}

// barrierUploader signals its own cancellation, then waits an explicit
// exit gate — the caller proves Run does not return until it exits.
type barrierUploader struct {
	started    chan struct{}
	cancelSeen chan struct{}
	exitGate   chan struct{}
	exited     chan struct{}
	calls      int
	mu         sync.Mutex
	uploaded   map[string][]byte
}

func (u *barrierUploader) UploadFile(ctx context.Context, _, path, _ string) error {
	defer close(u.exited)
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	select {
	case <-u.started:
	default:
		close(u.started)
	}
	<-ctx.Done()
	select {
	case <-u.cancelSeen:
	default:
		close(u.cancelSeen)
	}
	<-u.exitGate
	return ctx.Err()
}

// fenceStore accepts UPLOADED only while the captured FenceIdentity epoch
// stays fresh on the real LeaseClock — proves the worker re-checks at
// execution time, not enqueue time.
type fenceStore struct {
	*queueStore
	clock  *tasks.LeaseClock
	taskID string
	epoch  int64
	owner  string
	seen   chan tasks.FenceIdentity
}

func (s *fenceStore) UpsertBinlogFile(ctx context.Context, row tasks.BinlogFile) error {
	if row.UploadState == "UPLOADED" {
		id, ok := tasks.FenceIdentityFrom(ctx)
		if s.seen != nil {
			s.seen <- id
		}
		if !ok || id.TaskID != s.taskID || id.Epoch != s.epoch || id.Owner != s.owner ||
			!s.clock.Fresh(id.TaskID, id.Epoch) {
			return tasks.ErrWriteFenced
		}
	}
	return s.queueStore.UpsertBinlogFile(ctx, row)
}

// sealedRow writes a real sealed fixture file and its pending catalog row.
func sealedRow(t *testing.T, store FileMetaStore, dir, name, taskID string) tasks.BinlogFile {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("sealed-"+name), 0o600); err != nil {
		t.Fatal(err)
	}
	row := tasks.BinlogFile{
		TaskID:      taskID,
		FileName:    name,
		FilePath:    path,
		ObjectKey:   "pfx/cluster-a/uuid/" + name,
		UploadState: "UPLOAD_FAILED",
		State:       "SEALED",
		SealedAt:    time.Now(),
	}
	if err := store.UpsertBinlogFile(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	return row
}

// TestRunUploadQueue_BoundsAndFallback: first PUT held, second queued, third
// admission returns without waiting; all three pending rows persist; after
// release the first two are uploaded by the queue, and the existing scheduler
// retry uploads exactly the deferred third — no duplicate PUTs.
