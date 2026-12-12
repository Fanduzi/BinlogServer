package tasks

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"time"
)

func (s *Scheduler) renewLeaseLoop(ctx context.Context, id, workerID string, epoch int64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("lease renew loop panic task=%s worker=%s epoch=%d panic=%v stack=%s", id, workerID, epoch, r, debug.Stack())
			s.mu.Lock()
			s.yieldForResumeLocked(id, epoch, "TASK_LEASE_RENEW_PANIC", fmt.Sprintf("lease renew loop panic: %v", r))
			s.mu.Unlock()
		}
	}()

	s.markHealthDirty(id, ReasonLeaseAcquired) // the holder evaluates its task (design §5.2)
	ticker := time.NewTicker(s.leaseRenewInterval)
	defer ticker.Stop()

	// Step 1: 正常续租时保持/恢复 RUNNING。
	var degradedSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		leaseCtx, cancel := s.withLeaseTimeout(ctx)
		renewSentAt := time.Now()
		ok, err := s.leaseManager.Renew(leaseCtx, id, workerID, epoch, renewSentAt, s.leaseTTL)
		cancel()
		if err == nil && ok {
			s.leaseClock.Confirm(id, epoch, renewSentAt, s.leaseTTL)
			if !degradedSince.IsZero() {
				// 从降级状态恢复后，清空降级计时并收敛回 RUNNING。
				degradedSince = time.Time{}
				s.mu.Lock()
				logTransitionPersistError(id, StateRunning, s.markLeaseRenewedLocked(id))
				s.mu.Unlock()
			}
			continue
		}

		if err == nil && !ok {
			// lease 被抢占/丢失：立刻停掉本 epoch 的 dump，避免双写同一任务。
			// #346: when another owner or a newer epoch is on the row, stop the
			// dump on this tick and yield in memory only; writing STOPPING or
			// STOPPED there would stop the new owner's dump.
			// A lease that was only released or expired, with no new owner,
			// keeps desired RUN so the next claim can resume (§29).
			s.mu.Lock()
			if s.rowTakenOverLocked(id, workerID, epoch) {
				s.yieldLostLeaseLocked(id, epoch)
			} else {
				s.yieldForResumeLocked(id, epoch, "TASK_LEASE_LOST", "lease lost")
			}
			s.mu.Unlock()
			return
		}

		if ctx.Err() != nil {
			// The run is ending (cancelled): a renew error from that is not
			// a degraded lease, and writing LEASE_DEGRADED would cover the
			// state the run ended in (a FAILED row, #421).
			return
		}

		// Step 2: 续租报错进入 LEASE_DEGRADED，并开始 grace 计时。
		now := time.Now()
		s.mu.Lock()
		logTransitionPersistError(id, StateLeaseDegraded, s.markLeaseDegradedLocked(id, err.Error(), now))
		s.mu.Unlock()

		if degradedSince.IsZero() {
			degradedSince = now
		}
		// Step 3: 超过 grace 仍不可续租，停掉本 epoch 的 dump。期望保持 RUN（§29）。
		if now.Sub(degradedSince) >= s.leaseGrace {
			s.mu.Lock()
			s.yieldForResumeLocked(id, epoch, "TASK_LEASE_GRACE_EXCEEDED", "lease renew grace exceeded")
			s.mu.Unlock()
			return
		}
	}
}

// leaseHold is one epoch this process still has to release.
type leaseHold struct {
	owner string
	epoch int64
}

