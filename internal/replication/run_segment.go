package replication

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

type writerOpenerFunc func(task tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error)

// openSegment is the file a run is appending to. No file is open until the
// dump names a source file (a GTID start).
type openSegment struct {
	r        *MySQLRunner
	ctx      context.Context
	task     tasks.Task
	session  *sourceSession
	executed *executedGTID
	carried  *tasks.BinlogFile
	opener   writerOpenerFunc
	dir      string
	uploads  *asyncUploadPool
	asyncCP  *asyncCheckpointWriter
	// initialized is true after the first segment open of this run has run
	// startup/takeover maintenance; subsequent steady-state rotates use the
	// fast rotate opener and run retention cleanup outside HoldChain.
	initialized     bool
	batchedSemiSync bool

	file   io.Closer
	writer *binlog.Writer
	tap    *segmentStreamTap
	// name is the source file name; pos the flushed cursor.
	name           string
	diskNameCache  string
	diskNameSource string
	pos            uint32
	startPos       uint32
	createdAt      time.Time
	path           string
	// pendingFormat is the format description MySQL sends before a mid-file
	// dump. Its end_log_pos is 0 or the original header position (126 on
	// MySQL 8), which is behind the dump cursor. It is written once, in
	// front of the first copied event, and does not move pos.
	// An idle dump that never copies an event leaves it unwritten so resume
	// does not rewind to that header position. A segment that already has
	// events does not gain a second copy on the next start.
	pendingFormat []byte
	// pendingBytes buffers events for the active async group-commit batch.
	// hasStagedCommit is true when pendingBytes contains at least one complete
	// committed transaction awaiting fdatasync; firstStagedCommitAt bounds the
	// batch wait so idle-source RPO stays within groupCommitMaxDelay.
	pendingBytes        []byte
	pendingEnd          binlog.Checkpoint
	stagedCommit        binlog.Checkpoint
	hasStagedCommit     bool
	firstStagedCommitAt time.Time
	// unsaved is the flushed checkpoint not yet written to the store: the
	// events after the last transaction boundary, or a commit held by the
	// batch window. It is never ahead of the flushed bytes.
	unsaved     binlog.Checkpoint
	hasUnsaved  bool
	lastSavedAt time.Time
}

// checkpointBatchWindow bounds checkpoint writes on a busy source: a commit
// within this long of the last write is held and written by the next commit
// past the window, a heartbeat, or a rotate. Tests set it to 0.
var checkpointBatchWindow = 200 * time.Millisecond

// openAt opens name at pos through the opener. The handle is kept even on
// error so the run's deferred close sees it.
func (s *openSegment) openAt(name string, pos uint32) error {
	var err error
	s.tap = nil
	if s.initialized && s.r != nil && s.r.writerOpener == nil && s.dir != "" {
		diskName := s.session.diskName(name)
		var (
			f     *os.File
			fresh bool
		)
		f, s.writer, s.path, fresh, err = s.r.openRotateSegmentIn(s.ctx, s.dir, s.task, diskName, pos, s.carried)
		if f != nil {
			s.file = f
		} else {
			s.file = nil
		}
		if err == nil && fresh {
			s.tap = newSegmentStreamTapForUpload(diskName, s.r != nil && s.r.sealedHandler != nil)
		}
		return err
	}
	s.file, s.writer, s.path, err = s.opener(s.task, name, pos)
	if err == nil {
		s.initialized = true
		if s.path != "" && !segmentHasEvents(s.path) {
			if info, statErr := os.Stat(s.path); statErr == nil && info.Size() == int64(len(binlogMagic)) {
				s.tap = newSegmentStreamTapForUpload(s.session.diskName(name), s.r != nil && s.r.sealedHandler != nil)
			}
		}
	}
	return err
}

