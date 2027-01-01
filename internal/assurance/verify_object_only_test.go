package assurance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"
)

func TestVerify_SkipLocalChecksUploadedObjectsWithoutFalseMissingLocal(t *testing.T) {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	goodBytes := []byte{0xfe, 'b', 'i', 'n', 1, 2, 3, 4}
	sum := sha256.Sum256(goodBytes)
	digest := hex.EncodeToString(sum[:])

	objs := &memObjects{obj: map[string][]byte{
		"prefix/mysql-bin.000001": append([]byte(nil), goodBytes...),
	}}
	rows := []VerifyRow{
		{
			Name: "mysql-bin.000001", Sealed: true, Size: int64(len(goodBytes)),
			SHA256: digest, UploadState: "UPLOADED", ObjectKey: "prefix/mysql-bin.000001",
			SealedAt: now.Add(-time.Hour), UploadedAt: now.Add(-30 * time.Minute),
		},
		{
			Name: "mysql-bin.000002", Sealed: true, Size: 64,
			UploadState: "LOCAL_ONLY", SealedAt: now.Add(-10 * time.Minute),
		},
	}
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	rep, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now:             now,
		CatalogComplete: true,
		SkipLocal:       true,
		RotationPeriods: 1,
		OpenFindings: []Finding{
			{Kind: KindVerifyFailed, Subject: "mysql-bin.000001", Severity: SeverityCritical, Detail: DetailParse},
			{Kind: KindLocalUnreadable, Subject: "mysql-bin.000002", Severity: SeverityWarning, Detail: DetailUnreadable},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("unexpected findings on clean object-only pass: %+v", rep.Findings)
	}
	if len(rep.Closed) != 0 {
		t.Fatalf("SkipLocal pass must not close local-only findings: %+v", rep.Closed)
	}
	if rep.LocalErr != nil {
		t.Fatalf("SkipLocal pass must not touch local disk: LocalErr=%v", rep.LocalErr)
	}
	if _, ok := rep.VerifiedAt["mysql-bin.000001"]; ok {
		t.Fatalf("segment with open VERIFY_FAILED must not advance VerifiedAt")
	}

	// Clean pass without open local findings advances VerifiedAt for uploaded segments only.
	repClean, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now:             now,
		CatalogComplete: true,
		SkipLocal:       true,
		RotationPeriods: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := repClean.VerifiedAt["mysql-bin.000001"]; !ok {
		t.Fatalf("expected clean uploaded object to advance VerifiedAt: %+v", repClean.Coverage["mysql-bin.000001"])
	}
	if _, ok := repClean.VerifiedAt["mysql-bin.000002"]; ok {
		t.Fatalf("local-only segment must not advance VerifiedAt during SkipLocal pass")
	}
	rep = repClean

	// Corrupt object bytes -> opens OBJECT_CORRUPT.
	badBytes := append([]byte(nil), goodBytes...)
	badBytes[len(badBytes)-1] ^= 0xff
	objs.obj["prefix/mysql-bin.000001"] = badBytes
	rep2, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now: now.Add(25 * time.Hour), CatalogComplete: true, SkipLocal: true, RotationPeriods: 1,
		LastVerified: rep.VerifiedAt, LastRead: rep.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinding(rep2.Findings, KindObjectCorrupt, "mysql-bin.000001") {
		t.Fatalf("expected OBJECT_CORRUPT, got %+v", rep2.Findings)
	}

	// Restore valid object bytes -> closes OBJECT_CORRUPT on next period.
	objs.obj["prefix/mysql-bin.000001"] = append([]byte(nil), goodBytes...)
	rep3, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now: now.Add(50 * time.Hour), CatalogComplete: true, SkipLocal: true, RotationPeriods: 1,
		OpenFindings: rep2.Findings, LastVerified: rep2.VerifiedAt, LastRead: rep2.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep3.Findings) != 0 {
		t.Fatalf("expected clean repair pass, got %+v", rep3.Findings)
	}
	if len(rep3.Closed) != 1 || rep3.Closed[0].Finding.Kind != KindObjectCorrupt {
		t.Fatalf("expected OBJECT_CORRUPT closure, got %+v", rep3.Closed)
	}

	// Delete object -> opens I6_MISSING_OBJECT.
	delete(objs.obj, "prefix/mysql-bin.000001")
	rep4, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now: now.Add(51 * time.Hour), CatalogComplete: true, SkipLocal: true, RotationPeriods: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinding(rep4.Findings, KindObjectMissing, "mysql-bin.000001") {
		t.Fatalf("expected I6_MISSING_OBJECT, got %+v", rep4.Findings)
	}

	// Restore object -> closes I6_MISSING_OBJECT.
	objs.obj["prefix/mysql-bin.000001"] = append([]byte(nil), goodBytes...)
	rep5, err := Verify(context.Background(), missingDir, rows, objs, nil, Options{
		Now: now.Add(52 * time.Hour), CatalogComplete: true, SkipLocal: true, RotationPeriods: 1,
		OpenFindings: rep4.Findings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep5.Closed) != 1 || rep5.Closed[0].Finding.Kind != KindObjectMissing {
		t.Fatalf("expected I6_MISSING_OBJECT closure, got %+v", rep5.Closed)
	}
}
