package tasks

import (
	"context"
	"errors"
	"testing"
	"time"
)

// globalGatedStore also gates reads, for outages affecting every node.
type globalGatedStore struct{ *ownerGatedStore }

func (s *globalGatedStore) GetTask(ctx context.Context, id string) (Task, error) {
	if err := s.g.wait(ctx); err != nil {
		return Task{}, err
	}
	return s.resumeTable.GetTask(ctx, id)
}

func (s *globalGatedStore) ListTasks(ctx context.Context) ([]Task, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, err
	}
	return s.resumeTable.ListTasks(ctx)
}

func (s *globalGatedStore) ListTasksPage(ctx context.Context, filter TaskListFilter) ([]Task, int, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, 0, err
	}
	return s.resumeTable.ListTasksPage(ctx, filter)
}

func (s *globalGatedStore) ListStartingUnownedTasks(ctx context.Context) ([]Task, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, err
	}
	return s.resumeTable.ListStartingUnownedTasks(ctx)
}

func (s *globalGatedStore) ListTasksWithExpiredLease(ctx context.Context) ([]Task, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, err
	}
	return s.resumeTable.ListTasksWithExpiredLease(ctx)
}

func (s *globalGatedStore) DeleteTask(ctx context.Context, id string) error {
	if err := s.g.wait(ctx); err != nil {
		return err
	}
	return s.resumeTable.DeleteTask(ctx, id)
}

type globalGatedLease struct{ *ownerGatedLease }

func (l *globalGatedLease) Verify(ctx context.Context, taskID, workerID string, epoch int64) (bool, error) {
	if err := l.g.wait(ctx); err != nil {
		return false, err
	}
	return l.MemoryLease.Verify(ctx, taskID, workerID, epoch)
}

func (l *globalGatedLease) ViewLease(ctx context.Context, taskID string) (string, int64, bool, error) {
	if err := l.g.wait(ctx); err != nil {
		return "", 0, false, err
	}
	return l.MemoryLease.ViewLease(ctx, taskID)
}

type globalGatedFindings struct {
	store *leaseHealthStore
	g     *metaGate
}

func (s *globalGatedFindings) UpsertFinding(ctx context.Context, finding Finding) error {
	if err := s.g.wait(ctx); err != nil {
		return err
	}
	return s.store.UpsertFinding(ctx, finding)
}

func (s *globalGatedFindings) ListFindings(ctx context.Context, taskID string, resolved bool, limit int) ([]Finding, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, err
	}
	return s.store.ListFindings(ctx, taskID, resolved, limit)
}

func (s *globalGatedFindings) ListOpenFindings(ctx context.Context, limit int) ([]Finding, error) {
	if err := s.g.wait(ctx); err != nil {
		return nil, err
	}
	return s.store.ListOpenFindings(ctx, limit)
}

// newP29GlobalWorld gates each node's task, lease and finding interfaces. It
// models those calls failing together; it does not run a MySQL server.
func newP29GlobalWorld(t *testing.T, ttl, renew, grace time.Duration) *p29World {
	t.Helper()
	leases := NewMemoryLease()
	table := &resumeTable{fencedMemoryStore: &fencedMemoryStore{lockedFakeStore: &lockedFakeStore{fakeStore: newFakeStore()}, leases: leases}}
	w := &p29World{
		t: t, leases: leases, table: table, hs: newLeaseHealthStore(leases), log: newDumpLog(),
		nodes: map[string]*Scheduler{}, gate: &metaGate{},
	}
	timeouts := InternalCallTimeouts{Read: 40 * time.Millisecond, Write: 40 * time.Millisecond, Lease: 25 * time.Millisecond, Upload: 40 * time.Millisecond}
	for _, id := range []string{"n1", "n2", "n3"} {
		store := TaskStore(&globalGatedStore{ownerGatedStore: &ownerGatedStore{resumeTable: table, g: w.gate}})
		lease := LeaseManager(&globalGatedLease{ownerGatedLease: &ownerGatedLease{MemoryLease: leases, g: w.gate}})
		runner := &nodeRunner{node: id, log: w.log}
		s := NewScheduler(
			WithStore(store),
			WithFindingStore(&globalGatedFindings{store: w.hs, g: w.gate}),
			WithClusterLeaseManager(lease),
			WithClusterWorkerID(id),
			WithClusterLease(ttl, renew, grace),
			WithLeaseClock(NewLeaseClock()),
			WithInternalCallTimeouts(timeouts),
		)
		s.SetRunner(runner)
		w.nodes[id] = s
	}
	return w
}

