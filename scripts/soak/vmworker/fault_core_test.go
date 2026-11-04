// Package main tests the fault job gates, lifecycle and bounded waits.
// input: fake fault children, httptest requests.
// output: assertions on auth/method/body gating, lifecycle, wait bounds.
// pos: portable -race tests for fault_core.go only.
// note: every wait/kill path must prove joins, never silent success.
package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

var faultCfg = agentConfig{Run: "df0001", Token: strings.Repeat("d", 64)}

func faultRequest(t *testing.T, j *faultJob, method, auth string, body *strings.Reader) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, "/faults/"+j.kind, body)
	} else {
		req = httptest.NewRequest(method, "/faults/"+j.kind, nil)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	j.handler(rec, req)
	return rec
}

func noFault() func() (*childProc, error) {
	return func() (*childProc, error) { return nil, errors.New("factory must not run") }
}

func TestFaultAuthMethodBodyGates(t *testing.T) {
	j := newFaultJob(faultCfg, "boot-id-1", "clock", noFault())
	if rec := faultRequest(t, j, http.MethodGet, "", nil); rec.Code != 401 {
		t.Fatalf("unauth GET: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodDelete, "Bearer "+faultCfg.Token, nil); rec.Code != 405 {
		t.Fatalf("wrong method: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, strings.NewReader("x")); rec.Code != 400 {
		t.Fatalf("nonempty POST: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodGet, "Bearer "+faultCfg.Token, strings.NewReader("x")); rec.Code != 400 {
		t.Fatalf("nonempty GET: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/faults/clock", nil)
	req.Header.Set("Authorization", "Bearer "+faultCfg.Token)
	req.TransferEncoding = []string{"chunked"}
	rec := httptest.NewRecorder()
	j.handler(rec, req)
	if rec.Code != 400 {
		t.Fatalf("chunked body not rejected: %d", rec.Code)
	}
}

func TestFaultStatusBeforeStart(t *testing.T) {
	j := newFaultJob(faultCfg, "boot-id-2", "clock", noFault())
	rec := faultRequest(t, j, http.MethodGet, "Bearer "+faultCfg.Token, nil)
	if rec.Code != 200 {
		t.Fatalf("GET status: %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"started":false`) ||
		!strings.Contains(body, `"running":false`) ||
		!strings.Contains(body, `"exit_code":null`) {
		t.Fatalf("unexpected status: %s", body)
	}
}

func TestFaultPostOnceThen409(t *testing.T) {
	child := &childProc{done: make(chan struct{})}
	calls := 0
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) {
		calls++
		return child, nil
	})
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 202 {
		t.Fatalf("first POST: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 409 {
		t.Fatalf("duplicate POST: %d", rec.Code)
	}
	if calls != 1 {
		t.Fatalf("factory called %d times", calls)
	}
}

func TestFaultFactoryError500RetainedNoRetry(t *testing.T) {
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) {
		return nil, errors.New("spawn failed")
	})
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 500 {
		t.Fatalf("factory error POST: %d", rec.Code)
	}
	st := j.status()
	if st["started"] != true || st["error"] != "spawn failed" {
		t.Fatalf("start error not retained: %v", st)
	}
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 409 {
		t.Fatalf("retry should be 409: %d", rec.Code)
	}
}

func TestFaultStatusRunningExitNull(t *testing.T) {
	zero := 0
	child := &childProc{done: make(chan struct{}), exitCode: &zero}
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	st := j.status()
	if st["running"] != true || st["exit_code"] != nil {
		t.Fatalf("running status wrong: %v", st)
	}
	close(child.done)
	st = j.status()
	if st["running"] != false || st["exit_code"] != 0 {
		t.Fatalf("done status wrong: %v", st)
	}
}

func TestFaultWaitNormalNoSignalNoKill(t *testing.T) {
	signaled, killed := false, false
	zero := 0
	child := &childProc{
		done:     make(chan struct{}),
		exitCode: &zero,
	}
	child.signal = func() error { signaled = true; return nil }
	child.kill = func() error { killed = true; return nil }
	close(child.done)
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	if err := j.wait(time.Second, time.Second); err != nil {
		t.Fatalf("normal wait failed: %v", err)
	}
	if signaled || killed {
		t.Fatal("normal wait signaled or killed the child")
	}
}

func TestFaultWaitPendingCompletesAfterRelease(t *testing.T) {
	child := &childProc{done: make(chan struct{})}
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	waitDone := make(chan error, 1)
	go func() { waitDone <- j.wait(25*time.Second, 3*time.Second) }()
	select {
	case <-waitDone:
		t.Fatal("wait returned before child done")
	case <-time.After(50 * time.Millisecond):
	}
	zero := 0
	child.exitCode = &zero
	close(child.done)
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("released wait failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not complete after release")
	}
}

func TestFaultWaitNonzeroAndMissingCode(t *testing.T) {
	cases := map[string]*int{}
	one := 1
	cases["nonzero"] = &one
	cases["missing"] = nil
	for name, code := range cases {
		child := &childProc{done: make(chan struct{}), exitCode: code}
		close(child.done)
		j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
		faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
		if err := j.wait(time.Second, time.Second); err == nil {
			t.Fatalf("%s exit reported success", name)
		}
	}
}

func TestFaultWaitTimeoutKillsOnceAndErrors(t *testing.T) {
	killCount := 0
	child := &childProc{done: make(chan struct{})}
	child.signal = func() error { t.Fatal("fault child must never be signaled"); return nil }
	child.kill = func() error {
		killCount++
		zero := 0
		child.exitCode = &zero
		close(child.done)
		return nil
	}
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	err := j.wait(50*time.Millisecond, 50*time.Millisecond)
	if err == nil {
		t.Fatal("forced-kill wait reported success")
	}
	if killCount != 1 {
		t.Fatalf("kill called %d times", killCount)
	}
	if !strings.Contains(err.Error(), "forced kill") {
		t.Fatalf("expected forced-kill error, got %v", err)
	}
}

func TestFaultWaitNoJobIsNoOp(t *testing.T) {
	j := newFaultJob(faultCfg, "b", "clock", noFault())
	if err := j.wait(time.Second, time.Second); err != nil {
		t.Fatalf("no-job wait: %v", err)
	}
}

// A factory error must propagate into wait; an agent must not report a
// normal run while the fault child never started.
func TestFaultWaitPropagatesStartError(t *testing.T) {
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) {
		return nil, errors.New("spawn failed")
	})
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	if err := j.wait(time.Second, time.Second); err == nil ||
		!strings.Contains(err.Error(), "spawn failed") {
		t.Fatalf("start error not propagated: %v", err)
	}
}

