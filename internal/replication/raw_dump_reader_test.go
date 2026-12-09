package replication

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// TestRawDumpReader_SemiSyncBatchesACKsWithMySQL8ContinuousSeq proves that
// RawDumpReader coalesces concurrent semi-sync commits into far fewer ACK
// packets (always sent with seq=0), works seamlessly with MySQL 8.0/8.4
// continuous server sequence numbers, and persists a CRC32-valid binlog segment.
func TestRawDumpReader_SemiSyncBatchesACKsWithMySQL8ContinuousSeq(t *testing.T) {
	const txns = 256
	events := buildBenchStream(txns, 512, 0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := startMockMySQLDumpServer(t, events, true, 64, func() { cancel() })
	srv.continuousSeq = true

	dataDir := t.TempDir()
	cpStore := &fakeRunnerCheckpointStore{}
	runner := NewMySQLRunner(dataDir, WithCheckpointStore(cpStore))
	runner.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
		serverUUID: benchSourceUUID,
	}
	runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }

	task := tasks.Task{
		ID:         "raw-semi-1",
		ClusterKey: "cluster-raw",
		Epoch:      1,
		Source: tasks.SourceConfig{
			Host:     "127.0.0.1",
			Port:     uint16(srv.port()),
			User:     "repl",
			Flavor:   "mysql",
			SemiSync: true,
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
	}

	if err := runner.Run(ctx, task); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := srv.ackedTxns.Load(); got != txns {
		t.Fatalf("ackedTxns = %d, want %d", got, txns)
	}
	if got := srv.nonZeroSeqs.Load(); got != 0 {
		t.Fatalf("client sent %d semi-sync ACK packets with non-zero seq", got)
	}
	if acks := srv.ackPackets.Load(); acks >= txns/4 {
		t.Fatalf("expected batched semi-sync ACKs (<%d) for %d txns at inflight=64, got %d", txns/4, txns, acks)
	}
	segPath := filepath.Join(dataDir, task.ID, "mysql-bin.000001.open.e1")
	parser := goreplication.NewBinlogParser()
	parser.SetRawMode(true)
	parser.SetVerifyChecksum(true)
	var parsedEvents int
	if err := parser.ParseFile(segPath, 0, func(*goreplication.BinlogEvent) error {
		parsedEvents++
		return nil
	}); err != nil {
		t.Fatalf("CRC32 verify %s: %v", segPath, err)
	}
	if parsedEvents != len(events)-1 { // excludes initial artificial rotate
		t.Fatalf("parsedEvents = %d, want %d", parsedEvents, len(events)-1)
	}
	summary, _, _, _, err := binlog.ReadWindowSummaryAt(segPath, false)
	if err != nil {
		t.Fatalf("ReadWindowSummaryAt: %v", err)
	}
	if summary.EventCount != txns {
		t.Fatalf("GTID EventCount = %d, want %d", summary.EventCount, txns)
	}
}

// TestRawDumpReader_SemiSyncNeverACKsWhenFsyncFails enforces the core
// semi-sync durability invariant: if fdatasync fails on a staged wave, the run
// aborts with an error and sends ZERO semi-sync ACK packets.
func TestRawDumpReader_SemiSyncNeverACKsWhenFsyncFails(t *testing.T) {
	events := buildBenchStream(16, 256, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := startMockMySQLDumpServer(t, events, true, 16, nil)
	srv.continuousSeq = true

	sf := &countingSyncFile{failOn: 1}
	runner := NewMySQLRunner(t.TempDir())
	runner.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
		serverUUID: benchSourceUUID,
	}
	runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }
	runner.writerOpener = func(_ tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error) {
		return sf, binlog.NewWriter(sf, binlog.Checkpoint{File: fileName, Pos: initialPos}), "", nil
	}

	task := tasks.Task{
		ID:         "raw-semi-fail",
		ClusterKey: "cluster-raw",
		Epoch:      1,
		Source: tasks.SourceConfig{
			Host:     "127.0.0.1",
			Port:     uint16(srv.port()),
			User:     "repl",
			Flavor:   "mysql",
			SemiSync: true,
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
	}

	err := runner.Run(ctx, task)
	if err == nil {
		t.Fatal("expected sync failure to abort run")
	}
	if acks := srv.ackPackets.Load(); acks != 0 {
		t.Fatalf("semi-sync sent %d ACK(s) despite fdatasync failure", acks)
	}
}

