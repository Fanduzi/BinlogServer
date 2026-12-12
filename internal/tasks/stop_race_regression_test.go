package tasks

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingStopCommitStore simulates a concurrent GetTask/runTask stop completing
// while StopTask's commitTransitionLocked has released s.mu around UpsertTask.
type blockingStopCommitStore struct {
	mu      sync.Mutex
	tasks   map[string]Task
	onWrite func(Task)
}

func (s *blockingStopCommitStore) UpsertTask(_ context.Context, task Task) error {
	s.mu.Lock()
	if s.tasks == nil {
		s.tasks = map[string]Task{}
	}
	s.tasks[task.ID] = task
	hook := s.onWrite
	s.mu.Unlock()
	if hook != nil {
		hook(task)
	}
	return nil
}

func (s *blockingStopCommitStore) GetTask(_ context.Context, id string) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[id]
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	return task, nil
}

func (s *blockingStopCommitStore) ListTasks(context.Context) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, t)
	}
	return out, nil
}

func (s *blockingStopCommitStore) ListTasksPage(ctx context.Context, filter TaskListFilter) ([]Task, int, error) {
	items, err := s.ListTasks(ctx)
	if err != nil {
		return nil, 0, err
	}
	page, total := PageTasks(items, filter)
	return page, total, nil
}

func (s *blockingStopCommitStore) ListStartingUnownedTasks(ctx context.Context) ([]Task, error) {
	items, err := s.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	return StartingUnownedTasks(items), nil
}

func (s *blockingStopCommitStore) ListTasksWithExpiredLease(context.Context) ([]Task, error) {
	return nil, nil
}

func (s *blockingStopCommitStore) DeleteTask(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, id)
	return nil
}

type blockingReleaseLease struct {
	*MemoryLease
	mu             sync.Mutex
	releaseStarted chan struct{}
	allowRelease   chan struct{}
	releaseOnce    sync.Once
	releasedEpochs []int64
}

func (l *blockingReleaseLease) Release(ctx context.Context, taskID, owner string, epoch int64) (bool, error) {
	l.releaseOnce.Do(func() {
		close(l.releaseStarted)
		<-l.allowRelease
	})
	ok, err := l.MemoryLease.Release(ctx, taskID, owner, epoch)
	l.mu.Lock()
	l.releasedEpochs = append(l.releasedEpochs, epoch)
	l.mu.Unlock()
	return ok, err
}

func TestStopTask_DoesNotRegressConvergedStoppedBackToStopping(t *testing.T) {
	store := &blockingStopCommitStore{tasks: map[string]Task{}}
	leases := NewMemoryLease()
	sched := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("worker-a"),
		WithClusterLease(2*time.Second, 50*time.Millisecond, 500*time.Millisecond),
	)

	runnerStarted := make(chan struct{}, 1)
	sched.SetRunner(runnerFunc(func(ctx context.Context, _ Task) error {
		select {
		case runnerStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil
	}))

	task, err := sched.CreateTask("stop-race", "stop-race")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	if err := sched.StartTask(task.ID); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	select {
	case <-runnerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not start")
	}

	// While StopTask's UpsertTask(STOPPING) has already hit the store and released
	// s.mu, trigger GetTask so the local dump cancels and finishes transitioning to
	// STOPPED BEFORE StopTask reacquires s.mu in commitTransitionLocked.
	var injected sync.Once
	store.mu.Lock()
	store.onWrite = func(written Task) {
		if written.State == StateStopping {
			injected.Do(func() {
				_, _ = sched.GetTask(task.ID)
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					store.mu.Lock()
					st := store.tasks[task.ID].State
					store.mu.Unlock()
					if st == StateStopped {
						return
					}
					time.Sleep(2 * time.Millisecond)
				}
			})
		}
	}
	store.mu.Unlock()

	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}

	got, err := sched.GetTask(task.ID)
	if err != nil {
		t.Fatalf("GetTask after StopTask: %v", err)
	}
	if got.State != StateStopped {
		t.Fatalf("task state regressed to %s, want STOPPED", got.State)
	}
	sched.mu.Lock()
	memState := sched.tasks[task.ID].State
	_, unpublished := sched.unpublished[task.ID]
	sched.mu.Unlock()
	if memState != StateStopped {
		t.Fatalf("in-memory task state regressed to %s, want STOPPED", memState)
	}
	if unpublished {
		t.Fatal("converged STOPPED task must not be queued in s.unpublished as STOPPING")
	}
}

