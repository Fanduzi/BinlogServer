package binlog

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"time"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// errPreviousGTIDs is a previous-GTIDs event whose body did not decode.
var errPreviousGTIDs = errors.New("unreadable previous gtid event")

// ErrCorruptEventSize means an event header's size is larger than maxEventBody,
// or runs past the end of a sealed segment. Callers must not allocate that
// size. A size past the end of an open segment is a torn tail, not this error.
var ErrCorruptEventSize = errors.New("corrupt binlog event size")

// ErrSegmentTruncated is a sealed segment that ends before a whole binlog:
// shorter than the magic, or inside an event header. It is
// always wrapped in ErrCorruptEventSize, so every reader that treats a corrupt
// sealed segment as not readable treats this one the same way.
var ErrSegmentTruncated = errors.New("sealed segment is cut short")

// maxEventBody is 1 GiB: above MySQL's maximum max_allowed_packet, and far
// above any real binlog event. A damaged size field used to ask for ~4 GiB
// and crash the process (#358).
const maxEventBody = 1 << 30

// makeEventBody allocates an event body. Tests replace it to refuse huge sizes
// without OOMing the host.
var makeEventBody = func(n int) []byte { return make([]byte, n) }

// eventBodyBytes is the body length after the 19-byte header. -1 is a torn
// tail (size below the header, or past remaining in an unsealed segment).
// ErrCorruptEventSize is a size above maxEventBody, or past remaining in a
// sealed segment. remaining < 0 means the length is unknown.
func eventBodyBytes(eventSize uint64, remaining int64, sealed bool) (int, error) {
	hdr := uint64(goreplication.EventHeaderSize)
	if eventSize < hdr {
		return -1, nil // torn tail: caller stops with what it has
	}
	rest := eventSize - hdr
	if rest > maxEventBody {
		return 0, ErrCorruptEventSize
	}
	if remaining >= 0 && int64(rest) > remaining {
		if sealed {
			return 0, ErrCorruptEventSize
		}
		return -1, nil // torn: stop quietly
	}
	return int(rest), nil
}

// GTIDEventRef is one MySQL GTID event inside a segment.
// Offset is the byte where that event starts, the same position
// mysqlbinlog --stop-position excludes. UUID is lowercase.
type GTIDEventRef struct {
	UUID   string
	Seq    int64
	Offset uint64
	When   time.Time
}

// SegmentGTIDLog is every MySQL GTID transaction in one segment.
// Previous is the previous-GTIDs event text when that event was present.
// Previous is the set of transactions that committed before this segment,
// not a transaction stored in the segment. A torn tail keeps the events
// already read. The caller owns r.
type SegmentGTIDLog struct {
	Previous    string
	HasPrevious bool
	Events      []GTIDEventRef
}

// scanSegmentGTIDs walks one segment and records each GTID event.
// A previous-GTIDs event is recorded once and is not a transaction.
// A segment without the binlog magic returns an empty log.
func scanSegmentGTIDs(r io.Reader) (SegmentGTIDLog, error) {
	return scanSegmentGTIDsBounded(r, readerRemaining(r), false)
}

// readerRemaining is how many bytes r still holds when r can say (a file or
// an in-memory reader), else -1. Event sizes are checked against it so a
// wrong size is never allocated past the data that exists.
func readerRemaining(r io.Reader) int64 {
	switch v := r.(type) {
	case interface{ Len() int }:
		return int64(v.Len())
	case *os.File:
		info, err := v.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return -1
		}
		at, err := v.Seek(0, io.SeekCurrent)
		if err != nil || at > info.Size() {
			return -1
		}
		return info.Size() - at
	}
	return -1
}

// SegmentSummary is the interval view of one segment for sweep checks: the
// transactions it stores as a GTID set, the previous-GTIDs header, and the
// event count, without the per-event refs a full SegmentGTIDLog keeps. A
// summary is small even for a segment with millions of transactions.
type SegmentSummary struct {
	GTIDs       GTIDSet
	Previous    string
	HasPrevious bool
	EventCount  int
}

