package binlog

import (
	"os"
	"path/filepath"
	"time"
)

// SealChecksums holds precomputed S3 verification digests for a sealed segment
// captured during the write-time stream pass.
type SealChecksums struct {
	ETag            string // S3 single-part MD5 or multipart MD5-N ETag (16 MiB parts)
	SHA256          string // whole-file lowercase hex SHA-256
	CompositeSHA256 string // base64(SHA-256) for <=16 MiB, or base64(SHA256(part_sha256s))-N for >16 MiB
}

var sealETagCache stampCache[SealChecksums]

// CachedSealChecksums returns write-time precomputed S3 digests for localPath
// when the file's (size, mtime, ctime) still matches.
func CachedSealChecksums(localPath string, info os.FileInfo) (SealChecksums, bool) {
	if localPath == "" || info == nil {
		return SealChecksums{}, false
	}
	st := FileStamp{Size: info.Size(), MTime: info.ModTime(), CTime: changeTime(info)}
	return sealETagCache.get(localPath, st)
}

// PrimedSealFacts is the complete set of segment facts observed in memory
// while streaming bytes to disk, avoiding redundant post-seal disk re-reads.
type PrimedSealFacts struct {
	SourceName   string
	StartPos     uint32
	EndPos       uint32
	HasPositions bool
	Summary      SegmentSummary
	FirstEventAt time.Time
	LastEventAt  time.Time
	HasSpan      bool
	CRCValid     bool
	PosRegressed bool
	StrayRotate  bool
	Checksums    SealChecksums
}

// PrimeSealCaches populates all in-memory stamp caches and the append-only
// .seal-gtids-v1 journal from facts captured during the write pass, eliminating
// post-seal disk scans across rotate, /window, evaluator, and S3 ETag verification.
func PrimeSealCaches(sealedPath string, info os.FileInfo, facts PrimedSealFacts) {
	if sealedPath == "" || info == nil {
		return
	}
	st := FileStamp{Size: info.Size(), MTime: info.ModTime(), CTime: changeTime(info)}

	if facts.Checksums.ETag != "" || facts.Checksums.SHA256 != "" {
		sealETagCache.put(sealedPath, st, facts.Checksums)
	}
	if !facts.CRCValid {
		return
	}
	if facts.HasPositions && facts.EndPos > 0 {
		positionsCache.put(sealedPath, st, positionsCacheEntry{
			start: facts.StartPos,
			end:   facts.EndPos,
			ok:    true,
		})
	}
	summaryCache.put(sealedPath, st, facts.Summary)
	windowSummaryCache.put(sealedPath+"\x00sealed", st, windowSummaryEntry{
		summary: facts.Summary,
		first:   facts.FirstEventAt,
		last:    facts.LastEventAt,
		spanOK:  facts.HasSpan,
	})
	sealedCorruptCache.put(sealedPath, st, "")
	if !facts.PosRegressed && !facts.StrayRotate && facts.SourceName != "" {
		damageCache.put(sealedPath+"\x00"+facts.SourceName, st, damageCacheEntry{})
	}
	if !facts.PosRegressed && !facts.StrayRotate {
		if stamp, ok := sealedStamp(info); ok {
			name := filepath.Base(sealedPath)
			entry := sealedGTIDEntry{Stamp: stamp, GTIDs: facts.Summary.GTIDs.String()}
			if err := appendSealGTID(filepath.Dir(sealedPath), name, entry); err != nil {
				// Best-effort resume index; restart falls back to disk scan.
				return
			}
		}
	}
}
