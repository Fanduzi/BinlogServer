package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"binlog_server/internal/binlog"
)

func isZeroByteRegularFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := binlog.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

func fileSHA256Hex(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func validBinlogFile(path string) bool {
	if !regularSegmentFile(path) {
		return false
	}
	if _, _, _, ok := binlog.DurableCursor(path); ok {
		return true
	}
	return binlog.PreambleOnly(path)
}

// resolveLocalSegmentPath resolves row to a regular segment file under this
// worker's dataDir. Paths already under dataDir are checked directly. Foreign
// owner paths are re-resolved to <dataDir>/<taskID>/<basename> only when a
// verified copy exists locally (copied-directory takeover); a readable foreign
// path is never returned.
func resolveLocalSegmentPath(dataDir, taskID string, row BinlogFile) (string, bool) {
	path := strings.TrimSpace(row.FilePath)
	if path != "" && pathUnderDataDir(path, dataDir) {
		if regularSegmentFile(path) {
			return path, true
		}
		return "", false
	}
	taskDir, ok := taskBinlogDir(dataDir, taskID)
	if !ok {
		return "", false
	}
	base := ""
	if path != "" {
		base = filepath.Base(path)
	} else {
		base = strings.TrimSpace(row.FileName)
	}
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "", false
	}
	if _, classOK := binlog.ClassifySegment(base); !classOK {
		return "", false
	}
	local := filepath.Join(taskDir, base)
	if !regularSegmentFile(local) {
		return "", false
	}
	if !verifyCopiedSegment(local, row) {
		return "", false
	}
	return local, true
}

func verifyCopiedSegment(local string, row BinlogFile) bool {
	if catalogOpen(row) {
		if validBinlogFile(local) {
			return true
		}
		return isZeroByteRegularFile(local) && row.EndPos <= row.StartPos && row.SizeBytes == 0
	}
	if !validBinlogFile(local) {
		return false
	}
	info, err := binlog.Stat(local)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if row.SizeBytes > 0 && info.Size() != row.SizeBytes {
		return false
	}
	if want := strings.ToLower(strings.TrimSpace(row.SHA256)); want != "" {
		got, ok := fileSHA256Hex(local)
		if !ok || got != want {
			return false
		}
	}
	return true
}

func localSealedPathForSource(dataDir, taskID, source string, epoch int64) (string, bool) {
	taskDir, ok := taskBinlogDir(dataDir, taskID)
	if !ok || strings.TrimSpace(source) == "" {
		return "", false
	}
	candidates := []string{filepath.Join(taskDir, source)}
	if epoch > 0 {
		candidates = append(candidates, filepath.Join(taskDir, fmt.Sprintf("%s.sealed.e%d", source, epoch)))
	}
	for _, p := range candidates {
		if validBinlogFile(p) {
			return p, true
		}
	}
	return "", false
}

// localOpenRowSatisfied reports that a missing OPEN catalog row does not block
// same-dir restart or copied-dir takeover: either the sealed segment for its
// source file already exists locally on disk, or it is an orphaned empty OPEN
// row under this worker's dataDir for a different source file than checkpoint.
func localOpenRowSatisfied(dataDir, taskID string, row BinlogFile, checkpoint binlog.Checkpoint) bool {
	if !catalogOpen(row) {
		return false
	}
	source := segmentSource(row)
	if source != "" {
		if _, ok := localSealedPathForSource(dataDir, taskID, source, row.Epoch); ok {
			return true
		}
	}
	path := strings.TrimSpace(row.FilePath)
	if path != "" && pathUnderDataDir(path, dataDir) &&
		row.EndPos <= row.StartPos &&
		source != "" && strings.TrimSpace(checkpoint.File) != "" && source != strings.TrimSpace(checkpoint.File) {
		return true
	}
	return false
}

// localSealedCoversCheckpoint finds a local (or verified copied) SEALED file
// under dataDir/<taskID> that already covers checkpoint.Pos > 4.
func localSealedCoversCheckpoint(dataDir, taskID string, files []BinlogFile, checkpoint binlog.Checkpoint) (string, bool) {
	if checkpoint.File == "" || checkpoint.Pos <= 4 {
		return "", false
	}
	for _, row := range files {
		if segmentSource(row) != checkpoint.File {
			continue
		}
		if !catalogOpen(row) {
			if local, ok := resolveLocalSegmentPath(dataDir, taskID, row); ok && validBinlogFile(local) && segmentCoversPos(local, row, checkpoint.Pos) {
				return filepath.Dir(local), true
			}
			continue
		}
		if sealed, ok := localSealedPathForSource(dataDir, taskID, checkpoint.File, row.Epoch); ok && segmentCoversPos(sealed, row, checkpoint.Pos) {
			return filepath.Dir(sealed), true
		}
	}
	return "", false
}

func segmentCoversPos(local string, row BinlogFile, pos uint32) bool {
	if uint32(row.EndPos) >= pos {
		return true
	}
	if endPos, _, _, ok := binlog.DurableCursor(local); ok && endPos >= pos {
		return true
	}
	return false
}

// scanLocalPreambleDir checks catalog OPEN rows (resolved locally or via
// verified copy) and, when no catalog OPEN row exists yet for checkpointFile,
// scans dataDir/<taskID> directly for a preamble or 0-byte .open.eN segment.
func scanLocalPreambleDir(dataDir, taskID, checkpointFile string, files []BinlogFile) string {
	checkpointFile = strings.TrimSpace(checkpointFile)
	if checkpointFile == "" {
		return ""
	}
	bestEpoch := int64(-1)
	best := ""
	hasAnyOpenCatalog := false
	for _, row := range files {
		if !catalogOpen(row) {
			continue
		}
		hasAnyOpenCatalog = true
		if segmentSource(row) != checkpointFile {
			continue
		}
		local, ok := resolveLocalSegmentPath(dataDir, taskID, row)
		if !ok {
			continue
		}
		named, classOK := binlog.ClassifySegment(filepath.Base(local))
		if !classOK || !named.Open || named.Source != checkpointFile {
			continue
		}
		zeroEmpty := isZeroByteRegularFile(local) && row.EndPos <= row.StartPos && pathUnderDataDir(local, dataDir)
		if !binlog.PreambleOnly(local) && !zeroEmpty {
			continue
		}
		if named.Epoch >= bestEpoch {
			bestEpoch = named.Epoch
			best = filepath.Dir(local)
		}
	}
	if best != "" || hasAnyOpenCatalog {
		return best
	}
	return scanOnDiskPreambleDir(dataDir, taskID, checkpointFile)
}

func scanOnDiskPreambleDir(dataDir, taskID, checkpointFile string) string {
	taskDir, ok := taskBinlogDir(dataDir, taskID)
	if !ok {
		return ""
	}
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, classOK := binlog.ClassifySegment(entry.Name())
		if !classOK || !named.Open || named.Source != checkpointFile {
			continue
		}
		p := filepath.Join(taskDir, entry.Name())
		if binlog.PreambleOnly(p) || isZeroByteRegularFile(p) {
			return taskDir
		}
	}
	return ""
}

// localOwnerDirHasAnchor reports that this worker already initialized
// dataDir/<taskID> (.source-chain present) before crashing prior to creating
// its first binlog segment file on an empty catalog.
func localOwnerDirHasAnchor(dataDir, taskID string, files []BinlogFile) bool {
	if len(files) != 0 {
		return false
	}
	taskDir, ok := taskBinlogDir(dataDir, taskID)
	if !ok {
		return false
	}
	return regularSegmentFile(filepath.Join(taskDir, sourceChainFileName))
}
