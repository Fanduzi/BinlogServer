package tasks

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"binlog_server/internal/binlog"
)

// ErrInvalidSegmentName rejects a download name that is not a single basename.
var ErrInvalidSegmentName = errors.New("invalid segment name")

// ErrSegmentNotOnProcess means the name is not in the files inventory, or this
// process cannot serve its bytes from local disk or an already uploaded sealed object.
var ErrSegmentNotOnProcess = errors.New("segment not found on this process")

var errOpenSegment = errors.New("open segment failed")

// errLocalSegmentAbsent means this process has no file at {data_dir}/{task_id}/{name}.
// Callers may then read a sealed UPLOADED object. It is not an HTTP response.
var errLocalSegmentAbsent = errors.New("local segment absent")

// objectOpener reads one object already stored by the configured uploader.
// FileUploader stays upload-only. A process with no upload config, or an
// uploader that cannot read, keeps the local-only 404.
type objectOpener interface {
	OpenObject(ctx context.Context, objectKey string) (io.ReadCloser, int64, error)
}

// segmentInventoryLimit keeps every catalog or disk row. The files route windows
// with the caller's limit; a download name only has to appear in that inventory.
const segmentInventoryLimit = int(^uint(0) >> 1)

// OpenTaskSegment opens one inventory segment by on-disk basename.
// The basename is the files list file_path base (sealed name or *.open.e*), or
// file_name when file_path is empty. The reader stops at the size observed at
// open, including when the task is RUNNING and the current open epoch is still
// growing. State is not a filter for a local file: an OPEN segment is not skipped.
// Local {data_dir}/{task_id}/{name} wins. When that file is absent, a sealed
// catalog row with upload_state UPLOADED and a non-empty object_key is read
// from the configured object store. Catalog file_path is never opened.
func (s *Scheduler) OpenTaskSegment(taskID, name string) (io.ReadCloser, int64, error) {
	if !validSegmentBasename(name) {
		return nil, 0, ErrInvalidSegmentName
	}
	files, err := s.ListFiles(taskID, segmentInventoryLimit)
	if err != nil {
		return nil, 0, err
	}
	rc, size, err := s.openInventorySegment(taskID, files, name)
	if err == nil || !errors.Is(err, ErrSegmentNotOnProcess) || !binlog.OpenName(name) {
		return rc, size, err
	}
	if sealedRC, sealedSize, ok := s.openSealedFallbackForOpen(taskID, files, name); ok {
		return sealedRC, sealedSize, nil
	}
	return nil, 0, err
}

func (s *Scheduler) hasFileStore() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fileStore != nil
}

// openSealedFallbackForOpen resolves a just-rotated .open.eN download request
// to the sealed file that replaced it (name.sealed.eN, or plain name when it
// is the sole segment for that source file and matches the requested epoch).
func (s *Scheduler) openSealedFallbackForOpen(taskID string, files []BinlogFile, openName string) (io.ReadCloser, int64, bool) {
	named, ok := binlog.ClassifySegment(openName)
	if !ok || !named.Open {
		return nil, 0, false
	}
	if openRow, listed := findInventoryRow(files, openName); listed {
		if _, body, size, found := s.openSealedSuccessor(taskID, openRow, openName, files); found {
			return body, size, true
		}
		return nil, 0, false
	}
	epochName := named.Source + ".sealed.e" + strconv.FormatInt(named.Epoch, 10)
	if inventoryIncludesBasename(files, epochName) {
		if rc, size, err := s.openInventorySegment(taskID, files, epochName); err == nil {
			return rc, size, true
		}
	}
	plainRow, hasPlain := findInventoryRow(files, named.Source)
	if !hasPlain || rowIsOpenSegment(plainRow) || countSourceRows(files, named.Source) != 1 {
		return nil, 0, false
	}
	if plainRow.Epoch != named.Epoch && (plainRow.Epoch != 0 || s.hasFileStore()) {
		return nil, 0, false
	}
	if rc, size, err := s.openInventorySegment(taskID, files, named.Source); err == nil {
		return rc, size, true
	}
	return nil, 0, false
}

func findInventoryRow(files []BinlogFile, basename string) (BinlogFile, bool) {
	for _, file := range files {
		if segmentInventoryBasename(file) == basename {
			return file, true
		}
	}
	return BinlogFile{}, false
}

func countSourceRows(files []BinlogFile, source string) int {
	n := 0
	for _, file := range files {
		if strings.TrimSpace(file.FileName) == source {
			n++
			continue
		}
		if named, ok := binlog.ClassifySegment(segmentInventoryBasename(file)); ok && named.Source == source {
			n++
		}
	}
	return n
}

// openInventorySegment is OpenTaskSegment against an inventory the caller
// already listed. name must be in files.
func (s *Scheduler) openInventorySegment(taskID string, files []BinlogFile, name string) (io.ReadCloser, int64, error) {
	if !validSegmentBasename(name) {
		return nil, 0, ErrInvalidSegmentName
	}
	if !inventoryIncludesBasename(files, name) {
		return nil, 0, ErrSegmentNotOnProcess
	}
	rc, size, err := s.openLocalTaskSegment(taskID, name)
	if err == nil || !errors.Is(err, errLocalSegmentAbsent) {
		return rc, size, err
	}
	return s.openUploadedTaskSegment(files, name)
}

