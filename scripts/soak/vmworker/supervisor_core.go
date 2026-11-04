// Package main supervises the private VM's owned worker and bridge.
// input: agent.json path, HTTP requests, child lifecycle handles.
// output: validated config, auth/scheduling decisions, ordered graceful stop.
// pos: portable guards + lifecycle sequencer used by worker_supervisor.go.
// note: raw sequencing only; no verdict, SQL, or workload logic.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type agentConfig struct {
	Run   string `json:"run"`
	Token string `json:"token"`
	// Fault is the immutable boot-selected fault kind: clock or diskfull.
	// Omitted/empty normalizes to clock; an explicit JSON null is rejected.
	Fault string `json:"fault,omitempty"`
}

var (
	runPattern   = regexp.MustCompile(`^[A-Za-z0-9]{6}$`)
	tokenPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	uuidPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// loadAgentConfig requires the {run,token[,fault]} schema and rejects any
// trailing JSON value or garbage after the first object.
func loadAgentConfig(path string) (agentConfig, error) {
	var cfg agentConfig
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return cfg, errors.New("agent.json unreadable or oversized")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 4096 {
		return cfg, errors.New("agent.json unreadable or oversized")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("agent.json: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return cfg, errors.New("agent.json has trailing content")
	}
	if !runPattern.MatchString(cfg.Run) {
		return cfg, errors.New("agent.json run must be six alphanumerics")
	}
	if !tokenPattern.MatchString(cfg.Token) {
		return cfg, errors.New("agent.json token must be 64 hex")
	}
	// The optional fault field is normalized after the strict decode: an
	// explicit JSON null is rejected by inspecting the raw field (null is
	// not the same as omission), and only clock or diskfull is accepted.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return cfg, fmt.Errorf("agent.json raw: %w", err)
	}
	// The decoder is case-insensitive, but a non-canonical fault key must
	// never silently normalize to the default clock; require lowercase.
	for key := range raw {
		if strings.EqualFold(key, "fault") && key != "fault" {
			return cfg, errors.New("agent.json fault key must be lowercase")
		}
	}
	cfg.Fault = "clock"
	if v, ok := raw["fault"]; ok {
		if string(v) == "null" {
			return cfg, errors.New("agent.json fault must not be null")
		}
		var kind string
		if err := json.Unmarshal(v, &kind); err != nil {
			return cfg, fmt.Errorf("agent.json fault: %w", err)
		}
		switch kind {
		case "", "clock":
			cfg.Fault = "clock"
		case "diskfull":
			cfg.Fault = "diskfull"
		default:
			return cfg, fmt.Errorf("agent.json unknown fault %q", kind)
		}
	}
	return cfg, nil
}

// bearerAuthorized accepts only an exact `Bearer <token>` compared in
// constant time.
func bearerAuthorized(header, token string) bool {
	want := "Bearer " + token
	if len(header) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(header), []byte(want)) == 1
}

// cmdlineHasRun requires an exact soak_run=<run> field, never a substring.
func cmdlineHasRun(cmdline, run string) bool {
	want := "soak_run=" + run
	for _, f := range strings.Fields(cmdline) {
		if f == want {
			return true
		}
	}
	return false
}

func validBootID(id string) bool { return uuidPattern.MatchString(id) }

// shutdownScheduler admits the first shutdown request only.
type shutdownScheduler struct {
	mu        sync.Mutex
	scheduled bool
}

func (s *shutdownScheduler) try() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scheduled {
		return false
	}
	s.scheduled = true
	return true
}

// shutdownHandler schedules the graceful sequence exactly once. Bearer and
// method failures are rejected before scheduling; after the 202 it only
// offers the request to the channel so the handler can never deadlock.
func shutdownHandler(cfg agentConfig, sched *shutdownScheduler, request chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !bearerAuthorized(r.Header.Get("Authorization"), cfg.Token) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !sched.try() {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		select {
		case request <- struct{}{}:
		default:
		}
	}
}

// expectSerial reports whether a sysfs block serial is the owned disk.
func expectSerial(serial []byte, run, suffix string) bool {
	return strings.TrimSpace(string(serial)) == "soak-"+run+"-"+suffix
}

// freshEntries admits only {"lost+found"} on a freshly formatted ext4.
func freshEntries(names []string) bool {
	return len(names) == 1 && names[0] == "lost+found"
}

func ownerMarkerContent(run string) string { return run + "\n" }

