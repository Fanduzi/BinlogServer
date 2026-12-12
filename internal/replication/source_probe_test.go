package replication

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
)

type probeMockServer struct {
	ln                net.Listener
	accepts           atomic.Int32
	failMasterStatus  bool
	onDumpStart       func()
	events            []benchRawEvent
	masterFile        string
	masterPos         string
	serverUUID        string
	serverVersionText string
}

func startProbeMockServer(t *testing.T, events []benchRawEvent, onDumpStart func()) *probeMockServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe mock: %v", err)
	}
	s := &probeMockServer{
		ln:                ln,
		events:            events,
		onDumpStart:       onDumpStart,
		masterFile:        "mysql-bin.000001",
		masterPos:         "4",
		serverUUID:        benchSourceUUID,
		serverVersionText: "8.0.36",
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepts.Add(1)
			go s.serve(c)
		}
	}()
	t.Cleanup(func() {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Logf("close probe mock: %v", err)
		}
	})
	return s
}

func (s *probeMockServer) port() uint16 {
	return uint16(s.ln.Addr().(*net.TCPAddr).Port)
}

func (s *probeMockServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReaderSize(conn, 64<<10)
	bw := bufio.NewWriterSize(conn, 64<<10)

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
			if err := s.handleQuery(bw, q); err != nil {
				return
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
			if s.onDumpStart != nil {
				s.onDumpStart()
			}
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

func (s *probeMockServer) handleQuery(bw *bufio.Writer, q string) error {
	switch {
	case strings.Contains(q, "'LOG_BIN'"):
		return writeTwoColResultSet(bw, "Variable_name", "Value", [][2]string{{"log_bin", "ON"}})
	case strings.Contains(q, "'SERVER_UUID'"):
		return writeTwoColResultSet(bw, "Variable_name", "Value", [][2]string{{"server_uuid", s.serverUUID}})
	case strings.Contains(q, "'SERVER_ID'"):
		return writeTwoColResultSet(bw, "Variable_name", "Value", [][2]string{{"server_id", "101"}})
	case strings.Contains(q, "'GTID_DOMAIN_ID'"):
		return writeTwoColResultSet(bw, "Variable_name", "Value", nil)
	case strings.Contains(q, "BINLOG_CHECKSUM") && strings.HasPrefix(q, "SHOW"):
		return writeTwoColResultSet(bw, "Variable_name", "Value", [][2]string{{"binlog_checksum", "CRC32"}})
	case strings.HasPrefix(q, "SELECT VERSION()"):
		return writeResultSet(bw, []string{"VERSION()"}, [][]string{{s.serverVersionText}})
	case strings.HasPrefix(q, "SHOW MASTER STATUS") || strings.HasPrefix(q, "SHOW BINARY LOG STATUS"):
		if s.failMasterStatus {
			return writeMySQLErr(bw, 1, 1227, "Access denied; you need REPLICATION CLIENT privilege")
		}
		return writeResultSet(
			bw,
			[]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"},
			[][]string{{s.masterFile, s.masterPos, "", "", s.serverUUID + ":1-5"}},
		)
	default:
		return writeMySQLOK(bw, 1)
	}
}

func writeResultSet(bw *bufio.Writer, cols []string, rows [][]string) error {
	seq := byte(1)
	if err := writeMySQLPacket(bw, seq, []byte{byte(len(cols))}); err != nil {
		return err
	}
	seq++
	for _, col := range cols {
		if err := writeColDef(bw, seq, col); err != nil {
			return err
		}
		seq++
	}
	if err := writeMySQLPacket(bw, seq, []byte{0xfe, 0x00, 0x00, 0x02, 0x00}); err != nil {
		return err
	}
	seq++
	for _, r := range rows {
		var p []byte
		for _, cell := range r {
			p = writeLenEncStr(p, cell)
		}
		if err := writeMySQLPacket(bw, seq, p); err != nil {
			return err
		}
		seq++
	}
	return writeMySQLPacket(bw, seq, []byte{0xfe, 0x00, 0x00, 0x02, 0x00})
}

func writeMySQLErr(bw *bufio.Writer, seq byte, code uint16, msg string) error {
	var p []byte
	p = append(p, 0xff)
	p = binary.LittleEndian.AppendUint16(p, code)
	p = append(p, '#')
	p = append(p, "42000"...)
	p = append(p, msg...)
	return writeMySQLPacket(bw, seq, p)
}

// TestMySQLRunnerStart_BoundsSourceTCPConnections proves that starting a task
// in either LATEST or FILE_POS mode opens at most 2 TCP connections to the
// source (1 shared read-only probe + 1 binlog dump), instead of opening
// separate connections for server_uuid, SHOW MASTER STATUS, and at-tip checks.
func TestMySQLRunnerStart_BoundsSourceTCPConnections(t *testing.T) {
	for _, tc := range []struct {
		name             string
		start            tasks.StartConfig
		failMasterStatus bool
		wantAtTip        bool
	}{
		{
			name:      "LATEST start uses 1 probe + 1 dump",
			start:     tasks.StartConfig{Mode: tasks.StartModeLatest},
			wantAtTip: true,
		},
		{
			name:      "FILE_POS start reuses probe master status for at-tip check",
			start:     tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
			wantAtTip: true,
		},
		{
			name:             "FILE_POS start tolerates master status error without extra dial",
			start:            tasks.StartConfig{Mode: tasks.StartModeFilePos, File: "mysql-bin.000001", Pos: 4},
			failMasterStatus: true,
			wantAtTip:        false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			srv := startProbeMockServer(t, nil, func() { cancel() })
			srv.failMasterStatus = tc.failMasterStatus

			reporter := &fakeRunnerProgressReporter{}
			runner := NewMySQLRunner(
				t.TempDir(),
				WithCheckpointStore(&fakeRunnerCheckpointStore{}),
				WithProgressReporter(reporter),
			)
			// Isolate start connection count from stop-time KILL cleanup.
			runner.killDump = func(tasks.SourceConfig, uint32) error { return nil }

			task := tasks.Task{
				ID:         "probe-conn-bound",
				ClusterKey: "cluster-probe",
				Epoch:      1,
				Source: tasks.SourceConfig{
					Host:     "127.0.0.1",
					Port:     srv.port(),
					User:     "repl",
					Password: "pw",
					Flavor:   "mysql",
					ServerID: 9201,
				},
				Start: tc.start,
			}

			if err := runner.Run(ctx, task); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := srv.accepts.Load(); got != 2 {
				t.Fatalf("source TCP connections on start = %d, want 2 (1 probe + 1 dump)", got)
			}
			gotAtTip := len(reporter.reports) > 0 && reporter.reports[0].atTip
			if gotAtTip != tc.wantAtTip {
				t.Fatalf("initial atTip=%v (reports=%+v), want %v", gotAtTip, reporter.reports, tc.wantAtTip)
			}
		})
	}
}
