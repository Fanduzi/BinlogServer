package tasks

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/healthstore"
)

type countingProbeStore struct {
	p254Store
	probes atomic.Int64
}

func (s *countingProbeStore) ProbeSealFacts(ctx context.Context) (int, bool, error) {
	s.probes.Add(1)
	return s.p254Store.ProbeSealFacts(ctx)
}

// TestEvaluator_ProbeSealFactsCachesHealthyButNeverCachesAbsent verifies that
// healthy schema probes are cached process-wide for sealFactsProbeCacheTTL
// while absent-column states are never cached so online migrations heal at once.
func TestEvaluator_ProbeSealFactsCachesHealthyButNeverCachesAbsent(t *testing.T) {
	data := t.TempDir()
	st := &countingProbeStore{p254Store: p254Store{ver: 11, absent: false}}
	s := NewScheduler(WithDataDir(data), WithStore(st))
	task, err := s.CreateTaskFromSpec("mysql", "k", &SourceConfig{Host: "127.0.0.1", Port: 3306, User: "u", Password: "p", Flavor: "mysql"},
		&StartConfig{Mode: StartModeLatest}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(data, task.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	clock := &p252Clock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	store := healthstore.NewFileStore(filepath.Join(t.TempDir(), "h.json"))
	e := NewEvaluator(s, EvaluatorConfig{
		Store:    store,
		NodeID:   evalNode,
		Instance: "i1",
		Sweep:    time.Minute,
		Debounce: time.Millisecond,
		Now:      clock.Now,
	})

	for i := 0; i < 4; i++ {
		if _, err := e.EvaluateNow(context.Background(), task.ID); err != nil {
			t.Fatal(err)
		}
		clock.Add(5 * time.Second)
	}
	if got := st.probes.Load(); got != 1 {
		t.Fatalf("healthy ProbeSealFacts called %d times within 20s, want 1", got)
	}

	// Advance past 30s TTL: next pass probes again.
	clock.Add(sealFactsProbeCacheTTL)
	st.absent = true
	if _, err := e.EvaluateNow(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	if got := st.probes.Load(); got != 2 {
		t.Fatalf("after TTL ProbeSealFacts calls = %d, want 2", got)
	}

	// Absent state must NOT be cached: next immediate pass sees healing.
	st.absent = false
	if _, err := e.EvaluateNow(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	if got := st.probes.Load(); got != 3 {
		t.Fatalf("absent ProbeSealFacts should not cache: calls = %d, want 3", got)
	}
}

type headCapableLister struct {
	fakeLister
	headCalls atomic.Int64
}

func (l *headCapableLister) HeadObject(_ context.Context, key string) (int64, error) {
	l.headCalls.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	sz, ok := l.objs[key]
	if !ok {
		return 0, os.ErrNotExist
	}
	return sz, nil
}

func (l *headCapableLister) OpenObject(context.Context, string) (io.ReadCloser, int64, error) {
	return nil, 0, os.ErrNotExist
}

// TestEvaluator_IncrementalHeadRefreshAvoidsFullRelist proves that newly
// uploaded segments after objectRelistMin are verified via targeted HEAD calls
// instead of triggering a full ListObjects relist storm on every 30s tick.
func TestEvaluator_IncrementalHeadRefreshAvoidsFullRelist(t *testing.T) {
	lister := &headCapableLister{fakeLister: fakeLister{objs: map[string]int64{}}}
	f := sizedDirWith(t, WithFileUploader(lister))
	clock := &p252Clock{t: time.Now()}
	store := healthstore.NewFileStore(filepath.Join(t.TempDir(), "h"))
	p := &p252Fixture{lfFixture: f, lister: &lister.fakeLister, clock: clock, store: store}

	k1 := p.uploaded("mysql-bin.000001")
	lister.objs[k1] = p.catalog.rows[catalogKey("mysql-bin.000001", 0)].SizeBytes

	e := p.eval(t, EvaluatorConfig{ObjectListInterval: time.Hour})
	p.passes(t, e, 1)
	if lister.calls != 1 {
		t.Fatalf("initial ListObjects calls = %d, want 1", lister.calls)
	}

	// Upload a second segment and advance past objectRelistMin (but well within 1h interval).
	k2 := p.uploaded("mysql-bin.000002")
	lister.mu.Lock()
	lister.objs[k2] = p.catalog.rows[catalogKey("mysql-bin.000002", 0)].SizeBytes
	lister.mu.Unlock()
	clock.Add(objectRelistMin + time.Second)

	p.passes(t, e, 1)
	if lister.calls != 1 {
		t.Fatalf("ListObjects relisted full prefix (%d calls), expected incremental HEAD", lister.calls)
	}
	if lister.headCalls.Load() != 1 {
		t.Fatalf("HeadObject calls = %d, want 1", lister.headCalls.Load())
	}
}

// TestListTaskBinlogFilesOnDisk_AcceptsConsistentSnapshotUnderContinuousTipGrowth
// proves that continuous creation of brand-new tip segments between ReadDir calls
// no longer livelocks listTaskBinlogFilesOnDisk for 50 rounds into errSegmentVanished.
func TestListTaskBinlogFilesOnDisk_AcceptsConsistentSnapshotUnderContinuousTipGrowth(t *testing.T) {
	s, taskID, _ := newSealRaceTask(t)
	var seq atomic.Int32
	seq.Store(2)
	diskListAfterReadDir = func(d string) {
		n := seq.Add(1)
		name := fmt.Sprintf("mysql-bin.%06d.open.e1", n)
		_ = os.WriteFile(filepath.Join(d, name), []byte("new-tip"), 0o644)
	}
	t.Cleanup(func() { diskListAfterReadDir = nil })

	files, err := listTaskBinlogFilesOnDisk(s.dataDir, taskID, segmentInventoryLimit)
	if err != nil {
		t.Fatalf("continuous tip growth failed listing: %v", err)
	}
	if len(files) < 2 {
		t.Fatalf("expected existing segments in snapshot, got %d", len(files))
	}
	if rounds := seq.Load() - 2; rounds > 10 {
		t.Fatalf("expected bounded retries (<=10), ran %d rounds", rounds)
	}
}
