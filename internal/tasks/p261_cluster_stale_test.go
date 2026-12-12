package tasks

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/ownership"
)

// recordingHealthStore records the fence of each health write and can fail ListHealth.
type recordingHealthStore struct {
	*leaseHealthStore
	mu         sync.Mutex
	fences     map[string][]health.Fence
	listErr    error
	storeClock func() time.Time
}

func (s *recordingHealthStore) StoreNow(_ context.Context) (time.Time, error) {
	s.mu.Lock()
	fn := s.storeClock
	s.mu.Unlock()
	if fn != nil {
		return fn(), nil
	}
	return time.Now().UTC(), nil
}

func (s *recordingHealthStore) ApplyTransitions(ctx context.Context, taskID string, f health.Fence, ts []health.Transition, h health.TaskHealth) (healthstore.Applied, error) {
	s.mu.Lock()
	if s.fences == nil {
		s.fences = map[string][]health.Fence{}
	}
	s.fences[taskID] = append(s.fences[taskID], f)
	s.mu.Unlock()
	return s.leaseHealthStore.ApplyTransitions(ctx, taskID, f, ts, h)
}

func (s *recordingHealthStore) ListHealth(ctx context.Context) ([]health.TaskHealth, error) {
	s.mu.Lock()
	err := s.listErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.leaseHealthStore.ListHealth(ctx)
}

func (s *recordingHealthStore) fencesOf(taskID string) []health.Fence {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]health.Fence(nil), s.fences[taskID]...)
}

// staleCluster is three schedulers on one lease table. Sweep is one minute.
// The effective stale floor is max(2×sweep+lock_wait, min(5×sweep, RTO)).
// With default lease and lock values that floor is 125s.
type staleCluster struct {
	t      *testing.T
	start  time.Time
	clock  time.Time
	leases *MemoryLease
	hs     *leaseHealthStore
	rec    *recordingHealthStore
	store  *fakeStore
}

func newStaleCluster(t *testing.T) *staleCluster {
	t.Helper()
	// Wall clock, not a fixed noon: lease renew stamps cfg.Now() onto
	// task_leases, and a noon that is already past expires _health on the
	// holder's next sweep.
	start := time.Now().UTC()
	hs := newLeaseHealthStore(NewMemoryLease())
	rec := &recordingHealthStore{leaseHealthStore: hs}
	c := &staleCluster{
		t: t, start: start, clock: start, leases: hs.leases, hs: hs,
		rec:   rec,
		store: newFakeStore(),
	}
	rec.storeClock = c.now
	return c
}

func (c *staleCluster) now() time.Time { return c.clock }

func (c *staleCluster) advance(d time.Duration) { c.clock = c.clock.Add(d) }

func (c *staleCluster) putOwned(id, owner string, epoch int64, evaluated time.Time, hasRow bool) Task {
	c.t.Helper()
	task := Task{ID: id, Name: id, State: StateRunning, DesiredRun: TaskDesiredRun, OwnerWorkerID: owner, Epoch: epoch}
	if err := c.store.UpsertTask(context.Background(), task); err != nil {
		c.t.Fatal(err)
	}
	c.leases.mu.Lock()
	c.leases.rows[id] = memoryLeaseRow{owner: owner, epoch: epoch, expire: time.Now().Add(time.Hour)}
	c.leases.mu.Unlock()
	if hasRow {
		c.hs.mu.Lock()
		c.hs.health[id] = health.TaskHealth{TaskID: id, Status: health.StatusHealthy, EvaluatedAt: evaluated}
		c.hs.mu.Unlock()
	}
	return task
}

func (c *staleCluster) node(id string, mem []Task, cp bool) (*Scheduler, *Evaluator) {
	c.t.Helper()
	s := NewScheduler(WithStore(c.store), WithClusterLeaseManager(c.leases), WithClusterWorkerID(id), WithFindingStore(c.hs))
	s.mu.Lock()
	for _, task := range mem {
		s.tasks[task.ID] = task
	}
	s.mu.Unlock()
	e := NewEvaluator(s, EvaluatorConfig{
		Store: c.rec, Cluster: true, NodeID: id, Instance: id + "-i",
		Sweep: time.Minute, Now: c.now, ControlPlaneOnly: cp,
	})
	return s, e
}

