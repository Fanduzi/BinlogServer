// Package replication provides module-level functionality for replication.
// input: deterministic queue/store/uploader doubles and real Run fixtures
// output: behavioral contract of the metadata-backed run upload queue:
//
//	bounds/fallback/fatal-cancel/fence/legacy/isolation regressions
//
// pos: run-scoped queue verification next to the frozen lead fixture
// note: if this file changes, update this header and module README.md.
package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

func TestRunUploadQueue_BoundsAndFallback(t *testing.T) {
	store := newQueueStore()
	secondStored := make(chan struct{})
	var secondOnce sync.Once
	store.onUpsert = func(row tasks.BinlogFile) {
		if row.FileName == "mysql-bin.000002" && row.UploadState == "UPLOADED" {
			secondOnce.Do(func() { close(secondStored) })
		}
	}
	up := newQueueUploader()
	r := &MySQLRunner{dataDir: t.TempDir(), checkpointStore: &fakeRunnerCheckpointStore{}, fileMetaStore: store}
	WithUploader(up, "pfx")(r)
	WithUploadTimeout(5 * time.Second)(r)
	dir := t.TempDir()
	files := []tasks.BinlogFile{
		sealedRow(t, store, dir, "mysql-bin.000001", "task-1"),
		sealedRow(t, store, dir, "mysql-bin.000002", "task-1"),
		sealedRow(t, store, dir, "mysql-bin.000003", "task-1"),
	}
	ctx, finish := r.withRunUploadQueue(context.Background(), "task-1")
	t.Cleanup(func() { _ = finish() })
	if err := r.uploadSealed(ctx, files[0]); err != nil {
		t.Fatalf("first enqueue: %v", err)
	}
	select {
	case <-up.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never started first PUT")
	}
	if err := r.uploadSealed(ctx, files[1]); err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	if err := r.uploadSealed(ctx, files[2]); err != nil {
		t.Fatalf("third enqueue must return without waiting: %v", err)
	}
	for _, f := range files {
		if st := store.state(f.FileName); st != "UPLOAD_FAILED" {
			t.Fatalf("row %s lost pending intent: %s", f.FileName, st)
		}
	}
	close(up.release)
	// Wait for both owned jobs to persist before finish, so teardown cannot
	// race the queued second upload away.
	select {
	case <-secondStored:
	case <-time.After(2 * time.Second):
		t.Fatal("queued second not uploaded")
	}
	if err := finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if st := store.state("mysql-bin.000001"); st != "UPLOADED" {
		t.Fatalf("first not uploaded by queue: %s", st)
	}
	if st := store.state("mysql-bin.000002"); st != "UPLOADED" {
		t.Fatalf("queued second not uploaded: %s", st)
	}
	if st := store.state("mysql-bin.000003"); st != "UPLOAD_FAILED" {
		t.Fatalf("third unexpected state: %s", st)
	}
	// The deferred third belongs to the existing scheduler retry now.
	s := tasks.NewScheduler(tasks.WithFileStore(store), tasks.WithFileUploader(up))
	task, err := s.CreateTask("cluster-a", "cluster-a-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// Before retry: exactly the two owned PUTs ran, third still pending.
	up.mu.Lock()
	if len(up.uploaded) != 2 || up.calls != 2 {
		up.mu.Unlock()
		t.Fatalf("expected exactly 2 owned PUTs before retry, calls=%d map=%d",
			up.calls, len(up.uploaded))
	}
	b1 := append([]byte(nil), up.uploaded["pfx/cluster-a/uuid/mysql-bin.000001"]...)
	b2 := append([]byte(nil), up.uploaded["pfx/cluster-a/uuid/mysql-bin.000002"]...)
	up.mu.Unlock()
	if st := store.state("mysql-bin.000003"); st != "UPLOAD_FAILED" {
		t.Fatalf("third must stay pending before retry, got %s", st)
	}
	l1, err := os.ReadFile(filepath.Join(dir, "mysql-bin.000001"))
	if err != nil || string(l1) != string(b1) {
		t.Fatalf("first backend bytes differ from local sealed file")
	}
	l2, err := os.ReadFile(filepath.Join(dir, "mysql-bin.000002"))
	if err != nil || string(l2) != string(b2) {
		t.Fatalf("second backend bytes differ from local sealed file")
	}
	store.mu.Lock()
	rekeyed := map[string]tasks.BinlogFile{}
	for _, row := range store.rows {
		row.TaskID = task.ID
		rekeyed[queueRowKey(row)] = row
	}
	store.rows = rekeyed
	store.mu.Unlock()
	if stats, err := s.RetryFailedUploads(task.ID, 10); err != nil || stats.Succeeded != 1 {
		t.Fatalf("RetryFailedUploads: stats=%+v err=%v", stats, err)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if _, ok := up.uploaded["pfx/cluster-a/uuid/mysql-bin.000003"]; !ok {
		t.Fatal("scheduler retry did not PUT the deferred third file")
	}
	if up.calls != 3 || len(up.uploaded) != 3 {
		t.Fatalf("expected exactly 3 PUTs total, calls=%d map=%d",
			up.calls, len(up.uploaded))
	}
	l3, err := os.ReadFile(filepath.Join(dir, "mysql-bin.000003"))
	if err != nil || string(l3) != string(up.uploaded["pfx/cluster-a/uuid/mysql-bin.000003"]) {
		t.Fatal("third backend bytes differ from local sealed file")
	}
	if st := store.state("mysql-bin.000003"); st != "UPLOADED" {
		t.Fatalf("third still pending after retry: %s", st)
	}
	for _, row := range files {
		data, err := os.ReadFile(row.FilePath)
		if err != nil || !bytes.Equal(data, up.uploaded[row.ObjectKey]) {
			t.Fatalf("local bytes not retained for %s: %v", row.FileName, err)
		}
	}
}

// TestRunUploadQueue_MetadataErrorStopsRun: the writer rejects only UPLOADED
// with a typed sentinel; Run must return that exact error, never nil or a
// bare cancellation.
func TestRunUploadQueue_MetadataErrorStopsRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"write_error", errors.New("lease revoked")},
		{"store_deadline", context.DeadlineExceeded},
		{"store_cancelled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testUploadMetadataErrorStopsRun(t, tc.cause)
		})
	}
}

