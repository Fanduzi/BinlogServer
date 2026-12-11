package replication

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

const benchSourceUUID = "11111111-2222-3333-4444-555555555555"

var benchSIDBytes = mustDecodeBenchSID(benchSourceUUID)

func mustDecodeBenchSID(uuidStr string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(uuidStr, "-", ""))
	if err != nil || len(b) != 16 {
		panic("bad bench SID: " + uuidStr)
	}
	return b
}

// benchGTIDEvent builds a valid MySQL 8.0 GTID_EVENT with IEEE CRC32.
func benchGTIDEvent(sid []byte, gno int64, ts, startPos uint32) (*goreplication.BinlogEvent, uint32) {
	body := make([]byte, 42)
	body[0] = 1 // commit_flag
	copy(body[1:17], sid)
	binary.LittleEndian.PutUint64(body[17:25], uint64(gno))
	body[25] = 2 // logical_timestamp_typecode
	binary.LittleEndian.PutUint64(body[26:34], uint64(gno-1))
	binary.LittleEndian.PutUint64(body[34:42], uint64(gno))
	return crcEvent(goreplication.GTID_EVENT, body, startPos, ts, 0)
}

// benchTableMapEvent builds a minimal valid TABLE_MAP_EVENT for bench.sbtest1.
func benchTableMapEvent(ts, startPos uint32) (*goreplication.BinlogEvent, uint32) {
	schema := "bench"
	table := "sbtest1"
	body := make([]byte, 0, 64)
	body = append(body, 108, 0, 0, 0, 0, 0) // table_id (6B)
	body = append(body, 1, 0)               // flags (2B)
	body = append(body, byte(len(schema)))
	body = append(body, schema...)
	body = append(body, 0)
	body = append(body, byte(len(table)))
	body = append(body, table...)
	body = append(body, 0)
	body = append(body, 2)       // column_count = 2
	body = append(body, 3, 15)   // MYSQL_TYPE_LONG, MYSQL_TYPE_VARCHAR
	body = append(body, 2, 0, 1) // metadata len=2, varchar max=256
	body = append(body, 0)       // null bitmap
	return crcEvent(goreplication.TABLE_MAP_EVENT, body, startPos, ts, 0)
}

// benchWriteRowsEvent builds a WRITE_ROWS_EVENTv2 padded to targetBytes payload
// so each benchmark transaction matches the real 24h soak average (~1,900 B/txn).
func benchWriteRowsEvent(payloadSize int, ts, startPos uint32) (*goreplication.BinlogEvent, uint32) {
	if payloadSize < 32 {
		payloadSize = 32
	}
	body := make([]byte, payloadSize)
	body[0] = 108 // table_id
	body[6] = 1   // flags = STMT_END_F
	body[8] = 2   // extra_data_len = 2 (no extra data)
	body[10] = 2  // column_count = 2
	body[11] = 0x03
	body[12] = 0x00 // null bitmap
	for i := 13; i < len(body); i++ {
		body[i] = byte('a' + (i % 26))
	}
	return crcEvent(goreplication.WRITE_ROWS_EVENTv2, body, startPos, ts, 0)
}

// benchXIDEvent builds a valid XID_EVENT with IEEE CRC32.
func benchXIDEvent(xid uint64, ts, startPos uint32) (*goreplication.BinlogEvent, uint32) {
	body := make([]byte, 8)
	binary.LittleEndian.PutUint64(body, xid)
	return crcEvent(goreplication.XID_EVENT, body, startPos, ts, 0)
}

// benchRawEvent is a pre-framed binlog event ready to transmit on the wire.
type benchRawEvent struct {
	raw      []byte
	endPos   uint32
	fileName string
	isCommit bool
}

