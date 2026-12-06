package tasks

import (
	"context"
	"path/filepath"
	"testing"

	"binlog_server/internal/healthstore"
)

func TestFileFindingStore_SurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FindingFileName)
	a := NewScheduler(WithDataDir(dir), WithFindingStore(NewFileFindingStore(path)))
	a.Report(Finding{TaskID: "3", Kind: FindingDumpCleanupPersistFailed, Detail: "x"})
	a.Report(Finding{TaskID: "3", Kind: FindingEventPersistFailed, Subject: "TASK_STARTED", Severity: FindingWarning})
	a.Resolve("3", FindingEventPersistFailed, "TASK_STARTED")
	a.FlushFindings(context.Background())

	b := NewScheduler(WithDataDir(dir), WithFindingStore(NewFileFindingStore(path)))
	if err := b.LoadOpenFindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := openFinding(b, "3", FindingDumpCleanupPersistFailed); !ok {
		t.Fatalf("open finding lost across restart: %+v", b.FindingStats().Open)
	}
	if _, ok := openFinding(b, "3", FindingEventPersistFailed); ok {
		t.Fatalf("resolved finding came back open")
	}
	all, err := b.ListFindings(context.Background(), "3", true, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("history %+v err %v", all, err)
	}
	// The data_dir listing still shows no task for the findings file.
	if items := b.ListTasks(); len(items) != 0 {
		t.Fatalf("findings file listed as a task: %+v", items)
	}
}

func TestOpenFindingCounts_StandaloneDeduplicatesPersistedLegacyAndManaged(t *testing.T) {
	data := t.TempDir()
	legacyStore := NewFileFindingStore(filepath.Join(data, FindingFileName))
	s := NewScheduler(WithDataDir(data), WithFindingStore(legacyStore))
	task, dir := evalTask(t, s, data)
	writeAlertSegment(t, filepath.Join(dir, "mysql-bin.000001"), 37, 38)
	writeAlertSegment(t, filepath.Join(dir, "mysql-bin.000002"), 39, 40)
	copyFile(t, filepath.Join(dir, "mysql-bin.000002"), filepath.Join(dir, "mysql-bin.000002.sealed.e3"))
	ctx := context.Background()
	// Persist the same finding directly in the legacy file store (outside s.findings.open).
	if err := legacyStore.UpsertFinding(ctx, Finding{
		TaskID:   task.ID,
		Kind:     FindingSegmentOverlap,
		Subject:  "mysql-bin.000002.sealed.e3",
		Severity: FindingCritical,
		Detail:   "legacy persisted duplicate",
	}); err != nil {
		t.Fatal(err)
	}
	hs := healthstore.NewFileStore(filepath.Join(data, healthstore.HealthFileName))
	e := newEval(t, s, hs)
	if err := e.SweepNow(ctx); err != nil {
		t.Fatal(err)
	}
	api, err := s.ListFindings(ctx, task.ID, false, 50)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := s.OpenFindingCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(api) != 1 || counts[task.ID] != 1 {
		t.Fatalf("dedup mismatch: ListFindings=%d OpenFindingCounts=%d, want 1", len(api), counts[task.ID])
	}
}
