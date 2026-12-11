package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"binlog_server/internal/tasks"
)

// WorkerMetricsHandler(nil, ...) serves runtime series only (go_* and process_*).
func TestWorkerMetricsHandler_NilSourceServesGoAndProcessSeries(t *testing.T) {
	rr := httptest.NewRecorder()
	WorkerMetricsHandler(nil, AuthConfig{}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/metrics = %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"go_goroutines",
		"process_resident_memory_bytes",
		"process_open_fds",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("runtime /metrics lacks %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "binlog_server_task_") {
		t.Fatalf("nil-source /metrics leaked task series:\n%s", body)
	}
}

type fakeWorkerMetricsSource struct {
	samples []tasks.HealthSample
	verify  tasks.VerifyMetrics
}

func (f fakeWorkerMetricsSource) HealthSamples() []tasks.HealthSample { return f.samples }
func (f fakeWorkerMetricsSource) VerifyMetrics() tasks.VerifyMetrics  { return f.verify }

func TestWorkerMetricsHandler_ExportsRuntimeHealthAndVerifySeries(t *testing.T) {
	src := fakeWorkerMetricsSource{
		samples: []tasks.HealthSample{
			{TaskID: "42", Value: 0, Reason: "critical", ProgressAge: 185, UploadLag: 45, OpenCritical: 2},
		},
		verify: tasks.VerifyMetrics{
			Tasks: map[string]tasks.TaskVerifyMetrics{
				"42": {
					HaveLastVerified:     true,
					LastVerifiedUnix:     1700000123,
					LocalBytes:           4096,
					HaveDrillSuccess:     true,
					LastDrillSuccessUnix: 1700000200,
				},
			},
		},
	}

	rr := httptest.NewRecorder()
	WorkerMetricsHandler(src, AuthConfig{}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("worker /metrics = %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"go_goroutines",
		"process_resident_memory_bytes",
		`binlog_server_task_healthy{reason="critical",task_id="42"} 0`,
		`binlog_server_task_progress_age_seconds{task_id="42"} 185`,
		`binlog_server_task_upload_lag_seconds{task_id="42"} 45`,
		`binlog_server_task_open_critical{task_id="42"} 2`,
		`binlog_server_task_last_verified_timestamp{task_id="42"} 1.700000123e+09`,
		`binlog_server_restore_drill_last_success_timestamp{task_id="42"} 1.7000002e+09`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("worker /metrics lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "binlog_server_task_state_count") {
		t.Fatalf("worker /metrics must not export control-plane inventory series:\n%s", body)
	}
}

func TestWorkerMetricsHandler_RespectsProtectMetricsAuth(t *testing.T) {
	src := fakeWorkerMetricsSource{
		samples: []tasks.HealthSample{{TaskID: "7", Value: 1, Reason: "ok"}},
	}

	bearerHandler := WorkerMetricsHandler(src, AuthConfig{
		Enabled:        true,
		Mode:           AuthModeBearer,
		BearerToken:    "secret-tok",
		ProtectMetrics: true,
	})
	rr := httptest.NewRecorder()
	bearerHandler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated bearer /metrics = %d, want 401", rr.Code)
	}
	if !strings.Contains(rr.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("expected WWW-Authenticate Bearer header, got %q", rr.Header().Get("WWW-Authenticate"))
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret-tok")
	rr = httptest.NewRecorder()
	bearerHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `binlog_server_task_healthy{reason="ok",task_id="7"} 1`) {
		t.Fatalf("authenticated bearer /metrics = %d body=%s", rr.Code, rr.Body.String())
	}

	apiKeyHandler := WorkerMetricsHandler(src, AuthConfig{
		Enabled:        true,
		Mode:           AuthModeAPIKey,
		APIKey:         "key-123",
		APIKeyHeader:   "X-Metrics-Key",
		ProtectMetrics: true,
	})
	rr = httptest.NewRecorder()
	apiKeyHandler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated api_key /metrics = %d, want 401", rr.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Metrics-Key", "key-123")
	rr = httptest.NewRecorder()
	apiKeyHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `binlog_server_task_healthy{reason="ok",task_id="7"} 1`) {
		t.Fatalf("authenticated api_key /metrics = %d body=%s", rr.Code, rr.Body.String())
	}
}