// yieldForResumeLocked ends this epoch's dump without writing desired STOP.
// The run exit releases the epoch. An operator Stop or a stop already in
// progress still finishes through failSafeStopLocked. FAILED is left alone.
// Caller holds s.mu. (§29)
func (s *Scheduler) yieldForResumeLocked(id string, epoch int64, eventType, message string) {
	s.leaseClock.Lose(id, epoch)
	task, ok := s.tasks[id]
	if !ok || task.State == StateFailed {
		return
	}
	if task.DesiredRun == TaskDesiredStop || task.State == StateStopping || task.State == StateStopped {
		logTransitionPersistError(id, StateStopping, s.failSafeStopLocked(id, eventType, message))
		return
	}
	if task.Epoch != epoch && task.Epoch != 0 {
		return
	}
	s.markHealthDirty(id, ReasonLeaseLost)
	if cancel, ok := s.cancels[id]; ok {
		cancel()
		delete(s.cancels, id)
	}
	if task.State != StateLeaseDegraded {
		task.State = StateLeaseDegraded
		task.UpdatedAt = time.Now()
	}
	task.LastError = message
	s.tasks[id] = task
	if s.yieldRelease == nil {
		s.yieldRelease = map[string]leaseHold{}
	}
	owner := task.OwnerWorkerID
	if owner == "" {
		owner = s.clusterWorkerID
	}
	s.yieldRelease[id] = leaseHold{owner: owner, epoch: epoch}
	if s.yielded == nil {
		s.yielded = map[string]bool{}
	}
	s.yielded[id] = true
	s.appendEventLocked(id, eventType, message, "")
	s.flushPendingEventsLocked()
}

// yieldFencedEpochLocked records a WRITE_FENCED append when no other owner
// holds the lease or the task row (#454, design §29.10). Desired stays RUN.
// The observed state stays claimable: LEASE_DEGRADED, or RETRY_BACKOFF when
// the run was already there. The run exit releases this epoch and does not
// call markStoppedLocked. Caller holds s.mu. Returns false when this epoch
// is already an operator Stop or FAILED, so the caller finishes that path.
func (s *Scheduler) yieldFencedEpochLocked(id string, task Task, epoch int64, message string) bool {
	if task.State == StateFailed || task.DesiredRun == TaskDesiredStop || task.State == StateStopping {
		return false
	}
	s.leaseClock.Lose(id, epoch)
	s.markHealthDirty(id, ReasonLeaseLost)
	if task.State != StateLeaseDegraded && task.State != StateRetryBackoff {
		task.State = StateLeaseDegraded
		task.UpdatedAt = time.Now()
	}
	task.LastError = message
	s.tasks[id] = task
	if s.yieldRelease == nil {
		s.yieldRelease = map[string]leaseHold{}
	}
	if _, ok := s.yieldRelease[id]; !ok {
		owner := task.OwnerWorkerID
		if owner == "" {
			owner = s.clusterWorkerID
		}
		if epoch <= 0 {
			epoch = task.Epoch
		}
		s.yieldRelease[id] = leaseHold{owner: owner, epoch: epoch}
	}
	if s.yielded == nil {
		s.yielded = map[string]bool{}
	}
	s.yielded[id] = true
	s.appendEventLocked(id, "TASK_LEASE_YIELDED", "runner stopped; lease epoch fenced, no new owner", message)
	s.flushPendingEventsLocked()
	return true
}

// successorOwnsLocked reports that another owner or a newer epoch already
// holds the task row or the lease. A read error is not a successor: the
// epoch stays claimable instead of being stored as STOPPED (#454). Caller
// holds s.mu; it is released during the reads.
func (s *Scheduler) successorOwnsLocked(id, owner string, epoch int64) bool {
	if s.rowTakenOverLocked(id, owner, epoch) {
		return true
	}
	view, ok := s.leaseManager.(LeaseView)
	if !ok || owner == "" || epoch <= 0 {
		return false
	}
	s.mu.Unlock()
	ctx, cancel := s.withLeaseTimeout(context.Background())
	leaseOwner, leaseEpoch, present, err := view.ViewLease(ctx, id)
	cancel()
	s.mu.Lock()
	if err != nil || !present || leaseOwner == "" || leaseEpoch <= 0 {
		return false
	}
	return leaseOwner != owner || leaseEpoch > epoch
}

// yieldLostLeaseLocked stops this worker's run after its lease epoch was lost.
// Only memory changes; the task row belongs to the new owner. Caller holds s.mu.
func (s *Scheduler) yieldLostLeaseLocked(id string, epoch int64) {
	s.leaseClock.Lose(id, epoch)
	s.dropUnpublishedLocked(id)
	s.markHealthDirty(id, ReasonLeaseLost)
	task, ok := s.tasks[id]
	if !ok {
		return
	}
	if cancel, ok := s.cancels[id]; ok {
		cancel()
		delete(s.cancels, id)
	}
	if task.Epoch != epoch {
		return
	}
	if marker, ok := s.pendingDumps[id]; ok && marker.Held && marker.Epoch > epoch {
		delete(s.pendingDumps, id)
	}
	task.State = StateStopped
	task.OwnerWorkerID = ""
	task.Epoch = 0
	task.RunID = ""
	task.UpdatedAt = time.Now()
	s.tasks[id] = task
	s.appendEventLocked(id, "TASK_LEASE_LOST", "lease lost; dump stopped, row left to the new owner", "")
	s.flushPendingEventsLocked()
}