func staleOpen(t *testing.T, hs *leaseHealthStore) []health.Finding {
	t.Helper()
	_, open, _ := hs.snapshot(ClusterFindingTask)
	var out []health.Finding
	for _, f := range open {
		if f.Kind == health.HealthStale {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Subject < out[j].Subject })
	return out
}

func TestClusterHealthStaleOnlyHolderWrites(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	s1, e1 := c.node("n1", []Task{task}, false)
	_, e2 := c.node("n2", []Task{task}, false)
	_, e3 := c.node("n3", []Task{task}, false)
	ctx := context.Background()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("n1 sweep: %v", err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "7" || got[0].Severity != health.Warning {
		t.Fatalf("open %+v, want one WARNING HEALTH_STALE subject 7", got)
	}
	h, _, writes := c.hs.snapshot(ClusterFindingTask)
	if h.Status != health.StatusDegraded {
		t.Fatalf("_cluster health %s, want DEGRADED", h.Status)
	}
	if writes != 1 {
		t.Fatalf("%d _cluster writes, want 1", writes)
	}
	fences := c.rec.fencesOf(ClusterFindingTask)
	if len(fences) != 1 {
		t.Fatalf("fences %+v, want 1", fences)
	}
	f := fences[0]
	ep := e1.healthEpoch.Load()
	if f.Mode != health.FenceNeverLeased || f.TaskEpoch != 0 || f.Proxy || f.Delegated || f.Node != "n1" || ep == 0 || f.TaskEpoch == ep {
		t.Fatalf("fence %+v _health epoch %d, want never epoch 0 by n1 (not the _health epoch)", f, ep)
	}
	detail := got[0].Detail
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	again := staleOpen(t, c.hs)
	if len(again) != 1 || again[0].Detail != detail {
		t.Fatalf("detail changed %q -> %+v", detail, again)
	}
	if err := e3.SweepNow(ctx); err != nil {
		t.Fatalf("n3 sweep: %v", err)
	}
	if _, _, writes = c.hs.snapshot(ClusterFindingTask); writes != 2 {
		// n1 wrote twice (open, then the same finding); n3 must not add one.
		// The second n1 sweep still writes the _cluster health row.
		t.Fatalf("%d _cluster writes after n3, want 2 (n1 only)", writes)
	}
	if e3.healthHeld.Load() || !e1.healthHeld.Load() || e2.healthHeld.Load() {
		t.Fatalf("held n1=%v n2=%v n3=%v, want n1 only", e1.healthHeld.Load(), e2.healthHeld.Load(), e3.healthHeld.Load())
	}
	sum := s1.HealthSummary(ctx)
	if sum.Status != HealthOK {
		t.Fatalf("summary %+v, want ok (WARNING does not degrade /api/health)", sum)
	}
	listed, err := s1.OpenFindings(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, f := range listed {
		if f.TaskID == ClusterFindingTask && f.Kind == FindingKind(health.HealthStale) && f.Subject == "7" && f.Open() {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("OpenFindings %+v, want HEALTH_STALE/7 on _cluster", listed)
	}
}

func TestClusterHealthStaleNotBeforeFiveSweeps(t *testing.T) {
	c := newStaleCluster(t)
	var mem []Task
	for i := 0; i < 120; i++ {
		mem = append(mem, c.putOwned(fmt.Sprintf("t%03d", i), "n2", 1, c.start.Add(-60*time.Second), true))
	}
	mem = append(mem, c.putOwned("late", "n2", 1, c.start.Add(-126*time.Second), true))
	_, e1 := c.node("n1", mem, false)
	_, _ = c.node("n2", mem, false)
	_, _ = c.node("n3", mem, false)
	if err := e1.SweepNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "late" {
		t.Fatalf("open %+v, want only late", got)
	}
}

func TestClusterHealthStaleWaitsForKnownSince(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("9", "n2", 2, time.Time{}, false)
	_, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	ctx := context.Background()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("first sight opened %+v", got)
	}
	c.advance(5 * time.Minute)
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "9" || got[0].Severity != health.Warning {
		t.Fatalf("after stale_after %+v, want one WARNING for 9", got)
	}
}

func TestClusterHealthStaleClosesWhenEvaluated(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	_, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	ctx := context.Background()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 1 {
		t.Fatalf("setup %+v, want one open", got)
	}
	c.hs.mu.Lock()
	row := c.hs.health["7"]
	row.EvaluatedAt = c.now()
	c.hs.health["7"] = row
	c.hs.mu.Unlock()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("still open after a fresh evaluated_at: %+v", got)
	}
}

func TestClusterHealthStaleClosesWhenTaskGone(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	s1, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	ctx := context.Background()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 1 {
		t.Fatalf("setup %+v, want one open", got)
	}
	s1.mu.Lock()
	delete(s1.tasks, "7")
	s1.mu.Unlock()
	delete(c.store.tasks, "7")
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("still open after the task left the list: %+v", got)
	}
}

