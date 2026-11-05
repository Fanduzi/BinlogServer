// Package replication provides module-level functionality for replication.
// input: source replication config, flavor-aware identity, checkpoint/file metadata store dependencies, and the upload client wired as object deleter and object reader
// output: replication run control with the binlog dump TLS config taken from source.tls (ADR 0012), source file/pos from SHOW BINARY LOG STATUS on MySQL 8.4+ and SHOW MASTER STATUS on older MySQL and MariaDB, observable OPEN/SEALED artifacts, at-tip as soon as dump file/pos matches master (fresh LATEST or FILE_POS already there), a mid-file format description written once ahead of the first copied event without moving the checkpoint or the delay sample, a later description of a segment that already has events left out of the file and the delay, idle at-tip only when dump matches master file/pos, stop/start and kill-then-adopt resume from the last durable event in the local open segment (not SHOW MASTER STATUS and not position 4) while keeping those bytes, sealed-file handoff for upload, retention purge that deletes the bucket object for a sealed uploaded segment whose checksum is match and returns OBJECT_PURGE_FAILED without removing the local file when that delete fails, a longer bucket retention that deletes only the local file of a checksum-matched uploaded segment still inside that window, retention that keeps an expired sealed UPLOAD_FAILED or LOCAL_ONLY file and an on-disk uploaded file whose checksum is not match, recording that file as UPLOAD_FAILED, and its catalog row when upload and a catalog are configured and records one RETENTION_SKIPPED_NOT_UPLOADED event per file plus the binlog_server_retention_blocked_files count until a later pass purges the uploaded copy, drops a sealed catalog row in this task directory that has no remote copy when no uploader is configured and that local file is gone, only when that purge removed the file or the row is past local retention by sealed_at (else created_at), and records one RETENTION_REMOVED event naming the file; a gone row still inside local retention stays (SEGMENT_MISSING evidence, ADR 0011 PR-3), and when upload is configured records that same event then retention_removed_at for a checksum-matched uploaded segment whose local file was deleted inside the bucket window (a record failure is RETENTION_RECORD_FAILED and that pass is not clean; ErrWriteFenced is not); a key whose event was written while the 000010 column was absent stays pending, and the next pass after the column appears writes only the marker (#437), a rotate checkpoint on the next file before that file is opened so a failed purge resumes there instead of resealing the file just sealed, with that checkpoint and the open under WithChainGate's HoldChain and the sealed upload after the file exists (#441), permanent source errors including the MariaDB flavor hint when @@server_uuid is missing, adopted leftover directories that keep unrelated segments while continuing an open segment that already ends at the adopted FILE_POS, and lease takeover that continues in a readable catalog file_path directory under this worker's data_dir from its last complete event (readable paths outside data_dir are permanent SEGMENT_NOT_ON_WORKER, #421 sc1), resumes a checkpoint already inside a sealed UPLOADED object from that object, or returns permanent SEGMENT_NOT_ON_WORKER naming the missing segment without creating a new directory when that unuploaded tail is not readable, moves a readable epoch-0 bare OPEN file on this worker to .open.eN and continues it, moves a magic-only or header-only .open.eN already on this worker onto the new epoch and continues from the saved checkpoint instead of SEGMENT_NOT_ON_WORKER (a new epoch never renames an earlier epoch's open file: it copies the complete events into a synced .takeover-* temp, renames that onto .open.eN, and removes the old file, so a frozen earlier owner that wakes and writes through its old handle cannot change the continued or sealed segment, #415), records a sealed file whose upload did not finish as UPLOAD_FAILED so the existing retry uploads and verifies it, records that sealed file's start_pos and end_pos from the first and last events in the file, returns permanent SEALED_FILE_EXISTS when that sealed file is already on disk, returns permanent CHECKPOINT_WRITE_FAILED for a checkpoint write that is not a transient metadata error, returns a lease handoff when the seal-time epoch no longer matches, does not append an artificial rotate whose end_log_pos is 0 and still seals the current file and continues on the next file when that rotate names one, does not seal or upload that file when it still has only the magic header, and does not create task-{id}.binlog when the start file is empty: the dump rotate names the source file and that name is the segment, resumes a readable open segment that already ends with that rotate from the last event whose end_log_pos is not 0 instead of SEGMENT_NOT_ON_WORKER, and bounds the post-seal upload with the same upload timeout the retry path uses, and keeps one catalog row per durable epoch so a later open segment does not erase an earlier sealed path, upload state, checksum, or object key, and drops an OPEN catalog row in this segment directory when that file is no longer there, keeps the executed GTID on every flushed checkpoint including the rotate onto the next file by decoding raw-mode GTID and query bodies, and continues a file/pos resume with that GTID when MySQL 1236 is returned by StartSync or by the first stream read, closing that syncer and opening StartSyncGTID, and when that file/pos resume has no stored GTID returns text that names 1236 and a purged binlog, and returns an already-open dump to the scheduler as SOURCE_UNREACHABLE after 5 reconnects from the flushed GTID set or file position (about 5s) so a longer source outage leaves RUNNING. go-mysql auto-reconnect stays off: in raw mode its retry still dumps the GTID set passed to StartSyncGTID, not the set flushed since, and saves a resolved LATEST file and position with an empty gtid_set before the dump so a retry continues from that anchor instead of resolving LATEST again. Rotate and retention read binlog_files in bounded (file_name, epoch) pages. Takeover of an UPLOADED segment streams the object to a temp file and renames it only after the full body is copied, so a failed download does not leave a truncated segment. A later rotate that does not extend that segment past a verified UPLOADED epoch of the same source file does not seal or upload another copy. Closing a dump records its MySQL connection id and KILL that Binlog Dump thread with the current source password before Run returns; the next run KILL that same id again before StartSync, so a password change during Stop does not leave the old thread beside the new one. A KILL that cannot reach the source is reported so the task can stay STOPPED with that connection id pending. The dump sets master_heartbeat_period to 15s. A clean close is about that period. A half-open path waits on the source TCP retransmission timeout, not net_write_timeout. The open connection id is published as soon as the dump is up. An unconfirmed KILL does not open another dump. Retention deletes only a name ClassifySegment calls a sealed segment, so a rejected name including .takeover-* stays. Worker startup and materializeUploaded before CreateTemp delete a .takeover-* left by a crashed process, log the task id, file name, and size, and leave a temp this process is still writing. Enroll sets start_pos and end_pos from SegmentPositions and leaves them unknown when that cursor is not ok. Opening the task directory repairs a stored end_pos of 0 from a readable local segment without uploading that object again. A dump connection whose server identity differs from the server that owns the open segment seals that segment under the old identity and continues from the executed GTID set when the new MySQL primary still has every stored transaction in its binlogs, or returns permanent SOURCE_SWITCHOVER naming both identities when the backup has no GTID, the new primary is missing or has purged those transactions, or the source is MariaDB. A stream error before the next event, including MySQL 1236 from StartSync or the first read, reads the identity again and uses that same plan; the same identity or a failed read keeps the original error, so a purged binlog on the same server still names 1236. A rotate to an older file, a real rotate that names the open file, or a transaction event behind the flushed cursor returns permanent STREAM_REGRESSION; a re-sent file header behind the cursor is ignored, and GTID holes, out-of-order GTIDs, and interleaved UUIDs never fail. Before a GTID task resumes, the open segment's complete transactions are added to the executed set and an unfinished trailing transaction is cut where the last complete one ended (or, when no clean cut exists, its GTID is carried as pending); damaged and adopted directories are left as they are. An in-process reconnect resumes by the flushed file/pos with the executed set as the 1236 fallback. A GTID already in the flushed set is skipped with the rest of that transaction and is not recorded again. A segment that rotates to its own or an older file, or an event position that goes backwards inside one segment, returns permanent STORAGE_INCONSISTENT before the dump starts. Out-of-order GTIDs and a gap between files do not. Files from a later server are stored as {identity}.{source file name}.; every sealed segment's transactions join the resume set before the open tail, so a checkpoint row that lags the segments does not resume short (#391). With a write fence (cluster), the run context carries the (owner, epoch) token; a stale epoch is refused before run start, opening a segment, sealing (renameat2 RENAME_NOREPLACE) and uploading, and the refusal is a lease handoff (ADR 0009 P2-6b, #417). ENOENT on this run's .open.eN after that epoch is lost or a newer epoch holds the lease is the same handoff, not FAILED (#457). A missing segment while this epoch still holds the lease, including SEGMENT_NOT_ON_WORKER, still fails
// Metadata-backed default uploads use a bounded, run-owned lane outside event consumption, preserve pending state on saturation, and cancel/join before Run returns (ADR 0002); custom handlers and no-metadata uploads stay synchronous.
// pos: data-plane runtime that consumes MySQL/MariaDB binlog stream and emits durable outputs
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/meta"
	"binlog_server/internal/tasks"

	sqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

var binlogMagic = []byte{0xfe, 'b', 'i', 'n'}

// segmentHasEvents reports whether the open segment already holds an event
// after the 4-byte magic header. A missing path is treated as empty so a
// test double that only captures writes still receives the format description.
func segmentHasEvents(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Size() > int64(len(binlogMagic))
}

var ErrLeaseEpochMismatch = errors.New("lease/epoch mismatch")

const (
	defaultServerIDBase uint32 = 200000
	defaultServerIDMod  uint32 = 1000000
)

// MySQLRunner 负责执行复制协议拉流、文件落盘、checkpoint 与上传流程。
type MySQLRunner struct {
	// recv holds one *recvMark per task: the dump session and when it last
	// received anything. A read error after a silence as long as the read
	// timeout is a stall, however go-mysql words the error.
	recv sync.Map
	// liveness is the scheduler's per-task source liveness clock
	// (BindLiveness); sockets holds each task's current *socketClock.
	livenessMu sync.Mutex
	liveness   func(taskID string) *tasks.SourceLiveness
	sockets    sync.Map
	// heartbeat and readTimeout override dumpHeartbeatPeriod and
	// dumpReadTimeout (WithDumpTimeouts; zero is the default).
	heartbeat, readTimeout time.Duration
	// clock is time.Now; tests step it.
	clock           func() time.Time
	dataDir         string
	fetcher         sourceMetaFetcher
	checkpointStore CheckpointStore
	fileMetaStore   FileMetaStore
	uploadPrefix    string
	objectDeleter   objectDeleter
	objectOpener    objectOpener
	leaseVerifier   LeaseVerifier
	writeFence      tasks.WriteFence
	// chainGate is held across the next-file checkpoint and the open that
	// makes that file visible (design §27, #441). Nil skips the lock.
	chainGate     chainGate
	sealedHandler func(context.Context, tasks.BinlogFile) error
	// asyncUpload allows the default uploader path to offload sealed files to
	// the run-scoped queue (ADR 0002): metadata-backed default WithUploader.
	asyncUpload bool
	// uploadTimeout bounds the post-seal put. It is the same meta.timeout.upload_sec
	// value Scheduler.withUploadTimeout uses for background retry. Zero means no extra deadline.
	uploadTimeout    time.Duration
	progressReporter ProgressReporter
	newSyncer        func(replication.BinlogSyncerConfig) binlogSyncer
	writerOpener     func(task tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error)

	retentionMu           sync.Mutex
	retentionSkipNoted    map[string]struct{}
	retentionRemovedNoted map[string]struct{}
	// retentionMarkerPending is a noted key whose RETENTION_REMOVED event was
	// written while migration 000010 was absent. The next pass writes only
	// the marker (#437).
	retentionMarkerPending map[string]struct{}
	retentionCleanAt       map[string]time.Time
	retentionRecordFails   atomic.Uint64

	dumpMu       sync.Mutex
	dumpConn     map[string]uint32
	latestSource func(taskID string) (tasks.SourceConfig, bool)
	dumpCleanup  func(taskID string, source tasks.SourceConfig, connectionID uint32, killErr error)
	dumpHeld     func(taskID string, source tasks.SourceConfig, connectionID uint32, epoch int64)
	// killDump is set by tests. Production uses killMySQLDumpThread.
	killDump         func(source tasks.SourceConfig, connectionID uint32) error
	retentionBlocked map[string]int

	// anchorMu guards anchor, the LATEST file/pos resolved by this process.
	// A retry with no metadata store reads it so it does not resolve LATEST again.
	anchorMu sync.Mutex
	anchor   map[string]resolvedPos

	// takeoverMu guards takeoverLive, the temp paths this process is writing.
	// Startup and the next materialize skip those paths.
	takeoverMu   sync.Mutex
	takeoverLive map[string]struct{}

	onSourceSwitch func(taskID string, notice tasks.SourceSwitchNotice)
	// findingReport/findingResolve are the scheduler's finding sink (ADR 0009).
	findingReport  func(tasks.Finding)
	findingResolve func(taskID string, kind tasks.FindingKind, subject string)
}

// resolvedPos is the file and position a LATEST start already chose.
type resolvedPos struct {
	file string
	pos  uint32
}

type sourceMetaFetcher interface {
	MasterStatusFetcher
	FetchServerUUID(ctx context.Context, source tasks.SourceConfig) (string, error)
}

type eventHandlerFunc func(*replication.BinlogEvent) error

type binlogStreamer interface {
	GetEvent(context.Context) (*replication.BinlogEvent, error)
}

type binlogSyncer interface {
	StartSync(gomysql.Position) (binlogStreamer, error)
	StartSyncGTID(gomysql.GTIDSet) (binlogStreamer, error)
	Close()
}

type liveBinlogSyncer struct {
	inner *replication.BinlogSyncer
}

func (s *liveBinlogSyncer) StartSync(pos gomysql.Position) (binlogStreamer, error) {
	return s.inner.StartSync(pos)
}

func (s *liveBinlogSyncer) StartSyncGTID(set gomysql.GTIDSet) (binlogStreamer, error) {
	return s.inner.StartSyncGTID(set)
}

func (s *liveBinlogSyncer) Close() {
	s.inner.Close()
}

func (s *liveBinlogSyncer) LastConnectionID() uint32 {
	if s == nil || s.inner == nil {
		return 0
	}
	return s.inner.LastConnectionID()
}

// BindDumpSource stores the lookup the scheduler uses for the password
// currently saved on the task. Close KILL uses it when the dump was opened
// with an older password.
func (r *MySQLRunner) BindDumpSource(fn func(taskID string) (tasks.SourceConfig, bool)) {
	r.dumpMu.Lock()
	r.latestSource = fn
	r.dumpMu.Unlock()
}

// BindDumpCleanup reports each KILL. A non-nil error means the source was not reachable.
func (r *MySQLRunner) BindDumpCleanup(fn func(taskID string, source tasks.SourceConfig, connectionID uint32, killErr error)) {
	r.dumpMu.Lock()
	r.dumpCleanup = fn
	r.dumpMu.Unlock()
}

// BindFindings connects the runner to the scheduler's finding sink.
func (r *MySQLRunner) BindFindings(report func(tasks.Finding), resolve func(string, tasks.FindingKind, string)) {
	r.dumpMu.Lock()
	r.findingReport = report
	r.findingResolve = resolve
	r.dumpMu.Unlock()
}

func (r *MySQLRunner) findingSink() (func(tasks.Finding), func(string, tasks.FindingKind, string)) {
	if r == nil {
		return nil, nil
	}
	r.dumpMu.Lock()
	defer r.dumpMu.Unlock()
	return r.findingReport, r.findingResolve
}

func (r *MySQLRunner) signalFail(f tasks.Finding) {
	if report, _ := r.findingSink(); report != nil {
		report(f)
	}
}

func (r *MySQLRunner) signalOK(taskID string, kind tasks.FindingKind, subject string) {
	if _, resolve := r.findingSink(); resolve != nil {
		resolve(taskID, kind, subject)
	}
}

// BindSourceSwitch records a VIP source switch on the scheduler event list.
func (r *MySQLRunner) BindSourceSwitch(fn func(taskID string, notice tasks.SourceSwitchNotice)) {
	r.dumpMu.Lock()
	r.onSourceSwitch = fn
	r.dumpMu.Unlock()
}