// scanSegmentGTIDsBounded scans with remaining bytes left in r (-1 unknown).
// sealed makes a size past remaining ErrCorruptEventSize instead of a torn tail.
func scanSegmentGTIDsBounded(r io.Reader, remaining int64, sealed bool) (SegmentGTIDLog, error) {
	out, _, err := scanSegment(r, remaining, sealed, true, nil)
	return out, err
}

// scanSegmentSummaryBounded is scanSegmentGTIDsBounded without the per-event
// log: same bytes, same errors, but only the transaction set, header and
// count are kept.
func scanSegmentSummaryBounded(r io.Reader, remaining int64, sealed bool) (SegmentSummary, error) {
	_, sum, err := scanSegment(r, remaining, sealed, false, nil)
	return sum, err
}

// scanSegment is the shared walk. keepEvents keeps the per-event refs in the
// returned log; the summary is always built.
func scanSegment(r io.Reader, remaining int64, sealed, keepEvents bool, inspect func(hdr, body []byte)) (SegmentGTIDLog, SegmentSummary, error) {
	var out SegmentGTIDLog
	sum := SegmentSummary{GTIDs: GTIDSet{}}
	magic := make([]byte, 4)
	if n, err := io.ReadFull(r, magic); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if sealed {
				return SegmentGTIDLog{}, SegmentSummary{}, segmentCutShort("it holds %d bytes, fewer than the binlog magic", n)
			}
			return out, sum, nil
		}
		return out, sum, err
	}
	if string(magic) != string(durableMagic) {
		return out, sum, nil
	}
	if remaining >= 0 {
		remaining -= 4 // magic already read
	}
	offset := uint64(4)
	hdr := make([]byte, goreplication.EventHeaderSize)
	hasCRC := false
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if err == io.ErrUnexpectedEOF && sealed {
				return SegmentGTIDLog{}, SegmentSummary{}, segmentCutShort("it ends inside an event header at offset %d", offset)
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return out, sum, nil
			}
			return SegmentGTIDLog{}, SegmentSummary{}, err
		}
		if remaining >= 0 {
			remaining -= int64(goreplication.EventHeaderSize)
		}
		eventSize := uint64(binary.LittleEndian.Uint32(hdr[9:13]))
		if eventSize < uint64(goreplication.EventHeaderSize) {
			if sealed {
				return SegmentGTIDLog{}, SegmentSummary{}, ErrCorruptEventSize
			}
			return out, sum, nil
		}
		rest, err := eventBodyBytes(eventSize, remaining, sealed)
		if err != nil {
			return out, sum, err
		}
		if rest < 0 {
			return out, sum, nil
		}
		var body []byte
		if rest > 0 {
			body = makeEventBody(rest)
			if _, err := io.ReadFull(r, body); err != nil {
				if sealed {
					return SegmentGTIDLog{}, SegmentSummary{}, ErrCorruptEventSize
				}
				return out, sum, nil
			}
		}
		if remaining >= 0 {
			remaining -= int64(rest)
		}
		eventType := goreplication.EventType(hdr[4])
		if sealed && (hasCRC || (eventType == goreplication.FORMAT_DESCRIPTION_EVENT && fdChecksum(body))) && !eventCRCOK(hdr, body) {
			return SegmentGTIDLog{}, SegmentSummary{}, fmt.Errorf("%w: %w at offset %d", ErrCorruptEventSize, ErrEventChecksum, offset)
		}
		switch eventType {
		case goreplication.FORMAT_DESCRIPTION_EVENT:
			if fdChecksum(body) {
				hasCRC = true
			}
		case goreplication.PREVIOUS_GTIDS_EVENT:
			text, ok := decodePreviousGTIDs(body, hasCRC)
			if !ok {
				return SegmentGTIDLog{}, SegmentSummary{}, errPreviousGTIDs
			}
			out.HasPrevious = true
			out.Previous = text
			sum.HasPrevious = true
			sum.Previous = text
		case goreplication.GTID_EVENT:
			if ref, ok := gtidEventRef(body, offset, hdr); ok {
				sum.GTIDs.Add(strings.ToLower(ref.UUID), ref.Seq, ref.Seq)
				sum.EventCount++
				if keepEvents {
					out.Events = append(out.Events, ref)
				}
			}
		case goreplication.GTID_TAGGED_LOG_EVENT:
			if ref, ok := gtidTaggedEventRef(body, offset, hdr); ok {
				sum.GTIDs.Add(strings.ToLower(ref.UUID), ref.Seq, ref.Seq)
				sum.EventCount++
				if keepEvents {
					out.Events = append(out.Events, ref)
				}
			}
		}
		if inspect != nil {
			inspect(hdr, body)
		}
		offset += eventSize
	}
}

