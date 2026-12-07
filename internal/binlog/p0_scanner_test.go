package binlog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTransactionQueryEffect_XAStartBeginsTransaction(t *testing.T) {
	if got := TransactionQueryEffect("XA START 'tx1'", false); got != QueryBegins {
		t.Fatalf("XA START = %v, want QueryBegins", got)
	}
	if got := TransactionQueryEffect("XA BEGIN 'tx1'", false); got != QueryBegins {
		t.Fatalf("XA BEGIN = %v, want QueryBegins", got)
	}
	if got := TransactionQueryEffect("INSERT INTO t VALUES (1)", true); got != QueryInside {
		t.Fatalf("DML inside XA = %v, want QueryInside", got)
	}
	if got := TransactionQueryEffect("XA COMMIT 'tx1'", true); got != QueryCommits {
		t.Fatalf("XA COMMIT = %v, want QueryCommits", got)
	}
}

func TestForgetFile_InvalidatesDamageAndSealSumsCaches(t *testing.T) {
	dir := t.TempDir()
	seg := filepath.Join(dir, "mysql-bin.000001")
	if err := os.WriteFile(seg, []byte("fe-bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(seg)
	if err != nil {
		t.Fatal(err)
	}
	st := StampOf(info)
	damageKey := seg + "\x00mysql-bin.000001"
	damageCache.put(damageKey, st, damageCacheEntry{damaged: false})

	sumsPath := filepath.Join(dir, SealSumsFileName)
	if err := os.WriteFile(sumsPath, []byte("mysql-bin.000001 6 deadbeef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sumsInfo, err := os.Stat(sumsPath)
	if err != nil {
		t.Fatal(err)
	}
	sumsStamp := StampOf(sumsInfo)
	sealSumsCache.put(sumsPath, sumsStamp, map[string]SealSum{"mysql-bin.000001": {SHA256: "deadbeef", Size: 6}})

	ForgetFile(seg)

	if _, ok := damageCache.get(damageKey, st); ok {
		t.Fatal("ForgetFile failed to invalidate damageCache entry for segment")
	}
	if _, ok := sealSumsCache.get(sumsPath, sumsStamp); ok {
		t.Fatal("ForgetFile failed to invalidate sealSumsCache entry for parent ledger")
	}
}
