package replication

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

type countingSyncFile struct {
	writes atomic.Int64
	syncs  atomic.Int64
	bytes  atomic.Int64
	failOn int64
}

func (f *countingSyncFile) Write(p []byte) (int, error) {
	f.writes.Add(1)
	f.bytes.Add(int64(len(p)))
	return len(p), nil
}

func (f *countingSyncFile) Sync() error {
	n := f.syncs.Add(1)
	if f.failOn > 0 && n == f.failOn {
		return errors.New("injected sync failure")
	}
	return nil
}

func (f *countingSyncFile) Close() error { return nil }

type chanTestStreamer struct {
	ch chan streamResult
}

func (s *chanTestStreamer) GetEvent(ctx context.Context) (*goreplication.BinlogEvent, error) {
	select {
	case res := <-s.ch:
		return res.event, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestGroupCommit_CoalescesFsyncAndPreservesCheckpointDurability verifies that
// async group commit coalesces bursts of transactions into far fewer fdatasync
// calls while strictly upholding persisted_checkpoint <= fsynced_bytes on Sync errors.
func TestGroupCommit_CoalescesFsyncAndPreservesCheckpointDurability(t *testing.T) {
	oldWindow := checkpointBatchWindow
	checkpointBatchWindow = 200 * time.Millisecond
	t.Cleanup(func() { checkpointBatchWindow = oldWindow })

	sf := &countingSyncFile{}
	cpStore := &fakeRunnerCheckpointStore{}
	r := NewMySQLRunner(t.TempDir(), WithCheckpointStore(cpStore))
	seg := &openSegment{
		r:        r,
		ctx:      context.Background(),
		task:     tasks.Task{ID: "gc-1", Epoch: 1},
		session:  &sourceSession{},
		executed: newExecutedGTID("mysql", ""),
		file:     sf,
		writer:   binlog.NewWriter(sf, binlog.Checkpoint{File: "mysql-bin.000001", Pos: 4}),
		name:     "mysql-bin.000001",
		pos:      4,
	}

	payload := make([]byte, 512)
	pos := uint32(4)
	for i := 1; i <= 200; i++ {
		pos += uint32(len(payload))
		next := binlog.Checkpoint{File: "mysql-bin.000001", Pos: pos}
		if err := seg.appendAndPersist(payload, next, true); err != nil {
			t.Fatalf("appendAndPersist(%d): %v", i, err)
		}
	}
	if synced := sf.syncs.Load(); synced >= 10 {
		t.Fatalf("expected group commit to coalesce 200 commits into <10 syncs, got %d", synced)
	}
	if err := seg.flushGroupCommit(); err != nil {
		t.Fatalf("flushGroupCommit: %v", err)
	}
	if err := seg.flushCheckpoint(); err != nil {
		t.Fatalf("flushCheckpoint: %v", err)
	}
	if sf.bytes.Load() != int64(200*len(payload)) {
		t.Fatalf("bytes written = %d, want %d", sf.bytes.Load(), 200*len(payload))
	}
	if len(cpStore.upserts) == 0 || cpStore.upserts[len(cpStore.upserts)-1].Pos != pos {
		t.Fatalf("persisted checkpoint pos = %+v, want %d", cpStore.upserts, pos)
	}

	savedPos := pos
	sf.failOn = sf.syncs.Load() + 1
	pos += uint32(len(payload))
	if err := seg.appendAndPersist(payload, binlog.Checkpoint{File: "mysql-bin.000001", Pos: pos}, true); err != nil {
		if err.Error() != "injected sync failure" {
			t.Fatalf("unexpected error: %v", err)
		}
	} else {
		if err := seg.flushGroupCommit(); err == nil {
			t.Fatal("expected injected sync failure from flushGroupCommit")
		}
	}
	if got := seg.writer.CurrentCheckpoint().Pos; got != savedPos {
		t.Fatalf("checkpoint advanced past failed sync: got %d, want %d", got, savedPos)
	}
	if got := cpStore.upserts[len(cpStore.upserts)-1].Pos; got != savedPos {
		t.Fatalf("persisted store advanced past failed sync: got %d, want %d", got, savedPos)
	}
}

// TestGroupCommit_IdleSourceFlushesWithinMaxDelay verifies that even a single
// commit on an idle stream is fsynced within groupCommitMaxDelay rather than
// waiting for the 2s idlePollInterval.
func TestGroupCommit_IdleSourceFlushesWithinMaxDelay(t *testing.T) {
	oldWindow := checkpointBatchWindow
	checkpointBatchWindow = 200 * time.Millisecond
	t.Cleanup(func() { checkpointBatchWindow = oldWindow })

	sf := &countingSyncFile{}
	cpStore := &fakeRunnerCheckpointStore{}
	r := NewMySQLRunner(t.TempDir(), WithCheckpointStore(cpStore))
	r.fetcher = &fakeSourceMetaFetcher{status: MasterStatus{File: "mysql-bin.000001", Pos: 4}, serverUUID: benchSourceUUID}
	r.writerOpener = func(task tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error) {
		return sf, binlog.NewWriter(sf, binlog.Checkpoint{File: fileName, Pos: initialPos}), "", nil
	}

	ts := uint32(1_733_700_000)
	fde, p1 := crcFormatDescription(ts, 4)
	q1, p2 := crcQueryEvent("bench", "INSERT INTO t VALUES (1)", ts+1, p1)
	q2, p3 := crcQueryEvent("bench", "INSERT INTO t VALUES (2)", ts+2, p2)

	evCh := make(chan streamResult, 6)
	evCh <- streamResult{event: fde}
	evCh <- streamResult{event: q1}
	evCh <- streamResult{event: q2}
	st := &chanTestStreamer{ch: evCh}
	r.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer { return &fakeSyncer{streamer: st} }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4})
	task.Epoch = 1
	go func() {
		done <- r.Run(ctx, task)
	}()

	wantBytes := int64(len(fde.RawData) + len(q1.RawData) + len(q2.RawData))
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if sf.syncs.Load() >= 2 && sf.bytes.Load() >= wantBytes {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if sf.syncs.Load() < 2 || sf.bytes.Load() < wantBytes {
		cancel()
		runErr := <-done
		t.Fatalf("idle staged commit was not flushed within 300ms (syncs=%d, bytes=%d, wantBytes=%d, pos=%d, runErr=%v)", sf.syncs.Load(), sf.bytes.Load(), wantBytes, p3, runErr)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
