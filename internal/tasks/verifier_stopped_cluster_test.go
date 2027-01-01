package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/assurance"
	"binlog_server/internal/health"
)

type sharedFindingStore struct {
	mu   sync.Mutex
	rows map[findingKey]Finding
}

func newSharedFindingStore() *sharedFindingStore {
	return &sharedFindingStore{rows: map[findingKey]Finding{}}
}

func (s *sharedFindingStore) UpsertFinding(_ context.Context, f Finding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := findingKey{f.TaskID, f.Kind, f.Subject}
	if prev, ok := s.rows[key]; ok && prev.Open() && f.FirstSeen.After(prev.FirstSeen) {
		f.FirstSeen = prev.FirstSeen
	}
	s.rows[key] = f
	return nil
}

func (s *sharedFindingStore) ListFindings(_ context.Context, taskID string, includeResolved bool, limit int) ([]Finding, error) {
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
	sortFindings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *sharedFindingStore) ListOpenFindings(_ context.Context, limit int) ([]Finding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Finding
	for _, f := range s.rows {
		if f.Open() {
			out = append(out, f)
		}
	}
	sortFindings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type clusterVerifyEnv struct {
	store    *clusterCoverStore
	files    *fakeFileStore
	findings *sharedFindingStore
	leases   *MemoryLease
	hs       *leaseHealthStore
	objs     *clusterMemObjects
}

func newClusterVerifyEnv() *clusterVerifyEnv {
	leases := NewMemoryLease()
	return &clusterVerifyEnv{
		store:    newClusterCoverStore(),
		files:    newFakeFileStore(),
		findings: newSharedFindingStore(),
		leases:   leases,
		hs:       newLeaseHealthStore(leases),
		objs:     newClusterMemObjects(),
	}
}

func (e *clusterVerifyEnv) newNode(t *testing.T, id, dataDir, storageMode string, controlPlaneOnly, withObjects bool) (*Scheduler, *Evaluator, *Verifier) {
	t.Helper()
	opts := []Option{
		WithDataDir(dataDir),
		WithStore(e.store),
		WithFileStore(e.files),
		WithFindingStore(e.findings),
		WithClusterLeaseManager(e.leases),
		WithClusterMode(),
		WithStorageMode(storageMode),
	}
	if !controlPlaneOnly {
		opts = append(opts, WithClusterWorkerID(id))
	}
	if withObjects {
		opts = append(opts, WithFileUploader(e.objs))
	}
	s := NewScheduler(opts...)
	ev := NewEvaluator(s, EvaluatorConfig{
		Store:            e.hs,
		Cluster:          true,
		NodeID:           id,
		ControlPlaneOnly: controlPlaneOnly,
		Instance:         id + "-inst",
		Sweep:            5 * time.Second,
	})
	var objStore assurance.ObjectStore
	if withObjects {
		objStore = NewObjectStore(e.objs)
	}
	v := NewVerifier(s, VerifierConfig{
		DataDir:           dataDir,
		Every:             time.Hour,
		BudgetBytesPerSec: -1,
		RotationPeriods:   1,
		Allows:            s.VerifyAllows,
		Objects:           objStore,
	})
	s.SetVerifier(v)
	return s, ev, v
}

func (e *clusterVerifyEnv) setHealthChainOwner(taskID, owner string) {
	e.hs.mu.Lock()
	st := e.hs.stored[taskID]
	st.ChainOwner = owner
	e.hs.stored[taskID] = st
	e.hs.mu.Unlock()
	e.store.setChainOwner(taskID, owner)
}

func flushSync(s *Scheduler) {
	s.FlushFindings(context.Background())
}

func assertNoTaskLease(t *testing.T, leases *MemoryLease, taskID string) {
	t.Helper()
	owner, _, present, err := leases.ViewLease(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if present && owner != "" {
		t.Fatalf("stopped-task verifier must not acquire replication lease: owner=%q", owner)
	}
}

func setupPerNodeStoppedFixture(t *testing.T, env *clusterVerifyEnv, workerADir string, now time.Time) (Task, []byte, string, string) {
	t.Helper()
	task := Task{
		ID: "31", Name: "stopped-per-node", ClusterKey: "stopped-per-node",
		State: StateStopped, DesiredRun: TaskDesiredStop,
		Source: SourceConfig{Host: "10.0.0.31", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := env.store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	env.setHealthChainOwner(task.ID, "worker-a")
	env.store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-a", Status: "ONLINE", LastSeenAt: time.Now().UTC()})

	raw, err := os.ReadFile(filepath.Join("..", "binlog", "testdata", "ledger", "live", "mysql-bin.000003"))
	if err != nil {
		t.Fatal(err)
	}
	taskDirA := filepath.Join(workerADir, task.ID)
	if err := os.MkdirAll(taskDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	segPath := filepath.Join(taskDirA, "mysql-bin.000003")
	if err := os.WriteFile(segPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	objKey := "binlog/31/mysql-bin.000003"
	env.objs.put(objKey, raw)
	env.files.files[task.ID] = []BinlogFile{
		{
			TaskID: task.ID, FileName: "mysql-bin.000003", FilePath: segPath,
			State: "SEALED", SizeBytes: int64(len(raw)), SHA256: hex.EncodeToString(sum[:]),
			UploadState: "UPLOADED", Checksum: ChecksumMatch, ObjectKey: objKey,
			SealedAt: now.Add(-2 * time.Hour), UploadedAt: now.Add(-time.Hour),
		},
	}
	return task, raw, objKey, taskDirA
}

func assertOpenFindingKind(t *testing.T, s *Scheduler, taskID, wantKind string) {
	t.Helper()
	open, err := s.ListFindings(context.Background(), taskID, false, 100)
	if err != nil {
		t.Fatal(err)
	}
	if wantKind == "" {
		if len(open) != 0 {
			t.Fatalf("expected no open findings, got %+v", open)
		}
		return
	}
	if len(open) != 1 || string(open[0].Kind) != wantKind || open[0].Severity != FindingCritical {
		t.Fatalf("expected CRITICAL %s, got %+v", wantKind, open)
	}
}

func TestClusterStoppedVerify_PerNodeChainOwnerOnline(t *testing.T) {
	env := newClusterVerifyEnv()
	workerADir := t.TempDir()
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	workerA, _, verA := env.newNode(t, "worker-a", workerADir, "per_node", false, true)
	workerB, _, verB := env.newNode(t, "worker-b", t.TempDir(), "per_node", false, true)
	cp, evCP, verCP := env.newNode(t, "cp-1", t.TempDir(), "per_node", true, true)
	if !evCP.refreshHealthLease(context.Background()) {
		t.Fatal("cp-1 failed to acquire _health lease")
	}

	task, _, _, _ := setupPerNodeStoppedFixture(t, env, workerADir, now)

	// Only online chain_owner verifies; _health holder and peer workers skip.
	if ok, err := workerA.VerifyAllows(context.Background(), task.ID); err != nil || !ok {
		t.Fatalf("chain_owner worker-a should be allowed: ok=%v err=%v", ok, err)
	}
	if ok, err := cp.VerifyAllows(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("cp-1 should defer to online chain_owner: ok=%v err=%v", ok, err)
	}
	if ok, err := workerB.VerifyAllows(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("non-owner worker-b should skip: ok=%v err=%v", ok, err)
	}

	verCP.Pass(context.Background(), now)
	verB.Pass(context.Background(), now)
	if _, checked := cp.VerifyMetrics().Tasks[task.ID]; checked {
		t.Fatal("cp-1 should not have verified while chain_owner is online")
	}
	if _, checked := workerB.VerifyMetrics().Tasks[task.ID]; checked {
		t.Fatal("worker-b should not have verified")
	}

	verA.Pass(context.Background(), now)
	flushSync(workerA)
	if m, ok := workerA.VerifyMetrics().Tasks[task.ID]; !ok || !m.HaveLastVerified {
		t.Fatalf("worker-a did not verify stopped task: %+v", workerA.VerifyMetrics().Tasks)
	}
	assertOpenFindingKind(t, cp, task.ID, "")
	assertNoTaskLease(t, env.leases, task.ID)
}

func TestClusterStoppedVerify_PerNodeHealthFallbackAndCrossNodeClose(t *testing.T) {
	env := newClusterVerifyEnv()
	workerADir := t.TempDir()
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	workerA, _, verA := env.newNode(t, "worker-a", workerADir, "per_node", false, true)
	cp, evCP, verCP := env.newNode(t, "cp-1", t.TempDir(), "per_node", true, true)
	if !evCP.refreshHealthLease(context.Background()) {
		t.Fatal("cp-1 failed to acquire _health lease")
	}

	task, raw, objKey, taskDirA := setupPerNodeStoppedFixture(t, env, workerADir, now)
	// Add an unuploaded local-only segment to ensure object-only fallback never raises false I6_MISSING_LOCAL.
	env.files.files[task.ID] = append(env.files.files[task.ID], BinlogFile{
		TaskID: task.ID, FileName: "mysql-bin.000004", FilePath: filepath.Join(taskDirA, "mysql-bin.000004"),
		State: "SEALED", SizeBytes: 64, UploadState: "LOCAL_ONLY", SealedAt: now.Add(-30 * time.Minute),
	})
	env.store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-a", Status: "OFFLINE", LastSeenAt: time.Now().UTC().Add(-time.Minute)})

	// Clean fallback pass on cp-1 (_health holder).
	if ok, err := cp.VerifyAllows(context.Background(), task.ID); err != nil || !ok {
		t.Fatalf("cp-1 should verify stopped task when chain_owner is offline: ok=%v err=%v", ok, err)
	}
	verCP.Pass(context.Background(), now)
	flushSync(cp)
	assertOpenFindingKind(t, cp, task.ID, "")
	if m, ok := cp.VerifyMetrics().Tasks[task.ID]; !ok || !m.HaveLastVerified {
		t.Fatalf("cp-1 verify metrics did not advance: %+v", cp.VerifyMetrics().Tasks)
	}

	// Corrupt object -> cp-1 opens OBJECT_CORRUPT without mutating task state or lease.
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-1] ^= 0xff
	env.objs.put(objKey, corrupt)
	verCP.Pass(context.Background(), now.Add(2*time.Hour))
	flushSync(cp)
	assertOpenFindingKind(t, cp, task.ID, assurance.KindObjectCorrupt)
	assertNoTaskLease(t, env.leases, task.ID)
	storedTask, err := env.store.GetTask(context.Background(), task.ID)
	if err != nil || storedTask.State != StateStopped || storedTask.DesiredRun != TaskDesiredStop || storedTask.OwnerWorkerID != "" || storedTask.Epoch != 0 {
		t.Fatalf("stopped-task verification mutated task ownership: %+v err=%v", storedTask, err)
	}

	// Repair object -> cp-1 closes OBJECT_CORRUPT.
	env.objs.put(objKey, raw)
	verCP.Pass(context.Background(), now.Add(4*time.Hour))
	flushSync(cp)
	assertOpenFindingKind(t, cp, task.ID, "")

	// Delete object -> cp-1 opens I6_MISSING_OBJECT -> restore object -> returning worker-a closes it cross-node.
	env.objs.remove(objKey)
	verCP.Pass(context.Background(), now.Add(5*time.Hour))
	flushSync(cp)
	assertOpenFindingKind(t, cp, task.ID, assurance.KindObjectMissing)

	env.objs.put(objKey, raw)
	env.files.files[task.ID] = env.files.files[task.ID][:1]
	env.store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-a", Status: "ONLINE", LastSeenAt: time.Now().UTC()})
	verA.Pass(context.Background(), now.Add(6*time.Hour))
	flushSync(workerA)
	assertOpenFindingKind(t, cp, task.ID, "")

	// Concurrent live lease on task immediately blocks stopped-task verification.
	if _, ok, err := env.leases.Acquire(context.Background(), task.ID, "worker-b", time.Minute); err != nil || !ok {
		t.Fatalf("acquire lease failed: ok=%v err=%v", ok, err)
	}
	if ok, err := workerA.VerifyAllows(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("live lease must block stopped-task verification on worker-a: ok=%v err=%v", ok, err)
	}
	if ok, err := cp.VerifyAllows(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("live lease must block stopped-task verification on cp-1: ok=%v err=%v", ok, err)
	}
}

func TestClusterStoppedVerify_SharedStorageSingleHolderAndRace(t *testing.T) {
	env := newClusterVerifyEnv()
	sharedDir := t.TempDir()

	cp1, ev1, ver1 := env.newNode(t, "cp-1", sharedDir, "shared", true, true)
	cp2, ev2, ver2 := env.newNode(t, "cp-2", sharedDir, "shared", true, true)

	// Only cp-1 acquires _health.
	if !ev1.refreshHealthLease(context.Background()) {
		t.Fatal("cp-1 failed to acquire _health")
	}
	if ev2.refreshHealthLease(context.Background()) {
		t.Fatal("cp-2 should not hold _health while cp-1 holds it")
	}

	task := Task{
		ID: "44", Name: "stopped-shared", ClusterKey: "stopped-shared",
		State: StateStopped, DesiredRun: TaskDesiredStop,
		Source: SourceConfig{Host: "10.0.0.44", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := env.store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(sharedDir, task.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := make([]byte, 64)
	copy(bad[:4], []byte{0xfe, 'b', 'i', 'n'})
	segPath := filepath.Join(taskDir, "mysql-bin.000001")
	if err := os.WriteFile(segPath, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	env.files.files[task.ID] = []BinlogFile{
		{
			TaskID: task.ID, FileName: "mysql-bin.000001", FilePath: segPath,
			State: "SEALED", SizeBytes: int64(len(bad)), UploadState: "LOCAL_ONLY",
			SealedAt: now.Add(-time.Hour),
		},
	}

	// Only cp-1 (_health holder) verifies; cp-2 skips (no duplicate verification storm).
	if ok, err := cp1.VerifyAllows(context.Background(), task.ID); err != nil || !ok {
		t.Fatalf("shared _health holder should verify: ok=%v err=%v", ok, err)
	}
	if ok, err := cp2.VerifyAllows(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("non-_health replica must skip in shared mode: ok=%v err=%v", ok, err)
	}

	// Run concurrent passes under -race to verify lock safety and single-node execution.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ver1.Pass(context.Background(), now)
	}()
	go func() {
		defer wg.Done()
		ver2.Pass(context.Background(), now)
	}()
	wg.Wait()
	flushSync(cp1)
	flushSync(cp2)

	if _, checked := cp2.VerifyMetrics().Tasks[task.ID]; checked {
		t.Fatal("cp-2 should not have verified task 44")
	}
	open, err := cp1.ListFindings(context.Background(), task.ID, false, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || string(open[0].Kind) != assurance.KindVerifyFailed {
		t.Fatalf("expected VERIFY_FAILED on corrupt shared local segment of stopped task, got %+v", open)
	}
	assertNoTaskLease(t, env.leases, task.ID)

	// Managed findings in shared store must never be touched by verifier.
	if err := env.findings.UpsertFinding(context.Background(), Finding{
		TaskID: task.ID, Kind: FindingKind(health.TaskFailed), Subject: "SOURCE_AUTH",
		Severity: FindingCritical, Detail: "auth failed", FirstSeen: now, LastSeen: now, Count: 1,
	}); err != nil {
		t.Fatal(err)
	}
	ver1.Pass(context.Background(), now.Add(time.Hour))
	flushSync(cp1)
	openAfter, err := env.findings.ListFindings(context.Background(), task.ID, false, 100)
	if err != nil {
		t.Fatal(err)
	}
	hasManaged := false
	for _, f := range openAfter {
		if f.Kind == FindingKind(health.TaskFailed) {
			hasManaged = true
		}
	}
	if !hasManaged {
		t.Fatalf("verifier must never close evaluator-managed findings: %+v", openAfter)
	}
}
