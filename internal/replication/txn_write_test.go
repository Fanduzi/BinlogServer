package replication

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

func TestAsyncTxnCoalescesEventsBeforeDurableCheckpoint(t *testing.T) {
	file := &fakeSyncFile{}
	store := &fakeRunnerCheckpointStore{}
	s := &openSegment{r: &MySQLRunner{checkpointStore: store}, ctx: context.Background(), writer: binlog.NewWriter(file, binlog.Checkpoint{})}
	for i, chunk := range []string{"gtid", "begin", "row", "commit"} {
		cp := binlog.Checkpoint{File: "bin.1", Pos: uint32((i + 1) * 10)}
		if err := s.appendAndPersist([]byte(chunk), cp, i == 3); err != nil {
			t.Fatal(err)
		}
		if i < 3 && (len(store.upserts) != 0 || file.syncCalls != 0) {
			t.Fatal("published an incomplete transaction")
		}
	}
	if len(file.writes) != 1 || !bytes.Equal(file.writes[0], []byte("gtidbeginrowcommit")) || file.syncCalls != 1 || len(store.upserts) != 1 || store.upserts[0].Pos != 40 {
		t.Fatalf("writes=%q syncs=%d checkpoints=%v", file.writes, file.syncCalls, store.upserts)
	}
}

func TestAsyncStagedWriteRespectsBoundAndFence(t *testing.T) {
	file := &fakeSyncFile{}
	fence := &switchFence{}
	s := &openSegment{r: &MySQLRunner{writeFence: fence}, ctx: context.Background(), file: &fakeCloser{}, task: tasks.Task{Epoch: 2}, writer: binlog.NewWriter(file, binlog.Checkpoint{})}
	cp := binlog.Checkpoint{File: "bin.1", Pos: 50}
	row := bytes.Repeat([]byte{'r'}, txnWriteBufferSize+1)
	for _, event := range [][]byte{[]byte("begin"), row, []byte("tail")} {
		if err := s.appendAndPersist(event, cp, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(file.writes) != 2 || !bytes.Equal(file.writes[1], row) || file.syncCalls != 0 {
		t.Fatal("large uncommitted row must stream without advancing durability")
	}
	fence.stale.Store(true)
	if err := s.close(); !errors.Is(err, tasks.ErrWriteFenced) || len(file.writes) != 2 {
		t.Fatalf("after lease loss: close=%v writes=%d", err, len(file.writes))
	}
}

func TestSemiSyncDoesNotStageEvents(t *testing.T) {
	file := &fakeSyncFile{}
	s := &openSegment{r: &MySQLRunner{}, ctx: context.Background(), task: tasks.Task{Source: tasks.SourceConfig{SemiSync: true}}, writer: binlog.NewWriter(file, binlog.Checkpoint{})}
	if err := s.appendAndPersist([]byte("begin"), binlog.Checkpoint{Pos: 50}, false); err != nil {
		t.Fatal(err)
	}
	if len(file.writes) != 1 || s.pendingBytes != nil {
		t.Fatal("semi-sync handler returned before append")
	}
}
