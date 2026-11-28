package health

import (
	"testing"
	"time"
)

func TestReconcileDoesNotCloseMetaLockStalled(t *testing.T) {
	open := []Finding{{
		TaskID: "_cluster", Kind: "META_LOCK_STALLED", Subject: "t1", Severity: Critical,
	}}
	f := &Facts{TaskID: "_cluster", Now: time.Unix(0, 0), Complete: map[Scope]bool{ScopeTaskState: true, ScopeSignals: true}}
	ts, _ := DefaultRegistry().Reconcile(open, f)
	for _, tr := range ts {
		if tr.Kind == "META_LOCK_STALLED" {
			t.Fatalf("reconcile touched META_LOCK_STALLED: %+v", tr)
		}
	}
}
