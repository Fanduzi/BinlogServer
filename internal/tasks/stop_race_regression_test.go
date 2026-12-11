package tasks

import (
	"context"
	"sync"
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