// BindDumpHeld records the connection id as soon as the dump is open.
func (r *MySQLRunner) BindDumpHeld(fn func(taskID string, source tasks.SourceConfig, connectionID uint32, epoch int64)) {
	r.dumpMu.Lock()
	r.dumpHeld = fn
	r.dumpMu.Unlock()
}

// KillDumpThread KILL one connection id. Tests replace killDump.
func (r *MySQLRunner) KillDumpThread(source tasks.SourceConfig, connectionID uint32) error {
	return r.killDumpThread(source, connectionID)
}

func (r *MySQLRunner) notedDumpConn(taskID string) uint32 {
	r.dumpMu.Lock()
	defer r.dumpMu.Unlock()
	return r.dumpConn[taskID]
}

func (r *MySQLRunner) noteDumpConn(taskID string, id uint32) {
	r.dumpMu.Lock()
	defer r.dumpMu.Unlock()
	if r.dumpConn == nil {
		r.dumpConn = make(map[string]uint32)
	}
	r.dumpConn[taskID] = id
}

func (r *MySQLRunner) clearDumpConn(taskID string, id uint32) {
	r.dumpMu.Lock()
	defer r.dumpMu.Unlock()
	if r.dumpConn[taskID] == id {
		delete(r.dumpConn, taskID)
	}
}

func (r *MySQLRunner) sourceForKill(task tasks.Task) tasks.SourceConfig {
	r.dumpMu.Lock()
	fn := r.latestSource
	r.dumpMu.Unlock()
	if fn != nil {
		if latest, ok := fn(task.ID); ok && latest.Host != "" && latest.User != "" && latest.Password != "" {
			return latest
		}
	}
	return task.Source
}

func (r *MySQLRunner) releaseDumpConn(task tasks.Task, id uint32) {
	if id == 0 {
		return
	}
	r.noteDumpConn(task.ID, id)
	source := r.sourceForKill(task)
	err := r.killDumpThread(source, id)
	if err != nil {
		log.Printf("binlog dump thread still open task=%s conn=%d err=%v", task.ID, id, err)
	} else {
		r.clearDumpConn(task.ID, id)
	}
	r.dumpMu.Lock()
	notify := r.dumpCleanup
	r.dumpMu.Unlock()
	if notify != nil {
		notify(task.ID, source, id, err)
	}
}

func (r *MySQLRunner) publishDumpConn(task tasks.Task, syncer binlogSyncer) {
	id := dumpConnectionID(syncer)
	if id == 0 {
		return
	}
	r.noteDumpConn(task.ID, id)
	r.dumpMu.Lock()
	notify := r.dumpHeld
	r.dumpMu.Unlock()
	if notify != nil {
		notify(task.ID, r.sourceForKill(task), id, task.Epoch)
	}
}

func (r *MySQLRunner) closeDump(task tasks.Task, syncer binlogSyncer) {
	if syncer == nil {
		return
	}
	id := dumpConnectionID(syncer)
	// go-mysql's Close dials the source to KILL the old thread and waits for
	// it; on a dead network that takes minutes. Bound it: the thread id is
	// kept and releaseDumpConn KILLs it (bounded) or leaves it to the pending
	// dump cleanup, so the reconnect is not held (#338 QA P2).
	closed := make(chan struct{})
	go func() {
		syncer.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(dumpCloseTimeout):
		log.Printf("binlog syncer close still running after %s task=%s conn=%d; continuing", dumpCloseTimeout, task.ID, id)
	}
	r.releaseDumpConn(task, id)
}

// abandonStalledDump leaves a dump that went silent without waiting for it.
// Close and KILL would wait on the same dead path, which kept the task
// RUNNING for ~15s after DUMP_STALLED (#338 re-QA-2). The connection id stays
// noted, so the next run KILLs it (releaseNotedDump) before it opens a new
// dump, and an unconfirmed KILL still does not open one.
func (r *MySQLRunner) abandonStalledDump(task tasks.Task, syncer binlogSyncer) {
	if syncer == nil {
		return
	}
	log.Printf("binlog dump stalled task=%s conn=%d; closing in the background, the next start KILLs it first", task.ID, dumpConnectionID(syncer))
	go syncer.Close()
}

func dumpConnectionID(syncer binlogSyncer) uint32 {
	identified, ok := syncer.(interface{ LastConnectionID() uint32 })
	if !ok || identified == nil {
		return 0
	}
	return identified.LastConnectionID()
}

func (r *MySQLRunner) killDumpThread(source tasks.SourceConfig, connectionID uint32) error {
	if connectionID == 0 {
		return nil
	}
	if r.killDump != nil {
		return r.killDump(source, connectionID)
	}
	return killMySQLDumpThread(source, connectionID)
}

// killMySQLDumpThread KILL a Binlog Dump thread left behind when Close could
// not log in with the password the dump used. A reused connection id that is
// no longer a Binlog Dump for this user is left alone.
func killMySQLDumpThread(source tasks.SourceConfig, connectionID uint32) error {
	if connectionID == 0 || source.Host == "" || source.Port == 0 || source.User == "" {
		return nil
	}
	conn, err := connectSource(context.Background(), source)
	if err != nil {
		return err
	}
	defer conn.Close()

	user := strings.ReplaceAll(source.User, "'", "''")
	result, err := conn.Execute(fmt.Sprintf("SELECT COMMAND FROM information_schema.processlist WHERE ID=%d AND USER='%s'", connectionID, user))
	if err != nil {
		return err
	}
	if result == nil || result.Resultset == nil || result.Resultset.RowNumber() == 0 {
		return nil
	}
	command, err := result.GetString(0, 0)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(command, "Binlog Dump") {
		return nil
	}
	if _, err = conn.Execute(fmt.Sprintf("KILL %d", connectionID)); err != nil {
		if gomysql.ErrorCode(err.Error()) == gomysql.ER_NO_SUCH_THREAD {
			return nil
		}
		return err
	}
	return nil
}

// HandleEvent 让函数类型实现 go-mysql 的事件处理接口。
func (f eventHandlerFunc) HandleEvent(e *replication.BinlogEvent) error {
	return f(e)
}

// CheckpointStore 定义 checkpoint 持久化接口。
type CheckpointStore interface {
	// UpsertCheckpoint 持久化 checkpoint。
	UpsertCheckpoint(ctx context.Context, taskID string, checkpoint binlog.Checkpoint) error
	// LoadCheckpoint 读取最近 checkpoint。
	LoadCheckpoint(ctx context.Context, taskID string) (binlog.Checkpoint, bool, error)
}

// RunnerOption 用于可选注入 runner 的扩展能力。
type RunnerOption func(*MySQLRunner)

// WithCheckpointStore 注入 checkpoint 存储。
func WithCheckpointStore(store CheckpointStore) RunnerOption {
	return func(r *MySQLRunner) {
		r.checkpointStore = store
	}
}

// FileMetaStore 定义文件元数据存储接口。
type FileMetaStore interface {
	// UpsertBinlogFile 持久化文件元数据。
	UpsertBinlogFile(ctx context.Context, meta tasks.BinlogFile) error
}

// WithFileMetaStore 注入文件元数据存储。
func WithFileMetaStore(store FileMetaStore) RunnerOption {
	return func(r *MySQLRunner) {
		r.fileMetaStore = store
	}
}

// ProgressReporter 定义复制进度上报接口。
type ProgressReporter interface {
	// ReportReplicationProgress 上报复制进度。atTip 表示 dump 已在源库当前 file/pos。
	ReportReplicationProgress(taskID string, sourceEventAt time.Time, file string, pos uint32, atTip bool)
}

// SourceCaughtUpReporter is an optional ProgressReporter extension: a
// heartbeat from the dump means the run is caught up with its source
// (design 0009 §24.9, TASK_NO_PROGRESS).
type SourceCaughtUpReporter interface {
	ReportSourceCaughtUp(taskID string)
}

// LeaseVerifier 封文件前问租约是否仍在。tasks.LeaseManager 直接满足，不必经 App 转一层。
type LeaseVerifier interface {
	Verify(ctx context.Context, taskID, workerID string, epoch int64) (bool, error)
}

type leaseVerifierFunc func(context.Context, string, string, int64) (bool, error)

func (f leaseVerifierFunc) Verify(ctx context.Context, taskID, workerID string, epoch int64) (bool, error) {
	return f(ctx, taskID, workerID, epoch)
}

// WithUploader 注入对象存储上传器及 object key prefix。
func WithUploader(uploader tasks.FileUploader, prefix string) RunnerOption {
	return func(r *MySQLRunner) {
		r.uploadPrefix = prefix
		if deleter, ok := uploader.(objectDeleter); ok {
			r.objectDeleter = deleter
		}
		if opener, ok := uploader.(objectOpener); ok {
			r.objectOpener = opener
		}
		r.sealedHandler = func(ctx context.Context, file tasks.BinlogFile) error {
			updated, err := tasks.ApplySealedUpload(ctx, uploader, r.fileMetaStore, file)
			report, resolve := r.findingSink()
			tasks.NoteUploadOutcome(report, resolve, updated, err)
			return err
		}
		r.asyncUpload = uploader != nil
	}
}

// WithUploadTimeout bounds the post-seal upload. The duration is meta.timeout.upload_sec,
// the same value the background retry passes to withUploadTimeout. A timeout becomes
// UPLOAD_FAILED and the dump continues.
func WithUploadTimeout(timeout time.Duration) RunnerOption {
	return func(r *MySQLRunner) {
		if timeout > 0 {
			r.uploadTimeout = timeout
		}
	}
}

// WithObjectDeleter 注入保留清理时使用的对象删除器。生产启动把上传客户端传进来。
// 同一个客户端实现了 OpenObject 时，接管用它把已上传的封存对象读回来。
func WithObjectDeleter(deleter objectDeleter) RunnerOption {
	return func(r *MySQLRunner) {
		r.objectDeleter = deleter
		if opener, ok := deleter.(objectOpener); ok {
			r.objectOpener = opener
		}
	}
}

// WithSealedHandler 在封文件后把已 seal 文件交给调用方上传（生产由 App 注入 ApplySealedUpload）。
func WithSealedHandler(handler func(context.Context, tasks.BinlogFile) error, prefix string) RunnerOption {
	return func(r *MySQLRunner) {
		r.sealedHandler = handler
		r.uploadPrefix = prefix
		r.asyncUpload = false
	}
}

// WithLeaseVerifier 注入封文件前的租约校验（LeaseManager.Verify 可直接传入）。
func WithLeaseVerifier(verifier LeaseVerifier) RunnerOption {
	return func(r *MySQLRunner) {
		r.leaseVerifier = verifier
	}
}

// chainGate is the per-task lock shared with the health evaluator (design §27).
type chainGate interface {
	HoldChain(taskID string) (release func())
}

// WithChainGate installs the lock rotate holds from the next-file checkpoint
// until the new open file is in the directory. A nil gate still opens that
// file before the sealed upload.
func WithChainGate(g chainGate) RunnerOption {
	return func(r *MySQLRunner) {
		if r != nil {
			r.chainGate = g
		}
	}
}

// WithWriteFence injects the worker's lease clock. Every write boundary of a
// run (segment bytes, a new open file, seal, checkpoint, catalog row, upload)
// asks it before the side effect, and the run context carries the fencing
// token so the metadata store checks it against task_leases in the same
// transaction (ADR 0009 P2-6, #417). Cluster mode only.
func WithWriteFence(fence tasks.WriteFence) RunnerOption {
	return func(r *MySQLRunner) {
		r.writeFence = fence
	}
}

// WithProgressReporter 注入复制进度上报器。
func WithProgressReporter(reporter ProgressReporter) RunnerOption {
	return func(r *MySQLRunner) {
		r.progressReporter = reporter
	}
}

// NewMySQLRunner 创建 MySQL binlog 拉流执行器。
func NewMySQLRunner(dataDir string, opts ...RunnerOption) *MySQLRunner {
	if dataDir == "" {
		dataDir = "./data"
	}
	r := &MySQLRunner{
		dataDir: dataDir,
		fetcher: &mysqlStatusFetcher{},
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run 兼容 Runner 基础接口，不包含 ready 回调。
func (r *MySQLRunner) Run(ctx context.Context, task tasks.Task) error {
	// 兼容 Runner 基础接口：不携带 ready 回调。
	return finishRun(r.run(ctx, task, nil))
}

// RunWithNotify 在内部 ready 后触发回调，供 Scheduler 精准切 RUNNING。
func (r *MySQLRunner) RunWithNotify(ctx context.Context, task tasks.Task, onReady func()) error {
	// 提供给 Scheduler 的增强接口：runner ready 时主动回调。
	return finishRun(r.run(ctx, task, onReady))
}

// finishRun tells the scheduler to stop when this epoch no longer owns the task.
func finishRun(err error) error {
	if err == nil || (!errors.Is(err, ErrLeaseEpochMismatch) && !errors.Is(err, tasks.ErrWriteFenced)) {
		return err
	}
	return tasks.NewLeaseHandoff(err)
}

// latestAnchor is the LATEST file/pos this process already resolved for taskID.
func (r *MySQLRunner) latestAnchor(taskID string) (string, uint32, bool) {
	r.anchorMu.Lock()
	defer r.anchorMu.Unlock()
	saved, ok := r.anchor[taskID]
	if !ok || saved.file == "" || saved.pos == 0 {
		return "", 0, false
	}
	return saved.file, saved.pos, true
}

// persistLatestAnchor records a resolved LATEST file/pos before the dump.
// gtid_set is empty: a position in the middle of a file is not an executed set.
func (r *MySQLRunner) persistLatestAnchor(ctx context.Context, taskID, file string, pos uint32) error {
	if taskID == "" || file == "" || pos == 0 {
		return nil
	}
	r.anchorMu.Lock()
	if r.anchor == nil {
		r.anchor = make(map[string]resolvedPos)
	}
	r.anchor[taskID] = resolvedPos{file: file, pos: pos}
	r.anchorMu.Unlock()
	if r.checkpointStore == nil {
		return nil
	}
	err := r.checkpointStore.UpsertCheckpoint(ctx, taskID, binlog.Checkpoint{File: file, Pos: pos})
	if err != nil {
		return checkpointWriteError(err)
	}
	return nil
}

// checkpointWriteError keeps a metadata blip retryable and fails a write that will not clear.
func checkpointWriteError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tasks.ErrWriteFenced) {
		return err
	}
	if meta.IsTransientMySQLError(err) {
		return tasks.NewMetadataStoreError("save checkpoint", err)
	}
	return tasks.NewPermanentError(tasks.CodeCheckpointWriteFailed, err.Error())
}

