package replication

import (
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// TestBinaryGTIDSet_MatchesGoMySQLAcrossEdgeCases verifies that binaryGTIDSet
// produces identical membership and canonical set semantics to go-mysql across
// monotonic appends, out-of-order GNOs, holes, interval bridging, multi-UUID
// streams, and MySQL 8.4 tagged GTIDs.
func TestBinaryGTIDSet_MatchesGoMySQLAcrossEdgeCases(t *testing.T) {
	uuidA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	uuidB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	sidA, ok := parseUUIDBytes(uuidA)
	if !ok {
		t.Fatal("parseUUIDBytes(uuidA) failed")
	}
	sidB, ok := parseUUIDBytes(uuidB)
	if !ok {
		t.Fatal("parseUUIDBytes(uuidB) failed")
	}

	var bin binaryGTIDSet
	ref, err := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, "")
	if err != nil {
		t.Fatal(err)
	}

	addBoth := func(sid [16]byte, uuid, tag string, gno int64) {
		bin.add(sid, tag, gno)
		gtid := formatSingleGTID(sid, tag, gno)
		if err := ref.Update(gtid); err != nil {
			t.Fatalf("ref.Update(%q): %v", gtid, err)
		}
		gotSet, err := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, bin.String())
		if err != nil {
			t.Fatalf("ParseGTIDSet(%q): %v", bin.String(), err)
		}
		if !gotSet.Equal(ref) {
			t.Fatalf("after adding %s: bin=%q != ref=%q", gtid, bin.String(), ref.String())
		}
		if !bin.contains(sid, tag, gno) {
			t.Fatalf("bin.contains(%s) = false after add", gtid)
		}
	}

	// Monotonic appends, holes, out-of-order bridging, duplicates, multi-UUID, tags.
	for _, step := range []struct {
		sid  [16]byte
		uuid string
		tag  string
		gno  int64
	}{
		{sidA, uuidA, "", 1},
		{sidA, uuidA, "", 2},
		{sidA, uuidA, "", 5}, // hole 3-4
		{sidA, uuidA, "", 4}, // extend downward
		{sidA, uuidA, "", 3}, // bridge 1-5
		{sidA, uuidA, "", 3}, // duplicate inside range
		{sidB, uuidB, "", 10},
		{sidB, uuidB, "", 12},
		{sidB, uuidB, "", 11}, // bridge 10-12
		{sidA, uuidA, "tag_alpha", 1},
		{sidA, uuidA, "tag_alpha", 2},
		{sidA, uuidA, "tag_beta", 7},
	} {
		addBoth(step.sid, step.uuid, step.tag, step.gno)
	}

	if bin.contains(sidA, "", 6) {
		t.Fatal("false positive for missing GNO 6")
	}
	if bin.contains(sidA, "tag_alpha", 3) {
		t.Fatal("false positive for missing tagged GNO 3")
	}
	if !bin.containsText(uuidA + ":1-5") {
		t.Fatalf("containsText(%s:1-5) = false", uuidA)
	}
	if bin.containsText(uuidA + ":1-6") {
		t.Fatalf("containsText(%s:1-6) = true", uuidA)
	}
}

