// Package replication provides module-level functionality for replication.
// input: scoped upload contexts, a failing metadata writer and actual sealed files
// output: refusal after fatal/cancel/finish and queue-free worker contexts with inherited fencing
// pos: upload lane admission and context isolation regressions
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"errors"
	"testing"
	"time"

	"binlog_server/internal/tasks"
)

func TestRunUploadQueue_AdmissionAfterStop(t *testing.T) {
	for _, stop := range []string{"fatal", "parent_cancel", "finish"} {
		t.Run(stop, func(t *testing.T) {
			store := newQueueStore()
			sentinel := errors.New("metadata result rejected")
			writer := FileMetaStore(store)
			if stop == "fatal" {
				writer = &rejectingStore{queueStore: store, sentinel: sentinel}
			}
			r := NewMySQLRunner(t.TempDir(), WithFileMetaStore(writer),
				WithUploader(&successUploader{uploaded: map[string][]byte{}}, "pfx"))
			parent, cancel := context.WithCancel(context.Background())
			ctx, finish := r.withRunUploadQueue(parent, "task-1")
			t.Cleanup(func() { cancel(); _ = finish() })
			row := sealedRow(t, store, t.TempDir(), "mysql-bin.000001", "task-1")
			q, _ := runUploadQueueFrom(ctx)
			want := sentinel
			switch stop {
			case "fatal":
				if err := r.uploadSealed(ctx, row); err != nil {
					t.Fatal(err)
				}
			case "parent_cancel":
				cancel()
				want = context.Canceled
			case "finish":
				if err := finish(); err != nil {
					t.Fatal(err)
				}
				want = errRunUploadClosed
			}
			select {
			case <-q.done:
			case <-time.After(2 * time.Second):
				t.Fatal("upload worker did not exit")
			}
			if err := r.uploadSealed(ctx, row); !errors.Is(err, want) {
				t.Fatalf("admitted after %s: want %v, got %v", stop, want, err)
			}
			if stop == "fatal" {
				if err := finish(); !errors.Is(err, sentinel) {
					t.Fatalf("finish lost original fatal: %v", err)
				}
			}
		})
	}
}

func TestRunUploadQueue_NestedContextHasNoWorkerQueue(t *testing.T) {
	store := newQueueStore()
	uploaded := make(chan struct{})
	store.onUpsert = func(row tasks.BinlogFile) {
		if row.UploadState == "UPLOADED" {
			close(uploaded)
		}
	}
	id := tasks.FenceIdentity{TaskID: "task-2", Owner: "w2", Epoch: 9}
	store.validate = func(ctx context.Context, row tasks.BinlogFile) error {
		if row.UploadState == "UPLOADED" {
			if got, ok := tasks.FenceIdentityFrom(ctx); !ok || got != id {
				return tasks.ErrWriteFenced
			}
		}
		return nil
	}
	r := NewMySQLRunner(t.TempDir(), WithFileMetaStore(store),
		WithUploader(&successUploader{uploaded: map[string][]byte{}}, "pfx"))
	outer, finish1 := r.withRunUploadQueue(context.Background(), "task-1")
	t.Cleanup(func() { _ = finish1() })
	inner, finish2 := r.withRunUploadQueue(tasks.WithFenceIdentity(outer, id), "task-2")
	t.Cleanup(func() { _ = finish2() })
	q, _ := runUploadQueueFrom(inner)
	if _, ok := runUploadQueueFrom(q.ctx); ok {
		t.Fatal("worker inherited another run's queue")
	}
	row := sealedRow(t, store, t.TempDir(), "mysql-bin.000001", "task-2")
	if err := r.uploadSealed(inner, row); err != nil {
		t.Fatal(err)
	}
	select {
	case <-uploaded:
	case <-time.After(2 * time.Second):
		t.Fatal("nested scope upload did not complete")
	}
}
