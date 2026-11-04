// Package app provides module-level functionality for app.
// input: runtime config/template, persisted active tasks, resolved cluster worker id, scheduler/runner/meta store dependencies, process context
// output: application lifecycle plus real-route production auth, anonymous Console UI, swagger auth, empty encryption-key refuse, TaskStore page/get fakes, worker-only, ClaimRunnableTasks recovery, and claim-loop regression coverage; waitRunExit waits out the runner, background and finding shutdown budgets, and StartAndServeHealth plus ProductionAuth use a 2s bound, their own HTTP client, and a private data directory
// pos: application composition layer that wires modules into runnable service modes
// note: if this file changes, update this header and module README.md.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/config"
	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/replication"
	"binlog_server/internal/tasks"
)

type fakeAppMetaStore struct {
	regMu sync.Mutex

	acquireOK      bool
	acquireOKAfter int
	acquireCalls   int
	renewOK        bool
	renewErr       error
	renewCalls     int
	releaseCalls   int
	heartbeats     []tasks.WorkerHeartbeat
	listTasks      []tasks.Task
	waitRenewCalls chan struct{}
}

func (s *fakeAppMetaStore) Close() error { return nil }

// The evaluator always runs, so the fake meta store must satisfy
// healthstore.Store like the real one does.
func (s *fakeAppMetaStore) ApplyTransitions(_ context.Context, _ string, _ health.Fence, _ []health.Transition, _ health.TaskHealth) (healthstore.Applied, error) {
	return healthstore.Applied{}, nil
}

func (s *fakeAppMetaStore) ListOpenFindingsForTask(_ context.Context, _ string) ([]health.Finding, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) ListHealth(_ context.Context) ([]health.TaskHealth, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) UpsertTask(_ context.Context, task tasks.Task) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	replaced := false
	for i := range s.listTasks {
		if s.listTasks[i].ID == task.ID {
			s.listTasks[i] = task
			replaced = true
			break
		}
	}
	if !replaced {
		s.listTasks = append(s.listTasks, task)
	}
	return nil
}

func (s *fakeAppMetaStore) GetTask(_ context.Context, taskID string) (tasks.Task, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	return tasks.LookupTask(s.listTasks, taskID)
}

func (s *fakeAppMetaStore) ListTasks(_ context.Context) ([]tasks.Task, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	return append([]tasks.Task(nil), s.listTasks...), nil
}

func (s *fakeAppMetaStore) ListTasksPage(_ context.Context, filter tasks.TaskListFilter) ([]tasks.Task, int, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	page, total := tasks.PageTasks(append([]tasks.Task(nil), s.listTasks...), filter)
	return page, total, nil
}

func (s *fakeAppMetaStore) ListStartingUnownedTasks(_ context.Context) ([]tasks.Task, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	return tasks.StartingUnownedTasks(append([]tasks.Task(nil), s.listTasks...)), nil
}

func (s *fakeAppMetaStore) ListTasksWithExpiredLease(_ context.Context) ([]tasks.Task, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) ListFailedUploadBinlogFiles(_ context.Context, _ string, _ int) ([]tasks.BinlogFile, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) DeleteTask(_ context.Context, taskID string) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	filtered := s.listTasks[:0]
	for _, task := range s.listTasks {
		if task.ID != taskID {
			filtered = append(filtered, task)
		}
	}
	s.listTasks = filtered
	return nil
}

func (s *fakeAppMetaStore) LoadCheckpoint(_ context.Context, _ string) (binlog.Checkpoint, bool, error) {
	return binlog.Checkpoint{}, false, nil
}

func (s *fakeAppMetaStore) UpsertCheckpoint(_ context.Context, _ string, _ binlog.Checkpoint) error {
	return nil
}

func (s *fakeAppMetaStore) AppendEvent(_ context.Context, _ tasks.TaskEvent) error { return nil }

func (s *fakeAppMetaStore) ListEvents(_ context.Context, _ string, _ int) ([]tasks.TaskEvent, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) UpsertBinlogFile(_ context.Context, _ tasks.BinlogFile) error { return nil }

func (s *fakeAppMetaStore) ListBinlogFiles(_ context.Context, _ string, _ int) ([]tasks.BinlogFile, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) CountUploadFailures(_ context.Context) (int64, error) { return 0, nil }

func (s *fakeAppMetaStore) ListUploadFailureReasons(_ context.Context, _ string, _ int) ([]tasks.UploadFailureReason, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) ListTaskRuns(_ context.Context, _ string, _ int) ([]tasks.TaskRun, error) {
	return nil, nil
}

func (s *fakeAppMetaStore) ListWorkerHeartbeats(_ context.Context, _ int) ([]tasks.WorkerHeartbeat, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	return append([]tasks.WorkerHeartbeat(nil), s.heartbeats...), nil
}

func (s *fakeAppMetaStore) UpsertWorkerHeartbeat(_ context.Context, hb tasks.WorkerHeartbeat) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	s.heartbeats = append(s.heartbeats, hb)
	return nil
}

func (s *fakeAppMetaStore) AcquireWorkerRegistration(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	s.acquireCalls++
	if s.acquireOKAfter > 0 && s.acquireCalls > s.acquireOKAfter {
		return true, nil
	}
	return s.acquireOK, nil
}

func (s *fakeAppMetaStore) RenewWorkerRegistration(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	s.renewCalls++
	if s.waitRenewCalls != nil {
		select {
		case s.waitRenewCalls <- struct{}{}:
		default:
		}
	}
	return s.renewOK, s.renewErr
}

func (s *fakeAppMetaStore) ReleaseWorkerRegistration(_ context.Context, _, _ string) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	s.releaseCalls++
	return nil
}

