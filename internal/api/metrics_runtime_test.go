package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The worker health port is unauthenticated, so it serves runtime series
// only. H1 resource evidence depends on go_* and process_* being present
// there even when the node never runs the control-plane API.
func TestRuntimeMetricsHandler_ServesGoAndProcessSeries(t *testing.T) {
	rr := httptest.NewRecorder()
	RuntimeMetricsHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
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
			t.Fatalf("worker /metrics lacks %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "binlog_server_task_") {
		t.Fatalf("worker /metrics leaked task series:\n%s", body)
	}
}
