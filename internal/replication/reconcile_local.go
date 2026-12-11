package replication

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

// reconcileLocalSealedRows repairs LOCAL_ONLY catalog rows left OPEN when a
// crash landed between renameNoReplace (.open.eN -> sealed) and the SEALED
// catalog upsert. It inspects only this worker's own <dataDir>/<taskID> dir.
func (r *MySQLRunner) reconcileLocalSealedRows(ctx context.Context, task tasks.Task) error {
	if r == nil || r.fileMetaStore == nil || strings.TrimSpace(r.dataDir) == "" || task.ID == "" {
		return nil
	}
	dir := filepath.Join(r.dataDir, task.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	sealedByName := map[string]os.DirEntry{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || named.Open {
			continue
		}
		sealedByName[entry.Name()] = entry
	}
	if len(sealedByName) == 0 {
		return nil
	}
	var openRows []tasks.BinlogFile
	if err := r.forEachCatalogPage(ctx, task.ID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if isOpenCatalogRow(row) {
				openRows = append(openRows, row)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, row := range openRows {
		if sameRegularFile(row.FilePath, row.FilePath) {
			continue
		}
		source := strings.TrimSpace(row.FileName)
		if source == "" {
			if named, ok := binlog.ClassifySegment(filepath.Base(strings.TrimSpace(row.FilePath))); ok {
				source = named.Source
			}
		}
		entry, localName := matchLocalSealedEntry(sealedByName, source, row.Epoch)
		if entry == nil {
			continue
		}
		path := filepath.Join(dir, localName)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		startPos, endPos := uint32(row.StartPos), uint32(row.EndPos)
		if spanStart, spanEnd, spanOK := binlog.SegmentPositions(path); spanOK {
			startPos, endPos = spanStart, spanEnd
		}
		next := row
		next.TaskID = task.ID
		next.FileName = source
		next.FilePath = path
		next.State = "SEALED"
		next.SizeBytes = info.Size()
		next.StartPos = tasks.FilePos(startPos)
		next.EndPos = tasks.FilePos(endPos)
		if next.CreatedAt.IsZero() {
			next.CreatedAt = info.ModTime()
		}
		if next.SealedAt.IsZero() {
			next.SealedAt = info.ModTime()
		}
		if strings.TrimSpace(next.UploadState) == "" {
			next.UploadState = "LOCAL_ONLY"
		}
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, next); err != nil {
			return tasks.NewMetadataStoreError("reconcile local sealed binlog file", err)
		}
	}
	return nil
}

func matchLocalSealedEntry(sealedByName map[string]os.DirEntry, source string, epoch int64) (os.DirEntry, string) {
	if source == "" {
		return nil, ""
	}
	if epoch > 0 {
		suffixed := fmt.Sprintf("%s.sealed.e%d", source, epoch)
		if entry, ok := sealedByName[suffixed]; ok {
			return entry, suffixed
		}
	}
	if entry, ok := sealedByName[source]; ok {
		return entry, source
	}
	return nil, ""
}