func (s *fakeAppMetaStore) snapshot() (acquireCalls, renewCalls, releaseCalls int, heartbeats []tasks.WorkerHeartbeat) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	return s.acquireCalls, s.renewCalls, s.releaseCalls, append([]tasks.WorkerHeartbeat(nil), s.heartbeats...)
}

// TestApp_StartAndServeHealth 验证相关行为。
func TestApp_StartAndServeHealth(t *testing.T) {
	cfg := config.Config{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir()}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Run(ctx)
	}()

	select {
	case <-a.Ready():
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("app did not become ready in time")
	}

	client := appTestClient(t)
	resp, err := client.Get("http://" + a.Addr() + "/healthz")
	if err != nil {
		cancel()
		t.Fatalf("health request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// The idle keep-alive stays in the client's pool until Cleanup. Shutdown
	// has to drop it; closing the client first would hide that.
	cancel()
	waitRunExitWithin(t, errCh, 2*time.Second)
}

func TestApp_ProductionRefusesEmptyEncryptionKey(t *testing.T) {
	t.Setenv("PRODUCTION", "true")
	auth := config.APIAuthConfig{
		Enabled: true, Mode: "bearer", BearerToken: "test-token",
		ProtectAPI: true, ProtectMetrics: true,
	}
	for _, key := range []string{"", "   "} {
		a := New(config.Config{
			ListenAddr:    "127.0.0.1:0",
			EncryptionKey: key,
			API:           config.APIConfig{Auth: auth},
		})
		err := a.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "--encryption-key") {
			t.Fatalf("key %q: expected PRODUCTION to refuse an empty encryption key, got %v", key, err)
		}
		if a.Addr() != "" {
			t.Fatalf("key %q bound a listener: %q", key, a.Addr())
		}
	}
}

