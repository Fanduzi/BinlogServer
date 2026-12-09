package replication

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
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
	body = append(body, 2)    // column_count = 2
	body = append(body, 3, 15) // MYSQL_TYPE_LONG, MYSQL_TYPE_VARCHAR
	body = append(body, 2, 0, 1) // metadata len=2, varchar max=256
	body = append(body, 0)    // null bitmap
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

// mockMySQLDumpServer speaks real MySQL v10 wire protocol over loopback TCP
// for wire-speed Async and Semi-Sync (with configurable group-commit inflight window) benchmarks.
type mockMySQLDumpServer struct {
	ln             net.Listener
	semiSync       bool
	inflightWindow int // max un-ACKed commits in flight (semiSync only; <=0 means 1)
	events         []benchRawEvent
	onStreamDone   func()

	ackPackets atomic.Int64
	ackedTxns  atomic.Int64
	streamErr  atomic.Pointer[error]
}

func startMockMySQLDumpServer(tb testing.TB, events []benchRawEvent, semiSync bool, inflightWindow int, onDone func()) *mockMySQLDumpServer {
	tb.Helper()
	if inflightWindow <= 0 {
		inflightWindow = 1
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen mock mysql: %v", err)
	}
	s := &mockMySQLDumpServer{
		ln:             ln,
		semiSync:       semiSync,
		inflightWindow: inflightWindow,
		events:         events,
		onStreamDone:   onDone,
	}
	go s.acceptLoop()
	tb.Cleanup(func() {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			tb.Logf("close mock mysql listener: %v", err)
		}
	})
	return s
}

func (s *mockMySQLDumpServer) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *mockMySQLDumpServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(conn)
	}
}

func (s *mockMySQLDumpServer) serveConn(conn net.Conn) {
	defer func() {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return
		}
	}()
	if tc, ok := conn.(*net.TCPConn); ok {
		if err := tc.SetNoDelay(true); err != nil {
			return
		}
		if err := tc.SetWriteBuffer(4 << 20); err != nil {
			return
		}
		if err := tc.SetReadBuffer(1 << 20); err != nil {
			return
		}
	}
	br := bufio.NewReaderSize(conn, 256<<10)
	bw := bufio.NewWriterSize(conn, 1<<20)

	if err := writeMySQLGreeting(bw); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}
	// Read client HandshakeResponse41.
	if _, _, err := readMySQLPacket(br); err != nil {
		return
	}
	// Send OK (seq=2).
	if err := writeMySQLOK(bw, 2); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}

	semiSyncRequested := false
	for {
		payload, _, err := readMySQLPacket(br)
		if err != nil {
			return
		}
		if len(payload) == 0 {
			return
		}
		switch payload[0] {
		case gomysql.COM_QUIT:
			return
		case gomysql.COM_QUERY:
			q := strings.ToUpper(strings.TrimSpace(string(payload[1:])))
			switch {
			case strings.Contains(q, "BINLOG_CHECKSUM") && strings.HasPrefix(q, "SHOW"):
				if err := writeTwoColResultSet(bw, "Variable_name", "Value", [][2]string{{"binlog_checksum", "CRC32"}}); err != nil {
					return
				}
			case strings.Contains(q, "RPL_SEMI_SYNC") && strings.HasPrefix(q, "SHOW"):
				var rows [][2]string
				if s.semiSync {
					rows = [][2]string{{"rpl_semi_sync_source_enabled", "ON"}}
				}
				if err := writeTwoColResultSet(bw, "Variable_name", "Value", rows); err != nil {
					return
				}
			default:
				if strings.Contains(q, "RPL_SEMI_SYNC_SLAVE") || strings.Contains(q, "RPL_SEMI_SYNC_REPLICA") {
					semiSyncRequested = true
				}
				if err := writeMySQLOK(bw, 1); err != nil {
					return
				}
			}
			if err := bw.Flush(); err != nil {
				return
			}
		case gomysql.COM_REGISTER_SLAVE:
			if err := writeMySQLOK(bw, 1); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
		case gomysql.COM_BINLOG_DUMP, gomysql.COM_BINLOG_DUMP_GTID:
			s.streamEvents(br, bw, s.semiSync && semiSyncRequested)
			return
		default:
			if err := writeMySQLOK(bw, 1); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}
}

type sentCommitPos struct {
	file string
	pos  uint32
}

