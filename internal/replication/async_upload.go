package replication

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"binlog_server/internal/tasks"
)

const (
	// One FIFO upload worker per task preserves segment upload order and avoids
	// concurrent handler calls while S3Uploader.UploadFile uses NumThreads=4
	// multipart concurrency internally for large segments.
	asyncUploadWorkers    = 1
	asyncUploadQueueDepth = 16
)

// asyncUploadPool decouples post-seal S3 PUTs from the binlog pump goroutine
// with bounded concurrency and clean drain on run exit.
type asyncUploadPool struct {
	r        *MySQLRunner
	ctx      context.Context
	startMu  sync.Mutex
	started  bool
	closed   bool
	jobs     chan tasks.BinlogFile
	wg       sync.WaitGroup
	firstErr atomic.Pointer[error]
}

func newAsyncUploadPool(r *MySQLRunner, ctx context.Context) *asyncUploadPool {
	return &asyncUploadPool{r: r, ctx: ctx}
}

func (p *asyncUploadPool) ensureStartedLocked() {
	if p.started {
		return
	}
	p.started = true
	p.jobs = make(chan tasks.BinlogFile, asyncUploadQueueDepth)
	for i := 0; i < asyncUploadWorkers; i++ {
		p.wg.Add(1)
		go p.worker()
	}
}

func (p *asyncUploadPool) worker() {
	defer p.wg.Done()
	for file := range p.jobs {
		// Use WithoutCancel so a clean run cancellation still finishes already
		// enqueued post-seal uploads; boundedUpload still enforces uploadTimeout.
		// Lease fencing is checked inside uploadSealed and aborts stale uploads.
		uploadCtx := context.WithoutCancel(p.ctx)
		if err := p.r.uploadSealed(uploadCtx, file); err != nil {
			errCopy := err
			p.firstErr.CompareAndSwap(nil, &errCopy)
		}
	}
}

func (p *asyncUploadPool) err() error {
	if p == nil {
		return nil
	}
	if ep := p.firstErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

// enqueue submits a sealed file for asynchronous upload. It returns any
// fatal/fencing error already observed by a worker immediately.
func (p *asyncUploadPool) enqueue(file tasks.BinlogFile) error {
	if p == nil || p.r == nil || p.r.sealedHandler == nil {
		return nil
	}
	if err := p.err(); err != nil {
		return err
	}
	p.startMu.Lock()
	if p.closed {
		p.startMu.Unlock()
		return p.err()
	}
	p.ensureStartedLocked()
	jobs := p.jobs
	p.startMu.Unlock()

	select {
	case jobs <- file:
		return nil
	case <-p.ctx.Done():
		if err := p.err(); err != nil {
			return err
		}
		return p.ctx.Err()
	}
}

// drain closes the queue and waits for all enqueued uploads to finish.
func (p *asyncUploadPool) drain() error {
	if p == nil {
		return nil
	}
	p.startMu.Lock()
	if p.closed {
		p.startMu.Unlock()
		return p.err()
	}
	p.closed = true
	started := p.started
	if started {
		close(p.jobs)
	}
	p.startMu.Unlock()
	if started {
		p.wg.Wait()
	}
	err := p.err()
	if errors.Is(err, context.Canceled) && p.ctx.Err() != nil {
		return nil
	}
	return err
}
