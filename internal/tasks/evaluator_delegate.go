package tasks

import (
	"context"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/ownership"
)

// nodeGoneAfter is health.node_gone_after. 0 means max(3×sweep, lease_ttl+2×sweep).
func (e *Evaluator) nodeGoneAfter() time.Duration {
	sweep := e.cfg.Sweep
	if sweep <= 0 {
		sweep = time.Minute
	}
	return ownership.EffectiveNodeGone(ownership.Params{
		Sweep:         sweep,
		LeaseTTL:      e.cfg.LeaseTTL,
		NodeGoneAfter: e.cfg.NodeGoneAfter,
	})
}

func (e *Evaluator) noteDelegated(id string, on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.delegated == nil {
		e.delegated = map[string]bool{}
	}
	if on {
		e.delegated[id] = true
		return
	}
	delete(e.delegated, id)
}

func (e *Evaluator) isDelegated(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.delegated[id]
}

// chainOwner reads task_health.chain_owner. A store that cannot answer, or
// a read error while this node is not already the cached owner, is ( "",
// false ): the caller must not close findings or declare the node gone.
func (e *Evaluator) chainOwner(ctx context.Context, taskID string) (string, bool) {
	reader, ok := e.cfg.Store.(healthstore.ChainOwnerStore)
	if !ok {
		return "", false
	}
	owner, err := reader.ChainOwner(ctx, taskID)
	if err != nil {
		if e.isDelegated(taskID) {
			return e.cfg.NodeID, true
		}
		return "", false
	}
	return owner, true
}

// delegatedFence is this node's authority to evaluate chain.local of a task
// it no longer holds (design §30). The row owner, when it is this node, is
// fenceFor instead. Control-plane nodes do not delegate.
func (e *Evaluator) delegatedFence(t Task) (health.Fence, bool) {
	if !e.cfg.Cluster || e.cfg.ControlPlaneOnly || e.cfg.NodeID == "" {
		return health.Fence{}, false
	}
	if t.ID == "" || t.ID == ClusterFindingTask || t.ID == HealthLeaseID {
		return health.Fence{}, false
	}
	if t.OwnerWorkerID == e.cfg.NodeID && t.Epoch > 0 {
		return health.Fence{}, false
	}
	owner, ok := e.chainOwner(context.Background(), t.ID)
	if !ok || owner != e.cfg.NodeID {
		if ok {
			e.noteDelegated(t.ID, false)
		}
		return health.Fence{}, false
	}
	view, ok := e.leaseManager().(LeaseView)
	if !ok {
		return health.Fence{}, false
	}
	leaseOwner, epoch, present, err := view.ViewLease(context.Background(), t.ID)
	if err != nil || !present || epoch <= 0 {
		return health.Fence{}, false
	}
	if leaseOwner != "" && leaseOwner != e.cfg.NodeID {
		e.noteDelegated(t.ID, false)
		return health.Fence{}, false
	}
	e.noteDelegated(t.ID, true)
	return health.Fence{Mode: health.FenceCluster, TaskEpoch: epoch, Node: e.cfg.NodeID, Instance: e.cfg.Instance, Delegated: true}, true
}

func (e *Evaluator) taskStore() any {
	if e == nil || e.s == nil {
		return nil
	}
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	return e.s.store
}

// healthNow is the clock a heartbeat age is compared with: the database
// clock when the health store has one, otherwise the evaluator clock.
func (e *Evaluator) healthNow(ctx context.Context) time.Time {
	if clock, ok := e.cfg.Store.(healthstore.StoreClock); ok {
		if t, err := clock.StoreNow(ctx); err == nil && !t.IsZero() {
			return t
		}
	}
	return e.cfg.Now()
}

// ownerGoneStatus reports whether workerID has no heartbeat inside
// node_gone_after (strictly greater than EffectiveNodeGone to match
// ownership.Step) and returns its last recorded heartbeat timestamp.
func (e *Evaluator) ownerGoneStatus(ctx context.Context, workerID string, now time.Time) (bool, time.Time, error) {
	if workerID == "" {
		return false, time.Time{}, nil
	}
	reader, ok := e.taskStore().(workerHeartbeatReader)
	if !ok {
		return false, time.Time{}, nil
	}
	items, err := reader.ListWorkerHeartbeats(ctx, 10000)
	if err != nil {
		return false, time.Time{}, err
	}
	var seen time.Time
	found := false
	for _, hb := range items {
		if hb.WorkerID != workerID {
			continue
		}
		found = true
		if hb.LastSeenAt.After(seen) {
			seen = hb.LastSeenAt
		}
	}
	if !found {
		return true, time.Time{}, nil
	}
	return now.Sub(seen) > e.nodeGoneAfter(), seen, nil
}

// noteNodeGone marks chain.local produced but incomplete when the recorded
// chain owner is another node and that node is gone (design §30). When the row
// sits in LEASE_DEGRADED with tail_unreadable_since set, it also transitions
// the task to FAILED / CHAIN_OWNER_GONE and refreshes facts.Task in the same
// pass so TASK_FAILED opens immediately.
func (e *Evaluator) noteNodeGone(ctx context.Context, task Task, facts *health.Facts) {
	if facts == nil {
		return
	}
	owner, ok := e.chainOwner(ctx, facts.TaskID)
	if !ok || owner == "" || owner == e.cfg.NodeID {
		return
	}
	now := e.healthNow(ctx)
	gone, lastSeen, err := e.ownerGoneStatus(ctx, owner, now)
	if err != nil || !gone {
		return
	}
	facts.NodeGone = true
	if e.s != nil {
		if updated, changed := e.s.noteChainOwnerGone(ctx, task, owner, lastSeen, now, e.cfg.Sweep, e.cfg.NodeGoneAfter); changed {
			facts.Task = rowTaskFacts(updated)
		}
	}
	if facts.Produced == nil {
		facts.Produced = map[health.Scope]bool{}
	}
	facts.Produced[health.ScopeChainLocal] = true
	delete(facts.Complete, health.ScopeChainLocal)
}

// applyDelegatedChain evaluates chain.local for the returning last chain owner
// and invokes confirmChainVerified so a FAILED / CHAIN_OWNER_GONE row folds
// back to LEASE_DEGRADED once the local directory is verified.
func (e *Evaluator) applyDelegatedChain(ctx context.Context, task Task, fence health.Fence, facts *health.Facts, now time.Time, includeUnowned bool) {
	if includeUnowned {
		unownedFacts(task, facts, e.expiredSince(task.ID))
	}
	if chain := e.chainFacts(task, now); chain != nil {
		facts.Chain = chain
		facts.Complete[health.ScopeChainLocal] = true
		e.noteDirectoryRead(facts, fence)
		if e.s != nil {
			if updated, _, foldedBack := e.s.confirmChainVerified(ctx, task, fence.Node, e.healthNow(ctx), e.cfg.Sweep, e.cfg.NodeGoneAfter); foldedBack && includeUnowned {
				facts.Task = rowTaskFacts(updated)
			}
		}
	}
	if includeUnowned {
		facts.Produced[health.ScopeChainLocal] = true
		return
	}
	facts.Produced = map[health.Scope]bool{health.ScopeChainLocal: true}
}