func testUploadMetadataErrorStopsRun(t *testing.T, cause error) {
	t.Helper()
	sentinel := tasks.NewMetadataStoreError("upsert binlog file", cause)
	inner := newQueueStore()
	store := &rejectingStore{queueStore: inner, sentinel: sentinel}
	up := &successUploader{uploaded: map[string][]byte{}}
	dir := t.TempDir()
	const oldName, nextName = "mysql-bin.000001", "mysql-bin.000002"
	const commitPos = uint32(4 + 19 + 8)
	payload := make([]byte, 8)
	for i := range payload {
		payload[i] = byte(i)
	}
	oldCommit := stallRawEvent(goreplication.XID_EVENT, commitPos, payload)
	oldCommit.Event = &goreplication.XIDEvent{XID: 1}
	rotateBody := make([]byte, 8+len(nextName))
	binary.LittleEndian.PutUint64(rotateBody, 4)
	copy(rotateBody[8:], nextName)
	rotate := stallRawEvent(goreplication.ROTATE_EVENT, commitPos+uint32(19+len(rotateBody)), rotateBody)
	rotate.Event = &goreplication.RotateEvent{Position: 4, NextLogName: []byte(nextName)}
	stream := &fakeStreamer{results: []streamResult{
		{event: oldCommit}, {event: rotate},
	}}
	stream.onCall = func(call int) {
		if call >= 3 {
			stream.blockUntilCtx = true
		}
	}
	runner := &MySQLRunner{
		dataDir:         dir,
		checkpointStore: &fakeRunnerCheckpointStore{},
		fileMetaStore:   store,
		fetcher:         &fakeSourceMetaFetcher{serverUUID: phaseUUID},
		newSyncer: func(goreplication.BinlogSyncerConfig) binlogSyncer {
			return &fakeSyncer{streamer: stream}
		},
		writerOpener: func(task tasks.Task, name string, pos uint32) (io.Closer, *binlog.Writer, string, error) {
			taskDir := filepath.Join(dir, task.ID)
			if err := os.MkdirAll(taskDir, 0o700); err != nil {
				return nil, nil, "", err
			}
			path := filepath.Join(taskDir, openFileName(name, task.Epoch))
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			if err != nil {
				return nil, nil, "", err
			}
			if _, err := f.Write(binlogMagic); err != nil {
				_ = f.Close()
				return nil, nil, "", err
			}
			return f, binlog.NewWriter(f, binlog.Checkpoint{File: name, Pos: pos}), path, nil
		},
	}
	WithUploader(up, "pfx")(runner)
	WithUploadTimeout(5 * time.Second)(runner)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	joined := false
	defer func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("metadata-error run did not join during cleanup")
			}
		}
	}()
	go func() {
		done <- runner.Run(ctx, newRunnerTask(tasks.StartConfig{
			Mode: tasks.StartModeFilePos, File: oldName, Pos: 4}))
	}()
	// The worker's fatal metadata error must stop the RUN itself: await the
	// spontaneous error WITHOUT cancelling the parent. Cancellation is only
	// the deferred cleanup. A Run that merely keeps consuming after the
	// fatal is the exact defect under test.
	select {
	case err := <-done:
		joined = true
		if !errors.Is(err, sentinel) {
			t.Fatalf("Run must return the exact metadata error, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop on the worker fatal error")
	}
	if st := inner.state(oldName); st != "UPLOAD_FAILED" {
		t.Fatalf("pending row must remain, got %q", st)
	}
}

