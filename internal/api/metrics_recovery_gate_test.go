// input: an api taskService whose RecoveryWindow counts calls, NewServer with and without WithRecoveryWindowMetrics
// output: proof the opt-in recovery gauges are absent and RecoveryWindow is never called by default, present and called once per task when enabled
// pos: /metrics O(retained-chain) gate tests — the two recovery gauges stay off unless api.metrics.recovery_window opts in
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"binlog_server/internal/tasks"
)

// countingRecovery embeds the real scheduler but counts RecoveryWindow calls so
// the default-off path can prove the whole-chain read is skipped, not just that
// the gauge is absent.
type countingRecovery struct {
	*tasks.Scheduler
	calls int
}

func (c *countingRecovery) RecoveryWindow(string) (tasks.RecoveryWindow, error) {
	c.calls++
	return tasks.RecoveryWindow{}, nil
}

func TestMetrics_RecoveryWindowGate(t *testing.T) {
	dir := t.TempDir()
	base := tasks.NewScheduler(tasks.WithDataDir(dir))
	svc := &countingRecovery{Scheduler: base}
	if _, err := svc.CreateTask("t1", "k1"); err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Default: no option → neither gauge emitted, RecoveryWindow never read.
	svc.calls = 0
	rec := httptest.NewRecorder()
	NewServer(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if svc.calls != 0 {
		t.Fatalf("default /metrics called RecoveryWindow %d times", svc.calls)
	}
	body := rec.Body.String()
	for _, name := range []string{"binlog_server_recovery_breaks", "binlog_server_recovery_earliest_age_seconds"} {
		if strings.Contains(body, name) {
			t.Fatalf("default /metrics emitted opt-in gauge %s", name)
		}
	}

	// Enabled: both series appear, RecoveryWindow runs once per task.
	svc.calls = 0
	rec = httptest.NewRecorder()
	NewServer(svc, WithRecoveryWindowMetrics(true)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if svc.calls != 1 {
		t.Fatalf("enabled /metrics called RecoveryWindow %d times, want 1 per task", svc.calls)
	}
	body = rec.Body.String()
	for _, name := range []string{"binlog_server_recovery_breaks", "binlog_server_recovery_earliest_age_seconds"} {
		if !strings.Contains(body, name) {
			t.Fatalf("enabled /metrics missing gauge %s", name)
		}
	}
}
