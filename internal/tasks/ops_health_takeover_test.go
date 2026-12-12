package tasks

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
)

func TestNonOwnerHealthRecoversWhenOwnerClosesSegmentMissing(t *testing.T) {
	ctx := context.Background()
	leases := NewMemoryLease()
	hs := newLeaseHealthStore(leases)
	store := newFakeStore()

	task := Task{
		ID:            "1",
		Name:          "t1",
		State:         StateRunning,
		DesiredRun:    TaskDesiredRun,
		OwnerWorkerID: "w1",
		Epoch:         1,
	}
	if err := store.UpsertTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	// Owner w1 opens CRITICAL SEGMENT_MISSING in the shared store.
	segKey := health.Key{TaskID: "1", Kind: health.SegmentMissing, Subject: "mysql-bin.000001"}
	hs.mu.Lock()
	hs.open["1"] = map[health.Key]health.Finding{
		segKey: {
			TaskID:   "1",
			Kind:     health.SegmentMissing,
			Subject:  "mysql-bin.000001",
			Severity: health.Critical,
			Detail:   "segment missing on w1",
		},
	}
	hs.mu.Unlock()

	// Non-owner w2 starts up, loads open findings into b.open, and attaches its evaluator.
	s2 := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("w2"),
		WithFindingStore(hs),
	)
	if err := s2.LoadOpenFindings(ctx); err != nil {
		t.Fatalf("LoadOpenFindings: %v", err)
	}
	_ = NewEvaluator(s2, EvaluatorConfig{
		Store:   hs,
		Cluster: true,
		NodeID:  "w2",
	})

	if sum := s2.HealthSummary(ctx); sum.Status != HealthDegraded {
		t.Fatalf("before close: non-owner health = %+v, want degraded", sum)
	}

	// Owner w1 resolves SEGMENT_MISSING in the shared store.
	hs.mu.Lock()
	delete(hs.open["1"], segKey)
	hs.mu.Unlock()

	// Non-owner w2 must immediately see HealthOK and 0 open findings without resurrecting b.open.
	if sum := s2.HealthSummary(ctx); sum.Status != HealthOK {
		t.Fatalf("after owner close: non-owner health = %+v, want ok", sum)
	}
	open, err := s2.OpenFindings(ctx, 50)
	if err != nil {
		t.Fatalf("OpenFindings: %v", err)
	}
	for _, f := range open {
		if f.Kind == FindingKind(health.SegmentMissing) && f.Open() {
			t.Fatalf("non-owner resurrected closed SEGMENT_MISSING: %+v", open)
		}
	}
	counts, err := s2.OpenFindingCounts(ctx)
	if err != nil {
		t.Fatalf("OpenFindingCounts: %v", err)
	}
	if counts["1"] != 0 {
		t.Fatalf("OpenFindingCounts[1] = %d, want 0", counts["1"])
	}

	// A genuinely unsaved local finding (not flushed to store) must still degrade health.
	s2.findings.report(Finding{
		TaskID:   "1",
		Kind:     FindingDiskListFailed,
		Subject:  "local",
		Severity: FindingCritical,
		Detail:   "local unsaved failure",
	})
	if sum := s2.HealthSummary(ctx); sum.Status != HealthDegraded {
		t.Fatalf("with unsaved local critical finding: health = %+v, want degraded", sum)
	}
}