// buildBenchStream constructs a realistic MySQL 8.0 GTID binlog stream of numTxns
// transactions (~1,900 B/txn, 5 events/txn), optionally rotating every segmentBytes.
func buildBenchStream(numTxns int, rowPayloadBytes int, segmentBytes uint32) []benchRawEvent {
	out := make([]benchRawEvent, 0, numTxns*5+16)
	ts := uint32(1_733_700_000)
	fileIdx := 1
	fileName := fmt.Sprintf("mysql-bin.%06d", fileIdx)

	// Synthetic rotate at start of GTID dump (artificial, no CRC).
	rot := artificialRotateNoCRC(fileName)
	out = append(out, benchRawEvent{raw: rot.RawData, endPos: 4, fileName: fileName})

	pos := uint32(4)
	fde, pos := crcFormatDescription(ts, pos)
	out = append(out, benchRawEvent{raw: fde.RawData, endPos: pos, fileName: fileName})

	for gno := int64(1); gno <= int64(numTxns); gno++ {
		if segmentBytes > 0 && pos >= segmentBytes {
			fileIdx++
			nextName := fmt.Sprintf("mysql-bin.%06d", fileIdx)
			realRot, rPos := crcRotateEvent(nextName, 4, ts, pos)
			out = append(out, benchRawEvent{raw: realRot.RawData, endPos: rPos, fileName: fileName})
			fileName = nextName
			pos = 4
			nextFDE, fPos := crcFormatDescription(ts, pos)
			out = append(out, benchRawEvent{raw: nextFDE.RawData, endPos: fPos, fileName: fileName})
			pos = fPos
		}
		gtidEv, p1 := benchGTIDEvent(benchSIDBytes, gno, ts, pos)
		beginEv, p2 := crcQueryEvent("bench", "BEGIN", ts, p1)
		tmapEv, p3 := benchTableMapEvent(ts, p2)
		rowsEv, p4 := benchWriteRowsEvent(rowPayloadBytes, ts, p3)
		xidEv, p5 := benchXIDEvent(uint64(gno), ts, p4)
		pos = p5
		out = append(out,
			benchRawEvent{raw: gtidEv.RawData, endPos: p1, fileName: fileName},
			benchRawEvent{raw: beginEv.RawData, endPos: p2, fileName: fileName},
			benchRawEvent{raw: tmapEv.RawData, endPos: p3, fileName: fileName},
			benchRawEvent{raw: rowsEv.RawData, endPos: p4, fileName: fileName},
			benchRawEvent{raw: xidEv.RawData, endPos: p5, fileName: fileName, isCommit: true},
		)
	}
	return out
}

type benchProgressReporter struct {
	caughtUp chan struct{}
	once     sync.Once
}

func (p *benchProgressReporter) ReportReplicationProgress(string, time.Time, string, uint32, bool) {}

func (p *benchProgressReporter) ReportSourceCaughtUp(string) {
	p.once.Do(func() {
		close(p.caughtUp)
	})
}

