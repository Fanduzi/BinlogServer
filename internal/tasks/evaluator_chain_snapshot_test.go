// Package tasks provides module-level functionality for tasks.
// input: an evaluator pass with a probe on the chain-ledger snapshot seam
// output: proof that the ledger lists the directory inside the chain-lock hold, not after release
// pos: evaluator test for the h1run9 phantom SEGMENT_OVERLAP (lazy LedgerAt read outside the hold)
// note: if this file changes, update this header and module README.md.
package tasks

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/healthstore"
)

// TestEvaluator_ChainLedgerListedInsideChainLock guards the h1run9 snapshot
// tear. chainFactsInto reads the order and catalog rows under HoldChain; the
// ledger must be materialized in the same hold. A lazy LedgerAt lists the
// directory inside CheckBody — after release — and can pair a sealed segment
// with the open copy a rotate renamed after the order was read.
func TestEvaluator_ChainLedgerListedInsideChainLock(t *testing.T) {
	data := t.TempDir()
	s := NewScheduler(WithDataDir(data))
	task, dir := evalTask(t, s, data)
	writeAlertSegment(t, filepath.Join(dir, "mysql-bin.000001"), 37, 38)
	store := healthstore.NewFileStore(filepath.Join(data, healthstore.HealthFileName))
	e := newEval(t, s, store)

	var probed, outside atomic.Bool
	orig := chainSnapshotLedger
	chainSnapshotLedger = func(d string) (*binlog.Ledger, error) {
		probed.Store(true)
		// While this pass holds the chain lock the probe cannot acquire it
		// (TryHoldChain waits, then reports failure). A successful acquire
		// means the seam ran after release — the lazy-ledger regression.
		if rel, ok := s.TryHoldChain(task.ID, 50*time.Millisecond); ok {
			rel()
			outside.Store(true)
		}
		return orig(d)
	}
	defer func() { chainSnapshotLedger = orig }()

	if _, err := e.EvaluateNow(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	if !probed.Load() {
		t.Fatal("the chain ledger was never materialized through the snapshot seam")
	}
	if outside.Load() {
		t.Fatal("the chain ledger was listed outside the chain lock; a rotate between the order read and the listing pairs a sealed file with its open copy (h1run9 phantom SEGMENT_OVERLAP)")
	}
}
