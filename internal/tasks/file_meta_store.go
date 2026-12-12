package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"binlog_server/internal/binlog"
)

// CatalogFileName is the per-task standalone catalog file stored under
// {data_dir}/{task_id}. Its leading dot keeps disk segment scans from treating
// it as a binlog segment.
const CatalogFileName = ".catalog.json"

type standaloneCatalogFile struct {
	Files []BinlogFile `json:"files"`
}

// FileCatalogStore persists sealed segment metadata and upload state under
// {data_dir}/{task_id}/.catalog.json for standalone deployments without a
// metadata database. Open segments stay driven by the live disk scan so steady
// streaming writes never rewrite the JSON file.
type FileCatalogStore struct {
	dataDir string
	mu      sync.Mutex
}

// NewFileCatalogStore returns a disk-backed standalone catalog rooted at dataDir.
func NewFileCatalogStore(dataDir string) *FileCatalogStore {
	return &FileCatalogStore{dataDir: strings.TrimSpace(dataDir)}
}

// UpsertBinlogFile records sealed or uploaded catalog metadata for meta.TaskID.
// Plain local OPEN updates are skipped because ListBinlogFiles always reads live
// open segments directly from disk.
func (s *FileCatalogStore) UpsertBinlogFile(_ context.Context, meta BinlogFile) error {
	if s == nil || !shouldPersistCatalogRow(meta) {
		return nil
	}
	dir, ok := taskBinlogDir(s.dataDir, meta.TaskID)
	if !ok {
		return nil
	}
	key := catalogRowKey(meta)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.loadLocked(dir)
	if err != nil {
		return err
	}
	if prev, exists := rows[key]; exists {
		meta = mergeCatalogRow(prev, meta)
	}
	rows[key] = meta
	return s.saveLocked(dir, rows)
}

// ListBinlogFiles merges the live on-disk segments in {data_dir}/{taskID} with
// persisted sealed/upload metadata from .catalog.json, keeping bucket-only rows
// whose local copies were removed by retention.
func (s *FileCatalogStore) ListBinlogFiles(_ context.Context, taskID string, limit int) ([]BinlogFile, error) {
	if s == nil {
		return []BinlogFile{}, nil
	}
	dir, ok := taskBinlogDir(s.dataDir, taskID)
	if !ok {
		return []BinlogFile{}, nil
	}
	s.mu.Lock()
	persisted, err := s.loadLocked(dir)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	disk, err := listTaskBinlogFilesOnDisk(s.dataDir, taskID, segmentInventoryLimit)
	if err != nil {
		return nil, err
	}

	merged := make([]BinlogFile, 0, len(disk)+len(persisted))
	seen := make(map[string]struct{}, len(disk))
	for _, item := range disk {
		key := catalogRowKey(item)
		if stored, found := persisted[key]; found && !CatalogRowOpen(item) {
			item = overlayCatalogMetadata(item, stored)
			seen[key] = struct{}{}
		}
		merged = append(merged, item)
	}
	for key, stored := range persisted {
		if _, already := seen[key]; already {
			continue
		}
		merged = append(merged, stored)
	}
	return WindowBinlogFilesForReplay(merged, limit), nil
}

// ListFailedUploadBinlogFiles returns persisted sealed rows marked UPLOAD_FAILED
// so manual and background upload retries work in standalone mode without meta_dsn.
func (s *FileCatalogStore) ListFailedUploadBinlogFiles(_ context.Context, taskID string, limit int) ([]BinlogFile, error) {
	if s == nil {
		return []BinlogFile{}, nil
	}
	dir, ok := taskBinlogDir(s.dataDir, taskID)
	if !ok {
		return []BinlogFile{}, nil
	}
	s.mu.Lock()
	persisted, err := s.loadLocked(dir)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	failed := make([]BinlogFile, 0, len(persisted))
	for key, row := range persisted {
		if strings.EqualFold(strings.TrimSpace(row.State), "SEALED") &&
			strings.EqualFold(strings.TrimSpace(row.UploadState), "UPLOAD_FAILED") {
			row.FilePath = resolveCatalogLocalPath(dir, key, row)
			failed = append(failed, row)
		}
	}
	return WindowBinlogFilesForReplay(failed, limit), nil
}

