package meta

import (
	"context"
	"database/sql"
	"time"
)

type sqlDBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// acquireLeaseSQL claims an unclaimed or expired lease in a single statement,
// pinning NOW(6) in @bs_lease_now so expiry check and new deadline share one clock.
// Epoch increases when a different worker takes an expired lease or when a
// released row (empty owner) is re-acquired; same non-empty owner keeps epoch.
const acquireLeaseSQL = `-- name: AcquireTaskLease :exec
INSERT INTO task_leases (task_id, owner_worker_id, epoch, lease_expire_at, renewed_at)
SELECT
  ?,
  ?,
  1,
  DATE_ADD(@bs_lease_now, INTERVAL ? MICROSECOND),
  @bs_lease_now
FROM (SELECT @bs_lease_now := NOW(6)) AS clk
ON DUPLICATE KEY UPDATE
  epoch = IF(
    lease_expire_at <= @bs_lease_now
      AND (owner_worker_id = '' OR owner_worker_id <> ?),
    epoch + 1,
    epoch
  ),
  owner_worker_id = IF(lease_expire_at <= @bs_lease_now, ?, owner_worker_id),
  lease_expire_at = IF(
    lease_expire_at <= @bs_lease_now,
    DATE_ADD(@bs_lease_now, INTERVAL ? MICROSECOND),
    lease_expire_at
  ),
  renewed_at = IF(lease_expire_at <= @bs_lease_now, @bs_lease_now, renewed_at)
`

const renewLeaseSQL = `
-- name: RenewTaskLease :execresult
UPDATE task_leases
SET lease_expire_at = DATE_ADD(NOW(6), INTERVAL ? MICROSECOND), renewed_at = NOW(6)
WHERE task_id = ?
  AND owner_worker_id = ?
  AND epoch = ?
`

const releaseLeaseSQL = `
-- name: ReleaseTaskLease :execresult
UPDATE task_leases
SET owner_worker_id = '', lease_expire_at = NOW(6), renewed_at = NOW(6)
WHERE task_id = ?
  AND owner_worker_id = ?
  AND epoch = ?
`

const getLeaseSQL = `
-- name: GetTaskLease :one
SELECT task_id, owner_worker_id, epoch, lease_expire_at, renewed_at
FROM task_leases
WHERE task_id = ?
`

const currentDBTimeSQL = `
-- name: GetCurrentDBTime :one
SELECT NOW(6)
`

// Lease 表示某任务当前 lease 的持有信息。
type Lease struct {
	// TaskID 是 lease 绑定的任务 ID。
	TaskID string
	// OwnerWorkerID 是当前持有该 lease 的 worker。
	OwnerWorkerID string
	// Epoch 是单调递增的 fencing token。
	Epoch int64
	// LeaseExpireAt 是 lease 过期时间（以 DB 时间为准）。
	LeaseExpireAt time.Time
	// RenewedAt 是最近续租时间。
	RenewedAt time.Time
}

// LeaseStore 负责基于 MySQL 表实现 lease acquire/renew/release。
type LeaseStore struct {
	db      *sql.DB
	session *sessionState
}

// NewLeaseStore 基于 *sql.DB 构建 LeaseStore。
func NewLeaseStore(db *sql.DB) *LeaseStore {
	return &LeaseStore{db: db}
}

// NewLeaseStoreFromTaskStore 复用 MySQLTaskStore 的 DB 句柄创建 LeaseStore。
func NewLeaseStoreFromTaskStore(store *MySQLTaskStore) *LeaseStore {
	if store == nil {
		return nil
	}
	return &LeaseStore{db: store.db, session: store.session}
}

// Acquire 尝试获取 lease，返回 epoch 和是否成功。
func (s *LeaseStore) Acquire(ctx context.Context, taskID, workerID string, ttl time.Duration) (int64, bool, error) {
	ctx, span := startMetaSpan(ctx, "meta.lease_store.acquire")
	defer endMetaSpan(span)

	ttlMicros := durationToMicroseconds(ttl)
	var (
		epoch int64
		ok    bool
	)
	run := func(q sqlDBTX) error {
		if _, err := q.ExecContext(ctx, acquireLeaseSQL, taskID, workerID, ttlMicros, workerID, workerID, ttlMicros); err != nil {
			return err
		}
		lease, exists, err := getLease(ctx, q, taskID)
		if err != nil {
			return err
		}
		if !exists {
			epoch = 0
			ok = false
			return nil
		}
		dbNow, err := queryCurrentDBTime(ctx, q)
		if err != nil {
			return err
		}
		epoch = lease.Epoch
		ok = lease.OwnerWorkerID == workerID && lease.LeaseExpireAt.After(dbNow)
		return nil
	}
	err := WithRetry(ctx, DefaultMySQLRetryPolicy(), func() error {
		if s.session == nil || s.session.expectSec <= 0 {
			return run(s.db)
		}
		return s.withSessionTx(ctx, run)
	})
	if err != nil {
		return 0, false, err
	}
	return epoch, ok, nil
}

// withSessionTx runs fn and the wait_timeout readback on one connection.
func (s *LeaseStore) withSessionTx(ctx context.Context, fn func(q sqlDBTX) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	s.readSessionTimeout(ctx, tx)
	return tx.Commit()
}