// segmentCutShort is ErrSegmentTruncated, wrapped in ErrCorruptEventSize,
// with what was found.
func segmentCutShort(format string, args ...any) error {
	return fmt.Errorf("%w: %w: "+format, append([]any{ErrCorruptEventSize, ErrSegmentTruncated}, args...)...)
}

// UnreadableReason is what a not-readable error says about the segment, for
// a finding, a /window break or a /replay warning: the truncation found
// (ErrSegmentTruncated) when that is the cause, else ErrCorruptEventSize's
// own text, which every earlier verdict carried and the finding evidence
// keeps.
func UnreadableReason(err error) string {
	if errors.Is(err, ErrSegmentTruncated) {
		return strings.TrimPrefix(err.Error(), ErrCorruptEventSize.Error()+": ")
	}
	return ErrCorruptEventSize.Error()
}

// ErrEventChecksum is a sealed segment event whose CRC32 trailer does not
// match its bytes (binlog_checksum=CRC32). It is always wrapped in
// ErrCorruptEventSize, so every reader that treats that error as "not
// readable" (/window, /replay, the chain's I1) agrees on it.
var ErrEventChecksum = errors.New("binlog event checksum mismatch")

// eventCRCOK checks the CRC32 trailer of one event: the IEEE CRC of the
// header and body without the last four bytes.
func eventCRCOK(hdr, body []byte) bool {
	if len(body) < goreplication.BinlogChecksumLength {
		return false
	}
	n := len(body) - goreplication.BinlogChecksumLength
	sum := crc32.Update(crc32.ChecksumIEEE(hdr), crc32.IEEETable, body[:n])
	return sum == binary.LittleEndian.Uint32(body[n:])
}

func fdChecksum(body []byte) bool {
	if len(body) < 57 {
		return false
	}
	fde := &goreplication.FormatDescriptionEvent{}
	if err := fde.Decode(body); err != nil {
		return false
	}
	return fde.ChecksumAlgorithm == goreplication.BINLOG_CHECKSUM_ALG_CRC32
}

func decodePreviousGTIDs(body []byte, crc32 bool) (string, bool) {
	if !crc32 {
		if text, ok := decodePreviousBody(body); ok {
			return text, true
		}
	}
	if len(body) >= goreplication.BinlogChecksumLength {
		trimmed := body[:len(body)-goreplication.BinlogChecksumLength]
		if text, ok := decodePreviousBody(trimmed); ok {
			return text, true
		}
	}
	if crc32 {
		return "", false
	}
	return decodePreviousBody(body)
}

func decodePreviousBody(body []byte) (string, bool) {
	pe := &goreplication.PreviousGTIDsEvent{}
	if err := pe.Decode(body); err != nil {
		return "", false
	}
	return pe.GTIDSets, true
}

func gtidEventRef(body []byte, offset uint64, hdr []byte) (GTIDEventRef, bool) {
	need := 1 + goreplication.SidLength + 8
	if len(body) < need {
		return GTIDEventRef{}, false
	}
	seq := int64(binary.LittleEndian.Uint64(body[1+goreplication.SidLength : need]))
	if seq <= 0 {
		return GTIDEventRef{}, false
	}
	uuid := formatSID(body[1 : 1+goreplication.SidLength])
	if uuid == "" {
		return GTIDEventRef{}, false
	}
	when := time.Unix(int64(binary.LittleEndian.Uint32(hdr[0:4])), 0).UTC()
	return GTIDEventRef{UUID: uuid, Seq: seq, Offset: offset, When: when}, true
}