func validateOwnerMarker(content []byte, run string) error {
	if string(content) != ownerMarkerContent(run) {
		return errors.New("data volume owner marker missing or foreign")
	}
	return nil
}

// childProc is an owned child with a retained completion channel: done
// closes exactly once when Wait returns; exitCode and waitErr are written
// before that close so no child exit is ever hidden.
type childProc struct {
	name     string
	done     chan struct{}
	exitCode *int
	waitErr  error
	signal   func() error
	kill     func() error
}

func (c *childProc) finished() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// stopChild sends the graceful signal, waits grace for done, then kills
// and waits forced. Every signal/kill/wait error is propagated and a
// forced kill or nonzero exit is itself an error, never silent success.
func stopChild(c *childProc, grace, forced time.Duration) error {
	if c.finished() {
		return c.waitErr
	}
	signalErr := c.signal()
	if signalErr == nil {
		select {
		case <-c.done:
			return c.waitErr
		case <-time.After(grace):
		}
	} else {
		signalErr = fmt.Errorf("%s signal: %w", c.name, signalErr)
	}
	killErr := c.kill()
	if killErr != nil {
		return errors.Join(signalErr, fmt.Errorf("%s forced kill: %w", c.name, killErr))
	}
	select {
	case <-c.done:
		return errors.Join(signalErr, fmt.Errorf("%s required forced kill (wait: %v)", c.name, c.waitErr))
	case <-time.After(forced):
		return errors.Join(signalErr, fmt.Errorf("%s still alive after forced wait", c.name))
	}
}

// awaitStop is the actual agent control loop, shared with portable regression
// tests so a successful HTTP request cannot leave PID 1 waiting for a signal.
func awaitStop(request <-chan struct{}, signals <-chan os.Signal, worker, bridge *childProc, serveErr <-chan error) error {
	select {
	case <-request:
		return nil
	case <-signals:
		return errors.New("agent terminated by signal")
	case <-worker.done:
		return fmt.Errorf("worker exited unexpectedly (wait: %v)", worker.waitErr)
	case <-bridge.done:
		return fmt.Errorf("bridge exited unexpectedly (wait: %v)", bridge.waitErr)
	case err := <-serveErr:
		return fmt.Errorf("agent HTTP server exited unexpectedly: %v", err)
	}
}

// lifecycle carries the owned-children/mount/HTTP handles shared by run
// and the shutdown path. Portable so ordinary tests can drive the same
// sequence with recorded fakes.
type lifecycle struct {
	mu        sync.Mutex
	worker    *childProc
	bridge    *childProc
	mounted   bool
	unmounted bool
	lastError string
	unmountFn func() error
	syncFn    func()
	httpStop  func(context.Context) error
}

func (l *lifecycle) setErr(err error) {
	if err == nil {
		return
	}
	l.mu.Lock()
	if l.lastError == "" {
		l.lastError = err.Error()
	}
	l.mu.Unlock()
}

// gracefulStop performs the ordered shutdown: worker SIGTERM <=40s
// (kill+3s forced wait), sync, normal unmount only after the worker is
// confirmed dead, HTTP shutdown <=5s, bridge SIGUSR1 drain <=5s (kill+3s).
// It is idempotent and is both the normal-shutdown sequence and the
// convergent cleanup for every failure path.
func (l *lifecycle) gracefulStop() error {
	var first error
	note := func(err error) {
		l.setErr(err)
		if err != nil && first == nil {
			first = err
		}
	}
	if l.worker != nil {
		if l.worker.finished() {
			note(l.worker.waitErr)
		} else {
			note(stopChild(l.worker, 40*time.Second, 3*time.Second))
		}
	}
	// Never unmount while the worker could still be alive.
	workerGone := l.worker == nil || l.worker.finished()
	if !workerGone {
		note(errors.New("refusing unmount: worker not confirmed dead"))
	}
	l.mu.Lock()
	mounted := l.mounted && !l.unmounted
	l.mu.Unlock()
	if mounted && workerGone {
		if l.syncFn != nil {
			l.syncFn()
		}
		if err := l.unmountFn(); err != nil {
			note(fmt.Errorf("unmount data A: %w", err))
		} else {
			l.mu.Lock()
			l.unmounted = true
			l.mu.Unlock()
		}
	}
	if l.httpStop != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := l.httpStop(ctx)
		cancel()
		note(err)
	}
	if l.bridge != nil {
		if l.bridge.finished() {
			note(l.bridge.waitErr)
		} else {
			note(stopChild(l.bridge, 5*time.Second, 3*time.Second))
		}
	}
	return first
}