// run 执行一次任务复制会话，包含 checkpoint 恢复、拉流、落盘与收尾流程。
// run is one replication attempt, in five phases (ADR 0008):
// resolveRunStart (run_start.go) decides where the dump begins; the open
// segment (run_segment.go) is opened; the dump connects (run_dump.go);
// handleEvent (run_events.go) applies each event; pump (run_dump.go)
// reconnects and classifies how a stream error ends the run.
func (r *MySQLRunner) run(ctx context.Context, task tasks.Task, onReady func()) (retErr error) {
	// ADR 0009 P2-6 (#417): every write of this run is fenced by (owner,
	// epoch). The context carries the token to the metadata store; the local
	// lease clock is asked before any byte reaches the task directory.
	if r.writeFence != nil && task.Epoch > 0 {
		ctx = tasks.WithFenceIdentity(ctx, tasks.FenceIdentity{TaskID: task.ID, Owner: task.OwnerWorkerID, Epoch: task.Epoch})
		if err := r.fenceWrite(task, "run start"); err != nil {
			return err
		}
	}
	// The metadata-backed default uploader offloads sealed uploads so a held
	// or slow PUT cannot pin source reads, fsync, or the post-rotate
	// checkpoint. Deferred BEFORE dump/segment defers so its join runs last.
	ctx, finishUpload := r.withRunUploadQueue(ctx, task.ID)
	defer func() {
		if ferr := finishUpload(); ferr != nil &&
			(retErr == nil || errors.Is(retErr, context.Canceled)) {
			retErr = ferr
		}
	}()
	plan, err := r.resolveRunStart(ctx, task)
	if err != nil {
		return err
	}
	l := &runLoop{r: r, ctx: ctx, task: task, runStart: plan}

	// 打开当前 open 文件并构造 writer。
	// GTID 启动还没有源文件名。等 dump 的 Rotate 给出名字再打开，
	// 不创建 task-{id}.binlog，也不把只有 magic 的占位文件封存上传。
	seg := &openSegment{
		r:         r,
		ctx:       ctx,
		task:      task,
		session:   plan.session,
		executed:  plan.executed,
		carried:   plan.carried,
		name:      plan.session.serverName(plan.start.File),
		pos:       plan.start.Pos,
		startPos:  plan.start.Pos,
		createdAt: time.Now(),
		// Semi-sync ACKs marked events when the handler returns: their bytes
		// must be durable first, so this segment keeps per-event fsync.
		semiSync: task.Source.SemiSync,
	}
	l.seg = seg
	base := r.writerOpener
	if base == nil {
		base = func(task tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error) {
			var f *os.File
			var w *binlog.Writer
			var path string
			var err error
			if l.segmentDir != "" {
				f, w, path, err = r.openBinlogWriterIn(ctx, l.segmentDir, task, fileName, initialPos, l.sourceServerUUID, l.carried)
			} else {
				f, w, path, err = r.openBinlogWriter(ctx, task, fileName, initialPos, l.sourceServerUUID)
			}
			// A nil *os.File becomes a non-nil io.Closer. The deferred close
			// would then log a failure for a file that was never opened.
			if f == nil {
				return nil, w, path, err
			}
			return f, w, path, err
		}
	}
	seg.opener = func(task tasks.Task, fileName string, initialPos uint32) (io.Closer, *binlog.Writer, string, error) {
		return base(task, l.session.diskName(fileName), initialPos)
	}
	if seg.name != "" {
		if err := seg.openAt(seg.name, seg.pos); err != nil {
			return err
		}
	}
	defer seg.close()

	// 建立复制连接。
	semiSyncRequested := task.Source.SemiSync
	cfg := buildSyncerConfig(task)
	tlsCfg, err := sourceSyncerTLS(ctx, task.Source)
	if err != nil {
		return err
	}
	cfg.TLSConfig = tlsCfg
	cfg.HeartbeatPeriod, cfg.ReadTimeout = r.heartbeatPeriod(), r.dumpReadTimeout()
	cfg.Dialer = r.dumpDialer(task.ID)
	l.dump = &dumpConn{cfg: cfg, newSyncer: r.newSyncer}
	if semiSyncRequested {
		// 半同步模式使用同步处理器：只有 HandleEvent 成功返回后才会 ACK。
		// 这样可保证 ACK 发生在本地 fsync/checkpoint 成功之后（防止 ACK 早于持久化）。
		l.dump.cfg.SynchronousEventHandler = r.semiSyncHandler(task.ID, l.handleEvent)
	}
	if l.dump.newSyncer == nil {
		l.dump.newSyncer = func(cfg replication.BinlogSyncerConfig) binlogSyncer {
			return &liveBinlogSyncer{inner: replication.NewBinlogSyncer(cfg)}
		}
	}
	if err := l.releaseNotedDump(); err != nil {
		return err
	}
	l.dump.syncer = l.dump.newSyncer(l.dump.cfg)
	// The defer closes whatever syncer is current. A 1236 fallback closes the
	// old one itself, then replaces syncer, so the defer closes the new one once.
	defer func() {
		if l.dump.stalled {
			r.abandonStalledDump(task, l.dump.syncer)
			return
		}
		r.closeDump(task, l.dump.syncer)
	}()
	if err := l.openFirstDump(); err != nil {
		return err
	}

	// Adopt/resume is FILE_POS at a saved position. If that position is already the
	// master tip, report at-tip now. Waiting for the 2s idle poll lets the format
	// description header (binlog create time) cross the delay threshold first.
	if !l.atTip && l.start.Mode == tasks.StartModeFilePos && r.fetcher != nil {
		status, statusErr := r.fetcher.FetchMasterStatus(ctx, task.Source)
		if statusErr == nil && dumpAtOrBeyondMaster(seg.name, seg.pos, status) {
			l.atTip = true
		}
	}
	if l.atTip && r.progressReporter != nil {
		// StartSync is already at master file/pos; do not wait for idle or the next event.
		r.progressReporter.ReportReplicationProgress(task.ID, time.Now().UTC(), seg.name, seg.pos, true)
	}
	if onReady != nil {
		// 到这里说明“连接 + 起点 + writer”都已 ready，Scheduler 可安全切 RUNNING。
		onReady()
	}

	// 拉流循环：半同步由 syncer 的 goroutine 调 handleEvent，这里只等错误或取消。
	return l.pump(!semiSyncRequested)
}

func logCloseFailed(path string, err error) {
	log.Printf("close binlog file failed path=%s err=%v", path, err)
}

const idlePollInterval = 2 * time.Second

func (r *MySQLRunner) nextEvent(ctx context.Context, streamer binlogStreamer, taskID string, source tasks.SourceConfig, file string, pos uint32, atTip *bool) (*replication.BinlogEvent, error) {
	eventCtx, cancel := context.WithTimeout(ctx, idlePollInterval)
	mark := r.recvMark(taskID, streamer)
	// Silence is measured at the socket: go-mysql reads ahead into a deep
	// channel, so under load the last consumed event can be far newer than
	// the last byte, and a dead source looked alive until the read timeout
	// failed as a plain error (#383 QA F1). Without a dialed connection (a
	// fake syncer) the consumption mark is all there is.
	lastRead := func() time.Time {
		if at := r.socketLast(taskID); !at.IsZero() {
			return at
		}
		return mark.last()
	}
	event, err := streamer.GetEvent(eventCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			// No byte, not even a heartbeat, for the read timeout: a stall,
			// whatever go-mysql's own read deadline has done so far.
			if silent := r.now().Sub(lastRead()); silent >= r.dumpReadTimeout() {
				r.signalFail(tasks.Finding{TaskID: taskID, Kind: tasks.FindingDumpStalled, Severity: tasks.FindingWarning,
					Detail: fmt.Sprintf("dump received nothing, not even a heartbeat, for %s at %s:%d; reconnecting", silent.Truncate(time.Second), file, pos)})
				return nil, dumpStalled(fmt.Sprintf("dump silent for %s at %s:%d", silent.Truncate(time.Second), file, pos))
			}
			// Quiet dump wait is not at-tip by itself: FILE_POS/GTID catch-up can
			// idle while still behind SHOW MASTER STATUS. Confirm file then pos.
			// The probe never runs past the point where silence becomes a
			// stall, so a black-holed source is reported at the read timeout.
			budget := tipProbeTimeout
			if left := r.dumpReadTimeout() - r.now().Sub(lastRead()); left < budget {
				budget = max(left, 100*time.Millisecond)
			}
			tip := r.confirmIdleAtTip(ctx, source, file, pos, budget)
			if atTip != nil {
				*atTip = tip
			}
			if r.progressReporter != nil {
				eventAt := time.Time{}
				if tip {
					eventAt = time.Now().UTC()
				}
				r.progressReporter.ReportReplicationProgress(taskID, eventAt, file, pos, tip)
			}
			return nil, nil
		}
		// go-mysql turns the read timeout into ErrBadConn with the net.Error
		// as text, so the error type cannot tell a stall. The silence can.
		if silent := r.now().Sub(lastRead()); silent >= r.dumpReadTimeout()-r.stallSlack() {
			r.signalFail(tasks.Finding{TaskID: taskID, Kind: tasks.FindingDumpStalled, Severity: tasks.FindingWarning,
				Detail: fmt.Sprintf("dump received nothing, not even a heartbeat, for %s at %s:%d; reconnecting: %v", silent.Truncate(time.Second), file, pos, err)})
			return nil, dumpStalled(fmt.Sprintf("dump silent for %s at %s:%d: %v", silent.Truncate(time.Second), file, pos, err))
		}
		return nil, classifySourceError(err)
	}
	// Once per dump session, so a stall loaded from the store after a
	// restart also resolves when the new session receives data.
	if mark.touch(r.now()) {
		r.signalOK(taskID, tasks.FindingDumpStalled, "")
	}
	return event, nil
}

// dumpStallSlack absorbs scheduling jitter around the read timeout.
const dumpStallSlack = 2 * time.Second

// tipProbeTimeout bounds the idle SHOW MASTER STATUS probe as a whole.
const tipProbeTimeout = 5 * time.Second

// errDumpStalled marks a dump that received nothing for the read timeout.
var errDumpStalled = errors.New("dump connection silent past the read timeout")

// stallError is SOURCE_UNREACHABLE (the scheduler backs off and reconnects)
// and errDumpStalled (the run ends at once, without probing or reopening a
// dump through a path that just went silent).
type stallError struct{ err error }

func (e *stallError) Error() string        { return e.err.Error() }
func (e *stallError) Unwrap() error        { return e.err }
func (e *stallError) Is(target error) bool { return target == errDumpStalled }

func dumpStalled(msg string) error {
	return &stallError{err: tasks.NewRetryableSourceError(tasks.CodeSourceUnreachable, msg+": "+errDumpStalled.Error())}
}

// recvMark is touched by the async read loop and, for semi-sync, by the
// syncer's own goroutine through SynchronousEventHandler; mu guards it.
type recvMark struct {
	session  binlogStreamer
	mu       sync.Mutex
	at       time.Time
	resolved bool
}

func (m *recvMark) last() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.at
}

// touch records that the dump received something; it reports true the first
// time in this session, when an open DUMP_STALLED is resolved.
func (m *recvMark) touch(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.at = now
	if m.resolved {
		return false
	}
	m.resolved = true
	return true
}

// noteReceived is every event path's receive mark. The async loop reaches it
// through nextEvent; a semi-sync dump hands events to SynchronousEventHandler
// and never returns them from GetEvent, so its handler calls this directly.
func (r *MySQLRunner) noteReceived(taskID string) {
	v, ok := r.recv.Load(taskID)
	if !ok {
		return
	}
	if v.(*recvMark).touch(r.now()) {
		r.signalOK(taskID, tasks.FindingDumpStalled, "")
	}
}

// semiSyncHandler wraps the semi-sync event handler so each event resets the
// silence timer before it is applied and ACKed.
func (r *MySQLRunner) semiSyncHandler(taskID string, handle func(*replication.BinlogEvent) error) eventHandlerFunc {
	return func(event *replication.BinlogEvent) error {
		r.noteReceived(taskID)
		return handle(event)
	}
}

func (r *MySQLRunner) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// recvMark returns the task's mark for this dump session; a new streamer
// starts a new session whose silence counts from now.
func (r *MySQLRunner) recvMark(taskID string, streamer binlogStreamer) *recvMark {
	if v, ok := r.recv.Load(taskID); ok {
		if m := v.(*recvMark); sameSession(m.session, streamer) {
			return m
		}
	}
	m := &recvMark{session: streamer, at: r.now()}
	r.recv.Store(taskID, m)
	return m
}

func sameSession(a, b binlogStreamer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func (r *MySQLRunner) confirmIdleAtTip(ctx context.Context, source tasks.SourceConfig, file string, pos uint32, budget time.Duration) bool {
	if r.fetcher == nil {
		return false
	}
	// Bounded so a black-holed source cannot freeze the dump loop.
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	status, err := r.fetcher.FetchMasterStatus(probeCtx, source)
	if err != nil {
		return false
	}
	return dumpAtOrBeyondMaster(file, pos, status)
}

// sealedUploadPending is the upload_error stored before the put.
// It is not a checksum verify, so the existing retry uploads the file.
const sealedUploadPending = "upload pending"

// finalizeSealedFile seals the open file, records upload intent, and uploads.
// Tests and any caller that seals without the rotate loop use this.
func (r *MySQLRunner) finalizeSealedFile(
	ctx context.Context,
	task tasks.Task,
	sourceServerUUID string,
	localPath string,
	startPos uint32,
	endPos uint32,
	createdAt time.Time,
	sealedAt time.Time,
) error {
	meta, err := r.sealLocalFile(ctx, task, sourceServerUUID, localPath, startPos, endPos, createdAt, sealedAt)
	if err != nil {
		return err
	}
	return r.uploadSealed(ctx, meta)
}

// sealLocalFile renames the open segment and writes the catalog row.
// With an uploader, that row is UPLOAD_FAILED before the put, so a crash
// during the put is already in the retry set. With no uploader, it stays LOCAL_ONLY.
func (r *MySQLRunner) sealLocalFile(
	ctx context.Context,
	task tasks.Task,
	sourceServerUUID string,
	localPath string,
	startPos uint32,
	endPos uint32,
	createdAt time.Time,
	sealedAt time.Time,
) (tasks.BinlogFile, error) {
	// 常见误解：
	// 1) “上传失败就应该报错退出”不符合本项目策略；这里是 best-effort，失败仅记元数据。
	// 2) “seal 只是改文件名”不完整；cluster 下 seal/upload 前必须再校验 lease ownership。
	// Step 1: cluster 下先做 ownership 校验，防止失租后继续发布文件。
	if task.Epoch > 0 && r.leaseVerifier != nil {
		ok, err := r.leaseVerifier.Verify(ctx, task.ID, task.OwnerWorkerID, task.Epoch)
		if err != nil {
			return tasks.BinlogFile{}, err
		}
		if !ok {
			return tasks.BinlogFile{}, ErrLeaseEpochMismatch
		}
	}

	// Step 2: open 文件改名为 sealed 文件（并防止覆盖已有 sealed 文件）。
	// A later epoch of a source name that already has a sealed segment uses
	// name.sealed.e<epoch> so the earlier path and object key stay put.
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
	}

	info, err := os.Stat(sealedPath)
	if err != nil {
		return tasks.BinlogFile{}, err
	}
	// The sealed bytes are the positions a DBA uses to pick a segment. The
	// dump cursor can be 0, or a point at the resume position, while the file
	// holds the events.
	if spanStart, spanEnd, ok := binlog.EventSpan(sealedPath); ok {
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
	meta = withSealFacts(meta)
	if r.sealedHandler == nil {
		meta.UploadState = "LOCAL_ONLY"
		if r.fileMetaStore != nil {
			if err := r.fileMetaStore.UpsertBinlogFile(ctx, meta); err != nil {
				err = tasks.NewMetadataStoreError("upsert binlog file", err)
				return tasks.BinlogFile{}, err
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
			err = tasks.NewMetadataStoreError("upsert binlog file", err)
			return tasks.BinlogFile{}, err
		}
	}
	return meta, nil
}

// uploadSealed runs the post-seal put on a child context bounded by uploadTimeout.
// The deadline is the retry path's upload timeout. A timeout leaves the
// UPLOAD_FAILED row in place and does not stop the dump.
func (r *MySQLRunner) uploadSealed(ctx context.Context, file tasks.BinlogFile) error {
	if r == nil || r.sealedHandler == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if id, ok := tasks.FenceIdentityFrom(ctx); ok && r.writeFence != nil && !r.writeFence.Fresh(id.TaskID, id.Epoch) {
		log.Printf("fence: refused upload task=%s owner=%s epoch=%d file=%s", id.TaskID, id.Owner, id.Epoch, file.FileName)
		return fmt.Errorf("%w: %w: upload", ErrLeaseEpochMismatch, tasks.ErrWriteFenced)
	}
	if handled, qerr := r.tryEnqueueUpload(ctx, file); handled {
		return qerr
	}
	uploadCtx, cancel := r.boundedUpload(ctx)
	defer cancel()
	err := r.sealedHandler(uploadCtx, file)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if uploadCtx.Err() != nil {
		return nil
	}
	return err
}

func (r *MySQLRunner) boundedUpload(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if r == nil || r.uploadTimeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, r.uploadTimeout)
}

// readableSegmentInDir is the catalog file when it is a segment in dir and this
// process can stat it. An object-only path, or a name ClassifySegment rejects, is empty.
func readableSegmentInDir(dir string, row tasks.BinlogFile) string {
	dir = filepath.Clean(strings.TrimSpace(dir))
	path := strings.TrimSpace(row.FilePath)
	if dir == "" || dir == "." || path == "" || filepath.Clean(filepath.Dir(path)) != dir {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	base := filepath.Base(path)
	if !binlog.SealedName(base) && !binlog.OpenName(base) {
		return ""
	}
	return path
}

// repairHistoricalEndPos fills a stored end_pos of 0 from the local file when
// this worker can read a complete event. An object-only row is left as stored.
// The object itself is not uploaded again: only the catalog positions change.
func (r *MySQLRunner) repairHistoricalEndPos(ctx context.Context, taskID, dir string) error {
	if r == nil || r.fileMetaStore == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	return r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if row.EndPos != 0 {
				continue
			}
			path := readableSegmentInDir(dir, row)
			if path == "" {
				continue
			}
			start, end, ok := binlog.SegmentPositions(path)
			if !ok || end == 0 {
				continue
			}
			next := row
			next.StartPos = tasks.FilePos(start)
			next.EndPos = tasks.FilePos(end)
			if err := r.fileMetaStore.UpsertBinlogFile(ctx, next); err != nil {
				err = tasks.NewMetadataStoreError("upsert binlog file", err)
				return err
			}
		}
		return nil
	})
}