func resolveCatalogLocalPath(dir, key string, row BinlogFile) string {
	base := ""
	if p := strings.TrimSpace(row.FilePath); p != "" {
		base = filepath.Base(p)
	}
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = strings.TrimSpace(key)
	}
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = strings.TrimSpace(row.FileName)
	}
	if base == "" {
		return strings.TrimSpace(row.FilePath)
	}
	return filepath.Join(dir, base)
}

// DeleteBinlogFile removes the persisted row matching (fileName, epoch).
func (s *FileCatalogStore) DeleteBinlogFile(_ context.Context, taskID, fileName string, epoch int64) error {
	if s == nil {
		return nil
	}
	dir, ok := taskBinlogDir(s.dataDir, taskID)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.loadLocked(dir)
	if err != nil {
		return err
	}
	key, found := findCatalogRowKey(rows, fileName, epoch)
	if !found {
		return nil
	}
	delete(rows, key)
	return s.saveLocked(dir, rows)
}

// RetentionMarked reports whether local retention already marked (fileName, epoch).
func (s *FileCatalogStore) RetentionMarked(_ context.Context, taskID, fileName string, epoch int64) (bool, error) {
	if s == nil {
		return false, nil
	}
	dir, ok := taskBinlogDir(s.dataDir, taskID)
	if !ok {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.loadLocked(dir)
	if err != nil {
		return false, err
	}
	key, found := findCatalogRowKey(rows, fileName, epoch)
	if !found {
		return false, nil
	}
	return rows[key].RetentionRemovedAt != nil, nil
}

// MarkRetentionRemoved stamps RetentionRemovedAt on the persisted catalog row.
func (s *FileCatalogStore) MarkRetentionRemoved(_ context.Context, taskID, fileName string, epoch int64, at time.Time) error {
	if s == nil {
		return nil
	}
	dir, ok := taskBinlogDir(s.dataDir, taskID)
	if !ok {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.loadLocked(dir)
	if err != nil {
		return err
	}
	key, found := findCatalogRowKey(rows, fileName, epoch)
	if !found {
		return nil
	}
	row := rows[key]
	t := at.UTC()
	row.RetentionRemovedAt = &t
	rows[key] = row
	return s.saveLocked(dir, rows)
}

func shouldPersistCatalogRow(meta BinlogFile) bool {
	if strings.EqualFold(strings.TrimSpace(meta.State), "SEALED") {
		return true
	}
	up := strings.ToUpper(strings.TrimSpace(meta.UploadState))
	if up != "" && up != "LOCAL_ONLY" {
		return true
	}
	return strings.TrimSpace(meta.ObjectKey) != "" ||
		strings.TrimSpace(meta.Checksum) != "" ||
		strings.TrimSpace(meta.SHA256) != "" ||
		meta.RetentionRemovedAt != nil
}

func catalogRowKey(meta BinlogFile) string {
	if path := strings.TrimSpace(meta.FilePath); path != "" {
		return filepath.Base(path)
	}
	return strings.TrimSpace(meta.FileName)
}

func findCatalogRowKey(rows map[string]BinlogFile, fileName string, epoch int64) (string, bool) {
	fileName = strings.TrimSpace(fileName)
	for key, row := range rows {
		if row.FileName == fileName && row.Epoch == epoch {
			return key, true
		}
	}
	if epoch == 0 {
		if _, ok := rows[fileName]; ok {
			return fileName, true
		}
	}
	return "", false
}

func mergeCatalogRow(prev, next BinlogFile) BinlogFile {
	if next.Epoch == 0 && prev.Epoch != 0 {
		next.Epoch = prev.Epoch
	}
	if next.SizeBytes == 0 {
		next.SizeBytes = prev.SizeBytes
	}
	if next.StartPos == 0 {
		next.StartPos = prev.StartPos
	}
	if next.EndPos == 0 {
		next.EndPos = prev.EndPos
	}
	if next.CreatedAt.IsZero() {
		next.CreatedAt = prev.CreatedAt
	}
	if next.SealedAt.IsZero() {
		next.SealedAt = prev.SealedAt
	}
	if next.SHA256 == "" && !next.ResetSealFacts {
		next.SHA256 = prev.SHA256
	}
	if next.FirstEventAt == nil && !next.ResetSealFacts {
		next.FirstEventAt = prev.FirstEventAt
	}
	if next.LastEventAt == nil && !next.ResetSealFacts {
		next.LastEventAt = prev.LastEventAt
	}
	if next.RetentionRemovedAt == nil {
		next.RetentionRemovedAt = prev.RetentionRemovedAt
	}
	next.ResetSealFacts = false
	return next
}

func overlayCatalogMetadata(disk, stored BinlogFile) BinlogFile {
	if stored.Epoch > 0 {
		disk.Epoch = stored.Epoch
	}
	if strings.TrimSpace(stored.UploadState) != "" {
		disk.UploadState = stored.UploadState
	}
	disk.ObjectKey = stored.ObjectKey
	disk.UploadError = stored.UploadError
	disk.Checksum = stored.Checksum
	if !stored.UploadedAt.IsZero() {
		disk.UploadedAt = stored.UploadedAt
	}
	if !stored.SealedAt.IsZero() {
		disk.SealedAt = stored.SealedAt
	}
	if stored.EndPos > stored.StartPos {
		disk.StartPos = stored.StartPos
		disk.EndPos = stored.EndPos
	}
	if stored.SHA256 != "" {
		disk.SHA256 = stored.SHA256
	}
	if stored.FirstEventAt != nil {
		disk.FirstEventAt = stored.FirstEventAt
	}
	if stored.LastEventAt != nil {
		disk.LastEventAt = stored.LastEventAt
	}
	if stored.RetentionRemovedAt != nil {
		disk.RetentionRemovedAt = stored.RetentionRemovedAt
	}
	return disk
}

func (s *FileCatalogStore) loadLocked(dir string) (map[string]BinlogFile, error) {
	path := filepath.Join(dir, CatalogFileName)
	raw, err := binlog.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]BinlogFile), nil
		}
		return nil, fmt.Errorf("read standalone catalog %s: %w", path, err)
	}
	var doc standaloneCatalogFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode standalone catalog %s: %w", path, err)
	}
	rows := make(map[string]BinlogFile, len(doc.Files))
	for _, row := range doc.Files {
		if key := catalogRowKey(row); key != "" {
			rows[key] = row
		}
	}
	return rows, nil
}

