package replication

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"strconv"
	"strings"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/upload"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

// segmentStreamTap computes every post-seal fact (SHA-256, S3 16 MiB multipart
// ETag, S3 composite SHA-256, IEEE CRC32 check, EventSpan positions, event time
// span, GTID interval summary, and damage flags) in one L1-cache pass as events
// are appended to a fresh open segment, eliminating all post-seal disk re-reads.
type segmentStreamTap struct {
	sourceName string
	partSize   int64

	sha        hash.Hash
	partMD5    hash.Hash
	partSHA    hash.Hash
	partBytes  int64
	md5Parts   []byte
	shaParts   []byte
	partCount  int
	totalBytes int64

	hasCRC       bool
	crcValid     bool
	posRegressed bool
	strayRotate  bool
	prevEndPos   uint32

	// Continuous event chain tracking matching binlog.EventSpan semantics.
	chainStart   uint32
	chainEnd     uint32
	hasPositions bool

	firstEventAt time.Time
	lastEventAt  time.Time
	hasSpan      bool

	summary      binlog.SegmentSummary
	lastSID      [goreplication.SidLength]byte
	lastSIDStr   string
	lastSIDValid bool
}

// newSegmentStreamTapForUpload creates a write-time tap tuned for ingest:
// always computes whole-file hardware SHA-256 + CRC32 + metadata; adds S3
// 16 MiB multipart SHA-256 only when remote upload is configured and omits
// slow unaccelerated software MD5 on the ingest hot path (S3 uses native
// x-amz-checksum-sha256; legacy ETag-only stores use the streaming fallback).
func newSegmentStreamTapForUpload(sourceName string, withS3Parts bool) *segmentStreamTap {
	return newSegmentStreamTapOpts(sourceName, upload.MinioPartSize, withS3Parts, false)
}

func newSegmentStreamTapOpts(sourceName string, partSize int64, withPartSHA, withPartMD5 bool) *segmentStreamTap {
	if partSize <= 0 {
		partSize = upload.MinioPartSize
	}
	t := &segmentStreamTap{
		sourceName: sourceName,
		partSize:   partSize,
		sha:        sha256.New(),
		crcValid:   true,
		summary:    binlog.SegmentSummary{GTIDs: binlog.GTIDSet{}},
	}
	if withPartMD5 {
		t.partMD5 = md5.New()
	}
	if withPartSHA {
		t.partSHA = sha256.New()
	}
	t.feedDigests(binlogMagic)
	return t
}

func (t *segmentStreamTap) feedDigests(p []byte) {
	if len(p) == 0 {
		return
	}
	t.sha.Write(p)
	t.totalBytes += int64(len(p))
	if t.partMD5 == nil && t.partSHA == nil {
		return
	}
	for len(p) > 0 {
		avail := t.partSize - t.partBytes
		take := int64(len(p))
		if take > avail {
			take = avail
		}
		chunk := p[:take]
		if t.partMD5 != nil {
			t.partMD5.Write(chunk)
		}
		if t.partSHA != nil {
			t.partSHA.Write(chunk)
		}
		t.partBytes += take
		p = p[take:]
		if t.partBytes == t.partSize {
			t.flushPart()
		}
	}
}

func (t *segmentStreamTap) flushPart() {
	if t.partBytes == 0 {
		return
	}
	if t.partMD5 != nil {
		t.md5Parts = append(t.md5Parts, t.partMD5.Sum(nil)...)
		t.partMD5.Reset()
	}
	if t.partSHA != nil {
		t.shaParts = append(t.shaParts, t.partSHA.Sum(nil)...)
		t.partSHA.Reset()
	}
	t.partCount++
	t.partBytes = 0
}

// observeBytes ingests one or more concatenated complete raw binlog events
// written to the open segment.
func (t *segmentStreamTap) observeBytes(raw []byte) {
	if t == nil || len(raw) == 0 {
		return
	}
	t.feedDigests(raw)
	p := raw
	for len(p) >= goreplication.EventHeaderSize {
		evSize := int(binary.LittleEndian.Uint32(p[9:13]))
		if evSize < goreplication.EventHeaderSize || evSize > len(p) {
			t.crcValid = false
			return
		}
		t.observeEvent(p[:evSize])
		p = p[evSize:]
	}
	if len(p) != 0 {
		t.crcValid = false
	}
}