// TestApp_ProductionAuthProtectsRealRoutes verifies config reaches the live app router without closing health checks.
func TestApp_ProductionAuthProtectsRealRoutes(t *testing.T) {
	t.Setenv("PRODUCTION", "TRUE")
	t.Setenv("BINLOG_SERVER_API_AUTH_BEARER_TOKEN", "test-token")
	t.Setenv("BINLOG_SERVER_LISTEN_ADDR", "127.0.0.1:0")
	cfg, err := config.LoadConfig(filepath.Join("..", "..", "config.production.example.yaml"))
	if err != nil {
		t.Fatalf("load production template: %v", err)
	}
	if cfg.MetaDSN != "" {
		t.Fatalf("production template must not require metadata credentials, got %q", cfg.MetaDSN)
	}
	cfg.EncryptionKey = "0123456789abcdef0123456789abcdef"
	cfg.DataDir = t.TempDir()
	a := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()
	defer func() {
		cancel()
		waitRunExitWithin(t, errCh, 2*time.Second)
	}()

	waitReady(t, a)
	client := appTestClient(t)
	base := "http://" + a.Addr()
	assertHTTPStatusClient(t, client, base+"/healthz", http.StatusOK)
	for _, path := range []string{"/api/tasks", "/metrics", "/swagger/index.html"} {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected %s without auth to return 401, got %d", path, resp.StatusCode)
		}
		_ = resp.Body.Close()

		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		resp, err = client.Do(req)
		if err != nil {
			t.Fatalf("authorized GET %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected %s with bearer auth to return 200, got %d", path, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}

	uiResp, err := client.Get(base + "/ui/")
	if err != nil {
		t.Fatalf("GET /ui/: %v", err)
	}
	defer uiResp.Body.Close()
	uiBody, err := io.ReadAll(uiResp.Body)
	if err != nil {
		t.Fatalf("read /ui/: %v", err)
	}
	if uiResp.StatusCode != http.StatusOK || len(uiBody) == 0 || !bytes.Contains(uiBody, []byte("Binlog Server Console")) {
		t.Fatalf("expected /ui/ 200 with the console document, got %d body=%q", uiResp.StatusCode, uiBody)
	}
}

// TestApp_ProductionWorkerOnlySkipsControlPlaneAuth verifies a worker-only process has no API surface to protect.
func TestApp_ProductionWorkerOnlySkipsControlPlaneAuth(t *testing.T) {
	t.Setenv("PRODUCTION", "1")
	a := New(config.Config{
		DataDir: t.TempDir(), Mode: "cluster", ListenAddr: "127.0.0.1:0",
		EncryptionKey: "0123456789abcdef0123456789abcdef",
		Cluster:       config.ClusterConfig{Role: "worker", WorkerID: "production-worker", WorkerHealthListenAddr: "127.0.0.1:0"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()
	defer func() {
		cancel()
		waitRunExit(t, errCh)
	}()

	waitReady(t, a)
	if a.Addr() != "" {
		t.Fatalf("worker-only process must not expose control-plane API, got %q", a.Addr())
	}
	assertHTTPStatus(t, "http://"+a.WorkerHealthAddr()+"/healthz", http.StatusOK)
}

// TestApp_ProductionRejectsProgrammaticAuthSecrets verifies App.Run cannot bypass config validation before binding a listener.
func TestApp_ProductionRejectsProgrammaticAuthSecrets(t *testing.T) {
	t.Setenv("PRODUCTION", "true")
	for _, auth := range []config.APIAuthConfig{
		{Enabled: true, Mode: "bearer", ProtectAPI: true, ProtectMetrics: true},
		{Enabled: true, Mode: "bearer", BearerToken: "${TOKEN}", ProtectAPI: true, ProtectMetrics: true},
		{Enabled: true, Mode: "api_key", APIKeyHeader: "X-API-Key", ProtectAPI: true, ProtectMetrics: true},
		{Enabled: true, Mode: "api_key", APIKey: "${TOKEN}", APIKeyHeader: "X-API-Key", ProtectAPI: true, ProtectMetrics: true},
	} {
		a := New(config.Config{
			ListenAddr:    "127.0.0.1:0",
			EncryptionKey: "0123456789abcdef0123456789abcdef",
			API:           config.APIConfig{Auth: auth},
		})
		if err := a.Run(context.Background()); err == nil {
			t.Fatalf("expected auth config %+v to fail before serving", auth)
		}
		if a.Addr() != "" {
			t.Fatalf("invalid auth config bound a listener: %q", a.Addr())
		}
	}
}

// TestApp_ClusterControlPlaneRole 验证相关行为。
func TestApp_ClusterControlPlaneRole(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		Mode:       "cluster",
		DataDir:    t.TempDir(),
		Cluster: config.ClusterConfig{
			Role: "control-plane",
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Run(ctx)
	}()

	waitReady(t, a)

	if a.Addr() == "" {
		t.Fatal("expected control-plane role to expose api listener")
	}
	assertHTTPStatus(t, "http://"+a.Addr()+"/healthz", http.StatusOK)

	createBody := `{
		"name":"cluster-a",
		"cluster_key":"cluster-a-key",
		"source":{"host":"127.0.0.1","port":3306,"user":"repl","password":"secret"}
	}`
	createResp := postJSON(t, "http://"+a.Addr()+"/api/tasks", createBody)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected create status 201, got %d body=%s", createResp.StatusCode, string(createResp.Body))
	}

	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createResp.Body, &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	startResp := postJSON(t, "http://"+a.Addr()+"/api/tasks/"+created.ID+"/start", "")
	if startResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected start status 400 in control-plane role, got %d body=%s", startResp.StatusCode, string(startResp.Body))
	}

	cancel()
	waitRunExit(t, errCh)
}

// TestApp_ClusterWorkerRole 验证相关行为。
func TestApp_ClusterWorkerRole(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		Mode:       "cluster",
		Cluster: config.ClusterConfig{
			Role: "worker",
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Run(ctx)
	}()

	waitReady(t, a)

	if a.Addr() != "" {
		t.Fatalf("expected worker role to skip control-plane listener, got addr=%s", a.Addr())
	}

	cancel()
	waitRunExit(t, errCh)
}

// TestApp_ClusterWorkerRoleWithHealthProbe 验证相关行为。
func TestApp_ClusterWorkerRoleWithHealthProbe(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		Mode:       "cluster",
		Cluster: config.ClusterConfig{
			Role:                   "worker",
			WorkerHealthListenAddr: "127.0.0.1:0",
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Run(ctx)
	}()

	waitReady(t, a)

	if a.Addr() != "" {
		t.Fatalf("expected worker role to skip control-plane listener, got addr=%s", a.Addr())
	}
	if a.WorkerHealthAddr() == "" {
		t.Fatal("expected worker health probe listener to be exposed")
	}

	assertHTTPStatus(t, "http://"+a.WorkerHealthAddr()+"/healthz", http.StatusOK)
	assertHTTPStatus(t, "http://"+a.WorkerHealthAddr()+"/readyz", http.StatusOK)
	assertHTTPStatus(t, "http://"+a.WorkerHealthAddr()+"/api/tasks", http.StatusNotFound)

	cancel()
	waitRunExit(t, errCh)
}

// TestApp_ClusterAllInOneRole 验证相关行为。
func TestApp_ClusterAllInOneRole(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		Mode:       "cluster",
		Cluster: config.ClusterConfig{
			Role: "all-in-one",
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Run(ctx)
	}()

	waitReady(t, a)

	if a.Addr() == "" {
		t.Fatal("expected all-in-one role to expose api listener")
	}
	assertHTTPStatus(t, "http://"+a.Addr()+"/healthz", http.StatusOK)

	createBody := `{
		"name":"cluster-a",
		"cluster_key":"cluster-a-key",
		"source":{"host":"127.0.0.1","port":3306,"user":"repl","password":"secret"}
	}`
	createResp := postJSON(t, "http://"+a.Addr()+"/api/tasks", createBody)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected create status 201, got %d body=%s", createResp.StatusCode, string(createResp.Body))
	}

	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createResp.Body, &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	startResp := postJSON(t, "http://"+a.Addr()+"/api/tasks/"+created.ID+"/start", "")
	if startResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected start status 204 in all-in-one role, got %d body=%s", startResp.StatusCode, string(startResp.Body))
	}

	cancel()
	waitRunExit(t, errCh)
}

type appLeaseManager struct {
	acquireOK    bool
	acquireEpoch int64
}

// Acquire 实现对应功能逻辑。
func (m *appLeaseManager) Acquire(_ context.Context, _ string, _ string, _ time.Duration) (int64, bool, error) {
	return m.acquireEpoch, m.acquireOK, nil
}

// Renew 实现对应功能逻辑。
func (m *appLeaseManager) Renew(_ context.Context, _ string, _ string, _ int64, _ time.Time, _ time.Duration) (bool, error) {
	return true, nil
}

// Release 实现对应功能逻辑。
func (m *appLeaseManager) Release(_ context.Context, _ string, _ string, _ int64) (bool, error) {
	return true, nil
}

func (m *appLeaseManager) Verify(_ context.Context, _ string, _ string, _ int64) (bool, error) {
	return m.acquireOK, nil
}

type appRunLeaseManager struct {
	acquireOK    bool
	acquireEpoch int64
}

func (m *appRunLeaseManager) Acquire(_ context.Context, _ string, _ string, _ time.Duration) (int64, bool, error) {
	return m.acquireEpoch, m.acquireOK, nil
}

func (m *appRunLeaseManager) Renew(_ context.Context, _ string, _ string, _ int64, _ time.Time, _ time.Duration) (bool, error) {
	return true, nil
}

func (m *appRunLeaseManager) Release(_ context.Context, _ string, _ string, _ int64) (bool, error) {
	return true, nil
}

func (m *appRunLeaseManager) Verify(_ context.Context, _ string, _ string, _ int64) (bool, error) {
	return m.acquireOK, nil
}

