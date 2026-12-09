package tasks

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/upload"

	"go.uber.org/zap"
)

// uploadTLSFailures counts upload attempts whose error is a TLS transport failure.
var uploadTLSFailures atomic.Uint64

// inFlightSealedUploads tracks (taskID, fileName, epoch) segments currently
// uploading so background upload retry does not double-upload an active segment.
var inFlightSealedUploads sync.Map

func sealedUploadKey(file BinlogFile) string {
	return file.TaskID + "\x00" + strings.TrimSpace(file.FileName) + "\x00" + strconv.FormatInt(file.Epoch, 10)
}

func beginSealedUpload(file BinlogFile) func() {
	key := sealedUploadKey(file)
	if key == "\x00\x000" {
		return func() {}
	}
	inFlightSealedUploads.Store(key, struct{}{})
	return func() { inFlightSealedUploads.Delete(key) }
}

func isSealedUploadInFlight(file BinlogFile) bool {
	_, ok := inFlightSealedUploads.Load(sealedUploadKey(file))
	return ok
}

// UploadTLSFailures is how many upload attempts failed the TLS handshake.
func UploadTLSFailures() uint64 { return uploadTLSFailures.Load() }

// ObjectKey builds the object-store key. It joins with "/" and does not filepath.Clean.
func ObjectKey(prefix, clusterKey, sourceServerUUID, fileName string) string {
	parts := make([]string, 0, 4)
	if p := strings.Trim(strings.TrimSpace(prefix), "/"); p != "" {
		parts = append(parts, p)
	}
	parts = append(parts,
		strings.Trim(strings.TrimSpace(clusterKey), "/"),
		strings.Trim(strings.TrimSpace(sourceServerUUID), "/"),
		strings.Trim(strings.TrimSpace(fileName), "/"),
	)
	return strings.Join(parts, "/")
}

// BinlogFileWriter persists binlog file metadata.
type BinlogFileWriter interface {
	UpsertBinlogFile(ctx context.Context, meta BinlogFile) error
}

// sealedObjectChecker reads the stored object after upload. FileUploader stays upload-only.
type sealedObjectChecker interface {
	SealedObjectMatches(ctx context.Context, localPath, objectKey string) (bool, error)
}

// ApplySealedUpload uploads one sealed file and records UPLOADED or UPLOAD_FAILED.
// Upload errors are stored on the file row and not returned (best-effort).
// A checksum mismatch is UPLOAD_FAILED with ChecksumMismatch and ChecksumMismatchError.
// It is not returned, so replication keeps running, and the upload retry uploads it again.
// A failed object HEAD is UPLOAD_FAILED with an empty checksum and an upload_error
// prefixed by ChecksumVerifyPrefix. Empty is not match, not mismatch, and not verified.
// The upload retry checks that object again and does not upload it again.
// An uploader that cannot read the object stays UPLOADED with an empty checksum.
// Writer errors are returned so metadata is not silently lost.
func ApplySealedUpload(ctx context.Context, uploader FileUploader, writer BinlogFileWriter, file BinlogFile) (BinlogFile, error) {
	if uploader == nil {
		return file, nil
	}
	done := beginSealedUpload(file)
	defer done()
	err := uploader.UploadFile(ctx, file.TaskID, file.FilePath, file.ObjectKey)
	if err != nil {
		file.UploadState = "UPLOAD_FAILED"
		file.UploadError = err.Error()
		file.Checksum = ""
		if upload.TLSTransportFailure(err.Error()) {
			uploadTLSFailures.Add(1)
			zap.L().Warn("upload tls transport failed",
				zap.String("task_id", file.TaskID),
				zap.String("object_key", file.ObjectKey),
				zap.String("error", upload.WithTLSHint(err.Error())))
		}
		return persistBinlogFile(ctx, writer, file)
	}
	file.UploadedAt = time.Now()
	file.UploadError = ""
	sum, checkErr := sealedChecksum(ctx, uploader, file)
	switch {
	case checkErr != nil:
		file.UploadState = "UPLOAD_FAILED"
		file.UploadError = ChecksumVerifyPrefix + checkErr.Error()
		file.Checksum = ""
	case sum == ChecksumMismatch:
		file.UploadState = "UPLOAD_FAILED"
		file.UploadError = ChecksumMismatchError
		file.Checksum = ChecksumMismatch
	case sum == ChecksumMatch:
		file.UploadState = "UPLOADED"
		file.Checksum = ChecksumMatch
	default:
		file.UploadState = "UPLOADED"
		file.Checksum = ""
	}
	return persistBinlogFile(ctx, writer, file)
}

