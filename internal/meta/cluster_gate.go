package meta

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"binlog_server/internal/tasks"
)

// RegisterClusterStorage inserts cluster.storage once. A later call keeps the
// first mode and returns it so the caller can refuse a mismatch.
func (s *MySQLTaskStore) RegisterClusterStorage(ctx context.Context, mode string) (string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = "per_node"
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO cluster_storage (id, storage_mode, registered_at)
VALUES (1, ?, UTC_TIMESTAMP(6))
ON DUPLICATE KEY UPDATE registered_at = registered_at`, mode); err != nil {
		return "", err
	}
	var got string
	err := s.db.QueryRowContext(ctx, `SELECT storage_mode FROM cluster_storage WHERE id = 1`).Scan(&got)
	return got, err
}

// CountOlderProtocols counts live registrations still below version, excluding self.
// It does not join task claim queries (ADR 0011 PR-2).
func (s *MySQLTaskStore) CountOlderProtocols(ctx context.Context, self string, version int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM worker_registrations
WHERE cluster_protocol_version < ?
  AND lease_expire_at > NOW(6)
  AND worker_id <> ?`, version, self).Scan(&n)
	return n, err
}

// commitYieldSQL bumps row_generation in the same place as the other task
// writes. Zero rows means the epoch or generation moved. The caller treats
// that as a lost lease and must not follow it with an unfenced upsert.
// row_generation = ? is equality even when the loaded value is 0. There is
// no unread escape: a yield that has not loaded the column must not match
// every generation.
const commitYieldSQL = `
UPDATE backup_tasks
SET state = ?, desired_run = ?, last_error = ?, owner_worker_id = ?, epoch = ?, run_id = ?,
    failed_reason = ?, failed_at = ?, tail_unreadable_since = ?, pending_delete = ?,
    failed_spec_revision = ?, updated_at = ?, ` + rowGenerationBump + `
WHERE id = ? AND epoch = ? AND row_generation = ?`

