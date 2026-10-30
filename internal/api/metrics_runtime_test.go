// Package api provides module-level functionality for api.
// input: the worker-health /metrics handler
// output: go_* and process_* series with no task dependency
// pos: H1 soak evidence surface; guards the collector set RuntimeMetricsHandler serves
// note: if this file changes, update this header and module README.md.
package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRuntimeMetricsHandler_ServesGoAndProcessSeries(t *testing.T) {
	rr := httptest.NewRecorder()
	RuntimeMetricsHandler().ServeHTTP(rr, httptest.NewRequest("GET", "/metrics", nil))
	if rr.Code != 200 {
		t.Fatalf("code = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"go_goroutines", "process_resident_memory_bytes", "process_open_fds"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in:\n%.500s", want, body)
		}
	}
}