func TestStopTask_ReleasesLeaseBeforeDoneCloses(t *testing.T) {
	store := &blockingStopCommitStore{tasks: map[string]Task{}}
	leases := &blockingReleaseLease{
		MemoryLease:    NewMemoryLease(),
		releaseStarted: make(chan struct{}),
		allowRelease:   make(chan struct{}),
	}
	sched := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("worker-a"),
		WithClusterLease(2*time.Second, 50*time.Millisecond, 500*time.Millisecond),
	)

	started := make(chan int64, 4)
	sched.SetRunner(runnerFunc(func(ctx context.Context, task Task) error {
		started <- task.Epoch
		<-ctx.Done()
		return nil
	}))

	task, err := sched.CreateTask("lease-release-order", "lease-release-order")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	if err := sched.StartTask(task.ID); err != nil {
		t.Fatalf("StartTask 1: %v", err)
	}
	var firstEpoch int64
	select {
	case firstEpoch = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}

	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask 1: %v", err)
	}

	select {
	case <-leases.releaseStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected exiting run to begin releasing its lease")
	}

	// Trigger StartTask immediately while the exiting run's lease Release is
	// still in flight (reproducing a back-to-back Stop -> Start after STOPPED).
	// StartTask must wait for done (and therefore for the prior lease release)
	// before launching the next run, so the exiting run cannot release the new
	// run's lease afterwards.
	startDone := make(chan error, 1)
	go func() {
		startDone <- sched.StartTask(task.ID)
	}()

	select {
	case ep := <-started:
		t.Fatalf("second run started at epoch %d before exiting run finished releasing epoch %d lease", ep, firstEpoch)
	case <-time.After(50 * time.Millisecond):
	}

	close(leases.allowRelease)
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("StartTask 2: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartTask 2 did not finish after prior lease release unblocked")
	}

	var secondEpoch int64
	select {
	case secondEpoch = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("second run did not start")
	}
	if secondEpoch <= firstEpoch {
		t.Fatalf("expected second start epoch > %d after prior lease released, got %d", firstEpoch, secondEpoch)
	}
	held, err := leases.Verify(context.Background(), task.ID, "worker-a", secondEpoch)
	if err != nil || !held {
		t.Fatalf("expected second run lease epoch %d to stay held, held=%v err=%v", secondEpoch, held, err)
	}
	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask 2: %v", err)
	}
	if !sched.WaitRuns(2 * time.Second) {
		t.Fatal("second run did not stop cleanly")
	}
}

type failOnceReleaseLease struct {
	*MemoryLease
	failNext atomic.Bool
}

func (l *failOnceReleaseLease) Release(ctx context.Context, taskID, owner string, epoch int64) (bool, error) {
	if l.failNext.Swap(false) {
		return false, errors.New("transient release failure")
	}
	return l.MemoryLease.Release(ctx, taskID, owner, epoch)
}