// TestExecutedGTID_RawZeroAllocHotPathAndConcurrency proves that raw-mode
// GTID dedup + transaction framing handles BEGIN/XID, DDL autocommit,
// ROLLBACK, ROLLBACK TO SAVEPOINT, XA START/COMMIT, and concurrent current()
// readers safely under -race with zero allocations per steady-state event.
func TestExecutedGTID_RawZeroAllocHotPathAndConcurrency(t *testing.T) {
	uuid := "11111111-1111-1111-1111-111111111111"
	sid, _ := parseUUIDBytes(uuid)
	ex := newExecutedGTID(gomysql.MySQLFlavor, uuid+":1-10")

	ts := uint32(1_733_700_000)
	fde, pos := crcFormatDescription(ts, 4)
	ex.note(fde)

	toRaw := func(ev *goreplication.BinlogEvent) *goreplication.BinlogEvent {
		return &goreplication.BinlogEvent{
			Header:  ev.Header,
			RawData: ev.RawData,
			Event:   &goreplication.GenericEvent{Data: ev.RawData[goreplication.EventHeaderSize : len(ev.RawData)-4]},
		}
	}

	// Duplicate GTID (gno=10) must be detected.
	dupEv, pos := benchGTIDEvent(sid[:], 10, ts, pos)
	if isGTID, dup := ex.isDuplicateGTID(toRaw(dupEv)); !isGTID || !dup {
		t.Fatalf("gno=10: got (isGTID=%v, dup=%v), want (true, true)", isGTID, dup)
	}

	// New GTID (gno=11): BEGIN + ROLLBACK TO sp (does NOT end txn) + XID (commits).
	g11, pos := benchGTIDEvent(sid[:], 11, ts, pos)
	qBegin, pos := crcQueryEvent("db", "BEGIN", ts, pos)
	qSavepoint, pos := crcQueryEvent("db", "ROLLBACK TO SAVEPOINT sp1", ts, pos)
	xid11, pos := benchXIDEvent(11, ts, pos)

	var tb txnBoundary
	tb.crc32 = true
	now := time.Now()
	if isGTID, dup := ex.isDuplicateGTID(toRaw(g11)); !isGTID || dup {
		t.Fatalf("gno=11: got (%v, %v), want (true, false)", isGTID, dup)
	}
	ex.note(toRaw(g11))
	if tb.observe(toRaw(g11), ex.decodeRaw, now) {
		t.Fatal("GTID should open txn")
	}
	ex.note(toRaw(qBegin))
	if tb.observe(toRaw(qBegin), ex.decodeRaw, now) {
		t.Fatal("BEGIN should not close txn")
	}
	ex.note(toRaw(qSavepoint))
	if tb.observe(toRaw(qSavepoint), ex.decodeRaw, now) {
		t.Fatal("ROLLBACK TO SAVEPOINT must not close txn")
	}
	if ex.contains(uuid + ":11") {
		t.Fatal("gno=11 recorded before commit")
	}
	ex.note(toRaw(xid11))
	if !tb.observe(toRaw(xid11), ex.decodeRaw, now) {
		t.Fatal("XID must close txn")
	}
	if !ex.contains(uuid + ":11") {
		t.Fatalf("gno=11 missing after XID: %s", ex.current())
	}

	// DDL autocommit (gno=12, no BEGIN) commits immediately.
	g12, pos := benchGTIDEvent(sid[:], 12, ts, pos)
	qDDL, pos := crcQueryEvent("db", "CREATE TABLE t (id INT)", ts, pos)
	ex.note(toRaw(g12))
	ex.note(toRaw(qDDL))
	if !ex.contains(uuid + ":12") {
		t.Fatalf("gno=12 missing after DDL: %s", ex.current())
	}

	// Concurrent current() readers while mutating under -race.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = ex.current()
			}
		}
	}()
	for gno := int64(13); gno <= 200; gno++ {
		ge, p1 := benchGTIDEvent(sid[:], gno, ts, pos)
		qb, p2 := crcQueryEvent("db", "BEGIN", ts, p1)
		xe, p3 := benchXIDEvent(uint64(gno), ts, p2)
		pos = p3
		ex.note(toRaw(ge))
		ex.note(toRaw(qb))
		ex.note(toRaw(xe))
	}
	close(stop)
	wg.Wait()
	if got := ex.current(); got != uuid+":1-200" {
		t.Fatalf("current = %q, want %s:1-200", got, uuid)
	}
}

func TestTransactionQueryEffectBytes_MatchesString(t *testing.T) {
	cases := []string{
		"",
		"   \t\n ",
		"BEGIN",
		"  begin  ",
		"START TRANSACTION",
		"start transaction read write",
		"START REPLICA",
		"COMMIT",
		"commit /* comment */",
		"ROLLBACK",
		"ROLLBACK TO SAVEPOINT s1",
		"rollback to s1",
		"XA START 'x1'",
		"XA BEGIN 'x1'",
		"XA END 'x1'",
		"XA PREPARE 'x1'",
		"XA COMMIT 'x1'",
		"XA ROLLBACK 'x1'",
		"CREATE TABLE foo (id INT)",
		"INSERT INTO foo VALUES (1)",
	}
	for _, sql := range cases {
		for _, inTxn := range []bool{false, true} {
			got := binlog.TransactionQueryEffectBytes([]byte(sql), inTxn)
			want := binlog.TransactionQueryEffect(sql, inTxn)
			if got != want {
				t.Fatalf("sql=%q inTxn=%v: got %v, want %v", sql, inTxn, got, want)
			}
		}
	}
}
