package meta

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

// upsertBinlogFileSQL writes one segment identified by (task_id, source_file, epoch),
// which is uk_task_source_epoch. file_name stays that source basename.
// Migration 000006 dropped uk_task_file_epoch. The duplicate key is uk_task_source_epoch.
// Seal, enroll, and the open-segment upsert all pass that source basename as FileName.
// A known end_pos is assigned. Zero in Go is unknown and is not this statement:
// the writer binds NULL and uses upsertBinlogFileUnknownEndSQL, which does not
// assign end_pos. start_pos NULL keeps the stored start.
const upsertBinlogFileSQL = `
INSERT INTO binlog_files (
  task_id, file_name, source_file, file_path, epoch, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
  object_key, upload_state, upload_error, uploaded_at, checksum
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  file_name = VALUES(file_name),
  source_file = VALUES(source_file),
  file_path = VALUES(file_path),
  state = VALUES(state),
  size_bytes = VALUES(size_bytes),
  start_pos = IF(VALUES(start_pos) IS NULL, start_pos, VALUES(start_pos)),
  end_pos = VALUES(end_pos),
  created_at = VALUES(created_at),
  sealed_at = VALUES(sealed_at),
  object_key = VALUES(object_key),
  upload_state = VALUES(upload_state),
  upload_error = VALUES(upload_error),
  uploaded_at = VALUES(uploaded_at),
  checksum = VALUES(checksum);
`

// upsertBinlogFileUnknownEndSQL is the same insert when the caller does not
// know end_pos. The update does not assign end_pos, so a stored end stays.
const upsertBinlogFileUnknownEndSQL = `
INSERT INTO binlog_files (
  task_id, file_name, source_file, file_path, epoch, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
  object_key, upload_state, upload_error, uploaded_at, checksum
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  file_name = VALUES(file_name),
  source_file = VALUES(source_file),
  file_path = VALUES(file_path),
  state = VALUES(state),
  size_bytes = VALUES(size_bytes),
  start_pos = IF(VALUES(start_pos) IS NULL, start_pos, VALUES(start_pos)),
  created_at = VALUES(created_at),
  sealed_at = VALUES(sealed_at),
  object_key = VALUES(object_key),
  upload_state = VALUES(upload_state),
  upload_error = VALUES(upload_error),
  uploaded_at = VALUES(uploaded_at),
  checksum = VALUES(checksum);
`

// listBinlogFilesSQL loads every catalog row for one task. Replay order and the
// limit window are applied in Go (tasks.WindowBinlogFilesForReplay) so they
// match the disk scan: ascending source index, then epoch, and the highest
// indexes when limit is smaller than the total.
// The failed-upload query keeps its own sealed_at order.
const deleteBinlogFileSQL = `
DELETE FROM binlog_files
WHERE task_id = ? AND source_file = ? AND epoch = ?
`

const listBinlogFilesSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch
FROM binlog_files
WHERE task_id = ?
`

const listBinlogFilesWithSealFactsSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch,
       sha256, first_event_at, last_event_at
FROM binlog_files
WHERE task_id = ?
`

// listBinlogFilesPageSQL is one page of a task's catalog in uk_task_source_epoch order.
// The caller walks with an exclusive (source_file, epoch) cursor. LIMIT is required
// so retention and rotate do not load every row for the task.
const listBinlogFilesPageFirstSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch
FROM binlog_files
WHERE task_id = ?
ORDER BY source_file, epoch
LIMIT ?
`

const listBinlogFilesPageFirstWithSealFactsSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch,
       sha256, first_event_at, last_event_at
FROM binlog_files
WHERE task_id = ?
ORDER BY source_file, epoch
LIMIT ?
`

const listBinlogFilesPageSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch
FROM binlog_files
WHERE task_id = ? AND (source_file > ? OR (source_file = ? AND epoch > ?))
ORDER BY source_file, epoch
LIMIT ?
`

const listBinlogFilesPageWithSealFactsSQL = `
SELECT task_id, file_name, file_path, state, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, checksum, epoch,
       sha256, first_event_at, last_event_at
FROM binlog_files
WHERE task_id = ? AND (source_file > ? OR (source_file = ? AND epoch > ?))
ORDER BY source_file, epoch
LIMIT ?
`

const listFailedSealedBinlogFilesSQL = `
SELECT task_id, file_name, file_path, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, epoch
FROM binlog_files
WHERE task_id = ?
  AND upload_state = 'UPLOAD_FAILED'
  AND state = 'SEALED'