// TestRunUploadQueue_CancelJoins: a context-respecting uploader held mid-PUT
// exits on parent cancel; the owned worker is joined before Run returns and
// the queued file stays pending — never started after cancel.
func TestRunUploadQueue_CancelJoins(t *testing.T) {
	store := newQueueStore()
	up := &barrierUploader{
		started:    make(chan struct{}),
		cancelSeen: make(chan struct{}),
		exitGate:   make(chan struct{}),
		exited:     make(chan struct{}),
		uploaded:   map[string][]byte{},
	}
	dir := t.TempDir()
	const oldName, nextName, thirdName = "mysql-bin.000001", "mysql-bin.000002", "mysql-bin.000003"
	const commitPos = uint32(4 + 19 + 8)
	payload := make([]byte, 8)
	oldCommit := stallRawEvent(goreplication.XID_EVENT, commitPos, payload)
	oldCommit.Event = &goreplication.XIDEvent{XID: 1}
	rotateBody := make([]byte, 8+len(nextName))
	binary.LittleEndian.PutUint64(rotateBody, 4)
	copy(rotateBody[8:], nextName)
	rotate := stallRawEvent(goreplication.ROTATE_EVENT, commitPos+uint32(19+len(rotateBody)), rotateBody)
	rotate.Event = &goreplication.RotateEvent{Position: 4, NextLogName: []byte(nextName)}
	postCommit := stallRawEvent(goreplication.XID_EVENT, commitPos, payload)
	postCommit.Event = &goreplication.XIDEvent{XID: 2}
	secondBody := make([]byte, 8+len(thirdName))
	binary.LittleEndian.PutUint64(secondBody, 4)
	copy(secondBody[8:], thirdName)
	secondRotate := stallRawEvent(goreplication.ROTATE_EVENT, commitPos+uint32(19+len(secondBody)), secondBody)
	secondRotate.Event = &goreplication.RotateEvent{Position: 4, NextLogName: []byte(thirdName)}
	queued := make(chan struct{})
	stream := &fakeStreamer{results: []streamResult{
		{event: oldCommit}, {event: rotate}, {event: postCommit}, {event: secondRotate},
	}}
	stream.onCall = func(call int) {
		if call == 3 {
			select {
			case <-up.started:
			case <-time.After(2 * time.Second):
			}
		}
		if call == 5 {
			close(queued)
		}
		if call >= 5 {
			stream.blockUntilCtx = true
		}
	}
	runner := &MySQLRunner{
		dataDir:         dir,
		checkpointStore: &fakeRunnerCheckpointStore{},
		fileMetaStore:   store,
		fetcher:         &fakeSourceMetaFetcher{serverUUID: phaseUUID},
		newSyncer: func(goreplication.BinlogSyncerConfig) binlogSyncer {
			return &fakeSyncer{streamer: stream}
		},
		writerOpener: func(task tasks.Task, name string, pos uint32) (io.Closer, *binlog.Writer, string, error) {
			taskDir := filepath.Join(dir, task.ID)
			if err := os.MkdirAll(taskDir, 0o700); err != nil {
				return nil, nil, "", err
			}
			path := filepath.Join(taskDir, openFileName(name, task.Epoch))
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			if err != nil {
				return nil, nil, "", err
			}
			if _, err := f.Write(binlogMagic); err != nil {
				_ = f.Close()
				return nil, nil, "", err
			}
			return f, binlog.NewWriter(f, binlog.Checkpoint{File: name, Pos: pos}), path, nil
		},
	}
	WithUploader(up, "pfx")(runner)
	WithUploadTimeout(5 * time.Second)(runner)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	joined := false
	var exitOnce sync.Once
	releaseExit := func() { exitOnce.Do(func() { close(up.exitGate) }) }
	defer func() {
		cancel()
		releaseExit()
		if !joined {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("cancelled run did not join during cleanup")
			}
		}
	}()
	go func() {
		done <- runner.Run(ctx, newRunnerTask(tasks.StartConfig{
			Mode: tasks.StartModeFilePos, File: oldName, Pos: 4}))
	}()
	select {
	case <-up.started:
	case <-time.After(2 * time.Second):
		t.Fatal("upload never started")
	}
	select {
	case <-queued:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not queue the second sealed file")
	}
	cancel()
	// The uploader observes its context cancel but waits its own exit gate:
	// Run must NOT return before that exit is released (worker joined first).
	select {
	case <-up.cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("uploader never saw cancellation")
	}
	select {
	case err := <-done:
		joined = true
		t.Fatalf("Run returned before the uploader exited: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseExit()
	select {
	case err := <-done:
		joined = true
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not join after uploader exit")
	}
	select {
	case <-up.exited:
	default:
		t.Fatal("Run returned before uploader exit witness")
	}
	// The held PUT never wrote the sealed old file; a queued job was never
	// started after cancel; pending intent stays on disk.
	up.mu.Lock()
	if len(up.uploaded) != 0 || up.calls != 1 {
		up.mu.Unlock()
		t.Fatalf("cancelled upload still wrote backend bytes: %v", up.uploaded)
	}
	up.mu.Unlock()
	if st := store.state(oldName); st != "UPLOAD_FAILED" {
		t.Fatalf("sealed row lost pending intent: %q", st)
	}
	if st := store.state(nextName); st != "UPLOAD_FAILED" {
		t.Fatalf("queued sealed row lost pending intent: %q", st)
	}
	rows, err := store.ListBinlogFiles(context.Background(), "task-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.State == "SEALED" {
			if _, err := os.Stat(row.FilePath); err != nil {
				t.Fatalf("sealed local file not retained: %v", err)
			}
		}
	}
}

