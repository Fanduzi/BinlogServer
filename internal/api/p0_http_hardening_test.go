package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"binlog_server/internal/tasks"
)

func TestNativeGinRoutes_Return404And405Accurately(t *testing.T) {
	s := tasks.NewScheduler()
	h := NewServer(s)

	// Unknown sub-route under /api/tasks/:id must return 404, not 405.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/123/does-not-exist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET unknown task subroute = %d, want 404", rec.Code)
	}

	// Wrong method on a real sub-route must return 405, not 404.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/123/checkpoint", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /checkpoint = %d, want 405", rec.Code)
	}

	// Security headers must be present on responses.
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
}

func TestHTTPBoundary_MaxBodySizeAndHealthzExemptFromRateLimit(t *testing.T) {
	s := tasks.NewScheduler()
	h := NewServer(s, WithRateLimit(RateLimiterConfig{
		Enabled:           true,
		RequestsPerSecond: 0.001,
		Burst:             1,
	}))

	// /healthz and /metrics must never be rate-limited even when API burst is exhausted.
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/healthz attempt %d = %d, want 200", i, rec.Code)
		}
	}

	// Oversized JSON body (> 4 MiB) must be rejected by MaxBytesReader.
	huge := bytes.Repeat([]byte("a"), int(maxAPIRequestBodyBytes)+1024)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader(huge))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
		t.Fatalf("oversized body unexpectedly succeeded: %d", rec.Code)
	}
}