// Once cleanup marks the job closing, every later POST is refused and
// the factory must never run again, for either kind.
func TestFaultClosingRefusesLaterPost(t *testing.T) {
	for _, kind := range []string{"clock", "diskfull"} {
		j := newFaultJob(faultCfg, "b", kind, func() (*childProc, error) {
			t.Fatal("factory must not run after closing")
			return nil, nil
		})
		if err := j.wait(time.Second, time.Second); err != nil {
			t.Fatalf("pre-close wait: %v", err)
		}
		if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 409 {
			t.Fatalf("%s POST after closing: %d", kind, rec.Code)
		}
	}
}

// A factory that returns a nil child or one with a nil done channel is
// invalid: the wait must error, never silently accept it.
func TestFaultWaitNilChildAndNilDone(t *testing.T) {
	nilDone := &childProc{}
	for name, child := range map[string]*childProc{"nil": nil, "nilDone": nilDone} {
		j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) {
			return child, nil
		})
		rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
		if rec.Code != 500 {
			t.Fatalf("%s invalid factory POST: %d", name, rec.Code)
		}
		st := j.status()
		if st["started"] != true || st["error"] == "" {
			t.Fatalf("%s invalid factory not retained: %v", name, st)
		}
		if err := j.wait(time.Second, time.Second); err == nil {
			t.Fatalf("%s invalid factory wait reported success", name)
		}
	}
}