// ReadSegmentContentsAndSpan streams one segment in a single pass, returning
// both its GTID log and copied event time span without buffering the whole
// segment into memory.
func ReadSegmentContentsAndSpan(r io.Reader, size int64, sealed bool) (SegmentContents, time.Time, time.Time, bool, error) {
	var first, last time.Time
	spanOK := false
	br := bufio.NewReaderSize(r, 64<<10)
	log, _, err := scanSegment(br, size, sealed, true, func(hdr, _ []byte) {
		if !spanEventCounts(hdr[4]) {
			return
		}
		ts := binary.LittleEndian.Uint32(hdr[0:4])
		if ts == 0 {
			return
		}
		when := time.Unix(int64(ts), 0).UTC()
		if !spanOK || when.Before(first) {
			first = when
		}
		if !spanOK || when.After(last) {
			last = when
		}
		spanOK = true
	})
	if err != nil {
		return SegmentContents{}, time.Time{}, time.Time{}, false, err
	}
	return SegmentContents{Log: log}, first, last, spanOK, nil
}

type windowSegmentEntry struct {
	contents SegmentContents
	first    time.Time
	last     time.Time
	spanOK   bool
	corrupt  bool
}

var windowSegmentCache stampCache[windowSegmentEntry]

// ReadWindowSegmentAt returns the GTID log and event time span for a local
// segment file, stamp-cached by (size, mtime, ctime) so repeated /metrics or
// /window reads avoid re-scanning unchanged segments.
func ReadWindowSegmentAt(path string, sealed bool) (SegmentContents, time.Time, time.Time, bool, error) {
	info, err := Stat(path)
	if err != nil {
		return SegmentContents{}, time.Time{}, time.Time{}, false, err
	}
	st := StampOf(info)
	key := path + "\x00open"
	if sealed {
		key = path + "\x00sealed"
	}
	if e, ok := windowSegmentCache.get(key, st); ok {
		if e.corrupt {
			return SegmentContents{}, time.Time{}, time.Time{}, false, ErrCorruptEventSize
		}
		return e.contents, e.first, e.last, e.spanOK, nil
	}
	f, err := Open(path)
	if err != nil {
		return SegmentContents{}, time.Time{}, time.Time{}, false, err
	}
	contents, first, last, spanOK, scanErr := ReadSegmentContentsAndSpan(f, info.Size(), sealed)
	closeErr := f.Close()
	if errors.Is(scanErr, ErrCorruptEventSize) {
		windowSegmentCache.put(key, st, windowSegmentEntry{corrupt: true})
		return SegmentContents{}, time.Time{}, time.Time{}, false, scanErr
	}
	if scanErr != nil {
		return SegmentContents{}, time.Time{}, time.Time{}, false, scanErr
	}
	if closeErr != nil {
		return SegmentContents{}, time.Time{}, time.Time{}, false, closeErr
	}
	windowSegmentCache.put(key, st, windowSegmentEntry{contents: contents, first: first, last: last, spanOK: spanOK})
	return contents, first, last, spanOK, nil
}

// gtidTaggedEventRef decodes a MySQL 8.4 GTID_TAGGED_LOG_EVENT header/body.
func gtidTaggedEventRef(body []byte, offset uint64, hdr []byte) (GTIDEventRef, bool) {
	ev := &goreplication.GtidTaggedLogEvent{}
	if err := ev.Decode(body); err != nil {
		return GTIDEventRef{}, false
	}
	set, err := ev.GTIDNext()
	if err != nil || set == nil {
		return GTIDEventRef{}, false
	}
	parsed, ok := ParseGTIDSetLenient(set.String())
	if !ok {
		return GTIDEventRef{}, false
	}
	for key, ranges := range parsed {
		if len(ranges) == 0 || ranges[0].Lo <= 0 {
			continue
		}
		when := time.Unix(int64(binary.LittleEndian.Uint32(hdr[0:4])), 0).UTC()
		return GTIDEventRef{UUID: key, Seq: ranges[0].Lo, Offset: offset, When: when}, true
	}
	return GTIDEventRef{}, false
}
