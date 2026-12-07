package replication

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// TestClassifySourceError_TreatsErrBadConnAndDNSAsSourceUnreachable verifies
// that go-mysql's ErrBadConn wrapper and DNS lookup failures stay retryable
// SOURCE_UNREACHABLE errors so in-run reconnects actually fire instead of
// dropping the task out of RUNNING.
func TestClassifySourceError_TreatsErrBadConnAndDNSAsSourceUnreachable(t *testing.T) {
	wrappedBadConn := fmt.Errorf("read packet: %w", gomysql.ErrBadConn)
	if got := classifySourceError(wrappedBadConn); !tasks.IsSourceUnreachable(got) {
		t.Fatalf("classifySourceError(ErrBadConn) = %v, want SOURCE_UNREACHABLE", got)
	}
	dnsErr := &net.DNSError{Err: "no such host", Name: "mysql.invalid"}
	if got := classifySourceError(dnsErr); !tasks.IsSourceUnreachable(got) {
		t.Fatalf("classifySourceError(DNSError) = %v, want SOURCE_UNREACHABLE", got)
	}
}

// TestExecutedGTID_ConcurrentNoteAndCurrentRaceFree verifies that semi-sync's
// concurrent callback goroutine mutating executedGTID while the main loop reads
// current() cannot race on the underlying go-mysql GTIDSet map.
func TestExecutedGTID_ConcurrentNoteAndCurrentRaceFree(t *testing.T) {
	const u = "edd5a29b-f089-11f1-b28e-aa5da959b20d"
	ex := newExecutedGTID(gomysql.MySQLFlavor, u+":1-5")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 6; i <= 100; i++ {
			ev := &goreplication.BinlogEvent{
				Header: &goreplication.EventHeader{EventType: goreplication.XID_EVENT},
			}
			ex.note(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = ex.current()
			_ = ex.contains(u + ":1")
		}
	}()
	wg.Wait()
}

// TestTxnBoundary_MariaDBGTIDStartsTransactionWithoutBegin verifies that a
// statement query immediately after MARIADB_GTID_EVENT does not prematurely
// report a transaction commit boundary.
func TestTxnBoundary_MariaDBGTIDStartsTransactionWithoutBegin(t *testing.T) {
	var b txnBoundary
	now := time.Unix(1700000000, 0)
	gtidEv := &goreplication.BinlogEvent{Header: &goreplication.EventHeader{EventType: goreplication.MARIADB_GTID_EVENT}}
	if b.observe(gtidEv, nil, now) {
		t.Fatal("MARIADB_GTID_EVENT must open transaction")
	}
	dmlEv := &goreplication.BinlogEvent{
		Header: &goreplication.EventHeader{EventType: goreplication.QUERY_EVENT},
		Event:  &goreplication.QueryEvent{Query: []byte("INSERT INTO t VALUES (1)")},
	}
	if b.observe(dmlEv, nil, now) {
		t.Fatal("SBR DML inside MariaDB GTID transaction prematurely reported commit boundary")
	}
	commitEv := &goreplication.BinlogEvent{
		Header: &goreplication.EventHeader{EventType: goreplication.QUERY_EVENT},
		Event:  &goreplication.QueryEvent{Query: []byte("COMMIT")},
	}
	if !b.observe(commitEv, nil, now) {
		t.Fatal("COMMIT must close transaction boundary")
	}
}