func (s *Scheduler) openLocalTaskSegment(taskID, name string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	dataDir := s.dataDir
	s.mu.Unlock()
	dir, ok := taskBinlogDir(dataDir, taskID)
	if !ok {
		return nil, 0, errLocalSegmentAbsent
	}
	full := filepath.Join(dir, name)
	rel, err := filepath.Rel(dir, full)
	if err != nil || rel != name || filepath.Base(full) != name {
		return nil, 0, ErrInvalidSegmentName
	}
	info, err := binlog.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, errLocalSegmentAbsent
		}
		return nil, 0, errOpenSegment
	}
	if info.IsDir() {
		return nil, 0, ErrSegmentNotOnProcess
	}
	if info.Mode()&os.ModeSymlink != 0 {
		escaped, symErr := symlinkEscapes(dir, full)
		if symErr != nil {
			if os.IsNotExist(symErr) {
				return nil, 0, errLocalSegmentAbsent
			}
			return nil, 0, errOpenSegment
		}
		if escaped {
			return nil, 0, ErrInvalidSegmentName
		}
	}
	file, err := binlog.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, errLocalSegmentAbsent
		}
		return nil, 0, errOpenSegment
	}
	st, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, errOpenSegment
	}
	if !st.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, ErrSegmentNotOnProcess
	}
	size := st.Size()
	return &limitedFile{File: file, Reader: io.LimitReader(file, size)}, size, nil
}

func (s *Scheduler) openUploadedTaskSegment(files []BinlogFile, name string) (io.ReadCloser, int64, error) {
	key, ok := sealedUploadedObjectKey(files, name)
	if !ok {
		return nil, 0, ErrSegmentNotOnProcess
	}
	s.mu.Lock()
	uploader := s.fileUploader
	s.mu.Unlock()
	opener, ok := uploader.(objectOpener)
	if !ok {
		return nil, 0, ErrSegmentNotOnProcess
	}
	// The handler keeps the body for the response, so this context stays open.
	rc, size, err := opener.OpenObject(context.Background(), key)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, ErrSegmentNotOnProcess
		}
		return nil, 0, err
	}
	if rc == nil {
		return nil, 0, ErrSegmentNotOnProcess
	}
	if size < 0 {
		_ = rc.Close()
		return nil, 0, errOpenSegment
	}
	return &limitReadCloser{Closer: rc, Reader: io.LimitReader(rc, size)}, size, nil
}

// sealedUploadedObjectKey is the catalog object key for a sealed UPLOADED row
// whose inventory basename is name. Open segments are refused even when a row
// carries UPLOADED and an object key. An empty key is refused.
func sealedUploadedObjectKey(files []BinlogFile, name string) (string, bool) {
	if !binlog.SealedName(name) {
		return "", false
	}
	for _, file := range files {
		if segmentInventoryBasename(file) != name {
			continue
		}
		if rowIsOpenSegment(file) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(file.UploadState), "UPLOADED") {
			continue
		}
		key := strings.TrimSpace(file.ObjectKey)
		if key == "" {
			continue
		}
		return key, true
	}
	return "", false
}

func rowIsOpenSegment(file BinlogFile) bool {
	return CatalogRowOpen(file)
}

type limitReadCloser struct {
	io.Closer
	io.Reader
}

func (f *limitReadCloser) Read(p []byte) (int, error) {
	return f.Reader.Read(p)
}

type limitedFile struct {
	*os.File
	io.Reader
}

func (f *limitedFile) Read(p []byte) (int, error) {
	return f.Reader.Read(p)
}

// WriteTo keeps io.Copy on the size cap. Without it io.Copy uses the
// promoted (*os.File).WriteTo and copies the whole file, which is longer
// than the cap when an open segment grew after it was opened (#322).
func (f *limitedFile) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, f.Reader)
}

func validSegmentBasename(name string) bool {
	if name == "" || strings.TrimSpace(name) != name {
		return false
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return false
	}
	if strings.ContainsAny(name, `/\\`) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if path.Base(name) != name || filepath.Base(name) != name {
		return false
	}
	return true
}

func inventoryIncludesBasename(files []BinlogFile, name string) bool {
	for _, file := range files {
		if segmentInventoryBasename(file) == name {
			return true
		}
	}
	return false
}

func segmentInventoryBasename(file BinlogFile) string {
	if strings.TrimSpace(file.FilePath) != "" {
		base, ok := anyPathBase(file.FilePath)
		if !ok {
			return ""
		}
		return base
	}
	base, ok := anyPathBase(file.FileName)
	if !ok {
		return ""
	}
	return base
}

func anyPathBase(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	slash := strings.TrimRight(strings.ReplaceAll(raw, `\`, `/`), "/")
	if slash == "" {
		return "", false
	}
	base := path.Base(slash)
	if base == "." || base == ".." || base == "/" || strings.ContainsAny(base, `/\\`) {
		return "", false
	}
	return base, true
}

func symlinkEscapes(dir, full string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return false, err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return true, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, nil
	}
	return false, nil
}