// enrollSealedUploads records a sealed file the retry set does not yet name.
// That is a crash after rename, before the upload-state write, or a sealed
// LOCAL_ONLY row left while an uploader is configured. No uploader means this
// is not called, so LOCAL_ONLY stays unuploaded.
func (r *MySQLRunner) enrollSealedUploads(ctx context.Context, task tasks.Task, sourceServerUUID string) error {
	if r == nil || r.sealedHandler == nil || r.fileMetaStore == nil {
		return nil
	}
	if strings.TrimSpace(task.ClusterKey) == "" || strings.TrimSpace(sourceServerUUID) == "" {
		return nil
	}
	dirs := map[string]struct{}{}
	if dir := filepath.Join(r.dataDir, task.ID); strings.TrimSpace(r.dataDir) != "" && task.ID != "" {
		dirs[dir] = struct{}{}
	}
	var openRows []tasks.BinlogFile
	if err := r.forEachCatalogPage(ctx, task.ID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if path := strings.TrimSpace(row.FilePath); path != "" && path != "." {
				dirs[filepath.Dir(path)] = struct{}{}
			}
			if isOpenCatalogRow(row) {
				openRows = append(openRows, row)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// The chain sits next to the segments. Takeover keeps that directory, which
	// is not always data_dir/task_id. A VIP move must not re-key those files.
	chain := loadSourceChain(filepath.Join(r.dataDir, task.ID))
	if len(chain) == 0 {
		for dir := range dirs {
			if chain = loadSourceChain(dir); len(chain) > 0 {
				break
			}
		}
	}
	if len(chain) > 0 {
		sourceServerUUID = chain[len(chain)-1]
	}
	type localSealed struct {
		dir   string
		name  string
		entry os.DirEntry
	}
	var locals []localSealed
	need := map[string]struct{}{}
	for dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			named, ok := binlog.ClassifySegment(entry.Name())
			if !ok || named.Open {
				continue
			}
			locals = append(locals, localSealed{dir: dir, name: entry.Name(), entry: entry})
			need[entry.Name()] = struct{}{}
		}
	}
	byName := map[string]tasks.BinlogFile{}
	if err := r.forEachCatalogPage(ctx, task.ID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			name := catalogSegmentName(row)
			if _, ok := need[name]; ok {
				byName[name] = row
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, local := range locals {
		dir := local.dir
		entry := local.entry
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || named.Open {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		row, exists := byName[entry.Name()]
		if !exists {
			row, exists = missingOpenRow(openRows, named)
		}
		if exists && isUploadedRow(row) {
			continue
		}
		if exists && sealedRetryReady(row, path) {
			continue
		}
		if exists && isOpenCatalogRow(row) && sameRegularFile(row.FilePath, path) {
			continue
		}
		if !exists && task.Epoch <= 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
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
			UploadError: sealedUploadPending,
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
		next = withSealFacts(next)
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, next); err != nil {
			err = tasks.NewMetadataStoreError("upsert binlog file", err)
			return err
		}
		byName[entry.Name()] = next
		log.Printf("sealed upload pending task=%s file=%s", task.ID, named.Source)
	}
	return nil
}

// missingOpenRow is the OPEN catalog row whose file was renamed to this sealed
// name before the sealed state was written. A later open epoch that is still
// on disk is not that row.
func missingOpenRow(files []tasks.BinlogFile, named binlog.SegmentName) (tasks.BinlogFile, bool) {
	if named.Open {
		return tasks.BinlogFile{}, false
	}
	for _, row := range files {
		if row.FileName != named.Source || !isOpenCatalogRow(row) {
			continue
		}
		if named.Epoch >= 0 && row.Epoch != named.Epoch {
			continue
		}
		path := strings.TrimSpace(row.FilePath)
		if path == "" {
			continue
		}
		if named.Epoch < 0 {
			got, classOK := binlog.ClassifySegment(filepath.Base(path))
			if !classOK || !got.Open || got.Source != named.Source || got.Epoch != row.Epoch {
				continue
			}
		}
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() {
			continue
		}
		return row, true
	}
	return tasks.BinlogFile{}, false
}

func sealedRetryReady(row tasks.BinlogFile, path string) bool {
	if !strings.EqualFold(strings.TrimSpace(row.UploadState), "UPLOAD_FAILED") {
		return false
	}
	if strings.TrimSpace(row.ObjectKey) == "" || row.SealedAt.IsZero() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(row.State), "SEALED") {
		return false
	}
	return sameRegularFile(row.FilePath, path)
}

func sameRegularFile(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) != filepath.Clean(b) {
		return false
	}
	info, err := os.Stat(b)
	return err == nil && info.Mode().IsRegular()
}

// checkpointPastSealedRotate moves a checkpoint that still names a sealed
// rotate onto the next file. Resuming on the sealed name would open a new
// segment beside it and stop on "sealed file already exists".
func (r *MySQLRunner) checkpointPastSealedRotate(ctx context.Context, taskID string, cp binlog.Checkpoint) (binlog.Checkpoint, bool) {
	if cp.File == "" || cp.Pos == 0 {
		return cp, false
	}
	path := r.sealedFilePath(ctx, taskID, cp.File)
	if path == "" {
		return cp, false
	}
	nextName, nextPos, endPos, ok := binlog.LastRotateTarget(path)
	if !ok || endPos == 0 || endPos != cp.Pos || nextName == "" || nextName == cp.File {
		return cp, false
	}
	out := cp
	out.File = nextName
	out.Pos = nextPos
	return out, true
}

func (r *MySQLRunner) sealedFilePath(ctx context.Context, taskID, name string) string {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return ""
	}
	if strings.TrimSpace(r.dataDir) != "" && taskID != "" {
		direct := filepath.Join(r.dataDir, taskID, name)
		if info, err := os.Stat(direct); err == nil && info.Mode().IsRegular() {
			return direct
		}
	}
	var found string
	if err := r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if row.FileName != name {
				continue
			}
			path := strings.TrimSpace(row.FilePath)
			if filepath.Base(path) == name {
				if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() {
					found = path
					return errCatalogDone
				}
			}
			if path != "" {
				sibling := filepath.Join(filepath.Dir(path), name)
				if info, statErr := os.Stat(sibling); statErr == nil && info.Mode().IsRegular() {
					found = sibling
					return errCatalogDone
				}
			}
		}
		return nil
	}); err != nil {
		return ""
	}
	return found
}

// maxDumpReconnectAttempts is how many times this process reopens a dump
// that is already running before GetEvent's error reaches the scheduler.
// Each failed try waits dumpReconnectDelay. A blip inside this window stays
// RUNNING. The library retry is disabled: in raw mode it would dump the
// GTID set from the original StartSyncGTID, not the set flushed since.
const maxDumpReconnectAttempts = 5

// dumpReconnectDelay is the pause before the next dump is opened.
// Tests set it to 0.
var dumpReconnectDelay = time.Second

func waitDumpReconnect(ctx context.Context) error {
	if dumpReconnectDelay <= 0 {
		return nil
	}
	timer := time.NewTimer(dumpReconnectDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// dumpHeartbeatPeriod is sent as @master_heartbeat_period in nanoseconds.
// The source writes a heartbeat when the dump is idle. A clean close, where
// FIN or RST reaches the source, is noticed on about the next heartbeat.
// A half-open path does not block that small write, so net_write_timeout
// does not abort the thread. The source then waits on its own TCP
// retransmission limit (Linux tcp_retries2, about 15 minutes by default).
// This process cannot shorten that wait while the path stays blackholed.
const dumpHeartbeatPeriod = 15 * time.Second

// dumpCloseTimeout bounds syncer.Close; tests shorten it. Our own KILL
// connection is bounded by connectSource.
var dumpCloseTimeout = 5 * time.Second

// dumpReadTimeout bounds a dump read. Three missed heartbeats (ADR 0009:
// 45s) mean the connection is dead, so the read fails and the dump reconnects.
const dumpReadTimeout = 45 * time.Second

// WithDumpTimeouts sets the dump heartbeat period and read timeout (tests
// scale them down; production keeps 15s and 45s).
func WithDumpTimeouts(heartbeat, readTimeout time.Duration) RunnerOption {
	return func(r *MySQLRunner) { r.heartbeat, r.readTimeout = heartbeat, readTimeout }
}

func (r *MySQLRunner) heartbeatPeriod() time.Duration {
	if r.heartbeat > 0 {
		return r.heartbeat
	}
	return dumpHeartbeatPeriod
}

func (r *MySQLRunner) dumpReadTimeout() time.Duration {
	if r.readTimeout > 0 {
		return r.readTimeout
	}
	return dumpReadTimeout
}

// stallSlack is dumpStallSlack, at most a third of the read timeout.
func (r *MySQLRunner) stallSlack() time.Duration {
	return min(dumpStallSlack, r.dumpReadTimeout()/3)
}

// buildSyncerConfig 基于任务配置构造 go-mysql syncer 参数。
func buildSyncerConfig(task tasks.Task) replication.BinlogSyncerConfig {
	// 常见误解：
	// 不配置 server_id 并不等于 0 透传；这里会生成稳定默认值，避免与其他复制客户端冲突。
	flavor := task.Source.Flavor
	if flavor == "" {
		flavor = "mysql"
	}

	serverID := task.Source.ServerID
	if serverID == 0 {
		serverID = defaultServerID(task.ID)
	}

	cfg := replication.BinlogSyncerConfig{
		ServerID:             serverID,
		Flavor:               flavor,
		Host:                 task.Source.Host,
		Port:                 task.Source.Port,
		User:                 task.Source.User,
		Password:             task.Source.Password,
		RawModeEnabled:       true,
		SemiSyncEnabled:      task.Source.SemiSync,
		DisableRetrySync:     true,
		MaxReconnectAttempts: maxDumpReconnectAttempts,
		HeartbeatPeriod:      dumpHeartbeatPeriod,
		ReadTimeout:          dumpReadTimeout,
	}
	// MariaDB 11.4+ sends LogPos=0 on row events (#359). We ask for
	// ANNOTATE_ROWS so the stream has no position holes and fill those
	// positions ourselves in handleEvent (filledEndPos). go-mysql's
	// FillZeroLogPos is not used: it also fills the mid-file format
	// description (log_pos=0, not ARTIFICIAL) with start+252, which moved
	// the stored cursor past the next event (STREAM_REGRESSION, #362 QA).
	if isMariaDBFlavor(flavor) {
		cfg.DumpCommandFlag |= replication.BINLOG_SEND_ANNOTATE_ROWS_EVENT
	}
	return cfg
}

func carryUpload(meta tasks.BinlogFile, carried *tasks.BinlogFile) tasks.BinlogFile {
	if carried == nil || carried.FileName != meta.FileName {
		return meta
	}
	if !strings.EqualFold(strings.TrimSpace(carried.UploadState), "UPLOADED") || strings.TrimSpace(carried.ObjectKey) == "" {
		return meta
	}
	meta.ObjectKey = carried.ObjectKey
	meta.UploadState = carried.UploadState
	return meta
}

func segmentNotOnWorker(label string) error {
	return tasks.NewPermanentError(tasks.CodeSegmentNotOnWorker, label+" is not on this worker. The lease moved; the segment directory did not. Make that file readable on this worker, then start the task.")
}

func (r *MySQLRunner) listCatalog(ctx context.Context, taskID string) ([]tasks.BinlogFile, error) {
	if r.fileMetaStore == nil {
		return nil, nil
	}
	lister, ok := r.fileMetaStore.(interface {
		ListBinlogFiles(context.Context, string, int) ([]tasks.BinlogFile, error)
	})
	if !ok {
		return nil, nil
	}
	return lister.ListBinlogFiles(ctx, taskID, retentionCatalogLimit)
}

// errCatalogDone stops a paged catalog walk after the caller has what it needs.
var errCatalogDone = errors.New("catalog page done")

// forEachCatalogPage visits one task's binlog_files without holding the whole
// catalog. A store that can page is read catalogPageSize rows at a time, in
// (file_name, epoch) order. A store that cannot page is still read in one
// ListBinlogFiles call so tests keep working.
func (r *MySQLRunner) forEachCatalogPage(ctx context.Context, taskID string, fn func([]tasks.BinlogFile) error) error {
	if r == nil || r.fileMetaStore == nil || fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if pager, ok := r.fileMetaStore.(interface {
		ListBinlogFilesPage(context.Context, string, string, int64, bool, int) ([]tasks.BinlogFile, error)
	}); ok {
		first := true
		var afterName string
		var afterEpoch int64
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := pager.ListBinlogFilesPage(ctx, taskID, afterName, afterEpoch, first, catalogPageSize)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				return nil
			}
			if err := fn(page); err != nil {
				if errors.Is(err, errCatalogDone) {
					return nil
				}
				return err
			}
			last := page[len(page)-1]
			if !first && last.FileName == afterName && last.Epoch == afterEpoch {
				return fmt.Errorf("binlog catalog page did not advance")
			}
			if len(page) < catalogPageSize {
				return nil
			}
			first = false
			afterName = last.FileName
			afterEpoch = last.Epoch
		}
	}
	files, err := r.listCatalog(ctx, taskID)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	if err := fn(files); err != nil && !errors.Is(err, errCatalogDone) {
		return err
	}
	return nil
}

// coveredByUploadedEpoch reports that a verified UPLOADED row of another epoch
// already contains the position this open segment would seal at, and the local
// file has no complete event past that position. The open file is the takeover
// copy (or an empty file opened beside a local sealed copy). Sealing it would
// upload those bytes again.
func (r *MySQLRunner) coveredByUploadedEpoch(ctx context.Context, taskID, source string, epoch int64, path string, sealPos uint32) (bool, error) {
	if r == nil || r.fileMetaStore == nil || sealPos == 0 || source == "" {
		return false, nil
	}
	probe := sealPos
	if end, _, _, ok := binlog.DurableCursor(path); ok && end > probe {
		probe = end
	}
	var covered bool
	err := r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if row.FileName != source || row.Epoch == epoch {
				continue
			}
			if !verifiedUploaded(row) || row.EndPos <= row.StartPos {
				continue
			}
			if uint32(row.StartPos) <= probe && uint32(row.EndPos) >= probe {
				covered = true
				return errCatalogDone
			}
		}
		return nil
	})
	return covered, err
}

