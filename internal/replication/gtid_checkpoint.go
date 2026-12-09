package replication

import (
	"encoding/binary"
	"errors"
	"strings"
	"sync"

	"binlog_server/internal/binlog"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

// mysqlErrMasterFatalReadingBinlog is MySQL 1236, ER_MASTER_FATAL_ERROR_READING_BINLOG.
// A file/pos dump returns it when the requested binlog is gone.
const mysqlErrMasterFatalReadingBinlog uint16 = 1236

// executedGTID is the set of transactions fully flushed.
// A GTID event is pending until its commit (XID, COMMIT, or an autocommit statement)
// so a crash mid-transaction does not record a GTID the local file does not contain.
type executedGTID struct {
	mu      sync.Mutex
	flavor  string
	useBin  bool
	binSet  binaryGTIDSet
	set     gomysql.GTIDSet
	pending gomysql.GTIDSet

	hasPendingBin bool
	pendingSID    [16]byte
	pendingTag    string
	pendingGNO    int64

	inTxn bool
	// crc32 is set from the format description. RawData still carries the
	// checksum; GenericEvent.Data from go-mysql already has it removed.
	crc32 bool
}

func newExecutedGTID(flavor, seed string) *executedGTID {
	if flavor == "" {
		flavor = gomysql.MySQLFlavor
	}
	t := &executedGTID{
		flavor: flavor,
		useBin: !strings.EqualFold(flavor, gomysql.MariaDBFlavor),
	}
	t.union(seed)
	return t
}

func gtidSeed(taskGTID, storedGTID string, ok bool) string {
	if ok {
		if g := strings.TrimSpace(storedGTID); g != "" {
			return g
		}
	}
	return strings.TrimSpace(taskGTID)
}

func (t *executedGTID) current() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.useBin {
		return t.binSet.String()
	}
	if t.set == nil || t.set.IsEmpty() {
		return ""
	}
	return t.set.String()
}

// isDuplicateGTID reports whether ev is a GTID event and whether its GTID is
// already in the flushed set. The MySQL GTID_EVENT path allocates zero bytes.
func (t *executedGTID) isDuplicateGTID(ev *replication.BinlogEvent) (isGTID bool, duplicate bool) {
	if t == nil || ev == nil || ev.Header == nil {
		return false, false
	}
	switch ev.Header.EventType {
	case replication.GTID_EVENT:
		if t.useBin {
			t.mu.Lock()
			sid, gno, ok := extractMySQLGTID(ev, t.crc32)
			if ok {
				dup := t.binSet.contains(sid, "", gno)
				t.mu.Unlock()
				return true, dup
			}
			t.mu.Unlock()
			return false, false
		}
	case replication.GTID_TAGGED_LOG_EVENT, replication.MARIADB_GTID_EVENT:
	default:
		return false, false
	}
	gtid, ok := t.peekGTID(ev)
	if !ok {
		return false, false
	}
	return true, t.contains(gtid)
}

// peekGTID returns the GTID carried by ev without changing the executed set.
// A raw-mode event is decoded from its body. Events that are not GTID events
// return false.
func (t *executedGTID) peekGTID(ev *replication.BinlogEvent) (string, bool) {
	if t == nil || ev == nil || ev.Header == nil {
		return "", false
	}
	t.mu.Lock()
	if t.useBin && ev.Header.EventType == replication.GTID_EVENT {
		if sid, gno, ok := extractMySQLGTID(ev, t.crc32); ok {
			t.mu.Unlock()
			return formatSingleGTID(sid, "", gno), true
		}
	}
	decoded := ev
	if next, ok := t.decodeRawLocked(ev); ok && next != nil {
		decoded = next
	}
	t.mu.Unlock()
	switch decoded.Header.EventType {
	case replication.GTID_EVENT, replication.GTID_TAGGED_LOG_EVENT, replication.MARIADB_GTID_EVENT:
	default:
		return "", false
	}
	gtidEvent, ok := decoded.Event.(gomysql.BinlogGTIDEvent)
	if !ok || gtidEvent == nil {
		return "", false
	}
	gtid, err := gtidEvent.GTIDNext()
	if err != nil || gtid == nil {
		return "", false
	}
	text := strings.TrimSpace(gtid.String())
	if text == "" {
		return "", false
	}
	return text, true
}

