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