type appFakeRunner struct {
	started chan tasks.Task
}

// Run 实现对应功能逻辑。
func (r *appFakeRunner) Run(ctx context.Context, task tasks.Task) error {
	select {
	case r.started <- task:
	default:
	}
	<-ctx.Done()
	return context.Canceled
}

type appFakeStore struct {
	mu    sync.Mutex
	tasks map[string]tasks.Task
}

// newAppFakeStore 实现对应功能逻辑。
func newAppFakeStore() *appFakeStore {
	return &appFakeStore{tasks: make(map[string]tasks.Task)}
}

// UpsertTask 实现对应功能逻辑。
func (s *appFakeStore) UpsertTask(_ context.Context, task tasks.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[task.ID] = task
	return nil
}

func (s *appFakeStore) snapshot() []tasks.Task {
	out := make([]tasks.Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		out = append(out, task)
	}
	return out
}

// GetTask 实现对应功能逻辑。
func (s *appFakeStore) GetTask(_ context.Context, taskID string) (tasks.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[taskID]
	if !ok {
		return tasks.Task{}, tasks.ErrTaskNotFound
	}
	return task, nil
}

// ListTasks 实现对应功能逻辑。
func (s *appFakeStore) ListTasks(_ context.Context) ([]tasks.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot(), nil
}

// ListTasksPage 实现对应功能逻辑。
func (s *appFakeStore) ListTasksPage(_ context.Context, filter tasks.TaskListFilter) ([]tasks.Task, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page, total := tasks.PageTasks(s.snapshot(), filter)
	return page, total, nil
}

// ListStartingUnownedTasks 实现对应功能逻辑。
func (s *appFakeStore) ListStartingUnownedTasks(_ context.Context) ([]tasks.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return tasks.StartingUnownedTasks(s.snapshot()), nil
}

func (s *appFakeStore) ListTasksWithExpiredLease(_ context.Context) ([]tasks.Task, error) {
	return nil, nil
}

// DeleteTask 实现对应功能逻辑。
func (s *appFakeStore) DeleteTask(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, taskID)
	return nil
}

