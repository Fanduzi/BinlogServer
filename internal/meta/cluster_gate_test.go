package meta

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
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

func TestCommitChainOwnerGoneAndBack(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 5, 0, 0, time.UTC)

	t.Run("CommitChainOwnerGone updates unowned LEASE_DEGRADED row", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := newMySQLTaskStoreFromDB(db, time.Second)

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT owner_worker_id, lease_expire_at, NOW\(6\) FROM task_leases WHERE task_id = \? FOR UPDATE`).
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"owner_worker_id", "lease_expire_at", "now"}).AddRow("", now.Add(-time.Second), now))
		mock.ExpectExec(`UPDATE backup_tasks`).
			WithArgs("CHAIN_OWNER_GONE", now, "CHAIN_OWNER_GONE: chain owner w1 heartbeat expired", now, "t1", int64(5)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		n, err := store.CommitChainOwnerGone(context.Background(), "t1", 5, "CHAIN_OWNER_GONE", "CHAIN_OWNER_GONE: chain owner w1 heartbeat expired", now, now)
		if err != nil || n != 1 {
			t.Fatalf("CommitChainOwnerGone n=%d err=%v, want 1, nil", n, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CommitChainOwnerGone skips when a live lease holder exists", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := newMySQLTaskStoreFromDB(db, time.Second)

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT owner_worker_id, lease_expire_at, NOW\(6\) FROM task_leases WHERE task_id = \? FOR UPDATE`).
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"owner_worker_id", "lease_expire_at", "now"}).AddRow("w1", now.Add(time.Minute), now))
		mock.ExpectRollback()

		n, err := store.CommitChainOwnerGone(context.Background(), "t1", 5, "CHAIN_OWNER_GONE", "gone", now, now)
		if err != nil || n != 0 {
			t.Fatalf("CommitChainOwnerGone with live holder n=%d err=%v, want 0, nil", n, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CommitChainOwnerBack folds FAILED/CHAIN_OWNER_GONE back to LEASE_DEGRADED", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := newMySQLTaskStoreFromDB(db, time.Second)

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT owner_worker_id, lease_expire_at, NOW\(6\) FROM task_leases WHERE task_id = \? FOR UPDATE`).
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"owner_worker_id", "lease_expire_at", "now"}).AddRow("", now.Add(-time.Second), now))
		mock.ExpectExec(`UPDATE backup_tasks`).
			WithArgs(now, "t1", int64(6)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		n, err := store.CommitChainOwnerBack(context.Background(), "t1", 6, now)
		if err != nil || n != 1 {
			t.Fatalf("CommitChainOwnerBack n=%d err=%v, want 1, nil", n, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMySQLTaskStore_ScanTaskReadsFailedAndTailUnreadableColumns(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := newMySQLTaskStoreFromDB(db, time.Second)

	failedAt := time.Date(2026, 12, 11, 10, 5, 0, 0, time.UTC)
	tailSince := time.Date(2026, 12, 11, 10, 4, 0, 0, time.UTC)
	rows := sqlmock.NewRows(taskRowColumns()).AddRow(
		"9", "gone-task", "gone-key", "FAILED", "CHAIN_OWNER_GONE: expired", "", int64(2), "",
		`{"host":"127.0.0.1","port":3306,"user":"repl","flavor":"mysql","server_id":200001}`,
		`{"mode":"LATEST"}`, `{"dir":"./data"}`, failedAt,
		"RUN", int64(2), int64(2), int64(2), int64(0), int64(0),
		"", 0, int64(8), "CHAIN_OWNER_GONE", failedAt, tailSince,
	)
	mock.ExpectQuery(`SELECT .* FROM backup_tasks WHERE id = \?`).WithArgs("9").WillReturnRows(rows)

	got, err := store.GetTask(context.Background(), "9")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.FailedReason != "CHAIN_OWNER_GONE" || !got.FailedAt.Equal(failedAt) || !got.TailUnreadableSince.Equal(tailSince) {
		t.Fatalf("scanTask missed ownership columns: reason=%q failedAt=%v tailSince=%v",
			got.FailedReason, got.FailedAt, got.TailUnreadableSince)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLTaskStore_RefusalState(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := &MySQLTaskStore{db: db}
	query := regexp.QuoteMeta("SELECT refuse_until, attempts, NOW(6) FROM task_node_refusal WHERE task_id = ? AND node_id = ?")
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	t.Run("missing row", func(t *testing.T) {
		mock.ExpectQuery(query).WithArgs("t1", "w1").WillReturnError(sql.ErrNoRows)
		open, attempts, exists, err := store.RefusalState(context.Background(), "t1", "w1")
		if err != nil {
			t.Fatalf("RefusalState: %v", err)
		}
		if open || exists || attempts != 0 {
			t.Fatalf("got open=%v attempts=%d exists=%v, want false/0/false", open, attempts, exists)
		}
	})

	t.Run("open-ended NULL refuse_until", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"refuse_until", "attempts", "now"}).
			AddRow(nil, 1, now)
		mock.ExpectQuery(query).WithArgs("t1", "w1").WillReturnRows(rows)
		open, attempts, exists, err := store.RefusalState(context.Background(), "t1", "w1")
		if err != nil {
			t.Fatalf("RefusalState: %v", err)
		}
		if !open || !exists || attempts != 1 {
			t.Fatalf("got open=%v attempts=%d exists=%v, want true/1/true", open, attempts, exists)
		}
	})

	t.Run("active dated refusal", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"refuse_until", "attempts", "now"}).
			AddRow(now.Add(8*time.Second), 3, now)
		mock.ExpectQuery(query).WithArgs("t1", "w1").WillReturnRows(rows)
		open, attempts, exists, err := store.RefusalState(context.Background(), "t1", "w1")
		if err != nil {
			t.Fatalf("RefusalState: %v", err)
		}
		if !open || !exists || attempts != 3 {
			t.Fatalf("got open=%v attempts=%d exists=%v, want true/3/true", open, attempts, exists)
		}
	})

	t.Run("expired dated refusal preserves attempts", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"refuse_until", "attempts", "now"}).
			AddRow(now.Add(-2*time.Second), 3, now)
		mock.ExpectQuery(query).WithArgs("t1", "w1").WillReturnRows(rows)
		open, attempts, exists, err := store.RefusalState(context.Background(), "t1", "w1")
		if err != nil {
			t.Fatalf("RefusalState: %v", err)
		}
		if open || !exists || attempts != 3 {
			t.Fatalf("got open=%v attempts=%d exists=%v, want false/3/true", open, attempts, exists)
		}
	})

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}
