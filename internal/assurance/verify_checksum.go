package assurance

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"binlog_server/internal/binlog"
)

// defaultDeepAuditEvery runs a full-GET deep audit on 1 in 100 routine objects
// even when S3 returns native x-amz-checksum-sha256, catching silent server
// metadata bugs without downloading 100% of stored terabytes.
const defaultDeepAuditEvery = 100

// ChecksumObjectStore is an optional extension of ObjectStore that returns S3
// native x-amz-checksum-sha256 metadata alongside size in a single HEAD call.
// Legacy stores that return an empty checksum fall back automatically to GET.
type ChecksumObjectStore interface {
	ObjectStore
	HeadWithChecksum(ctx context.Context, key string) (size int64, checksumSHA256 string, err error)
}

func (p *pass) headObject(key string) (int64, string, error) {
	if cs, ok := p.objects.(ChecksumObjectStore); ok {
		return cs.HeadWithChecksum(p.ctx, key)
	}
	size, err := p.objects.Head(p.ctx, key)
	return size, "", err
}

func (p *pass) deepAuditSelected(name string) bool {
	every := p.opt.DeepAuditEvery
	if every < 0 {
		return false
	}
	if every == 0 {
		every = defaultDeepAuditEvery
	}
	if every == 1 {
		return true
	}
	slot := uint64(p.now.Unix()) / uint64(periodOf(p.opt.Period)/1e9)
	sum := sha256.Sum256([]byte("deep-audit:" + name))
	h := binary.BigEndian.Uint64(sum[:8])
	return (h+slot)%uint64(every) == 0
}

// tryVerifyObjectChecksum attempts zero-GET verification against S3 native
// x-amz-checksum-sha256. It returns handled=true when the checksum decisively
// passed or failed (OBJECT_CORRUPT); handled=false falls through to full GET.
func (p *pass) tryVerifyObjectChecksum(w work, digest, source string, parse bool) bool {
	s := w.s
	if parse || w.tier == tierForced || p.openKind(s.row.Name, KindObjectCorrupt) || s.objChecksumSHA256 == "" || p.deepAuditSelected(s.row.Name) {
		return false
	}
	want, ok := expectedS3ChecksumSHA256(s, digest)
	if !ok {
		return false
	}
	s.cov.Object = Check{
		Method:      MethodHashed,
		Reason:      tierReason(w.tier) + " (s3 checksum-sha256)",
		Digest:      source,
		Found:       true,
		SizeChecked: s.cov.Object.SizeChecked || source == "local",
	}
	if s.objChecksumSHA256 != want {
		p.rep.Findings = append(p.rep.Findings, *objectFinding(
			KindObjectCorrupt,
			s.row.Name,
			"object checksum-sha256 differs",
			fmt.Sprintf("object=%s want=%s source=%s", s.objChecksumSHA256, want, source),
		))
	}
	p.rep.Coverage[s.row.Name] = s.cov
	return true
}

func expectedS3ChecksumSHA256(s *seg, hexDigest string) (string, bool) {
	// Multipart S3 checksums carry a "-<partCount>" suffix. Compare against the
	// write-time cached 16 MiB composite SHA-256 when the local file is present.
	if strings.Contains(s.objChecksumSHA256, "-") {
		if s.localInfo != nil {
			if cached, ok := binlog.CachedSealChecksums(s.path, s.localInfo); ok && cached.CompositeSHA256 != "" {
				return cached.CompositeSHA256, true
			}
		}
		return "", false
	}
	raw, err := hex.DecodeString(strings.TrimSpace(hexDigest))
	if err != nil || len(raw) != sha256.Size {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(raw), true
}