// rowTakenOverLocked reports that the stored task row names another owner or
// a newer epoch than owner/epoch: the epoch is the fencing token, and a
// worker that lost it must not write the row. A read error is not a takeover.
// Caller holds s.mu; it is released during the read.
func (s *Scheduler) rowTakenOverLocked(id, owner string, epoch int64) bool {
	if s.store == nil || owner == "" || epoch <= 0 {
		return false
	}
	store := s.store
	s.mu.Unlock()
	row, err := s.readStoredTask(store, id)
	s.mu.Lock()
	if err != nil {
		return false
	}
	return rowTakenOver(row, owner, epoch)
}

func rowTakenOver(row Task, owner string, epoch int64) bool {
	if row.OwnerWorkerID == "" || row.Epoch <= 0 {
		return false
	}
	return row.OwnerWorkerID != owner || row.Epoch > epoch
}

// confirmHeldLeaseLocked renews a lease this worker already holds before a
// run starts without Acquire, so the run's write fence starts fresh. A failed
// renew leaves the clock as it is: the run's first write is then refused as a
// lease handoff (ADR 0009 P2-6). Caller holds s.mu; only with a lease clock.
func (s *Scheduler) confirmHeldLeaseLocked(id, owner string, epoch int64) {
	if s.leaseClock == nil || s.leaseManager == nil || owner == "" || epoch <= 0 {
		return
	}
	ctx, cancel := s.withLeaseTimeout(context.Background())
	defer cancel()
	sentAt := time.Now()
	ok, err := s.leaseManager.Renew(ctx, id, owner, epoch, sentAt, s.leaseTTL)
	if err == nil && ok {
		s.leaseClock.Confirm(id, epoch, sentAt, s.leaseTTL)
	}
}

// releaseRunLeaseBeforeDoneLocked releases an exiting run's lease while s.runs
// still marks the run active (and before done is closed), unlocking s.mu across
// the lease RPC so a back-to-back StartTask cannot acquire the same unexpired
// epoch and have this exiting run release it afterwards.
func (s *Scheduler) releaseRunLeaseBeforeDoneLocked(id, owner string, epoch int64) {
	if s.leaseManager == nil || owner == "" || epoch <= 0 {
		return
	}
	s.mu.Unlock()
	s.releaseTaskLease(id, owner, epoch)
	s.mu.Lock()
}

func (s *Scheduler) isActiveRunLease(taskID, owner string, epoch int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	done, open := s.runs[taskID]
	if !open || isClosed(done) {
		return false
	}
	cur, ok := s.tasks[taskID]
	return ok && cur.OwnerWorkerID == owner && cur.Epoch == epoch
}

// flushPendingRelease resolves a failed prior lease release for taskID before
// any acquisition or held-lease reuse for that task, so a queued release cannot
// later revoke a reused epoch.
func (s *Scheduler) flushPendingRelease(taskID string) error {
	if s.leaseManager == nil || taskID == "" {
		return nil
	}
	s.pendingMu.Lock()
	rel, ok := s.pendingRelease[taskID]
	s.pendingMu.Unlock()
	if !ok {
		return nil
	}
	if s.isActiveRunLease(taskID, rel.owner, rel.epoch) {
		s.pendingMu.Lock()
		if cur, exists := s.pendingRelease[taskID]; exists && cur == rel {
			delete(s.pendingRelease, taskID)
		}
		s.pendingMu.Unlock()
		return nil
	}
	ctx, cancel := s.withLeaseTimeout(context.Background())
	released, err := s.leaseManager.Release(ctx, taskID, rel.owner, rel.epoch)
	cancel()
	if err != nil {
		log.Printf("lease release retry failed before start task=%s owner=%s epoch=%d err=%v", taskID, rel.owner, rel.epoch, err)
		return err
	}
	s.pendingMu.Lock()
	if cur, exists := s.pendingRelease[taskID]; exists && cur == rel {
		delete(s.pendingRelease, taskID)
	}
	s.pendingMu.Unlock()
	if !released {
		log.Printf("lease release retry before start task=%s owner=%s epoch=%d released=false", taskID, rel.owner, rel.epoch)
	}
	return nil
}

