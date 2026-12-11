package meta

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"binlog_server/internal/tasks"

	"github.com/DATA-DOG/go-sqlmock"
	gomysql "github.com/go-sql-driver/mysql"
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

func TestCommitYieldFinishesPreviousRunInSameTx(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	store := newMySQLTaskStoreFromDB(db, time.Second)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT epoch FROM task_leases WHERE task_id = \? FOR UPDATE`).
		WithArgs("t1").
		WillReturnRows(sqlmock.NewRows([]string{"epoch"}).AddRow(int64(3)))
	mock.ExpectQuery(`SELECT run_id FROM backup_tasks WHERE id = \?`).
		WithArgs("t1").
		WillReturnRows(sqlmock.NewRows([]string{"run_id"}).AddRow("run-w1-e3"))
	mock.ExpectExec(`UPDATE backup_tasks`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE task_runs`).
		WithArgs(sql.NullTime{Time: now, Valid: true}, sql.NullString{String: "STOP_WITH_ERROR", Valid: true}, "run-w1-e3").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE task_leases`).
		WithArgs("t1", int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	n, err := store.CommitYield(context.Background(), tasks.YieldCommit{
		TaskID:           "t1",
		State:            string(tasks.StateFailed),
		Desired:          string(tasks.TaskDesiredRun),
		LastError:        "SOURCE_SWITCHOVER: uuid changed",
		Owner:            "",
		Epoch:            0,
		RunID:            "",
		FailedReason:     "SOURCE_SWITCHOVER",
		FailedAt:         now,
		FailedSpec:       2,
		UpdatedAt:        now,
		Release:          true,
		ReleaseEpoch:     3,
		ExpectEpoch:      3,
		ExpectGeneration: 7,
	})
	if err != nil {
		t.Fatalf("CommitYield err = %v", err)
	}
	if n != 1 {
		t.Fatalf("CommitYield rows = %d, want 1", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestExecUnderFenceRetriesBusyBufferToWriteFenced(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	store := newMySQLTaskStoreFromDB(db, time.Second)
	ctx := tasks.WithFenceIdentity(context.Background(), tasks.FenceIdentity{
		TaskID: "t1",
		Owner:  "worker-1",
		Epoch:  3,
	})

	// Attempt 1 hits mysql.ErrBusyBuffer on a stale pooled conn after SIGCONT.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT owner_worker_id, epoch FROM task_leases WHERE task_id = \? FOR UPDATE`).
		WithArgs("t1").
		WillReturnError(gomysql.ErrBusyBuffer)
	mock.ExpectRollback()

	// Attempt 2 retries on a fresh conn, sees epoch 4 owned by worker-2, and returns ErrWriteFenced.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT owner_worker_id, epoch FROM task_leases WHERE task_id = \? FOR UPDATE`).
		WithArgs("t1").
		WillReturnRows(sqlmock.NewRows([]string{"owner_worker_id", "epoch"}).AddRow("worker-2", int64(4)))
	mock.ExpectRollback()

	err = store.execUnderFence(ctx, "t1", func(context.Context, fenceExecer) error {
		t.Fatal("fenced callback must not run after takeover")
		return nil
	})
	if !errors.Is(err, tasks.ErrWriteFenced) {
		t.Fatalf("execUnderFence err = %v, want tasks.ErrWriteFenced", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