func (s *mockMySQLDumpServer) streamEvents(br *bufio.Reader, bw *bufio.Writer, semiSync bool) {
	var (
		mu         sync.Mutex
		cond       = sync.NewCond(&mu)
		sent       []sentCommitPos
		ackedIdx   int
		readerDone bool
		readerErr  error
	)
	if semiSync {
		go func() {
			for {
				pkt, _, err := readMySQLPacket(br)
				if err != nil {
					mu.Lock()
					readerDone = true
					readerErr = err
					cond.Broadcast()
					mu.Unlock()
					return
				}
				if len(pkt) < 9 || pkt[0] != goreplication.SemiSyncIndicator {
					continue
				}
				ackPos := uint32(binary.LittleEndian.Uint64(pkt[1:9]))
				ackFile := string(pkt[9:])
				s.ackPackets.Add(1)
				mu.Lock()
				for ackedIdx < len(sent) {
					c := sent[ackedIdx]
					if c.file < ackFile || (c.file == ackFile && c.pos <= ackPos) {
						ackedIdx++
						s.ackedTxns.Add(1)
						continue
					}
					break
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}

	seq := byte(1)
	var header [7]byte
	for i := range s.events {
		ev := &s.events[i]
		if semiSync && ev.isCommit {
			mu.Lock()
			for len(sent)-ackedIdx >= s.inflightWindow && !readerDone {
				mu.Unlock()
				if err := bw.Flush(); err != nil {
					return
				}
				mu.Lock()
				if len(sent)-ackedIdx >= s.inflightWindow && !readerDone {
					cond.Wait()
				}
			}
			if readerDone {
				errCopy := readerErr
				mu.Unlock()
				if errCopy != nil {
					s.streamErr.Store(&errCopy)
				}
				return
			}
			sent = append(sent, sentCommitPos{file: ev.fileName, pos: ev.endPos})
			mu.Unlock()
		}

		prefixLen := 1
		if semiSync {
			prefixLen = 3
		}
		pktLen := len(ev.raw) + prefixLen
		header[0] = byte(pktLen)
		header[1] = byte(pktLen >> 8)
		header[2] = byte(pktLen >> 16)
		header[3] = seq
		seq++
		header[4] = gomysql.OK_HEADER
		if semiSync {
			header[5] = goreplication.SemiSyncIndicator
			if ev.isCommit {
				header[6] = 0x01
			} else {
				header[6] = 0x00
			}
		}
		if _, err := bw.Write(header[:4+prefixLen]); err != nil {
			return
		}
		if _, err := bw.Write(ev.raw); err != nil {
			return
		}
		if semiSync && ev.isCommit {
			// go-mysql v1.16.0 resets its shared packet Sequence to 0->1 inside
			// replySemiSyncACK; match that sequence boundary after needACK=1
			// so baseline benchmarks run cleanly under go-mysql before Phase 2.
			seq = 1
			// Flush immediately when inflightWindow == 1 (serial semi-sync) so the client sees the event right away.
			if s.inflightWindow == 1 {
				if err := bw.Flush(); err != nil {
					return
				}
			}
		}
	}
	if err := bw.Flush(); err != nil {
		return
	}
	if semiSync {
		mu.Lock()
		for ackedIdx < len(sent) && !readerDone {
			cond.Wait()
		}
		mu.Unlock()
	}
	// Send a trailing heartbeat so async mode flushes any held checkpoint before cancel.
	lastFile := "mysql-bin.000001"
	lastPos := uint32(4)
	if len(s.events) > 0 {
		lastFile = s.events[len(s.events)-1].fileName
		lastPos = s.events[len(s.events)-1].endPos
	}
	hbRaw := buildBenchHeartbeat(lastFile, lastPos)
	prefixLen := 1
	if semiSync {
		prefixLen = 3
	}
	pktLen := len(hbRaw) + prefixLen
	header[0] = byte(pktLen)
	header[1] = byte(pktLen >> 8)
	header[2] = byte(pktLen >> 16)
	header[3] = seq
	header[4] = gomysql.OK_HEADER
	header[5] = goreplication.SemiSyncIndicator
	header[6] = 0x00
	if _, err := bw.Write(header[:4+prefixLen]); err != nil {
		return
	}
	if _, err := bw.Write(hbRaw); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}
	if s.onStreamDone != nil {
		s.onStreamDone()
	}
}

func buildBenchHeartbeat(fileName string, pos uint32) []byte {
	body := []byte(fileName)
	size := uint32(goreplication.EventHeaderSize + len(body) + 4)
	raw := make([]byte, size)
	raw[4] = byte(goreplication.HEARTBEAT_EVENT)
	binary.LittleEndian.PutUint32(raw[5:9], 1)
	binary.LittleEndian.PutUint32(raw[9:13], size)
	binary.LittleEndian.PutUint32(raw[13:17], pos)
	copy(raw[goreplication.EventHeaderSize:], body)
	binary.LittleEndian.PutUint32(raw[len(raw)-4:], crc32.ChecksumIEEE(raw[:len(raw)-4]))
	return raw
}

func readMySQLPacket(br *bufio.Reader) ([]byte, byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, 0, err
	}
	length := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, 0, err
	}
	return payload, hdr[3], nil
}

