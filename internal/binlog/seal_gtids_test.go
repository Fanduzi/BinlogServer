// Package binlog provides module-level functionality for binlog.
// input: synthetic multi-stint chains, sealed index snapshots and rewritten segments
// output: full-scan equivalence, incremental backfill, retention and invalidation regressions
// pos: coverage of the persisted sealed resume index
// note: if this file changes, update this header and module README.md.
package binlog

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func requireResumeStamp(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sealedStamp(info); !ok {
		t.Skip("file identity/change stamps unavailable")
	}
}

func TestSealedResumeIndexMatchesScan(t *testing.T) {
	dir := t.TempDir()
	a, b := storageUUID, ledgerLiveUUID
	sealed := []string{"mysql-bin.000001", b + ".mysql-bin.000001", a + "~2.mysql-bin.000001.sealed.e6"}
	for i, n := range sealed {
		writeNamedGTIDs(t, filepath.Join(dir, n), []string{a, b, a}[i], nil, []int64{int64(i + 1), int64(i + 4)}, nil)
	}
	requireResumeStamp(t, filepath.Join(dir, sealed[0]))
	indexPath := filepath.Join(dir, sealGTIDsFile)
	if err := RecordSealedGTIDs(filepath.Join(dir, sealed[0])); err != nil {
		t.Fatal(err)
	}
	if idx := loadSealGTIDs(dir); len(idx) != 1 || idx[sealed[0]].GTIDs != a+":1:4" {
		t.Fatalf("seal did not record the segment: %+v", idx)
	}

	assertEqualsScan := func() {
		t.Helper()
		l := LedgerAt(dir)
		segs, err := l.Segments()
		if err != nil {
			t.Fatal(err)
		}
		want := GTIDSet{}
		for _, seg := range segs {
			if !seg.Named.Open {
				summary, err := l.Summary(seg.Name) // legacy full-scan path
				if err != nil {
					t.Fatal(err)
				}
				want.AddAll(summary.GTIDs)
			}
			summaryCache.forget(seg.Path)
		}
		if got := LedgerAt(dir).SealedStored().String(); got != want.String() {
			t.Fatalf("indexed set %q differs from full scan %q", got, want.String())
		}
	}
	assertEqualsScan() // two unindexed stints, including a return to A

	// Check a plausible overclaim, not just malformed JSON. The checksum must
	// reject the altered set before the resume can skip transactions on A.
	body, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	forged := bytes.Replace(body, []byte(`"`+a+`:1:4"`), []byte(`"`+a+`:1-9"`), 1)
	if bytes.Equal(forged, body) {
		t.Fatal("fixture did not change the index")
	}
	for _, bad := range [][]byte{forged, body[:len(body)-1]} {
		if err := os.WriteFile(indexPath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		assertEqualsScan()
		if len(loadSealGTIDs(dir)) != len(sealed) {
			t.Fatal("bad index was not rebuilt")
		}
	}

	// Retention can leave index records on disk, and renames must not bind a
	// cached record to a different name. Only newly listed segments are used.
	if err := os.Remove(filepath.Join(dir, sealed[0])); err != nil {
		t.Fatal(err)
	}
	if got := LedgerAt(dir).SealedStored(); got.Has(a, 1) || got.Has(a, 4) {
		t.Fatalf("claimed a deleted segment: %s", got)
	}
	if err := os.Rename(filepath.Join(dir, sealed[2]), filepath.Join(dir, sealed[2]+".gone")); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < 10; i++ {
		writeGTIDSegment(t, filepath.Join(dir, fmt.Sprintf("%s~2.mysql-bin.%06d", a, i)), nil, int64(i), int64(i*2), int64(i*3))
		assertEqualsScan()
	}
	idx := loadSealGTIDs(dir)
	for _, deleted := range []string{sealed[0], sealed[2]} {
		if _, ok := idx[deleted]; ok {
			t.Fatalf("retention record for %s wasn't pruned", deleted)
		}
	}
	ForgetFile(filepath.Join(dir, sealed[1]))
	if _, ok := loadSealGTIDs(dir)[sealed[1]]; ok {
		t.Fatal("rehash invalidation left a persisted summary")
	}
	assertEqualsScan()
}

func TestSealedResumeIndexDoesNotMaskUnreadable(t *testing.T) {
	for _, fault := range []string{"checksum", "truncation"} {
		t.Run(fault, func(t *testing.T) {
			dir := copyLedgerDir(t, filepath.Join("testdata", "ledger", "live"))
			name := "mysql-bin.000004"
			path := filepath.Join(dir, name)
			requireResumeStamp(t, path)
			if err := RecordSealedGTIDs(path); err != nil {
				t.Fatal(err)
			}
			entry, ok := loadSealGTIDs(dir)[name]
			if !ok {
				t.Fatal("sealed fixture was not indexed")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if fault == "checksum" {
				raw[len(raw)-1] ^= 1 // last event CRC32, not the event body
			} else {
				raw = raw[:3]
			}
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			l := LedgerAt(dir)
			if reason, bad := l.SegmentUnreadable(name); !bad {
				t.Fatalf("%s hidden by index: %s", fault, reason)
			}
			l.SealedStored()
			if loadSealGTIDs(dir)[name] != entry {
				t.Fatal("persisted a newly corrupt segment as healthy")
			}
		})
	}
}

func TestSealedResumeIndexDoesNotMaskDamage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rotate string
		pos    []uint32
	}{
		{"stray rotate", "mysql-bin.000001", []uint32{100, 200}},
		{"position regression", "mysql-bin.000002", []uint32{200, 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			name := storageUUID + "~2.mysql-bin.000001"
			path := filepath.Join(dir, name)
			writeNamedGTIDs(t, path, storageUUID, []string{"mysql-bin.000002"}, []int64{1, 2}, []uint32{100, 200})
			requireResumeStamp(t, path)
			if err := RecordSealedGTIDs(path); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			// Same size and mtime after an in-place rewrite. Cross a ctime tick.
			time.Sleep(20 * time.Millisecond)
			writeNamedGTIDs(t, path, storageUUID, []string{tc.rotate}, []int64{8, 9}, tc.pos)
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			l := LedgerAt(dir)
			if problem, ok := l.Damage("", "", "mysql"); !ok || problem.Segment != name || !l.IsDamaged() {
				t.Fatalf("stale index hid damage: %+v, %v", problem, ok)
			}
			if got := l.SealedStored().String(); got != storageUUID+":8-9" {
				t.Fatalf("damaged segment did not get legacy fallback: %s", got)
			}
			if loadSealGTIDs(dir)[name].GTIDs != storageUUID+":1-2" {
				t.Fatal("cached a damaged segment as healthy")
			}
		})
	}
}
