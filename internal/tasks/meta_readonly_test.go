// Package tasks provides module-level functionality for tasks.
// input: a metadata store that refuses writes (read-only) and then recovers, a cluster lease whose renew fails the same way, and a shared health store that refuses every write
// output: proof that a dump stopped by a refused metadata write is a CRITICAL finding and not a healthy RUNNING state, that a refused cluster lease renew opens and resolves the same METADATA_WRITE_BLOCKED finding (ADR 0009 §2.4 in cluster mode), that a finding raised while the shared health store refuses writes is still served by the API merge (§25 D1), and that task events refused by the event store are replayed later
// pos: regression tests for the #336 re-QA P2/P3 (read-only meta)
// note: if this file changes, update this header and module README.md.
package tasks

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
)

// metaBlockedRunner fails its first run the way a refused checkpoint write
// does, then runs normally.
type metaBlockedRunner struct {
	mu      sync.Mutex
	calls   int
	running chan struct{}
}

func (r *metaBlockedRunner) Run(context.Context, Task) error {
	return errors.New("RunWithNotify required")
}

func (r *metaBlockedRunner) RunWithNotify(ctx context.Context, _ Task, onReady func()) error {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.mu.Unlock()
	if call == 1 {
		return NewMetadataStoreError("save checkpoint", errors.New("Error 1290 (HY000): The MySQL server is running with the --super-read-only option"))
	}
	onReady()
	select {
	case r.running <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return context.Canceled
}

// A dump stopped because the metadata store refused a write is surfaced as a
// CRITICAL METADATA_WRITE_BLOCKED finding and the task is not shown RUNNING;
// the finding resolves once the task runs again with its RUNNING row written.
func TestMetadataWriteBlockedIsCriticalAndNotRunning(t *testing.T) {
	runner := &metaBlockedRunner{running: make(chan struct{}, 1)}
	s := NewScheduler(WithRunner(runner), WithRetryBackoff(300*time.Millisecond, 300*time.Millisecond))
	task, _ := s.CreateTask("ro", "ro-key")
	_ = s.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"})
	if err := s.StartTask(task.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, ok := openFinding(s, task.ID, FindingMetadataWriteBlocked)
		return ok
	})
	f, _ := openFinding(s, task.ID, FindingMetadataWriteBlocked)
	if f.Severity != FindingCritical {
		t.Fatalf("severity %s", f.Severity)
	}
	if got, _ := s.GetTask(task.ID); got.State == StateRunning {
		t.Fatal("task shown RUNNING while its dump is stopped")
	}
	<-runner.running
	waitFor(t, func() bool {
		_, ok := openFinding(s, task.ID, FindingMetadataWriteBlocked)
		return !ok
	})
}

// In cluster mode a refused lease write has the same root cause: the metadata
// store cannot take writes. The renew loop opens the same CRITICAL
// METADATA_WRITE_BLOCKED finding (ADR 0009 §2.4) while the task shows
// LEASE_DEGRADED, and a renewed lease that writes the RUNNING row resolves it.
func TestMetadataWriteBlockedClusterLeasePath(t *testing.T) {
	readOnly := errors.New("Error 1290 (HY000): The MySQL server is running with the --super-read-only option")
	var renewCalls atomic.Int32
	lease := &fakeLeaseManager{
		acquireEpoch: 1,
		acquireOK:    true,
		renewFn: func(_ int) (bool, error) {
			if renewCalls.Add(1) <= 3 {
				return false, readOnly
			}
			return true, nil
		},
	}
	runner := &fakeRunner{started: make(chan Task, 1)}
	s := NewScheduler(
		WithRunner(runner),
		WithClusterLeaseManager(lease),
		WithClusterWorkerID("worker-a"),
		WithClusterLease(200*time.Millisecond, 10*time.Millisecond, 5*time.Second),
	)
	task, _ := s.CreateTask("ro-cluster", "ro-cluster-key")
	_ = s.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"})
	if err := s.StartTask(task.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, ok := openFinding(s, task.ID, FindingMetadataWriteBlocked)
		return ok
	})
	f, _ := openFinding(s, task.ID, FindingMetadataWriteBlocked)
	if f.Severity != FindingCritical {
		t.Fatalf("severity %s", f.Severity)
	}
	if got, _ := s.GetTask(task.ID); got.State == StateRunning {
		t.Fatal("task shown RUNNING while metadata writes are refused")
	}
	waitFor(t, func() bool {
		_, ok := openFinding(s, task.ID, FindingMetadataWriteBlocked)
		return !ok
	})
	if got, _ := s.GetTask(task.ID); got.State != StateRunning {
		t.Fatalf("state %s after the lease renewed", got.State)
	}
}

// refusedHealthStore is a shared cluster health store that refuses every
// write: not a FileStore, so the API merge has no standalone fallback.
type refusedHealthStore struct{}

func (refusedHealthStore) ApplyTransitions(context.Context, string, health.Fence, []health.Transition, health.TaskHealth) (healthstore.Applied, error) {
	return healthstore.Applied{}, errors.New("Error 1290 (HY000): The MySQL server is running with the --super-read-only option")
}
func (refusedHealthStore) ListOpenFindingsForTask(context.Context, string) ([]health.Finding, error) {
	return nil, nil
}
func (refusedHealthStore) ListHealth(context.Context) ([]health.TaskHealth, error) { return nil, nil }

// A CRITICAL finding raised while the shared cluster health store refuses
// writes must still be served by the API merge: the evaluator keeps the
// open set a refused write could not store, and ListFindings must read it
// (§25 D1). The FileStore-only fallback hid it for the whole outage.
func TestMetadataWriteBlockedServedWhileSharedStoreRefuses(t *testing.T) {
	data := t.TempDir()
	s := NewScheduler(WithDataDir(data))
	task, _ := evalTask(t, s, data)
	e := newEval(t, s, refusedHealthStore{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	s.SignalFailure(Finding{TaskID: task.ID, Kind: FindingMetadataWriteBlocked, Severity: FindingCritical})
	waitFor(t, func() bool {
		open, err := s.ListFindings(context.Background(), task.ID, false, 0)
		if err != nil {
			return false
		}
		for _, f := range open {
			if f.Kind == FindingMetadataWriteBlocked {
				return true
			}
		}
		return false
	})
}

// Events the store refused are kept and written on a later sink pass; the
// EVENT_PERSIST_FAILED finding resolves once they land.
func TestRefusedEventsAreReplayed(t *testing.T) {
	events := &failingEventStore{fakeEventStore: newFakeEventStore(), appendErr: errors.New("insert task_events: read-only")}
	s := NewScheduler(WithEventStore(events))
	task, err := s.CreateTask("ev", "ev-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := openFinding(s, task.ID, FindingEventPersistFailed); !ok {
		t.Fatal("no EVENT_PERSIST_FAILED while the store refuses events")
	}
	events.appendErr = nil
	s.republishUnpublished()
	got, _ := events.fakeEventStore.ListEvents(context.Background(), task.ID, 0)
	if len(got) == 0 || got[0].Type != "TASK_CREATED" {
		t.Fatalf("TASK_CREATED not replayed: %+v", got)
	}
	if _, ok := openFinding(s, task.ID, FindingEventPersistFailed); ok {
		t.Fatal("EVENT_PERSIST_FAILED still open after the replay")
	}
}
