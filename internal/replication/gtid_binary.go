package replication

import (
	"bytes"
	"encoding/binary"
	"sort"
	"strconv"
	"strings"

	"binlog_server/internal/binlog"

	"github.com/go-mysql-org/go-mysql/replication"
)

// binaryGTIDEntry holds the sorted, merged closed GNO intervals for one
// (SID, tag) pair. Untagged MySQL 5.7/8.0/8.4 GTIDs have tag == "".
type binaryGTIDEntry struct {
	sid    [16]byte
	sidStr string
	tag    string
	ranges []binlog.GTIDRange
}

// binaryGTIDSet stores a MySQL GTID set in native binary form for zero-alloc
// per-transaction membership checks and updates, formatting the canonical text
// lazily only when dirty.
type binaryGTIDSet struct {
	entries []binaryGTIDEntry
	cached  string
	dirty   bool
}

func (s *binaryGTIDSet) isEmpty() bool {
	return s == nil || len(s.entries) == 0
}

func (s *binaryGTIDSet) findIndex(sid [16]byte, tag string) int {
	for i := range s.entries {
		if s.entries[i].sid == sid && s.entries[i].tag == tag {
			return i
		}
	}
	return -1
}

func (s *binaryGTIDSet) contains(sid [16]byte, tag string, gno int64) bool {
	if s == nil || gno <= 0 {
		return false
	}
	idx := s.findIndex(sid, tag)
	if idx < 0 {
		return false
	}
	ranges := s.entries[idx].ranges
	n := len(ranges)
	if n == 0 {
		return false
	}
	// Common hot path: incoming GNO is at or just past the highest interval.
	last := ranges[n-1]
	if gno > last.Hi {
		return false
	}
	if gno >= last.Lo {
		return true
	}
	pos := sort.Search(n-1, func(i int) bool { return ranges[i].Hi >= gno })
	return pos < n-1 && ranges[pos].Lo <= gno && gno <= ranges[pos].Hi
}

func (s *binaryGTIDSet) add(sid [16]byte, tag string, gno int64) {
	if gno <= 0 {
		return
	}
	s.addRange(sid, tag, gno, gno)
}

func (s *binaryGTIDSet) addRange(sid [16]byte, tag string, lo, hi int64) {
	if lo <= 0 || hi < lo {
		return
	}
	idx := s.findIndex(sid, tag)
	if idx < 0 {
		entry := binaryGTIDEntry{
			sid:    sid,
			sidStr: formatUUIDBytes(sid),
			tag:    tag,
			ranges: []binlog.GTIDRange{{Lo: lo, Hi: hi}},
		}
		// Keep entries sorted by (sid, tag) so String() is canonical without re-sorting.
		ins := len(s.entries)
		for i := range s.entries {
			cmp := bytes.Compare(sid[:], s.entries[i].sid[:])
			if cmp < 0 || (cmp == 0 && tag < s.entries[i].tag) {
				ins = i
				break
			}
		}
		s.entries = append(s.entries, binaryGTIDEntry{})
		copy(s.entries[ins+1:], s.entries[ins:])
		s.entries[ins] = entry
		s.dirty = true
		return
	}
	ranges := s.entries[idx].ranges
	n := len(ranges)
	if n > 0 {
		last := &ranges[n-1]
		// O(1) monotonic tail-append fast path: 99.9% of commits hit this single branch.
		if lo == last.Hi+1 {
			last.Hi = hi
			s.dirty = true
			return
		}
		if lo > last.Hi+1 {
			s.entries[idx].ranges = append(ranges, binlog.GTIDRange{Lo: lo, Hi: hi})
			s.dirty = true
			return
		}
		if lo >= last.Lo && hi <= last.Hi {
			return
		}
		if lo >= last.Lo && lo <= last.Hi+1 && hi > last.Hi {
			last.Hi = hi
			s.dirty = true
			return
		}
	}
	// General out-of-order / bridging interval merge.
	ranges = append(ranges, binlog.GTIDRange{Lo: lo, Hi: hi})
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].Lo != ranges[j].Lo {
			return ranges[i].Lo < ranges[j].Lo
		}
		return ranges[i].Hi < ranges[j].Hi
	})
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		tail := &merged[len(merged)-1]
		if r.Lo <= tail.Hi+1 {
			if r.Hi > tail.Hi {
				tail.Hi = r.Hi
			}
			continue
		}
		merged = append(merged, r)
	}
	s.entries[idx].ranges = merged
	s.dirty = true
}

// unionText parses a MySQL GTID set string (supporting multi-UUID, holes, and
// MySQL 8.4 tagged GTIDs) and merges it into s.
func (s *binaryGTIDSet) unionText(text string) bool {
	parsed, err := binlog.ParseGTIDSet(text)
	if err != nil {
		return false
	}
	for key, ranges := range parsed {
		sid, tag, ok := splitBinaryGTIDKey(key)
		if !ok {
			return false
		}
		for _, r := range ranges {
			s.addRange(sid, tag, r.Lo, r.Hi)
		}
	}
	return true
}

func (s *binaryGTIDSet) containsText(text string) bool {
	if s.isEmpty() {
		return false
	}
	parsed, err := binlog.ParseGTIDSet(text)
	if err != nil || len(parsed) == 0 {
		return false
	}
	for key, ranges := range parsed {
		sid, tag, ok := splitBinaryGTIDKey(key)
		if !ok {
			return false
		}
		idx := s.findIndex(sid, tag)
		if idx < 0 {
			return false
		}
		have := s.entries[idx].ranges
		for _, want := range ranges {
			if !rangesCover(have, want) {
				return false
			}
		}
	}
	return true
}