func (s *FileCatalogStore) saveLocked(dir string, rows map[string]BinlogFile) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create catalog dir %s: %w", dir, err)
	}
	list := make([]BinlogFile, 0, len(rows))
	for _, row := range rows {
		list = append(list, row)
	}
	orderBinlogSegments(list)
	raw, err := json.Marshal(standaloneCatalogFile{Files: list})
	if err != nil {
		return fmt.Errorf("encode standalone catalog: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".catalog-*.tmp")
	if err != nil {
		return fmt.Errorf("create catalog temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func(cause error) error {
		if rmErr := os.Remove(tmpName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("%w (remove temp %s: %v)", cause, tmpName, rmErr)
		}
		return cause
	}
	if _, err := tmp.Write(raw); err != nil {
		if closeErr := tmp.Close(); closeErr != nil {
			err = fmt.Errorf("%w (close temp: %v)", err, closeErr)
		}
		return cleanup(fmt.Errorf("write standalone catalog: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		if closeErr := tmp.Close(); closeErr != nil {
			err = fmt.Errorf("%w (close temp: %v)", err, closeErr)
		}
		return cleanup(fmt.Errorf("sync standalone catalog: %w", err))
	}
	if err := tmp.Close(); err != nil {
		return cleanup(fmt.Errorf("close standalone catalog temp: %w", err))
	}
	target := filepath.Join(dir, CatalogFileName)
	if err := os.Rename(tmpName, target); err != nil {
		return cleanup(fmt.Errorf("replace standalone catalog %s: %w", target, err))
	}
	if err := syncCatalogDir(dir); err != nil {
		return fmt.Errorf("sync standalone catalog dir %s: %w", dir, err)
	}
	return nil
}

func syncCatalogDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