// close is the run's deferred close of whatever file is still open.
func (s *openSegment) close() error {
	var flushErr error
	// Flush any staged group-commit transactions before releasing the segment so
	// persisted checkpoints reflect every committed transaction read from the dump.
	if s.file != nil && s.hasStagedCommits() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
		runCtx := s.ctx
		s.ctx = ctx
		if err := s.flushGroupCommit(); err != nil {
			flushErr = err
		}
		s.ctx = runCtx
		cancel()
	}
	// A commit the batch window held is written before the run lets go,
	// on a context the run's cancel does not end. It is a flushed
	// boundary, so it is never ahead of the file.
	if s.file != nil && s.hasUnsaved {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
		runCtx := s.ctx
		s.ctx = ctx
		if err := s.flushCheckpoint(); err != nil {
			log.Printf("held checkpoint not written task=%s file=%s pos=%d err=%v", s.task.ID, s.unsaved.File, s.unsaved.Pos, err)
		}
		s.ctx = runCtx
		cancel()
	}
	if s.file != nil {
		if err := s.flushPendingBytes(); err != nil && flushErr == nil {
			flushErr = err
		}
		if err := s.file.Close(); err != nil {
			logCloseFailed(s.path, err)
			if flushErr == nil {
				return err
			}
		}
	}
	return flushErr
}

// flushPendingBytes materializes the append cursor for a reconnect or close.
// These bytes alone are never a committed checkpoint.
func (s *openSegment) flushPendingBytes() error {
	if len(s.pendingBytes) == 0 {
		return nil
	}
	if err := s.r.fenceWrite(s.task, "append"); err != nil {
		return err
	}
	raw := s.pendingBytes
	s.pendingBytes = s.pendingBytes[:0] // A short/failed write must not be retried in place.
	return s.writer.Append(raw, s.pendingEnd)
}

const txnWriteBufferSize = 64 << 10

// appendAsync groups small events in a single transaction into one write.
func (s *openSegment) appendAsync(raw []byte, next binlog.Checkpoint, commit bool) error {
	if len(s.pendingBytes)+len(raw) > txnWriteBufferSize {
		if err := s.flushPendingBytes(); err != nil {
			return err
		}
	}
	if len(raw) >= txnWriteBufferSize || (commit && len(s.pendingBytes) == 0) {
		return s.writer.Append(raw, next)
	}
	if s.pendingBytes == nil {
		s.pendingBytes = make([]byte, 0, txnWriteBufferSize)
	}
	s.pendingBytes = append(s.pendingBytes, raw...)
	s.pendingEnd = next
	if commit {
		return s.flushPendingBytes()
	}
	return nil
}

// appendAndPersist appends and flushes raw. The checkpoint and the OPEN
// catalog row are written only when commit is true (a transaction boundary)
// and the batch window has passed; otherwise the flushed checkpoint is held
// in unsaved. Every event used to write both, so a 20k-event transaction did
// ~28k meta INSERTs (#391).
//
// fsync rides the same boundary: durability is only owed where a checkpoint
// may advance, so non-commit events stay in the page cache and a crash drops
// them back to the last flushed commit — the resume set refetches them.
func (s *openSegment) appendAndPersist(raw []byte, next binlog.Checkpoint, commit bool) error {
	if s.tap != nil {
		s.tap.observeBytes(raw)
	}
	// Group-commit fast path: coalesce multiple committed transactions into one
	// write(2) + one fdatasync(2) for both async mode and batched semi-sync mode.
	// Tests that set checkpointBatchWindow to 0 keep immediate per-commit sync
	// on async runs; batched semi-sync flushes at every wave drain before ACK.
	if s.batchedSemiSync || (!s.task.Source.SemiSync && checkpointBatchWindow > 0) {
		return s.stageGroupCommitBytes(raw, next, commit)
	}
	// A thawed owner reaches here with events it read before it froze.
	if err := s.r.fenceWrite(s.task, "append"); err != nil {
		return err
	}
	if s.task.Source.SemiSync {
		if err := s.writer.Append(raw, next); err != nil {
			return err
		}
	} else if err := s.appendAsync(raw, next, commit); err != nil {
		return err
	}
	// 只有 writer flush 成功后才推进 checkpoint：
	// “已推进 checkpoint” 在语义上等价于“数据已安全落盘”。
	if commit {
		if next.GTIDSet == "" && s.executed != nil {
			next.GTIDSet = s.executed.current()
			if err := s.writer.Append(nil, next); err != nil {
				return err
			}
		}
		if err := s.writer.FlushAndCheckpoint(); err != nil {
			return err
		}
	}
	// pos includes staged async events. The reconnect path materializes
	// them before reusing this cursor; the checkpoint advances after sync.
	s.pos = next.Pos
	if !commit {
		// Inside a transaction: keep the last saved checkpoint, which is
		// behind these bytes. The open-tail reconcile reads them back.
		return nil
	}
	s.unsaved = s.writer.CurrentCheckpoint()
	s.hasUnsaved = true
	if checkpointBatchWindow > 0 && !s.lastSavedAt.IsZero() && time.Since(s.lastSavedAt) < checkpointBatchWindow {
		return nil
	}
	return s.flushCheckpoint()
}

