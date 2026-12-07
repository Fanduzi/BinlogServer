package tasks

import (
	"context"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
)

func TestGTIDBacklogTransactions(t *testing.T) {
	const (
		uA   = "edd5a29b-f089-11f1-b28e-aa5da959b20d"
		uB   = "edd51b6d-f089-11f1-9bc6-8ebe08c42f71"
		uOld = "11111111-1111-1111-1111-111111111111"
	)

	cases := []struct {
		name   string
		source string
		ck     string
		want   int64
		wantOK bool
	}{
		{
			name:   "single uuid lagging checkpoint",
			source: uA + ":1-150000",
			ck:     uA + ":1-120000",
			want:   30000,
			wantOK: true,
		},
		{
			name:   "mutual replication sums backlog across both uuids",
			source: uA + ":1-5297677,\n" + uB + ":1-4290272",
			ck:     uA + ":1-5297677," + uB + ":1-4140401",
			want:   149871,
			wantOK: true,
		},
		{
			name:   "caught up reports zero",
			source: uA + ":1-500," + uB + ":1-300",
			ck:     uA + ":1-500," + uB + ":1-300",
			want:   0,
			wantOK: true,
		},
		{
			name:   "checkpoint ahead of slightly stale source probe clamps to zero",
			source: uA + ":1-500",
			ck:     uA + ":1-525",
			want:   0,
			wantOK: true,
		},
		{
			name:   "multi-interval set uses maximum seqno",
			source: uA + ":1-100:200-500",
			ck:     uA + ":1-100:200-350",
			want:   150,
			wantOK: true,
		},
		{
			name:   "pre-join foreign uuid in source is not counted as fake backlog",
			source: uA + ":1-1000," + uOld + ":1-9999999",
			ck:     uA + ":1-950",
			want:   50,
			wantOK: true,
		},
		{
			name:   "mysql 8.4 tagged gtid uses per-tag max seqno",
			source: uA + ":1-100:blue:1-80",
			ck:     uA + ":1-100:blue:1-50",
			want:   30,
			wantOK: true,
		},
		{
			name:   "disjoint uuids are not comparable",
			source: uB + ":1-500",
			ck:     uA + ":1-1000",
			want:   0,
			wantOK: false,
		},
		{
			name:   "empty source gtid",
			source: "",
			ck:     uA + ":1-100",
			want:   0,
			wantOK: false,
		},
		{
			name:   "empty checkpoint gtid",
			source: uA + ":1-100",
			ck:     "",
			want:   0,
			wantOK: false,
		},
		{
			name:   "mariadb gtid is ignored cleanly",
			source: "0-1-100",
			ck:     "0-1-90",
			want:   0,
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := GTIDBacklogTransactions(tc.source, tc.ck)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("GTIDBacklogTransactions(%q, %q) = (%d, %v), want (%d, %v)",
					tc.source, tc.ck, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestScheduler_ReportSourceGTIDPreservesProgressAndHonorsStopFence(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	s := NewScheduler()
	task, err := s.CreateTask("cluster-a", "cluster-a-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	eventAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.ReportReplicationProgress(task.ID, eventAt, "mysql-bin.000010", 4096, true)
	s.ReportSourceGTID(task.ID, uA+":1-2000")

	// A later event progress report must not erase the source GTID observation.
	s.ReportReplicationProgress(task.ID, eventAt.Add(time.Second), "mysql-bin.000010", 8192, true)

	got, ok, err := s.GetReplicationProgress(task.ID)
	if err != nil || !ok {
		t.Fatalf("GetReplicationProgress = (%+v, %v, %v), want ok", got, ok, err)
	}
	if got.SourceGTIDSet != uA+":1-2000" {
		t.Fatalf("SourceGTIDSet = %q, want %q", got.SourceGTIDSet, uA+":1-2000")
	}
	if !got.LastEventAt.Equal(eventAt.Add(time.Second)) || got.LastEventPos != 8192 || !got.AtTip {
		t.Fatalf("event progress fields lost: %+v", got)
	}

	// Once the task is stopped, stale source GTID reports must be ignored.
	s.mu.Lock()
	stopped := s.tasks[task.ID]
	stopped.State = StateStopped
	s.tasks[task.ID] = stopped
	s.mu.Unlock()

	s.ReportSourceGTID(task.ID, uA+":1-9999")
	got, _, _ = s.GetReplicationProgress(task.ID)
	if got.SourceGTIDSet != uA+":1-2000" {
		t.Fatalf("stopped task accepted stale SourceGTIDSet = %q", got.SourceGTIDSet)
	}
}

type fakeSourceGTIDFetcher struct {
	mu    sync.Mutex
	byKey map[string]string
	calls []string
}

func (f *fakeSourceGTIDFetcher) FetchSourceGTID(_ context.Context, src SourceConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, src.Host)
	return f.byKey[src.Host], nil
}

type fakeCheckpointLookup struct {
	mu sync.Mutex
	cp map[string]binlog.Checkpoint
}

func (f *fakeCheckpointLookup) LoadCheckpoint(_ context.Context, taskID string) (binlog.Checkpoint, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp, ok := f.cp[taskID]
	return cp, ok, nil
}

func TestScheduler_RunSourceGTIDProbePopulatesControlPlaneAndPrunesRemoved(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	store := newFakeStore()
	// Task created on another node (present in store, absent from local s.tasks)
	// and currently running on a cluster worker.
	runningTask := Task{
		ID:         "10",
		Name:       "mysql-running",
		ClusterKey: "k-running",
		State:      StateRunning,
		Source:     SourceConfig{Host: "src-running", Port: 3306, Flavor: "mysql"},
	}
	stoppedTask := Task{
		ID:         "11",
		Name:       "mysql-stopped",
		ClusterKey: "k-stopped",
		State:      StateStopped,
		Source:     SourceConfig{Host: "src-stopped", Port: 3306, Flavor: "mysql"},
	}
	mariaTask := Task{
		ID:         "12",
		Name:       "mariadb-running",
		ClusterKey: "k-maria",
		State:      StateRunning,
		Source:     SourceConfig{Host: "src-maria", Port: 3306, Flavor: "mariadb"},
	}
	for _, item := range []Task{runningTask, stoppedTask, mariaTask} {
		if err := store.UpsertTask(context.Background(), item); err != nil {
			t.Fatalf("seed store: %v", err)
		}
	}

	ckLookup := &fakeCheckpointLookup{
		cp: map[string]binlog.Checkpoint{
			"10": {File: "mysql-bin.000010", Pos: 4096, GTIDSet: uA + ":1-7325"},
		},
	}
	s := NewScheduler(WithStore(store), WithCheckpointReader(ckLookup))
	fetcher := &fakeSourceGTIDFetcher{
		byKey: map[string]string{
			"src-running": uA + ":1-8000",
			"src-stopped": uA + ":1-9999",
			"src-maria":   "0-1-50",
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunSourceGTIDProbe(ctx, fetcher, 15*time.Millisecond)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		prog, ok, err := s.GetReplicationProgress("10")
		if err == nil && ok && prog.SourceGTIDSet == uA+":1-8000" && prog.SourceGTIDCheckpointSet == uA+":1-7325" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for control-plane probe; got (%+v, %v, %v)", prog, ok, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	fetcher.mu.Lock()
	for _, host := range fetcher.calls {
		if host != "src-running" {
			fetcher.mu.Unlock()
			t.Fatalf("probe queried non-running or mariadb source %q", host)
		}
	}
	fetcher.mu.Unlock()

	// Delete task 10 from store and verify the next probe tick prunes its cached entry.
	if err := store.DeleteTask(context.Background(), "10"); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		_, ok, err := s.GetReplicationProgress("10")
		if err == ErrTaskNotFound && !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected deleted remote task progress to be pruned, got ok=%v err=%v", ok, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	<-done
}