func TestClusterHealthStaleIgnoresPeerMemoryGhost(t *testing.T) {
	// ck0022: syncTasksFromStore upserts memory and never prunes, so a task
	// deleted via the API on another node lingers in this node's memory. The
	// store list is the authoritative subject set in cluster mode; the ghost
	// must not keep deriving HEALTH_STALE.
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	s1, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	ctx := context.Background()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 1 {
		t.Fatalf("setup %+v, want one open", got)
	}
	delete(c.store.tasks, "7")
	// s1.tasks still holds the ghost, exactly like a peer that only syncs
	// upserts from the store.
	s1.mu.Lock()
	if _, ok := s1.tasks["7"]; !ok {
		s1.mu.Unlock()
		t.Fatal("fixture lost the ghost before the check ran")
	}
	s1.mu.Unlock()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("ghost task kept the stale finding alive: %+v", got)
	}
}

func TestClusterHealthStaleListFailureDoesNotOpenOrClose(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	_, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	ctx := context.Background()
	c.rec.mu.Lock()
	c.rec.listErr = errors.New("list health down")
	c.rec.mu.Unlock()
	if err := e1.SweepNow(ctx); err == nil {
		t.Fatal("ListHealth failure returned nil")
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("opened on a failed list: %+v", got)
	}
	c.rec.mu.Lock()
	c.rec.listErr = nil
	c.rec.mu.Unlock()
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := staleOpen(t, c.hs); len(got) != 1 {
		t.Fatalf("setup %+v, want one open", got)
	}
	c.rec.mu.Lock()
	c.rec.listErr = errors.New("list health down")
	c.rec.mu.Unlock()
	if err := e1.SweepNow(ctx); err == nil {
		t.Fatal("ListHealth failure returned nil")
	}
	if got := staleOpen(t, c.hs); len(got) != 1 {
		t.Fatalf("closed or dropped on a failed list: %+v", got)
	}
}

func TestClusterHealthStaleFromControlPlane(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	_, eCP := c.node("cp", nil, true)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	if err := eCP.SweepNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "7" {
		t.Fatalf("control plane open %+v, want HEALTH_STALE/7", got)
	}
	if !eCP.healthHeld.Load() {
		t.Fatal("control plane did not hold _health")
	}
}

