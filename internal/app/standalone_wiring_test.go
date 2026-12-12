package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/api"
	"binlog_server/internal/binlog"
	"binlog_server/internal/config"
	"binlog_server/internal/tasks"
)

func TestApp_StandaloneMetricsCheckpointAgeHasNonEmptyTaskID(t *testing.T) {
	dir := t.TempDir()
	cpStore := tasks.NewMemoryCheckpointStore()
	sched := tasks.NewScheduler(tasks.WithDataDir(dir), tasks.WithCheckpointReader(cpStore))
	t1, err := sched.CreateTask("cluster-a", "cluster-a")
	if err != nil {
		t.Fatalf("CreateTask 1: %v", err)
	}
	t2, err := sched.CreateTask("cluster-b", "cluster-b")
	if err != nil {
		t.Fatalf("CreateTask 2: %v", err)
	}
	if err := cpStore.UpsertCheckpoint(context.Background(), t1.ID, binlog.Checkpoint{File: "mysql-bin.000001", Pos: 197}); err != nil {
		t.Fatalf("UpsertCheckpoint 1: %v", err)
	}
	if err := cpStore.UpsertCheckpoint(context.Background(), t2.ID, binlog.Checkpoint{File: "mysql-bin.000002", Pos: 345}); err != nil {
		t.Fatalf("UpsertCheckpoint 2: %v", err)
	}
	now := time.Now().UTC()
	sched.ReportReplicationProgress(t1.ID, now, "mysql-bin.000001", 197, true)
	sched.ReportReplicationProgress(t2.ID, now, "mysql-bin.000002", 345, true)

	handler := api.NewServer(sched)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`binlog_server_checkpoint_age_seconds{task_id="` + t1.ID + `"}`,
		`binlog_server_checkpoint_age_seconds{task_id="` + t2.ID + `"}`,
		`binlog_server_replication_lag_seconds{task_id="` + t1.ID + `"}`,
		`binlog_server_replication_lag_seconds{task_id="` + t2.ID + `"}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %s in /metrics, body:\n%s", want, body)
		}
	}
	if strings.Contains(body, `binlog_server_checkpoint_age_seconds{task_id=""}`) {
		t.Fatalf("checkpoint_age_seconds emitted empty task_id label:\n%s", body)
	}
}

func TestStandaloneStoreRunOptions_SharesCheckpointStoreBetweenSchedulerAndRunner(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir}
	opts, runnerOpts := standaloneStoreRunOptions(cfg, false, nil, nil)

	sched := tasks.NewScheduler(append(opts, tasks.WithDataDir(dir))...)
	task, err := sched.CreateTask("standalone-latest", "standalone-latest")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.ConfigureStart(task.ID, tasks.StartConfig{Mode: tasks.StartModeLatest}); err != nil {
		t.Fatalf("ConfigureStart: %v", err)
	}
	// Wiring a runner with the returned runnerOpts must not panic and must
	// attach the shared MemoryCheckpointStore to the scheduler.
	if len(runnerOpts) == 0 {
		t.Fatal("expected standaloneStoreRunOptions to return runner checkpoint option")
	}
	if _, ok, err := sched.GetCheckpoint(context.Background(), task.ID); err != nil || ok {
		t.Fatalf("expected empty checkpoint before run, got ok=%v err=%v", ok, err)
	}

	optsWithUpload, runnerOptsWithUpload := standaloneStoreRunOptions(cfg, true, nil, nil)
	if len(optsWithUpload) != len(opts)+1 || len(runnerOptsWithUpload) != len(runnerOpts)+1 {
		t.Fatalf("expected upload mode to add standalone FileCatalogStore to both scheduler (%d vs %d) and runner (%d vs %d)",
			len(optsWithUpload), len(opts), len(runnerOptsWithUpload), len(runnerOpts))
	}
}

type exclusiveRegistrationMetaStore struct {
	*fakeAppMetaStore
	mu     sync.Mutex
	owners map[string]string
}

func newExclusiveRegistrationMetaStore() *exclusiveRegistrationMetaStore {
	return &exclusiveRegistrationMetaStore{
		fakeAppMetaStore: &fakeAppMetaStore{acquireOK: true, renewOK: true},
		owners:           make(map[string]string),
	}
}

func (s *exclusiveRegistrationMetaStore) AcquireWorkerRegistration(_ context.Context, workerID, sessionID string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, exists := s.owners[workerID]; exists && cur != sessionID {
		return false, nil
	}
	s.owners[workerID] = sessionID
	return true, nil
}

func (s *exclusiveRegistrationMetaStore) RenewWorkerRegistration(_ context.Context, workerID, sessionID string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owners[workerID] == sessionID, nil
}

func (s *exclusiveRegistrationMetaStore) ReleaseWorkerRegistration(_ context.Context, workerID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owners[workerID] == sessionID {
		delete(s.owners, workerID)
	}
	return nil
}

func TestApp_StandaloneRejectsSharedMetaDSNAndAllowsSameNodeCrashRestart(t *testing.T) {
	store := newExclusiveRegistrationMetaStore()
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) { return store, nil }
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	dirA := t.TempDir()
	dirB := t.TempDir()

	ctxA, cancelA := context.WithCancel(context.Background())
	appA := New(config.Config{
		DataDir:    dirA,
		MetaDSN:    "fake-meta",
		Mode:       "standalone",
		ListenAddr: "127.0.0.1:0",
	})
	errChA := make(chan error, 1)
	go func() { errChA <- appA.Run(ctxA) }()
	waitReady(t, appA)

	// A second standalone process pointing at the same meta_dsn with a different
	// data_dir must fail fast rather than running upload retries against A's files.
	appB := New(config.Config{
		DataDir:    dirB,
		MetaDSN:    "fake-meta",
		Mode:       "standalone",
		ListenAddr: "127.0.0.1:0",
	})
	errB := appB.Run(context.Background())
	if errB == nil || !strings.Contains(errB.Error(), "worker_id is already in use: standalone") {
		cancelA()
		waitRunExit(t, errChA)
		t.Fatalf("expected second standalone on shared meta_dsn to be rejected, got %v", errB)
	}

	// Even if someone copies A's data_dir (including .node_id) to a second
	// directory and starts another standalone against the same meta_dsn, it must
	// derive a different session ID and be rejected.
	dirCopy := t.TempDir()
	rawNodeID, err := os.ReadFile(filepath.Join(dirA, ".node_id"))
	if err != nil {
		cancelA()
		waitRunExit(t, errChA)
		t.Fatalf("read A .node_id: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirCopy, ".node_id"), rawNodeID, 0o600); err != nil {
		cancelA()
		waitRunExit(t, errChA)
		t.Fatalf("write copied .node_id: %v", err)
	}
	appCopy := New(config.Config{
		DataDir:    dirCopy,
		MetaDSN:    "fake-meta",
		Mode:       "standalone",
		ListenAddr: "127.0.0.1:0",
	})
	errCopy := appCopy.Run(context.Background())
	if errCopy == nil || !strings.Contains(errCopy.Error(), "worker_id is already in use: standalone") {
		cancelA()
		waitRunExit(t, errChA)
		t.Fatalf("expected copied data_dir standalone on shared meta_dsn to be rejected, got %v", errCopy)
	}

	// Capture A's persisted node session ID before stopping A, then re-seed the
	// registration row to simulate an abrupt crash where Release was skipped.
	store.mu.Lock()
	nodeSessionA := store.owners["standalone"]
	store.mu.Unlock()
	if nodeSessionA == "" {
		cancelA()
		waitRunExit(t, errChA)
		t.Fatal("expected standalone worker registration to be held")
	}

	cancelA()
	waitRunExit(t, errChA)

	store.mu.Lock()
	store.owners["standalone"] = nodeSessionA
	store.mu.Unlock()

	// Restarting on the same data_dir reuses the persisted node ID and succeeds
	// immediately without waiting for TTL expiry.
	ctxA2, cancelA2 := context.WithCancel(context.Background())
	appA2 := New(config.Config{
		DataDir:    dirA,
		MetaDSN:    "fake-meta",
		Mode:       "standalone",
		ListenAddr: "127.0.0.1:0",
	})
	errChA2 := make(chan error, 1)
	go func() { errChA2 <- appA2.Run(ctxA2) }()
	waitReady(t, appA2)
	cancelA2()
	waitRunExit(t, errChA2)
}