// TestApp_ClusterRuntimeOptionsWireLeaseAndVerifier 验证相关行为。
func TestApp_StandaloneRuntimeOptionsWireMemoryLease(t *testing.T) {
	cfg := config.Config{Mode: "standalone"}
	leases := tasks.NewMemoryLease()
	opts, runnerOpts := applyClusterRuntimeOptions(cfg, "standalone", leases, true, nil, nil)
	s := tasks.NewScheduler(append(opts, tasks.WithRunner(&appFakeRunner{started: make(chan tasks.Task, 1)}))...)
	task, err := s.CreateTask("cluster-a", "cluster-a-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := s.ConfigureSource(task.ID, tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	if err := s.StartTask(task.ID); err != nil {
		t.Fatalf("standalone StartTask: %v", err)
	}
	got, err := s.GetTask(task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.OwnerWorkerID != "standalone" || got.Epoch <= 0 {
		t.Fatalf("expected MemoryLease ownership, got owner=%q epoch=%d", got.OwnerWorkerID, got.Epoch)
	}
	runner := replication.NewMySQLRunner(t.TempDir(), runnerOpts...)
	field := reflect.ValueOf(runner).Elem().FieldByName("leaseVerifier")
	if !field.IsValid() || field.IsNil() {
		t.Fatal("expected runner to verify via the same MemoryLease")
	}
}

func TestApp_ClusterRuntimeOptionsWireLeaseAndVerifier(t *testing.T) {
	cfg := config.Config{
		Mode: "cluster",
		Cluster: config.ClusterConfig{
			Role:                  "all-in-one",
			WorkerID:              "worker-a",
			LeaseTTLSec:           12,
			LeaseRenewIntervalSec: 4,
			LeaseGraceSec:         20,
		},
	}
	leaseManager := &appLeaseManager{acquireOK: false, acquireEpoch: 7}

	opts, runnerOpts := applyClusterRuntimeOptions(cfg, "worker-a", leaseManager, true, nil, nil)

	s := tasks.NewScheduler(append(opts, tasks.WithRunner(&appFakeRunner{started: make(chan tasks.Task, 1)}))...)
	task, err := s.CreateTask("cluster-a", "cluster-a-key")
	if err != nil {
		t.Fatalf("CreateTask returned error: %v", err)
	}
	if err := s.ConfigureSource(task.ID, tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource returned error: %v", err)
	}
	err = s.StartTask(task.ID)
	if !errors.Is(err, tasks.ErrLeaseNotAcquired) {
		t.Fatalf("expected ErrLeaseNotAcquired with wired lease manager, got %v", err)
	}

	runner := replication.NewMySQLRunner(t.TempDir(), runnerOpts...)
	field := reflect.ValueOf(runner).Elem().FieldByName("leaseVerifier")
	if !field.IsValid() || field.IsNil() {
		t.Fatal("expected runner lease verifier to be wired in cluster mode")
	}
}

// TestApp_ResumePersistedActiveTasksStartsRecoveredTasks 验证相关行为。
func TestApp_ResumePersistedActiveTasksStartsRecoveredTasks(t *testing.T) {
	store := newAppFakeStore()
	store.tasks["1"] = tasks.Task{
		ID:            "1",
		Name:          "active-task",
		State:         tasks.StateRunning,
		OwnerWorkerID: "worker-a",
		Epoch:         9,
		Source: tasks.SourceConfig{
			Host: "127.0.0.1",
			Port: 3306,
			User: "repl",
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeLatest},
	}
	store.tasks["2"] = tasks.Task{
		ID:    "2",
		Name:  "created-task",
		State: tasks.StateCreated,
		Source: tasks.SourceConfig{
			Host: "127.0.0.1",
			Port: 3307,
			User: "repl",
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeLatest},
	}

	runner := &appFakeRunner{started: make(chan tasks.Task, 4)}
	s := tasks.NewScheduler(
		tasks.WithStore(store),
		tasks.WithRunner(runner),
		tasks.WithClusterLeaseManager(&appLeaseManager{acquireOK: true, acquireEpoch: 9}),
		tasks.WithClusterWorkerID("worker-a"),
	)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore returned error: %v", err)
	}

	claimed, err := s.ClaimRunnableTasks()
	if err != nil {
		t.Fatalf("ClaimRunnableTasks: %v", err)
	}
	if claimed != 1 {
		t.Fatalf("expected claimed=1, got %d", claimed)
	}

	select {
	case started := <-runner.started:
		if started.ID != "1" {
			t.Fatalf("expected recovered active task 1 to start, got %s", started.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected recovered active task to start worker loop")
	}

	select {
	case started := <-runner.started:
		t.Fatalf("expected created task not auto-started, got task=%s", started.ID)
	case <-time.After(150 * time.Millisecond):
	}
}

type appHeartbeatCaptureSink struct {
	mu    sync.Mutex
	items []tasks.WorkerHeartbeat
	ch    chan struct{}
}

// UpsertWorkerHeartbeat 实现对应功能逻辑。
func (s *appHeartbeatCaptureSink) UpsertWorkerHeartbeat(_ context.Context, hb tasks.WorkerHeartbeat) error {
	s.mu.Lock()
	s.items = append(s.items, hb)
	s.mu.Unlock()
	select {
	case s.ch <- struct{}{}:
	default:
	}
	return nil
}

// latest 实现对应功能逻辑。
func (s *appHeartbeatCaptureSink) latest() (tasks.WorkerHeartbeat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.items) == 0 {
		return tasks.WorkerHeartbeat{}, false
	}
	return s.items[len(s.items)-1], true
}

type fakeWorkerRegistrationStore struct {
	renewOK bool
	calls   int
}

// AcquireWorkerRegistration 实现对应功能逻辑。
func (s *fakeWorkerRegistrationStore) AcquireWorkerRegistration(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	return true, nil
}

// RenewWorkerRegistration 实现对应功能逻辑。
func (s *fakeWorkerRegistrationStore) RenewWorkerRegistration(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	s.calls++
	return s.renewOK, nil
}

// ReleaseWorkerRegistration 实现对应功能逻辑。
func (s *fakeWorkerRegistrationStore) ReleaseWorkerRegistration(_ context.Context, _, _ string) error {
	return nil
}

// TestResolveClusterWorkerID_AutoGeneratedStable 验证相关行为。
func TestResolveClusterWorkerID_AutoGeneratedStable(t *testing.T) {
	cfg := config.Config{
		DataDir: t.TempDir(),
		Mode:    "cluster",
		Cluster: config.ClusterConfig{
			Role: "worker",
		},
	}

	id1, err := resolveClusterWorkerID(cfg)
	if err != nil {
		t.Fatalf("resolveClusterWorkerID returned error: %v", err)
	}
	if strings.TrimSpace(id1) == "" {
		t.Fatal("expected auto generated worker_id not empty")
	}
	if id1 == "worker-default" {
		t.Fatalf("expected auto generated worker_id not fallback default, got %q", id1)
	}
	if len(id1) > 128 {
		t.Fatalf("expected worker_id length <= 128, got %d", len(id1))
	}

	fileData, err := os.ReadFile(filepath.Join(cfg.DataDir, workerIDFileName))
	if err != nil {
		t.Fatalf("read worker id file failed: %v", err)
	}
	if strings.TrimSpace(string(fileData)) != id1 {
		t.Fatalf("worker id file mismatch: file=%q id=%q", strings.TrimSpace(string(fileData)), id1)
	}

	id2, err := resolveClusterWorkerID(cfg)
	if err != nil {
		t.Fatalf("resolveClusterWorkerID second call returned error: %v", err)
	}
	if id2 != id1 {
		t.Fatalf("expected stable worker_id, got id1=%q id2=%q", id1, id2)
	}
}

// TestResolveClusterWorkerID_ConfigValueTakesPriority 验证相关行为。
func TestResolveClusterWorkerID_ConfigValueTakesPriority(t *testing.T) {
	cfg := config.Config{
		DataDir: t.TempDir(),
		Mode:    "cluster",
		Cluster: config.ClusterConfig{
			Role:     "worker",
			WorkerID: "  worker-manual  ",
		},
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, workerIDFileName), []byte("from-file"), 0o644); err != nil {
		t.Fatalf("prepare worker id file failed: %v", err)
	}

	id, err := resolveClusterWorkerID(cfg)
	if err != nil {
		t.Fatalf("resolveClusterWorkerID returned error: %v", err)
	}
	if id != "worker-manual" {
		t.Fatalf("expected config worker_id takes priority, got %q", id)
	}
}