// A blocked factory must not let wait return early: the factory holds
// the job mutex, so a concurrent wait proceeds only after installation.
func TestFaultBlockedFactoryJoinsBeforeWait(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	child := &childProc{done: make(chan struct{})}
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) {
		close(entered)
		<-release
		return child, nil
	})
	postDone := make(chan int, 1)
	go func() {
		rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
		postDone <- rec.Code
	}()
	// Ensure the POST factory holds the job mutex before wait starts,
	// so the wait cannot sneak in as a legitimate no-job no-op.
	<-entered
	waitDone := make(chan error, 1)
	go func() { waitDone <- j.wait(25*time.Second, 3*time.Second) }()
	// wait must not complete while the factory is still blocked
	select {
	case <-waitDone:
		t.Fatal("wait returned before blocked factory installed child")
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	<-postDone
	zero := 0
	child.exitCode = &zero
	close(child.done)
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("wait after factory release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not finish after factory release")
	}
}

// A kill error must still attempt the bounded forced join and always
// return an error, never a silent normal.
func TestFaultKillErrorStillJoinsAndErrors(t *testing.T) {
	child := &childProc{done: make(chan struct{})}
	child.kill = func() error {
		// simulate kill failure while the child completes anyway
		zero := 0
		child.exitCode = &zero
		close(child.done)
		return errors.New("kill refused")
	}
	j := newFaultJob(faultCfg, "b", "clock", func() (*childProc, error) { return child, nil })
	faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil)
	err := j.wait(50*time.Millisecond, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "kill refused") {
		t.Fatalf("kill error not propagated: %v", err)
	}
}

// A nil start function is a retained start error, never a panic.
func TestFaultNilStartFunction(t *testing.T) {
	j := newFaultJob(faultCfg, "b", "clock", nil)
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 500 {
		t.Fatalf("nil factory POST: %d", rec.Code)
	}
	if err := j.wait(time.Second, time.Second); err == nil {
		t.Fatal("nil factory wait reported success")
	}
}

// A diskfull job behaves identically: auth, once, invalid child, closing
// refusal - the kind is just the path/error prefix.
func TestFaultDiskfullJobSameContract(t *testing.T) {
	j := newFaultJob(faultCfg, "b", "diskfull", func() (*childProc, error) {
		return nil, errors.New("disk factory failed")
	})
	if rec := faultRequest(t, j, http.MethodGet, "", nil); rec.Code != 401 {
		t.Fatalf("unauth: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 500 {
		t.Fatalf("factory error: %d", rec.Code)
	}
	if rec := faultRequest(t, j, http.MethodPost, "Bearer "+faultCfg.Token, nil); rec.Code != 409 {
		t.Fatalf("retry after failure: %d", rec.Code)
	}
	if err := j.wait(time.Second, time.Second); err == nil ||
		!strings.Contains(err.Error(), "diskfull") {
		t.Fatalf("start error lacks kind prefix: %v", err)
	}
}

// faultFields renders every kind key; only the selected kind may be
// true/non-null, and a not-started job renders all false/null.
func TestFaultFieldsTable(t *testing.T) {
	base := map[string]any{
		"clock_started": false, "clock_exit": nil,
		"diskfull_started": false, "diskfull_exit": nil,
	}
	want := func(kind string, started bool, exit any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		if started {
			m[kind+"_started"] = true
			m[kind+"_exit"] = exit
		}
		return m
	}
	cases := []struct {
		name    string
		kind    string
		started bool
		exit    any
	}{
		{"clock started exit0", "clock", true, 0},
		{"clock before start", "clock", false, nil},
		{"diskfull started exit0", "diskfull", true, 0},
		{"diskfull running nil exit", "diskfull", true, nil},
		{"clock selected not started stray exit", "clock", false, 5},
	}
	for _, tc := range cases {
		got := faultFields(tc.kind, tc.started, tc.exit)
		exp := want(tc.kind, tc.started, tc.exit)
		if !reflect.DeepEqual(got, exp) {
			t.Fatalf("%s want %v got %v", tc.name, exp, got)
		}
	}
}
