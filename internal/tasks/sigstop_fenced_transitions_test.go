package tasks

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/healthstore"
)

type fencedSpyStore struct {
	*fakeStore
	mu             sync.Mutex
	owner          string
	epoch          int64
	unfencedCalls  int
	fencedCalls    int
	yieldCalls     int
	lastYield      YieldCommit
	yieldRows      int64
	allowYieldGate bool
}

func (f *fencedSpyStore) UpsertTask(ctx context.Context, task Task) error {
	f.mu.Lock()
	f.unfencedCalls++
	f.mu.Unlock()
	return f.fakeStore.UpsertTask(ctx, task)
}

func (f *fencedSpyStore) UpsertTaskFenced(ctx context.Context, task Task, owner string, epoch int64) error {
	f.mu.Lock()
	f.fencedCalls++
	curOwner, curEpoch := f.owner, f.epoch
	f.mu.Unlock()
	if curOwner != owner || curEpoch != epoch {
		return healthstore.ErrFenced
	}
	return f.fakeStore.UpsertTask(ctx, task)
}

func (f *fencedSpyStore) CommitYield(_ context.Context, row YieldCommit) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.yieldCalls++
	f.lastYield = row
	if f.epoch != row.ExpectEpoch {
		return 0, nil
	}
	return f.yieldRows, nil
}

func (f *fencedSpyStore) RegisterClusterStorage(_ context.Context, mode string) (string, error) {
	return mode, nil
}

func (f *fencedSpyStore) CountOlderProtocols(_ context.Context, _ string, _ int64) (int, error) {
	return 0, nil
}

type dummyMetaLease struct{}

func (dummyMetaLease) Acquire(context.Context, string, string, time.Duration) (int64, bool, error) {
	return 1, true, nil
}
func (dummyMetaLease) Renew(context.Context, string, string, int64, time.Time, time.Duration) (bool, error) {
	return true, nil
}
func (dummyMetaLease) Release(context.Context, string, string, int64) (bool, error) {
	return true, nil
}
func (dummyMetaLease) Verify(context.Context, string, string, int64) (bool, error) {
	return true, nil
}

func TestIsTransientMetadataError_BusyBuffer(t *testing.T) {
	if !IsTransientMetadataError(errors.New("busy buffer")) {
		t.Fatal("expected busy buffer to be classified as transient metadata error")
	}
	if !IsTransientMetadataError(errors.New("upsert checkpoint: BUSY BUFFER")) {
		t.Fatal("expected wrapped uppercase BUSY BUFFER to be classified as transient metadata error")
	}
}

func TestHolderTransitionsFencedAfterTakeover(t *testing.T) {
	cases := []struct {
		name         string
		initialState State
		wantErr      error
		run          func(s *Scheduler, task Task) error
	}{
		{
			name:         "markStartingLocked",
			initialState: StateCreated,
			wantErr:      ErrLeaseNotAcquired,
			run: func(s *Scheduler, task Task) error {
				return s.markStartingLocked(task)
			},
		},
		{
			name:         "markRetryBackoffLocked",
			initialState: StateRunning,
			run: func(s *Scheduler, task Task) error {
				return s.markRetryBackoffLocked(task, "EOF")
			},
		},
		{
			name:         "markRetryingLocked",
			initialState: StateRetryBackoff,
			run: func(s *Scheduler, task Task) error {
				cp := task
				return s.markRetryingLocked(&cp)
			},
		},
		{
			name:         "markRunnerReadyLocked",
			initialState: StateStarting,
			run: func(s *Scheduler, task Task) error {
				return s.markRunnerReadyLocked(task.ID)
			},
		},
		{
			name:         "markLeaseDegradedLocked",
			initialState: StateRunning,
			run: func(s *Scheduler, task Task) error {
				return s.markLeaseDegradedLocked(task.ID, "renew failed", time.Now())
			},
		},
		{
			name:         "markLeaseRenewedLocked",
			initialState: StateLeaseDegraded,
			run: func(s *Scheduler, task Task) error {
				return s.markLeaseRenewedLocked(task.ID)
			},
		},
		{
			name:         "persistRetryBudget",
			initialState: StateRunning,
			run: func(s *Scheduler, task Task) error {
				s.mu.Unlock()
				s.persistRetryBudget(task.ID, 3, 2)
				s.mu.Lock()
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fencedSpyStore{
				fakeStore: newFakeStore(),
				owner:     "worker-2",
				epoch:     2,
			}
			newOwnerRow := Task{
				ID:            "t1",
				Name:          "task-1",
				State:         StateRunning,
				DesiredRun:    TaskDesiredRun,
				OwnerWorkerID: "worker-2",
				Epoch:         2,
				RunID:         "run-w2-e2",
				SpecRevision:  1,
			}
			if err := store.fakeStore.UpsertTask(context.Background(), newOwnerRow); err != nil {
				t.Fatal(err)
			}

			s := NewScheduler(WithStore(store), WithClusterWorkerID("worker-1"), WithLeaseClock(NewLeaseClock()))
			stale := Task{
				ID:            "t1",
				Name:          "task-1",
				State:         tc.initialState,
				DesiredRun:    TaskDesiredRun,
				OwnerWorkerID: "worker-1",
				Epoch:         1,
				RunID:         "run-w1-e1",
				SpecRevision:  1,
			}
			cancelled := false
			s.mu.Lock()
			s.tasks["t1"] = stale
			s.cancels["t1"] = func() { cancelled = true }
			s.leaseClock.Confirm("t1", 1, time.Now(), time.Minute)
			err := tc.run(s, stale)
			gotMem := s.tasks["t1"]
			_, stillUnpublished := s.unpublished["t1"]
			lost := s.leaseClock.Lost("t1", 1)
			s.mu.Unlock()

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if store.unfencedCalls != 0 {
				t.Fatalf("unfenced UpsertTask called %d times, want 0", store.unfencedCalls)
			}
			if store.fencedCalls == 0 {
				t.Fatal("expected UpsertTaskFenced to be called")
			}
			stored, err := store.fakeStore.GetTask(context.Background(), "t1")
			if err != nil {
				t.Fatal(err)
			}
			if stored.OwnerWorkerID != "worker-2" || stored.Epoch != 2 || stored.State != StateRunning || stored.RunID != "run-w2-e2" {
				t.Fatalf("stale owner clobbered new owner row: %+v", stored)
			}
			if gotMem.OwnerWorkerID != "" || gotMem.Epoch != 0 {
				t.Fatalf("stale owner did not yield local ownership: %+v", gotMem)
			}
			if !cancelled || !lost || stillUnpublished {
				t.Fatalf("expected cancel=%v lost=%v unpublished=%v", cancelled, lost, stillUnpublished)
			}
		})
	}
}