// Renew 续租指定 epoch 的 lease，返回是否续租成功。
func (s *LeaseStore) Renew(ctx context.Context, taskID, workerID string, epoch int64, now time.Time, ttl time.Duration) (bool, error) {
	ctx, span := startMetaSpan(ctx, "meta.lease_store.renew")
	defer endMetaSpan(span)

	_ = now
	var renewed bool
	run := func(q sqlDBTX) error {
		result, err := q.ExecContext(ctx, renewLeaseSQL, durationToMicroseconds(ttl), taskID, workerID, epoch)
		if err != nil {
			return err
		}
		renewed, err = rowsAffectedGreaterThanZero(result)
		return err
	}
	err := WithRetry(ctx, DefaultMySQLRetryPolicy(), func() error {
		if s.session == nil || s.session.expectSec <= 0 {
			return run(s.db)
		}
		return s.withSessionTx(ctx, run)
	})
	if err != nil {
		return false, err
	}
	return renewed, nil
}

// Get 读取任务当前 lease 记录。
func (s *LeaseStore) Get(ctx context.Context, taskID string) (Lease, bool, error) {
	ctx, span := startMetaSpan(ctx, "meta.lease_store.get")
	defer endMetaSpan(span)

	var (
		lease Lease
		ok    bool
	)
	err := WithRetry(ctx, DefaultMySQLRetryPolicy(), func() error {
		var err error
		lease, ok, err = s.getNoRetry(ctx, taskID)
		return err
	})
	if err != nil {
		return Lease{}, false, err
	}
	return lease, ok, nil
}

// getNoRetry 读取单任务 lease 记录（不带重试封装）。
func (s *LeaseStore) getNoRetry(ctx context.Context, taskID string) (Lease, bool, error) {
	return getLease(ctx, s.db, taskID)
}

func getLease(ctx context.Context, q sqlDBTX, taskID string) (Lease, bool, error) {
	var lease Lease
	err := q.QueryRowContext(ctx, getLeaseSQL, taskID).Scan(
		&lease.TaskID,
		&lease.OwnerWorkerID,
		&lease.Epoch,
		&lease.LeaseExpireAt,
		&lease.RenewedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return Lease{}, false, nil
		}
		return Lease{}, false, err
	}
	return lease, true, nil
}

func queryCurrentDBTime(ctx context.Context, q sqlDBTX) (time.Time, error) {
	var now time.Time
	err := q.QueryRowContext(ctx, currentDBTimeSQL).Scan(&now)
	return now, err
}

// Release 释放 lease（通过软过期而非删除行）。
func (s *LeaseStore) Release(ctx context.Context, taskID, workerID string, epoch int64) (bool, error) {
	ctx, span := startMetaSpan(ctx, "meta.lease_store.release")
	defer endMetaSpan(span)

	var released bool
	err := WithRetry(ctx, DefaultMySQLRetryPolicy(), func() error {
		result, err := s.db.ExecContext(ctx, releaseLeaseSQL, taskID, workerID, epoch)
		if err != nil {
			return err
		}
		released, err = rowsAffectedGreaterThanZero(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return released, nil
}

// currentDBTime 获取数据库当前时间（带重试）。
func (s *LeaseStore) currentDBTime(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := WithRetry(ctx, DefaultMySQLRetryPolicy(), func() error {
		var err error
		now, err = s.currentDBTimeNoRetry(ctx)
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	return now, nil
}

// currentDBTimeNoRetry 获取数据库当前时间（不带重试）。
func (s *LeaseStore) currentDBTimeNoRetry(ctx context.Context) (time.Time, error) {
	return queryCurrentDBTime(ctx, s.db)
}

// VerifyOwnership 校验给定 worker/epoch 当前是否仍拥有有效 lease。
func (s *LeaseStore) VerifyOwnership(ctx context.Context, taskID, workerID string, epoch int64) (bool, error) {
	ctx, span := startMetaSpan(ctx, "meta.lease_store.verify_ownership")
	defer endMetaSpan(span)

	lease, ok, err := s.Get(ctx, taskID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if lease.OwnerWorkerID != workerID || lease.Epoch != epoch {
		return false, nil
	}
	dbNow, err := s.currentDBTime(ctx)
	if err != nil {
		return false, err
	}
	return lease.LeaseExpireAt.After(dbNow), nil
}

// Verify implements tasks.LeaseManager using the same ownership row as Acquire/Renew/Release.
func (s *LeaseStore) Verify(ctx context.Context, taskID, workerID string, epoch int64) (bool, error) {
	return s.VerifyOwnership(ctx, taskID, workerID, epoch)
}

// rowsAffectedGreaterThanZero 判断 SQL 执行是否影响至少一行。
func rowsAffectedGreaterThanZero(result sql.Result) (bool, error) {
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// durationToMicroseconds 将 TTL 转为 SQL INTERVAL 需要的微秒值。
func durationToMicroseconds(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}
	return d.Microseconds()
}

// ViewLease implements tasks.LeaseView for TaskFacts cross-checks (P2-6a / #360).
func (s *LeaseStore) ViewLease(ctx context.Context, taskID string) (owner string, epoch int64, present bool, err error) {
	lease, ok, err := s.Get(ctx, taskID)
	if err != nil || !ok {
		return "", 0, ok, err
	}
	return lease.OwnerWorkerID, lease.Epoch, true, nil
}
