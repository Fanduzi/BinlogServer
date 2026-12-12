package tasks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
)

func (b *findingBook) trackInflightLocked(batch []findingOp) {
	if len(batch) == 0 {
		return
	}
	if b.inflight == nil {
		b.inflight = make(map[findingKey]int, len(batch))
	}
	for _, op := range batch {
		if !op.resolve {
			key := findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject}
			b.inflight[key]++
		}
	}
}

func (b *findingBook) untrackInflightLocked(batch []findingOp) {
	for _, op := range batch {
		if !op.resolve {
			key := findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject}
			if b.inflight[key] <= 1 {
				delete(b.inflight, key)
			} else {
				b.inflight[key]--
			}
		}
	}
}

// snapshotUnsavedOpen captures locally open findings that are queued or
// currently being flushed to the store before a store read begins, closing the
// window where a flush commits after the store read starts and clears pending
// before the post-read merge runs.
func (b *findingBook) snapshotUnsavedOpen(taskID string) []Finding {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 && len(b.inflight) == 0 {
		return nil
	}
	seen := make(map[findingKey]struct{}, len(b.pending)+len(b.inflight))
	var out []Finding
	addKey := func(key findingKey) {
		if taskID != "" && key.task != taskID {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		if f, ok := b.open[key]; ok {
			seen[key] = struct{}{}
			out = append(out, f)
		}
	}
	for key := range b.inflight {
		addKey(key)
	}
	for _, op := range b.pending {
		if op.resolve {
			continue
		}
		addKey(findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject})
	}
	return out
}

// localOpenForMerge returns in-memory open findings to merge with a store read.
// When storeOK is true, only unsaved or in-flight local writes (including any
// captured in preUnsaved before the store read that remain open locally) are
// merged so rows closed by another node are not resurrected from a startup snapshot.
func (b *findingBook) localOpenForMerge(taskID string, storeOK bool, preUnsaved []Finding) []Finding {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !storeOK {
		out := make([]Finding, 0, len(b.open))
		for k, f := range b.open {
			if taskID == "" || k.task == taskID {
				out = append(out, f)
			}
		}
		return out
	}
	if len(b.pending) == 0 && len(b.inflight) == 0 && len(preUnsaved) == 0 {
		return nil
	}
	seen := make(map[findingKey]struct{}, len(b.pending)+len(b.inflight)+len(preUnsaved))
	var out []Finding
	addKey := func(key findingKey) {
		if taskID != "" && key.task != taskID {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		if f, ok := b.open[key]; ok {
			seen[key] = struct{}{}
			out = append(out, f)
		}
	}
	for _, f := range preUnsaved {
		addKey(findingKey{f.TaskID, f.Kind, f.Subject})
	}
	for key := range b.inflight {
		addKey(key)
	}
	for _, op := range b.pending {
		if op.resolve {
			continue
		}
		addKey(findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject})
	}
	return out
}

func (b *findingBook) localOpenCounts(storeOK bool, preUnsaved []Finding) map[string]int {
	out := make(map[string]int)
	for _, f := range b.localOpenForMerge("", storeOK, preUnsaved) {
		out[f.TaskID]++
	}
	return out
}

func (b *findingBook) forgetSyncedManaged(reg health.Registry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.open {
		if reg[health.Kind(k.kind)].Managed && !b.hasUnsavedOpenLocked(k) {
			delete(b.open, k)
		}
	}
}

func (b *findingBook) hasUnsavedOpenLocked(key findingKey) bool {
	if b.inflight[key] > 0 {
		return true
	}
	for _, op := range b.pending {
		if !op.resolve && (findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject}) == key {
			return true
		}
	}
	return false
}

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

func (s *Scheduler) claimClusterRead() (*healthRead, bool) {
	s.healthReadMu.Lock()
	defer s.healthReadMu.Unlock()
	if s.clusterReadCur != nil {
		return s.clusterReadCur, false
	}
	rd := &healthRead{done: make(chan struct{})}
	s.clusterReadCur = rd
	return rd, true
}

func (s *Scheduler) clearClusterRead(rd *healthRead) {
	s.healthReadMu.Lock()
	defer s.healthReadMu.Unlock()
	if s.clusterReadCur == rd {
		s.clusterReadCur = nil
	}
}

