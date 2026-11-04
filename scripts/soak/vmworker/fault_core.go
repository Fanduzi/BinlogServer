// Package main implements the fault job: one owned fault-probe child per
// boot behind an authenticated /faults/<kind> endpoint; lifecycle only.
// input: bearer HTTP requests on /faults/<kind>, owned fault child.
// output: lifecycle facts only - started/running/exit_code/error JSON.
// pos: portable fault job for worker_supervisor.go; no metrics/verdict.
// note: POST starts the child once; GET reports real wait results.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// faultJob owns at most one fault-probe child per boot. The kind is the
// immutable boot-selected fault (clock or diskfull); the start factory is
// injected so portable tests can substitute fake children.
type faultJob struct {
	cfg      agentConfig
	bootID   string
	kind     string
	start    func() (*childProc, error)
	mu       sync.Mutex
	started  bool
	child    *childProc
	startErr error
	closing  bool
}

func newFaultJob(cfg agentConfig, bootID, kind string, start func() (*childProc, error)) *faultJob {
	return &faultJob{cfg: cfg, bootID: bootID, kind: kind, start: start}
}

// faultFields renders the per-kind marker fields for emitExit: every kind
// key is always present; only the selected kind may be true/non-null.
func faultFields(kind string, started bool, exit any) map[string]any {
	var clockStarted, diskfullStarted bool
	var clockExit, diskfullExit any
	if started {
		switch kind {
		case "clock":
			clockStarted, clockExit = true, exit
		case "diskfull":
			diskfullStarted, diskfullExit = true, exit
		}
	}
	return map[string]any{
		"clock_started":    clockStarted,
		"clock_exit":       clockExit,
		"diskfull_started": diskfullStarted,
		"diskfull_exit":    diskfullExit,
	}
}

// status snapshots the job. exit_code is populated only after the child's
// done channel closed, which is the only point its exit code is safe to read.
func (j *faultJob) status() map[string]any {
	j.mu.Lock()
	child := j.child
	started := j.started
	startErr := j.startErr
	j.mu.Unlock()
	running := false
	var exit any
	if child != nil && child.done != nil {
		if child.finished() {
			if child.exitCode != nil {
				exit = *child.exitCode
			}
		} else {
			running = true
		}
	}
	errStr := ""
	if startErr != nil {
		errStr = startErr.Error()
	}
	return map[string]any{
		"run":       j.cfg.Run,
		"boot_id":   j.bootID,
		"started":   started,
		"running":   running,
		"exit_code": exit,
		"error":     errStr,
	}
}

// handler serves GET (status) and POST (one-time start). Bearer auth and an
// empty body are required for both; any other method or body is rejected.
func (j *faultJob) handler(w http.ResponseWriter, r *http.Request) {
	if !bearerAuthorized(r.Header.Get("Authorization"), j.cfg.Token) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(j.status())
	case http.MethodPost:
		// The mutex is held through the factory call and installation so
		// a racing wait cannot observe an admitted-but-uninstalled child.
		j.mu.Lock()
		if j.closing || j.started {
			j.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			return
		}
		j.started = true
		if j.start == nil {
			j.startErr = errors.New("no fault start function")
			j.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		child, err := j.start()
		if err == nil && (child == nil || child.done == nil) {
			err = errors.New("fault factory returned invalid child")
		}
		j.child = child
		j.startErr = err
		j.mu.Unlock()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// wait joins a started fault child. A normal finish requires done closed
// with an actual zero exit code; a timeout kills ONLY this child, waits
// the forced bound, and is ALWAYS an error even if the exit code is 0.
func (j *faultJob) wait(grace, forced time.Duration) error {
	// Mark closing under the lock so every later POST is a 409 and no
	// child can be started after cleanup begins.
	j.mu.Lock()
	j.closing = true
	child := j.child
	startErr := j.startErr
	kind := j.kind
	j.mu.Unlock()
	if startErr != nil {
		return fmt.Errorf("%s start: %w", kind, startErr)
	}
	if child == nil {
		return nil
	}
	if child.done == nil {
		return errors.New(kind + " child has no completion channel")
	}
	select {
	case <-child.done:
		if child.waitErr != nil {
			return fmt.Errorf("%s wait: %w", kind, child.waitErr)
		}
		if child.exitCode == nil || *child.exitCode != 0 {
			return fmt.Errorf("%s child exit %v", kind, child.exitCode)
		}
		return nil
	case <-time.After(grace):
		// The fault child is never signaled; only its own kill is used.
		// A kill error still attempts the bounded forced join below.
		var killErr error
		if err := child.kill(); err != nil {
			killErr = fmt.Errorf("%s kill: %w", kind, err)
		}
		select {
		case <-child.done:
			if killErr != nil {
				return killErr
			}
			return fmt.Errorf("%s required forced kill (exit %v)", kind, child.exitCode)
		case <-time.After(forced):
			if killErr != nil {
				return killErr
			}
			return errors.New(kind + " child still alive after forced wait")
		}
	}
}
