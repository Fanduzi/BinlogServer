package replication

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

// checkpointAndOpenFileWriter is an optional fast path implemented by
// meta.MySQLTaskStore that writes checkpoint + OPEN binlog_files row inside
// a single fenced transaction.
type checkpointAndOpenFileWriter interface {
	UpsertCheckpointAndOpenFile(ctx context.Context, taskID string, checkpoint binlog.Checkpoint, file tasks.BinlogFile) error
}

type checkpointPublishJob struct {
	task       tasks.Task
	checkpoint binlog.Checkpoint
	diskName   string
	path       string
	startPos   uint32
	createdAt  time.Time
	carried    *tasks.BinlogFile
}

// asyncCheckpointWriter coalesces periodic 200ms checkpoint + OPEN file
// metadata publishes on a single latest-wins background goroutine so metadata
// store latency never stalls the binlog ingest hot path. Synchronous boundaries
// (first commit, rotate, seal, heartbeat, close) drain any in-flight publish
// first so an older async write can never overwrite a newer boundary.
type asyncCheckpointWriter struct {
	r   *MySQLRunner
	ctx context.Context

	mu        sync.Mutex
	pending   *checkpointPublishJob
	inFlight  bool
	fatalErr  error
	hasFatal  atomic.Bool
	fatalOnce sync.Once
	fatalCh   chan struct{}
	closed    bool
	notify    chan struct{}
	idle      chan struct{}
	done      chan struct{}
}

func newAsyncCheckpointWriter(r *MySQLRunner, ctx context.Context) *asyncCheckpointWriter {
	if r == nil || (r.checkpointStore == nil && r.fileMetaStore == nil) {
		return nil
	}
	w := &asyncCheckpointWriter{
		r:       r,
		ctx:     ctx,
		fatalCh: make(chan struct{}),
		notify:  make(chan struct{}, 1),
		idle:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	go w.loop()
	return w
}

// fatal returns a channel closed the instant an async publish fails so an idle
// stream reader wakes up immediately instead of waiting for the next heartbeat.
func (w *asyncCheckpointWriter) fatal() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.fatalCh
}

// err returns the first async publish error, if any, with an atomic fast path.
func (w *asyncCheckpointWriter) err() error {
	if w == nil || !w.hasFatal.Load() {
		return nil
	}
	w.mu.Lock()
	err := w.fatalErr
	w.mu.Unlock()
	return err
}

func (w *asyncCheckpointWriter) loop() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for w.pending == nil && !w.closed {
			w.inFlight = false
			select {
			case w.idle <- struct{}{}:
			default:
			}
			w.mu.Unlock()
			<-w.notify
			w.mu.Lock()
		}
		if w.pending == nil && w.closed {
			w.inFlight = false
			select {
			case w.idle <- struct{}{}:
			default:
			}
			w.mu.Unlock()
			return
		}
		job := *w.pending
		w.pending = nil
		w.inFlight = true
		w.mu.Unlock()

		err := publishCheckpointNow(w.r, w.ctx, job)
		if err != nil {
			w.mu.Lock()
			if w.fatalErr == nil {
				w.fatalErr = err
			}
			w.mu.Unlock()
			w.hasFatal.Store(true)
			w.fatalOnce.Do(func() { close(w.fatalCh) })
		}
	}
}

// submit enqueues job using latest-wins coalescing and returns any error from
// a previous async publish immediately so fence/metadata failures propagate.
func (w *asyncCheckpointWriter) submit(job checkpointPublishJob) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.fatalErr != nil {
		err := w.fatalErr
		w.mu.Unlock()
		return err
	}
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	cp := job
	w.pending = &cp
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
	return nil
}

// drainPending drops any queued (superseded) periodic snapshot, waits for an
// in-flight async publish to finish so it cannot race a synchronous boundary
// write, and returns any prior async publish error.
func (w *asyncCheckpointWriter) drainPending() error {
	if w == nil {
		return nil
	}
	for {
		w.mu.Lock()
		w.pending = nil
		if !w.inFlight {
			err := w.fatalErr
			w.mu.Unlock()
			return err
		}
		w.mu.Unlock()
		select {
		case <-w.idle:
		case <-w.done:
			w.mu.Lock()
			err := w.fatalErr
			w.mu.Unlock()
			return err
		}
	}
}

// close stops the background goroutine and returns any pending error.
func (w *asyncCheckpointWriter) close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
	<-w.done
	w.mu.Lock()
	err := w.fatalErr
	w.mu.Unlock()
	return err
}

func publishCheckpointNow(r *MySQLRunner, ctx context.Context, job checkpointPublishJob) error {
	if err := r.fenceWrite(job.task, "checkpoint"); err != nil {
		return err
	}
	// Combined single-TX fast path when checkpointStore and fileMetaStore are
	// the same store instance (production meta.MySQLTaskStore).
	if r.fileMetaStore != nil && r.checkpointStore != nil {
		if combined, ok := r.checkpointStore.(checkpointAndOpenFileWriter); ok && any(r.checkpointStore) == any(r.fileMetaStore) {
			info, err := os.Stat(job.path)
			if err != nil {
				return r.missingOpenHandoff(ctx, job.task, job.path, err)
			}
			openRow := carryUpload(tasks.BinlogFile{
				TaskID:      job.task.ID,
				FileName:    job.diskName,
				FilePath:    job.path,
				Epoch:       catalogEpoch(job.path, job.task.Epoch),
				State:       "OPEN",
				SizeBytes:   info.Size(),
				StartPos:    tasks.FilePos(job.startPos),
				EndPos:      tasks.FilePos(job.checkpoint.Pos),
				CreatedAt:   job.createdAt,
				UploadState: "LOCAL_ONLY",
			}, job.carried)
			if err := combined.UpsertCheckpointAndOpenFile(ctx, job.task.ID, job.checkpoint, openRow); err != nil {
				return checkpointWriteError(err)
			}
			return nil
		}
	}
	if r.checkpointStore != nil {
		if err := r.checkpointStore.UpsertCheckpoint(ctx, job.task.ID, job.checkpoint); err != nil {
			return checkpointWriteError(err)
		}
	}
	if r.fileMetaStore != nil {
		info, err := os.Stat(job.path)
		if err != nil {
			return r.missingOpenHandoff(ctx, job.task, job.path, err)
		}
		openRow := carryUpload(tasks.BinlogFile{
			TaskID:      job.task.ID,
			FileName:    job.diskName,
			FilePath:    job.path,
			Epoch:       catalogEpoch(job.path, job.task.Epoch),
			State:       "OPEN",
			SizeBytes:   info.Size(),
			StartPos:    tasks.FilePos(job.startPos),
			EndPos:      tasks.FilePos(job.checkpoint.Pos),
			CreatedAt:   job.createdAt,
			UploadState: "LOCAL_ONLY",
		}, job.carried)
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, openRow); err != nil {
			return tasks.NewMetadataStoreError("upsert binlog file", err)
		}
	}
	return nil
}