// flushCheckpoint writes the held boundary checkpoint and the OPEN row
// synchronously after draining any in-flight async periodic publish.
func (s *openSegment) flushCheckpoint() error {
	if s.asyncCP != nil {
		if err := s.asyncCP.drainPending(); err != nil {
			return err
		}
	}
	if !s.hasUnsaved || s.writer == nil {
		return nil
	}
	job := checkpointPublishJob{
		task:       s.task,
		checkpoint: s.unsaved,
		diskName:   s.cachedDiskName(s.name),
		path:       s.path,
		startPos:   s.startPos,
		createdAt:  s.createdAt,
		carried:    s.carried,
	}
	if err := publishCheckpointNow(s.r, s.ctx, job); err != nil {
		return err
	}
	s.hasUnsaved = false
	s.unsaved = binlog.Checkpoint{}
	s.lastSavedAt = time.Now()
	return nil
}

// flushCheckpointAsync enqueues a periodic steady-state checkpoint snapshot on
// the background coalesced writer so metadata store latency never stalls ingest.
func (s *openSegment) flushCheckpointAsync() error {
	if s.asyncCP == nil || checkpointBatchWindow == 0 || s.lastSavedAt.IsZero() {
		return s.flushCheckpoint()
	}
	if !s.hasUnsaved || s.writer == nil {
		return nil
	}
	job := checkpointPublishJob{
		task:       s.task,
		checkpoint: s.unsaved,
		diskName:   s.cachedDiskName(s.name),
		path:       s.path,
		startPos:   s.startPos,
		createdAt:  s.createdAt,
		carried:    s.carried,
	}
	if err := s.asyncCP.submit(job); err != nil {
		return err
	}
	s.hasUnsaved = false
	s.unsaved = binlog.Checkpoint{}
	s.lastSavedAt = time.Now()
	return nil
}

func (s *openSegment) asyncCheckpointFatalCh() <-chan struct{} {
	if s == nil || s.asyncCP == nil {
		return nil
	}
	return s.asyncCP.fatal()
}

func (s *openSegment) asyncCheckpointErr() error {
	if s == nil || s.asyncCP == nil {
		return nil
	}
	return s.asyncCP.err()
}

func (s *openSegment) unsavedCheckpointRemaining() time.Duration {
	if s == nil || !s.hasUnsaved || checkpointBatchWindow <= 0 {
		return 0
	}
	if s.lastSavedAt.IsZero() {
		return 0
	}
	rem := checkpointBatchWindow - time.Since(s.lastSavedAt)
	if rem < 0 {
		return 0
	}
	return rem
}

// persistRaw appends raw, preceded by a held format description when the
// segment has no events yet.
func (s *openSegment) persistRaw(raw []byte, next binlog.Checkpoint, commit bool) error {
	payload := raw
	if len(s.pendingFormat) > 0 {
		hasEvents := len(s.pendingBytes) > 0 || (s.tap != nil && s.tap.totalBytes > int64(len(binlogMagic))) || segmentHasEvents(s.path)
		if !hasEvents {
			payload = make([]byte, 0, len(s.pendingFormat)+len(raw))
			payload = append(payload, s.pendingFormat...)
			payload = append(payload, raw...)
		}
		s.pendingFormat = nil
	}
	return s.appendAndPersist(payload, next, commit)
}

// cachedDiskName returns the stint-prefixed disk name for s.name without
// recomputing SourceStintPrefixes on every event.
func (s *openSegment) cachedDiskName(file string) string {
	if s.session == nil {
		return file
	}
	if file == s.diskNameSource && s.diskNameCache != "" {
		return s.diskNameCache
	}
	disk := s.session.diskName(file)
	if file == s.name {
		s.diskNameSource = file
		s.diskNameCache = disk
	}
	return disk
}

