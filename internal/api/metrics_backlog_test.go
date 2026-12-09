package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

type mutableCheckpointReader struct {
	mu sync.Mutex
	cp map[string]binlog.Checkpoint
}

func (r *mutableCheckpointReader) set(taskID string, cp binlog.Checkpoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cp == nil {
		r.cp = map[string]binlog.Checkpoint{}
	}
	r.cp[taskID] = cp
}

func (r *mutableCheckpointReader) LoadCheckpoint(_ context.Context, taskID string) (binlog.Checkpoint, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp, ok := r.cp[taskID]
	return cp, ok, nil
}

func scrapeMetrics(t *testing.T, handler http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics returned %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestMetricsBacklog_ContinuousEventsWithLaggingCheckpointReportsNonZeroBacklog
// verifies the exact production blind spot found in the 24h H1 soak: when
// events keep arriving continuously (LastEventAt fresh, or even AtTip=true),
// binlog_server_replication_lag_seconds reads 0, while the persisted checkpoint
// can still trail the source by tens of thousands of transactions. The backlog
// metric must expose that non-zero gap and return to 0 once checkpoint catches up.
func TestMetricsBacklog_ContinuousEventsWithLaggingCheckpointReportsNonZeroBacklog(t *testing.T) {
	const (
		uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"
		uB = "edd51b6d-f089-11f1-9bc6-8ebe08c42f71"
	)

	checkpoints := &mutableCheckpointReader{}
	scheduler := tasks.NewScheduler(tasks.WithCheckpointReader(checkpoints))
	task, err := scheduler.CreateTask("soak-cluster", "soak-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	handler := NewServer(scheduler)

	now := time.Now().UTC()
	// Events are actively flowing (fresh timestamp + atTip=true): time-based lag
	// reports 0 even though persisted checkpoint is 30,500 transactions behind.
	scheduler.ReportReplicationProgress(task.ID, now, "mysql-bin.000412", 123456, true)
	scheduler.ReportSourceGTID(task.ID, uA+":1-150000,"+uB+":1-50000")
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:      "mysql-bin.000400",
		Pos:       90000,
		GTIDSet:   uA + ":1-120000," + uB + ":1-49500",
		UpdatedAt: now.Add(-5 * time.Second),
	})

	body := scrapeMetrics(t, handler)
	wantLagZero := `binlog_server_replication_lag_seconds{task_id="` + task.ID + `"} 0`
	if !strings.Contains(body, wantLagZero) {
		t.Fatalf("expected fresh continuous stream to report zero lag_seconds (%s), got:\n%s", wantLagZero, body)
	}
	wantBacklog := `binlog_server_replication_backlog_transactions{task_id="` + task.ID + `"} 30500`
	if !strings.Contains(body, wantBacklog) {
		t.Fatalf("expected non-zero backlog when checkpoint lags behind source (%s), got:\n%s", wantBacklog, body)
	}

	// Simulate another incoming event keeping LastEventAt fresh while checkpoint
	// stays behind: backlog must stay non-zero (30500) rather than collapsing to 0.
	scheduler.ReportReplicationProgress(task.ID, time.Now().UTC(), "mysql-bin.000412", 123900, false)
	body = scrapeMetrics(t, handler)
	if !strings.Contains(body, wantBacklog) {
		t.Fatalf("subsequent event progress must not clear backlog (%s), got:\n%s", wantBacklog, body)
	}

	// Once persisted checkpoint catches up to the source GTID tip, backlog drops to 0.
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:      "mysql-bin.000412",
		Pos:       123900,
		GTIDSet:   uA + ":1-150000," + uB + ":1-50000",
		UpdatedAt: time.Now().UTC(),
	})
	body = scrapeMetrics(t, handler)
	wantZeroBacklog := `binlog_server_replication_backlog_transactions{task_id="` + task.ID + `"} 0`
	if !strings.Contains(body, wantZeroBacklog) {
		t.Fatalf("expected backlog to return to 0 after catch-up (%s), got:\n%s", wantZeroBacklog, body)
	}
}

// TestMetricsBacklog_ClusterControlPlaneWithoutLocalEventProgressReportsBacklog
// verifies that a control-plane process (which has no local runner and therefore
// zero LastEventAt) still emits per-task transaction backlog once source GTID
// probing populates SourceGTIDSet and metadata provides the persisted checkpoint.
func TestMetricsBacklog_ClusterControlPlaneWithoutLocalEventProgressReportsBacklog(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	checkpoints := &mutableCheckpointReader{}
	scheduler := tasks.NewScheduler(tasks.WithCheckpointReader(checkpoints))
	task, err := scheduler.CreateTask("cluster-cp", "cluster-cp-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// Only SourceGTIDSet is known on the control plane; LastEventAt stays zero.
	scheduler.ReportSourceGTID(task.ID, uA+":1-149871")
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:    "mysql-bin.000100",
		Pos:     4096,
		GTIDSet: uA + ":1-1",
	})

	body := scrapeMetrics(t, NewServer(scheduler))
	want := `binlog_server_replication_backlog_transactions{task_id="` + task.ID + `"} 149870`
	if !strings.Contains(body, want) {
		t.Fatalf("control-plane scrape missed backlog (%s), got:\n%s", want, body)
	}
	// Time-based lag still falls back to empty sentinel because LastEventAt is zero.
	if !strings.Contains(body, `binlog_server_replication_lag_seconds{task_id=""} 0`) {
		t.Fatalf("expected lag_seconds sentinel when LastEventAt is zero, got:\n%s", body)
	}
}

