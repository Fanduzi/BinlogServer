package tasks

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/ownership"
)

func TestP262ChainOwnerGoneAndFoldBack(t *testing.T) {
	env := newP262(t)
	data1 := t.TempDir()
	p262WriteChain(t, filepath.Join(data1, env.task.ID), false)

	baseNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	now := baseNow
	clock := func() time.Time { return now }

	// Step 1: n1 owns the task and reads its local chain -> records chain_owner = n1.
	_, e1 := env.node("n1", data1, nil)
	e1.cfg.Now = clock
	e1.cfg.Sweep = 2 * time.Second
	e1.cfg.NodeGoneAfter = 45 * time.Second
	ctx := context.Background()
	if _, err := e1.EvaluateNow(ctx, env.task.ID); err != nil {
		t.Fatalf("n1 holder evaluate: %v", err)
	}
	if owner, err := env.hs.ChainOwner(ctx, env.task.ID); err != nil || owner != "n1" {
		t.Fatalf("chain_owner=%q err=%v, want n1", owner, err)
	}

	// Step 2: n1 dies, n2 yields to LEASE_DEGRADED with tail_unreadable_since set and releases lease.
	ok, err := env.leases.Release(ctx, env.task.ID, "n1", 1)
	if err != nil || !ok {
		t.Fatalf("release ok=%v err=%v", ok, err)
	}
	env.task.State = StateLeaseDegraded
	env.task.DesiredRun = TaskDesiredRun
	env.task.OwnerWorkerID = ""
	env.task.Epoch = 2
	env.task.RunID = ""
	env.task.TailUnreadableSince = baseNow.Add(15 * time.Second)
	env.task.UpdatedAt = baseNow.Add(15 * time.Second)
	if err := env.store.UpsertTask(ctx, env.task); err != nil {
		t.Fatal(err)
	}
	env.leases.mu.Lock()
	env.leases.rows[env.task.ID] = memoryLeaseRow{owner: "", epoch: 2, expire: baseNow.Add(15 * time.Second)}
	env.leases.mu.Unlock()

	hb := &hbStore{fakeStore: env.store, beats: []WorkerHeartbeat{{
		WorkerID:   "n1",
		LastSeenAt: baseNow,
		Status:     "up",
	}}}

	// Control-plane / _health holder evaluates at T0+30s (<= node_gone_after=45s): must NOT fail yet.
	now = baseNow.Add(30 * time.Second)
	_, eCP := env.node("cp", t.TempDir(), hb)
	eCP.cfg.ControlPlaneOnly = true
	eCP.cfg.Now = clock
	eCP.cfg.Sweep = 2 * time.Second
	eCP.cfg.NodeGoneAfter = 45 * time.Second
	if err := eCP.SweepNow(ctx); err != nil {
		t.Fatalf("cp sweep before node_gone: %v", err)
	}
	stored, err := env.store.GetTask(ctx, env.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != StateLeaseDegraded {
		t.Fatalf("before node_gone_after: state=%s, want LEASE_DEGRADED", stored.State)
	}

	// Step 3: Advance past node_gone_after (T0+50s > 45s) -> _health holder marks FAILED/CHAIN_OWNER_GONE + UNHEALTHY.
	now = baseNow.Add(50 * time.Second)
	if err := eCP.SweepNow(ctx); err != nil {
		t.Fatalf("cp sweep after node_gone: %v", err)
	}
	stored, err = env.store.GetTask(ctx, env.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != StateFailed || stored.FailedReason != ownership.ReasonChainOwnerGone || stored.DesiredRun != TaskDesiredRun {
		t.Fatalf("after node_gone_after: got state=%s reason=%q desired=%s, want FAILED/CHAIN_OWNER_GONE/RUN",
			stored.State, stored.FailedReason, stored.DesiredRun)
	}
	if stored.FailedAt.IsZero() {
		t.Fatal("expected non-zero FailedAt on CHAIN_OWNER_GONE")
	}
	h, open, _ := env.hs.snapshot(env.task.ID)
	if h.Status != health.StatusUnhealthy {
		t.Fatalf("health after CHAIN_OWNER_GONE = %+v, want UNHEALTHY (503)", h)
	}
	foundTaskFailed := false
	for _, f := range open {
		if f.Kind == health.TaskFailed && f.Severity == health.Critical {
			foundTaskFailed = true
		}
	}
	if !foundTaskFailed {
		t.Fatalf("expected open CRITICAL TASK_FAILED finding, got %+v", open)
	}

	// Step 4: n1 returns at T0+60s (> FailedAt) with its local directory intact -> delegated pass folds back to LEASE_DEGRADED.
	now = baseNow.Add(60 * time.Second)
	s1Return, e1Return := env.node("n1", data1, env.store)
	s1Return.mu.Lock()
	s1Return.tasks[env.task.ID] = stored
	s1Return.mu.Unlock()
	e1Return.cfg.Now = clock
	e1Return.cfg.Sweep = 2 * time.Second
	e1Return.cfg.NodeGoneAfter = 45 * time.Second

	if _, err := e1Return.EvaluateNow(ctx, env.task.ID); err != nil {
		t.Fatalf("returning owner delegated evaluate: %v", err)
	}
	afterBack, err := env.store.GetTask(ctx, env.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterBack.State != StateLeaseDegraded || afterBack.FailedReason != "" || !afterBack.FailedAt.IsZero() || afterBack.DesiredRun != TaskDesiredRun {
		t.Fatalf("after ChainOwnerBack: got state=%s reason=%q failedAt=%v desired=%s, want LEASE_DEGRADED/empty/zero/RUN",
			afterBack.State, afterBack.FailedReason, afterBack.FailedAt, afterBack.DesiredRun)
	}
}

// TestConfirmChainVerifiedDoesNotClobberStartingState verifies that a holder
// health pass reading a stale RUNNING snapshot before startTask moves the task
// to STARTING only updates ChainOwner/ChainVerifiedAt in memory and never
// overwrites State back to RUNNING, which would cause markRunnerReadyLocked to
// return early and leave the database row stuck in STARTING.
func TestConfirmChainVerifiedDoesNotClobberStartingState(t *testing.T) {
	store := &fencedSpyStore{
		fakeStore: newFakeStore(),
		owner:     "worker-fbup",
		epoch:     1,
	}
	s := NewScheduler(
		WithStore(store),
		WithClusterWorkerID("worker-fbup"),
		WithLeaseClock(NewLeaseClock()),
	)
	base := Task{
		ID:            "1",
		Name:          "fbup",
		ClusterKey:    "fbup",
		State:         StateStarting,
		DesiredRun:    TaskDesiredRun,
		SpecRevision:  1,
		OwnerWorkerID: "worker-fbup",
		Epoch:         1,
		RunID:         "1-new-run",
	}
	if err := store.fakeStore.UpsertTask(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.tasks[base.ID] = base
	s.mu.Unlock()

	// Stale snapshot fetched by evaluator before claim-on-start moved the task to STARTING.
	stale := base
	stale.State = StateRunning
	stale.RunID = "1-old-run"

	now := time.Date(2026, 12, 11, 7, 51, 33, 0, time.UTC)
	_, ok, folded := s.confirmChainVerified(context.Background(), stale, "worker-fbup", now, time.Minute, 15*time.Minute)
	if !ok || folded {
		t.Fatalf("confirmChainVerified ok=%v folded=%v, want true/false", ok, folded)
	}

	s.mu.Lock()
	cur := s.tasks[base.ID]
	s.mu.Unlock()
	if cur.State != StateStarting {
		t.Fatalf("in-memory state after stale confirmChainVerified = %s, want STARTING", cur.State)
	}
	if cur.ChainOwner != "worker-fbup" || !cur.ChainVerifiedAt.Equal(now) {
		t.Fatalf("chain verification not recorded: owner=%q verifiedAt=%v", cur.ChainOwner, cur.ChainVerifiedAt)
	}

	// Runner now calls onReady -> markRunnerReadyLocked must persist RUNNING and emit TASK_RUNNING.
	s.mu.Lock()
	err := s.markRunnerReadyLocked(base.ID)
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("markRunnerReadyLocked: %v", err)
	}
	stored, err := store.GetTask(context.Background(), base.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.State != StateRunning {
		t.Fatalf("persisted state after markRunnerReadyLocked = %s, want RUNNING", stored.State)
	}
	events, err := s.ListEvents(base.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	foundRunning := false
	for _, ev := range events {
		if ev.Type == "TASK_RUNNING" {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Fatalf("expected TASK_RUNNING event after markRunnerReadyLocked, got %+v", events)
	}
}
