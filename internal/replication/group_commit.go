package replication

import (
	"errors"
	"time"

	"binlog_server/internal/binlog"
)

// Async group-commit coalescing limits: multiple committed transactions are
// buffered and persisted with one write(2) + one fdatasync(2). Persisted
// checkpoints still advance strictly after fdatasync succeeds.
const (
	groupCommitMaxBytes = 2 << 20
	groupCommitMaxDelay = 5 * time.Millisecond
)

// errGroupCommitFlushDue signals that a short wait for additional commits
// elapsed so the caller should flush staged commits instead of entering the
// 2s idle poll path.
var errGroupCommitFlushDue = errors.New("group commit flush due")

func (s *openSegment) hasStagedCommits() bool {
	return s != nil && s.stagedCommit != nil
}

func (s *openSegment) groupCommitRemaining() time.Duration {
	if s == nil || s.stagedCommit == nil {
		return 0
	}
	if len(s.pendingBytes) >= groupCommitMaxBytes || s.firstStagedCommitAt.IsZero() {
		return 0
	}
	elapsed := time.Since(s.firstStagedCommitAt)
	if elapsed >= groupCommitMaxDelay {
		return 0
	}
	rem := groupCommitMaxDelay - elapsed
	if rem < time.Millisecond {
		return time.Millisecond
	}
	return rem
}

// flushGroupCommit writes all staged bytes and runs a single fdatasync(2),
// advancing s.unsaved strictly after the sync succeeds.
func (s *openSegment) flushGroupCommit() error {
	if s == nil || s.writer == nil {
		return nil
	}
	if len(s.pendingBytes) == 0 && s.stagedCommit == nil {
		return nil
	}
	if err := s.r.fenceWrite(s.task, "append"); err != nil {
		return err
	}
	hadCommit := s.stagedCommit != nil
	target := s.pendingEnd
	if hadCommit {
		target = *s.stagedCommit
	}
	raw := s.pendingBytes
	s.pendingBytes = s.pendingBytes[:0] // A short/failed write must not be retried in place.
	s.stagedCommit = nil
	s.firstStagedCommitAt = time.Time{}

	if hadCommit {
		if err := s.writer.AppendAndSync(raw, target); err != nil {
			return err
		}
		checkpoint := s.writer.CurrentCheckpoint()
		s.unsaved = &checkpoint
		if checkpointBatchWindow == 0 || s.lastSavedAt.IsZero() || time.Since(s.lastSavedAt) >= checkpointBatchWindow {
			return s.flushCheckpoint()
		}
		return nil
	}
	return s.writer.Append(raw, target)
}

func (s *openSegment) stageGroupCommitBytes(raw []byte, next binlog.Checkpoint, commit bool) error {
	if err := s.r.fenceWrite(s.task, "append"); err != nil {
		return err
	}
	// Stream large uncommitted events directly without copying into pendingBytes.
	// Flush any prior staged batch first so file write order is preserved.
	if !commit && len(raw) >= txnWriteBufferSize {
		if s.stagedCommit != nil {
			if err := s.flushGroupCommit(); err != nil {
				return err
			}
		} else if err := s.flushPendingBytes(); err != nil {
			return err
		}
		if err := s.writer.Append(raw, next); err != nil {
			return err
		}
		s.pos = next.Pos
		return nil
	}
	// If we are inside a multi-MB uncommitted transaction with no prior staged
	// commit, write out the buffer before it exceeds groupCommitMaxBytes so
	// memory stays bounded. If a prior commit is staged, flush the group first.
	if len(s.pendingBytes)+len(raw) > groupCommitMaxBytes && len(s.pendingBytes) > 0 {
		if s.stagedCommit != nil {
			if err := s.flushGroupCommit(); err != nil {
				return err
			}
		} else if err := s.flushPendingBytes(); err != nil {
			return err
		}
	}
	if s.pendingBytes == nil {
		s.pendingBytes = make([]byte, 0, txnWriteBufferSize)
	}
	s.pendingBytes = append(s.pendingBytes, raw...)
	s.pendingEnd = next
	s.pos = next.Pos
	if !commit {
		return nil
	}
	cp := next
	s.stagedCommit = &cp
	if s.firstStagedCommitAt.IsZero() {
		s.firstStagedCommitAt = time.Now()
	}
	// Flush immediately on the very first commit of the run (lastSavedAt zero)
	// so cold-start checkpoint visibility is immediate, or once the batch hits
	// its byte/time cap.
	if s.lastSavedAt.IsZero() || len(s.pendingBytes) >= groupCommitMaxBytes || time.Since(s.firstStagedCommitAt) >= groupCommitMaxDelay {
		return s.flushGroupCommit()
	}
	return nil
}