// CommitYield writes the task row, one refusal, and the lease release in one
// transaction. Zero rows means the epoch or generation moved; that is a lost
// lease, not an error. A missing lease row is the same no-op.
func (s *MySQLTaskStore) CommitYield(ctx context.Context, row tasks.YieldCommit) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var epoch int64
	err = tx.QueryRowContext(ctx, `SELECT epoch FROM task_leases WHERE task_id = ? FOR UPDATE`, row.TaskID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if epoch != row.ExpectEpoch {
		return 0, nil
	}
	var previousRunID sql.NullString
	err = tx.QueryRowContext(ctx, loadTaskRunStateSQL, row.TaskID).Scan(&previousRunID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var failedAt any
	if !row.FailedAt.IsZero() {
		failedAt = row.FailedAt.UTC()
	}
	var tail any
	if !row.TailSince.IsZero() {
		tail = row.TailSince.UTC()
	}
	pending := 0
	if row.PendingDelete {
		pending = 1
	}
	updatedAt := row.UpdatedAt.UTC()
	res, err := tx.ExecContext(ctx, commitYieldSQL,
		row.State, row.Desired, row.LastError, row.Owner, row.Epoch, row.RunID,
		row.FailedReason, failedAt, tail, pending, row.FailedSpec, updatedAt,
		row.TaskID, row.ExpectEpoch, row.ExpectGeneration)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	if prev := strings.TrimSpace(previousRunID.String); prev != "" && prev != strings.TrimSpace(row.RunID) {
		endReason := inferRunEndReason(tasks.Task{State: tasks.State(row.State), LastError: row.LastError})
		if _, err = tx.ExecContext(
			ctx,
			finishTaskRunSQL,
			sql.NullTime{Time: updatedAt, Valid: true},
			sql.NullString{String: endReason, Valid: true},
			prev,
		); err != nil {
			return 0, err
		}
	}
	if row.RefusalNode != "" {
		var until any
		if !row.RefusalOpen && !row.RefusalUntil.IsZero() {
			until = row.RefusalUntil.UTC()
		}
		if _, err = tx.ExecContext(ctx, `
INSERT INTO task_node_refusal (task_id, node_id, refuse_until, reason, attempts)
VALUES (?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE refuse_until = VALUES(refuse_until), reason = VALUES(reason), attempts = VALUES(attempts)`,
			row.TaskID, row.RefusalNode, until, row.RefusalReason, row.RefusalAttempts); err != nil {
			return 0, err
		}
	}
	if row.Release {
		if _, err = tx.ExecContext(ctx, `
UPDATE task_leases
SET owner_worker_id = '', lease_expire_at = NOW(6)
WHERE task_id = ? AND epoch = ?`, row.TaskID, row.ReleaseEpoch); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RefusalOpen reports a refusal row that still blocks this node.
// NULL refuse_until is open-ended. A past timestamp does not block.
func (s *MySQLTaskStore) RefusalOpen(ctx context.Context, taskID, nodeID string) (bool, error) {
	open, _, _, err := s.RefusalState(ctx, taskID, nodeID)
	return open, err
}

// RefusalState reports whether a refusal row exists for (taskID, nodeID),
// whether it still blocks claims (NULL or refuse_until > NOW(6)), and its
// stored attempt count so dated refusals escalate backoff across retries
// and worker restarts instead of resetting to attempt 1.
func (s *MySQLTaskStore) RefusalState(ctx context.Context, taskID, nodeID string) (open bool, attempts int, exists bool, err error) {
	var (
		until sql.NullTime
		dbNow time.Time
	)
	err = s.db.QueryRowContext(ctx, `
SELECT refuse_until, attempts, NOW(6)
FROM task_node_refusal
WHERE task_id = ? AND node_id = ?`, taskID, nodeID).Scan(&until, &attempts, &dbNow)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, false, nil
	}
	if err != nil {
		return false, 0, false, err
	}
	return !until.Valid || until.Time.After(dbNow), attempts, true, nil
}

// DeleteTaskRefusals removes every refusal for the task.
// Operator Start and DumpReady both clear them.
func (s *MySQLTaskStore) DeleteTaskRefusals(ctx context.Context, taskID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM task_node_refusal WHERE task_id = ?`, taskID)
	return err
}

func nullTimeUTC(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func leaseLiveForUpdate(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	var (
		owner    sql.NullString
		expireAt time.Time
		dbNow    time.Time
	)
	err := tx.QueryRowContext(ctx, `SELECT owner_worker_id, lease_expire_at, NOW(6) FROM task_leases WHERE task_id = ? FOR UPDATE`, taskID).
		Scan(&owner, &expireAt, &dbNow)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(owner.String) != "" && expireAt.After(dbNow), nil
}

const commitChainOwnerGoneSQL = `
UPDATE backup_tasks
SET state = 'FAILED', desired_run = 'RUN', owner_worker_id = '', run_id = '',
    failed_reason = ?, failed_at = ?, last_error = ?,
    failed_spec_revision = spec_revision, updated_at = ?, ` + rowGenerationBump + `
WHERE id = ? AND state = 'LEASE_DEGRADED' AND desired_run = 'RUN'
  AND tail_unreadable_since IS NOT NULL AND row_generation = ?`

// CommitChainOwnerGone transitions an unowned LEASE_DEGRADED row whose chain
// owner heartbeat expired into FAILED / CHAIN_OWNER_GONE in one CAS tx.
func (s *MySQLTaskStore) CommitChainOwnerGone(ctx context.Context, taskID string, expectGen int64, reason, lastError string, failedAt, updatedAt time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	live, err := leaseLiveForUpdate(ctx, tx, taskID)
	if err != nil || live {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, commitChainOwnerGoneSQL,
		reason, nullTimeUTC(failedAt), lastError, updatedAt.UTC(), taskID, expectGen)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

const commitChainOwnerBackSQL = `
UPDATE backup_tasks
SET state = 'LEASE_DEGRADED', failed_reason = '', failed_at = NULL,
    last_error = '', failed_spec_revision = 0, updated_at = ?, ` + rowGenerationBump + `
WHERE id = ? AND state = 'FAILED' AND failed_reason = 'CHAIN_OWNER_GONE'
  AND desired_run = 'RUN' AND row_generation = ?`

// CommitChainOwnerBack folds a FAILED / CHAIN_OWNER_GONE row back to
// LEASE_DEGRADED once the recorded chain owner verifies its local directory.
func (s *MySQLTaskStore) CommitChainOwnerBack(ctx context.Context, taskID string, expectGen int64, updatedAt time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	live, err := leaseLiveForUpdate(ctx, tx, taskID)
	if err != nil || live {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, commitChainOwnerBackSQL, updatedAt.UTC(), taskID, expectGen)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// rowGenerationBump is the only application write of backup_tasks.row_generation.
// Every store UPDATE that changes a task row includes it. CommitYield also
// requires the previous generation, so a stale owner misses the predicate.
const rowGenerationBump = "row_generation = row_generation + 1"

// upsertRowGenerationBump guards the generation increment in upsertTaskSQL so
// a rejected stale-spec_revision upsert does not advance row_generation.
const upsertRowGenerationBump = "row_generation = IF(spec_revision > VALUES(spec_revision), row_generation, row_generation + 1)"

// reconcileLegacyDesiredRunSQL rewrites desired_run for rows no step-4 writer
// has touched. spec_revision stays 0. FAILED is RUN: a historical FAILED row
// is not an operator Stop. A later operator Start or Stop moves spec_revision
// off 0, so this UPDATE does not cover that ask. Repeating it changes zero
// rows once desired_run already matches the state. row_generation increases
// through rowGenerationBump, the same assignment as the other task writes.
const reconcileLegacyDesiredRunSQL = `
UPDATE backup_tasks
SET desired_run = CASE
  WHEN state IN ('RUNNING', 'STARTING', 'RETRY_BACKOFF', 'LEASE_DEGRADED', 'REBUILDING_FILE', 'FAILED') THEN 'RUN'
  ELSE 'STOP'
END,
` + rowGenerationBump + `
WHERE spec_revision = 0
  AND applied_spec_revision = 0
  AND desired_run <> CASE
    WHEN state IN ('RUNNING', 'STARTING', 'RETRY_BACKOFF', 'LEASE_DEGRADED', 'REBUILDING_FILE', 'FAILED') THEN 'RUN'
    ELSE 'STOP'
  END
`

// acquireWorkerRegistrationSQL 以单条 UPSERT 表达“同 session 续租 + 过期接管”语义。
// acquireWorkerRegistrationSQL writes ClusterProtocolVersion only when this
// session creates the row or takes over an expired one. A live foreign
// session keeps the protocol it registered, including 0 from an old binary.
const acquireWorkerRegistrationSQL = `
INSERT INTO worker_registrations (worker_id, session_id, lease_expire_at, renewed_at, cluster_protocol_version)
VALUES (?, ?, DATE_ADD(NOW(6), INTERVAL ? MICROSECOND), NOW(6), 11)
ON DUPLICATE KEY UPDATE
  session_id = IF(session_id = VALUES(session_id) OR lease_expire_at <= NOW(6), VALUES(session_id), session_id),
  lease_expire_at = IF(session_id = VALUES(session_id) OR lease_expire_at <= NOW(6), VALUES(lease_expire_at), lease_expire_at),
  renewed_at = IF(session_id = VALUES(session_id) OR lease_expire_at <= NOW(6), NOW(6), renewed_at),
  cluster_protocol_version = IF(session_id = VALUES(session_id) OR lease_expire_at <= NOW(6), 11, cluster_protocol_version);
`

func pendingDeleteArg(on bool) int {
	if on {
		return 1
	}
	return 0
}