// TestRunUploadQueue_FenceOnExecution: first upload held and second queued;
// the epoch is lost before the queued job executes; the worker's own Fresh
// check refuses it — no backend call, original fencing error, lease handoff.
func TestRunUploadQueue_FenceOnExecution(t *testing.T) {
	clock := tasks.NewLeaseClock()
	clock.Confirm("task-1", 7, time.Now(), 30*time.Second)
	inner := newQueueStore()
	store := &fenceStore{queueStore: inner, clock: clock,
		taskID: "task-1", epoch: 7, owner: "w1", seen: make(chan tasks.FenceIdentity, 1)}
	up := newQueueUploader()
	dir := t.TempDir()
	files := []tasks.BinlogFile{
		sealedRow(t, store, dir, "mysql-bin.000001", "task-1"),
		sealedRow(t, store, dir, "mysql-bin.000002", "task-1"),
	}
	r := &MySQLRunner{dataDir: dir, checkpointStore: &fakeRunnerCheckpointStore{}, fileMetaStore: store}
	WithUploader(up, "pfx")(r)
	WithUploadTimeout(5 * time.Second)(r)
	r.writeFence = clock
	ctx := tasks.WithFenceIdentity(context.Background(), tasks.FenceIdentity{
		TaskID: "task-1", Owner: "w1", Epoch: 7})
	ctx, finish := r.withRunUploadQueue(ctx, "task-1")
	defer func() { _ = finish() }()
	if err := r.uploadSealed(ctx, files[0]); err != nil {
		t.Fatalf("first enqueue: %v", err)
	}
	select {
	case <-up.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never started first PUT")
	}
	if err := r.uploadSealed(ctx, files[1]); err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	clock.Lose("task-1", 7)
	close(up.release)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("lost epoch did not cancel its run context")
	}
	err := finish()
	if !errors.Is(err, tasks.ErrWriteFenced) && !errors.Is(err, ErrLeaseEpochMismatch) {
		t.Fatalf("expected fencing error, got %v", err)
	}
	select {
	case id := <-store.seen:
		if id != (tasks.FenceIdentity{TaskID: "task-1", Owner: "w1", Epoch: 7}) {
			t.Fatalf("upload lost its fencing identity: %+v", id)
		}
	default:
		t.Fatal("fenced upload never attempted its result write")
	}
	up.mu.Lock()
	if _, ok := up.uploaded["pfx/cluster-a/uuid/mysql-bin.000002"]; ok {
		up.mu.Unlock()
		t.Fatal("second file reached the backend after epoch loss")
	}
	up.mu.Unlock()
	// The held PUT's bytes may land in the bucket, but the fencing store
	// must refuse the UPLOADED transition for BOTH rows after loss.
	if st := store.state("mysql-bin.000001"); st == "UPLOADED" {
		t.Fatal("first file became UPLOADED after epoch loss")
	}
	if st := store.state("mysql-bin.000002"); st == "UPLOADED" {
		t.Fatal("second file became UPLOADED after epoch loss")
	}
	// finishRun must convert the fencing error into a lease handoff.
	if he := finishRun(err); !tasks.IsLeaseHandoff(he) || !errors.Is(he, tasks.ErrWriteFenced) {
		t.Fatalf("expected lease handoff, got %v", he)
	}
}