ORDER BY sealed_at DESC
LIMIT ?;
`

// listFailedSealedBinlogFilesWithSealFactsSQL is the same list plus the
// 000008 columns. Retry upload must see an existing sha256 and event times,
// or a later fill would recompute the digest and write the times as NULL.
const listFailedSealedBinlogFilesWithSealFactsSQL = `
SELECT task_id, file_name, file_path, size_bytes, start_pos, end_pos, created_at, sealed_at,
       object_key, upload_state, upload_error, uploaded_at, epoch,
       sha256, first_event_at, last_event_at
FROM binlog_files
WHERE task_id = ?
  AND upload_state = 'UPLOAD_FAILED'
  AND state = 'SEALED'
ORDER BY sealed_at DESC
LIMIT ?;
`

const countUploadFailuresSQL = `
SELECT COUNT(*)
FROM binlog_files
WHERE upload_state = 'UPLOAD_FAILED';
`

const listUploadFailureReasonDetailsSQL = `
SELECT upload_error, uploaded_at, sealed_at, created_at
FROM binlog_files
WHERE task_id = ?
  AND upload_state = 'UPLOAD_FAILED';
`

// UpsertBinlogFile 写入/更新 binlog 文件元数据。
func (s *MySQLTaskStore) UpsertBinlogFile(ctx context.Context, meta tasks.BinlogFile) error {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.upsert_binlog_file")
	defer endMetaSpan(span)

	createdAt := meta.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	sealedAt := meta.SealedAt
	if sealedAt.IsZero() {
		sealedAt = createdAt
	}
	uploadedAt := sql.NullTime{}
	if !meta.UploadedAt.IsZero() {
		uploadedAt.Valid = true
		uploadedAt.Time = meta.UploadedAt
	}
	uploadState := meta.UploadState
	if uploadState == "" {
		uploadState = "LOCAL_ONLY"
	}
	state := meta.State
	if state == "" {
		state = "SEALED"
	}
	// file_name and source_file are the source basename. The segment key is
	// (task_id, source_file, epoch). Callers do not pass the on-disk .open.eN
	// or .sealed.eN basename here.
	sourceFile := meta.FileName
	query := upsertBinlogFileSQL
	if meta.EndPos == 0 {
		query = upsertBinlogFileUnknownEndSQL
	}

	wantSealFacts, err := s.shouldWriteSealFacts(ctx, meta)
	if err != nil {
		return err
	}

	return s.execUnderFence(ctx, meta.TaskID, func(ctx context.Context, q fenceExecer) error {
		if _, err := q.ExecContext(
			ctx,
			query,
			meta.TaskID,
			sourceFile,
			sourceFile,
			meta.FilePath,
			meta.Epoch,
			state,
			meta.SizeBytes,
			meta.StartPos,
			meta.EndPos,
			createdAt,
			sealedAt,
			meta.ObjectKey,
			uploadState,
			meta.UploadError,
			uploadedAt,
			meta.Checksum,
		); err != nil {
			return err
		}
		if !wantSealFacts {
			return nil
		}
		return s.execSealFactsUpdate(ctx, q, meta)
	})
}

// UpsertCheckpointAndOpenFile writes both the task checkpoint and the OPEN
// binlog_files row inside one fenced transaction, halving periodic metadata
// write RTTs and task_leases lock traffic during steady-state ingestion.
func (s *MySQLTaskStore) UpsertCheckpointAndOpenFile(ctx context.Context, taskID string, checkpoint binlog.Checkpoint, file tasks.BinlogFile) error {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.upsert_checkpoint_and_open_file")
	defer endMetaSpan(span)

	updatedAt := checkpoint.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	createdAt := file.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	sealedAt := file.SealedAt
	if sealedAt.IsZero() {
		sealedAt = createdAt
	}
	uploadedAt := sql.NullTime{}
	if !file.UploadedAt.IsZero() {
		uploadedAt.Valid = true
		uploadedAt.Time = file.UploadedAt
	}
	uploadState := file.UploadState
	if uploadState == "" {
		uploadState = "LOCAL_ONLY"
	}
	state := file.State
	if state == "" {
		state = "OPEN"
	}
	sourceFile := file.FileName
	query := upsertBinlogFileSQL
	if file.EndPos == 0 {
		query = upsertBinlogFileUnknownEndSQL
	}

	return s.execUnderFence(ctx, taskID, func(ctx context.Context, q fenceExecer) error {
		if _, err := q.ExecContext(
			ctx,
			upsertCheckpointSQL,
			taskID,
			checkpoint.File,
			checkpoint.Pos,
			checkpoint.GTIDSet,
			updatedAt,
		); err != nil {
			return err
		}
		_, err := q.ExecContext(
			ctx,
			query,
			file.TaskID,
			sourceFile,
			sourceFile,
			file.FilePath,
			file.Epoch,
			state,
			file.SizeBytes,
			file.StartPos,
			file.EndPos,
			createdAt,
			sealedAt,
			file.ObjectKey,
			uploadState,
			file.UploadError,
			uploadedAt,
			file.Checksum,
		)
		return err
	})
}

// DeleteBinlogFile removes one epoch's catalog row. Zero rows is success.
func (s *MySQLTaskStore) DeleteBinlogFile(ctx context.Context, taskID, fileName string, epoch int64) error {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.delete_binlog_file")
	defer endMetaSpan(span)

	taskID = strings.TrimSpace(taskID)
	fileName = strings.TrimSpace(fileName)
	if taskID == "" || fileName == "" {
		return fmt.Errorf("task id and file name are required")
	}
	return s.execUnderFence(ctx, taskID, func(ctx context.Context, q fenceExecer) error {
		_, err := q.ExecContext(ctx, deleteBinlogFileSQL, taskID, fileName, epoch)
		return err
	})
}

// ListBinlogFiles lists one task's binlog catalog in mysqlbinlog replay order:
// ascending source index, sealed name before open epochs of that index.
// limit keeps the highest indexes.
func (s *MySQLTaskStore) ListBinlogFiles(ctx context.Context, taskID string, limit int) ([]tasks.BinlogFile, error) {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.list_binlog_files")
	defer endMetaSpan(span)

	if limit <= 0 {
		limit = 200
	}

	query := listBinlogFilesSQL
	withFacts := false
	if !s.sealFactsAbsent.Load() {
		query = listBinlogFilesWithSealFactsSQL
		withFacts = true
	}
	rows, err := s.db.QueryContext(ctx, query, taskID)
	if withFacts && isMySQLUnknownColumnError(err) {
		s.noteSealColumns(false, 0)
		withFacts = false
		rows, err = s.db.QueryContext(ctx, listBinlogFilesSQL, taskID)
	}
	if err != nil {
		return nil, err
	}
	out, err := scanBinlogFiles(rows, withFacts)
	if err != nil {
		return nil, err
	}
	return tasks.WindowBinlogFilesForReplay(out, limit), nil
}

// ListBinlogFilesPage returns at most limit rows for one task, ordered by
// (source_file, epoch), which is uk_task_source_epoch. first ignores the cursor and
// starts at the beginning. Later pages are exclusive of (afterName, afterEpoch).
// limit above 10000 is clamped so a caller cannot request the whole catalog.
func (s *MySQLTaskStore) ListBinlogFilesPage(ctx context.Context, taskID, afterName string, afterEpoch int64, first bool, limit int) ([]tasks.BinlogFile, error) {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.list_binlog_files_page")
	defer endMetaSpan(span)

	if limit <= 0 || limit > 10000 {
		limit = 200
	}
	withFacts := !s.sealFactsAbsent.Load()
	runQuery := func(facts bool) (*sql.Rows, error) {
		if first {
			q := listBinlogFilesPageFirstSQL
			if facts {
				q = listBinlogFilesPageFirstWithSealFactsSQL
			}
			return s.db.QueryContext(ctx, q, taskID, limit)
		}
		q := listBinlogFilesPageSQL
		if facts {
			q = listBinlogFilesPageWithSealFactsSQL
		}
		return s.db.QueryContext(ctx, q, taskID, afterName, afterName, afterEpoch, limit)
	}
	rows, err := runQuery(withFacts)
	if withFacts && isMySQLUnknownColumnError(err) {
		s.noteSealColumns(false, 0)
		withFacts = false
		rows, err = runQuery(false)
	}
	if err != nil {
		return nil, err
	}
	return scanBinlogFiles(rows, withFacts)
}

func scanBinlogFiles(rows *sql.Rows, withFacts bool) ([]tasks.BinlogFile, error) {
	defer rows.Close()
	var out []tasks.BinlogFile
	for rows.Next() {
		var item tasks.BinlogFile
		var uploadedAt sql.NullTime
		var checksum sql.NullString
		var sha sql.NullString
		var first, last sql.NullTime
		dest := []any{
			&item.TaskID,
			&item.FileName,
			&item.FilePath,
			&item.State,
			&item.SizeBytes,
			&item.StartPos,
			&item.EndPos,
			&item.CreatedAt,
			&item.SealedAt,
			&item.ObjectKey,
			&item.UploadState,
			&item.UploadError,
			&uploadedAt,
			&checksum,
			&item.Epoch,
		}
		if withFacts {
			dest = append(dest, &sha, &first, &last)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if uploadedAt.Valid {
			item.UploadedAt = uploadedAt.Time
		}
		if checksum.Valid {
			item.Checksum = checksum.String
		}
		if sha.Valid {
			item.SHA256 = sha.String
		}
		if first.Valid {
			at := first.Time
			item.FirstEventAt = &at
		}
		if last.Valid {
			at := last.Time
			item.LastEventAt = &at
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFailedUploadBinlogFiles 列出上传失败的 sealed 文件。
func (s *MySQLTaskStore) ListFailedUploadBinlogFiles(ctx context.Context, taskID string, limit int) ([]tasks.BinlogFile, error) {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.list_failed_upload_binlog_files")
	defer endMetaSpan(span)

	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	query := listFailedSealedBinlogFilesSQL
	withFacts := false
	if !s.sealFactsAbsent.Load() {
		query = listFailedSealedBinlogFilesWithSealFactsSQL
		withFacts = true
	}
	rows, err := s.db.QueryContext(ctx, query, taskID, limit)
	if withFacts && isMySQLUnknownColumnError(err) {
		s.noteSealColumns(false, 0)
		withFacts = false
		rows, err = s.db.QueryContext(ctx, listFailedSealedBinlogFilesSQL, taskID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []tasks.BinlogFile
	for rows.Next() {
		var item tasks.BinlogFile
		var uploadedAt sql.NullTime
		var sha sql.NullString
		var first, last sql.NullTime
		dest := []any{
			&item.TaskID,
			&item.FileName,
			&item.FilePath,
			&item.SizeBytes,
			&item.StartPos,
			&item.EndPos,
			&item.CreatedAt,
			&item.SealedAt,
			&item.ObjectKey,
			&item.UploadState,
			&item.UploadError,
			&uploadedAt,
			&item.Epoch,
		}
		if withFacts {
			dest = append(dest, &sha, &first, &last)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if uploadedAt.Valid {
			item.UploadedAt = uploadedAt.Time
		}
		if sha.Valid {
			item.SHA256 = sha.String
		}
		if first.Valid {
			at := first.Time
			item.FirstEventAt = &at
		}
		if last.Valid {
			at := last.Time
			item.LastEventAt = &at
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CountUploadFailures 统计上传失败文件总数。
func (s *MySQLTaskStore) CountUploadFailures(ctx context.Context) (int64, error) {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.count_upload_failures")
	defer endMetaSpan(span)

	var count int64
	row := s.db.QueryRowContext(ctx, countUploadFailuresSQL)
	if err := row.Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// ListUploadFailureReasons 聚合任务上传失败原因并按次数排序。
func (s *MySQLTaskStore) ListUploadFailureReasons(ctx context.Context, taskID string, limit int) ([]tasks.UploadFailureReason, error) {
	ctx, span := startMetaSpan(ctx, "meta.mysql_store.list_upload_failure_reasons")
	defer endMetaSpan(span)

	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	rows, err := s.db.QueryContext(ctx, listUploadFailureReasonDetailsSQL, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	agg := make(map[string]tasks.UploadFailureReason)
	for rows.Next() {
		var (
			rawReason string
			uploaded  sql.NullTime
			sealedAt  time.Time
			createdAt time.Time
		)
		if err := rows.Scan(&rawReason, &uploaded, &sealedAt, &createdAt); err != nil {
			return nil, err
		}
		reason := tasks.NormalizeUploadFailureReason(rawReason)
		item := agg[reason]
		item.Reason = reason
		item.Count++
		latest := sealedAt
		if createdAt.After(latest) {
			latest = createdAt
		}
		if uploaded.Valid && uploaded.Time.After(latest) {
			latest = uploaded.Time
		}
		if latest.After(item.LatestTime) {
			item.LatestTime = latest
		}
		agg[reason] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]tasks.UploadFailureReason, 0, len(agg))
	for _, item := range agg {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if !out[i].LatestTime.Equal(out[j].LatestTime) {
			return out[i].LatestTime.After(out[j].LatestTime)
		}
		return out[i].Reason < out[j].Reason
	})
	if limit < len(out) {
		out = out[:limit]
	}
	return out, nil
}
