package tasks

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/notify"
)

type deleteRaceTaskStore struct {
	*fakeStore
	onFirstUpsert func()
	mu            sync.Mutex
	upserts       []Task
	once          bool
}

func (d *deleteRaceTaskStore) UpsertTask(ctx context.Context, task Task) error {
	d.mu.Lock()
	d.upserts = append(d.upserts, task)
	trigger := !d.once && task.State == StateRunning
	if trigger {
		d.once = true
	}
	d.mu.Unlock()
	if trigger && d.onFirstUpsert != nil {
		d.onFirstUpsert()
	}
	return d.fakeStore.UpsertTask(ctx, task)
}

// TestPersistTaskLocked_ConcurrentDeleteDoesNotUpsertEmptyTask verifies that
// deleting a task while persistTaskLocked has released s.mu does not loop
// around with the zero-value Task{ID: ""} and upsert an empty task row.
func TestPersistTaskLocked_ConcurrentDeleteDoesNotUpsertEmptyTask(t *testing.T) {
	store := &deleteRaceTaskStore{fakeStore: newFakeStore()}
	s := NewScheduler(WithStore(store))
	task, err := s.CreateTask("race-task", "race-key")
	if err != nil {
		t.Fatal(err)
	}

	store.onFirstUpsert = func() {
		if err := s.DeleteTask(task.ID); err != nil {
			t.Errorf("concurrent DeleteTask: %v", err)
		}
	}

	s.mu.Lock()
	updated := s.tasks[task.ID]
	updated.State = StateRunning
	err = s.persistTaskLocked(updated)
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("persistTaskLocked: %v", err)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	for _, u := range store.upserts {
		if u.ID == "" {
			t.Fatalf("persistTaskLocked upserted empty Task{ID: \"\"} after concurrent delete: %+v", store.upserts)
		}
	}
}

type stubWaiverHealthStore struct {
	healthstore.Store
	mu        sync.Mutex
	waived    map[health.Key]health.Waiver
	lastFence health.Fence
}

func (s *stubWaiverHealthStore) PutWaiver(_ context.Context, _ string, fence health.Fence, w health.Waiver) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waived == nil {
		s.waived = map[health.Key]health.Waiver{}
	}
	s.lastFence = fence
	s.waived[w.Key] = w
	return nil
}

func (s *stubWaiverHealthStore) DeleteWaiver(_ context.Context, _ string, fence health.Fence, key health.Key) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFence = fence
	delete(s.waived, key)
	return nil
}

func (s *stubWaiverHealthStore) ListWaivers(_ context.Context, _ string) ([]health.Waiver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]health.Waiver, 0, len(s.waived))
	for _, w := range s.waived {
		out = append(out, w)
	}
	return out, nil
}

// TestWaiveAndUnwaiveGTIDHole_ClusterModeUsesRealTaskLease verifies that
// WaiveGTIDHole and UnwaiveGTIDHole load the real Task (owner + epoch) instead
// of passing an empty stub Task{ID: taskID} that fenceFor always rejects in
// cluster mode.
func TestWaiveAndUnwaiveGTIDHole_ClusterModeUsesRealTaskLease(t *testing.T) {
	store := newFakeStore()
	s := NewScheduler(WithStore(store))
	task, err := s.CreateTask("waive-cluster", "waive-cluster-key")
	if err != nil {
		t.Fatal(err)
	}
	task.OwnerWorkerID = "worker-a"
	task.Epoch = 3
	if err := store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	hs := &stubWaiverHealthStore{}
	ev := NewEvaluator(s, EvaluatorConfig{
		Store:   hs,
		Cluster: true,
		NodeID:  "worker-a",
		Now:     func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) },
	})

	const gtid = "edd5a29b-f089-11f1-b28e-aa5da959b20d:5-7"
	if err := ev.WaiveGTIDHole(context.Background(), task.ID, "seg-1", gtid, "intentional skip", "dba"); err != nil {
		t.Fatalf("WaiveGTIDHole in cluster mode failed: %v", err)
	}
	if hs.lastFence.Mode != health.FenceCluster || hs.lastFence.TaskEpoch != 3 || hs.lastFence.Node != "worker-a" {
		t.Fatalf("unexpected cluster waiver fence: %+v", hs.lastFence)
	}
	if err := ev.UnwaiveGTIDHole(context.Background(), task.ID, "seg-1"); err != nil {
		t.Fatalf("UnwaiveGTIDHole in cluster mode failed: %v", err)
	}
}

// TestExecDrillPipe_FailsWhenUpstreamClientFails verifies that an upstream
// replay-client crash is never hidden by a downstream exit code 0 (which POSIX
// sh -c pipes drop when pipefail is unsupported).
func TestExecDrillPipe_FailsWhenUpstreamClientFails(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not on PATH")
	}
	err := execDrillPipe(
		context.Background(),
		t.TempDir(),
		nil,
		"sh", []string{"-c", "echo upstream-boom >&2; exit 2"},
		nil,
		"sh", []string{"-c", "cat >/dev/null; exit 0"},
	)
	if err == nil || !strings.Contains(err.Error(), "upstream-boom") {
		t.Fatalf("execDrillPipe hid upstream failure: err=%v", err)
	}
}

func TestHealthNotify_BoundsQueueAndClipsUTF8Cleanly(t *testing.T) {
	many := make([]notify.Event, maxUndeliveredNotifyEvents+50)
	for i := range many {
		many[i] = notify.Event{TaskID: "1", Detail: strings.Repeat("a", 1)}
	}
	capped := capNotifyEvents(many)
	if len(capped) != maxUndeliveredNotifyEvents {
		t.Fatalf("capNotifyEvents len = %d, want %d", len(capped), maxUndeliveredNotifyEvents)
	}

	chinese := strings.Repeat("汉", 400) // 1200 bytes (> 1024, 3 bytes per rune)
	clipped := clipDetail(chinese)
	if len(clipped) > 1024 || !utf8.ValidString(clipped) {
		t.Fatalf("clipDetail produced invalid UTF-8 or exceeded limit: len=%d valid=%v", len(clipped), utf8.ValidString(clipped))
	}
}