func TestStaleOwnerDumpCleanupDoesNotKillNewerEpochLiveDump(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	leases := NewMemoryLease()

	// Seed worker n2 as the live owner at epoch 2 with Held dump connection 202.
	ep1, ok, err := leases.Acquire(ctx, "1", "n1", 50*time.Millisecond)
	if err != nil || !ok || ep1 != 1 {
		t.Fatalf("acquire n1: ep=%d ok=%v err=%v", ep1, ok, err)
	}
	leases.mu.Lock()
	row := leases.rows["1"]
	row.expire = time.Now().Add(-time.Second)
	leases.rows["1"] = row
	leases.mu.Unlock()

	ep2, ok, err := leases.Acquire(ctx, "1", "n2", time.Minute)
	if err != nil || !ok || ep2 != 2 {
		t.Fatalf("acquire n2: ep=%d ok=%v err=%v", ep2, ok, err)
	}

	n2Task := Task{
		ID:            "1",
		Name:          "t1",
		State:         StateRunning,
		DesiredRun:    TaskDesiredRun,
		OwnerWorkerID: "n2",
		Epoch:         2,
		Source:        SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"},
		PendingDumpCleanup: &DumpCleanup{
			ConnectionID: 202,
			Host:         "127.0.0.1",
			Port:         3306,
			Held:         true,
			Epoch:        2,
		},
	}
	if err := store.UpsertTask(ctx, n2Task); err != nil {
		t.Fatal(err)
	}

	var killMu sync.Mutex
	var killed []uint32
	killer := func(_ SourceConfig, connID uint32) error {
		killMu.Lock()
		killed = append(killed, connID)
		killMu.Unlock()
		return nil
	}

	// Stale worker n1 resumes from SIGSTOP while still holding its old epoch-1 local run.
	s1 := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("n1"),
		WithLeaseClock(NewLeaseClock()),
	)
	n1Task := n2Task
	n1Task.OwnerWorkerID = "n1"
	n1Task.Epoch = 1
	n1Task.PendingDumpCleanup = nil
	done := make(chan struct{})
	s1.mu.Lock()
	s1.dumpKiller = killer
	s1.tasks["1"] = n1Task
	s1.runs["1"] = done
	s1.leaseClock.Confirm("1", 1, time.Now(), time.Minute)
	s1.mu.Unlock()

	// syncTasksFromStore while n1's run is still open must NOT adopt n2's epoch-2 Held marker.
	if err := s1.syncTasksFromStore(); err != nil {
		t.Fatalf("syncTasksFromStore: %v", err)
	}
	s1.mu.Lock()
	if m, has := s1.pendingDumps["1"]; has && m.ConnectionID == 202 {
		s1.mu.Unlock()
		t.Fatalf("n1 adopted newer epoch-2 held dump marker during live epoch-1 run: %+v", m)
	}
	// Even if n2's marker somehow landed in pendingDumps before yield, yield + retry must NOT kill n2's live dump.
	s1.pendingDumps["1"] = *n2Task.PendingDumpCleanup
	s1.yieldLostLeaseLocked("1", 1)
	delete(s1.runs, "1")
	close(done)
	s1.mu.Unlock()

	s1.retryPendingDumpCleanups()
	killMu.Lock()
	gotKilled := append([]uint32(nil), killed...)
	killMu.Unlock()
	if len(gotKilled) != 0 {
		t.Fatalf("stale owner killed newer epoch live dump connections: %v", gotKilled)
	}

	// Once n2's epoch-2 lease genuinely expires, cleanup IS allowed to kill conn 202.
	leases.mu.Lock()
	row2 := leases.rows["1"]
	row2.expire = time.Now().Add(-time.Second)
	leases.rows["1"] = row2
	leases.mu.Unlock()

	s1.retryPendingDumpCleanups()
	killMu.Lock()
	gotKilled = append([]uint32(nil), killed...)
	killMu.Unlock()
	if len(gotKilled) != 1 || gotKilled[0] != 202 {
		t.Fatalf("after n2 lease expired, killed=%v, want [202]", gotKilled)
	}
}

type schemaAbsentCursorStore struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (s *schemaAbsentCursorStore) LoadRehashCursor(context.Context) (string, string, error) {
	return "", "", nil
}

func (s *schemaAbsentCursorStore) SaveRehashCursor(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.err
}

func TestRehasherLogsSchemaAbsentOnce(t *testing.T) {
	cs := &schemaAbsentCursorStore{err: healthstore.ErrSchemaAbsent}
	e := NewEvaluator(NewScheduler(), EvaluatorConfig{RehashCursor: cs})
	r := NewRehasher(e, 4<<20)

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)

	for i := 0; i < 5; i++ {
		r.mu.Lock()
		r.cursorTask, r.cursorSeg, r.cursorDirty = "1", "mysql-bin.000001", true
		r.mu.Unlock()
		r.flushCursor(context.Background())
	}
	if got := strings.Count(buf.String(), "rehash cursor save:"); got != 1 {
		t.Fatalf("expected ErrSchemaAbsent logged once across 5 flushes, got %d logs:\n%s", got, buf.String())
	}

	// After schema recovers, a subsequent non-schema error still logs.
	cs.mu.Lock()
	cs.err = nil
	cs.mu.Unlock()
	r.mu.Lock()
	r.cursorTask, r.cursorSeg, r.cursorDirty = "1", "mysql-bin.000002", true
	r.mu.Unlock()
	r.flushCursor(context.Background())

	cs.mu.Lock()
	cs.err = errors.New("temporary db error")
	cs.mu.Unlock()
	r.mu.Lock()
	r.cursorTask, r.cursorSeg, r.cursorDirty = "1", "mysql-bin.000003", true
	r.mu.Unlock()
	r.flushCursor(context.Background())
	if got := strings.Count(buf.String(), "rehash cursor save:"); got != 2 {
		t.Fatalf("expected subsequent non-schema error to log, got %d logs:\n%s", got, buf.String())
	}
}

