package tasks

import (
	"context"

	"binlog_server/internal/healthstore"
)

// FencedTaskStore is a TaskStore that can upsert under a task_leases fence.
// MySQLTaskStore implements it; test fakes may too.
type FencedTaskStore interface {
	TaskStore
	UpsertTaskFenced(ctx context.Context, task Task, owner string, epoch int64) error
}

// TaskRowFenceInput is what a FencedTaskStore read under lock: the
// task_leases row and, when there is none, the stored task row.
type TaskRowFenceInput struct {
	LeaseFound bool
	LeaseOwner string
	LeaseEpoch int64
	// RowFound / RowOwner / RowEpoch are the tasks row; read only when
	// LeaseFound is false.
	RowFound bool
	RowOwner string
	RowEpoch int64
}

// CheckTaskRowFence is the task-row fence (design 0009 §8.4, §24.4) for a
// writer (owner, epoch). A held lease must be exactly the writer's. A
// released lease (owner "") lets the writer converge only when it was
// released at the writer's epoch: a newer released epoch means another
// worker ran the task after it and ended it (FAILED, #421). With no lease
// row the task row decides: it must not name another owner or a newer
// epoch. Every refusal is healthstore.ErrFenced.
func CheckTaskRowFence(in TaskRowFenceInput, owner string, epoch int64) error {
	switch {
	case in.LeaseFound && in.LeaseOwner != "":
		if in.LeaseOwner == owner && in.LeaseEpoch == epoch {
			return nil
		}
	case in.LeaseFound:
		if in.LeaseEpoch == epoch {
			return nil
		}
	case !in.RowFound || in.RowEpoch <= 0 || in.RowOwner == "":
		return nil
	case in.RowOwner == owner && in.RowEpoch == epoch:
		return nil
	}
	return healthstore.ErrFenced
}

// LeaseView reads the lease row as stored (including released/expired).
// Used by TaskFacts to cross-check the task row against task_leases (#360).
type LeaseView interface {
	ViewLease(ctx context.Context, taskID string) (owner string, epoch int64, present bool, err error)
}

// persistTaskFencedLocked is persistTaskLocked gated by (owner, epoch) on
// stores that implement FencedTaskStore. Caller holds s.mu.
func (s *Scheduler) persistTaskFencedLocked(task Task, owner string, epoch int64) error {
	if s.store == nil || owner == "" || epoch <= 0 {
		return s.persistTaskLocked(task)
	}
	fs, ok := s.store.(FencedTaskStore)
	if !ok {
		return s.persistTaskLocked(task)
	}
	current := s.persisted[task.ID]
	current.gen++
	current.task = task
	s.persisted[task.ID] = current
	gen := current.gen
	snapshot := task
	fenceOwner, fenceEpoch := owner, epoch
	for {
		batch := s.detachPendingEventsLocked()
		s.mu.Unlock()
		s.writeEventBatch(batch)
		ctx, cancel := s.withWriteTimeout(context.Background())
		err := fs.UpsertTaskFenced(ctx, snapshot, fenceOwner, fenceEpoch)
		var rowGen int64
		rowGenOK := false
		if err == nil {
			if reader, ok := s.store.(rowGenerationReader); ok {
				if g, gerr := reader.TaskRowGeneration(ctx, snapshot.ID); gerr == nil {
					rowGen = g
					rowGenOK = true
				}
			}
		}
		cancel()
		s.mu.Lock()
		if rowGenOK {
			snapshot.RowGeneration = rowGen
			snapshot.RowGenerationKnown = true
		}
		if err != nil {
			s.notePersistFailureLocked(task.ID, snapshot.State, err)
			return err
		}
		s.notePersistedLocked(task.ID)
		latest, ok := s.persisted[task.ID]
		if !ok {
			return nil
		}
		if latest.gen == gen {
			latest.published = gen
			latest.task.RowGeneration = snapshot.RowGeneration
			latest.task.RowGenerationKnown = snapshot.RowGenerationKnown
			s.persisted[task.ID] = latest
			s.restorePublishedTaskLocked(snapshot)
			if rowGenOK {
				s.noteRowGenerationLocked(snapshot.ID, rowGen)
			}
			return nil
		}
		if latest.task.Epoch > 0 && latest.task.Epoch != fenceEpoch {
			return nil
		}
		gen = latest.gen
		snapshot = latest.task
	}
}