func TestClusterHealthStaleLeavesMetaUnreachableOpen(t *testing.T) {
	c := newStaleCluster(t)
	task := c.putOwned("7", "n2", 4, c.start.Add(-6*time.Minute), true)
	key := health.Key{TaskID: ClusterFindingTask, Kind: health.MetaUnreachable, Subject: "n9"}
	c.hs.mu.Lock()
	if c.hs.open[ClusterFindingTask] == nil {
		c.hs.open[ClusterFindingTask] = map[health.Key]health.Finding{}
	}
	c.hs.open[ClusterFindingTask][key] = health.Finding{TaskID: ClusterFindingTask, Kind: health.MetaUnreachable, Subject: "n9", Severity: health.Critical, Detail: "meta away"}
	c.hs.mu.Unlock()
	_, e1 := c.node("n1", []Task{task}, false)
	_, _ = c.node("n2", []Task{task}, false)
	_, _ = c.node("n3", []Task{task}, false)
	if err := e1.SweepNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, open, _ := c.hs.snapshot(ClusterFindingTask)
	if _, ok := open[key]; !ok {
		t.Fatalf("META_UNREACHABLE closed by the stale pass: %+v", open)
	}
	if got := staleOpen(t, c.hs); len(got) != 1 || got[0].Subject != "7" {
		t.Fatalf("stale %+v, want HEALTH_STALE/7 beside the critical finding", got)
	}
}

func TestStaleAfterFollowsSweep(t *testing.T) {
	e := NewEvaluator(NewScheduler(), EvaluatorConfig{Sweep: time.Minute})
	if e.staleAfter() != 125*time.Second {
		t.Fatalf("default %s, want 125s", e.staleAfter())
	}
	e.cfg.Sweep = time.Second
	e.cfg.LockWait = time.Second
	e.cfg.IdleKill = time.Second
	e.cfg.LeaseTTL = 10 * time.Minute
	e.cfg.StaleAfter = 2 * time.Minute
	if e.staleAfter() != 2*time.Minute {
		t.Fatalf("configured %s, want 2m", e.staleAfter())
	}
}

func TestConfiguredNoProgressStaysAboveRTO(t *testing.T) {
	e := NewEvaluator(NewScheduler(), EvaluatorConfig{NoProgressAfter: 120 * time.Second})
	if e.configuredNoProgress() != 120*time.Second {
		t.Fatalf("no_progress %s, want 120s", e.configuredNoProgress())
	}
	if ownership.RTOBound(ownership.DefaultParams()) != 32*time.Second {
		t.Fatalf("rto %s, want 32s", ownership.RTOBound(ownership.DefaultParams()))
	}
}

func TestStandaloneClusterPathDoesNotOpenHealthStale(t *testing.T) {
	dir := t.TempDir()
	store := healthstore.NewFileStore(filepath.Join(dir, ".health.json"))
	s := NewScheduler()
	start := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	e := NewEvaluator(s, EvaluatorConfig{
		Store: store, Cluster: false, NodeID: "local", Instance: "i",
		Sweep: time.Minute, Now: func() time.Time { return start },
	})
	e.Signal(ClusterFindingTask, FindingDiskListFailed, "data", false, "list failed")
	if err := e.SweepNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	open, err := store.ListOpenFindingsForTask(context.Background(), ClusterFindingTask)
	if err != nil {
		t.Fatal(err)
	}
	var signal, stale int
	for _, f := range open {
		switch f.Kind {
		case health.DiskListFailed:
			signal++
		case health.HealthStale:
			stale++
		}
	}
	if signal != 1 || stale != 0 {
		t.Fatalf("standalone _cluster open %+v, want the signal and no HEALTH_STALE", open)
	}
}