func TestStartTask_FlushesFailedPendingReleaseBeforeReacquire(t *testing.T) {
	store := &blockingStopCommitStore{tasks: map[string]Task{}}
	leases := &failOnceReleaseLease{MemoryLease: NewMemoryLease()}
	sched := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("worker-a"),
		WithClusterLease(2*time.Second, 50*time.Millisecond, 500*time.Millisecond),
	)

	started := make(chan int64, 4)
	sched.SetRunner(runnerFunc(func(ctx context.Context, task Task) error {
		started <- task.Epoch
		<-ctx.Done()
		return nil
	}))

	task, err := sched.CreateTask("pending-release-race", "pending-release-race")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}
	if err := sched.StartTask(task.ID); err != nil {
		t.Fatalf("StartTask 1: %v", err)
	}
	firstEpoch := <-started

	// Fail the exiting run's Release so (worker-a, firstEpoch) is queued in pendingRelease.
	leases.failNext.Store(true)
	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask 1: %v", err)
	}
	if !sched.WaitRuns(2 * time.Second) {
		t.Fatal("first run did not exit")
	}

	sched.pendingMu.Lock()
	_, queued := sched.pendingRelease[task.ID]
	sched.pendingMu.Unlock()
	if !queued {
		t.Fatal("expected failed release to be queued in pendingRelease")
	}

	// If Release is still failing, StartTask must refuse to start rather than
	// reusing an epoch with an outstanding pending release.
	leases.failNext.Store(true)
	if err := sched.StartTask(task.ID); err == nil {
		t.Fatal("expected StartTask to fail while prior lease release is still failing")
	}

	// Operator immediately starts the task again after metadata recovers.
	// StartTask must flush the pending release before acquiring/reusing a lease,
	// so the next ClaimRunnableTasks cannot revoke the live run's lease.
	if err := sched.StartTask(task.ID); err != nil {
		t.Fatalf("StartTask 2: %v", err)
	}
	var secondEpoch int64
	select {
	case secondEpoch = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("second run did not start")
	}
	if secondEpoch <= firstEpoch {
		t.Fatalf("expected second run to advance past epoch %d after flushing pending release, got %d", firstEpoch, secondEpoch)
	}

	if _, err := sched.ClaimRunnableTasks(); err != nil {
		t.Fatalf("ClaimRunnableTasks: %v", err)
	}
	held, err := leases.Verify(context.Background(), task.ID, "worker-a", secondEpoch)
	if err != nil || !held {
		t.Fatalf("expected live run lease epoch %d to survive ClaimRunnableTasks, held=%v err=%v", secondEpoch, held, err)
	}

	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask 2: %v", err)
	}
	if !sched.WaitRuns(2 * time.Second) {
		t.Fatal("second run did not stop cleanly")
	}
}

type foregroundDumpCleanupStore struct {
	*blockingStopCommitStore
	onGetTask func(id string)
}

func (s *foregroundDumpCleanupStore) PendingDumpColumn() bool { return true }

func (s *foregroundDumpCleanupStore) SavePendingDumpCleanup(_ context.Context, taskID, _, next string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[taskID]
	if !ok {
		return false, ErrTaskNotFound
	}
	if next == "" {
		task.PendingDumpCleanup = nil
	} else {
		parsed := DecodeDumpCleanup(next)
		task.PendingDumpCleanup = &parsed
	}
	s.tasks[taskID] = task
	return true, nil
}

func (s *foregroundDumpCleanupStore) GetTask(ctx context.Context, id string) (Task, error) {
	if s.onGetTask != nil {
		s.onGetTask(id)
	}
	return s.blockingStopCommitStore.GetTask(ctx, id)
}

type spyDumpKiller struct {
	mu     sync.Mutex
	killed []uint32
}

func (k *spyDumpKiller) KillDumpThread(_ SourceConfig, connID uint32) error {
	k.mu.Lock()
	k.killed = append(k.killed, connID)
	k.mu.Unlock()
	return nil
}

func (k *spyDumpKiller) list() []uint32 {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]uint32, len(k.killed))
	copy(out, k.killed)
	return out
}