func runWireIngestBench(b *testing.B, semiSync bool, inflightWindow int, txnsPerIter int, rowPayloadBytes int) {
	b.Helper()
	events := buildBenchStream(txnsPerIter, rowPayloadBytes, 0)
	var totalBytes int64
	for i := range events {
		totalBytes += int64(len(events[i].raw))
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalAckPackets int64
	var totalWall time.Duration
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		dir := b.TempDir()
		runCtx, cancel := context.WithCancel(context.Background())
		progress := &benchProgressReporter{caughtUp: make(chan struct{})}
		srv := startMockMySQLDumpServer(b, events, semiSync, inflightWindow, func() {
			<-progress.caughtUp
			cancel()
		})
		cpStore := &fakeRunnerCheckpointStore{}
		fileStore := &takeoverCatalog{}
		runner := NewMySQLRunner(dir,
			WithCheckpointStore(cpStore),
			WithFileMetaStore(fileStore),
			WithProgressReporter(progress),
		)
		runner.fetcher = &fakeSourceMetaFetcher{
			status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
			serverUUID: benchSourceUUID,
		}
		runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }
		task := tasks.Task{
			ID:         "bench-1",
			Name:       "bench",
			ClusterKey: "bench-cluster",
			Epoch:      1,
			Source: tasks.SourceConfig{
				Host:     "127.0.0.1",
				Port:     uint16(srv.port()),
				User:     "repl",
				Password: "",
				Flavor:   "mysql",
				SemiSync: semiSync,
				ServerID: 200101,
			},
			Start: tasks.StartConfig{
				Mode:    tasks.StartModeGTID,
				GTIDSet: benchSourceUUID + ":1-0",
			},
		}
		// Seed with empty executed GTID set via GTID mode (no prior txns).
		task.Start.GTIDSet = ""
		task.Start.Mode = tasks.StartModeFilePos
		task.Start.File = "mysql-bin.000001"
		task.Start.Pos = 4
		// Pre-populate a prior GTID seed so trackGTID=true runs the full production GTID path.
		cpStore.loadOK = true
		cpStore.loadCheckpoint = binlog.Checkpoint{
			File:    "mysql-bin.000001",
			Pos:     4,
			GTIDSet: benchSourceUUID + ":0",
		}
		// Valid MySQL GTID interval starts at 1; use a different UUID as seed so gno 1..N are all fresh.
		cpStore.loadCheckpoint.GTIDSet = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa:1"

		start := time.Now()
		b.StartTimer()
		err := runner.Run(runCtx, task)
		b.StopTimer()
		elapsed := time.Since(start)
		totalWall += elapsed
		if err != nil {
			b.Fatalf("MySQLRunner.Run: %v", err)
		}
		if semiSync {
			if got := srv.ackedTxns.Load(); got != int64(txnsPerIter) {
				b.Fatalf("semi-sync acked txns = %d, want %d", got, txnsPerIter)
			}
			totalAckPackets += srv.ackPackets.Load()
		}
		b.StartTimer()
	}
	b.StopTimer()
	totalTxns := float64(b.N * txnsPerIter)
	secs := totalWall.Seconds()
	if secs > 0 {
		b.ReportMetric(totalTxns/secs, "txns/s")
		b.ReportMetric(float64(int64(b.N)*totalBytes)/(1024*1024)/secs, "MiB/s")
	}
	if semiSync && totalTxns > 0 {
		b.ReportMetric(float64(totalAckPackets)/totalTxns, "acks/txn")
	}
}

func BenchmarkWireIngest_Async(b *testing.B) {
	runWireIngestBench(b, false, 1, 1000, 1650)
}

func BenchmarkWireIngest_Async_20k(b *testing.B) {
	runWireIngestBench(b, false, 1, 20000, 1650)
}