// TestRawDumpStreamer_ReadPacketInto_MultiPacketAndBadSeq proves >16 MiB
// multi-packet MySQL event reassembly works and rejects broken continuation seqs.
func TestRawDumpStreamer_ReadPacketInto_MultiPacketAndBadSeq(t *testing.T) {
	part1 := bytes.Repeat([]byte{'A'}, rawDumpMaxPacketLen)
	part2 := []byte("tail-bytes")

	var wire bytes.Buffer
	writeFrame := func(seq byte, body []byte) {
		n := len(body)
		wire.Write([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq})
		wire.Write(body)
	}
	// First logical packet: 16 MiB - 1 + 10 bytes with valid continuation seq 8 -> 9.
	writeFrame(8, part1)
	writeFrame(9, part2)
	// Second logical packet: invalid continuation seq 10 -> 12.
	writeFrame(10, part1)
	writeFrame(12, part2)

	st := &rawDumpStreamer{
		br:     bufio.NewReaderSize(&wire, 64<<10),
		pktBuf: make([]byte, 0, 1024),
	}
	got, err := st.readPacketInto()
	if err != nil {
		t.Fatalf("valid multi-packet read failed: %v", err)
	}
	if len(got) != len(part1)+len(part2) || !bytes.Equal(got[len(part1):], part2) {
		t.Fatalf("reassembled len=%d, want %d", len(got), len(part1)+len(part2))
	}
	if _, err := st.readPacketInto(); err == nil {
		t.Fatal("expected error on bad continuation sequence number")
	}
}

// TestRawDumpReader_BlackHoleStallsAndSignalsFinding proves that a silent
// live TCP dump triggers FindingDumpStalled and returns SOURCE_UNREACHABLE.
func TestRawDumpReader_BlackHoleStallsAndSignalsFinding(t *testing.T) {
	// Custom TCP server that completes handshake + COM_BINLOG_DUMP, then goes silent.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var held atomic.Pointer[net.Conn]
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		held.Store(&conn)
		br := bufio.NewReader(conn)
		bw := bufio.NewWriter(conn)
		_ = writeMySQLGreeting(bw)
		_ = bw.Flush()
		_, _, _ = readMySQLPacket(br)
		_ = writeMySQLOK(bw, 2)
		_ = bw.Flush()
		for {
			payload, _, err := readMySQLPacket(br)
			if err != nil || len(payload) == 0 {
				return
			}
			switch payload[0] {
			case gomysql.COM_QUERY:
				_ = writeMySQLOK(bw, 1)
				_ = bw.Flush()
			case gomysql.COM_REGISTER_SLAVE:
				_ = writeMySQLOK(bw, 1)
				_ = bw.Flush()
			case gomysql.COM_BINLOG_DUMP, gomysql.COM_BINLOG_DUMP_GTID:
				// Go completely silent until closed.
				time.Sleep(5 * time.Second)
				return
			}
		}
	}()
	t.Cleanup(func() {
		if p := held.Load(); p != nil {
			_ = (*p).Close()
		}
	})

	runner := NewMySQLRunner(t.TempDir())
	runner.readTimeout = 250 * time.Millisecond
	runner.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
		serverUUID: benchSourceUUID,
	}
	runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }
	rec := bindRecorder(runner)

	task := tasks.Task{
		ID:         "raw-stall-1",
		ClusterKey: "cluster-raw",
		Epoch:      1,
		Source: tasks.SourceConfig{
			Host:   "127.0.0.1",
			Port:   uint16(ln.Addr().(*net.TCPAddr).Port),
			User:   "repl",
			Flavor: "mysql",
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
	}

	// Shorten idlePollInterval for fast stall detection in this test.
	origPoll := rawIdlePollForTest
	rawIdlePollForTest = 100 * time.Millisecond
	t.Cleanup(func() { rawIdlePollForTest = origPoll })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	runErr := runner.Run(ctx, task)
	if !tasks.IsSourceUnreachable(runErr) || !errors.Is(runErr, errDumpStalled) {
		t.Fatalf("runErr = %v, want SOURCE_UNREACHABLE carrying errDumpStalled", runErr)
	}
	if _, ok := rec.has(task.ID, tasks.FindingDumpStalled, ""); !ok {
		t.Fatalf("expected FindingDumpStalled, got %+v", rec.open)
	}
}