func TestP29GlobalGateBlocksMetadataAccess(t *testing.T) {
	w := newP29GlobalWorld(t, 2*time.Second, 15*time.Millisecond, 80*time.Millisecond)
	w.gate.pause()
	defer w.gate.resume()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, node := range []string{"n1", "n2", "n3"} {
		t.Run(node, func(t *testing.T) {
			s := w.nodes[node]
			assertCanceled := func(op string, err error) {
				t.Helper()
				if !errors.Is(err, context.Canceled) {
					t.Errorf("%s: got %v, want blocked metadata operation", op, err)
				}
			}
			_, err := s.store.GetTask(ctx, "task")
			assertCanceled("GetTask", err)
			_, err = s.store.ListTasks(ctx)
			assertCanceled("ListTasks", err)
			_, _, err = s.store.ListTasksPage(ctx, TaskListFilter{})
			assertCanceled("ListTasksPage", err)
			_, err = s.store.ListStartingUnownedTasks(ctx)
			assertCanceled("ListStartingUnownedTasks", err)
			_, err = s.store.(ExpiredLeaseTaskLister).ListTasksWithExpiredLease(ctx)
			assertCanceled("ListTasksWithExpiredLease", err)
			err = s.store.DeleteTask(ctx, "task")
			assertCanceled("DeleteTask", err)
			err = s.store.UpsertTask(ctx, Task{ID: "task"})
			assertCanceled("UpsertTask", err)
			err = s.store.(FencedTaskStore).UpsertTaskFenced(ctx, Task{ID: "task"}, node, 1)
			assertCanceled("UpsertTaskFenced", err)
			_, _, err = s.leaseManager.Acquire(ctx, "task", node, time.Second)
			assertCanceled("Acquire", err)
			_, err = s.leaseManager.Renew(ctx, "task", node, 1, time.Now(), time.Second)
			assertCanceled("Renew", err)
			_, err = s.leaseManager.Release(ctx, "task", node, 1)
			assertCanceled("Release", err)
			_, err = s.leaseManager.Verify(ctx, "task", node, 1)
			assertCanceled("Verify", err)
			_, _, _, err = s.leaseManager.(LeaseView).ViewLease(ctx, "task")
			assertCanceled("ViewLease", err)
			err = s.findings.store.UpsertFinding(ctx, Finding{})
			assertCanceled("UpsertFinding", err)
			_, err = s.findings.store.ListFindings(ctx, "task", true, 1)
			assertCanceled("ListFindings", err)
			_, err = s.findings.store.ListOpenFindings(ctx, 1)
			assertCanceled("ListOpenFindings", err)
		})
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := w.nodes["n2"].store.ListTasks(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListTasks during outage = %v, want deadline exceeded", err)
	}
}

// The owner's renew dies past grace, its dump is fenced off, and the lease
// release cannot land while the gate is closed; once meta answers, some node
// must claim the row at a newer epoch with exactly one dump.
func TestGlobalMetaOutageResumesOnNewEpoch(t *testing.T) {
	w := newP29GlobalWorld(t, 2*time.Second, 15*time.Millisecond, 80*time.Millisecond)
	id, epoch := w.start()
	w.gate.pause()
	defer w.gate.resume()
	waitRunClosed(t, w.owner(), id, "global outage past grace")
	time.Sleep(60 * time.Millisecond) // the release attempt must time out while meta is down
	for node, s := range w.nodes {
		claimed, err := s.ClaimRunnableTasks()
		if err == nil || claimed != 0 {
			t.Fatalf("%s claimed %d tasks with metadata unavailable: %v", node, claimed, err)
		}
	}
	if n := w.openRuns(id); n != 0 {
		t.Fatalf("global outage left %d active runs, want none", n)
	}
	w.gate.resume()
	w.owner().republishUnpublished()
	w.claim()
	got := w.waitResumed(id, epoch)
	if got.OwnerWorkerID == "" {
		t.Fatalf("resumed row has no owner")
	}
}