// releaseCoveredOpen drops the open catalog row and the local copy when a
// store can delete the row. Without a delete, the open file stays so replay
// can still read it; the caller does not upload it.
func (r *MySQLRunner) releaseCoveredOpen(ctx context.Context, taskID, source, path string, epoch int64) error {
	if r != nil && r.fileMetaStore != nil {
		deleter, ok := r.fileMetaStore.(interface {
			DeleteBinlogFile(context.Context, string, string, int64) error
		})
		if !ok {
			return nil
		}
		if err := deleter.DeleteBinlogFile(ctx, taskID, source, epoch); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// RemoveStaleTakeoverTemps deletes .takeover-* files a crashed process left
// in each task directory under this runner's data dir. A temp this process is
// still writing stays. Other names stay. The log line names the task, the
// file, and the size. Retention is not this cleaner.
func (r *MySQLRunner) RemoveStaleTakeoverTemps() error {
	if r == nil || strings.TrimSpace(r.dataDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(r.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == "." || name == ".." {
			continue
		}
		if err := r.removeStaleTakeoverTemps(name, filepath.Join(r.dataDir, name)); err != nil {
			return err
		}
	}
	return nil
}

// removeStaleTakeoverTemps deletes .takeover-* in dir that this process is
// not writing. dir is one task directory. Sibling task directories are not read.
func (r *MySQLRunner) removeStaleTakeoverTemps(taskID, dir string) error {
	r.takeoverMu.Lock()
	defer r.takeoverMu.Unlock()
	return r.removeStaleTakeoverTempsLocked(taskID, dir)
}

func (r *MySQLRunner) removeStaleTakeoverTempsLocked(taskID, dir string) error {
	matches, err := filepath.Glob(filepath.Join(dir, ".takeover-*"))
	if err != nil {
		return err
	}
	for _, path := range matches {
		if _, live := r.takeoverLive[filepath.Clean(path)]; live {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		log.Printf("takeover: removed stale temp %s task=%s size=%d", filepath.Base(path), taskID, info.Size())
	}
	return nil
}

// createTakeoverTemp removes crash leftovers, then creates the temp this
// download will write. The path is tracked before the lock is released so a
// concurrent sweep cannot delete it.
func (r *MySQLRunner) createTakeoverTemp(taskID, dir string) (*os.File, error) {
	r.takeoverMu.Lock()
	defer r.takeoverMu.Unlock()
	if err := r.removeStaleTakeoverTempsLocked(taskID, dir); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".takeover-*")
	if err != nil {
		return nil, err
	}
	if r.takeoverLive == nil {
		r.takeoverLive = map[string]struct{}{}
	}
	r.takeoverLive[filepath.Clean(f.Name())] = struct{}{}
	return f, nil
}

func (r *MySQLRunner) endTakeoverTemp(path string) {
	r.takeoverMu.Lock()
	defer r.takeoverMu.Unlock()
	delete(r.takeoverLive, filepath.Clean(path))
}

// materializeUploaded copies a sealed UPLOADED object into this worker's
// segment directory so takeover can append after its last complete event.
// The body is streamed to a temp file. The open segment name appears only
// after the copy finishes and matches the size reported at open. A short
// read or a write error removes the temp file and does not leave a truncated
// segment that resume would treat as valid. A .takeover-* left by a crashed
// process is removed before this copy starts. The catalog checksum is the
// upload comparison flag, not a content hash, and this copy does not change it.
func (r *MySQLRunner) materializeUploaded(ctx context.Context, task tasks.Task, row tasks.BinlogFile) (string, error) {
	label := strings.TrimSpace(row.FileName)
	if path := strings.TrimSpace(row.FilePath); path != "" {
		label = path
	}
	if r.objectOpener == nil {
		return "", segmentNotOnWorker(label)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dir := filepath.Join(r.dataDir, task.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// kill -9 skips the defer that removes the temp. Drop that leftover
	// before this download, and again under the lock that creates the new one.
	if err := r.removeStaleTakeoverTemps(task.ID, dir); err != nil {
		return "", err
	}
	rc, size, err := r.objectOpener.OpenObject(ctx, row.ObjectKey)
	if err != nil {
		return "", segmentNotOnWorker(label)
	}
	defer rc.Close()
	tmp, err := r.createTakeoverTemp(task.ID, dir)
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(tmpName)
		}
		r.endTakeoverTemp(tmpName)
	}()
	reader := io.Reader(ctxReader{ctx: ctx, r: rc})
	if size > 0 {
		reader = io.LimitReader(reader, size)
	}
	written, err := io.Copy(tmp, reader)
	if err != nil || (size > 0 && written != size) {
		_ = tmp.Close()
		return "", segmentNotOnWorker(label)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	path := filepath.Join(dir, openFileName(row.FileName, task.Epoch))
	if err := os.Rename(tmpName, path); err != nil {
		return "", err
	}
	installed = true
	return dir, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// openBinlogWriter 打开（或创建）本地 open 文件并返回带初始 checkpoint 的 writer。
func (r *MySQLRunner) openBinlogWriter(ctx context.Context, task tasks.Task, fileName string, initialPos uint32, sourceServerUUID string) (*os.File, *binlog.Writer, string, error) {
	return r.openBinlogWriterIn(ctx, filepath.Join(r.dataDir, task.ID), task, fileName, initialPos, sourceServerUUID, nil)
}

func (r *MySQLRunner) openBinlogWriterIn(ctx context.Context, dir string, task tasks.Task, fileName string, initialPos uint32, sourceServerUUID string, carried *tasks.BinlogFile) (*os.File, *binlog.Writer, string, error) {
	if err := r.fenceWrite(task, "open segment"); err != nil {
		return nil, nil, "", err
	}
	// Step 1: 准备目录并清理 stale open / 过期文件。
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, "", err
	}
	if err := r.repairHistoricalEndPos(ctx, task.ID, dir); err != nil {
		return nil, nil, "", err
	}
	// Rename the open segment whose last complete event already ends at
	// initialPos onto this epoch, then append. A magic-only or header-only
	// open file of this source is renamed too. Adopt sets KeepLocalSegments
	// and must still do that rename: a new file would be magic plus the next
	// source event, with no format description and none of the bytes already
	// on disk. Unrelated epochs and sealed files stay. A normal resume also
	// drops other epochs. No matching segment still starts clean.
	if err := r.continueDurableOpenSegment(task.ID, dir, fileName, task.Epoch, initialPos); err != nil {
		return nil, nil, "", err
	}
	if !task.KeepLocalSegments {
		if err := cleanupStaleOpenFiles(dir, task.Epoch); err != nil {
			return nil, nil, "", err
		}
	}
	localFileName := openFileName(fileName, task.Epoch)
	if err := r.cleanupTaskBinlogs(ctx, task, dir, localFileName, sourceServerUUID, time.Now()); err != nil {
		return nil, nil, "", err
	}

	// Step 2: 打开当前 open 文件，空文件时写入 binlog magic header。
	path := filepath.Join(dir, localFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, "", r.missingOpenHandoff(ctx, task, path, err)
	}

	info, err := f.Stat()
	if err != nil {
		if closeErr := f.Close(); closeErr != nil {
			log.Printf("close binlog file after stat failure path=%s err=%v", path, closeErr)
		}
		return nil, nil, "", r.missingOpenHandoff(ctx, task, path, err)
	}
	if info.Size() == 0 {
		if _, err := f.Write(binlogMagic); err != nil {
			if closeErr := f.Close(); closeErr != nil {
				log.Printf("close binlog file after write failure path=%s err=%v", path, closeErr)
			}
			return nil, nil, "", err
		}
		if err := f.Sync(); err != nil {
			if closeErr := f.Close(); closeErr != nil {
				log.Printf("close binlog file after sync failure path=%s err=%v", path, closeErr)
			}
			return nil, nil, "", err
		}
	}

	// Step 3: 持久化当前 open segment，供运行中 /files 查询。
	info, err = f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, "", r.missingOpenHandoff(ctx, task, path, err)
	}
	if r.fileMetaStore != nil {
		if err := r.retireOtherOpenRows(ctx, task.ID, fileName, catalogEpoch(path, task.Epoch)); err != nil {
			_ = f.Close()
			return nil, nil, "", err
		}
		createdAt := time.Now()
		if err := r.fileMetaStore.UpsertBinlogFile(ctx, carryUpload(tasks.BinlogFile{
			TaskID:      task.ID,
			FileName:    fileName,
			FilePath:    path,
			Epoch:       catalogEpoch(path, task.Epoch),
			State:       "OPEN",
			SizeBytes:   info.Size(),
			StartPos:    tasks.FilePos(initialPos),
			EndPos:      tasks.FilePos(initialPos),
			CreatedAt:   createdAt,
			UploadState: "LOCAL_ONLY",
		}, carried)); err != nil {
			err = tasks.NewMetadataStoreError("upsert binlog file", err)
			_ = f.Close()
			return nil, nil, "", err
		}
		// An older catalog row can still say OPEN for a segment this process
		// just removed, or for a path that is already gone. Retention does not
		// delete OPEN rows, so drop the ones in this directory that have no file.
		if err := r.retireMissingLocalOpenRows(ctx, task.ID, dir); err != nil {
			_ = f.Close()
			return nil, nil, "", err
		}
	}

	// Step 4: 返回带初始 checkpoint 的 writer。
	writer := binlog.NewWriter(f, binlog.Checkpoint{
		File: fileName,
		Pos:  initialPos,
	})
	return f, writer, path, nil
}

// promoteEpochZeroOpen moves a bare OPEN file written at epoch 0 onto this
// epoch (takeOverOpenFile). A sealed file with the same source name is left
// where it is.
func (r *MySQLRunner) promoteEpochZeroOpen(taskID, dir, fileName string, epoch int64, pos uint32, files []tasks.BinlogFile) error {
	if epoch <= 0 || fileName == "" || pos == 0 || dir == "" {
		return nil
	}
	plain := filepath.Join(dir, fileName)
	if !plainOpenRow(files, plain) {
		return nil
	}
	endPos, end, _, ok := binlog.DurableCursor(plain)
	if !ok || endPos != pos {
		return nil
	}
	target := filepath.Join(dir, openFileName(fileName, epoch))
	if plain == target {
		return nil
	}
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return r.takeOverOpenFile(taskID, plain, target, end)
}

func plainOpenRow(files []tasks.BinlogFile, plain string) bool {
	clean := filepath.Clean(plain)
	for _, row := range files {
		if !strings.EqualFold(strings.TrimSpace(row.State), "OPEN") {
			continue
		}
		path := strings.TrimSpace(row.FilePath)
		named, classOK := binlog.ClassifySegment(filepath.Base(path))
		if path == "" || !classOK || named.Open || named.Epoch >= 0 {
			continue
		}
		if filepath.Clean(path) == clean {
			return true
		}
	}
	return false
}

// continueDurableOpenSegment moves the open segment that already ends at
// initialPos onto this epoch so the next append keeps those bytes.
// A magic-only or header-only open file of this source is moved the same
// way: it has no resume event, and the saved checkpoint is the position.
// A different position is left for cleanup (a new worker rebuilds from pos 4).
// A file of another epoch is moved by takeOverOpenFile, never renamed.
func (r *MySQLRunner) continueDurableOpenSegment(taskID, dir, fileName string, epoch int64, initialPos uint32) error {
	if fileName == "" || initialPos == 0 {
		return nil
	}
	currentPath := filepath.Join(dir, openFileName(fileName, epoch))
	if info, err := os.Stat(currentPath); err == nil && info.Size() > 0 {
		endPos, end, _, ok := binlog.DurableCursor(currentPath)
		if ok && endPos == initialPos && end < info.Size() {
			return os.Truncate(currentPath, end)
		}
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	prev, ok := openSegmentEndingAt(dir, fileName, initialPos)
	if ok && prev.path != currentPath {
		return r.takeOverOpenFile(taskID, prev.path, currentPath, prev.end)
	}
	if ok {
		return nil
	}
	return r.adoptOpenPreamble(taskID, dir, fileName, currentPath)
}

// adoptOpenPreamble moves the highest .open.eN of fileName that has no
// complete event onto currentPath (takeOverOpenFile). A durable segment at
// another position is left for cleanup.
func (r *MySQLRunner) adoptOpenPreamble(taskID, dir, fileName, currentPath string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	bestEpoch := int64(-1)
	best := ""
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || !named.Open || named.Source != fileName {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if _, _, _, durable := binlog.DurableCursor(path); durable {
			return nil
		}
		if !binlog.PreambleOnly(path) {
			continue
		}
		if named.Epoch >= bestEpoch {
			bestEpoch = named.Epoch
			best = path
		}
	}
	if best == "" || best == currentPath {
		return nil
	}
	info, err := os.Stat(best)
	if err != nil {
		return err
	}
	return r.takeOverOpenFile(taskID, best, currentPath, info.Size())
}

// takeOverOpenFile gives this epoch its own copy of the first size bytes of
// an open segment that an earlier epoch wrote, then removes that file.
// A rename kept the inode. A frozen earlier owner (SIGSTOP, a long GC or VM
// pause) still held the file open, and when it woke it appended its next
// buffered event to the segment this epoch had continued, or, once this
// epoch had sealed it, to the sealed file (#415). After the copy, a write
// through the old handle lands in a file no name points to. Bytes past size
// (an unfinished tail, or anything the old owner writes during the copy)
// are not copied. The copy is a .takeover-* temp that is synced before it
// takes the open name. A crash before the rename leaves that temp for
// RemoveStaleTakeoverTemps; a crash before the remove leaves from for
// cleanupStaleOpenFiles.
func (r *MySQLRunner) takeOverOpenFile(taskID, from, to string, size int64) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dir := filepath.Dir(to)
	tmp, err := r.createTakeoverTemp(taskID, dir)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer r.endTakeoverTemp(tmpName)
	written, err := io.CopyN(tmp, src, size)
	if err == nil && written != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, to)
	}
	if err != nil {
		if rmErr := os.Remove(tmpName); rmErr != nil && !os.IsNotExist(rmErr) {
			return errors.Join(err, rmErr)
		}
		return err
	}
	if err := os.Remove(from); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	if closeErr := d.Close(); syncErr == nil {
		syncErr = closeErr
	}
	return syncErr
}

type localSegment struct {
	source string
	seq    uint64
	epoch  int64
	path   string
	end    int64
}

func openSegmentEndingAt(dir, fileName string, pos uint32) (localSegment, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return localSegment{}, false
	}
	var best localSegment
	found := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || !named.Open || named.Source != fileName {
			continue
		}
		seg := localSegment{source: named.Source, seq: named.Seq, epoch: named.Epoch}
		seg.path = filepath.Join(dir, entry.Name())
		endPos, end, _, ok := binlog.DurableCursor(seg.path)
		if !ok || endPos != pos {
			continue
		}
		seg.end = end
		if !found || seg.epoch > best.epoch {
			best = seg
			found = true
		}
	}
	return best, found
}

// defaultServerID 为未显式配置 server_id 的任务生成稳定默认值。
func defaultServerID(taskID string) uint32 {
	if n, err := strconv.ParseUint(taskID, 10, 32); err == nil {
		return defaultServerIDBase + uint32(n)
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(taskID))
	return defaultServerIDBase + (h.Sum32() % defaultServerIDMod)
}

type mysqlStatusFetcher struct{}

// FetchMasterStatus 读取主库当前 binlog file/pos。
// MySQL 8.4 起 SHOW MASTER STATUS 已删除，语句由 VERSION() 在 binlog_status.go 里选定。
func (f *mysqlStatusFetcher) FetchMasterStatus(ctx context.Context, source tasks.SourceConfig) (MasterStatus, error) {
	conn, err := connectSource(ctx, source)
	if err != nil {
		return MasterStatus{}, classifySourceError(err)
	}
	defer conn.Close()

	endpoint := source.Host + ":" + strconv.FormatUint(uint64(source.Port), 10)
	status, err := sourceBinlogStatus.read(endpoint, connStatusSQL{conn: conn})
	if err != nil {
		return MasterStatus{}, classifySourceError(err)
	}
	return status, nil
}

// FetchServerUUID 读取源库身份（MySQL server_uuid；MariaDB 使用 server_id+gtid_domain_id）。
// server_uuid 为空或 unknown system variable 时，非 mariadb flavor 返回要求改 flavor 的永久错误。
func (f *mysqlStatusFetcher) FetchServerUUID(ctx context.Context, source tasks.SourceConfig) (string, error) {
	conn, err := connectSource(ctx, source)
	if err != nil {
		return "", classifySourceError(err)
	}
	defer conn.Close()

	logBin, err := queryVariable(conn, "log_bin")
	if err != nil {
		return "", classifySourceError(err)
	}
	serverUUID, uuidErr := queryVariable(conn, "server_uuid")
	serverID, _ := queryVariable(conn, "server_id")
	domainID, _ := queryVariable(conn, "gtid_domain_id")
	identity, err := identityFromProbe(source.Flavor, logBin, serverUUID, uuidErr, serverID, domainID)
	if err != nil {
		return "", classifySourceError(err)
	}
	return identity, nil
}