// contains reports whether gtid is already inside the flushed set.
func (t *executedGTID) contains(gtid string) bool {
	if t == nil {
		return false
	}
	gtid = strings.TrimSpace(gtid)
	if gtid == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.useBin {
		return t.binSet.containsText(gtid)
	}
	if t.set == nil {
		return false
	}
	one, err := gomysql.ParseGTIDSet(t.flavor, gtid)
	if err != nil {
		return false
	}
	return t.set.Contain(one)
}

// endsTransaction reports a commit or rollback that finishes the current transaction.
// A compressed transaction payload and an XA PREPARE end it too.
func (t *executedGTID) endsTransaction(ev *replication.BinlogEvent) bool {
	if t == nil || ev == nil || ev.Header == nil {
		return false
	}
	switch ev.Header.EventType {
	case replication.XID_EVENT, replication.XA_PREPARE_LOG_EVENT, replication.TRANSACTION_PAYLOAD_EVENT:
		return true
	case replication.QUERY_EVENT:
	default:
		return false
	}
	t.mu.Lock()
	sqlBytes, ok := rawQuerySQL(ev, t.crc32)
	t.mu.Unlock()
	if !ok {
		return false
	}
	// Inside the transaction only an explicit COMMIT, ROLLBACK, XA COMMIT,
	// or XA ROLLBACK ends it.
	return binlog.TransactionQueryEffectBytes(sqlBytes, true) == binlog.QueryCommits
}

// absorbTail adds what the open segment already holds: every complete
// transaction. The segment's previous-GTIDs header is a history claim, not
// stored bytes, so it stays out of the executed set. A trailing
// transaction the resume continues inside stays pending so its commit
// records it.
func (t *executedGTID) absorbTail(tail binlog.OpenTail) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, g := range tail.Durable() {
		t.union(g)
	}
	t.clearPendingLocked()
	if gtid := strings.TrimSpace(tail.PartialGTID); gtid != "" && !tail.Truncate {
		if t.useBin {
			if parsed, err := binlog.ParseGTIDSet(gtid); err == nil && len(parsed) == 1 {
				for key, ranges := range parsed {
					if sid, tag, ok := splitBinaryGTIDKey(key); ok && len(ranges) == 1 && ranges[0].Lo == ranges[0].Hi {
						t.pendingSID = sid
						t.pendingTag = tag
						t.pendingGNO = ranges[0].Lo
						t.hasPendingBin = true
						t.inTxn = tail.PartialInTxn
						return
					}
				}
			}
		}
		if set, err := gomysql.ParseGTIDSet(t.flavor, gtid); err == nil {
			t.pending = set
			t.inTxn = tail.PartialInTxn
		}
	}
}

func (t *executedGTID) clearPendingLocked() {
	t.pending = nil
	t.hasPendingBin = false
	t.pendingSID = [16]byte{}
	t.pendingTag = ""
	t.pendingGNO = 0
	t.inTxn = false
}