func writeMySQLPacket(bw *bufio.Writer, seq byte, payload []byte) error {
	var hdr [4]byte
	n := len(payload)
	hdr[0] = byte(n)
	hdr[1] = byte(n >> 8)
	hdr[2] = byte(n >> 16)
	hdr[3] = seq
	if _, err := bw.Write(hdr[:]); err != nil {
		return err
	}
	_, err := bw.Write(payload)
	return err
}

func writeMySQLGreeting(bw *bufio.Writer) error {
	var p []byte
	p = append(p, 0x0a)
	p = append(p, "8.0.36-bench"...)
	p = append(p, 0)
	p = binary.LittleEndian.AppendUint32(p, 42) // conn id
	p = append(p, "12345678"...)                // scramble part 1 (8B)
	p = append(p, 0)
	p = binary.LittleEndian.AppendUint16(p, 0xa201) // cap lower: LONG_PASS|PROTO41|TXN|SECURE_CONN
	p = append(p, 0x21)                             // charset utf8
	p = binary.LittleEndian.AppendUint16(p, 0x0002) // status autocommit
	p = binary.LittleEndian.AppendUint16(p, 0x0008) // cap upper: PLUGIN_AUTH
	p = append(p, 21)                               // auth plugin data len
	p = append(p, make([]byte, 10)...)              // reserved
	p = append(p, "abcdefghijkl"...)                // scramble part 2 (12B)
	p = append(p, 0)
	p = append(p, "mysql_native_password"...)
	p = append(p, 0)
	return writeMySQLPacket(bw, 0, p)
}

func writeMySQLOK(bw *bufio.Writer, seq byte) error {
	return writeMySQLPacket(bw, seq, []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00})
}

func writeLenEncStr(dst []byte, s string) []byte {
	dst = append(dst, byte(len(s)))
	return append(dst, s...)
}

func writeColDef(bw *bufio.Writer, seq byte, name string) error {
	var p []byte
	p = writeLenEncStr(p, "def")
	p = writeLenEncStr(p, "")
	p = writeLenEncStr(p, "")
	p = writeLenEncStr(p, "")
	p = writeLenEncStr(p, name)
	p = writeLenEncStr(p, name)
	p = append(p, 0x0c)                             // fixed length fields len
	p = binary.LittleEndian.AppendUint16(p, 0x21)   // charset
	p = binary.LittleEndian.AppendUint32(p, 255)    // column len
	p = append(p, gomysql.MYSQL_TYPE_VAR_STRING)    // type
	p = binary.LittleEndian.AppendUint16(p, 0)      // flags
	p = append(p, 0)                                // decimals
	p = append(p, 0, 0)                             // filler
	return writeMySQLPacket(bw, seq, p)
}

func writeTwoColResultSet(bw *bufio.Writer, col1, col2 string, rows [][2]string) error {
	seq := byte(1)
	if err := writeMySQLPacket(bw, seq, []byte{2}); err != nil {
		return err
	}
	seq++
	if err := writeColDef(bw, seq, col1); err != nil {
		return err
	}
	seq++
	if err := writeColDef(bw, seq, col2); err != nil {
		return err
	}
	seq++
	if err := writeMySQLPacket(bw, seq, []byte{0xfe, 0x00, 0x00, 0x02, 0x00}); err != nil {
		return err
	}
	seq++
	for _, r := range rows {
		var p []byte
		p = writeLenEncStr(p, r[0])
		p = writeLenEncStr(p, r[1])
		if err := writeMySQLPacket(bw, seq, p); err != nil {
			return err
		}
		seq++
	}
	return writeMySQLPacket(bw, seq, []byte{0xfe, 0x00, 0x00, 0x02, 0x00})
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

func BenchmarkWireIngest_SemiSync_Serial(b *testing.B) {
	runWireIngestBench(b, true, 1, 500, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit64(b *testing.B) {
	runWireIngestBench(b, true, 64, 1000, 1650)
}

func BenchmarkWireIngest_SemiSync_GroupCommit256(b *testing.B) {
	runWireIngestBench(b, true, 256, 1000, 1650)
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
	now := time.Now()
	var (
		sinkBool bool
		sinkStr  string
	)
	for i := 0; i < b.N; i++ {
		tx := &pool[i%poolSize]
		for _, ev := range tx.evs {
			if gtid, ok := exec.peekGTID(ev); ok {
				sinkBool = exec.contains(gtid)
			}
			exec.note(ev)
			sinkBool = tb.observe(ev, exec.decodeRaw, now)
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