func rangesCover(have []binlog.GTIDRange, want binlog.GTIDRange) bool {
	pos := sort.Search(len(have), func(i int) bool { return have[i].Hi >= want.Lo })
	return pos < len(have) && have[pos].Lo <= want.Lo && have[pos].Hi >= want.Hi
}

func (s *binaryGTIDSet) String() string {
	if s.isEmpty() {
		return ""
	}
	if !s.dirty {
		return s.cached
	}
	var b strings.Builder
	b.Grow(len(s.entries) * 48)
	var numBuf [24]byte
	for i := range s.entries {
		e := &s.entries[i]
		if len(e.ranges) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(e.sidStr)
		if e.tag != "" {
			b.WriteByte(':')
			b.WriteString(e.tag)
		}
		for _, r := range e.ranges {
			b.WriteByte(':')
			b.Write(strconv.AppendInt(numBuf[:0], r.Lo, 10))
			if r.Hi > r.Lo {
				b.WriteByte('-')
				b.Write(strconv.AppendInt(numBuf[:0], r.Hi, 10))
			}
		}
	}
	s.cached = b.String()
	s.dirty = false
	return s.cached
}

func splitBinaryGTIDKey(key string) ([16]byte, string, bool) {
	uuidPart := key
	tag := ""
	if colon := strings.IndexByte(key, ':'); colon >= 0 {
		uuidPart = key[:colon]
		tag = key[colon+1:]
	}
	sid, ok := parseUUIDBytes(uuidPart)
	return sid, tag, ok
}

func parseUUIDBytes(s string) ([16]byte, bool) {
	var out [16]byte
	if len(s) != 36 {
		return out, false
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return out, false
	}
	byteIdx := 0
	for i := 0; i < 36; {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			i++
			continue
		}
		hi, ok1 := hexNibble(s[i])
		lo, ok2 := hexNibble(s[i+1])
		if !ok1 || !ok2 {
			return out, false
		}
		out[byteIdx] = (hi << 4) | lo
		byteIdx++
		i += 2
	}
	return out, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func formatUUIDBytes(sid [16]byte) string {
	const hexChars = "0123456789abcdef"
	var buf [36]byte
	pos := 0
	for i, b := range sid {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[pos] = '-'
			pos++
		}
		buf[pos] = hexChars[b>>4]
		buf[pos+1] = hexChars[b&0x0f]
		pos += 2
	}
	return string(buf[:])
}

// formatSingleGTID formats one (sid, tag, gno) into canonical MySQL GTID text.
func formatSingleGTID(sid [16]byte, tag string, gno int64) string {
	var b strings.Builder
	b.Grow(64)
	b.WriteString(formatUUIDBytes(sid))
	if tag != "" {
		b.WriteByte(':')
		b.WriteString(tag)
	}
	b.WriteByte(':')
	var numBuf [24]byte
	b.Write(strconv.AppendInt(numBuf[:0], gno, 10))
	return b.String()
}

// rawEventBody returns ev's event body without checksum bytes, allocating nothing.
func rawEventBody(ev *replication.BinlogEvent, crc32 bool) []byte {
	if g, ok := ev.Event.(*replication.GenericEvent); ok && len(g.Data) > 0 {
		return g.Data
	}
	raw := ev.RawData
	if len(raw) <= replication.EventHeaderSize {
		return nil
	}
	body := raw[replication.EventHeaderSize:]
	if crc32 && len(body) >= replication.BinlogChecksumLength {
		body = body[:len(body)-replication.BinlogChecksumLength]
	}
	return body
}

// extractMySQLGTID extracts (SID, GNO) directly from a MySQL GTID_EVENT with
// zero allocations. Returns ok=false for non-GTID_EVENTs or malformed bodies.
func extractMySQLGTID(ev *replication.BinlogEvent, crc32 bool) ([16]byte, int64, bool) {
	var sid [16]byte
	if ev == nil || ev.Header == nil || ev.Header.EventType != replication.GTID_EVENT {
		return sid, 0, false
	}
	if ge, ok := ev.Event.(*replication.GTIDEvent); ok && ge != nil && len(ge.SID) == 16 && ge.GNO > 0 {
		copy(sid[:], ge.SID)
		return sid, ge.GNO, true
	}
	body := rawEventBody(ev, crc32)
	if len(body) < 1+replication.SidLength+8 {
		return sid, 0, false
	}
	copy(sid[:], body[1:1+replication.SidLength])
	gno := int64(binary.LittleEndian.Uint64(body[1+replication.SidLength : 1+replication.SidLength+8]))
	if gno <= 0 {
		return sid, 0, false
	}
	return sid, gno, true
}

// rawQuerySQL extracts the SQL statement slice from a QUERY_EVENT without
// allocating a QueryEvent struct.
func rawQuerySQL(ev *replication.BinlogEvent, crc32 bool) ([]byte, bool) {
	if ev == nil || ev.Header == nil || ev.Header.EventType != replication.QUERY_EVENT {
		return nil, false
	}
	if qe, ok := ev.Event.(*replication.QueryEvent); ok && qe != nil {
		return qe.Query, true
	}
	body := rawEventBody(ev, crc32)
	if len(body) < 13 {
		return nil, false
	}
	statusVars := int(binary.LittleEndian.Uint16(body[11:13]))
	schemaLen := int(body[8])
	off := 13 + statusVars + schemaLen + 1
	if off > len(body) {
		return nil, false
	}
	return body[off:], true
}