func queryVariable(conn *sqlclient.Conn, name string) (string, error) {
	switch name {
	case "log_bin", "server_uuid", "server_id", "gtid_domain_id":
	default:
		return "", fmt.Errorf("unsupported variable %q", name)
	}
	result, err := conn.Execute("SHOW VARIABLES LIKE '" + name + "'")
	if err != nil {
		return "", err
	}
	if result == nil || result.Resultset == nil || result.Resultset.RowNumber() == 0 {
		return "", nil
	}
	value, err := result.GetString(0, 1)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

// purgedBinlogWithoutGTID is the text a DBA reads when file/pos resume gets
// MySQL 1236 and the checkpoint has no GTID to continue from.
func purgedBinlogWithoutGTID(err error) error {
	const msg = "MySQL 1236: the source purged the binlog this task resumes from, and no GTID is stored"
	if err == nil {
		return errors.New(msg)
	}
	return fmt.Errorf("%s: %w", msg, err)
}

// fileHeaderEvent is an event a dump sends at the top of a binlog file
// before any transaction. A GTID dump that starts in a file the segment
// already holds sends it again, behind the cursor.
func fileHeaderEvent(t replication.EventType) bool {
	switch t {
	case replication.FORMAT_DESCRIPTION_EVENT, replication.PREVIOUS_GTIDS_EVENT,
		replication.MARIADB_GTID_LIST_EVENT, replication.MARIADB_BINLOG_CHECKPOINT_EVENT,
		replication.MARIADB_START_ENCRYPTION_EVENT:
		return true
	default:
		return false
	}
}

// reconcileOpenTail adds the complete transactions already in the task's
// open segment to executed and cuts a trailing unfinished transaction when it
// starts right after a complete one. It returns the combined set. A task
// directory with re-dump damage is left untouched; the storage check refuses
// the start. Every sealed segment's transactions are added too, so a
// checkpoint row that lags the segments does not resume short.
// truncateFile is os.Truncate; tests swap it to inject a failed cut.
var truncateFile = os.Truncate

func (r *MySQLRunner) reconcileOpenTail(task tasks.Task, executed *executedGTID) (string, bool) {
	dir := filepath.Join(r.dataDir, task.ID)
	ledger := binlog.LedgerAt(dir)
	if ledger.IsDamaged() {
		return "", false
	}
	// The checkpoint row can lag the segments: after a source switchover the
	// old source's file is sealed and the tail is the new source's file. The
	// resume set comes from what is durably stored (ADR 0005, #391).
	before := executed.current()
	if sealed := ledger.SealedText(executed.flavor); sealed != "" {
		executed.union(sealed)
	}
	tail, ok := ledger.Tail()
	if !ok {
		after := executed.current()
		if after != before {
			log.Printf("sealed segments reconciled task=%s checkpoint_gtid=%s resume_gtid=%s", task.ID, before, after)
		}
		return after, after != before && after != ""
	}
	var cutErr error
	if tail.Truncate {
		info, err := os.Stat(tail.Path)
		switch {
		case err != nil || tail.CutOffset <= 0 || tail.CutOffset > info.Size():
			tail.Truncate = false
		case func() bool { cutErr = truncateFile(tail.Path, tail.CutOffset); return cutErr != nil }():
			log.Printf("open tail truncate failed task=%s path=%s offset=%d err=%v", task.ID, tail.Path, tail.CutOffset, cutErr)
			r.signalFail(tasks.Finding{TaskID: task.ID, Kind: tasks.FindingOpenTailCutFailed, Subject: tail.File, Severity: tasks.FindingCritical,
				Detail: fmt.Sprintf("could not cut unfinished transaction %s at offset %d of %s: %v; the start continues inside it only if the segment can still be appended, otherwise the task fails", tail.PartialGTID, tail.CutOffset, tail.Path, cutErr)})
			tail.Truncate = false
		default:
			r.signalOK(task.ID, tasks.FindingOpenTailCutFailed, tail.File)
			log.Printf("open tail cut unfinished transaction task=%s path=%s gtid=%s offset=%d resume=%s:%d", task.ID, tail.Path, tail.PartialGTID, tail.CutOffset, tail.File, tail.Pos)
		}
	}
	executed.absorbTail(tail)
	after := executed.current()
	inside := ""
	if !tail.Truncate {
		inside = tail.PartialGTID
	}
	// One line per resume, so an operator can see what the restart resumed from.
	log.Printf("open tail reconciled task=%s file=%s changed=%t checkpoint_gtid=%s resume_gtid=%s continuing_inside=%s", task.ID, tail.File, after != before, before, after, inside)
	return after, after != ""
}

func streamRegression(msg string) error {
	return tasks.NewPermanentError(tasks.CodeStreamRegression, msg)
}

// sameSourceFile reports that next names the same binlog index as current.
func sameSourceFile(current, next string) bool {
	curBase, curSeq, ok := splitBinlogSeq(current)
	nextBase, nextSeq, okNext := splitBinlogSeq(next)
	if !ok || !okNext || curBase != nextBase {
		return false
	}
	return curSeq == nextSeq
}

// sourceFileBehind reports that next is an earlier index of the same binlog
// basename, such as mysql-bin.000002 while the open segment is mysql-bin.000003.
func sourceFileBehind(current, next string) bool {
	curBase, curSeq, ok := splitBinlogSeq(current)
	nextBase, nextSeq, okNext := splitBinlogSeq(next)
	if !ok || !okNext || curBase != nextBase {
		return false
	}
	return nextSeq < curSeq
}

func splitBinlogSeq(name string) (string, uint64, bool) {
	name = strings.TrimSpace(name)
	dot := strings.LastIndex(name, ".")
	if dot <= 0 || dot == len(name)-1 {
		return "", 0, false
	}
	seq, err := strconv.ParseUint(name[dot+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return name[:dot], seq, true
}

// resumePurgedWithoutGTID rewrites a file/pos 1236 that has no stored GTID.
// A stored GTID stays on the fallback path and is not rewritten.
func resumePurgedWithoutGTID(err error, mode tasks.StartMode, gtidFallback string) error {
	if err == nil || mode != tasks.StartModeFilePos || strings.TrimSpace(gtidFallback) != "" || !mysqlError1236(err) {
		return err
	}
	return purgedBinlogWithoutGTID(err)
}

// openDump starts a file/pos dump, or a GTID dump.
// When StartSync itself returns MySQL 1236 and gtidFallback is non-empty, the
// second call is StartSyncGTID on this same syncer and start.Mode becomes GTID
// so at-tip is not taken from the file the source just said is gone.
// go-mysql v1.16 returns (streamer, nil) from StartSync before the server
// answers. That 1236 arrives later from GetEvent; run() closes this syncer
// and opens a new one, because a running syncer rejects StartSyncGTID.
func openDump(syncer binlogSyncer, flavor string, start tasks.StartConfig, gtidFallback string) (binlogStreamer, tasks.StartConfig, error) {
	if flavor == "" {
		flavor = gomysql.MySQLFlavor
	}
	switch start.Mode {
	case tasks.StartModeFilePos:
		streamer, err := syncer.StartSync(gomysql.Position{Name: start.File, Pos: start.Pos})
		if err == nil || !mysqlError1236(err) || strings.TrimSpace(gtidFallback) == "" {
			return streamer, start, err
		}
		set, parseErr := gomysql.ParseGTIDSet(flavor, strings.TrimSpace(gtidFallback))
		if parseErr != nil {
			return nil, start, err
		}
		streamer, err = syncer.StartSyncGTID(set)
		if err != nil {
			return nil, start, err
		}
		start.Mode = tasks.StartModeGTID
		return streamer, start, nil
	case tasks.StartModeGTID:
		set, parseErr := gomysql.ParseGTIDSet(flavor, start.GTIDSet)
		if parseErr != nil {
			return nil, start, parseErr
		}
		streamer, err := syncer.StartSyncGTID(set)
		return streamer, start, err
	default:
		return nil, start, fmt.Errorf("unsupported resolved start mode: %s", start.Mode)
	}
}

// effectiveStartFromCheckpoint 在 checkpoint 可用时覆盖请求起点。
func effectiveStartFromCheckpoint(start tasks.StartConfig, checkpoint binlog.Checkpoint, exists bool) tasks.StartConfig {
	// 常见误解：
	// 一旦 checkpoint 有效，恢复优先级高于请求 start 配置；这是为了保证可恢复性与连续性。
	if !exists {
		return start
	}
	if checkpoint.File == "" || checkpoint.Pos == 0 {
		return start
	}
	return tasks.StartConfig{
		Mode: tasks.StartModeFilePos,
		File: checkpoint.File,
		Pos:  checkpoint.Pos,
	}
}

// objectOpener reads one uploaded object back. S3Uploader implements it.
// Takeover uses it when the checkpoint is already inside a sealed object and
// the local file is gone. Download of one segment stays on the tasks API.
type objectOpener interface {
	OpenObject(ctx context.Context, objectKey string) (io.ReadCloser, int64, error)
}

// objectDeleter removes one uploaded object. S3Uploader implements it.
// A missing object is success so a retry after a partial purge can finish.
type objectDeleter interface {
	DeleteObject(ctx context.Context, objectKey string) error
}

// expiredFileCatalog is the binlog_files lookup retention uses.
// Delete is required. Listing may be the full replay window or a page.
type expiredFileCatalog interface {
	ListBinlogFiles(ctx context.Context, taskID string, limit int) ([]tasks.BinlogFile, error)
	DeleteBinlogFile(ctx context.Context, taskID, fileName string, epoch int64) error
}

// retentionCatalogLimit keeps every catalog row for callers that still
// materialize one task's catalog in one slice (lease takeover). A replay-sized
// limit would drop the oldest uploaded segments. Retention and rotate page
// instead of passing this limit.
const retentionCatalogLimit = int(^uint(0) >> 1)

// catalogPageSize is how many binlog_files rows rotate and retention hold at once.
const catalogPageSize = 200

// objectPurgeFailed is the operator-facing prefix when retention cannot delete
// the bucket object. The task last_error starts with it, and the next file
// open retries because the local segment is still there.
const objectPurgeFailed = "OBJECT_PURGE_FAILED"

// retentionSkippedNotUploaded is the task event written when age retention
// leaves an expired sealed file that has not been uploaded. The message names
// the file and its upload_state. One event per file; later opens do not append
// another for that same file.
const retentionSkippedNotUploaded = "RETENTION_SKIPPED_NOT_UPLOADED"

// retentionRemoved is the task event written when local retention deletes a
// sealed file that has no remote copy, and the catalog row with it. The
// message names the file. One event per removed row.
const retentionRemoved = "RETENTION_REMOVED"

// retentionObjects decides which expired sealed file has a bucket object.
// A local file is deleted only when that object was verified (checksum match).
// A mismatch or an unfinished check keeps the local file. A bucket-only
// UPLOADED row whose local file is already gone is still aged as before.
type retentionObjects struct {
	byName            map[string]tasks.BinlogFile
	walk              func(func([]tasks.BinlogFile) error) error
	deleter           objectDeleter
	standaloneKey     func(fileName string) string
	drop              func(row tasks.BinlogFile) error
	note              func(row tasks.BinlogFile) error
	noteKept          func(name string)
	announce          func(name, uploadState string)
	beforeLocalDelete func() error
	recordLocal       func(name string, row tasks.BinlogFile) error
}

// collect keeps catalog rows whose segment name is in keep, and reports every
// other row to onAbsent. Pages are not accumulated. onAbsent may be nil.
func (o *retentionObjects) collect(keep map[string]struct{}, onAbsent func(string, tasks.BinlogFile) error) error {
	if o == nil || o.walk == nil {
		return nil
	}
	if o.byName == nil {
		o.byName = map[string]tasks.BinlogFile{}
	}
	return o.walk(func(page []tasks.BinlogFile) error {
		for _, row := range page {
			name := catalogSegmentName(row)
			if _, ok := keep[name]; ok {
				o.byName[name] = row
				continue
			}
			if onAbsent == nil {
				continue
			}
			if err := onAbsent(name, row); err != nil {
				return err
			}
		}
		return nil
	})
}

// cleanupExpiredBinlogs 按保留天数清理过期本地文件（跳过当前活跃 open 文件和其它 open 分段）。
func cleanupExpiredBinlogs(dir string, retentionDays int, now time.Time, activeFileName string) error {
	_, err := purgeExpiredBinlogs(context.Background(), dir, retentionDays, retentionDays, now, activeFileName, func() (*retentionObjects, error) {
		return nil, nil
	})
	return err
}

// cleanupTaskBinlogs 在打开本地文件时清理过期分段。
// 只配 retention_days，或本地天数与桶天数相同，行为与 v0.5.28 相同：
// checksum 为 match 的已上传封存分段先删对象和目录行，再删本地文件。
// 配了上传和目录，且桶保留长于本地保留时，介于两者之间且 checksum 为 match 的 UPLOADED 封存文件只删本地，
// 对象和目录行留下。本地文件已经不在时，桶年龄用 sealed_at，没有则用 uploaded_at。
// 对象删除失败时本地文件留下，错误以 OBJECT_PURGE_FAILED 返回，下一次打开文件会再试。
// 配置了上传且有目录时，过期的 UPLOAD_FAILED / LOCAL_ONLY 封存文件和目录行留下，不返回错误。
// 磁盘上 checksum 不是 match 的 UPLOADED 封存文件同样留下，并记成 UPLOAD_FAILED，供已有的补传再校验。
// 没有目录时桶保留不生效，上传仍按本地天数把对象和本地文件一起删。
// 没配上传但有目录时，本任务目录里已经没有本地文件、且没有远端副本的封存行，只有两种情况删掉并记一条 RETENTION_REMOVED：
// 文件是这一轮保留删的，或者行自己的 sealed_at（没有则 created_at）已经过了本地保留天数（上次删了文件、没来得及删行就崩了）。
// 还在保留期内、文件却不在的行留下：它是这个段应该存在的证据，SEGMENT_MISSING 靠它判（ADR 0011 PR-3）。
// file_path 不在本目录的行留下。带 object key 的 UPLOADED 行留下，下载仍从对象读。
func (r *MySQLRunner) cleanupTaskBinlogs(ctx context.Context, task tasks.Task, dir, activeFileName, sourceServerUUID string, now time.Time) error {
	localDays := task.Storage.EffectiveLocalRetentionDays()
	bucketDays := localDays
	if r.objectDeleter != nil && r.fileMetaStore != nil {
		bucketDays = task.Storage.EffectiveBucketRetentionDays()
		if bucketDays < localDays {
			bucketDays = localDays
		}
	}
	var kept []string
	beforeFails := r.retentionRecordFails.Load()
	removed, err := purgeExpiredBinlogs(ctx, dir, localDays, bucketDays, now, activeFileName, func() (*retentionObjects, error) {
		if r.objectDeleter == nil {
			return nil, nil
		}
		objects, err := r.retentionObjects(ctx, task, sourceServerUUID)
		if err != nil || objects == nil {
			return objects, err
		}
		objects.noteKept = func(name string) {
			kept = append(kept, name)
		}
		objects.announce = func(name, uploadState string) {
			r.announceRetentionSkip(ctx, task.ID, name, uploadState)
		}
		objects.beforeLocalDelete = func() error { return r.fenceWrite(task, "retention local delete") }
		objects.recordLocal = func(name string, row tasks.BinlogFile) error {
			return r.recordLocalRetention(ctx, task, name, row)
		}
		return objects, nil
	})
	if err != nil {
		return err
	}
	// No uploader: the local file was the only copy. Drop the catalog row of a
	// file retention removed, so the files list stops offering it. A row whose
	// file is gone while it is still inside local retention stays: nothing here
	// removed it, and the row is what SEGMENT_MISSING is judged from. An
	// UPLOADED object still inside bucket retention is a different path and is
	// left in place above.
	if err := r.dropGoneLocalOnlyRows(ctx, task.ID, dir, removed, localExpireBefore(localDays, now)); err != nil {
		return err
	}
	// Upload without a catalog still deletes the local file. Only the catalog
	// path can tell that the sealed file never reached the bucket.
	if r.objectDeleter != nil && r.fileMetaStore != nil {
		r.setRetentionBlocked(task.ID, kept)
	}
	if r.retentionRecordFails.Load() == beforeFails {
		r.noteRetentionClean(task.ID, time.Now())
	}
	return nil
}

func (r *MySQLRunner) retentionObjects(ctx context.Context, task tasks.Task, sourceServerUUID string) (*retentionObjects, error) {
	objects := &retentionObjects{deleter: r.objectDeleter}
	if r.fileMetaStore == nil {
		objects.standaloneKey = func(name string) string {
			if strings.TrimSpace(task.ClusterKey) == "" || strings.TrimSpace(sourceServerUUID) == "" {
				return ""
			}
			return buildObjectKey(r.uploadPrefix, task.ClusterKey, sourceServerUUID, name)
		}
		return objects, nil
	}
	catalog, ok := r.fileMetaStore.(expiredFileCatalog)
	if !ok {
		return nil, fmt.Errorf("%s: binlog catalog cannot delete retained objects", objectPurgeFailed)
	}
	objects.byName = map[string]tasks.BinlogFile{}
	objects.walk = func(fn func([]tasks.BinlogFile) error) error {
		if err := r.forEachCatalogPage(ctx, task.ID, fn); err != nil {
			return fmt.Errorf("%s: list binlog files: %w", objectPurgeFailed, err)
		}
		return nil
	}
	objects.drop = func(row tasks.BinlogFile) error {
		return catalog.DeleteBinlogFile(ctx, task.ID, row.FileName, row.Epoch)
	}
	objects.note = func(row tasks.BinlogFile) error {
		err := r.fileMetaStore.UpsertBinlogFile(ctx, row)
		if err != nil {
			r.signalFail(tasks.Finding{TaskID: task.ID, Kind: tasks.FindingRetentionRecordFailed, Subject: row.FileName, Severity: tasks.FindingWarning,
				Detail: "retention could not record " + strings.TrimSpace(row.UploadState) + " on the catalog row; the file stays on disk but the upload retry will not re-check it: " + err.Error()})
		} else {
			r.signalOK(task.ID, tasks.FindingRetentionRecordFailed, row.FileName)
		}
		return err
	}
	return objects, nil
}

// purgeExpiredBinlogs removes sealed files older than retention.
// The active open file and every other open segment stay.
// bucketDays equal to localDays is the single cutoff: load runs only after an
// expired sealed file is found, so a quiet directory does not read the catalog.
// bucketDays greater than localDays removes an uploaded local file that is
// still inside the bucket window without deleting the object or the catalog
// row, and also purges catalog rows whose local file is already gone once
// sealed_at (or uploaded_at) is past the bucket window.
// A nil retentionObjects deletes local files only.
// localExpireBefore is the local retention cutoff: a sealed file or row
// older than this is past local_retention_days. 0 or less means 7 days.
func localExpireBefore(localDays int, now time.Time) time.Time {
	if localDays <= 0 {
		localDays = 7
	}
	return now.Add(-time.Duration(localDays) * 24 * time.Hour)
}

// purgeExpiredBinlogs returns the names of the local files it removed.
func purgeExpiredBinlogs(ctx context.Context, dir string, localDays, bucketDays int, now time.Time, activeFileName string, load func() (*retentionObjects, error)) (map[string]struct{}, error) {
	if localDays <= 0 {
		localDays = 7
	}
	if bucketDays <= 0 || bucketDays < localDays {
		bucketDays = localDays
	}
	if bucketDays == localDays {
		return purgeExpiredAt(ctx, dir, localDays, now, activeFileName, load)
	}
	return purgeSplitRetention(ctx, dir, localDays, bucketDays, now, activeFileName, load)
}

func purgeExpiredAt(ctx context.Context, dir string, retentionDays int, now time.Time, activeFileName string, load func() (*retentionObjects, error)) (map[string]struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	expireBefore := localExpireBefore(retentionDays, now)
	removed := map[string]struct{}{}
	var expired []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == activeFileName || !binlog.SealedName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.ModTime().Before(expireBefore) {
			continue
		}
		expired = append(expired, name)
	}
	var objects *retentionObjects
	if len(expired) > 0 && load != nil {
		objects, err = load()
		if err != nil {
			return nil, err
		}
		if objects != nil {
			keep := make(map[string]struct{}, len(expired))
			for _, name := range expired {
				keep[name] = struct{}{}
			}
			if err := objects.collect(keep, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range expired {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		removeLocal := true
		if objects != nil && objects.deleter != nil {
			removeLocal, err = objects.release(ctx, name, false, true)
			if err != nil {
				return nil, err
			}
		}
		if !removeLocal {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
		removed[name] = struct{}{}
	}
	return removed, nil
}

// purgeSplitRetention keeps an uploaded object that is still inside the bucket
// window and deletes only its local file. A file still on disk is aged by
// mtime for both cutoffs. A catalog row with no local file is aged by
// sealed_at, then uploaded_at. A row with neither timestamp stays.
func purgeSplitRetention(ctx context.Context, dir string, localDays, bucketDays int, now time.Time, activeFileName string, load func() (*retentionObjects, error)) (map[string]struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var objects *retentionObjects
	if load != nil {
		objects, err = load()
		if err != nil {
			return nil, err
		}
	}
	expireLocal := localExpireBefore(localDays, now)
	removed := map[string]struct{}{}
	expireBucket := now.Add(-time.Duration(bucketDays) * 24 * time.Hour)
	seen := make(map[string]struct{}, len(entries))
	type agedLocal struct {
		name  string
		mtime time.Time
	}
	var expired []agedLocal
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		seen[name] = struct{}{}
		if name == activeFileName || !binlog.SealedName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		mtime := info.ModTime()
		if !mtime.Before(expireLocal) {
			continue
		}
		expired = append(expired, agedLocal{name: name, mtime: mtime})
	}
	if objects != nil {
		keep := make(map[string]struct{}, len(expired))
		for _, item := range expired {
			keep[item.name] = struct{}{}
		}
		if err := objects.collect(keep, func(name string, row tasks.BinlogFile) error {
			if _, onDisk := seen[name]; onDisk || isOpenCatalogRow(row) || !isUploadedRow(row) {
				return nil
			}
			age := row.SealedAt
			if age.IsZero() {
				age = row.UploadedAt
			}
			if age.IsZero() || !age.Before(expireBucket) {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			objects.byName[name] = row
			_, err := objects.release(ctx, name, false, false)
			delete(objects.byName, name)
			return err
		}); err != nil {
			return nil, err
		}
	}
	for _, item := range expired {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		removeLocal := true
		localOnly := false
		if objects != nil && objects.deleter != nil {
			localOnly = !item.mtime.Before(expireBucket)
			removeLocal, err = objects.release(ctx, item.name, localOnly, true)
			if err != nil {
				return nil, err
			}
		}
		if !removeLocal {
			continue
		}
		if objects != nil && objects.beforeLocalDelete != nil {
			if err := objects.beforeLocalDelete(); err != nil {
				return nil, err
			}
		}
		if err := os.Remove(filepath.Join(dir, item.name)); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		removed[item.name] = struct{}{}
		if localOnly && objects != nil && objects.recordLocal != nil {
			row, ok := objects.byName[item.name]
			if ok {
				if err := objects.recordLocal(item.name, row); err != nil && retentionFenced(err) {
					return nil, err
				}
			}
		}
	}
	return removed, recordGoneLocalRetention(ctx, dir, expireLocal, expireBucket, objects)
}

// release deletes the bucket object for one expired sealed file before the
// local file is removed. localOnly leaves a verified uploaded object and its
// catalog row in place and still removes the local file. onDisk is true when
// that local file is still in the task directory. removeLocal is false when
// the file must stay so the next purge can retry. An open catalog row is not
// deleted. A sealed UPLOAD_FAILED or LOCAL_ONLY catalog row stays too: that
// local file is the only copy, and keeping it is not an error. An on-disk
// UPLOADED row whose checksum is not match stays too, and is recorded as
// UPLOAD_FAILED so the existing upload retry can check or upload it again.
// A bucket-only UPLOADED row is still deleted on the old rule.
func (o *retentionObjects) release(ctx context.Context, name string, localOnly, onDisk bool) (bool, error) {
	if o == nil || o.deleter == nil {
		return true, nil
	}
	row, ok := o.byName[name]
	if ok && isOpenCatalogRow(row) {
		return false, nil
	}
	if ok && onDisk && unverifiedSealedUpload(row) {
		recorded := markUnverifiedUploadFailed(row)
		if o.note != nil {
			if err := o.note(recorded); err != nil {
				log.Printf("retention: record unverified upload %s: %v", name, err)
			} else {
				row = recorded
				o.byName[name] = recorded
			}
		} else {
			row = recorded
			o.byName[name] = recorded
		}
	}
	if ok {
		state, keep := unuploadedSealedState(row)
		if !keep && onDisk && unverifiedSealedUpload(row) {
			keep = true
			state = strings.TrimSpace(row.UploadState)
		}
		if keep {
			if o.noteKept != nil {
				o.noteKept(name)
			}
			if o.announce != nil {
				o.announce(name, state)
			}
			return false, nil
		}
	}
	if localOnly && ok && verifiedUploaded(row) {
		return true, nil
	}
	key := ""
	if ok && isUploadedRow(row) {
		key = strings.TrimSpace(row.ObjectKey)
	} else if !ok && o.standaloneKey != nil {
		key = strings.TrimSpace(o.standaloneKey(name))
	}
	if key == "" {
		return true, nil
	}
	if err := o.deleter.DeleteObject(ctx, key); err != nil {
		if ok && o.note != nil {
			recorded := row
			recorded.UploadError = err.Error()
			if recErr := o.note(recorded); recErr != nil {
				return false, fmt.Errorf("%s: %s: %w (also failed to record purge error: %v)", objectPurgeFailed, name, err, recErr)
			}
		}
		return false, fmt.Errorf("%s: %s: %w", objectPurgeFailed, name, err)
	}
	if ok && o.drop != nil {
		if err := o.drop(row); err != nil {
			return false, fmt.Errorf("%s: %s: remove catalog row: %w", objectPurgeFailed, name, err)
		}
	}
	return true, nil
}

func isOpenCatalogRow(row tasks.BinlogFile) bool {
	return tasks.CatalogRowOpen(row)
}

func isUploadedRow(row tasks.BinlogFile) bool {
	return strings.EqualFold(strings.TrimSpace(row.UploadState), "UPLOADED") && strings.TrimSpace(row.ObjectKey) != ""
}

func verifiedUploaded(row tasks.BinlogFile) bool {
	return isUploadedRow(row) && strings.EqualFold(strings.TrimSpace(row.Checksum), tasks.ChecksumMatch)
}

// unverifiedSealedUpload is an on-disk UPLOADED object that was not compared
// equal to the sealed file. Retention must not delete that local file.
func unverifiedSealedUpload(row tasks.BinlogFile) bool {
	if isOpenCatalogRow(row) || !isUploadedRow(row) {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(row.Checksum), tasks.ChecksumMatch)
}

// markUnverifiedUploadFailed records the row so the existing UPLOAD_FAILED
// retry can upload a mismatch again or check an unfinished checksum again.
func markUnverifiedUploadFailed(row tasks.BinlogFile) tasks.BinlogFile {
	row.UploadState = "UPLOAD_FAILED"
	if strings.EqualFold(strings.TrimSpace(row.Checksum), tasks.ChecksumMismatch) {
		row.UploadError = tasks.ChecksumMismatchError
		return row
	}
	row.Checksum = ""
	if !strings.HasPrefix(strings.TrimSpace(row.UploadError), tasks.ChecksumVerifyPrefix) {
		row.UploadError = tasks.ChecksumVerifyPrefix + "not verified"
	}
	return row
}

// unuploadedSealedState reports the catalog upload_state when this sealed row
// must stay on disk. UPLOADED, including a row with an empty object key, is
// not in this set. Open rows are not in this set.
func unuploadedSealedState(row tasks.BinlogFile) (string, bool) {
	if isOpenCatalogRow(row) {
		return "", false
	}
	state := strings.TrimSpace(row.UploadState)
	switch strings.ToUpper(state) {
	case "UPLOAD_FAILED", "LOCAL_ONLY":
		return state, true
	default:
		return "", false
	}
}

// dropGoneLocalOnlyRows removes sealed catalog rows in dir whose local file
// is already gone and that have no remote copy, but only when local retention
// accounts for the missing file: removed names a file this pass deleted, or
// the row is itself past expireBefore (retention deleted the file and the
// process stopped before the row went, #209). A row still inside local
// retention whose file is gone stays: no policy removed it, and it is the
// evidence the evaluator opens SEGMENT_MISSING from (ADR 0011 PR-3, #462).
// A runner start (Start, restart, epoch bump, takeover) must not erase it.
// Upload is not configured: an UPLOADED object is not this path. Rows
// outside dir stay, so another worker's segment is not deleted from here.
// Open rows stay.
func (r *MySQLRunner) dropGoneLocalOnlyRows(ctx context.Context, taskID, dir string, removed map[string]struct{}, expireBefore time.Time) error {
	if r == nil || r.objectDeleter != nil || r.fileMetaStore == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	catalog, ok := r.fileMetaStore.(expiredFileCatalog)
	if !ok {
		return nil
	}
	dir = filepath.Clean(dir)
	return r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			gone, err := sealedLocalCopyGone(dir, row)
			if err != nil {
				return err
			}
			if !gone {
				continue
			}
			if _, ours := removed[filepath.Base(row.FilePath)]; !ours && !rowPastLocalRetention(row, expireBefore) {
				log.Printf("retention: kept catalog row %s task=%s upload_state=%s: local file is missing inside local retention", catalogSegmentName(row), taskID, strings.TrimSpace(row.UploadState))
				continue
			}
			if err := catalog.DeleteBinlogFile(ctx, taskID, row.FileName, row.Epoch); err != nil {
				return err
			}
			if err := r.announceRetentionRemoved(ctx, taskID, catalogSegmentName(row), row.UploadState); err != nil {
				return err
			}
		}
		return nil
	})
}

// rowPastLocalRetention reports whether a sealed row is older than the local
// retention cutoff by its own timestamps: sealed_at, then created_at. A row
// with neither is not known to be past retention and stays.
func rowPastLocalRetention(row tasks.BinlogFile, expireBefore time.Time) bool {
	age := row.SealedAt
	if age.IsZero() {
		age = row.CreatedAt
	}
	return !age.IsZero() && age.Before(expireBefore)
}

func sealedLocalCopyGone(dir string, row tasks.BinlogFile) (bool, error) {
	if isOpenCatalogRow(row) || isUploadedRow(row) {
		return false, nil
	}
	path := strings.TrimSpace(row.FilePath)
	if path == "" || filepath.Clean(filepath.Dir(path)) != dir {
		return false, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return false, nil
	}
	if os.IsNotExist(err) {
		return true, nil
	}
	return false, err
}

func (r *MySQLRunner) announceRetentionRemoved(ctx context.Context, taskID, name, uploadState string) error {
	if r == nil || taskID == "" || name == "" {
		return nil
	}
	uploadState = strings.TrimSpace(uploadState)
	log.Printf("retention: removed %s task=%s upload_state=%s", name, taskID, uploadState)
	if err := r.appendRetentionRemoved(ctx, taskID, name, uploadState); err != nil {
		if retentionFenced(err) {
			return err
		}
		r.failRetentionRecord(taskID, name, "local retention removed this file but the RETENTION_REMOVED event was not written: "+err.Error())
		return nil
	}
	r.signalOK(taskID, tasks.FindingRetentionRecordFailed, name)
	return nil
}

// recordLocalRetention writes RETENTION_REMOVED and then the 000010 marker
// for a local file deleted while its uploaded object stays (#341). The event
// comes first so a crash retries the audit. ErrWriteFenced is a lease handoff,
// not RETENTION_RECORD_FAILED. A key noted while the marker column was absent
// stays pending: the next pass writes only the marker, not a second event (#437).
func (r *MySQLRunner) recordLocalRetention(ctx context.Context, task tasks.Task, name string, row tasks.BinlogFile) error {
	if err := r.fenceWrite(task, "retention record"); err != nil {
		return err
	}
	key := task.ID + "\x00" + name + "\x00" + strconv.FormatInt(row.Epoch, 10)
	r.retentionMu.Lock()
	_, noted := r.retentionRemovedNoted[key]
	_, pending := r.retentionMarkerPending[key]
	r.retentionMu.Unlock()
	if noted && !pending {
		return nil
	}
	if pending {
		return r.catchUpRetentionMarker(ctx, task.ID, name, key, row)
	}
	if marked, err := r.retentionAlreadyMarked(ctx, task.ID, row); err != nil {
		if errors.Is(err, tasks.ErrRetentionMarkerUnsupported) {
			// Column absent: still write the event. Idempotency is the map below.
		} else if retentionFenced(err) {
			return err
		} else {
			r.failRetentionRecord(task.ID, name, "local retention could not read the retention marker: "+err.Error())
			return err
		}
	} else if marked {
		r.noteRetentionRemoved(key)
		return nil
	}
	uploadState := strings.TrimSpace(row.UploadState)
	log.Printf("retention: removed %s task=%s upload_state=%s", name, task.ID, uploadState)
	if err := r.appendRetentionRemoved(ctx, task.ID, name, uploadState); err != nil {
		if retentionFenced(err) {
			return err
		}
		r.failRetentionRecord(task.ID, name, "local retention removed this file but the RETENTION_REMOVED event was not written: "+err.Error())
		return err
	}
	if err := r.markRetentionRemoved(ctx, task.ID, row); err != nil {
		if errors.Is(err, tasks.ErrRetentionMarkerUnsupported) {
			r.noteRetentionRemoved(key)
			r.noteRetentionMarkerPending(key)
			r.signalOK(task.ID, tasks.FindingRetentionRecordFailed, name)
			return nil
		}
		if retentionFenced(err) {
			return err
		}
		r.failRetentionRecord(task.ID, name, "local retention wrote RETENTION_REMOVED but could not store the retention marker: "+err.Error())
		return err
	}
	r.noteRetentionRemoved(key)
	r.clearRetentionMarkerPending(key)
	r.signalOK(task.ID, tasks.FindingRetentionRecordFailed, name)
	return nil
}

// catchUpRetentionMarker writes the 000010 marker for a key whose event is
// already in the log. The column was absent when that event was written.
// It is still absent: leave the key pending and do not append again.
func (r *MySQLRunner) catchUpRetentionMarker(ctx context.Context, taskID, name, key string, row tasks.BinlogFile) error {
	if marked, err := r.retentionAlreadyMarked(ctx, taskID, row); err != nil {
		if errors.Is(err, tasks.ErrRetentionMarkerUnsupported) {
			return nil
		}
		if retentionFenced(err) {
			return err
		}
		r.failRetentionRecord(taskID, name, "local retention could not read the retention marker: "+err.Error())
		return err
	} else if marked {
		r.clearRetentionMarkerPending(key)
		return nil
	}
	if err := r.markRetentionRemoved(ctx, taskID, row); err != nil {
		if errors.Is(err, tasks.ErrRetentionMarkerUnsupported) {
			return nil
		}
		if retentionFenced(err) {
			return err
		}
		r.failRetentionRecord(taskID, name, "local retention wrote RETENTION_REMOVED but could not store the retention marker: "+err.Error())
		return err
	}
	r.clearRetentionMarkerPending(key)
	r.signalOK(taskID, tasks.FindingRetentionRecordFailed, name)
	return nil
}

func (r *MySQLRunner) appendRetentionRemoved(ctx context.Context, taskID, name, uploadState string) error {
	writer, ok := r.fileMetaStore.(interface {
		AppendEvent(context.Context, tasks.TaskEvent) error
	})
	if !ok {
		return nil
	}
	return writer.AppendEvent(ctx, tasks.TaskEvent{
		TaskID:  taskID,
		Type:    retentionRemoved,
		Message: name + " removed by local retention",
		Detail:  uploadState,
		Time:    time.Now(),
	})
}

type retentionMarkerStore interface {
	RetentionMarked(ctx context.Context, taskID, fileName string, epoch int64) (bool, error)
	MarkRetentionRemoved(ctx context.Context, taskID, fileName string, epoch int64, at time.Time) error
}

func (r *MySQLRunner) retentionAlreadyMarked(ctx context.Context, taskID string, row tasks.BinlogFile) (bool, error) {
	if row.RetentionRemovedAt != nil {
		return true, nil
	}
	marker, ok := r.fileMetaStore.(retentionMarkerStore)
	if !ok {
		return false, nil
	}
	return marker.RetentionMarked(ctx, taskID, row.FileName, row.Epoch)
}

func (r *MySQLRunner) markRetentionRemoved(ctx context.Context, taskID string, row tasks.BinlogFile) error {
	marker, ok := r.fileMetaStore.(retentionMarkerStore)
	if !ok {
		return nil
	}
	return marker.MarkRetentionRemoved(ctx, taskID, row.FileName, row.Epoch, time.Now().UTC())
}

func (r *MySQLRunner) noteRetentionRemoved(key string) {
	r.retentionMu.Lock()
	if r.retentionRemovedNoted == nil {
		r.retentionRemovedNoted = map[string]struct{}{}
	}
	r.retentionRemovedNoted[key] = struct{}{}
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) noteRetentionMarkerPending(key string) {
	r.retentionMu.Lock()
	if r.retentionMarkerPending == nil {
		r.retentionMarkerPending = map[string]struct{}{}
	}
	r.retentionMarkerPending[key] = struct{}{}
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) clearRetentionMarkerPending(key string) {
	r.retentionMu.Lock()
	delete(r.retentionMarkerPending, key)
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) noteRetentionClean(taskID string, at time.Time) {
	if r == nil || taskID == "" || at.IsZero() {
		return
	}
	r.retentionMu.Lock()
	if r.retentionCleanAt == nil {
		r.retentionCleanAt = map[string]time.Time{}
	}
	r.retentionCleanAt[taskID] = at
	r.retentionMu.Unlock()
}

// RetentionCleanAt is the last retention pass that finished without a
// retention-record failure. The zero time means there has not been one.
func (r *MySQLRunner) RetentionCleanAt(taskID string) time.Time {
	if r == nil {
		return time.Time{}
	}
	r.retentionMu.Lock()
	defer r.retentionMu.Unlock()
	return r.retentionCleanAt[taskID]
}

func (r *MySQLRunner) failRetentionRecord(taskID, name, detail string) {
	if r == nil {
		return
	}
	r.retentionRecordFails.Add(1)
	r.signalFail(tasks.Finding{TaskID: taskID, Kind: tasks.FindingRetentionRecordFailed, Subject: name, Severity: tasks.FindingWarning, Detail: detail})
}

func retentionFenced(err error) bool {
	return errors.Is(err, tasks.ErrWriteFenced) || errors.Is(err, ErrLeaseEpochMismatch)
}

func recordGoneLocalRetention(ctx context.Context, dir string, expireLocal, expireBucket time.Time, objects *retentionObjects) error {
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
			if age.IsZero() || !age.Before(expireLocal) || age.Before(expireBucket) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := objects.recordLocal(catalogSegmentName(row), row); err != nil && retentionFenced(err) {
				return err
			}
		}
		return nil
	})
}