func (t *executedGTID) note(ev *replication.BinlogEvent) {
	if t == nil || ev == nil || ev.Header == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch ev.Header.EventType {
	case replication.FORMAT_DESCRIPTION_EVENT:
		if fde, ok := ev.Event.(*replication.FormatDescriptionEvent); ok {
			t.crc32 = fde.ChecksumAlgorithm == replication.BINLOG_CHECKSUM_ALG_CRC32
		}
		return
	case replication.ANONYMOUS_GTID_EVENT:
		t.clearPendingLocked()
		return
	case replication.GTID_EVENT:
		if t.useBin {
			if sid, gno, ok := extractMySQLGTID(ev, t.crc32); ok {
				t.pending = nil
				t.pendingSID = sid
				t.pendingTag = ""
				t.pendingGNO = gno
				t.hasPendingBin = true
				t.inTxn = false
				return
			}
			t.clearPendingLocked()
			return
		}
	case replication.XID_EVENT, replication.XA_PREPARE_LOG_EVENT, replication.TRANSACTION_PAYLOAD_EVENT:
		// A compressed payload holds the whole transaction including its
		// commit. XA PREPARE records the prepared part's GTID.
		t.commit()
		return
	case replication.QUERY_EVENT:
		if !t.hasPendingBin && t.pending == nil {
			return
		}
		if sqlBytes, ok := rawQuerySQL(ev, t.crc32); ok {
			switch binlog.TransactionQueryEffectBytes(sqlBytes, t.inTxn) {
			case binlog.QueryBegins:
				t.inTxn = true
			case binlog.QueryCommits:
				t.commit()
			}
		}
		return
	case replication.PREVIOUS_GTIDS_EVENT:
		// A previous-GTIDs header is the source's history claim, not bytes the
		// task persisted. Unioning it would claim coverage of transactions that
		// may never have reached a segment, and a resume hands this set back to
		// the source — overclaiming skips refetch and silences real holes.
		// Underclaiming is safe: re-served GTIDs are deduplicated by
		// contains().
		return
	case replication.GTID_TAGGED_LOG_EVENT, replication.MARIADB_GTID_EVENT, replication.MARIADB_GTID_LIST_EVENT:
	default:
		return
	}
	// RawMode fallback for tagged MySQL 8.4 GTIDs and MariaDB GTID events.
	if decoded, ok := t.decodeRawLocked(ev); ok {
		ev = decoded
	}
	switch ev.Header.EventType {
	case replication.GTID_TAGGED_LOG_EVENT:
		if t.useBin {
			if ge, ok := ev.Event.(*replication.GtidTaggedLogEvent); ok && ge != nil && len(ge.SID) == 16 && ge.GNO > 0 {
				t.pending = nil
				copy(t.pendingSID[:], ge.SID)
				t.pendingTag = ge.Tag.String()
				t.pendingGNO = ge.GNO
				t.hasPendingBin = true
				t.inTxn = false
				return
			}
		}
		t.noteGTID(ev)
	case replication.MARIADB_GTID_EVENT:
		t.noteGTID(ev)
	case replication.MARIADB_GTID_LIST_EVENT:
		if e, ok := ev.Event.(*replication.MariadbGTIDListEvent); ok {
			for _, g := range e.GTIDs {
				t.union(g.String())
			}
		}
	}
}

func (t *executedGTID) decodeRaw(ev *replication.BinlogEvent) (*replication.BinlogEvent, bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.decodeRawLocked(ev)
}

func (t *executedGTID) decodeRawLocked(ev *replication.BinlogEvent) (*replication.BinlogEvent, bool) {
	if gtidEventTyped(ev.Event) {
		return nil, false
	}
	switch ev.Header.EventType {
	case replication.GTID_EVENT, replication.GTID_TAGGED_LOG_EVENT, replication.QUERY_EVENT,
		replication.PREVIOUS_GTIDS_EVENT, replication.MARIADB_GTID_EVENT, replication.MARIADB_GTID_LIST_EVENT:
	default:
		return nil, false
	}
	body := t.eventBody(ev)
	cloned := *ev
	switch ev.Header.EventType {
	case replication.GTID_EVENT:
		if len(body) < 1+replication.SidLength+8 {
			return ev, true
		}
		ge := &replication.GTIDEvent{}
		if err := ge.Decode(body); err != nil {
			return ev, true
		}
		cloned.Event = ge
	case replication.GTID_TAGGED_LOG_EVENT:
		ge := &replication.GtidTaggedLogEvent{}
		if err := ge.Decode(body); err != nil {
			return ev, true
		}
		cloned.Event = ge
	case replication.QUERY_EVENT:
		qe := decodeQueryBody(body)
		if qe == nil {
			return ev, true
		}
		cloned.Event = qe
	case replication.PREVIOUS_GTIDS_EVENT:
		pe := &replication.PreviousGTIDsEvent{}
		if err := pe.Decode(body); err != nil {
			return ev, true
		}
		cloned.Event = pe
	case replication.MARIADB_GTID_EVENT:
		if len(body) < 13 {
			return ev, true
		}
		if body[12]&replication.BINLOG_MARIADB_FL_GROUP_COMMIT_ID != 0 && len(body) < 21 {
			return ev, true
		}
		me := &replication.MariadbGTIDEvent{}
		me.GTID.ServerID = ev.Header.ServerID
		if err := me.Decode(body); err != nil {
			return ev, true
		}
		cloned.Event = me
	case replication.MARIADB_GTID_LIST_EVENT:
		if !mariadbGTIDListBodyOK(body) {
			return ev, true
		}
		le := &replication.MariadbGTIDListEvent{}
		if err := le.Decode(body); err != nil {
			return ev, true
		}
		cloned.Event = le
	default:
		return ev, true
	}
	return &cloned, true
}