// resolveForegroundLeftoverLocked loads any leftover dump cleanup marker and
// proves that this worker still owns task.Epoch (and that the marker is not a
// newer/current epoch's held dump) before issuing a foreground KILL. Caller
// holds s.mu on entry and on return.
func (s *Scheduler) resolveForegroundLeftoverLocked(id string, task *Task) (DumpCleanup, func(SourceConfig, uint32) error, error) {
	pending := s.leftoverDumpLocked(id, *task)
	killer := s.dumpKiller
	if pending.ConnectionID == 0 && s.persistsPendingDumpLocked() {
		store := s.store
		s.mu.Unlock()
		readCtx, cancelRead := s.withReadTimeout(context.Background())
		fresh, readErr := store.GetTask(readCtx, id)
		cancelRead()
		s.mu.Lock()
		if current, ok := s.tasks[id]; ok {
			current.OwnerWorkerID = task.OwnerWorkerID
			current.Epoch = task.Epoch
			current.RunID = task.RunID
			current.DesiredRun = task.DesiredRun
			current.SpecRevision = task.SpecRevision
			current.Source = task.Source
			*task = current
		}
		if readErr == nil && s.leaseManager != nil && task.Epoch > 0 && rowTakenOverByNewer(fresh, task.OwnerWorkerID, task.Epoch) {
			s.clearStaleOwnerLocked(id, task.OwnerWorkerID, task.Epoch)
			return DumpCleanup{}, nil, ErrLeaseNotAcquired
		}
		if readErr == nil && fresh.PendingDumpCleanup != nil && fresh.PendingDumpCleanup.ConnectionID != 0 {
			cand := *fresh.PendingDumpCleanup
			if cand.Held && cand.Epoch > 0 && task.Epoch > 0 && cand.Epoch >= task.Epoch {
				s.clearStaleOwnerLocked(id, task.OwnerWorkerID, task.Epoch)
				return DumpCleanup{}, nil, ErrLeaseNotAcquired
			}
			pending = cand
			s.rememberPendingDumpLocked(id, pending)
		} else if again := s.leftoverDumpLocked(id, *task); again.ConnectionID != 0 {
			pending = again
		}
	}
	if pending.ConnectionID == 0 {
		return pending, killer, nil
	}
	if pending.Held && pending.Epoch > 0 && task.Epoch > 0 && pending.Epoch >= task.Epoch {
		s.clearStaleOwnerLocked(id, task.OwnerWorkerID, task.Epoch)
		return DumpCleanup{}, nil, ErrLeaseNotAcquired
	}
	if s.leaseManager != nil && task.Epoch > 0 {
		proved, err := s.proveLeaseBeforeDumpLocked(task)
		if err != nil {
			return DumpCleanup{}, nil, err
		}
		if !proved {
			s.clearStaleOwnerLocked(id, task.OwnerWorkerID, task.Epoch)
			return DumpCleanup{}, nil, ErrLeaseNotAcquired
		}
		if done, open := s.runs[id]; open && !isClosed(done) {
			return DumpCleanup{}, nil, errLocalRunOpen
		}
	}
	return pending, killer, nil
}

func (s *Scheduler) clearStaleOwnerLocked(id, owner string, epoch int64) {
	if current, ok := s.tasks[id]; ok && current.OwnerWorkerID == owner && current.Epoch == epoch {
		current.OwnerWorkerID = ""
		current.Epoch = 0
		current.RunID = ""
		s.tasks[id] = current
	}
}

// rowTakenOverByNewer reports whether the stored task row already moved to a
// newer epoch (or a different owner at the same epoch). An older epoch owned by
// a previous worker is the expired owner this worker just took over from.
func rowTakenOverByNewer(row Task, owner string, epoch int64) bool {
	if row.Epoch <= 0 {
		return false
	}
	if row.Epoch > epoch {
		return true
	}
	return row.Epoch == epoch && row.OwnerWorkerID != "" && row.OwnerWorkerID != owner
}
