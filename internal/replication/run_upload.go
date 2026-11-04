// Package replication provides module-level functionality for replication.
// input: one metadata-backed default WithUploader run context and a bounded
//
//	one-slot job channel; upload jobs are tasks.BinlogFile catalog rows.
//
// output: a context-scoped upload queue whose worker uploads sealed files off
//
//	the dump path; finish returns the first verbatim worker fatal error.
//
// pos: run-scoped upload independence; only enabled for the default uploader
//
//	with a metadata writer; synchronous paths stay unchanged (ADR 0002).
//
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"binlog_server/internal/tasks"
)

// errRunUploadForeignQueue is returned when a context carries an upload queue
// that belongs to a different runner or task; the job is never enqueued or put.
var errRunUploadForeignQueue = errors.New("run upload queue belongs to a different run")

// errRunUploadClosed is returned when a job is offered after finish began.
var errRunUploadClosed = errors.New("run upload queue is closing")

type runUploadCtxKey struct{}

// runUploadQueue is one bounded upload queue owned by a single run. It holds
// at most one queued catalog row; a full queue leaves the row pending for the
// existing scheduler retry rather than blocking the capture path.
type runUploadQueue struct {
	runner *MySQLRunner
	taskID string

	ctx    context.Context // base child context (no queue value); cancels worker
	cancel context.CancelFunc
	jobs   chan tasks.BinlogFile
	done   chan struct{}

	mu      sync.Mutex
	closing bool
	fatal   error
}

// withRunUploadQueue installs the run-scoped async upload queue. It is a no-op
// unless the runner is async-eligible (default WithUploader, no custom sealed
// handler) and has a metadata writer and a sealed handler. The returned
// context carries the queue marker; the worker's base context preserves the
// fence identity but has no queue marker so its own uploadSealed calls stay
// on the existing inline path. finish marks closing, cancels the worker,
// joins it, and returns the first recorded fatal error.
func (r *MySQLRunner) withRunUploadQueue(ctx context.Context, taskID string) (context.Context, func() error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || !r.asyncUpload || r.fileMetaStore == nil || r.sealedHandler == nil {
		return ctx, func() error { return nil }
	}
	// base carries the fence identity; the returned context is the SAME
	// cancellable base plus the queue marker, so a recorded worker fatal
	// that cancels base also stops the run's downstream work.
	base, cancel := context.WithCancel(ctx)
	base = context.WithValue(base, runUploadCtxKey{}, (*runUploadQueue)(nil))
	q := &runUploadQueue{
		runner: r,
		taskID: taskID,
		ctx:    base,
		cancel: cancel,
		jobs:   make(chan tasks.BinlogFile, 1),
		done:   make(chan struct{}),
	}
	go q.worker()
	return context.WithValue(base, runUploadCtxKey{}, q), q.finish
}

// runUploadQueueFrom returns the queue installed by withRunUploadQueue.
func runUploadQueueFrom(ctx context.Context) (*runUploadQueue, bool) {
	if ctx == nil {
		return nil, false
	}
	q, ok := ctx.Value(runUploadCtxKey{}).(*runUploadQueue)
	return q, ok && q != nil
}

// enqueue admits one sealed catalog row without blocking the capture path.
// Admission is serialized under one mutex: a recorded worker fatal is
// returned verbatim, a closing or cancelled queue refuses the job. A full
// queue is a deferred upload, not an error: the pending row remains for the
// existing scheduler retry.
func (q *runUploadQueue) enqueue(file tasks.BinlogFile) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fatal != nil {
		return q.fatal
	}
	if q.closing {
		return errRunUploadClosed
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	select {
	case q.jobs <- file:
		return nil
	default:
		log.Printf("upload queue full: deferred task=%s file=%s", q.taskID, file.FileName)
		return nil
	}
}

// worker consumes queued rows and uploads them through the unchanged
// uploadSealed path with the queue-free base context. Cancellation is checked
// before each job. The first error not explained by this context's own
// cancellation is recorded verbatim, stops the run and is returned by finish.
func (q *runUploadQueue) worker() {
	defer close(q.done)
	for {
		select {
		case file := <-q.jobs:
			if q.ctx.Err() != nil {
				return
			}
			if err := q.runner.uploadSealed(q.ctx, file); err != nil {
				// A store operation can time out independently of the run.
				// Suppress cancellation only when this context actually
				// stopped and explains the returned error.
				if stopped := q.ctx.Err(); stopped == nil || !errors.Is(err, stopped) {
					q.mu.Lock()
					if q.fatal == nil {
						q.fatal = err
					}
					q.mu.Unlock()
					q.cancel()
				}
				return
			}
		case <-q.ctx.Done():
			return
		}
	}
}

// finish refuses new jobs, cancels the worker context, joins the worker, and
// returns the recorded fatal error (nil when the run stayed clean).
func (q *runUploadQueue) finish() error {
	q.mu.Lock()
	q.closing = true
	q.mu.Unlock()
	q.cancel()
	<-q.done
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.fatal
}

// tryEnqueueUpload defers a sealed row to the run-scoped queue when the
// context carries one that belongs to this runner and task. A queue owned by
// a different runner or task rejects without a backend call. The returned
// bool reports whether the queue path handled the call.
func (r *MySQLRunner) tryEnqueueUpload(ctx context.Context, file tasks.BinlogFile) (bool, error) {
	q, ok := runUploadQueueFrom(ctx)
	if !ok {
		return false, nil
	}
	if q.runner != r || q.taskID != file.TaskID {
		return true, fmt.Errorf("upload task=%s file=%s: %w", file.TaskID, file.FileName, errRunUploadForeignQueue)
	}
	return true, q.enqueue(file)
}