func TestMarkFailedLocked_AtomicCommitYieldSkipsPostYieldUpsert(t *testing.T) {
	t.Run("active owner commits FAILED atomically without second upsert", func(t *testing.T) {
		store := &fencedSpyStore{
			fakeStore: newFakeStore(),
			owner:     "worker-1",
			epoch:     1,
			yieldRows: 1,
		}
		s := NewScheduler(
			WithStore(store),
			WithClusterLeaseManager(dummyMetaLease{}),
			WithClusterGate(store),
			WithClusterWorkerID("worker-1"),
		)
		s.mu.Lock()
		s.tasks["t1"] = Task{
			ID:                 "t1",
			State:              StateRunning,
			DesiredRun:         TaskDesiredRun,
			OwnerWorkerID:      "worker-1",
			Epoch:              1,
			RunID:              "run-1",
			SpecRevision:       1,
			RowGeneration:      3,
			RowGenerationKnown: true,
		}
		err := s.markFailedLocked("t1", CodeSourceSwitchover+": server_uuid changed")
		s.mu.Unlock()

		if err != nil {
			t.Fatalf("markFailedLocked err = %v", err)
		}
		if store.yieldCalls != 1 {
			t.Fatalf("CommitYield calls = %d, want 1", store.yieldCalls)
		}
		if store.unfencedCalls != 0 || store.fencedCalls != 0 {
			t.Fatalf("expected zero post-CommitYield upserts, got unfenced=%d fenced=%d", store.unfencedCalls, store.fencedCalls)
		}
		if store.lastYield.State != string(StateFailed) || store.lastYield.Owner != "" || store.lastYield.Epoch != 0 || store.lastYield.RunID != "" {
			t.Fatalf("CommitYield FAILED payload must clear owner/epoch/run_id: %+v", store.lastYield)
		}
		if store.lastYield.ExpectEpoch != 1 || !store.lastYield.Release || store.lastYield.ReleaseEpoch != 1 {
			t.Fatalf("CommitYield must keep ExpectEpoch/ReleaseEpoch=1: %+v", store.lastYield)
		}
		if store.lastYield.LastError != CodeSourceSwitchover+": server_uuid changed" {
			t.Fatalf("CommitYield LastError = %q", store.lastYield.LastError)
		}
	})

	t.Run("stale owner discarded by CommitYield yields lease and skips upsert", func(t *testing.T) {
		store := &fencedSpyStore{
			fakeStore: newFakeStore(),
			owner:     "worker-2",
			epoch:     2,
			yieldRows: 1,
		}
		s := NewScheduler(
			WithStore(store),
			WithClusterLeaseManager(dummyMetaLease{}),
			WithClusterGate(store),
			WithClusterWorkerID("worker-1"),
		)
		cancelled := false
		s.mu.Lock()
		s.tasks["t1"] = Task{
			ID:                 "t1",
			State:              StateRunning,
			DesiredRun:         TaskDesiredRun,
			OwnerWorkerID:      "worker-1",
			Epoch:              1,
			RunID:              "run-1",
			SpecRevision:       1,
			RowGeneration:      3,
			RowGenerationKnown: true,
		}
		s.cancels["t1"] = func() { cancelled = true }
		err := s.markFailedLocked("t1", "CHECKPOINT_WRITE_FAILED: busy buffer")
		gotMem := s.tasks["t1"]
		s.mu.Unlock()

		if err != nil {
			t.Fatalf("markFailedLocked err = %v", err)
		}
		if store.unfencedCalls != 0 || store.fencedCalls != 0 {
			t.Fatalf("stale owner must not upsert after discarded CommitYield: unfenced=%d fenced=%d", store.unfencedCalls, store.fencedCalls)
		}
		if !cancelled || gotMem.OwnerWorkerID != "" || gotMem.Epoch != 0 {
			t.Fatalf("stale owner must yield local ownership after discarded CommitYield: cancelled=%v mem=%+v", cancelled, gotMem)
		}
	})
}
