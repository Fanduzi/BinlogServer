package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type clusterCoverStore struct {
	*fakeStore
	mu          sync.Mutex
	heartbeats  []WorkerHeartbeat
	chainOwners map[string]string
}

func newClusterCoverStore() *clusterCoverStore {
	return &clusterCoverStore{
		fakeStore:   newFakeStore(),
		chainOwners: map[string]string{},
	}
}

func (s *clusterCoverStore) ListWorkerHeartbeats(_ context.Context, _ int) ([]WorkerHeartbeat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]WorkerHeartbeat(nil), s.heartbeats...), nil
}

func (s *clusterCoverStore) ChainOwner(_ context.Context, taskID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chainOwners[taskID], nil
}

func (s *clusterCoverStore) setHeartbeat(hb WorkerHeartbeat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.heartbeats {
		if s.heartbeats[i].WorkerID == hb.WorkerID {
			s.heartbeats[i] = hb
			return
		}
	}
	s.heartbeats = append(s.heartbeats, hb)
}

func (s *clusterCoverStore) setChainOwner(taskID, owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chainOwners[taskID] = owner
}

type clusterMemObjects struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newClusterMemObjects() *clusterMemObjects {
	return &clusterMemObjects{data: map[string][]byte{}}
}

func (o *clusterMemObjects) UploadFile(_ context.Context, _, _, _ string) error { return nil }

func (o *clusterMemObjects) HeadObject(_ context.Context, key string) (int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.data[key]
	if !ok {
		return 0, os.ErrNotExist
	}
	return int64(len(b)), nil
}

func (o *clusterMemObjects) OpenObject(_ context.Context, key string) (io.ReadCloser, int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.data[key]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	cp := append([]byte(nil), b...)
	return io.NopCloser(bytes.NewReader(cp)), int64(len(cp)), nil
}

func (o *clusterMemObjects) put(key string, raw []byte) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := append([]byte(nil), raw...)
	o.data[key] = cp
	sum := sha256.Sum256(cp)
	return hex.EncodeToString(sum[:])
}

func (o *clusterMemObjects) remove(key string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.data, key)
}

func coverageGTIDFileWithSeqStart(t *testing.T, startSeq uint64, stamps ...time.Time) []byte {
	t.Helper()
	var out []byte
	out = append(out, 0xfe, 'b', 'i', 'n')
	sid := []byte{0x3e, 0x11, 0xfa, 0x47, 0x71, 0xca, 0x11, 0xe1, 0x9e, 0x33, 0xc8, 0x0a, 0xa9, 0x42, 0x95, 0x62}
	for i, when := range stamps {
		payload := make([]byte, 1+16+8)
		copy(payload[1:], sid)
		seq := startSeq + uint64(i)
		payload[1+16] = byte(seq)
		payload[1+17] = byte(seq >> 8)
		size := 19 + len(payload)
		hdr := make([]byte, 19)
		unix := uint32(when.Unix())
		hdr[0] = byte(unix)
		hdr[1] = byte(unix >> 8)
		hdr[2] = byte(unix >> 16)
		hdr[3] = byte(unix >> 24)
		hdr[4] = 33
		hdr[9] = byte(size)
		hdr[10] = byte(size >> 8)
		out = append(out, hdr...)
		out = append(out, payload...)
	}
	return out
}

