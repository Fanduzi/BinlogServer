package replication

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

// openRotateSegmentIn opens the next empty segment during a steady-state rotate.
// Startup/takeover maintenance (repairHistoricalEndPos, stale open cleanup,
// retireOtherOpenRows, retireMissingLocalOpenRows) already ran on the first open,
// and retention cleanup runs outside HoldChain after rotate completes.
func (r *MySQLRunner) openRotateSegmentIn(ctx context.Context, dir string, task tasks.Task, fileName string, initialPos uint32, carried *tasks.BinlogFile) (*os.File, *binlog.Writer, string, bool, error) {
	if err := r.fenceWrite(task, "open segment"); err != nil {
		return nil, nil, "", false, err
	}
	localFileName := openFileName(fileName, task.Epoch)
	path := filepath.Join(dir, localFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, "", false, r.missingOpenHandoff(ctx, task, path, err)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, nil, "", false, r.missingOpenHandoff(ctx, task, path, errors.Join(err, f.Close()))
	}
	fresh := false
	size := info.Size()
	if size == 0 {
		if _, err := f.Write(binlogMagic); err != nil {
			return nil, nil, "", false, errors.Join(err, f.Close())
		}
		size = int64(len(binlogMagic))
		fresh = true
	} else if size == int64(len(binlogMagic)) {
		fresh = true
	}
	if r.fileMetaStore != nil {
		createdAt := time.Now()
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, carryUpload(tasks.BinlogFile{
			TaskID:      task.ID,
			FileName:    fileName,
			FilePath:    path,
			Epoch:       catalogEpoch(path, task.Epoch),
			State:       "OPEN",
			SizeBytes:   size,
			StartPos:    tasks.FilePos(initialPos),
			EndPos:      tasks.FilePos(initialPos),
			CreatedAt:   createdAt,
			UploadState: "LOCAL_ONLY",
		}, carried)); err != nil {
			return nil, nil, "", false, tasks.NewMetadataStoreError("upsert binlog file", errors.Join(err, f.Close()))
		}
	}
	writer := binlog.NewWriter(f, binlog.Checkpoint{
		File: fileName,
		Pos:  initialPos,
	})
	return f, writer, path, fresh, nil
}

// sealLocalFileWithTap renames the open segment and writes the catalog row.
// When tap covered every byte of the segment from offset 0 with valid CRC32,
// all seal facts (SHA-256, S3 ETag, EventSpan, timestamps, GTID summary) are
// consumed in memory with zero post-seal disk re-reads, and all binlog caches
// are primed immediately.
func (r *MySQLRunner) sealLocalFileWithTap(
	ctx context.Context,
	task tasks.Task,
	sourceServerUUID string,
	localPath string,
	startPos uint32,
	endPos uint32,
	createdAt time.Time,
	sealedAt time.Time,
	tap *segmentStreamTap,
) (tasks.BinlogFile, error) {
	if task.Epoch > 0 && r.leaseVerifier != nil {
		ok, err := r.leaseVerifier.Verify(ctx, task.ID, task.OwnerWorkerID, task.Epoch)
		if err != nil {
			return tasks.BinlogFile{}, err
		}
		if !ok {
			return tasks.BinlogFile{}, ErrLeaseEpochMismatch
		}
	}

	sealedPath, sourceFile, err := sealPath(localPath, task.Epoch)
	if err != nil {
		return tasks.BinlogFile{}, err
	}
	if task.Epoch > 0 {
		chosen, err := r.sealTarget(ctx, task, filepath.Dir(localPath), sourceFile)
		if err != nil {
			return tasks.BinlogFile{}, err
		}
		sealedPath = chosen
	}
	if localPath != sealedPath {
		if _, err := os.Stat(sealedPath); err == nil {
			return tasks.BinlogFile{}, tasks.NewPermanentError(tasks.CodeSealedFileExists, fmt.Sprintf("sealed file already exists: %s", sealedPath))
		} else if !os.IsNotExist(err) {
			return tasks.BinlogFile{}, err
		}
		if err := r.fenceWrite(task, "seal"); err != nil {
			return tasks.BinlogFile{}, err
		}
		if err := renameNoReplace(localPath, sealedPath); err != nil {
			return tasks.BinlogFile{}, err
		}
		if err := syncDir(filepath.Dir(sealedPath)); err != nil {
			return tasks.BinlogFile{}, err
		}
	}

	info, err := os.Stat(sealedPath)
	if err != nil {
		return tasks.BinlogFile{}, err
	}

	var (
		primed      binlog.PrimedSealFacts
		primedSize  int64
		useTapFacts bool
	)
	if tap != nil {
		primed, primedSize = tap.finish()
		if primedSize == info.Size() && primed.CRCValid {
			useTapFacts = true
		}
	}

	if useTapFacts {
		if primed.HasPositions {
			startPos = primed.StartPos
			endPos = primed.EndPos
		}
	} else if spanStart, spanEnd, ok := binlog.EventSpan(sealedPath); ok {
		startPos = spanStart
		endPos = spanEnd
	}

	meta := tasks.BinlogFile{
		TaskID:    task.ID,
		FileName:  sourceFile,
		FilePath:  sealedPath,
		Epoch:     catalogEpoch(sealedPath, task.Epoch),
		State:     "SEALED",
		SizeBytes: info.Size(),
		StartPos:  tasks.FilePos(startPos),
		EndPos:    tasks.FilePos(endPos),
		CreatedAt: createdAt,
		SealedAt:  sealedAt,
	}
	if useTapFacts {
		meta.SHA256 = primed.Checksums.SHA256
		if primed.HasSpan {
			first, last := primed.FirstEventAt, primed.LastEventAt
			meta.FirstEventAt, meta.LastEventAt = &first, &last
		}
		if err := binlog.RecordSealSum(filepath.Dir(sealedPath), filepath.Base(sealedPath), info.Size(), primed.Checksums.SHA256); err != nil {
			log.Printf("seal checksum ledger task=%s file=%s: %v", meta.TaskID, sealedPath, err)
		}
		binlog.PrimeSealCaches(sealedPath, info, primed)
	} else {
		meta = withSealFacts(meta)
	}

	if r.sealedHandler == nil {
		meta.UploadState = "LOCAL_ONLY"
		if r.fileMetaStore != nil {
			if err := r.fileMetaStore.UpsertBinlogFile(ctx, meta); err != nil {
				return tasks.BinlogFile{}, tasks.NewMetadataStoreError("upsert binlog file", err)
			}
		}
		return meta, nil
	}
	if strings.TrimSpace(task.ClusterKey) == "" {
		return tasks.BinlogFile{}, errors.New("cluster_key is required")
	}
	sourceServerUUID = strings.TrimSpace(sourceServerUUID)
	if sourceServerUUID == "" {
		return tasks.BinlogFile{}, errors.New("source server_uuid is required")
	}
	meta.ObjectKey = buildObjectKey(r.uploadPrefix, task.ClusterKey, sourceServerUUID, filepath.Base(sealedPath))
	meta.UploadState = "UPLOAD_FAILED"
	meta.UploadError = sealedUploadPending
	if r.fileMetaStore != nil {
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, meta); err != nil {
			return tasks.BinlogFile{}, tasks.NewMetadataStoreError("upsert binlog file", err)
		}
	}
	return meta, nil
}
