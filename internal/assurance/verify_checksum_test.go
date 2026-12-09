package assurance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
)

type checksumMemObjectStore struct {
	bodies    map[string][]byte
	checksums map[string]string
	headCalls atomic.Int64
	openCalls atomic.Int64
}

func (s *checksumMemObjectStore) Head(_ context.Context, key string) (int64, error) {
	s.headCalls.Add(1)
	b, ok := s.bodies[key]
	if !ok {
		return 0, os.ErrNotExist
	}
	return int64(len(b)), nil
}

func (s *checksumMemObjectStore) HeadWithChecksum(_ context.Context, key string) (int64, string, error) {
	s.headCalls.Add(1)
	b, ok := s.bodies[key]
	if !ok {
		return 0, "", os.ErrNotExist
	}
	return int64(len(b)), s.checksums[key], nil
}

func (s *checksumMemObjectStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	s.openCalls.Add(1)
	b, ok := s.bodies[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// TestVerify_S3NativeChecksumSHA256AvoidsFullGETAndCatchesCorruption proves:
//  1. Single-part x-amz-checksum-sha256 verifies with 0 GET requests and 0 object bytes read.
//  2. A mismatched x-amz-checksum-sha256 opens KindObjectCorrupt without needing GET.
//  3. Multipart composite checksum-sha256 matches write-time primed cache with 0 GET requests.
//  4. Legacy stores returning empty checksum-sha256 automatically fall back to full GET.
//  5. DeepAuditEvery=1 and forced rechecks still execute full GET deep audits.
func TestVerify_S3NativeChecksumSHA256AvoidsFullGETAndCatchesCorruption(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	body := append([]byte{0xfe, 'b', 'i', 'n'}, bytes.Repeat([]byte{'x'}, 128)...)
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	b64Sum := base64.StdEncoding.EncodeToString(sum[:])

	row := VerifyRow{
		Name:             "mysql-bin.000001",
		Sealed:           true,
		Size:             int64(len(body)),
		SHA256:           hexSum,
		UploadState:      "UPLOADED",
		ObjectKey:        "prefix/c/uuid/mysql-bin.000001",
		UploadedAt:       now.Add(-time.Minute),
		RetentionRemoved: true,
	}

	t.Run("single-part match uses 0 GETs", func(t *testing.T) {
		obj := &checksumMemObjectStore{
			bodies:    map[string][]byte{row.ObjectKey: body},
			checksums: map[string]string{row.ObjectKey: b64Sum},
		}
		rep, err := Verify(context.Background(), dir, []VerifyRow{row}, obj, nil, Options{
			Now:            now,
			DeepAuditEvery: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 0 {
			t.Fatalf("unexpected findings: %+v", rep.Findings)
		}
		if obj.openCalls.Load() != 0 || rep.ObjectBytes != 0 {
			t.Fatalf("expected 0 GET calls / 0 bytes, got opens=%d bytes=%d", obj.openCalls.Load(), rep.ObjectBytes)
		}
		if got := rep.Coverage[row.Name].Object.Method; got != MethodHashed {
			t.Fatalf("object method = %s, want %s", got, MethodHashed)
		}
		if _, ok := rep.VerifiedAt[row.Name]; !ok {
			t.Fatalf("segment not marked VerifiedAt: %+v", rep.VerifiedAt)
		}
	})

	t.Run("single-part mismatch opens OBJECT_CORRUPT with 0 GETs", func(t *testing.T) {
		badSum := sha256.Sum256([]byte("corrupted"))
		obj := &checksumMemObjectStore{
			bodies:    map[string][]byte{row.ObjectKey: body},
			checksums: map[string]string{row.ObjectKey: base64.StdEncoding.EncodeToString(badSum[:])},
		}
		rep, err := Verify(context.Background(), dir, []VerifyRow{row}, obj, nil, Options{
			Now:            now,
			DeepAuditEvery: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if obj.openCalls.Load() != 0 {
			t.Fatalf("expected 0 GET calls on checksum mismatch, got %d", obj.openCalls.Load())
		}
		foundCorrupt := false
		for _, f := range rep.Findings {
			if f.Kind == KindObjectCorrupt && f.Subject == row.Name {
				foundCorrupt = true
			}
		}
		if !foundCorrupt {
			t.Fatalf("expected %s finding, got %+v", KindObjectCorrupt, rep.Findings)
		}
	})

	t.Run("multipart composite checksum matches primed cache with 0 GETs", func(t *testing.T) {
		mpDir := t.TempDir()
		mpPath := filepath.Join(mpDir, "mysql-bin.000002")
		if err := os.WriteFile(mpPath, body, 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(mpPath)
		if err != nil {
			t.Fatal(err)
		}
		composite := b64Sum + "-4"
		binlog.PrimeSealCaches(mpPath, info, binlog.PrimedSealFacts{
			SourceName: "mysql-bin.000002",
			Checksums:  binlog.SealChecksums{SHA256: hexSum, CompositeSHA256: composite},
		})
		mpRow := VerifyRow{
			Name:        "mysql-bin.000002",
			Sealed:      true,
			Size:        int64(len(body)),
			SHA256:      hexSum,
			UploadState: "UPLOADED",
			ObjectKey:   "prefix/c/uuid/mysql-bin.000002",
			UploadedAt:  now.Add(-time.Minute),
		}
		obj := &checksumMemObjectStore{
			bodies:    map[string][]byte{mpRow.ObjectKey: body},
			checksums: map[string]string{mpRow.ObjectKey: composite},
		}
		rep, err := Verify(context.Background(), mpDir, []VerifyRow{mpRow}, obj, nil, Options{
			Now:            now,
			DeepAuditEvery: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if obj.openCalls.Load() != 0 || rep.ObjectBytes != 0 {
			t.Fatalf("expected 0 GETs for multipart cached composite SHA-256, got opens=%d bytes=%d", obj.openCalls.Load(), rep.ObjectBytes)
		}
		if got := rep.Coverage[mpRow.Name].Object.Method; got != MethodHashed {
			t.Fatalf("object method = %s, want %s", got, MethodHashed)
		}
	})

	t.Run("legacy store empty checksum falls back to full GET", func(t *testing.T) {
		obj := &checksumMemObjectStore{
			bodies:    map[string][]byte{row.ObjectKey: body},
			checksums: map[string]string{}, // empty: legacy S3
		}
		rep, err := Verify(context.Background(), dir, []VerifyRow{row}, obj, nil, Options{
			Now:            now,
			DeepAuditEvery: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if obj.openCalls.Load() != 1 || rep.ObjectBytes != int64(len(body)) {
			t.Fatalf("expected fallback GET, got opens=%d bytes=%d", obj.openCalls.Load(), rep.ObjectBytes)
		}
	})

	t.Run("sampled deep audit and forced recheck still perform full GET", func(t *testing.T) {
		obj := &checksumMemObjectStore{
			bodies:    map[string][]byte{row.ObjectKey: body},
			checksums: map[string]string{row.ObjectKey: b64Sum},
		}
		if _, err := Verify(context.Background(), dir, []VerifyRow{row}, obj, nil, Options{
			Now:            now,
			DeepAuditEvery: 1, // sample 100%
		}); err != nil {
			t.Fatal(err)
		}
		if obj.openCalls.Load() != 1 {
			t.Fatalf("DeepAuditEvery=1 expected 1 GET, got %d", obj.openCalls.Load())
		}

		obj2 := &checksumMemObjectStore{
			bodies:    map[string][]byte{row.ObjectKey: body},
			checksums: map[string]string{row.ObjectKey: b64Sum},
		}
		if _, err := Verify(context.Background(), dir, []VerifyRow{row}, obj2, nil, Options{
			Now:             now,
			RotationPeriods: 1, // ensure the object is scheduled this pass
			DeepAuditEvery:  -1,
			OpenFindings:    []Finding{{Kind: KindObjectCorrupt, Subject: row.Name}},
		}); err != nil {
			t.Fatal(err)
		}
		if obj2.openCalls.Load() != 1 {
			t.Fatalf("open OBJECT_CORRUPT recheck expected 1 GET, got %d", obj2.openCalls.Load())
		}
	})
}
