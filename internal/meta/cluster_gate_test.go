package meta

import (
	"context"
	"testing"
	"time"

	"binlog_server/internal/tasks"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestCommitYieldRejectsStaleLeaseEpoch verifies that CommitYield checks the
// locked task_leases.epoch against row.ExpectEpoch and returns (0, nil)
// without updating backup_tasks when another worker has already bumped the
// lease epoch.
func TestCommitYieldRejectsStaleLeaseEpoch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	store := newMySQLTaskStoreFromDB(db, time.Second)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT epoch FROM task_leases WHERE task_id = \? FOR UPDATE`).
		WithArgs("t1").
		WillReturnRows(sqlmock.NewRows([]string{"epoch"}).AddRow(int64(2)))
	mock.ExpectRollback()

	n, err := store.CommitYield(context.Background(), tasks.YieldCommit{
		TaskID:           "t1",
		State:            string(tasks.StateLeaseDegraded),
		Desired:          string(tasks.TaskDesiredRun),
		ExpectEpoch:      1,
		ExpectGeneration: 4,
		UpdatedAt:        time.Now(),
	})
	if err != nil {
		t.Fatalf("CommitYield err = %v, want nil", err)
	}
	if n != 0 {
		t.Fatalf("CommitYield rows = %d, want 0 for stale lease epoch", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
