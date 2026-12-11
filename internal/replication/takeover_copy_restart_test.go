package replication

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

func TestTakeoverCopiedPreambleDirAdoptsAndRunsOnPeer(t *testing.T) {
	workerA := t.TempDir()
	workerB := t.TempDir()
	const taskID = "task-1"
	aDir := filepath.Join(workerA, taskID)
	bDir := filepath.Join(workerB, taskID)
	if err := os.MkdirAll(aDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Preamble-only .open.e1 (magic only, no complete event) copied from workerA to workerB.
	const srcFile = "mysql-bin.000003"
	const startPos = uint32(197)
	aOpen := filepath.Join(aDir, srcFile+".open.e1")
	bOpen := filepath.Join(bDir, srcFile+".open.e1")
	if err := os.WriteFile(aOpen, binlogMagic, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bOpen, binlogMagic, 0o644); err != nil {
		t.Fatal(err)
	}

	eventAt := time.Unix(1_700_000_000, 0).UTC()
	const marker = "INSERT INTO copied_preamble VALUES ('PEER-OK')"
	next, _ := chainBinlogEvents(startPos, eventAt, []namedEvent{
		{typ: goreplication.QUERY_EVENT, body: queryEventBody("t", marker)},
	})
	phase := append([]*goreplication.BinlogEvent{preambleEvent(0, eventAt.Add(-time.Hour))}, next...)

	catalog := &takeoverCatalog{rows: []tasks.BinlogFile{{
		TaskID: taskID, FileName: srcFile, FilePath: aOpen,
		Epoch: 1, State: "OPEN", StartPos: tasks.FilePos(startPos), EndPos: tasks.FilePos(startPos), UploadState: "LOCAL_ONLY",
	}}}
	store := &memCheckpointStore{cp: binlog.Checkpoint{File: srcFile, Pos: startPos}, ok: true}
	syncer := &stopResumeSyncer{phases: [][]*goreplication.BinlogEvent{phase}}
	runner := NewMySQLRunner(workerB, WithCheckpointStore(store), WithFileMetaStore(catalog))
	runner.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000099", Pos: 9000},
		serverUUID: "11111111-1111-1111-1111-111111111111",
	}
	runner.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer { return syncer }

	task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeLatest})
	task.Epoch = 2
	task.OwnerWorkerID = "worker-b"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, task) }()
	waitForMarker(t, workerB, taskID, marker)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run on copied preamble dir: %v", err)
	}

	starts := syncer.positions()
	if len(starts) != 1 || starts[0].Name != srcFile || starts[0].Pos != startPos {
		t.Fatalf("copied dir start = %+v, want %s:%d", starts, srcFile, startPos)
	}
	adopted := filepath.Join(bDir, srcFile+".open.e2")
	body, err := os.ReadFile(adopted)
	if err != nil {
		t.Fatalf("expected adopted %s: %v", adopted, err)
	}
	if !strings.Contains(string(body), marker) {
		t.Fatalf("adopted segment missing marker %q", marker)
	}
	// Original owner dir must never be modified.
	if _, err := os.Stat(filepath.Join(aDir, srcFile+".open.e2")); !os.IsNotExist(err) {
		t.Fatalf("workerB touched foreign dir %s", aDir)
	}
}