func (r *MySQLRunner) announceRetentionSkip(ctx context.Context, taskID, name, uploadState string) {
	if r == nil || taskID == "" || name == "" {
		return
	}
	key := taskID + "\x00" + name
	r.retentionMu.Lock()
	if _, ok := r.retentionSkipNoted[key]; ok {
		r.retentionMu.Unlock()
		return
	}
	r.retentionMu.Unlock()

	writer, ok := r.fileMetaStore.(interface {
		AppendEvent(context.Context, tasks.TaskEvent) error
	})
	if !ok {
		return
	}
	if err := writer.AppendEvent(ctx, tasks.TaskEvent{
		TaskID:  taskID,
		Type:    retentionSkippedNotUploaded,
		Message: name + " upload_state=" + uploadState,
		Detail:  uploadState,
		Time:    time.Now(),
	}); err != nil {
		return
	}
	r.retentionMu.Lock()
	if r.retentionSkipNoted == nil {
		r.retentionSkipNoted = map[string]struct{}{}
	}
	r.retentionSkipNoted[key] = struct{}{}
	r.retentionMu.Unlock()
}

func (r *MySQLRunner) setRetentionBlocked(taskID string, names []string) {
	if r == nil || taskID == "" {
		return
	}
	r.retentionMu.Lock()
	defer r.retentionMu.Unlock()
	if r.retentionBlocked == nil {
		r.retentionBlocked = map[string]int{}
	}
	r.retentionBlocked[taskID] = len(names)
}