func (t *executedGTID) eventBody(ev *replication.BinlogEvent) []byte {
	if g, ok := ev.Event.(*replication.GenericEvent); ok && len(g.Data) > 0 {
		return g.Data
	}
	raw := ev.RawData
	if len(raw) <= replication.EventHeaderSize {
		return nil
	}
	body := raw[replication.EventHeaderSize:]
	if t.crc32 && len(body) >= replication.BinlogChecksumLength {
		body = body[:len(body)-replication.BinlogChecksumLength]
	}
	return body
}

func gtidEventTyped(event replication.Event) bool {
	switch event.(type) {
	case *replication.GTIDEvent,
		*replication.GtidTaggedLogEvent,
		*replication.QueryEvent,
		*replication.PreviousGTIDsEvent,
		*replication.MariadbGTIDEvent,
		*replication.MariadbGTIDListEvent:
		return true
	default:
		return false
	}
}

func decodeQueryBody(body []byte) *replication.QueryEvent {
	if len(body) < 13 {
		return nil
	}
	statusVars := int(binary.LittleEndian.Uint16(body[11:13]))
	schemaLen := int(body[8])
	need := 13 + statusVars + schemaLen + 1
	if len(body) < need {
		return nil
	}
	qe := &replication.QueryEvent{}
	if err := qe.Decode(body); err != nil {
		return nil
	}
	return qe
}

func mariadbGTIDListBodyOK(body []byte) bool {
	if len(body) < 4 {
		return false
	}
	count := binary.LittleEndian.Uint32(body) & ((1 << 28) - 1)
	return uint64(len(body)-4) >= uint64(count)*16
}

func (t *executedGTID) noteGTID(ev *replication.BinlogEvent) {
	next, ok := ev.Event.(gomysql.BinlogGTIDEvent)
	if !ok {
		t.pending = nil
		t.inTxn = false
		return
	}
	gtid, err := next.GTIDNext()
	if err != nil {
		t.pending = nil
		t.inTxn = false
		return
	}
	if maria, ok := ev.Event.(*replication.MariadbGTIDEvent); ok && maria.IsStandalone() {
		t.union(gtid.String())
		t.pending = nil
		t.inTxn = false
		return
	}
	t.pending = gtid
	// A MariaDB GTID event opens its transaction; there is no BEGIN query.
	_, maria := ev.Event.(*replication.MariadbGTIDEvent)
	t.inTxn = maria
}

func (t *executedGTID) commit() {
	if t.hasPendingBin {
		t.binSet.add(t.pendingSID, t.pendingTag, t.pendingGNO)
		t.clearPendingLocked()
		return
	}
	if t.pending == nil {
		t.inTxn = false
		return
	}
	t.union(t.pending.String())
	t.clearPendingLocked()
}

func (t *executedGTID) union(gtid string) {
	gtid = strings.TrimSpace(gtid)
	if gtid == "" {
		return
	}
	if t.useBin {
		if !t.binSet.unionText(gtid) {
			return
		}
		return
	}
	if t.set == nil {
		set, err := gomysql.ParseGTIDSet(t.flavor, gtid)
		if err != nil {
			return
		}
		t.set = set
		return
	}
	_ = t.set.Update(gtid)
}

func mysqlError1236(err error) bool {
	if err == nil {
		return false
	}
	var my *gomysql.MyError
	if errors.As(err, &my) && my.Code == mysqlErrMasterFatalReadingBinlog {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "ERROR 1236") || strings.Contains(msg, "Error 1236")
}