// boundedStoreListFindings bounds open _cluster store reads to healthReadBudget
// with at most one store read in flight (at max API limit 1000 so callers with
// larger limits never get truncated by a smaller concurrent caller's limit).
func (s *Scheduler) boundedStoreListFindings(ctx context.Context, store FindingStore, taskID string, includeResolved bool, limit int) ([]Finding, error) {
	if taskID != ClusterFindingTask || includeResolved {
		return store.ListFindings(ctx, taskID, includeResolved, limit)
	}
	rd, owner := s.claimClusterRead()
	if owner {
		go func() {
			rctx, cancel := context.WithTimeout(context.Background(), healthReadBudget)
			rd.open, rd.err = store.ListFindings(rctx, taskID, false, 1000)
			cancel()
			s.clearClusterRead(rd)
			close(rd.done)
		}()
	}
	t := time.NewTimer(healthReadBudget)
	defer t.Stop()
	select {
	case <-rd.done:
		if errors.Is(rd.err, context.DeadlineExceeded) {
			return nil, errHealthReadTimeout
		}
		return rd.open, rd.err
	case <-t.C:
		return nil, errHealthReadTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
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

func (e *Evaluator) unsavedSnapshot() map[string][]health.Finding {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string][]health.Finding, len(e.unsaved))
	for id, u := range e.unsaved {
		out[id] = append([]health.Finding(nil), u.open...)
	}
	return out
}

// allOpenManagedFindings returns every open managed finding from a standalone
// separate health store in one bulk read (plus unsaved in-memory overrides).
func (e *Evaluator) allOpenManagedFindings(ctx context.Context) ([]Finding, error) {
	unsaved := e.unsavedSnapshot()

	type bulkOpenLister interface {
		ListAllOpenFindings(context.Context) ([]health.Finding, error)
	}
	var lister bulkOpenLister
	if bl, ok := e.cfg.Store.(bulkOpenLister); ok {
		lister = bl
	} else if w, ok := e.cfg.Store.(interface{ Unwrap() healthstore.Store }); ok {
		if bl, ok := w.Unwrap().(bulkOpenLister); ok {
			lister = bl
		}
	}

	var out []Finding
	appendHealth := func(items []health.Finding) {
		for _, f := range items {
			out = append(out, Finding{TaskID: f.TaskID, Kind: FindingKind(f.Kind), Subject: f.Subject, Severity: FindingSeverity(f.Severity),
				Detail: f.Detail, FirstSeen: f.FirstSeen, LastSeen: f.LastSeen, Count: 1})
		}
	}
	if lister != nil {
		all, err := lister.ListAllOpenFindings(ctx)
		if err != nil {
			for _, list := range unsaved {
				appendHealth(list)
			}
			return out, err
		}
		for _, f := range all {
			if _, overridden := unsaved[f.TaskID]; overridden {
				continue
			}
			appendHealth([]health.Finding{f})
		}
		for _, list := range unsaved {
			appendHealth(list)
		}
		return out, nil
	}
	var firstErr error
	for _, t := range e.s.ListTasks() {
		managed, err := e.openManagedFindings(ctx, t.ID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out = append(out, managed...)
	}
	return out, firstErr
}

// standaloneOpenFindingCounts counts the deduplicated union of in-memory,
// legacy-file, and standalone health-store open findings in O(1) file reads.
func (s *Scheduler) standaloneOpenFindingCounts(ctx context.Context, store FindingStore, openKeys map[findingKey]struct{}, e *Evaluator) (map[string]int, error) {
	var firstErr error
	if store != nil {
		open, err := store.ListOpenFindings(ctx, 0)
		if err != nil && !errors.Is(err, ErrFindingStoreAbsent) {
			firstErr = err
		}
		for _, f := range open {
			openKeys[findingKey{f.TaskID, f.Kind, f.Subject}] = struct{}{}
		}
	}
	managed, err := e.allOpenManagedFindings(ctx)
	if err != nil && firstErr == nil {
		firstErr = err
	}
	for _, f := range managed {
		openKeys[findingKey{f.TaskID, f.Kind, f.Subject}] = struct{}{}
	}
	out := make(map[string]int)
	for key := range openKeys {
		out[key.task]++
	}
	return out, firstErr
}
