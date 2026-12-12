package replication

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

func (r *MySQLRunner) buildEnrolledSealedRow(
	task tasks.Task,
	sourceServerUUID string,
	path string,
	entry os.DirEntry,
	named binlog.SegmentName,
	row tasks.BinlogFile,
	exists bool,
) (tasks.BinlogFile, error) {
	info, err := entry.Info()
	if err != nil {
		return tasks.BinlogFile{}, err
	}
	startPos := uint32(0)
	endPos := uint32(0)
	spanStart, spanEnd, spanOK := binlog.SegmentPositions(path)
	if spanOK {
		startPos = spanStart
		endPos = spanEnd
	}
	next := tasks.BinlogFile{
		TaskID:      task.ID,
		FileName:    named.Source,
		FilePath:    path,
		Epoch:       catalogEpoch(path, task.Epoch),
		State:       "SEALED",
		SizeBytes:   info.Size(),
		StartPos:    tasks.FilePos(startPos),
		EndPos:      tasks.FilePos(endPos),
		CreatedAt:   info.ModTime(),
		SealedAt:    info.ModTime(),
		ObjectKey:   buildObjectKey(r.uploadPrefix, task.ClusterKey, sourceServerUUID, entry.Name()),
		UploadState: "UPLOAD_FAILED",
		UploadError: tasks.EnrolledUploadPending,
	}
	if exists {
		next.Epoch = row.Epoch
		if strings.TrimSpace(row.ObjectKey) != "" {
			next.ObjectKey = row.ObjectKey
		}
		if !spanOK && row.StartPos != 0 {
			next.StartPos = row.StartPos
		}
		if !spanOK && row.EndPos != 0 {
			next.EndPos = row.EndPos
		}
		if !row.CreatedAt.IsZero() {
			next.CreatedAt = row.CreatedAt
		}
		if !row.SealedAt.IsZero() {
			next.SealedAt = row.SealedAt
		}
	}
	if next.SealedAt.IsZero() {
		next.SealedAt = time.Now()
	}
	if existing, hasLedger := binlog.SealSumAt(filepath.Dir(path), filepath.Base(path)); hasLedger && existing.SHA256 != "" {
		next.SHA256 = existing.SHA256
		if facts, ferr := binlog.ReadSealFacts(path); ferr == nil {
			if facts.HasSpan {
				first, last := facts.First, facts.Last
				next.FirstEventAt, next.LastEventAt = &first, &last
			}
			if facts.Size != existing.Size || !strings.EqualFold(facts.SHA256, existing.SHA256) {
				next.Checksum = tasks.ChecksumMismatch
				next.UploadError = tasks.RemoteOverwriteRefusedPrefix + "local file differs from seal ledger"
				return next, nil
			}
		}
	}
	return withSealFacts(next), nil
}

func retentionRecordKey(taskID, name string, epoch int64) string {
	return taskID + "\x00" + name + "\x00" + strconv.FormatInt(epoch, 10)
}

func (r *MySQLRunner) noteRetentionDeletedPending(key string) {
	r.retentionMu.Lock()
	if r.retentionDeletedPending == nil {
		r.retentionDeletedPending = map[string]struct{}{}
	}
	r.retentionDeletedPending[key] = struct{}{}
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) clearRetentionDeletedPending(key string) {
	r.retentionMu.Lock()
	delete(r.retentionDeletedPending, key)
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) isRetentionDeletedPending(key string) bool {
	r.retentionMu.Lock()
	_, ok := r.retentionDeletedPending[key]
	r.retentionMu.Unlock()
	return ok
}

func recordGoneLocalRetention(ctx context.Context, dir string, expireLocal, expireBucket time.Time, objects *retentionObjects, attempted map[string]struct{}) error {
	if objects == nil || objects.recordLocal == nil || objects.walk == nil {
		return nil
	}
	dir = filepath.Clean(dir)
	return objects.walk(func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if row.RetentionRemovedAt != nil || !verifiedUploaded(row) {
				continue
			}
			path := strings.TrimSpace(row.FilePath)
			if path == "" || filepath.Clean(filepath.Dir(path)) != dir {
				continue
			}
			name := catalogSegmentName(row)
			if _, seen := attempted[name]; seen {
				continue
			}
			_, err := os.Stat(path)
			if err == nil {
				continue
			}
			if !os.IsNotExist(err) {
				return err
			}
			age := row.SealedAt
			if age.IsZero() {
				age = row.UploadedAt
			}
			if age.IsZero() || age.Before(expireBucket) {
				continue
			}
			if !age.Before(expireLocal) && (objects.wasDeleted == nil || !objects.wasDeleted(name, row)) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := objects.recordLocal(name, row); err != nil && retentionFenced(err) {
				return err
			}
		}
		return nil
	})
}
