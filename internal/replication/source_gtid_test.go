package replication

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

type concurrentSourceMetaFetcher struct {
	mu          sync.Mutex
	status      MasterStatus
	serverUUID  string
	statusCalls int
}

func (f *concurrentSourceMetaFetcher) FetchMasterStatus(_ context.Context, _ tasks.SourceConfig) (MasterStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls++
	return f.status, nil
}

func (f *concurrentSourceMetaFetcher) FetchServerUUID(_ context.Context, _ tasks.SourceConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.serverUUID, nil
}

type continuousStreamFixture struct {
	mu      sync.Mutex
	sent    int
	pos     uint32
	onCount chan int
}

func (s *continuousStreamFixture) GetEvent(ctx context.Context) (*goreplication.BinlogEvent, error) {
	s.mu.Lock()
	s.sent++
	n := s.sent
	s.pos += 32
	pos := s.pos
	s.mu.Unlock()

	if n == 1 {
		return &goreplication.BinlogEvent{
			Header: &goreplication.EventHeader{
				Timestamp: uint32(time.Now().Unix()),
				EventType: goreplication.ROTATE_EVENT,
				LogPos:    0,
			},
			Event: &goreplication.RotateEvent{
				Position:    4,
				NextLogName: []byte("mysql-bin.000010"),
			},
		}, nil
	}

	if s.onCount != nil && n == 5 {
		select {
		case s.onCount <- n:
		default:
		}
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Millisecond):
	}
	raw := make([]byte, 32)
	binary.LittleEndian.PutUint32(raw[0:4], uint32(time.Now().Unix()))
	raw[4] = byte(goreplication.QUERY_EVENT)
	binary.LittleEndian.PutUint32(raw[9:13], 32)
	binary.LittleEndian.PutUint32(raw[13:17], pos)
	return &goreplication.BinlogEvent{
		Header: &goreplication.EventHeader{
			Timestamp: uint32(time.Now().Unix()),
			EventType: goreplication.QUERY_EVENT,
			EventSize: 32,
			LogPos:    pos,
		},
		RawData: raw,
		Event:   &goreplication.QueryEvent{Query: []byte("BEGIN")},
	}, nil
}

func TestBinaryLogStatusRead_ExtractsExecutedGTIDSet(t *testing.T) {
	const gtid = "edd5a29b-f089-11f1-b28e-aa5da959b20d:1-42000"
	q := &fakeStatusSQL{
		version: "8.0.40",
		rows: map[string][]string{
			stmtMasterStatus: {"mysql-bin.000010", "4096", gtid},
		},
	}
	got, err := (&binaryLogStatusCache{}).read("127.0.0.1:3306", q)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.File != "mysql-bin.000010" || got.Pos != 4096 || got.ExecutedGTIDSet != gtid {
		t.Fatalf("status = %+v, want ExecutedGTIDSet=%q", got, gtid)
	}
}

// TestMySQLRunner_ContinuousStreamProbesSourceGTIDWhileCheckpointLags verifies
// that active event streaming (which never triggers the 2s idle poll) still
// refreshes ReplicationProgress.SourceGTIDSet via the runner probe so backlog
// against a lagging persisted checkpoint is non-zero even while LastEventAt is fresh.
func TestMySQLRunner_ContinuousStreamProbesSourceGTIDWhileCheckpointLags(t *testing.T) {
	const uA = "edd5a29b-f089-11f1-b28e-aa5da959b20d"

	oldInterval := sourceGTIDProbeInterval
	sourceGTIDProbeInterval = 15 * time.Millisecond
	t.Cleanup(func() { sourceGTIDProbeInterval = oldInterval })

	sched := tasks.NewScheduler()
	task, err := sched.CreateTask("stream-backlog", "stream-backlog-key")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	task.Source = tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl", Flavor: "mysql"}
	task.Start = tasks.StartConfig{Mode: tasks.StartModeGTID, GTIDSet: uA + ":1-1000"}

	// Persisted checkpoint lags 5,000 transactions behind the source's tip.
	cpStore := &fakeRunnerCheckpointStore{
		loadOK: true,
		loadCheckpoint: binlog.Checkpoint{
			File:    "mysql-bin.000010",
			Pos:     4,
			GTIDSet: uA + ":1-1000",
		},
	}
	fetcher := &concurrentSourceMetaFetcher{
		serverUUID: uA,
		status: MasterStatus{
			File:            "mysql-bin.000012",
			Pos:             8192,
			ExecutedGTIDSet: uA + ":1-6000",
		},
	}
	stream := &continuousStreamFixture{pos: 4, onCount: make(chan int, 1)}
	syncer := &fakeSyncer{streamer: stream}

	runner := NewMySQLRunner(
		t.TempDir(),
		WithCheckpointStore(cpStore),
		WithProgressReporter(sched),
	)
	runner.fetcher = fetcher
	runner.newSyncer = func(_ goreplication.BinlogSyncerConfig) binlogSyncer { return syncer }
	runner.writerOpener = func(_ tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error) {
		return &fakeCloser{}, binlog.NewWriter(&fakeSyncFile{}, binlog.Checkpoint{File: fileName, Pos: initialPos}), t.TempDir() + "/" + fileName, nil
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() {
		runErr <- runner.Run(runCtx, task)
	}()

	// Wait until multiple continuous events have been processed (so LastEventAt is
	// freshly updated without ever idling) AND the source GTID probe has fired.
	select {
	case <-stream.onCount:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for continuous stream events")
	}

	deadline := time.Now().Add(3 * time.Second)
	var prog tasks.ReplicationProgress
	for {
		var ok bool
		prog, ok, err = sched.GetReplicationProgress(task.ID)
		if err == nil && ok && !prog.LastEventAt.IsZero() && prog.SourceGTIDSet == uA+":1-6000" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("expected fresh event progress and probed SourceGTIDSet, got (%+v, ok=%v, err=%v)", prog, ok, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("runner.Run returned unexpected error: %v", err)
	}

	if age := time.Since(prog.LastEventAt); age > 5*time.Second {
		t.Fatalf("expected fresh LastEventAt from continuous stream, age=%s", age)
	}
	backlog, ok := tasks.GTIDBacklogTransactions(prog.SourceGTIDSet, cpStore.loadCheckpoint.GTIDSet)
	if !ok || backlog != 5000 {
		t.Fatalf("GTIDBacklogTransactions(%q, %q) = (%d, %v), want (5000, true)",
			prog.SourceGTIDSet, cpStore.loadCheckpoint.GTIDSet, backlog, ok)
	}
}