func TestClusterHealthStaleGraceAfterMetaOutage(t *testing.T) {
	c := newStaleCluster(t)
	healthy := c.putOwned("1", "n2", 1, c.start, true)
	dead := c.putOwned("2", "n3", 1, c.start, true)
	_, e1 := c.node("n1", []Task{healthy, dead}, false)
	ctx := context.Background()

	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("initial sweep: %v", err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("initial sweep opened %+v", got)
	}

	// Simulate meta outage longer than stale_after (125s).
	c.rec.mu.Lock()
	c.rec.listErr = errors.New("meta unreachable")
	c.rec.mu.Unlock()
	c.advance(10 * time.Second)
	if err := e1.SweepNow(ctx); err == nil {
		t.Fatal("expected error during outage")
	}

	c.advance(3 * time.Minute)
	c.rec.mu.Lock()
	c.rec.listErr = nil
	c.rec.mu.Unlock()

	// First sweep after recovery skips HEALTH_STALE so healthy owners can refresh.
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("first recovery sweep: %v", err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("first recovery sweep falsely opened HEALTH_STALE: %+v", got)
	}

	// Healthy owner refreshes task 1 during the grace sweep; task 2 stays stale.
	c.hs.mu.Lock()
	row := c.hs.health["1"]
	row.EvaluatedAt = c.now()
	c.hs.health["1"] = row
	c.hs.mu.Unlock()

	c.advance(time.Minute)
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("post-grace sweep: %v", err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "2" {
		t.Fatalf("post-grace HEALTH_STALE = %+v, want only dead task 2", got)
	}
}

func TestClusterHealthStaleGraceAfterHostPause(t *testing.T) {
	c := newStaleCluster(t)
	healthy := c.putOwned("1", "n2", 1, c.start, true)
	dead := c.putOwned("2", "n3", 1, c.start, true)
	_, e1 := c.node("n1", []Task{healthy, dead}, false)
	ctx := context.Background()

	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("initial sweep: %v", err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("initial sweep opened %+v", got)
	}

	// Host/VM pause longer than stale_after with no ListHealth error.
	c.advance(4 * time.Minute)
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("first post-pause sweep: %v", err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("first post-pause sweep falsely opened HEALTH_STALE: %+v", got)
	}

	// Healthy task 1 refreshes during grace; dead task 2 does not.
	c.hs.mu.Lock()
	row := c.hs.health["1"]
	row.EvaluatedAt = c.now()
	c.hs.health["1"] = row
	c.hs.mu.Unlock()

	c.advance(time.Minute)
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("second post-pause sweep: %v", err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "2" {
		t.Fatalf("post-pause HEALTH_STALE = %+v, want only dead task 2", got)
	}
}

func TestClusterHealthStaleGraceWithClockSkewBetweenAppAndStore(t *testing.T) {
	c := newStaleCluster(t)
	// Store clock is 5 minutes behind the worker's local application clock.
	storeNow := c.start.Add(-5 * time.Minute)
	c.rec.storeClock = func() time.Time { return storeNow }

	// Both tasks have evaluated_at older than stale_after on the store clock when recovery occurs.
	healthy := c.putOwned("1", "n2", 1, storeNow.Add(-3*time.Minute), true)
	dead := c.putOwned("2", "n3", 1, storeNow.Add(-3*time.Minute), true)
	_, e1 := c.node("n1", []Task{healthy, dead}, false)
	ctx := context.Background()

	// Fail the very first stale sweep (no prior successful sample).
	c.rec.mu.Lock()
	c.rec.listErr = errors.New("meta unreachable")
	c.rec.mu.Unlock()
	if err := e1.SweepNow(ctx); err == nil {
		t.Fatal("expected first sweep to fail during outage")
	}

	// Recover 1 minute later; store clock is still 4 minutes behind app clock.
	c.advance(time.Minute)
	storeNow = storeNow.Add(time.Minute)
	c.rec.mu.Lock()
	c.rec.listErr = nil
	c.rec.mu.Unlock()

	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("first recovery sweep: %v", err)
	}
	if got := staleOpen(t, c.hs); len(got) != 0 {
		t.Fatalf("first recovery sweep under app/store clock skew falsely opened HEALTH_STALE: %+v", got)
	}

	// Healthy task 1 refreshes on the store clock during grace; dead task 2 stays stale.
	c.hs.mu.Lock()
	row := c.hs.health["1"]
	row.EvaluatedAt = storeNow
	c.hs.health["1"] = row
	c.hs.mu.Unlock()

	c.advance(time.Minute)
	storeNow = storeNow.Add(time.Minute)
	if err := e1.SweepNow(ctx); err != nil {
		t.Fatalf("post-grace sweep: %v", err)
	}
	got := staleOpen(t, c.hs)
	if len(got) != 1 || got[0].Subject != "2" {
		t.Fatalf("post-grace HEALTH_STALE = %+v, want only dead task 2", got)
	}
}