func TestMetricsBacklog_PairedProbePreventsNegativeTimeSkewUnderHighThroughput(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	checkpoints := &mutableCheckpointReader{}
	scheduler := tasks.NewScheduler(tasks.WithCheckpointReader(checkpoints))
	task, err := scheduler.CreateTask("high-tps", "high-tps-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	handler := NewServer(scheduler)

	// At t=0 during a post-netem burst (~1,950 TPS), persisted checkpoint is
	// 675 txns behind the source when the source probe samples both together.
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:    "mysql-bin.000100",
		Pos:     4096,
		GTIDSet: uA + ":1-100000",
	})
	scheduler.ReportSourceGTID(task.ID, uA+":1-100675")

	// Before /metrics scrapes, live checkpoint moves ahead past 100675 while
	// the true source has also moved ahead (true backlog is still ~675).
	// Comparing stale SourceGTIDSet (100675) against live checkpoint (101950)
	// would clamp to 0; using the paired snapshot preserves the real backlog.
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:    "mysql-bin.000101",
		Pos:     8192,
		GTIDSet: uA + ":1-101950",
	})

	body := scrapeMetrics(t, handler)
	want := `binlog_server_replication_backlog_transactions{task_id="` + task.ID + `"} 675`
	if !strings.Contains(body, want) {
		t.Fatalf("paired probe backlog collapsed under high-throughput skew; want %s, got:\n%s", want, body)
	}

	// On the next probe tick after the worker truly catches up, backlog drops to 0.
	checkpoints.set(task.ID, binlog.Checkpoint{
		File:    "mysql-bin.000102",
		Pos:     16384,
		GTIDSet: uA + ":1-105000",
	})
	scheduler.ReportSourceGTID(task.ID, uA+":1-105000")

	body = scrapeMetrics(t, handler)
	wantZero := `binlog_server_replication_backlog_transactions{task_id="` + task.ID + `"} 0`
	if !strings.Contains(body, wantZero) {
		t.Fatalf("expected paired probe to return 0 once caught up; want %s, got:\n%s", wantZero, body)
	}
}

func TestMetricsBacklog_SentinelWhenGTIDUnavailable(t *testing.T) {
	scheduler := tasks.NewScheduler()
	body := scrapeMetrics(t, NewServer(scheduler))
	if !strings.Contains(body, `binlog_server_replication_backlog_transactions{task_id=""} 0`) {
		t.Fatalf("expected empty-task sentinel for backlog metric, got:\n%s", body)
	}
}

type blockingBenchRunner struct{}

func (blockingBenchRunner) Run(ctx context.Context, _ tasks.Task) error {
	<-ctx.Done()
	return nil
}

func TestMetricsBacklog_OmitsStoppedAndFailedTasks(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	checkpoints := &mutableCheckpointReader{}
	scheduler := tasks.NewScheduler(
		tasks.WithCheckpointReader(checkpoints),
		tasks.WithRunner(blockingBenchRunner{}),
	)
	stoppedTask, err := scheduler.CreateTask("stopped-task", "stopped-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := scheduler.ConfigureSource(stoppedTask.ID, tasks.SourceConfig{
		Host: "127.0.0.1", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql",
	}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	if err := scheduler.StartTask(stoppedTask.ID); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if err := scheduler.StopTask(stoppedTask.ID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	scheduler.ReportSourceGTID(stoppedTask.ID, uA+":1-50000")
	checkpoints.set(stoppedTask.ID, binlog.Checkpoint{
		File:    "mysql-bin.000001",
		Pos:     4096,
		GTIDSet: uA + ":1-1000",
	})

	body := scrapeMetrics(t, NewServer(scheduler))
	stale := `binlog_server_replication_backlog_transactions{task_id="` + stoppedTask.ID + `"}`
	if strings.Contains(body, stale) {
		t.Fatalf("stopped task emitted stale backlog metric (%s):\n%s", stale, body)
	}
	if !strings.Contains(body, `binlog_server_replication_backlog_transactions{task_id=""} 0`) {
		t.Fatalf("expected empty sentinel when only stopped task exists, got:\n%s", body)
	}
}