func TestStartTask_ForegroundDumpCleanupDoesNotKillNewOwnersHeldDump(t *testing.T) {
	baseStore := &blockingStopCommitStore{tasks: map[string]Task{}}
	store := &foregroundDumpCleanupStore{blockingStopCommitStore: baseStore}
	leases := NewMemoryLease()
	killer := &spyDumpKiller{}
	sched := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("worker-a"),
		WithClusterLease(40*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond),
	)
	sched.dumpKiller = killer.KillDumpThread
	sched.SetRunner(runnerFunc(func(ctx context.Context, _ Task) error {
		<-ctx.Done()
		return nil
	}))

	task, err := sched.CreateTask("fg-dump-race", "fg-dump-race")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := sched.ConfigureSource(task.ID, SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"}); err != nil {
		t.Fatalf("ConfigureSource: %v", err)
	}

	// Pause worker-a right after Acquire(epoch=1) when it reads GetTask for
	// pending dump cleanup; expire its lease, let worker-b acquire epoch 2 and
	// publish its live held dump connection 202.
	var injected sync.Once
	store.onGetTask = func(id string) {
		if id != task.ID {
			return
		}
		if held, _ := leases.Verify(context.Background(), task.ID, "worker-a", 1); !held {
			return
		}
		injected.Do(func() {
			time.Sleep(60 * time.Millisecond)
			ep, ok, err := leases.Acquire(context.Background(), task.ID, "worker-b", 2*time.Second)
			if err != nil || !ok || ep != 2 {
				t.Errorf("worker-b takeover failed: ep=%d ok=%v err=%v", ep, ok, err)
				return
			}
			baseStore.mu.Lock()
			row := baseStore.tasks[task.ID]
			row.PendingDumpCleanup = &DumpCleanup{
				ConnectionID: 202,
				Host:         "127.0.0.1",
				Port:         3306,
				Held:         true,
				Epoch:        2,
			}
			baseStore.tasks[task.ID] = row
			baseStore.mu.Unlock()
		})
	}

	err = sched.StartTask(task.ID)
	if !errors.Is(err, ErrLeaseNotAcquired) {
		t.Fatalf("expected stale worker-a to fail with ErrLeaseNotAcquired, got %v", err)
	}
	if killed := killer.list(); len(killed) != 0 {
		t.Fatalf("stale worker-a must not KILL worker-b's live dump connection, killed=%v", killed)
	}
}

func TestStartTask_ForegroundDumpCleanupAllowsCrossWorkerTakeoverFromOlderEpoch(t *testing.T) {
	baseStore := &blockingStopCommitStore{tasks: map[string]Task{}}
	store := &foregroundDumpCleanupStore{blockingStopCommitStore: baseStore}
	leases := NewMemoryLease()
	killer := &spyDumpKiller{}

	// Seed an expired epoch-1 lease and task row owned by dead worker-a with a
	// held dump marker from epoch 1 (exact cross-worker takeover scenario).
	task := Task{
		ID:            "1",
		Name:          "takeover-older-epoch",
		ClusterKey:    "takeover-older-epoch",
		State:         StateRunning,
		DesiredRun:    TaskDesiredRun,
		OwnerWorkerID: "worker-a",
		Epoch:         1,
		Source:        SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl"},
		PendingDumpCleanup: &DumpCleanup{
			ConnectionID: 101,
			Host:         "127.0.0.1",
			Port:         3306,
			Held:         true,
			Epoch:        1,
		},
	}
	baseStore.tasks[task.ID] = task
	leases.mu.Lock()
	leases.rows[task.ID] = memoryLeaseRow{
		owner:  "worker-a",
		epoch:  1,
		expire: time.Now().Add(-time.Second),
	}
	leases.mu.Unlock()

	sched := NewScheduler(
		WithStore(store),
		WithClusterLeaseManager(leases),
		WithClusterWorkerID("worker-b"),
		WithClusterLease(2*time.Second, 50*time.Millisecond, 500*time.Millisecond),
	)
	started := make(chan int64, 1)
	sched.SetRunner(runnerFunc(func(ctx context.Context, runTask Task) error {
		started <- runTask.Epoch
		<-ctx.Done()
		return nil
	}))
	sched.dumpKiller = killer.KillDumpThread
	if err := sched.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if err := sched.startTask(task.ID, taskStart{acquireLease: true}); err != nil {
		t.Fatalf("cross-worker takeover from older epoch 1 failed: %v", err)
	}
	select {
	case ep := <-started:
		if ep != 2 {
			t.Fatalf("expected takeover run at epoch 2, got %d", ep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("takeover run did not start")
	}
	killed := killer.list()
	if len(killed) != 1 || killed[0] != 101 {
		t.Fatalf("expected worker-b to KILL dead worker-a's epoch-1 dump 101, got %v", killed)
	}
	if err := sched.StopTask(task.ID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	if !sched.WaitRuns(2 * time.Second) {
		t.Fatal("takeover run did not stop cleanly")
	}
}
