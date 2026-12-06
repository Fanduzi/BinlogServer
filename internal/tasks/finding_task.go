package tasks

import (
	"context"
	"errors"
	"fmt"

	"binlog_server/internal/healthstore"
)

// notePersistFailureLocked records that the store does not hold this task's
// latest state. Caller holds s.mu.
func (s *Scheduler) notePersistFailureLocked(id string, state State, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, ErrStaleTaskWrite) || errors.Is(err, healthstore.ErrFenced) {
		// The store's fence says another epoch owns the row now; its row wins
		// and there is nothing of ours left to republish (#360 / P2-6a).
		if _, ok := s.unpublished[id]; ok {
			delete(s.unpublished, id)
			s.SignalSuccess(id, FindingTaskPersistFailed, "")
		}
		return
	}
	s.unpublished[id] = struct{}{}
	s.SignalFailure(Finding{
		TaskID:   id,
		Kind:     FindingTaskPersistFailed,
		Severity: FindingCritical,
		Detail:   fmt.Sprintf("state %s not written to metadata store: %v", state, err),
	})
}

// dropUnpublishedLocked forgets a pending republish: this process has
// nothing left to publish for the task (its lease epoch was handed off).
// Caller holds s.mu.
func (s *Scheduler) dropUnpublishedLocked(id string) {
	if _, ok := s.unpublished[id]; !ok {
		return
	}
	delete(s.unpublished, id)
	s.SignalSuccess(id, FindingTaskPersistFailed, "")
}

// staleStoppedRow: the shared row is STOPPED with desired RUN and no ask
// newer than the one this run opened, and it names another owner/epoch
// than this run holds. Only a lost owner's late write looks like that (a
// Stop writes desired STOP, or STOPPING first) (#425, design §24.14).
func staleStoppedRow(stored, current Task, openedSpec int64) bool {
	if stored.State != StateStopped || stored.DesiredRun != TaskDesiredRun || stored.SpecRevision > openedSpec {
		return false
	}
	if current.OwnerWorkerID == "" || current.Epoch <= 0 {
		return false
	}
	return stored.OwnerWorkerID != current.OwnerWorkerID || stored.Epoch != current.Epoch
}

// notePersistedLocked clears the condition after a successful row write.
// Caller holds s.mu.
func (s *Scheduler) notePersistedLocked(id string) {
	if _, ok := s.unpublished[id]; !ok {
		return
	}
	delete(s.unpublished, id)
	s.SignalSuccess(id, FindingTaskPersistFailed, "")
}

// republishUnpublished writes the current in-memory row of every task whose
// last write failed. persistTaskLocked keeps the newest snapshot, so this
// never writes an older state over a newer one from this process.
func (s *Scheduler) republishUnpublished() {
	s.replayRefusedEvents()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store == nil || len(s.unpublished) == 0 {
		return
	}
	ids := make([]string, 0, len(s.unpublished))
	for id := range s.unpublished {
		ids = append(ids, id)
	}
	for _, id := range ids {
		task, ok := s.tasks[id]
		if !ok {
			delete(s.unpublished, id)
			s.SignalSuccess(id, FindingTaskPersistFailed, "")
			continue
		}
		// This process already gave the epoch up and the in-memory copy is
		// the unclaimable yield (STOPPED, desired RUN, no owner). Publishing
		// it skips the fence because the owner is empty and leaves a row
		// nobody claims (#454). The last successful row stays as it was.
		if s.yielded[id] && claimableStoppedRun(task) {
			delete(s.unpublished, id)
			s.SignalSuccess(id, FindingTaskPersistFailed, "")
			continue
		}
		// Errors are recorded by the persist itself. A row that names an
		// owner is written under that (owner, epoch) fence: once another
		// worker claimed the task the store refuses it (ErrStaleTaskWrite)
		// and the pending republish is dropped (#425, design §24.14).
		if err := s.persistTaskFencedLocked(task, task.OwnerWorkerID, task.Epoch); err != nil {
			continue
		}
	}
}

// maxRefusedEvents bounds the replay buffer; older events beyond it are
// dropped and their EVENT_PERSIST_FAILED finding stays open.
const maxRefusedEvents = 10000

func (s *Scheduler) keepRefusedEvent(e TaskEvent) {
	s.refusedMu.Lock()
	defer s.refusedMu.Unlock()
	if len(s.refusedEvents) >= maxRefusedEvents {
		s.refusedEvents = s.refusedEvents[1:]
	}
	s.refusedEvents = append(s.refusedEvents, e)
}

// replayRefusedEvents writes refused events again, oldest first, and stops at
// the first refusal so they keep their order. A finding resolves once no
// refused event of that task and type is left.
func (s *Scheduler) replayRefusedEvents() {
	store := s.eventStore
	if store == nil {
		return
	}
	// Held for the pass (each write is bounded) so a concurrent refusal or a
	// full-buffer trim cannot shift what was written.
	s.refusedMu.Lock()
	written := 0
	for _, e := range s.refusedEvents {
		ctx, cancel := withTimeout(context.Background(), s.internalWriteTimeout)
		err := store.AppendEvent(ctx, e)
		cancel()
		if err != nil {
			break
		}
		written++
	}
	done := append([]TaskEvent(nil), s.refusedEvents[:written]...)
	s.refusedEvents = s.refusedEvents[written:]
	left := make(map[[2]string]bool, len(s.refusedEvents))
	for _, e := range s.refusedEvents {
		left[[2]string{e.TaskID, e.Type}] = true
	}
	s.refusedMu.Unlock()
	for _, e := range done {
		if !left[[2]string{e.TaskID, e.Type}] {
			s.SignalSuccess(e.TaskID, FindingEventPersistFailed, e.Type)
		}
	}
}

// appendManagedFindings merges standalone evaluator findings for taskID into
// local, skipping the missing-schema case already reported on _cluster.
func (s *Scheduler) appendManagedFindings(ctx context.Context, taskID string, local []Finding) ([]Finding, error) {
	e := s.healthEval.Load()
	if e == nil {
		return local, nil
	}
	managed, err := e.openManagedFindings(ctx, taskID)
	if err != nil {
		if taskID == ClusterFindingTask && e.cfg.Cluster && errors.Is(err, healthstore.ErrSchemaAbsent) {
			return local, nil
		}
		return local, fmt.Errorf("managed findings of task %s unreadable: %w", taskID, err)
	}
	return append(local, managed...), nil
}

// addManagedFindingCounts adds open findings from a separate standalone health
// store so task.open_findings counts match ListFindings.
func (s *Scheduler) addManagedFindingCounts(ctx context.Context, openKeys map[findingKey]struct{}, out map[string]int) error {
	e := s.healthEval.Load()
	if e == nil || !e.separateLegacyStore() {
		return nil
	}
	var firstErr error
	for _, t := range s.ListTasks() {
		managed, err := e.openManagedFindings(ctx, t.ID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, f := range managed {
			key := findingKey{f.TaskID, f.Kind, f.Subject}
			if _, dup := openKeys[key]; !dup {
				openKeys[key] = struct{}{}
				out[f.TaskID]++
			}
		}
	}
	return firstErr
}