// TestApp_ClusterWorkerIDUsedConsistentlyBySchedulerAndHeartbeat 验证相关行为。
func TestApp_ClusterWorkerIDUsedConsistentlyBySchedulerAndHeartbeat(t *testing.T) {
	workerID := "worker-consistent-a"
	cfg := config.Config{
		Mode: "cluster",
		Cluster: config.ClusterConfig{
			Role:                  "all-in-one",
			LeaseTTLSec:           12,
			LeaseRenewIntervalSec: 4,
			LeaseGraceSec:         20,
		},
	}
	leaseManager := &appLeaseManager{acquireOK: true, acquireEpoch: 7}
	opts, _ := applyClusterRuntimeOptions(cfg, workerID, leaseManager, true, nil, nil)

	runner := &appFakeRunner{started: make(chan tasks.Task, 1)}
	s := tasks.NewScheduler(append(opts, tasks.WithRunner(runner))...)
	task, err := s.CreateTask("cluster-a", "cluster-a-key")
	if err != nil {
		t.Fatalf("CreateTask returned error: %v", err)
	}
	if err := s.ConfigureSource(task.ID, tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource returned error: %v", err)
	}
	if err := s.StartTask(task.ID); err != nil {
		t.Fatalf("StartTask returned error: %v", err)
	}

	startedTask, err := s.GetTask(task.ID)
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if startedTask.OwnerWorkerID != workerID {
		t.Fatalf("expected scheduler owner worker_id=%q, got %q", workerID, startedTask.OwnerWorkerID)
	}

	sink := &appHeartbeatCaptureSink{ch: make(chan struct{}, 1)}
	hbCtx, hbCancel := context.WithCancel(context.Background())
	defer hbCancel()
	go startWorkerHeartbeatLoop(hbCtx, sink, workerID, "host-a", "v1", 10*time.Millisecond)

	select {
	case <-sink.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("expected heartbeat report")
	}
	hb, ok := sink.latest()
	if !ok {
		t.Fatal("expected heartbeat item")
	}
	if hb.WorkerID != startedTask.OwnerWorkerID {
		t.Fatalf("expected heartbeat worker_id equals scheduler owner_worker_id, hb=%q task=%q", hb.WorkerID, startedTask.OwnerWorkerID)
	}
}

type fakeWorkerClaimer struct {
	mu      sync.Mutex
	calls   int
	err     error
	claimed int
}

func (f *fakeWorkerClaimer) ClaimRunnableTasks() (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.claimed, f.err
}