func BenchmarkWireIngest_SemiSync_Serial(b *testing.B) {
	runWireIngestBench(b, true, 1, 500, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit64(b *testing.B) {
	runWireIngestBench(b, true, 64, 1000, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit256(b *testing.B) {
	runWireIngestBench(b, true, 256, 1000, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit256_20k(b *testing.B) {
	runWireIngestBench(b, true, 256, 20000, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit512_20k(b *testing.B) {
	runWireIngestBench(b, true, 512, 20000, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit1024_20k(b *testing.B) {
	runWireIngestBench(b, true, 1024, 20000, 1650)
}

func BenchmarkGTIDHotPath(b *testing.B) {
	ts := uint32(1_733_700_000)
	fde, pos := crcFormatDescription(ts, 4)
	// Build a pool of 4096 realistic transactions (5 events each) so GTID grows realistically.
	const poolSize = 4096
	type txnEvents struct {
		evs [5]*goreplication.BinlogEvent
	}
	pool := make([]txnEvents, poolSize)
	for i := 0; i < poolSize; i++ {
		gno := int64(i + 1)
		e0, p1 := benchGTIDEvent(benchSIDBytes, gno, ts, pos)
		e1, p2 := crcQueryEvent("bench", "BEGIN", ts, p1)
		e2, p3 := benchTableMapEvent(ts, p2)
		e3, p4 := benchWriteRowsEvent(1650, ts, p3)
		e4, p5 := benchXIDEvent(uint64(gno), ts, p4)
		pos = p5
		// Simulate RawModeEnabled=true: RawData populated, Event=GenericEvent (no pre-decoded struct).
		toRaw := func(ev *goreplication.BinlogEvent) *goreplication.BinlogEvent {
			return &goreplication.BinlogEvent{
				Header:  ev.Header,
				RawData: ev.RawData,
				Event:   &goreplication.GenericEvent{Data: ev.RawData[goreplication.EventHeaderSize : len(ev.RawData)-4]},
			}
		}
		pool[i].evs = [5]*goreplication.BinlogEvent{toRaw(e0), toRaw(e1), toRaw(e2), toRaw(e3), toRaw(e4)}
	}
	fdeRaw := &goreplication.BinlogEvent{
		Header:  fde.Header,
		RawData: fde.RawData,
		Event:   fde.Event,
	}

	b.ReportAllocs()
	b.ResetTimer()
	exec := newExecutedGTID(gomysql.MySQLFlavor, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa:1")
	exec.note(fdeRaw)
	var tb txnBoundary
	tb.crc32 = true
	now := time.Now()
	var (
		sinkBool bool
		sinkStr  string
	)
	for i := 0; i < b.N; i++ {
		tx := &pool[i%poolSize]
		for _, ev := range tx.evs {
			if isGTID, dup := exec.isDuplicateGTID(ev); isGTID {
				sinkBool = sinkBool || dup
			}
			exec.note(ev)
			sinkBool = sinkBool || tb.observe(ev, exec.decodeRaw, now)
		}
		if i&255 == 255 {
			sinkStr = exec.current()
		}
	}
	if sinkBool && sinkStr == "\x00" {
		b.Fatal("unreachable")
	}
}

func BenchmarkSeal64MiB(b *testing.B) {
	// Pre-generate a realistic 64 MiB MySQL 8.0 GTID binlog segment (~34,000 txns).
	const targetBytes = 64 << 20
	events := buildBenchStream(34000, 1650, 0)
	var buf []byte
	buf = append(buf, binlogMagic...)
	var lastPos uint32 = 4
	for i := range events {
		if i == 0 {
			continue // skip artificial rotate
		}
		buf = append(buf, events[i].raw...)
		lastPos = events[i].endPos
		if len(buf) >= targetBytes {
			break
		}
	}

	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		taskDir := filepath.Join(dir, "bench-seal")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			b.Fatal(err)
		}
		openPath := filepath.Join(taskDir, "mysql-bin.000001.open.e1")
		if err := os.WriteFile(openPath, buf, 0o644); err != nil {
			b.Fatal(err)
		}
		runner := NewMySQLRunner(dir, WithFileMetaStore(&takeoverCatalog{}))
		task := tasks.Task{ID: "bench-seal", ClusterKey: "bench-cluster", Epoch: 1}
		now := time.Now()
		b.StartTimer()
		if _, err := runner.sealLocalFile(context.Background(), task, benchSourceUUID, openPath, 4, lastPos, now, now); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
	}
}

func BenchmarkSeal64MiB_WithTap(b *testing.B) {
	const targetBytes = 64 << 20
	events := buildBenchStream(34000, 1650, 0)
	var buf []byte
	buf = append(buf, binlogMagic...)
	var lastPos uint32 = 4
	tapEvents := make([][]byte, 0, len(events))
	for i := range events {
		if i == 0 {
			continue
		}
		buf = append(buf, events[i].raw...)
		tapEvents = append(tapEvents, events[i].raw)
		lastPos = events[i].endPos
		if len(buf) >= targetBytes {
			break
		}
	}

	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		taskDir := filepath.Join(dir, "bench-seal-tap")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			b.Fatal(err)
		}
		openPath := filepath.Join(taskDir, "mysql-bin.000001.open.e1")
		if err := os.WriteFile(openPath, buf, 0o644); err != nil {
			b.Fatal(err)
		}
		// Simulate write-time tap populated as events streamed in before rotate.
		tap := newSegmentStreamTapForUpload("mysql-bin.000001", true)
		for _, raw := range tapEvents {
			tap.observeBytes(raw)
		}
		runner := NewMySQLRunner(dir, WithFileMetaStore(&takeoverCatalog{}))
		task := tasks.Task{ID: "bench-seal-tap", ClusterKey: "bench-cluster", Epoch: 1}
		now := time.Now()
		b.StartTimer()
		if _, err := runner.sealLocalFileWithTap(context.Background(), task, benchSourceUUID, openPath, 4, lastPos, now, now, tap); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
	}
}

// TestSustainedMultiSegmentIngest_AsyncAndSemiSync proves end-to-end sustained
// high-TPS ingestion across multiple real 64 MiB rotations with write-time tap
// sealing, async S3 upload enqueue/drain, write-fence enforcement, and complete
// CRC32 + SHA-256 + GTID coverage verification (zero missing or corrupt events)
// for both Async and Batched Semi-Sync (MySQL 8.0 continuous sequence numbers).
func TestSustainedMultiSegmentIngest_AsyncAndSemiSync(t *testing.T) {
	const (
		totalTxns   = 100000
		segmentSize = uint32(64 << 20)
	)
	if testing.Short() {
		t.Skip("skipping 100k-txn multi-segment stress test in -short mode")
	}
	events := buildBenchStream(totalTxns, 1650, segmentSize)
	var totalBytes int64
	for i := range events {
		totalBytes += int64(len(events[i].raw))
	}

	for _, tc := range []struct {
		name     string
		semiSync bool
		inflight int
	}{
		{name: "async", semiSync: false, inflight: 1},
		{name: "semisync_gc512", semiSync: true, inflight: 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			doneCh := make(chan struct{})
			srv := startMockMySQLDumpServer(t, events, tc.semiSync, tc.inflight, nil)
			srv.continuousSeq = true
			go func() {
				select {
				case <-doneCh:
					cancel()
				case <-ctx.Done():
				}
			}()

			dataDir := t.TempDir()
			catalog := &takeoverCatalog{}
			cpStore := &fakeRunnerCheckpointStore{}
			var uploadedCount atomic.Int64
			fence := tasks.NewLeaseClock()
			fence.Confirm("sustained-1", 1, time.Now(), 5*time.Minute)

			runner := NewMySQLRunner(
				dataDir,
				WithCheckpointStore(cpStore),
				WithFileMetaStore(catalog),
				WithWriteFence(fence),
				WithProgressReporter(&benchProgressReporter{caughtUp: doneCh}),
				WithSealedHandler(func(_ context.Context, _ tasks.BinlogFile) error {
					uploadedCount.Add(1)
					return nil
				}, "bench-prefix"),
			)
			runner.fetcher = &fakeSourceMetaFetcher{
				status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
				serverUUID: benchSourceUUID,
			}
			runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }

			task := tasks.Task{
				ID:            "sustained-1",
				ClusterKey:    "bench-cluster",
				OwnerWorkerID: "worker-bench",
				Epoch:         1,
				Source: tasks.SourceConfig{
					Host:     "127.0.0.1",
					Port:     uint16(srv.port()),
					User:     "repl",
					Flavor:   "mysql",
					SemiSync: tc.semiSync,
				},
				Start: tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
			}

			started := time.Now()
			if err := runner.Run(ctx, task); err != nil {
				t.Fatalf("Run: %v", err)
			}
			elapsed := time.Since(started)
			tps := float64(totalTxns) / elapsed.Seconds()
			mibps := float64(totalBytes) / (1024 * 1024) / elapsed.Seconds()
			t.Logf("%s: %d txns (%.1f MiB) across rotations in %s => %.0f txns/s (%.1f MiB/s), uploads=%d acks=%d",
				tc.name, totalTxns, float64(totalBytes)/(1024*1024), elapsed.Round(time.Millisecond), tps, mibps, uploadedCount.Load(), srv.ackPackets.Load())

			if tc.semiSync {
				if got := srv.ackedTxns.Load(); got != totalTxns {
					t.Fatalf("ackedTxns = %d, want %d", got, totalTxns)
				}
				if got := srv.nonZeroSeqs.Load(); got != 0 {
					t.Fatalf("non-zero ACK seqs = %d", got)
				}
			}

			if uploadedCount.Load() < 2 {
				t.Fatalf("expected >=2 rotated sealed uploads, got %d", uploadedCount.Load())
			}

			// Verify every sealed segment's disk SHA-256 matches catalog + .seal-sha256 ledger.
			taskDir := filepath.Join(dataDir, task.ID)
			ledgerSums, err := binlog.LoadSealSums(taskDir)
			if err != nil {
				t.Fatalf("LoadSealSums: %v", err)
			}
			var totalGTIDEvents int
			catalog.mu.Lock()
			rows := append([]tasks.BinlogFile(nil), catalog.rows...)
			catalog.mu.Unlock()
			for _, row := range rows {
				if row.State != "SEALED" {
					continue
				}
				facts, err := binlog.ReadSealFacts(row.FilePath)
				if err != nil {
					t.Fatalf("ReadSealFacts(%s): %v", row.FilePath, err)
				}
				if facts.SHA256 != row.SHA256 {
					t.Fatalf("%s SHA256 mismatch: disk=%s catalog=%s", row.FileName, facts.SHA256, row.SHA256)
				}
				if ls, ok := ledgerSums[filepath.Base(row.FilePath)]; !ok || ls.SHA256 != facts.SHA256 {
					t.Fatalf("%s missing or mismatched in .seal-sha256: %+v", row.FileName, ls)
				}
				sum, _, _, _, err := binlog.ReadWindowSummaryAt(row.FilePath, true)
				if err != nil {
					t.Fatalf("ReadWindowSummaryAt(%s): %v", row.FilePath, err)
				}
				totalGTIDEvents += sum.EventCount
			}
			// Include trailing open segment GTIDs.
			entries, err := os.ReadDir(taskDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				named, ok := binlog.ClassifySegment(e.Name())
				if !ok || !named.Open {
					continue
				}
				sum, _, _, _, err := binlog.ReadWindowSummaryAt(filepath.Join(taskDir, e.Name()), false)
				if err != nil {
					t.Fatalf("ReadWindowSummaryAt(open %s): %v", e.Name(), err)
				}
				totalGTIDEvents += sum.EventCount
			}
			if totalGTIDEvents != totalTxns {
				t.Fatalf("total stored GTID events = %d, want %d", totalGTIDEvents, totalTxns)
			}
		})
	}
}

func BenchmarkWireIngest_Sustained100k_MultiRotate(b *testing.B) {
	events := buildBenchStream(100000, 1650, 64<<20)
	var totalBytes int64
	for i := range events {
		totalBytes += int64(len(events[i].raw))
	}
	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		doneCh := make(chan struct{})
		srv := startMockMySQLDumpServer(b, events, false, 1, nil)
		go func() {
			select {
			case <-doneCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		dataDir := b.TempDir()
		runner := NewMySQLRunner(
			dataDir,
			WithProgressReporter(&benchProgressReporter{caughtUp: doneCh}),
			WithFileMetaStore(&takeoverCatalog{}),
			WithSealedHandler(func(_ context.Context, _ tasks.BinlogFile) error {
				return nil
			}, "bench-prefix"),
		)
		runner.fetcher = &fakeSourceMetaFetcher{
			status:     MasterStatus{File: "mysql-bin.000001", Pos: 4},
			serverUUID: benchSourceUUID,
		}
		runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }
		task := tasks.Task{
			ID:         "bench-100k",
			ClusterKey: "bench-cluster",
			Epoch:      1,
			Source:     tasks.SourceConfig{Host: "127.0.0.1", Port: uint16(srv.port()), User: "repl", Flavor: "mysql"},
			Start:      tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
		}
		start := time.Now()
		if err := runner.Run(ctx, task); err != nil {
			b.Fatalf("Run: %v", err)
		}
		elapsed := time.Since(start)
		b.ReportMetric(100000.0/elapsed.Seconds(), "txns/s")
		b.ReportMetric(float64(totalBytes)/(1024*1024)/elapsed.Seconds(), "MiB/s")
	}
}