func TestClusterCoverage_SharedStorageFullFidelity(t *testing.T) {
	sharedDir := t.TempDir()
	store := newClusterCoverStore()
	files := newFakeFileStore()

	// Control-plane replica that never created the task locally in memory.
	cp := NewScheduler(
		WithDataDir(sharedDir),
		WithStore(store),
		WithFileStore(files),
		WithClusterMode(),
		WithStorageMode("shared"),
	)

	task := Task{
		ID: "7", Name: "shared-task", ClusterKey: "shared-key",
		State: StateRunning, DesiredRun: TaskDesiredRun, OwnerWorkerID: "worker-a", Epoch: 2,
		Source: SourceConfig{Host: "10.0.0.10", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(sharedDir, task.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	seg1 := coverageGTIDFileWithSeqStart(t, 1, t0, t0.Add(10*time.Second))
	seg2 := coverageGTIDFileWithSeqStart(t, 3, t0.Add(20*time.Second), t0.Add(30*time.Second))
	p1 := filepath.Join(taskDir, "mysql-bin.000001")
	p2 := filepath.Join(taskDir, "mysql-bin.000002.open.e2")
	if err := os.WriteFile(p1, seg1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, seg2, 0o644); err != nil {
		t.Fatal(err)
	}
	files.files[task.ID] = []BinlogFile{
		{TaskID: task.ID, FileName: "mysql-bin.000001", FilePath: p1, State: "SEALED", SizeBytes: int64(len(seg1))},
		{TaskID: task.ID, FileName: "mysql-bin.000002", FilePath: p2, Epoch: 2, State: "OPEN", SizeBytes: int64(len(seg2))},
	}

	at := t0.Add(20 * time.Second)
	cov, err := cp.Coverage(task.ID, CoverageQuery{At: &at})
	if err != nil {
		t.Fatal(err)
	}
	if !cov.Covered || len(cov.Segments) != 2 || cov.StopAt == nil || cov.StopAt.Segment != "mysql-bin.000002.open.e2" {
		t.Fatalf("shared cluster coverage %+v", cov)
	}
	if cov.Segments[0].LocalPath != p1 || cov.Segments[1].LocalPath != p2 {
		t.Fatalf("expected shared local paths, got %+v", cov.Segments)
	}

	// CoverageBySource must find the task from authoritative store even when cp.tasks was empty on a fresh control plane.
	cp2 := NewScheduler(
		WithDataDir(sharedDir),
		WithStore(store),
		WithFileStore(files),
		WithClusterMode(),
		WithStorageMode("shared"),
	)
	srcCov, err := cp2.CoverageBySource("10.0.0.10", 3306, CoverageQuery{GTID: "3e11fa47-71ca-11e1-9e33-c80aa9429562:3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(srcCov.Tasks) != 1 || srcCov.Tasks[0].TaskID != task.ID || !srcCov.Tasks[0].Coverage.Covered {
		t.Fatalf("shared source coverage %+v", srcCov)
	}

	plan, err := cp2.RestorePlan(task.ID, CoverageQuery{Latest: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Coverage.Covered || len(plan.WindowBreaks()) != 0 {
		t.Fatalf("expected clean shared restore plan, got %+v", plan)
	}
	for _, pre := range plan.Prechecks {
		if pre.ID == "local_tail" {
			t.Fatalf("shared readable chain must not emit local_tail warning: %+v", plan.Prechecks)
		}
	}
}

func (p RestorePlan) WindowBreaks() []string {
	out := make([]string, 0, len(p.Coverage.Window.Breaks))
	for _, b := range p.Coverage.Window.Breaks {
		out = append(out, b.Reason)
	}
	return out
}

func TestClusterCoverage_PerNodeUploadedAndUnreachableLocalTail(t *testing.T) {
	cpDir := t.TempDir()
	workerDir := t.TempDir()
	store := newClusterCoverStore()
	files := newFakeFileStore()
	objs := newClusterMemObjects()

	cp := NewScheduler(
		WithDataDir(cpDir),
		WithStore(store),
		WithFileStore(files),
		WithFileUploader(objs),
		WithClusterMode(),
		WithStorageMode("per_node"),
	)

	task := Task{
		ID: "12", Name: "per-node-task", ClusterKey: "per-node-key",
		State: StateRunning, DesiredRun: TaskDesiredRun, OwnerWorkerID: "worker-a", Epoch: 4,
		Source: SourceConfig{Host: "10.0.0.12", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	store.setChainOwner(task.ID, "worker-a")
	store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-a", Status: "ONLINE", LastSeenAt: time.Now().UTC()})

	t0 := time.Date(2025, 2, 1, 8, 0, 0, 0, time.UTC)
	seg1 := coverageGTIDFileWithSeqStart(t, 1, t0, t0.Add(10*time.Second))
	seg2 := coverageGTIDFileWithSeqStart(t, 3, t0.Add(20*time.Second), t0.Add(30*time.Second))
	seg3 := coverageGTIDFileWithSeqStart(t, 5, t0.Add(40*time.Second), t0.Add(50*time.Second))

	// Write seg3 only on worker-a's disk (NOT under cpDir and NOT uploaded to S3).
	wTaskDir := filepath.Join(workerDir, task.ID)
	if err := os.MkdirAll(wTaskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wSeg3Path := filepath.Join(wTaskDir, "mysql-bin.000003.open.e4")
	if err := os.WriteFile(wSeg3Path, seg3, 0o644); err != nil {
		t.Fatal(err)
	}

	sha1 := objs.put("binlog/12/mysql-bin.000001", seg1)
	sha2 := objs.put("binlog/12/mysql-bin.000002", seg2)
	files.files[task.ID] = []BinlogFile{
		{
			TaskID: task.ID, FileName: "mysql-bin.000001", FilePath: filepath.Join(wTaskDir, "mysql-bin.000001"),
			State: "SEALED", SizeBytes: int64(len(seg1)), SHA256: sha1,
			UploadState: "UPLOADED", Checksum: ChecksumMatch, ObjectKey: "binlog/12/mysql-bin.000001",
		},
		{
			TaskID: task.ID, FileName: "mysql-bin.000002", FilePath: filepath.Join(wTaskDir, "mysql-bin.000002"),
			State: "SEALED", SizeBytes: int64(len(seg2)), SHA256: sha2,
			UploadState: "UPLOADED", Checksum: ChecksumMatch, ObjectKey: "binlog/12/mysql-bin.000002",
		},
		{
			TaskID: task.ID, FileName: "mysql-bin.000003", FilePath: wSeg3Path,
			Epoch: 4, State: "OPEN", SizeBytes: int64(len(seg3)), UploadState: "LOCAL_ONLY",
		},
	}

	// 1) Online worker-a: uploaded segments are readable via S3, local tail is truthfully surfaced as a break.
	atSeg2 := t0.Add(20 * time.Second)
	covOnline, err := cp.Coverage(task.ID, CoverageQuery{At: &atSeg2})
	if err != nil {
		t.Fatal(err)
	}
	if !covOnline.Covered || len(covOnline.Segments) != 2 || covOnline.StopAt.Segment != "mysql-bin.000002" {
		t.Fatalf("expected durable prefix covered, got %+v", covOnline)
	}
	if covOnline.Segments[0].LocalPath != "" || covOnline.Segments[1].LocalPath != "" {
		t.Fatalf("control-plane must not claim remote worker file_path as LocalPath: %+v", covOnline.Segments)
	}
	if len(covOnline.Window.Breaks) != 1 || !strings.Contains(covOnline.Window.Breaks[0].Reason, "local-only on worker worker-a") {
		t.Fatalf("expected online worker tail break, got %+v", covOnline.Window.Breaks)
	}

	// 2) worker-a goes OFFLINE / unreachable.
	store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-a", Status: "OFFLINE", LastSeenAt: time.Now().UTC().Add(-time.Minute)})

	covAfter := t0.Add(45 * time.Second)
	uncov, err := cp.Coverage(task.ID, CoverageQuery{At: &covAfter})
	if err != nil {
		t.Fatal(err)
	}
	if uncov.Covered || !strings.Contains(uncov.Reason, "unreachable worker worker-a") {
		t.Fatalf("expected unreachable worker break for point inside unuploaded tail, got %+v", uncov)
	}

	plan, err := cp.RestorePlan(task.ID, CoverageQuery{Latest: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Coverage.Covered || plan.Coverage.StopAt == nil || plan.Coverage.StopAt.Segment != "mysql-bin.000002" {
		t.Fatalf("latest plan should stop truthfully at durable segment 000002, got %+v", plan.Coverage)
	}
	foundChecksum, foundTail, foundDownload := "", "", false
	for _, pre := range plan.Prechecks {
		if pre.ID == "checksum" {
			foundChecksum = pre.Result
		}
		if pre.ID == "local_tail" {
			foundTail = pre.Result + ":" + pre.Description
		}
	}
	for _, st := range plan.Steps {
		if st.Kind == "download" && len(st.Files) == 2 {
			foundDownload = true
		}
	}
	if foundChecksum != "green" || !foundDownload {
		t.Fatalf("expected green checksum and download step for S3 objects: prechecks=%+v steps=%+v", plan.Prechecks, plan.Steps)
	}
	if !strings.HasPrefix(foundTail, "yellow:") || !strings.Contains(foundTail, "unreachable worker worker-a") {
		t.Fatalf("expected yellow local_tail precheck naming unreachable worker-a, got %q", foundTail)
	}

	// 3) Middle gap: seg 2 becomes unuploaded local-only on unreachable worker-a, seg 3 is uploaded.
	sha3 := objs.put("binlog/12/mysql-bin.000003", seg3)
	files.files[task.ID] = []BinlogFile{
		files.files[task.ID][0],
		{
			TaskID: task.ID, FileName: "mysql-bin.000002", FilePath: filepath.Join(wTaskDir, "mysql-bin.000002"),
			State: "SEALED", SizeBytes: int64(len(seg2)), UploadState: "LOCAL_ONLY",
		},
		{
			TaskID: task.ID, FileName: "mysql-bin.000003", FilePath: filepath.Join(wTaskDir, "mysql-bin.000003"),
			State: "SEALED", SizeBytes: int64(len(seg3)), SHA256: sha3,
			UploadState: "UPLOADED", Checksum: ChecksumMatch, ObjectKey: "binlog/12/mysql-bin.000003",
		},
	}
	atSeg3 := t0.Add(45 * time.Second)
	gapCov, err := cp.Coverage(task.ID, CoverageQuery{At: &atSeg3})
	if err != nil {
		t.Fatal(err)
	}
	if gapCov.Covered || !strings.Contains(gapCov.Reason, "falls on break:") {
		t.Fatalf("middle unreadable segment must cut later coverage, got %+v", gapCov)
	}
	atSeg1 := t0.Add(5 * time.Second)
	beforeGap, err := cp.Coverage(task.ID, CoverageQuery{At: &atSeg1})
	if err != nil || !beforeGap.Covered || len(beforeGap.Segments) != 1 {
		t.Fatalf("prefix before middle gap should still cover: %+v err=%v", beforeGap, err)
	}
}

func TestClusterCoverage_PerNodeNoS3ReportsBreakNotEmptyChain(t *testing.T) {
	cpDir := t.TempDir()
	store := newClusterCoverStore()
	files := newFakeFileStore()

	cp := NewScheduler(
		WithDataDir(cpDir),
		WithStore(store),
		WithFileStore(files),
		WithClusterMode(),
		WithStorageMode("per_node"),
	)
	task := Task{
		ID: "15", Name: "local-only", ClusterKey: "local-only-key",
		State: StateStopped, DesiredRun: TaskDesiredStop,
		Source: SourceConfig{Host: "10.0.0.15", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
	}
	if err := store.UpsertTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	store.setChainOwner(task.ID, "worker-z")
	store.setHeartbeat(WorkerHeartbeat{WorkerID: "worker-z", Status: "OFFLINE", LastSeenAt: time.Now().UTC().Add(-time.Minute)})
	files.files[task.ID] = []BinlogFile{
		{TaskID: task.ID, FileName: "mysql-bin.000001", FilePath: "/remote/worker-z/15/mysql-bin.000001", State: "SEALED", UploadState: "LOCAL_ONLY"},
	}

	at := time.Date(2025, 2, 1, 8, 0, 0, 0, time.UTC)
	cov, err := cp.Coverage(task.ID, CoverageQuery{At: &at})
	if err != nil {
		t.Fatal(err)
	}
	if cov.Covered || cov.Reason == "empty chain" || !strings.Contains(cov.Reason, "unreachable worker worker-z") {
		t.Fatalf("expected unreachable worker break instead of empty chain, got %+v", cov)
	}
	plan, err := cp.RestorePlan(task.ID, CoverageQuery{Latest: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Coverage.Covered || !strings.Contains(plan.Coverage.Reason, "unreachable worker worker-z") {
		t.Fatalf("expected uncovered plan naming unreachable worker-z, got %+v", plan.Coverage)
	}
}