// verifySealedUpload checks an object that was already stored.
// A match becomes UPLOADED. A difference becomes a checksum mismatch so the
// next retry uploads it again. Another check error stays UPLOAD_FAILED.
func verifySealedUpload(ctx context.Context, uploader FileUploader, writer BinlogFileWriter, file BinlogFile) (BinlogFile, error) {
	checker, ok := uploader.(sealedObjectChecker)
	if !ok {
		file.UploadState = "UPLOAD_FAILED"
		file.Checksum = ""
		if !strings.HasPrefix(strings.TrimSpace(file.UploadError), ChecksumVerifyPrefix) {
			file.UploadError = ChecksumVerifyPrefix + "uploader cannot read object"
		}
		return persistBinlogFile(ctx, writer, file)
	}
	match, err := checker.SealedObjectMatches(ctx, file.FilePath, file.ObjectKey)
	if err != nil {
		file.UploadState = "UPLOAD_FAILED"
		file.UploadError = ChecksumVerifyPrefix + err.Error()
		file.Checksum = ""
		return persistBinlogFile(ctx, writer, file)
	}
	if !match {
		file.UploadState = "UPLOAD_FAILED"
		file.UploadError = ChecksumMismatchError
		file.Checksum = ChecksumMismatch
		return persistBinlogFile(ctx, writer, file)
	}
	file.UploadState = "UPLOADED"
	file.UploadError = ""
	file.Checksum = ChecksumMatch
	if file.UploadedAt.IsZero() {
		file.UploadedAt = time.Now()
	}
	return persistBinlogFile(ctx, writer, file)
}

func persistBinlogFile(ctx context.Context, writer BinlogFileWriter, file BinlogFile) (BinlogFile, error) {
	file = fillSealDigest(file)
	if writer == nil {
		return file, nil
	}
	return file, writer.UpsertBinlogFile(ctx, file)
}

// fillSealDigest records the sealed file's SHA-256 when the catalog row does
// not already have one. An existing digest is left alone. A file that cannot
// be read leaves the row unchanged and does not fail the upload.
func fillSealDigest(file BinlogFile) BinlogFile {
	if strings.TrimSpace(file.SHA256) != "" || strings.TrimSpace(file.FilePath) == "" {
		return file
	}
	facts, err := binlog.ReadSealFacts(file.FilePath)
	if err != nil || facts.SHA256 == "" {
		return file
	}
	file.SHA256 = facts.SHA256
	if facts.HasSpan {
		if file.FirstEventAt == nil {
			first := facts.First
			file.FirstEventAt = &first
		}
		if file.LastEventAt == nil {
			last := facts.Last
			file.LastEventAt = &last
		}
	}
	// The ledger is what a standalone process compares against when there is no catalog column.
	// A failed append leaves that segment unavailable to the rehasher, as a seal without a ledger line already does.
	if err := binlog.RecordSealFacts(file.FilePath, facts); err != nil {
		log.Printf("seal checksum ledger task=%s file=%s: %v", file.TaskID, file.FilePath, err)
	}
	return file
}

func checksumVerifyPending(file BinlogFile) bool {
	switch strings.ToLower(strings.TrimSpace(file.Checksum)) {
	case ChecksumMatch, ChecksumMismatch:
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(file.UploadError), ChecksumVerifyPrefix)
}

// sealedChecksum is match only when the stored object compares equal to the sealed file.
// mismatch is a finished comparison whose bytes differ.
// A HEAD error is returned so the caller can retry the check.
// An uploader that cannot read the object returns an empty checksum and no error.
func sealedChecksum(ctx context.Context, uploader FileUploader, file BinlogFile) (string, error) {
	checker, ok := uploader.(sealedObjectChecker)
	if !ok {
		return "", nil
	}
	match, err := checker.SealedObjectMatches(ctx, file.FilePath, file.ObjectKey)
	if err != nil {
		return "", err
	}
	if !match {
		return ChecksumMismatch, nil
	}
	return ChecksumMatch, nil
}