// checkpointPos builds a Checkpoint for the current open file without
// formatting the executed GTID string on every non-commit or staged event.
// When commit is true on an immediate-sync path, flushGroupCommit / appendAndPersist
// fills GTIDSet from s.executed lazily right before durability flush.
func (s *openSegment) checkpointPos(pos uint32, includeGTID bool) binlog.Checkpoint {
	if pos == 0 {
		pos = s.pos
	}
	diskFile := s.cachedDiskName(s.name)
	gtid := ""
	if includeGTID && (s.task.Source.SemiSync || checkpointBatchWindow == 0) && !s.batchedSemiSync {
		gtid = s.executed.current()
	}
	cp := binlog.Checkpoint{File: diskFile, Pos: pos, GTIDSet: gtid}
	if s.session != nil && s.session.resumeGTID != "" && s.session.owns(diskFile) {
		clearResumeGTID(s.session.dir)
		s.session.resumeGTID = ""
	}
	return cp
}

// checkpointAt is the checkpoint for file at pos (0 keeps the cursor) with
// the executed set. Reaching a file the session owns clears a pending
// switch resume GTID.
func (s *openSegment) checkpointAt(file string, pos uint32) binlog.Checkpoint {
	if pos == 0 {
		pos = s.pos
	}
	cp := binlog.Checkpoint{File: s.cachedDiskName(file), Pos: pos, GTIDSet: s.executed.current()}
	if s.session != nil && s.session.resumeGTID != "" && s.session.owns(cp.File) {
		clearResumeGTID(s.session.dir)
		s.session.resumeGTID = ""
	}
	return cp
}

// seal closes and seals the open file under owner (a source switch).
func (s *openSegment) seal(owner string) error {
	s.pendingFormat = nil
	if s.file == nil {
		return nil
	}
	if err := s.flushGroupCommit(); err != nil {
		return err
	}
	if err := s.flushPendingBytes(); err != nil {
		return err
	}
	// The last commit held by the batch window was in the store before
	// per-event writes stopped (#391); keep it there before sealing.
	if err := s.flushCheckpoint(); err != nil {
		return err
	}
	path := s.path
	if err := s.file.Close(); err != nil {
		return err
	}
	s.file = nil
	s.writer = nil
	s.tap = nil
	s.path = ""
	return s.r.sealOpenSegmentFile(s.ctx, s.task, path, owner)
}

