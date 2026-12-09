package replication

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

func TestSegmentStreamTap_MatchesAllDiskScannersSingleAndMultipart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		partSize int64
		numTxns  int
	}{
		{name: "single-part", partSize: 16 << 20, numTxns: 40},
		{name: "multi-part", partSize: 16 << 10, numTxns: 40}, // ~75 KiB -> 5 parts
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := uint32(1_733_700_000)
			pos := uint32(4)
			fde, pos := crcFormatDescription(ts, pos)
			prevSet, err := gomysql.ParseMysqlGTIDSet(benchSourceUUID + ":1-10")
			if err != nil {
				t.Fatal(err)
			}
			prevEv, pos := crcEvent(goreplication.PREVIOUS_GTIDS_EVENT, prevSet.Encode(), pos, ts, 0)

			var fileBuf bytes.Buffer
			fileBuf.Write(binlogMagic)
			tap := newSegmentStreamTapOpts("mysql-bin.000001", tc.partSize, true, true)

			writeEv := func(raw []byte) {
				fileBuf.Write(raw)
				tap.observeBytes(raw)
			}
			writeEv(fde.RawData)
			writeEv(prevEv.RawData)

			for gno := int64(11); gno < 11+int64(tc.numTxns); gno++ {
				g, p1 := benchGTIDEvent(benchSIDBytes, gno, ts+uint32(gno), pos)
				b, p2 := crcQueryEvent("bench", "BEGIN", ts+uint32(gno), p1)
				tm, p3 := benchTableMapEvent(ts+uint32(gno), p2)
				rw, p4 := benchWriteRowsEvent(1650, ts+uint32(gno), p3)
				x, p5 := benchXIDEvent(uint64(gno), ts+uint32(gno), p4)
				pos = p5
				// Also verify concatenated multi-event slices (like pendingFormat+raw).
				var concat []byte
				concat = append(concat, g.RawData...)
				concat = append(concat, b.RawData...)
				writeEv(concat)
				writeEv(tm.RawData)
				writeEv(rw.RawData)
				writeEv(x.RawData)
			}
			rot, _ := crcRotateEvent("mysql-bin.000002", 4, ts+500, pos)
			writeEv(rot.RawData)

			dir := t.TempDir()
			openPath := filepath.Join(dir, "mysql-bin.000001.open.e1")
			if err := os.WriteFile(openPath, fileBuf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}

			// Compute reference disk facts BEFORE sealing/priming caches.
			refFacts, err := binlog.ReadSealFacts(openPath)
			if err != nil {
				t.Fatal(err)
			}
			refStart, refEnd, refPosOK := binlog.EventSpan(openPath)
			refSummary, refFirst, refLast, refSpanOK, err := binlog.ReadWindowSummaryAt(openPath, true)
			if err != nil {
				t.Fatal(err)
			}
			refETag := referenceETag(fileBuf.Bytes(), tc.partSize)

			// Seal through sealLocalFileWithTap and verify exact parity.
			runner := NewMySQLRunner(dir, WithFileMetaStore(&takeoverCatalog{}))
			task := tasks.Task{ID: "tap-test", ClusterKey: "ck", Epoch: 1}
			now := time.Now()
			sealed, err := runner.sealLocalFileWithTap(context.Background(), task, benchSourceUUID, openPath, 4, pos, now, now, tap)
			if err != nil {
				t.Fatalf("sealLocalFileWithTap: %v", err)
			}

			if sealed.SHA256 != refFacts.SHA256 {
				t.Fatalf("SHA256 mismatch: tap=%s disk=%s", sealed.SHA256, refFacts.SHA256)
			}
			if !refPosOK || uint32(sealed.StartPos) != refStart || uint32(sealed.EndPos) != refEnd {
				t.Fatalf("positions mismatch: tap=(%d,%d) disk=(%d,%d,ok=%v)", sealed.StartPos, sealed.EndPos, refStart, refEnd, refPosOK)
			}
			if !refSpanOK || sealed.FirstEventAt == nil || sealed.LastEventAt == nil || !sealed.FirstEventAt.Equal(refFirst) || !sealed.LastEventAt.Equal(refLast) {
				t.Fatalf("span mismatch: tap=(%v,%v) disk=(%v,%v)", sealed.FirstEventAt, sealed.LastEventAt, refFirst, refLast)
			}

			// Verify caches were primed: WalkOps should not open the sealed file on ReadWindowSummaryAt.
			info, err := os.Stat(sealed.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			cachedDigests, ok := binlog.CachedSealChecksums(sealed.FilePath, info)
			if !ok || cachedDigests.ETag != refETag || cachedDigests.SHA256 != refFacts.SHA256 {
				t.Fatalf("primed checksums mismatch: ok=%v got=%+v wantETag=%s", ok, cachedDigests, refETag)
			}
			gotSum, _, _, _, err := binlog.ReadWindowSummaryAt(sealed.FilePath, true)
			if err != nil {
				t.Fatal(err)
			}
			if gotSum.GTIDs.String() != refSummary.GTIDs.String() || gotSum.Previous != refSummary.Previous || gotSum.EventCount != refSummary.EventCount {
				t.Fatalf("primed summary mismatch:\n got=%+v\nwant=%+v", gotSum, refSummary)
			}
		})
	}
}

func referenceETag(data []byte, partSize int64) string {
	if int64(len(data)) <= partSize {
		s := md5.Sum(data)
		return hex.EncodeToString(s[:])
	}
	var concat []byte
	parts := 0
	for off := int64(0); off < int64(len(data)); off += partSize {
		end := off + partSize
		if end > int64(len(data)) {
			end = int64(len(data))
		}
		s := md5.Sum(data[off:end])
		concat = append(concat, s[:]...)
		parts++
	}
	final := md5.Sum(concat)
	return hex.EncodeToString(final[:]) + "-" + strconv.Itoa(parts)
}
