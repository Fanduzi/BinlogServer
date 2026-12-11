package tasks

import (
	"context"
	"sync"
	"time"

	"binlog_server/internal/binlog"
)

// MemoryCheckpointStore keeps each task's latest checkpoint in memory when no
// metadata database is configured. It satisfies both CheckpointReader and
// replication.CheckpointStore so standalone mode reports per-task checkpoint
// metrics and exposes checkpoint state immediately after a disk-backed restart.
type MemoryCheckpointStore struct {
	mu          sync.RWMutex
	checkpoints map[string]binlog.Checkpoint
}

// NewMemoryCheckpointStore returns an empty in-memory checkpoint store.
func NewMemoryCheckpointStore() *MemoryCheckpointStore {
	return &MemoryCheckpointStore{
		checkpoints: make(map[string]binlog.Checkpoint),
	}
}

// UpsertCheckpoint records the latest checkpoint for taskID, stamping UpdatedAt
// with UTC now when the caller left it zero.
func (s *MemoryCheckpointStore) UpsertCheckpoint(_ context.Context, taskID string, checkpoint binlog.Checkpoint) error {
	if s == nil || taskID == "" {
		return nil
	}
	if checkpoint.UpdatedAt.IsZero() {
		checkpoint.UpdatedAt = time.Now().UTC()
	}
	s.mu.Lock()
	if s.checkpoints == nil {
		s.checkpoints = make(map[string]binlog.Checkpoint)
	}
	s.checkpoints[taskID] = checkpoint
	s.mu.Unlock()
	return nil
}

// LoadCheckpoint returns the most recently stored checkpoint for taskID.
func (s *MemoryCheckpointStore) LoadCheckpoint(_ context.Context, taskID string) (binlog.Checkpoint, bool, error) {
	if s == nil || taskID == "" {
		return binlog.Checkpoint{}, false, nil
	}
	s.mu.RLock()
	cp, ok := s.checkpoints[taskID]
	s.mu.RUnlock()
	if !ok {
		return binlog.Checkpoint{}, false, nil
	}
	return cp, true, nil
}