func TestRestartSameOwnerReconcilesLocalSealedRowAndZeroByteOpen(t *testing.T) {
	t.Run("LOCAL_ONLY renamed sealed file reconciles OPEN row and resumes", func(t *testing.T) {
		worker := t.TempDir()
		const taskID = "task-1"
		taskDir := filepath.Join(worker, taskID)
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		eventAt := time.Unix(1_700_000_000, 0).UTC()
		first, endPos := chainBinlogEvents(4, eventAt, []namedEvent{
			{typ: goreplication.FORMAT_DESCRIPTION_EVENT, body: formatDescriptionBody(eventAt)},
			{typ: goreplication.QUERY_EVENT, body: queryEventBody("t", "INSERT INTO sealed_win VALUES (1)")},
		})
		// Sealed file exists locally, while catalog still has stale OPEN .open.e1.
		sealedPath := filepath.Join(taskDir, "mysql-bin.000003")
		writeBinlogSegment(t, sealedPath, first)
		staleOpenPath := filepath.Join(taskDir, "mysql-bin.000003.open.e1")

		const marker = "INSERT INTO after_reconcile VALUES (2)"
		next, _ := chainBinlogEvents(endPos, eventAt, []namedEvent{
			{typ: goreplication.QUERY_EVENT, body: queryEventBody("t", marker)},
		})
		phase := append([]*goreplication.BinlogEvent{preambleEvent(0, eventAt.Add(-time.Hour))}, next...)

		catalog := &takeoverCatalog{rows: []tasks.BinlogFile{{
			TaskID: taskID, FileName: "mysql-bin.000003", FilePath: staleOpenPath,
			Epoch: 1, State: "OPEN", StartPos: 4, EndPos: tasks.FilePos(endPos), UploadState: "LOCAL_ONLY",
		}}}
		store := &memCheckpointStore{cp: binlog.Checkpoint{File: "mysql-bin.000003", Pos: endPos}, ok: true}
		syncer := &stopResumeSyncer{phases: [][]*goreplication.BinlogEvent{phase}}
		runner := NewMySQLRunner(worker, WithCheckpointStore(store), WithFileMetaStore(catalog))
		runner.fetcher = &fakeSourceMetaFetcher{
			status:     MasterStatus{File: "mysql-bin.000099", Pos: 9000},
			serverUUID: "11111111-1111-1111-1111-111111111111",
		}
		runner.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer { return syncer }

		task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeLatest})
		task.Epoch = 3
		task.OwnerWorkerID = "worker-1"

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx, task) }()
		waitForMarker(t, worker, taskID, marker)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run after local seal crash: %v", err)
		}
		// Verify catalog reconciled the epoch-1 row to SEALED.
		foundSealed := false
		for _, r := range catalog.rows {
			if r.FileName == "mysql-bin.000003" && r.Epoch == 1 && r.State == "SEALED" && r.FilePath == sealedPath {
				foundSealed = true
			}
		}
		if !foundSealed {
			t.Fatalf("expected stale OPEN row reconciled to SEALED at %q, got %+v", sealedPath, catalog.rows)
		}
	})

	t.Run("zero-byte open file on restarted owner resumes cleanly", func(t *testing.T) {
		worker := t.TempDir()
		const taskID = "task-1"
		taskDir := filepath.Join(worker, taskID)
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		openPath := filepath.Join(taskDir, "mysql-bin.000003.open.e1")
		if err := os.WriteFile(openPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		eventAt := time.Unix(1_700_000_000, 0).UTC()
		const startPos = uint32(197)
		const marker = "INSERT INTO zero_byte_resume VALUES (1)"
		next, _ := chainBinlogEvents(startPos, eventAt, []namedEvent{
			{typ: goreplication.QUERY_EVENT, body: queryEventBody("t", marker)},
		})
		phase := append([]*goreplication.BinlogEvent{preambleEvent(0, eventAt.Add(-time.Hour))}, next...)

		catalog := &takeoverCatalog{rows: []tasks.BinlogFile{{
			TaskID: taskID, FileName: "mysql-bin.000003", FilePath: openPath,
			Epoch: 1, State: "OPEN", StartPos: tasks.FilePos(startPos), EndPos: tasks.FilePos(startPos), UploadState: "LOCAL_ONLY",
		}}}
		store := &memCheckpointStore{cp: binlog.Checkpoint{File: "mysql-bin.000003", Pos: startPos}, ok: true}
		syncer := &stopResumeSyncer{phases: [][]*goreplication.BinlogEvent{phase}}
		runner := NewMySQLRunner(worker, WithCheckpointStore(store), WithFileMetaStore(catalog))
		runner.fetcher = &fakeSourceMetaFetcher{
			status:     MasterStatus{File: "mysql-bin.000099", Pos: 9000},
			serverUUID: "11111111-1111-1111-1111-111111111111",
		}
		runner.newSyncer = func(goreplication.BinlogSyncerConfig) binlogSyncer { return syncer }

		task := newRunnerTask(tasks.StartConfig{Mode: tasks.StartModeLatest})
		task.Epoch = 3
		task.OwnerWorkerID = "worker-1"

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx, task) }()
		waitForMarker(t, worker, taskID, marker)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run after zero-byte open file crash: %v", err)
		}
		if _, err := os.Stat(filepath.Join(taskDir, "mysql-bin.000003.open.e3")); err != nil {
			t.Fatalf("expected epoch-3 open segment: %v", err)
		}
	})
}