func (t *segmentStreamTap) observeEvent(ev []byte) {
	ts := binary.LittleEndian.Uint32(ev[0:4])
	evType := goreplication.EventType(ev[4])
	evSize := binary.LittleEndian.Uint32(ev[9:13])
	logPos := binary.LittleEndian.Uint32(ev[13:17])
	body := ev[goreplication.EventHeaderSize:]

	if evType == goreplication.FORMAT_DESCRIPTION_EVENT {
		if tapFDHasCRC(body) {
			t.hasCRC = true
		}
	}
	if t.hasCRC && t.crcValid {
		if len(ev) < goreplication.EventHeaderSize+goreplication.BinlogChecksumLength {
			t.crcValid = false
		} else {
			n := len(ev) - goreplication.BinlogChecksumLength
			if crc32.ChecksumIEEE(ev[:n]) != binary.LittleEndian.Uint32(ev[n:]) {
				t.crcValid = false
			}
		}
	}

	// Track EventSpan and positionRegresses semantics.
	if logPos > 0 {
		if t.prevEndPos > 0 && logPos < t.prevEndPos {
			t.posRegressed = true
		}
		t.prevEndPos = logPos
		if logPos >= evSize {
			start := logPos - evSize
			if !t.hasPositions || start != t.chainEnd {
				t.chainStart = start
				t.hasPositions = true
			}
			t.chainEnd = logPos
		}
	}

	// Track copied event time span (matching binlog.spanEventCounts).
	if ts != 0 && evType != goreplication.FORMAT_DESCRIPTION_EVENT && evType != goreplication.PREVIOUS_GTIDS_EVENT {
		when := time.Unix(int64(ts), 0).UTC()
		if !t.hasSpan || when.Before(t.firstEventAt) {
			t.firstEventAt = when
		}
		if !t.hasSpan || when.After(t.lastEventAt) {
			t.lastEventAt = when
		}
		t.hasSpan = true
	}

	switch evType {
	case goreplication.PREVIOUS_GTIDS_EVENT:
		if text, ok := tapDecodePreviousGTIDs(body, t.hasCRC); ok {
			t.summary.HasPrevious = true
			t.summary.Previous = text
		} else {
			t.crcValid = false
		}
	case goreplication.GTID_EVENT:
		t.recordGTID(body)
	case goreplication.GTID_TAGGED_LOG_EVENT:
		t.recordTaggedGTID(body)
	case goreplication.ROTATE_EVENT:
		if logPos != 0 && t.sourceName != "" {
			if next := tapRotateTarget(body, t.hasCRC); next != "" {
				if sourceFileBehind(t.sourceName, next) || sameSourceFile(t.sourceName, next) {
					t.strayRotate = true
				}
			}
		}
	}
}

func (t *segmentStreamTap) recordGTID(body []byte) {
	const need = 1 + goreplication.SidLength + 8
	if len(body) < need {
		return
	}
	seq := int64(binary.LittleEndian.Uint64(body[1+goreplication.SidLength : need]))
	if seq <= 0 {
		return
	}
	sidBytes := body[1 : 1+goreplication.SidLength]
	var uuid string
	if t.lastSIDValid && bytes.Equal(sidBytes, t.lastSID[:]) {
		uuid = t.lastSIDStr
	} else {
		uuid = formatRawSIDLower(sidBytes)
		if uuid == "" {
			return
		}
		copy(t.lastSID[:], sidBytes)
		t.lastSIDStr = uuid
		t.lastSIDValid = true
	}
	t.summary.GTIDs.Add(uuid, seq, seq)
	t.summary.EventCount++
}