// rotate moves from the open file to nextFile at nextPos. A real rotate is
// written into the old file first; an artificial one (end_log_pos 0) is
// not. The old file is sealed, discarded when it holds only magic, or
// released when an UPLOADED epoch already covers it. The next-file
// checkpoint is written before the upload and the open.
func (s *openSegment) rotate(logPos uint32, raw []byte, nextFile string, nextPos uint32, artificial bool, sourceServerUUID string) error {
	r, ctx, task := s.r, s.ctx, s.task
	// 真实 rotate 必须先写入旧文件，再封口旧文件并切到新文件。
	// artificial rotate 不写入：它的 CRC 能通过 mysqlbinlog，但字节
	// 不属于源文件，留下后 DurableCursor 会丢掉整段的续传位点。
	sealPos := s.pos
	if artificial {
		if err := s.flushGroupCommit(); err != nil {
			return err
		}
		if err := s.flushPendingBytes(); err != nil {
			return err
		}
		if err := s.flushCheckpoint(); err != nil {
			return err
		}
	}
	if !artificial {
		rotateCheckpoint := s.checkpointAt(s.name, logPos)
		// A rotate is outside any transaction; flush it together with any
		// staged group-commit bytes and publish the boundary checkpoint.
		lastSaved := s.lastSavedAt
		s.lastSavedAt = time.Time{}
		if err := s.persistRaw(raw, rotateCheckpoint, true); err != nil {
			s.lastSavedAt = lastSaved
			return err
		}
		if err := s.flushGroupCommit(); err != nil {
			s.lastSavedAt = lastSaved
			return err
		}
		if err := s.flushCheckpoint(); err != nil {
			s.lastSavedAt = lastSaved
			return err
		}
		sealPos = rotateCheckpoint.Pos
	}
	s.pendingFormat = nil
	tap := s.tap
	s.tap = nil

	if err := s.file.Close(); err != nil {
		return err
	}
	s.file = nil
	// The seal, the next-file checkpoint and the open are one chain update
	// under the chain lock: an evaluator snapshot taken mid-rotate never
	// sees the sealed name on disk while a row still names the open copy
	// (a phantom "on the chain twice" SEGMENT_OVERLAP, h1run9).
	release := func() {}
	if r.chainGate != nil {
		release = r.chainGate.HoldChain(task.ID)
	}
	defer release()
	// Magic only: the file/pos name opened before a 1236 fallback,
	// or a rotate that arrived before any copied event. Sealing it
	// catalogs a segment mysqlbinlog --verify-binlog-checksum rejects.
	discardEmpty := s.path != "" && !segmentHasEvents(s.path)
	var sealed tasks.BinlogFile
	covered := false
	if discardEmpty {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if r.fileMetaStore != nil {
			if deleter, ok := r.fileMetaStore.(interface {
				DeleteBinlogFile(context.Context, string, string, int64) error
			}); ok {
				if err := deleter.DeleteBinlogFile(ctx, task.ID, s.session.diskName(s.name), catalogEpoch(s.path, task.Epoch)); err != nil {
					return tasks.NewMetadataStoreError("delete empty open binlog file", err)
				}
			}
		}
	} else {
		// A takeover copy of an already uploaded epoch ends at the
		// resume cursor. start_pos and end_pos are both that position,
		// and the bytes are the object already in the bucket. Sealing
		// it uploads a second copy and replay lists the source file twice.
		coveredEpoch := catalogEpoch(s.path, task.Epoch)
		var err error
		covered, err = r.coveredByUploadedEpoch(ctx, task.ID, s.session.diskName(s.name), coveredEpoch, s.path, sealPos)
		if err != nil {
			return err
		}
		if covered {
			if task.Epoch > 0 && r.leaseVerifier != nil {
				ok, err := r.leaseVerifier.Verify(ctx, task.ID, task.OwnerWorkerID, task.Epoch)
				if err != nil {
					return err
				}
				if !ok {
					return ErrLeaseEpochMismatch
				}
			}
			if err := r.fenceWrite(task, "release covered open"); err != nil {
				return err
			}
			if err := r.releaseCoveredOpen(ctx, task.ID, s.session.diskName(s.name), s.path, coveredEpoch); err != nil {
				return err
			}
		} else {
			// Record the sealed row before the put. A crash inside the put
			// leaves UPLOAD_FAILED, which the background retry already uploads.
			// The next-file checkpoint is written before the put so a hung
			// upload cannot pin the lease, and a timeout still continues here.
			sealed, err = r.sealLocalFileWithTap(
				ctx,
				task,
				sourceServerUUID,
				s.path,
				s.startPos,
				sealPos,
				s.createdAt,
				time.Now(),
				tap,
			)
			if err != nil {
				return err
			}
		}
	}

	s.name = nextFile
	s.pos = nextPos

	// Record the next file before opening it, and open it before anyone
	// else can read the pair. The checkpoint stays ahead of the create so
	// a crash resumes on the next file instead of beside the sealed one.
	// The upload is after the open and outside the lock: a hung put must
	// not pin the lease, and must not leave "checkpoint on the next file,
	// file not listed" visible for the whole put (#441).
	if r.checkpointStore != nil {
		if err := r.checkpointStore.UpsertCheckpoint(ctx, task.ID, s.checkpointAt(s.name, s.pos)); err != nil {
			return checkpointWriteError(err)
		}
	}
	if err := s.openAt(s.name, s.pos); err != nil {
		return err
	}
	release()
	if !discardEmpty && !covered {
		if s.uploads != nil {
			if err := s.uploads.enqueue(sealed); err != nil {
				return err
			}
		} else if err := r.uploadSealed(ctx, sealed); err != nil {
			return err
		}
	}
	// Run throttled retention cleanup outside HoldChain so catalog paging or
	// object purges never stall evaluator snapshots or rotate lock release.
	if s.initialized && s.dir != "" && s.path != "" {
		if err := r.cleanupTaskBinlogs(ctx, task, s.dir, filepath.Base(s.path), sourceServerUUID, time.Now()); err != nil {
			return err
		}
	}
	s.startPos = s.pos
	s.createdAt = time.Now()
	return nil
}
