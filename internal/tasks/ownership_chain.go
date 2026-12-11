package tasks

import (
	"context"
	"log"
	"time"

	"binlog_server/internal/ownership"
)

type chainOwnerTransitionWriter interface {
	CommitChainOwnerGone(ctx context.Context, taskID string, expectGen int64, reason, lastError string, failedAt, updatedAt time.Time) (int64, error)
	CommitChainOwnerBack(ctx context.Context, taskID string, expectGen int64, updatedAt time.Time) (int64, error)
}

func (s *Scheduler) ownershipStateWithHealth(task Task, now time.Time, sweep, nodeGoneAfter time.Duration) ownership.State {
	st := s.ownershipState(task, now)
	if sweep > 0 {
		st.Params.Sweep = sweep
	}
	if nodeGoneAfter > 0 {
		st.Params.NodeGoneAfter = nodeGoneAfter
	}
	return st
}

// confirmChainVerified applies ChainVerified, and ChainOwnerBack when this
// read is newer than failed_at on a CHAIN_OWNER_GONE row. When ChainOwnerBack
// applies, the FAILED -> LEASE_DEGRADED fold-back is persisted to the store so
// the returning owner's claim loop re-acquires the task without an operator.
func (s *Scheduler) confirmChainVerified(ctx context.Context, task Task, node string, now time.Time, sweep, nodeGoneAfter time.Duration) (Task, bool, bool) {
	if node == "" || task.ID == "" {
		return task, false, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	if mem, ok := s.tasks[task.ID]; ok {
		if task.SpecRevision == 0 && mem.SpecRevision > 0 {
			task = mem
		} else if task.ChainOwner == "" && mem.ChainOwner != "" {
			task.ChainOwner = mem.ChainOwner
			task.ChainVerifiedAt = mem.ChainVerifiedAt
		}
	}
	store := s.store
	st := s.ownershipStateWithHealth(task, now, sweep, nodeGoneAfter)
	s.mu.Unlock()

	if st.Chain.Owner == "" {
		st.Chain.Owner = node
	}
	delegated := st.Chain.Owner == node && !ownership.LeaseLive(st, now)
	if !delegated && (st.Lease.Owner == "" || !ownership.LeaseLive(st, now)) {
		st.Lease.Owner = node
		st.Lease.Present = true
		if st.Lease.Epoch <= 0 {
			st.Lease.Epoch = 1
		}
		st.Lease.ExpireAt = now.Add(st.Params.LeaseTTL)
	}
	st.Nodes = []ownership.Node{{ID: node, CanRead: true, HeartbeatAt: now}}
	res := ownership.Step(st, ownership.Event{Kind: ownership.EventChainVerified, Node: node, ReadOK: true, Epoch: st.Lease.Epoch}, now)
	if res.Decision != ownership.DecisionApplied {
		return task, false, false
	}
	next := copyOwnership(task, res.State, false, task.Epoch)
	next.OwnerWorkerID = task.OwnerWorkerID
	next.Epoch = task.Epoch
	next.RowGenerationKnown = task.RowGenerationKnown

	foldedBack := false
	if next.FailedReason == ownership.ReasonChainOwnerGone && next.State == StateFailed {
		s.mu.Lock()
		st2 := s.ownershipStateWithHealth(next, now, sweep, nodeGoneAfter)
		s.mu.Unlock()
		st2.Nodes = []ownership.Node{{ID: node, CanRead: true, HeartbeatAt: now}}
		back := ownership.Step(st2, ownership.Event{Kind: ownership.EventChainOwnerBack, Node: node, ReadOK: true}, now)
		if back.Decision == ownership.DecisionApplied {
			restored := copyOwnership(next, back.State, false, next.Epoch)
			restored.OwnerWorkerID = next.OwnerWorkerID
			restored.Epoch = next.Epoch
			restored.LastError = ""
			restored.FailedSpecRevision = 0
			restored.RowGenerationKnown = next.RowGenerationKnown
			if s.persistChainOwnerBack(ctx, store, task, restored, now) {
				next = restored
				foldedBack = true
			}
		}
	}

	s.mu.Lock()
	if cur, ok := s.tasks[task.ID]; ok {
		if foldedBack && cur.SpecRevision <= next.SpecRevision &&
			cur.State != StateStarting && cur.State != StateRunning &&
			cur.State != StateStopping && cur.State != StateStopped {
			s.tasks[task.ID] = next
		} else {
			cur.ChainOwner = next.ChainOwner
			cur.ChainVerifiedAt = next.ChainVerifiedAt
			s.tasks[task.ID] = cur
		}
	} else if foldedBack {
		s.tasks[task.ID] = next
	}
	s.mu.Unlock()
	return next, true, foldedBack
}

func (s *Scheduler) persistChainOwnerBack(ctx context.Context, store TaskStore, prev, next Task, now time.Time) bool {
	if store == nil {
		return true
	}
	wCtx, cancel := s.withWriteTimeout(ctx)
	defer cancel()
	if writer, ok := store.(chainOwnerTransitionWriter); ok {
		n, err := writer.CommitChainOwnerBack(wCtx, prev.ID, prev.RowGeneration, now)
		if err != nil {
			log.Printf("commit chain owner back task=%s err=%v", prev.ID, err)
			return false
		}
		return n > 0
	}
	if err := store.UpsertTask(wCtx, next); err != nil {
		log.Printf("upsert chain owner back task=%s err=%v", prev.ID, err)
		return false
	}
	return true
}

// noteChainOwnerGone asks Step to enter FAILED / CHAIN_OWNER_GONE when the
// verified chain owner's heartbeat is past node_gone_after and the row sits in
// LEASE_DEGRADED with tail_unreadable_since set. Persists via CAS so a single
// _health sweep moves the task and opens TASK_FAILED.
func (s *Scheduler) noteChainOwnerGone(ctx context.Context, task Task, owner string, lastSeen, now time.Time, sweep, nodeGoneAfter time.Duration) (Task, bool) {
	if task.ID == "" || owner == "" {
		return task, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	if mem, ok := s.tasks[task.ID]; ok && task.TailUnreadableSince.IsZero() && !mem.TailUnreadableSince.IsZero() {
		task = mem
	}
	store := s.store
	holder := s.holderNode()
	st := s.ownershipStateWithHealth(task, now, sweep, nodeGoneAfter)
	s.mu.Unlock()

	st.Chain.Owner = owner
	// CanRead=true with Stopped=true ensures chainOwnerGone checks the
	// heartbeat age against EffectiveNodeGone rather than ownerDirGone.
	st.Nodes = []ownership.Node{{ID: owner, CanRead: true, Stopped: true, HeartbeatAt: lastSeen}}
	res := ownership.Step(st, ownership.Event{Kind: ownership.EventChainOwnerGone, Node: holder}, now)
	if res.Decision != ownership.DecisionApplied {
		return task, false
	}
	next := copyOwnership(task, res.State, false, task.Epoch)
	next.OwnerWorkerID = ""
	next.RunID = ""
	next.FailedSpecRevision = task.SpecRevision
	next.LastError = ownership.ReasonChainOwnerGone + ": chain owner " + owner + " heartbeat expired"
	next.RowGenerationKnown = task.RowGenerationKnown

	if !s.persistChainOwnerGone(ctx, store, task, next, now) {
		return task, false
	}
	s.mu.Lock()
	if cur, ok := s.tasks[task.ID]; ok && cur.SpecRevision <= next.SpecRevision && cur.State == StateLeaseDegraded {
		s.tasks[task.ID] = next
	}
	s.mu.Unlock()
	return next, true
}

func (s *Scheduler) persistChainOwnerGone(ctx context.Context, store TaskStore, prev, next Task, now time.Time) bool {
	if store == nil {
		return true
	}
	wCtx, cancel := s.withWriteTimeout(ctx)
	defer cancel()
	if writer, ok := store.(chainOwnerTransitionWriter); ok {
		n, err := writer.CommitChainOwnerGone(wCtx, prev.ID, prev.RowGeneration, next.FailedReason, next.LastError, next.FailedAt, now)
		if err != nil {
			log.Printf("commit chain owner gone task=%s err=%v", prev.ID, err)
			return false
		}
		return n > 0
	}
	if err := store.UpsertTask(wCtx, next); err != nil {
		log.Printf("upsert chain owner gone task=%s err=%v", prev.ID, err)
		return false
	}
	return true
}