// TestAsyncCheckpointWriter_CoalescesAndPreservesBoundaryOrder proves that:
//  1. A slow metadata store never blocks steady-state submits (latest-wins).
//  2. drainPending waits for any in-flight write so a synchronous boundary
//     publish on rotate/close can never be overwritten by a stale async write.
//  3. Fence errors from background publishes propagate immediately.
func TestAsyncCheckpointWriter_CoalescesAndPreservesBoundaryOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mysql-bin.000001.open.e1")
	if err := os.WriteFile(path, binlogMagic, 0o644); err != nil {
		t.Fatal(err)
	}

	blockFirst := make(chan struct{})
	startedFirst := make(chan struct{})
	var writes atomic.Int64
	var lastPos atomic.Uint32

	store := &slowCombinedStore{
		onWrite: func(cp binlog.Checkpoint) error {
			n := writes.Add(1)
			if n == 1 {
				close(startedFirst)
				<-blockFirst
			}
			lastPos.Store(cp.Pos)
			return nil
		},
	}

	r := NewMySQLRunner(dir, WithCheckpointStore(store), WithFileMetaStore(store))
	w := newAsyncCheckpointWriter(r, context.Background())
	defer func() { _ = w.close() }()

	makeJob := func(pos uint32) checkpointPublishJob {
		return checkpointPublishJob{
			task:       tasks.Task{ID: "t1", Epoch: 1},
			checkpoint: binlog.Checkpoint{File: "mysql-bin.000001", Pos: pos},
			diskName:   "mysql-bin.000001",
			path:       path,
			startPos:   4,
			createdAt:  time.Now(),
		}
	}

	if err := w.submit(makeJob(100)); err != nil {
		t.Fatal(err)
	}
	<-startedFirst

	// Enqueue 50 rapid snapshots while first publish is blocked; latest-wins coalesces them.
	start := time.Now()
	for pos := uint32(200); pos <= 5100; pos += 100 {
		if err := w.submit(makeJob(pos)); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("submit blocked on slow metadata store: %s", time.Since(start))
	}

	// Unblock first publish and drain before writing final synchronous boundary pos=9999.
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(blockFirst)
	}()
	if err := w.drainPending(); err != nil {
		t.Fatal(err)
	}
	if err := publishCheckpointNow(r, context.Background(), makeJob(9999)); err != nil {
		t.Fatal(err)
	}
	if got := lastPos.Load(); got != 9999 {
		t.Fatalf("lastPos = %d, want 9999 (async write must not clobber sync boundary)", got)
	}
	if got := writes.Load(); got > 3 {
		t.Fatalf("expected coalescing (<=3 writes), got %d", got)
	}
	if store.combinedCalls.Load() != writes.Load() {
		t.Fatalf("combined single-TX path not used: combined=%d total=%d", store.combinedCalls.Load(), writes.Load())
	}
}

type slowCombinedStore struct {
	onWrite       func(binlog.Checkpoint) error
	combinedCalls atomic.Int64
}

func (s *slowCombinedStore) LoadCheckpoint(context.Context, string) (binlog.Checkpoint, bool, error) {
	return binlog.Checkpoint{}, false, nil
}
func (s *slowCombinedStore) UpsertCheckpoint(_ context.Context, _ string, cp binlog.Checkpoint) error {
	return s.onWrite(cp)
}
func (s *slowCombinedStore) UpsertBinlogFile(context.Context, tasks.BinlogFile) error { return nil }
func (s *slowCombinedStore) UpsertCheckpointAndOpenFile(_ context.Context, _ string, cp binlog.Checkpoint, _ tasks.BinlogFile) error {
	s.combinedCalls.Add(1)
	return s.onWrite(cp)
}

func TestRawDumpReader_AsyncCheckpointFailureAbortsIdleStreamImmediately(t *testing.T) {
	// Stream 2 commits then keep the TCP dump completely silent (no trailing
	// heartbeat, no EOF). Commit 1 saves synchronously (lastSavedAt was zero);
	// commit 2 flushes asynchronously after checkpointBatchWindow and hits a
	// metadata store outage. Even with zero further events arriving, Run must
	// wake up and return the metadata error promptly instead of sitting idle
	// for 15+ seconds waiting for a heartbeat or poll timeout.
	events := buildBenchStream(2, 64, 0)
	holdIdle := make(chan struct{})
	t.Cleanup(func() { close(holdIdle) })

	srv := startMockMySQLDumpServer(t, events, false, 1, nil)
	srv.holdIdle = holdIdle

	var calls atomic.Int32
	metaErr := errors.New("dial tcp 127.0.0.1:13316: connect: connection refused")
	store := &slowCombinedStore{
		onWrite: func(binlog.Checkpoint) error {
			if calls.Add(1) >= 2 {
				return metaErr
			}
			return nil
		},
	}

	r := NewMySQLRunner(t.TempDir(), WithCheckpointStore(store), WithFileMetaStore(store))
	r.readTimeout = 10 * time.Second
	r.fetcher = &fakeSourceMetaFetcher{
		status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
		serverUUID: benchSourceUUID,
	}
	r.killDump = func(tasks.SourceConfig, uint32) error { return nil }

	task := tasks.Task{
		ID:         "raw-async-ckpt-fail",
		ClusterKey: "cluster-raw",
		Epoch:      1,
		Source: tasks.SourceConfig{
			Host:     "127.0.0.1",
			Port:     uint16(srv.port()),
			User:     "repl",
			Password: "pw",
			Flavor:   "mysql",
			ServerID: 9104,
		},
		Start: tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := r.Run(ctx, task)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected metadata checkpoint write error, got nil")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected checkpoint write error, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("idle stream took %s to propagate async checkpoint failure (want < 2s)", elapsed)
	}
}