type hookFindingStore struct {
	mu           sync.Mutex
	rows         map[findingKey]Finding
	onListOpen   func()
	onUpsertHook func(f Finding)
}

func (s *hookFindingStore) UpsertFinding(_ context.Context, f Finding) error {
	if s.onUpsertHook != nil {
		s.onUpsertHook(f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[findingKey]Finding{}
	}
	s.rows[findingKey{f.TaskID, f.Kind, f.Subject}] = f
	return nil
}

func (s *hookFindingStore) ListFindings(_ context.Context, taskID string, includeResolved bool, _ int) ([]Finding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Finding
	for _, f := range s.rows {
		if f.TaskID != taskID {
			continue
		}
		if !includeResolved && !f.Open() {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

func (s *hookFindingStore) ListOpenFindings(_ context.Context, _ int) ([]Finding, error) {
	s.mu.Lock()
	var out []Finding
	for _, f := range s.rows {
		if f.Open() {
			out = append(out, f)
		}
	}
	hook := s.onListOpen
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

func TestOpenFindings_LinearizableAcrossFlushAndIsolatedPerKey(t *testing.T) {
	ctx := context.Background()
	store := &hookFindingStore{rows: map[findingKey]Finding{}}
	sched := NewScheduler(WithFindingStore(store))

	// Case 1: DRILL_FAILED is pending locally; ListOpenFindings reads before flush
	// commits, then flush completes before localOpenForMerge runs.
	sched.Report(Finding{
		TaskID:   "1",
		Kind:     FindingDrillFailed,
		Subject:  "drill",
		Severity: FindingCritical,
		Detail:   "replay missed target gtid",
	})
	var flushedOnce sync.Once
	store.onListOpen = func() {
		flushedOnce.Do(func() {
			sched.FlushFindings(ctx)
		})
	}
	got, err := sched.OpenFindings(ctx, 100)
	if err != nil {
		t.Fatalf("OpenFindings across flush: %v", err)
	}
	foundDrill := false
	for _, f := range got {
		if f.TaskID == "1" && f.Kind == FindingDrillFailed {
			foundDrill = true
		}
	}
	if !foundDrill {
		t.Fatalf("critical DRILL_FAILED vanished across flush window: got %+v", got)
	}
	store.onListOpen = nil

	// Case 2: an unrelated stale finding lingers in local b.open (already closed in store)
	// while a different finding is actively in-flight in UpsertFinding. The unrelated
	// stale finding must NOT be resurrected during that flush.
	staleKey := findingKey{"2", FindingDumpStalled, "stale-old"}
	sched.findings.mu.Lock()
	sched.findings.open[staleKey] = Finding{
		TaskID:   "2",
		Kind:     FindingDumpStalled,
		Subject:  "stale-old",
		Severity: FindingWarning,
		Detail:   "closed elsewhere",
	}
	sched.findings.mu.Unlock()

	upsertEntered := make(chan struct{})
	releaseUpsert := make(chan struct{})
	store.onUpsertHook = func(f Finding) {
		if f.TaskID == "3" && f.Kind == FindingRetryLoopFailed {
			close(upsertEntered)
			<-releaseUpsert
		}
	}
	sched.Report(Finding{
		TaskID:   "3",
		Kind:     FindingRetryLoopFailed,
		Subject:  "task",
		Severity: FindingCritical,
		Detail:   "retry failed",
	})
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		sched.FlushFindings(ctx)
	}()
	<-upsertEntered

	duringFlush, err := sched.OpenFindings(ctx, 100)
	close(releaseUpsert)
	<-flushDone
	if err != nil {
		t.Fatalf("OpenFindings during unrelated flush: %v", err)
	}
	sawInflight := false
	for _, f := range duringFlush {
		if f.TaskID == "3" && f.Kind == FindingRetryLoopFailed {
			sawInflight = true
		}
		if f.TaskID == "2" && f.Kind == FindingDumpStalled {
			t.Fatalf("unrelated stale local finding resurrected during another key's flush: %+v", duringFlush)
		}
	}
	if !sawInflight {
		t.Fatalf("expected in-flight finding to stay visible, got %+v", duringFlush)
	}
}