// RetentionBlockedFiles is the current count of expired sealed files this
// process is keeping because they are not uploaded. The count drops when a
// later retention pass purges them. A process that has not run that pass
// reports no entry for the task.
func (r *MySQLRunner) RetentionBlockedFiles() map[string]int {
	if r == nil {
		return map[string]int{}
	}
	r.retentionMu.Lock()
	defer r.retentionMu.Unlock()
	out := make(map[string]int, len(r.retentionBlocked))
	for id, n := range r.retentionBlocked {
		out[id] = n
	}
	return out
}

// cleanupStaleOpenFiles 清理旧 epoch 遗留的 .open.e* 文件。
func cleanupStaleOpenFiles(dir string, currentEpoch int64) error {
	if currentEpoch <= 0 {
		return nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || !named.Open || named.Epoch == currentEpoch {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// buildObjectKey 生成上传对象路径（prefix/cluster_key/server_uuid/file_name）。
func buildObjectKey(prefix, clusterKey, sourceServerUUID, fileName string) string {
	return tasks.ObjectKey(prefix, clusterKey, sourceServerUUID, fileName)
}

// openFileName 为 open 状态文件添加 epoch 后缀。
func openFileName(sourceFile string, epoch int64) string {
	if epoch <= 0 {
		return sourceFile
	}
	return fmt.Sprintf("%s.open.e%d", sourceFile, epoch)
}

// catalogEpoch is the binlog_files.epoch for this path. A plain name sealed
// while the task epoch is positive keeps that epoch so it does not replace an
// older epoch-0 row. A .open.eN or .sealed.eN name uses N.
func catalogEpoch(path string, taskEpoch int64) int64 {
	named, ok := binlog.ClassifySegment(filepath.Base(path))
	if ok && named.Epoch >= 0 {
		return named.Epoch
	}
	if taskEpoch > 0 {
		return taskEpoch
	}
	return 0
}

// catalogSegmentName is the retention and enroll key. It is the on-disk
// basename, so a sealed epoch and a later open epoch of the same source name
// stay distinct. A row with no path falls back to file name plus epoch.
func catalogSegmentName(file tasks.BinlogFile) string {
	base := filepath.Base(strings.TrimSpace(file.FilePath))
	switch base {
	case "", ".", "..":
		if file.Epoch != 0 {
			return fmt.Sprintf("%s#%d", file.FileName, file.Epoch)
		}
		return file.FileName
	default:
		return base
	}
}

// sealTarget picks the sealed basename. The first seal of a source name keeps
// the plain name, which is the object key older releases already uploaded.
// A later epoch uses name.sealed.e<epoch> when that plain file is present or
// any other catalog row for the source name already exists.
func (r *MySQLRunner) sealTarget(ctx context.Context, task tasks.Task, dir, sourceFile string) (string, error) {
	plain := filepath.Join(dir, sourceFile)
	if task.Epoch <= 0 {
		return plain, nil
	}
	info, err := os.Stat(plain)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	distinct := err == nil && info.Mode().IsRegular()
	if !distinct {
		if err := r.forEachCatalogPage(ctx, task.ID, func(page []tasks.BinlogFile) error {
			for _, row := range page {
				if row.FileName == sourceFile && row.Epoch != task.Epoch {
					distinct = true
					return errCatalogDone
				}
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	if !distinct {
		return plain, nil
	}
	return filepath.Join(dir, fmt.Sprintf("%s.sealed.e%d", sourceFile, task.Epoch)), nil
}

// retireMissingLocalOpenRows drops OPEN rows in dir whose file is gone.
// Rows outside dir stay: another worker's segment is not this directory.
// Sealed rows stay, including a plain name uploaded under the historical key.
func (r *MySQLRunner) retireMissingLocalOpenRows(ctx context.Context, taskID, dir string) error {
	if r == nil || r.fileMetaStore == nil {
		return nil
	}
	deleter, ok := r.fileMetaStore.(interface {
		DeleteBinlogFile(context.Context, string, string, int64) error
	})
	if !ok {
		return nil
	}
	dir = filepath.Clean(dir)
	return r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if !strings.EqualFold(strings.TrimSpace(row.State), "OPEN") {
				continue
			}
			path := strings.TrimSpace(row.FilePath)
			if path == "" || filepath.Clean(filepath.Dir(path)) != dir {
				continue
			}
			info, statErr := os.Stat(path)
			if statErr == nil && info.Mode().IsRegular() {
				continue
			}
			if statErr != nil && !os.IsNotExist(statErr) {
				return statErr
			}
			if err := deleter.DeleteBinlogFile(ctx, taskID, row.FileName, row.Epoch); err != nil {
				return err
			}
		}
		return nil
	})
}

// retireOtherOpenRows drops OPEN catalog rows for this source name at a
// different epoch. Sealed rows stay. A store that cannot delete is left as-is.
func (r *MySQLRunner) retireOtherOpenRows(ctx context.Context, taskID, source string, epoch int64) error {
	if r == nil || r.fileMetaStore == nil {
		return nil
	}
	deleter, ok := r.fileMetaStore.(interface {
		DeleteBinlogFile(context.Context, string, string, int64) error
	})
	if !ok {
		return nil
	}
	return r.forEachCatalogPage(ctx, taskID, func(page []tasks.BinlogFile) error {
		for _, row := range page {
			if row.FileName != source || row.Epoch == epoch || !isOpenCatalogRow(row) {
				continue
			}
			if err := deleter.DeleteBinlogFile(ctx, taskID, row.FileName, row.Epoch); err != nil {
				return err
			}
		}
		return nil
	})
}

// sealPath 把 .open.e<epoch> 文件映射到 sealed 文件路径，并返回源文件名。
func sealPath(localPath string, epoch int64) (string, string, error) {
	base := filepath.Base(localPath)
	if epoch <= 0 {
		return localPath, base, nil
	}

	named, ok := binlog.ClassifySegment(base)
	if !ok || !named.Open || named.Epoch != epoch {
		return "", "", fmt.Errorf("open file %s does not match epoch %d", base, epoch)
	}
	return filepath.Join(filepath.Dir(localPath), named.Source), named.Source, nil
}

// sourceEventTime 提取 binlog 事件头时间戳（UTC）。
func sourceEventTime(event *replication.BinlogEvent) time.Time {
	if event == nil || event.Header == nil || event.Header.Timestamp == 0 {
		return time.Time{}
	}
	return time.Unix(int64(event.Header.Timestamp), 0).UTC()
}

// withSealFacts adds the sealed file's event-time span and SHA-256 to row
// (ADR 0009 P1-4) and records the checksum in the task directory's seal
// checksum ledger, the rehasher's source without a catalog sha (P2-3). A file that cannot be read leaves them unknown; the seal
// itself does not depend on them.
func withSealFacts(row tasks.BinlogFile) tasks.BinlogFile {
	facts, err := binlog.ReadSealFacts(row.FilePath)
	if err != nil {
		log.Printf("seal facts unavailable task=%s file=%s: %v", row.TaskID, row.FilePath, err)
		return row
	}
	row.SHA256 = facts.SHA256
	if facts.HasSpan {
		first, last := facts.First, facts.Last
		row.FirstEventAt, row.LastEventAt = &first, &last
	}
	if err := binlog.RecordSealFacts(row.FilePath, facts); err != nil {
		// The rehasher counts the segment unavailable, as it did before the
		// ledger existed; the seal does not depend on it.
		log.Printf("seal checksum ledger task=%s file=%s: %v", row.TaskID, row.FilePath, err)
	}
	return row
}
