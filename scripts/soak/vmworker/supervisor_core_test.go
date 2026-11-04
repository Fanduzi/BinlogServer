// Package main tests the private VM supervisor's actual control-loop seam.
// input: isolated child, HTTP and ownership fixtures
// output: regressions for normal return, failure cleanup and data safety
// pos: portable worker supervisor lifecycle coverage
// note: keep these tests and README.md synchronized with lifecycle changes.
package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeAgentJSON(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAgentConfigSchema(t *testing.T) {
	good := `{"run":"FNBVx8","token":"` + strings.Repeat("a", 64) + `"}`
	cfg, err := loadAgentConfig(writeAgentJSON(t, good))
	if err != nil || cfg.Run != "FNBVx8" || len(cfg.Token) != 64 {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := map[string]string{
		"short run":     `{"run":"FNBVx","token":"` + strings.Repeat("a", 64) + `"}`,
		"bad token":     `{"run":"FNBVx8","token":"xyz"}`,
		"unknown field": `{"run":"FNBVx8","token":"` + strings.Repeat("a", 64) + `","extra":1}`,
		"missing token": `{"run":"FNBVx8"}`,
	}
	for name, body := range cases {
		if _, err := loadAgentConfig(writeAgentJSON(t, body)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	trailing := map[string]string{
		"second object":   good + `{"run":"AAAAAA"}`,
		"trailing bytes":  good + "garbage",
		"trailing number": good + "42",
	}
	for name, body := range trailing {
		if _, err := loadAgentConfig(writeAgentJSON(t, body)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// A case-insensitive decoder binds Fault/FAULT/fAuLt to cfg.Fault, but
// only the canonical lowercase key is a valid fault field: an uppercase
// "diskfull" must never silently become the default clock.
func TestAgentConfigFaultKeyCasing(t *testing.T) {
	tok := strings.Repeat("a", 64)
	for _, key := range []string{"Fault", "FAULT", "fAuLt"} {
		body := `{"run":"df0001","token":"` + tok + `","` + key + `":"diskfull"}`
		if _, err := loadAgentConfig(writeAgentJSON(t, body)); err == nil {
			t.Fatalf("%s fault key accepted", key)
		}
		body = `{"run":"df0001","token":"` + tok + `","` + key + `":null}`
		if _, err := loadAgentConfig(writeAgentJSON(t, body)); err == nil {
			t.Fatalf("%s null fault key accepted", key)
		}
	}
}

// The optional fault field normalizes omitted/empty/clock to clock,
// accepts diskfull, and rejects null/non-string/unknown values.
func TestAgentConfigFault(t *testing.T) {
	tok := strings.Repeat("a", 64)
	valid := map[string]string{
		"omitted":  `{"run":"df0001","token":"` + tok + `"}`,
		"empty":    `{"run":"df0001","token":"` + tok + `","fault":""}`,
		"clock":    `{"run":"df0001","token":"` + tok + `","fault":"clock"}`,
		"diskfull": `{"run":"df0001","token":"` + tok + `","fault":"diskfull"}`,
	}
	want := map[string]string{
		"omitted": "clock", "empty": "clock", "clock": "clock", "diskfull": "diskfull",
	}
	for name, body := range valid {
		cfg, err := loadAgentConfig(writeAgentJSON(t, body))
		if err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
		if cfg.Fault != want[name] {
			t.Fatalf("%s normalized to %q want %q", name, cfg.Fault, want[name])
		}
	}
	invalid := map[string]string{
		"null":    `{"run":"df0001","token":"` + tok + `","fault":null}`,
		"number":  `{"run":"df0001","token":"` + tok + `","fault":42}`,
		"bool":    `{"run":"df0001","token":"` + tok + `","fault":true}`,
		"unknown": `{"run":"df0001","token":"` + tok + `","fault":"oom"}`,
	}
	for name, body := range invalid {
		if _, err := loadAgentConfig(writeAgentJSON(t, body)); err == nil {
			t.Fatalf("%s fault accepted", name)
		}
	}
}

func TestCmdlineAndBootIDGuards(t *testing.T) {
	if !cmdlineHasRun("ro init=/init soak_run=FNBVx8 soak_phase=worker", "FNBVx8") {
		t.Fatal("exact soak_run rejected")
	}
	for _, bad := range []string{
		"ro soak_run=FNBVx8other", "ro xsoak_run=FNBVx8", "ro soak_run="} {
		if cmdlineHasRun(bad, "FNBVx8") {
			t.Fatalf("cmdline %q accepted", bad)
		}
	}
	if !validBootID("9f0c7a1e-2b3d-4e5f-8a9b-0c1d2e3f4a5b") {
		t.Fatal("uuid boot id rejected")
	}
	for _, bad := range []string{"", "abc", "9f0c7a1e-2b3d-4e5f-8a9b"} {
		if validBootID(bad) {
			t.Fatalf("boot id %q accepted", bad)
		}
	}
}

// Lifecycle seam used by run(): normal stop joins children before unmount.
func TestGracefulStopNormalUnmount(t *testing.T) {
	var order []string
	unmounted := false
	l := &lifecycle{
		mounted: true,
		syncFn:  func() { order = append(order, "sync") },
		unmountFn: func() error {
			order = append(order, "unmount")
			unmounted = true
			return nil
		},
		httpStop: func(ctx context.Context) error {
			order = append(order, "http")
			return nil
		},
	}
	workerDone := make(chan struct{})
	bridgeDone := make(chan struct{})
	l.worker = &childProc{name: "worker", done: workerDone,
		signal: func() error { order = append(order, "wsig"); close(workerDone); return nil },
		kill:   func() error { order = append(order, "wkill"); close(workerDone); return nil }}
	l.bridge = &childProc{name: "bridge", done: bridgeDone,
		signal: func() error { order = append(order, "bsig"); close(bridgeDone); return nil },
		kill:   func() error { order = append(order, "bkill"); close(bridgeDone); return nil }}
	if err := l.gracefulStop(); err != nil {
		t.Fatalf("normal stop failed: %v", err)
	}
	want := []string{"wsig", "sync", "unmount", "http", "bsig"}
	if len(order) != len(want) {
		t.Fatalf("order %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order %v", order)
		}
	}
	if !unmounted || !l.unmounted {
		t.Fatal("unmount not performed")
	}
}

// A stuck worker must never allow an unmount; the refusal is an error.
func TestGracefulStopRefusesUnmountWhenWorkerAlive(t *testing.T) {
	unmounted := false
	l := &lifecycle{
		mounted:   true,
		unmountFn: func() error { unmounted = true; return nil },
	}
	workerDone := make(chan struct{}) // neither signal nor kill can stop this child
	l.worker = &childProc{name: "worker", done: workerDone,
		signal: func() error { return errors.New("injected signal failure") },
		kill:   func() error { return errors.New("injected kill failure") }}
	done := make(chan error, 1)
	go func() { done <- l.gracefulStop() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stuck worker reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("gracefulStop hung")
	}
	if unmounted {
		t.Fatal("unmounted while worker still alive")
	}
}

// stopChild bounds: forced wait after kill returns an error, not a hang.
func TestStopChildForcedWaitBounded(t *testing.T) {
	c := &childProc{name: "x", done: make(chan struct{}),
		signal: func() error { return nil },
		kill:   func() error { return nil }}
	err := stopChild(c, 10*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("forced wait returned success")
	}
}

func TestStopChildPropagatesSignalError(t *testing.T) {
	done := make(chan struct{})
	killed := false
	c := &childProc{name: "x", done: done,
		signal: func() error { return errors.New("sig fail") },
		kill:   func() error { killed = true; close(done); return nil }}
	if err := stopChild(c, time.Second, time.Second); err == nil ||
		!strings.Contains(err.Error(), "x signal: sig fail") || !killed || !c.finished() {
		t.Fatalf("signal error not propagated: %v", err)
	}
}

// This is the same awaitStop call made by run(). A 202 request must release
// the main loop without a process signal, otherwise the VM never powers off.
func TestActualControlLoopReturnsOnRequest(t *testing.T) {
	request := make(chan struct{}, 1)
	worker := &childProc{done: make(chan struct{})}
	bridge := &childProc{done: make(chan struct{})}
	returned := make(chan error, 1)
	go func() {
		returned <- awaitStop(request, make(chan os.Signal), worker, bridge, make(chan error))
	}()
	request <- struct{}{}
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("normal shutdown still waits for a signal")
	}
}

func TestActualControlLoopRejectsUnexpectedExit(t *testing.T) {
	for _, which := range []string{"worker", "bridge", "http"} {
		t.Run(which, func(t *testing.T) {
			worker := &childProc{done: make(chan struct{})}
			bridge := &childProc{done: make(chan struct{})}
			httpExit := make(chan error, 1)
			switch which {
			case "worker":
				close(worker.done) // even exit 0 before the request is a failure
			case "bridge":
				close(bridge.done)
			case "http":
				httpExit <- errors.New("listener failed")
			}
			if err := awaitStop(make(chan struct{}), make(chan os.Signal), worker, bridge, httpExit); err == nil {
				t.Fatal("unexpected runtime exit became normal shutdown")
			}
		})
	}
}

func TestStartupFailureCleansMountedData(t *testing.T) {
	unmounted, closed := false, false
	l := &lifecycle{
		mounted:   true,
		unmountFn: func() error { unmounted = true; return nil },
		httpStop:  func(context.Context) error { closed = true; return nil },
	}
	if err := l.gracefulStop(); err != nil || !unmounted || !closed {
		t.Fatalf("startup failure leaked owned resources: %v", err)
	}
}

func TestBearerAuthorized(t *testing.T) {
	token := strings.Repeat("b", 64)
	if bearerAuthorized("", token) || bearerAuthorized("Bearer wrong", token) ||
		bearerAuthorized("bearer "+token, token) {
		t.Fatal("bearer check accepted bad header")
	}
	if !bearerAuthorized("Bearer "+token, token) {
		t.Fatal("bearer check rejected good header")
	}
}

// The real shutdown handler must answer 202 once, run the async sequence,
// and answer 409 on repeats without deadlocking the handler.
func TestShutdownHandlerOnce(t *testing.T) {
	cfg := agentConfig{Run: "FNBVx8", Token: strings.Repeat("c", 64)}
	sched := &shutdownScheduler{}
	request := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(
		shutdownHandler(cfg, sched, request)))
	defer srv.Close()

	post := func(auth string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := post(""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth shutdown: %d", resp.StatusCode)
	}
	if resp := post("Bearer " + cfg.Token); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first shutdown: %d", resp.StatusCode)
	}
	select {
	case <-request:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown request never reached the control loop channel")
	}
	if resp := post("Bearer " + cfg.Token); resp.StatusCode != http.StatusConflict {
		t.Fatalf("second shutdown: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	get, err := http.DefaultClient.Do(req)
	if err != nil || get.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET shutdown not rejected: %v", get.StatusCode)
	}
}

func TestOwnershipMarkerGuards(t *testing.T) {
	if !freshEntries([]string{"lost+found"}) {
		t.Fatal("fresh volume rejected")
	}
	if freshEntries([]string{"lost+found", "foreign.db"}) ||
		freshEntries([]string{"worker"}) || freshEntries(nil) {
		t.Fatal("foreign volume accepted as fresh")
	}
	if err := validateOwnerMarker([]byte("FNBVx8\n"), "FNBVx8"); err != nil {
		t.Fatalf("exact marker rejected: %v", err)
	}
	for _, bad := range []string{"FNBVx8", "FNBVx8\n\n", "other9\n", ""} {
		if err := validateOwnerMarker([]byte(bad), "FNBVx8"); err == nil {
			t.Fatalf("marker %q accepted", bad)
		}
	}
	if !expectSerial([]byte("soak-FNBVx8-a\n"), "FNBVx8", "a") ||
		expectSerial([]byte("soak-FNBVx8-b\n"), "FNBVx8", "a") {
		t.Fatal("serial guard wrong")
	}
}