func TestStartWorkerClaimLoop_ClaimsRunnableTasks(t *testing.T) {
	claimer := &fakeWorkerClaimer{claimed: 2}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go startWorkerClaimLoop(ctx, claimer, 10*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for {
		claimer.mu.Lock()
		calls := claimer.calls
		claimer.mu.Unlock()
		if calls > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("expected ClaimRunnableTasks to be called")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStartWorkerRegistrationRenewLoop_TriggersOwnershipLostCallback 验证相关行为。
func TestStartWorkerRegistrationRenewLoop_TriggersOwnershipLostCallback(t *testing.T) {
	store := &fakeWorkerRegistrationStore{renewOK: false}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lostCh := make(chan struct{}, 1)
	go startWorkerRegistrationRenewLoop(
		ctx,
		store,
		"worker-a",
		"session-a",
		10*time.Millisecond,
		30*time.Second,
		func() {
			select {
			case lostCh <- struct{}{}:
			default:
			}
		},
	)

	select {
	case <-lostCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected ownership lost callback triggered when renew returns false")
	}
	if store.calls == 0 {
		t.Fatal("expected renew called at least once")
	}
}

// TestApp_RunRejectsDuplicateWorkerRegistrationOwnership 验证已有 active session 持有时 duplicate worker_id 启动被拒绝。
func TestApp_RunRejectsDuplicateWorkerRegistrationOwnership(t *testing.T) {
	store := &fakeAppMetaStore{
		acquireOK: false,
		renewOK:   true,
	}
	restoreMetaStoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(_ config.Config) (appMetaStore, error) {
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreMetaStoreFactory }()

	cfg := config.Config{
		DataDir:    t.TempDir(),
		MetaDSN:    "fake-meta",
		Mode:       "cluster",
		ListenAddr: "127.0.0.1:0",
		Cluster: config.ClusterConfig{
			Role:                  "worker",
			WorkerID:              "worker-dup-a",
			LeaseTTLSec:           1,
			LeaseRenewIntervalSec: 1,
			LeaseGraceSec:         2,
		},
	}

	err := New(cfg).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "worker_id is already in use") {
		t.Fatalf("expected duplicate worker_id rejection, got %v", err)
	}
	acquireCalls, renewCalls, releaseCalls, _ := store.snapshot()
	// 有界等待接管窗口内会重试 acquire；窗口结束仍占用则拒绝，且不续约/不释放。
	if acquireCalls < 1 || renewCalls != 0 || releaseCalls != 0 {
		t.Fatalf("unexpected registration calls acquire=%d renew=%d release=%d", acquireCalls, renewCalls, releaseCalls)
	}
}

// TestApp_RunWorkerRoleWaitsOutExpiredRegistration 验证同名 worker 断电后其注册过期，新进程在窗口内接管而非拒绝启动。
func TestApp_RunWorkerRoleWaitsOutExpiredRegistration(t *testing.T) {
	store := &fakeAppMetaStore{
		acquireOKAfter: 2,
		renewOK:        false,
	}
	restoreMetaStoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(_ config.Config) (appMetaStore, error) {
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreMetaStoreFactory }()

	cfg := config.Config{
		DataDir:    t.TempDir(),
		MetaDSN:    "fake-meta",
		Mode:       "cluster",
		ListenAddr: "127.0.0.1:0",
		Cluster: config.ClusterConfig{
			Role:                  "worker",
			WorkerID:              "worker-takeover-a",
			LeaseTTLSec:           5,
			LeaseRenewIntervalSec: 1,
			LeaseGraceSec:         2,
		},
	}

	err := New(cfg).Run(context.Background())
	// 接管成功后的失败必须发生在注册之后，绝不能是 already-in-use 拒绝。
	if err != nil && strings.Contains(err.Error(), "worker_id is already in use") {
		t.Fatalf("takeover path was refused as duplicate: %v", err)
	}
	acquireCalls, _, _, _ := store.snapshot()
	if acquireCalls < 3 {
		t.Fatalf("expected acquire retries before takeover, got %d", acquireCalls)
	}
}

// TestApp_RunWorkerRoleReturnsOwnershipLostAndKeepsControlPlaneOff 验证 cluster+worker 失租后退出健康 worker posture 且不启 control-plane。
func TestApp_RunWorkerRoleReturnsOwnershipLostAndKeepsControlPlaneOff(t *testing.T) {
	store := &fakeAppMetaStore{
		acquireOK:      true,
		renewOK:        false,
		waitRenewCalls: make(chan struct{}, 1),
	}
	restoreMetaStoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(_ config.Config) (appMetaStore, error) {
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreMetaStoreFactory }()

	cfg := config.Config{
		DataDir:    t.TempDir(),
		MetaDSN:    "fake-meta",
		Mode:       "cluster",
		ListenAddr: "127.0.0.1:0",
		Cluster: config.ClusterConfig{
			Role:                   "worker",
			WorkerID:               "worker-owned-a",
			WorkerHealthListenAddr: "127.0.0.1:0",
			LeaseTTLSec:            1,
			LeaseRenewIntervalSec:  1,
			LeaseGraceSec:          2,
		},
	}
	a := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()

	waitReady(t, a)
	if a.Addr() != "" {
		t.Fatalf("expected worker role to keep control-plane off, got addr=%q", a.Addr())
	}
	if a.WorkerHealthAddr() == "" {
		t.Fatal("expected worker health probe to be exposed before ownership loss")
	}

	waitForSignal(t, store.waitRenewCalls, 2*time.Second, "renew call")
	err := waitErr(t, errCh, 3*time.Second)
	if !errors.Is(err, errWorkerRegistrationOwnershipLost) {
		t.Fatalf("expected errWorkerRegistrationOwnershipLost, got %v", err)
	}
}

// TestApp_RunAllInOneRoleReturnsOwnershipLostButKeepsRoleSemantics 验证 cluster+all-in-one 保持既有语义但不忽略 registration ownership loss。
func TestApp_RunAllInOneRoleReturnsOwnershipLostButKeepsRoleSemantics(t *testing.T) {
	store := &fakeAppMetaStore{
		acquireOK:      true,
		renewOK:        false,
		waitRenewCalls: make(chan struct{}, 1),
	}
	restoreMetaStoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(_ config.Config) (appMetaStore, error) {
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreMetaStoreFactory }()

	cfg := config.Config{
		DataDir:    t.TempDir(),
		MetaDSN:    "fake-meta",
		Mode:       "cluster",
		ListenAddr: "127.0.0.1:0",
		Cluster: config.ClusterConfig{
			Role:                  "all-in-one",
			WorkerID:              "worker-all-in-one-a",
			LeaseTTLSec:           1,
			LeaseRenewIntervalSec: 1,
			LeaseGraceSec:         2,
		},
	}
	a := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()

	waitReady(t, a)
	if a.Addr() == "" {
		t.Fatal("expected all-in-one role to still expose control-plane listener")
	}
	assertHTTPStatus(t, "http://"+a.Addr()+"/healthz", http.StatusOK)

	waitForSignal(t, store.waitRenewCalls, 2*time.Second, "renew call")
	err := waitErr(t, errCh, 3*time.Second)
	if !errors.Is(err, errWorkerRegistrationOwnershipLost) {
		t.Fatalf("expected errWorkerRegistrationOwnershipLost, got %v", err)
	}
}

// TestApp_RunWorkerIdentityStaysCoherentForActiveSession 验证 task/heartbeat worker identity 与 active session 保持一致。
func TestApp_RunWorkerIdentityStaysCoherentForActiveSession(t *testing.T) {
	store := &fakeAppMetaStore{
		acquireOK: true,
		renewOK:   true,
	}
	restoreMetaStoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(_ config.Config) (appMetaStore, error) {
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreMetaStoreFactory }()

	restoreNewRunner := newRunnerForRun
	started := make(chan tasks.Task, 1)
	newRunnerForRun = func(_ config.Config, opts ...replication.RunnerOption) tasks.Runner {
		return &appFakeRunner{started: started}
	}
	defer func() { newRunnerForRun = restoreNewRunner }()
	restoreLeaseRuntime := newClusterLeaseRuntimeForRun
	newClusterLeaseRuntimeForRun = func(_ appMetaStore) tasks.LeaseManager {
		return &appRunLeaseManager{acquireOK: true, acquireEpoch: 7}
	}
	defer func() { newClusterLeaseRuntimeForRun = restoreLeaseRuntime }()

	cfg := config.Config{
		DataDir:    t.TempDir(),
		MetaDSN:    "fake-meta",
		Mode:       "cluster",
		ListenAddr: "127.0.0.1:0",
		Cluster: config.ClusterConfig{
			Role:                  "all-in-one",
			WorkerID:              "worker-session-coherent-a",
			LeaseTTLSec:           5,
			LeaseRenewIntervalSec: 1,
			LeaseGraceSec:         2,
		},
	}
	a := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()
	waitReady(t, a)

	taskBody := `{"name":"cluster-a","cluster_key":"cluster-a-key","source":{"host":"127.0.0.1","port":3306,"user":"repl","password":"secret"}}`
	createResp := postJSON(t, "http://"+a.Addr()+"/api/tasks", taskBody)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected create status 201, got %d body=%s", createResp.StatusCode, string(createResp.Body))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createResp.Body, &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	startResp := postJSON(t, "http://"+a.Addr()+"/api/tasks/"+created.ID+"/start", "")
	if startResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected start status 204, got %d body=%s", startResp.StatusCode, string(startResp.Body))
	}

	var startedTask tasks.Task
	select {
	case startedTask = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runner start")
	}
	if startedTask.OwnerWorkerID != cfg.Cluster.WorkerID {
		t.Fatalf("expected started task owner=%q, got %q", cfg.Cluster.WorkerID, startedTask.OwnerWorkerID)
	}

	waitForHeartbeatWorkerID(t, store, cfg.Cluster.WorkerID, 2*time.Second)

	cancel()
	err := waitErr(t, errCh, 3*time.Second)
	if err != nil {
		t.Fatalf("expected clean shutdown, got %v", err)
	}
}

// TestApp_ResumeClusterWorkerDoesNotPersistForeignRunningStopped 验证不会把别人的 RUNNING 持久化为 STOPPED。
func TestApp_ResumeClusterWorkerDoesNotPersistForeignRunningStopped(t *testing.T) {
	store := newAppFakeStore()
	source := tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}
	start := tasks.StartConfig{Mode: tasks.StartModeLatest}
	store.tasks["foreign"] = tasks.Task{
		ID:            "foreign",
		Name:          "foreign",
		State:         tasks.StateRunning,
		OwnerWorkerID: "W2",
		Epoch:         7,
		Source:        source,
		Start:         start,
	}
	store.tasks["own"] = tasks.Task{
		ID:            "own",
		Name:          "own",
		State:         tasks.StateRunning,
		OwnerWorkerID: "W1",
		Epoch:         3,
		Source:        source,
		Start:         start,
	}
	store.tasks["starting"] = tasks.Task{
		ID:     "starting",
		Name:   "starting",
		State:  tasks.StateStarting,
		Source: source,
		Start:  start,
	}

	runner := &appFakeRunner{started: make(chan tasks.Task, 4)}
	s := tasks.NewScheduler(
		tasks.WithStore(store),
		tasks.WithRunner(runner),
		tasks.WithClusterLeaseManager(&appLeaseManager{acquireOK: true, acquireEpoch: 11}),
		tasks.WithClusterWorkerID("W1"),
	)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore returned error: %v", err)
	}

	claimed, err := s.ClaimRunnableTasks()
	if err != nil {
		t.Fatalf("ClaimRunnableTasks: %v", err)
	}
	if claimed != 2 {
		t.Fatalf("expected claimed=2, got %d", claimed)
	}

	foreign, err := s.GetTask("foreign")
	if err != nil {
		t.Fatalf("GetTask foreign: %v", err)
	}
	if foreign.State != tasks.StateRunning {
		t.Fatalf("expected foreign task to stay RUNNING, got %s", foreign.State)
	}
	persisted, err := store.ListTasks(context.Background())
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	for _, task := range persisted {
		if task.ID == "foreign" && task.State != tasks.StateRunning {
			t.Fatalf("foreign RUNNING persisted as %s", task.State)
		}
	}

	started := map[string]struct{}{}
	deadline := time.After(2 * time.Second)
	for len(started) < 2 {
		select {
		case task := <-runner.started:
			if task.ID == "foreign" {
				t.Fatal("foreign RUNNING task was started on this worker")
			}
			started[task.ID] = struct{}{}
		case <-deadline:
			t.Fatalf("expected own and unowned starting to start, got %v", started)
		}
	}
	if _, ok := started["own"]; !ok {
		t.Fatal("expected own RUNNING to be started")
	}
	if _, ok := started["starting"]; !ok {
		t.Fatal("expected unowned STARTING to be started")
	}
}

