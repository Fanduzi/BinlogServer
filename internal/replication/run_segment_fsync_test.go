// Package replication provides module-level functionality for replication.
// input: an open segment over a counting fakeSyncFile, fed appends in and out of transactions and across the checkpoint batch window
// output: proof that an async run fsyncs only at a commit past the batch window (mid-transaction bytes and held commits stay in the page cache until the next window, heartbeat, seal, or close), while a semi-sync segment keeps the per-event fsync its ACK contract needs
// pos: unit coverage for the fsync batching in openSegment.appendAndPersist — per-event fsync capped committed TPS at 1/fsync-latency (~15/s on docker volumes) against a >=500 TPS source
// note: if this file changes, update this header and module README.md.
package replication

import (
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

func fsyncSegment(t *testing.T, semiSync bool) (*fakeSyncFile, *openSegment) {
	t.Helper()
	buf := &fakeSyncFile{}
	seg := &openSegment{
		r:        &MySQLRunner{},
		task:     tasks.Task{ID: "task-1"},
		writer:   binlog.NewWriter(buf, binlog.Checkpoint{File: "mysql-bin.000001", Pos: 4}),
		semiSync: semiSync,
	}
	return buf, seg
}

func fsyncAppend(t *testing.T, seg *openSegment, pos uint32, commit bool) {
	t.Helper()
	err := seg.appendAndPersist([]byte("x"), binlog.Checkpoint{File: "mysql-bin.000001", Pos: pos}, commit)
	if err != nil {
		t.Fatalf("appendAndPersist pos=%d commit=%v: %v", pos, commit, err)
	}
}

func TestSegment_AsyncFsyncBatchesWithinCommitWindow(t *testing.T) {
	buf, seg := fsyncSegment(t, false)
	fsyncAppend(t, seg, 20, false)
	fsyncAppend(t, seg, 30, false)
	if buf.syncCalls != 0 {
		t.Fatalf("%d fsyncs mid-transaction, want 0 — uncommitted bytes cannot be claimed anyway", buf.syncCalls)
	}
	fsyncAppend(t, seg, 40, true)
	if buf.syncCalls != 1 {
		t.Fatalf("%d fsyncs for the first commit, want 1", buf.syncCalls)
	}
	fsyncAppend(t, seg, 50, true)
	fsyncAppend(t, seg, 60, true)
	if buf.syncCalls != 1 {
		t.Fatalf("%d fsyncs for commits inside the window, want still 1", buf.syncCalls)
	}
	// A commit past the window flushes the held bytes and commits all three.
	seg.lastSavedAt = time.Now().Add(-checkpointBatchWindow - time.Millisecond)
	fsyncAppend(t, seg, 70, true)
	if buf.syncCalls != 2 {
		t.Fatalf("%d fsyncs after the window commit, want 2", buf.syncCalls)
	}
	// Heartbeat/seal/close force the held commit durable and claim it.
	fsyncAppend(t, seg, 80, true)
	if buf.syncCalls != 2 {
		t.Fatalf("%d fsyncs for the held commit, want still 2", buf.syncCalls)
	}
	if err := seg.syncCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if buf.syncCalls != 3 {
		t.Fatalf("%d fsyncs after the force-sync, want 3", buf.syncCalls)
	}
	if seg.unsaved == nil || seg.unsaved.Pos != 80 {
		t.Fatalf("held commit not staged for the store: %+v", seg.unsaved)
	}
}

func TestSegment_SemiSyncFsyncsEveryEvent(t *testing.T) {
	buf, seg := fsyncSegment(t, true)
	fsyncAppend(t, seg, 20, false)
	fsyncAppend(t, seg, 30, false)
	fsyncAppend(t, seg, 40, true)
	if buf.syncCalls != 3 {
		t.Fatalf("%d fsyncs for 3 events under semi-sync, want one per event", buf.syncCalls)
	}
}
