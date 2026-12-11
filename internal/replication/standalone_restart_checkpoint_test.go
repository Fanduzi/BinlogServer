package replication

import (
	"context"
	"testing"

	"binlog_server/internal/tasks"
)

func TestResolveRunStart_StartFromDiskSeedsCheckpointStore(t *testing.T) {
	dir := t.TempDir()
	cpStore := tasks.NewMemoryCheckpointStore()
	runner := NewMySQLRunner(dir, WithCheckpointStore(cpStore))
	runner.fetcher = &fakeSourceMetaFetcher{
		serverUUID: "24bc785e-9a61-11e1-8a5d-080027635ef5",
		status:     MasterStatus{File: "binlog.000007", Pos: 159349},
	}

	task := tasks.Task{
		ID:                "1",
		Epoch:             2,
		KeepLocalSegments: true,
		StartFromDisk:     true,
		Source: tasks.SourceConfig{
			Host:   "127.0.0.1",
			Port:   3306,
			Flavor: "mysql",
		},
		Start: tasks.StartConfig{
			Mode: tasks.StartModeFilePos,
			File: "binlog.000007",
			Pos:  159349,
		},
	}

	rs, err := runner.resolveRunStart(context.Background(), task)
	if err != nil {
		t.Fatalf("resolveRunStart: %v", err)
	}
	if !rs.checkpointExists || rs.stored.File != "binlog.000007" || rs.stored.Pos != 159349 {
		t.Fatalf("unexpected runStart stored checkpoint: exists=%v %+v", rs.checkpointExists, rs.stored)
	}

	loaded, ok, err := cpStore.LoadCheckpoint(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if !ok || loaded.File != "binlog.000007" || loaded.Pos != 159349 || loaded.UpdatedAt.IsZero() {
		t.Fatalf("expected seeded checkpoint in store, got ok=%v %+v", ok, loaded)
	}
}