// TestRunUploadQueue_LegacyPathsStaySynchronous: no metadata/default uploader
// and metadata/custom sealed handler never promote the async queue.
func TestRunUploadQueue_LegacyPathsStaySynchronous(t *testing.T) {
	// Default uploader WITHOUT metadata: the held PUT must block inline —
	// synchronous contract proves no async queue was promoted.
	held := newQueueUploader()
	r1 := &MySQLRunner{}
	WithUploader(held, "pfx")(r1)
	ctx, finish := r1.withRunUploadQueue(context.Background(), "task-1")
	if _, ok := runUploadQueueFrom(ctx); ok {
		t.Fatal("queue installed without a metadata writer")
	}
	if err := finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "sealed")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	row := tasks.BinlogFile{TaskID: "task-1", FileName: "f1", FilePath: p}
	ret := make(chan error, 1)
	joined := false
	defer func() {
		releaseQueueTestGate(held.release)
		if !joined {
			select {
			case <-ret:
			case <-time.After(2 * time.Second):
				t.Error("inline upload did not join")
			}
		}
	}()
	go func() { ret <- r1.uploadSealed(context.Background(), row) }()
	select {
	case <-held.started:
	case <-time.After(2 * time.Second):
		t.Fatal("inline upload never began")
	}
	select {
	case err := <-ret:
		joined = true
		t.Fatalf("synchronous upload returned before release: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseQueueTestGate(held.release)
	err := <-ret
	joined = true
	if err != nil {
		t.Fatalf("inline upload: %v", err)
	}
	// Metadata + custom sealed handler: still synchronous.
	held2 := newQueueUploader()
	r2 := &MySQLRunner{fileMetaStore: newQueueStore()}
	called := make(chan struct{})
	WithSealedHandler(func(ctx context.Context, _ tasks.BinlogFile) error {
		close(called)
		return held2.UploadFile(ctx, "task-1", p, "key")
	}, "pfx")(r2)
	ctx2, finish2 := r2.withRunUploadQueue(context.Background(), "task-1")
	if _, ok := runUploadQueueFrom(ctx2); ok {
		t.Fatal("queue installed for a custom sealed handler")
	}
	if err := finish2(); err != nil {
		t.Fatalf("finish2: %v", err)
	}
	ret2 := make(chan error, 1)
	joined2 := false
	defer func() {
		releaseQueueTestGate(held2.release)
		if !joined2 {
			select {
			case <-ret2:
			case <-time.After(2 * time.Second):
				t.Error("custom inline upload did not join")
			}
		}
	}()
	go func() { ret2 <- r2.uploadSealed(context.Background(), row) }()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("custom handler never ran")
	}
	select {
	case err := <-ret2:
		joined2 = true
		t.Fatalf("custom-handler upload returned before release: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseQueueTestGate(held2.release)
	err = <-ret2
	joined2 = true
	if err != nil {
		t.Fatalf("custom inline upload: %v", err)
	}
	// Both precedence directions: WithSealedHandler after WithUploader.
	r3 := &MySQLRunner{fileMetaStore: newQueueStore()}
	WithUploader(&successUploader{uploaded: map[string][]byte{}}, "pfx")(r3)
	WithSealedHandler(func(context.Context, tasks.BinlogFile) error { return nil }, "pfx")(r3)
	ctx3, finish3 := r3.withRunUploadQueue(context.Background(), "task-1")
	if _, ok := runUploadQueueFrom(ctx3); ok {
		t.Fatal("custom handler did not clear async eligibility")
	}
	if err := finish3(); err != nil {
		t.Fatalf("finish3: %v", err)
	}
	// WithUploader after WithSealedHandler re-arms async eligibility.
	r4 := &MySQLRunner{fileMetaStore: newQueueStore()}
	WithSealedHandler(func(context.Context, tasks.BinlogFile) error { return nil }, "pfx")(r4)
	WithUploader(&successUploader{uploaded: map[string][]byte{}}, "pfx")(r4)
	ctx4, finish4 := r4.withRunUploadQueue(context.Background(), "task-1")
	if _, ok := runUploadQueueFrom(ctx4); !ok {
		t.Fatal("default uploader last must be async-eligible")
	}
	if err := finish4(); err != nil {
		t.Fatalf("finish4: %v", err)
	}
}

// TestRunUploadQueue_ConcurrentTasks: one runner, two scoped contexts with
// different TaskIDs; the first task's queue rejects the foreign task's file
// without a backend PUT; the second task's own queue accepts it.
func TestRunUploadQueue_ConcurrentTasks(t *testing.T) {
	store := newQueueStore()
	secondTaskStored := make(chan struct{})
	var storedOnce sync.Once
	store.onUpsert = func(row tasks.BinlogFile) {
		if row.TaskID == "task-2" && row.UploadState == "UPLOADED" {
			storedOnce.Do(func() { close(secondTaskStored) })
		}
	}
	identities := map[string]tasks.FenceIdentity{
		"task-1": {TaskID: "task-1", Owner: "w1", Epoch: 7},
		"task-2": {TaskID: "task-2", Owner: "w2", Epoch: 8},
	}
	store.validate = func(ctx context.Context, row tasks.BinlogFile) error {
		if row.UploadState == "UPLOADED" {
			id, ok := tasks.FenceIdentityFrom(ctx)
			if !ok || id != identities[row.TaskID] {
				return tasks.ErrWriteFenced
			}
		}
		return nil
	}
	up := &keyGateUploader{
		hold:     map[string]chan struct{}{},
		started:  make(chan struct{}),
		uploaded: map[string][]byte{},
	}
	dir := t.TempDir()
	r := &MySQLRunner{dataDir: dir, checkpointStore: &fakeRunnerCheckpointStore{}, fileMetaStore: store}
	WithUploader(up, "pfx")(r)
	WithUploadTimeout(5 * time.Second)(r)
	ctx1, finish1 := r.withRunUploadQueue(tasks.WithFenceIdentity(context.Background(), identities["task-1"]), "task-1")
	defer func() { _ = finish1() }()
	ctx2, finish2 := r.withRunUploadQueue(tasks.WithFenceIdentity(context.Background(), identities["task-2"]), "task-2")
	defer func() { _ = finish2() }()
	t1first := sealedRow(t, store, dir, "t1-000001", "task-1")
	t1second := sealedRow(t, store, dir, "t1-000002", "task-1")
	t2file := sealedRow(t, store, t.TempDir(), "t1-000001", "task-2")
	t2file.ObjectKey = "pfx/task-2/uuid/t1-000001"
	if err := store.UpsertBinlogFile(context.Background(), t2file); err != nil {
		t.Fatal(err)
	}
	// Hold only task-1's key; task-2's uploads pass through independently.
	up.mu.Lock()
	up.hold["pfx/cluster-a/uuid/t1-000001"] = make(chan struct{})
	up.mu.Unlock()
	// task-1's PUT is held; queue a second task-1 file behind it.
	if err := r.uploadSealed(ctx1, t1first); err != nil {
		t.Fatalf("task-1 first: %v", err)
	}
	select {
	case <-up.started:
	case <-time.After(2 * time.Second):
		t.Fatal("task-1 PUT never started")
	}
	if err := r.uploadSealed(ctx1, t1second); err != nil {
		t.Fatalf("task-1 second: %v", err)
	}
	// task-2's foreign file must be rejected by task-1's queue, no PUT.
	err := r.uploadSealed(ctx1, t2file)
	if !errors.Is(err, errRunUploadForeignQueue) {
		t.Fatalf("foreign enqueue must be rejected, got %v", err)
	}
	up.mu.Lock()
	_, foreignPut := up.uploaded[t2file.ObjectKey]
	up.mu.Unlock()
	if foreignPut {
		t.Fatal("foreign-task enqueue reached backend")
	}
	// task-2's own scope uploads it independently while task-1 stays held.
	if err := r.uploadSealed(ctx2, t2file); err != nil {
		t.Fatalf("task-2 own enqueue: %v", err)
	}
	select {
	case <-secondTaskStored:
	case <-time.After(2 * time.Second):
		t.Fatal("task-2 did not upload independently")
	}
	up.mu.Lock()
	if _, ok := up.uploaded[t2file.ObjectKey]; !ok {
		up.mu.Unlock()
		t.Fatal("task-2 PUT never ran")
	}
	up.mu.Unlock()
	if st := store.stateFor("task-1", "t1-000001", 0); st != "UPLOAD_FAILED" {
		t.Fatal("task-1 file uploaded while its PUT was held")
	}
	if err := finish1(); err != nil {
		t.Fatalf("finish1: %v", err)
	}
	if ctx2.Err() != nil {
		t.Fatal("finishing task-1 cancelled task-2")
	}
	if err := finish2(); err != nil {
		t.Fatalf("finish2: %v", err)
	}
}