// waitReady 实现对应功能逻辑。
func waitReady(t *testing.T, a *App) {
	t.Helper()
	select {
	case <-a.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("app did not become ready in time")
	}
}

// waitRunExit waits for Run to return. Serve returns as soon as Shutdown
// closes the listener. The HTTP Shutdown call runs on the background group,
// so it is already inside shutdownBackgroundTimeout. The budget is runners,
// background and the finding flush, plus a second between them.
// StartAndServeHealth and ProductionAuth pass 2s: idle keep-alives are
// closed before Shutdown, so an idle process returns in milliseconds, and
// a multi-second stall still fails. Each of those tests uses its own data
// directory, so a Run that is still exiting cannot hold the next test's lock.
func waitRunExit(t *testing.T, errCh <-chan error) {
	t.Helper()
	waitRunExitWithin(t, errCh, shutdownRunnersTimeout+shutdownBackgroundTimeout+shutdownFindingsTimeout+time.Second)
}

func waitRunExitWithin(t *testing.T, errCh <-chan error, budget time.Duration) {
	t.Helper()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("app returned error: %v", err)
		}
	case <-time.After(budget):
		t.Fatalf("app did not shut down within %s (runners %s, background %s, findings %s)",
			budget, shutdownRunnersTimeout, shutdownBackgroundTimeout, shutdownFindingsTimeout)
	}
}

func waitErr(t *testing.T, errCh <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(timeout):
		t.Fatal("app did not shut down in time")
		return nil
	}
}

func waitForSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("expected %s in time", label)
	}
}

func waitForHeartbeatWorkerID(t *testing.T, store *fakeAppMetaStore, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		_, _, _, heartbeats := store.snapshot()
		for _, hb := range heartbeats {
			if hb.WorkerID == want && hb.Status == "ONLINE" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected heartbeat worker_id=%q", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// appTestClient is this test's HTTP client. Keep-alives stay on so shutdown
// is the code that drops them; Cleanup closes the pool after Run returns.
func appTestClient(t *testing.T) *http.Client {
	t.Helper()
	c := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

// assertHTTPStatus 实现对应功能逻辑。
func assertHTTPStatus(t *testing.T, url string, want int) {
	t.Helper()
	assertHTTPStatusClient(t, http.DefaultClient, url, want)
}

func assertHTTPStatusClient(t *testing.T, client *http.Client, url string, want int) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("request %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected %d, got %d body=%s", want, resp.StatusCode, string(body))
	}
}

type httpResult struct {
	StatusCode int
	Body       []byte
}

// postJSON 实现对应功能逻辑。
func postJSON(t *testing.T, url string, body string) httpResult {
	t.Helper()
	reqBody := bytes.NewBufferString(body)
	resp, err := http.Post(url, "application/json", reqBody)
	if err != nil {
		t.Fatalf("post %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return httpResult{
		StatusCode: resp.StatusCode,
		Body:       data,
	}
}