func (t *segmentStreamTap) recordTaggedGTID(body []byte) {
	ev := &goreplication.GtidTaggedLogEvent{}
	if err := ev.Decode(body); err != nil {
		return
	}
	set, err := ev.GTIDNext()
	if err != nil || set == nil {
		return
	}
	parsed, ok := binlog.ParseGTIDSetLenient(set.String())
	if !ok {
		return
	}
	for key, ranges := range parsed {
		if len(ranges) == 0 || ranges[0].Lo <= 0 {
			continue
		}
		t.summary.GTIDs.Add(strings.ToLower(key), ranges[0].Lo, ranges[0].Lo)
		t.summary.EventCount++
		return
	}
}

// finish finalizes the digests and returns PrimedSealFacts + exact written size.
func (t *segmentStreamTap) finish() (binlog.PrimedSealFacts, int64) {
	wholeSHA := t.sha.Sum(nil)
	shaHex := hex.EncodeToString(wholeSHA)

	var etag, compositeSHA string
	if t.totalBytes <= t.partSize {
		if t.partMD5 != nil {
			etag = hex.EncodeToString(t.partMD5.Sum(nil))
		}
		compositeSHA = base64.StdEncoding.EncodeToString(wholeSHA)
	} else {
		t.flushPart()
		if t.partMD5 != nil && len(t.md5Parts) > 0 {
			md5Final := md5.Sum(t.md5Parts)
			etag = hex.EncodeToString(md5Final[:]) + "-" + strconv.Itoa(t.partCount)
		}
		if t.partSHA != nil && len(t.shaParts) > 0 {
			shaFinal := sha256.Sum256(t.shaParts)
			compositeSHA = base64.StdEncoding.EncodeToString(shaFinal[:]) + "-" + strconv.Itoa(t.partCount)
		}
	}

	return binlog.PrimedSealFacts{
		SourceName:   t.sourceName,
		StartPos:     t.chainStart,
		EndPos:       t.chainEnd,
		HasPositions: t.hasPositions && t.chainEnd > 0,
		Summary:      t.summary,
		FirstEventAt: t.firstEventAt,
		LastEventAt:  t.lastEventAt,
		HasSpan:      t.hasSpan,
		CRCValid:     t.crcValid,
		PosRegressed: t.posRegressed,
		StrayRotate:  t.strayRotate,
		Checksums: binlog.SealChecksums{
			ETag:            etag,
			SHA256:          shaHex,
			CompositeSHA256: compositeSHA,
		},
	}, t.totalBytes
}

func tapFDHasCRC(body []byte) bool {
	if len(body) < 57 {
		return false
	}
	fde := &goreplication.FormatDescriptionEvent{}
	if err := fde.Decode(body); err != nil {
		return false
	}
	return fde.ChecksumAlgorithm == goreplication.BINLOG_CHECKSUM_ALG_CRC32
}

func tapDecodePreviousGTIDs(body []byte, hasCRC bool) (string, bool) {
	tryDecode := func(b []byte) (string, bool) {
		pe := &goreplication.PreviousGTIDsEvent{}
		if err := pe.Decode(b); err != nil {
			return "", false
		}
		return pe.GTIDSets, true
	}
	if !hasCRC {
		if text, ok := tryDecode(body); ok {
			return text, true
		}
	}
	if len(body) >= goreplication.BinlogChecksumLength {
		if text, ok := tryDecode(body[:len(body)-goreplication.BinlogChecksumLength]); ok {
			return text, true
		}
	}
	if hasCRC {
		return "", false
	}
	return tryDecode(body)
}

func tapRotateTarget(body []byte, hasCRC bool) string {
	if hasCRC && len(body) >= goreplication.BinlogChecksumLength {
		body = body[:len(body)-goreplication.BinlogChecksumLength]
	}
	if len(body) <= 8 {
		return ""
	}
	return strings.TrimSpace(strings.TrimRight(string(body[8:]), "\x00"))
}

func formatRawSIDLower(raw []byte) string {
	if len(raw) != goreplication.SidLength {
		return ""
	}
	const hexDigits = "0123456789abcdef"
	var out [36]byte
	j := 0
	for i, b := range raw {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[j] = '-'
			j++
		}
		out[j] = hexDigits[b>>4]
		out[j+1] = hexDigits[b&0x0f]
		j += 2
	}
	return string(out[:])
}
