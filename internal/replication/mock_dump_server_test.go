package replication

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// mockMySQLDumpServer speaks real MySQL v10 wire protocol over loopback TCP
// for wire-speed Async and Semi-Sync (with configurable group-commit inflight window) benchmarks.
type mockMySQLDumpServer struct {
	ln             net.Listener
	semiSync       bool
	continuousSeq  bool
	inflightWindow int // max un-ACKed commits in flight (semiSync only; <=0 means 1)
	events         []benchRawEvent
	holdIdle       <-chan struct{}
	onStreamDone   func()

	ackPackets  atomic.Int64
	ackedTxns   atomic.Int64
	nonZeroSeqs atomic.Int64
	streamErr   atomic.Pointer[error]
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
	if _, _, err := readMySQLPacket(br); err != nil {
		return
	}
	if err := writeMySQLOK(bw, 2); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}

	semiSyncRequested := false
	for {
		payload, _, err := readMySQLPacket(br)
		if err != nil || len(payload) == 0 {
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

type semiSyncACKTracker struct {
	mu         sync.Mutex
	cond       *sync.Cond
	sent       []sentCommitPos
	ackedIdx   int
	readerDone bool
	readerErr  error
}

func (s *mockMySQLDumpServer) readSemiSyncACKLoop(br *bufio.Reader, tr *semiSyncACKTracker) {
	for {
		pkt, ackSeq, err := readMySQLPacket(br)
		if err != nil {
			tr.mu.Lock()
			tr.readerDone = true
			tr.readerErr = err
			tr.cond.Broadcast()
			tr.mu.Unlock()
			return
		}
		if ackSeq != 0 {
			s.nonZeroSeqs.Add(1)
		}
		if len(pkt) < 9 || pkt[0] != goreplication.SemiSyncIndicator {
			continue
		}
		ackPos := uint32(binary.LittleEndian.Uint64(pkt[1:9]))
		ackFile := string(pkt[9:])
		s.ackPackets.Add(1)
		tr.mu.Lock()
		for tr.ackedIdx < len(tr.sent) {
			c := tr.sent[tr.ackedIdx]
			if c.file < ackFile || (c.file == ackFile && c.pos <= ackPos) {
				tr.ackedIdx++
				s.ackedTxns.Add(1)
				continue
			}
			break
		}
		tr.cond.Broadcast()
		tr.mu.Unlock()
	}
}

func (s *mockMySQLDumpServer) streamEvents(br *bufio.Reader, bw *bufio.Writer, semiSync bool) {
	tr := &semiSyncACKTracker{}
	tr.cond = sync.NewCond(&tr.mu)
	if semiSync {
		go s.readSemiSyncACKLoop(br, tr)
	}

	seq := byte(1)
	var header [7]byte
	for i := range s.events {
		ev := &s.events[i]
		if semiSync && ev.isCommit {
			tr.mu.Lock()
			for len(tr.sent)-tr.ackedIdx >= s.inflightWindow && !tr.readerDone {
				tr.mu.Unlock()
				if err := bw.Flush(); err != nil {
					return
				}
				tr.mu.Lock()
				if len(tr.sent)-tr.ackedIdx >= s.inflightWindow && !tr.readerDone {
					tr.cond.Wait()
				}
			}
			if tr.readerDone {
				errCopy := tr.readerErr
				tr.mu.Unlock()
				if errCopy != nil {
					s.streamErr.Store(&errCopy)
				}
				return
			}
			tr.sent = append(tr.sent, sentCommitPos{file: ev.fileName, pos: ev.endPos})
			tr.mu.Unlock()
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
			if !s.continuousSeq {
				seq = 1
			}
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
	if s.holdIdle != nil {
		<-s.holdIdle
		return
	}
	if semiSync {
		tr.mu.Lock()
		for tr.ackedIdx < len(tr.sent) && !tr.readerDone {
			tr.cond.Wait()
		}
		tr.mu.Unlock()
	}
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
	p = binary.LittleEndian.AppendUint32(p, 42)
	p = append(p, "12345678"...)
	p = append(p, 0)
	p = binary.LittleEndian.AppendUint16(p, 0xa201)
	p = append(p, 0x21)
	p = binary.LittleEndian.AppendUint16(p, 0x0002)
	p = binary.LittleEndian.AppendUint16(p, 0x0008)
	p = append(p, 21)
	p = append(p, make([]byte, 10)...)
	p = append(p, "abcdefghijkl"...)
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
	p = append(p, 0x0c)
	p = binary.LittleEndian.AppendUint16(p, 0x21)
	p = binary.LittleEndian.AppendUint32(p, 255)
	p = append(p, gomysql.MYSQL_TYPE_VAR_STRING)
	p = binary.LittleEndian.AppendUint16(p, 0)
	p = append(p, 0)
	p = append(p, 0, 0)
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
