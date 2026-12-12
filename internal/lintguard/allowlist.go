// Package lintguard finds ignored errors in the backup data path (ADR 0009 phase 0).
package lintguard

// Allowed is a reviewed ignored-error site: how many there are and why each is fine.
type Allowed struct {
	Count  int
	Reason string
}

const (
	cleanupOnErrorPath = "close/remove while already returning another error; that error is the one reported"
	persistReported    = "persistTaskLocked reports TASK_PERSIST_FAILED and retries (S2, #336); the log is the extra line"
	gtidUpdateParsed   = "the GTID text came from a set that already parsed; Update cannot fail on it"
)

// allowlist is keyed by Site.Key() ("file:func:kind").
var allowlist = map[string]Allowed{
	"internal/binlog/ledger.go:unionDurable:blank-call":                                    {1, gtidUpdateParsed},
	"internal/binlog/ledger.go:Ledger.SealedStored:blank-call":                             {1, "backfill is an optimization; the GTID union already came from the validated live segments"},
	"internal/binlog/seal_gtids.go:forgetSealedGTIDs:log-only":                             {1, "logged only after both the cache rewrite and removal fail; byte-verifying readers still ignore the index"},
	"internal/binlog/seal_gtids.go:loadSealGTIDs:blank-call":                               {1, "deferred close of a read-only index file; a truncated read already fails the sha256 check"},
	"internal/binlog/seal_gtids.go:readSealedGTIDs:blank-call":                             {1, "deferred close of a read-only segment; the stamp re-check after the scan catches a bad read"},
	"internal/binlog/seal_gtids.go:updateSealGTIDs:blank-call":                             {2, "temp-file cleanup after the explicit checked Close and Rename; a leftover uniquely-named temp is ignored by readers"},
	"internal/replication/gtid_checkpoint.go:executedGTID.union:blank-call":                {1, gtidUpdateParsed},
	"internal/replication/liveness.go:tuneDumpTCP:blank-call":                              {3, "best-effort TCP socket buffer and TCP_NODELAY tuning hints; stream correctness does not depend on them"},
	"internal/replication/mysql_runner.go:MySQLRunner.materializeUploaded:blank-call":      {3, cleanupOnErrorPath + "; the takeover temp file is also swept by endTakeoverTemp"},
	"internal/replication/mysql_runner.go:MySQLRunner.openBinlogWriterIn:blank-call":       {4, cleanupOnErrorPath},
	"internal/replication/mysql_runner.go:MySQLRunner.openBinlogWriterIn:log-only":         {3, cleanupOnErrorPath},
	"internal/replication/mysql_runner.go:withSealFacts:log-only":                          {2, "a failed seal checksum append leaves the rehasher without a fallback digest; a failed resume index write forces a GTID rescan. Neither is required to seal the segment"},
	"internal/replication/raw_dump_reader.go:rawDumpStreamer.abort:blank-call":             {1, "best-effort read-deadline unblock during context cancellation"},
	"internal/replication/raw_dump_reader.go:rawDumpSyncer.Close:blank-call":               {2, "best-effort deadline unblock and socket close on teardown"},
	"internal/replication/raw_dump_reader.go:rawDumpSyncer.finishStart:blank-call":         {4, "best-effort handshake deadline clear and close if syncer was already closed"},
	"internal/replication/rotate_fast.go:MySQLRunner.sealLocalFileWithTap:log-only":        {1, "same as withSealFacts: a failed seal checksum ledger append only drops fallback digest for the rehasher and does not block sealing"},
	"internal/replication/run_segment.go:openSegment.close:log-only":                       {1, "a held boundary checkpoint not written at run exit only leaves the stored checkpoint behind the flushed file; the next start reads the open tail back (ADR 0005, #391)"},
	"internal/replication/mysql_runner.go:defaultServerID:blank-call":                      {1, "hash.Hash.Write never returns an error"},
	"internal/replication/source_conn.go:peekMySQLGreeting:blank-call":                     {5, cleanupOnErrorPath},
	"internal/replication/source_conn.go:sourceSyncerTLS:blank-call":                       {1, "best-effort close of the plaintext probe connection; the TLS decision does not depend on it"},
	"internal/replication/source_probe.go:mysqlStatusFetcher.ProbeSourceStart:blank-call":  {1, "best-effort close of the read-only start probe connection; the probe result does not depend on close"},
	"internal/replication/source_switch.go:clearResumeGTID:blank-call":                     {1, "follow-up: a resume-GTID file that cannot be removed is read again on the next start; should report a finding"},
	"internal/tasks/legacy_failback.go:fetchLegacySegment:blank-call":                      {1, cleanupOnErrorPath},
	"internal/tasks/legacy_failback.go:syncDir:blank-call":                                 {1, "best-effort directory fsync; some filesystems reject fsync on a directory"},
	"internal/tasks/rehash.go:Rehasher.Run:log-only":                                       {1, "the rehasher steps again on the next tick; a mismatch it finds is written by the evaluator, not here"},
	"internal/tasks/rehash_linux.go:dropPageCache:blank-call":                              {1, "best-effort fadvise hint; the hash result does not depend on it"},
	"internal/tasks/rehash_linux.go:setIdleIOPriority:blank-call":                          {1, "best-effort ioprio hint; the token-bucket budget still bounds the rehasher"},
	"internal/tasks/legacy_failback.go:withDiskSealFacts:log-only":                         {1, "same as withSealFacts: a missing ledger line only makes the rewritten segment unavailable to the rehasher (its size guard already skips the old line)"},
	"internal/tasks/sealed_upload.go:fillSealDigest:log-only":                              {1, "same as withSealFacts: the catalog sha256 is already on the row; a missing ledger line only makes the segment unavailable to the rehasher when there is no catalog column"},
	"internal/tasks/replay_archive.go:Scheduler.openSealedSuccessor:blank-call":            {1, "read-side close of an object body being skipped; no backup state changes"},
	"internal/tasks/replay_archive.go:closeReplayMembers:blank-call":                       {1, "read-side close of replay members; no backup state changes"},
	"internal/tasks/replay_archive.go:materializeReplayTar:blank-call":                     {3, cleanupOnErrorPath + "; scratch replay tar only"},
	"internal/tasks/task_records.go:Scheduler.failRestoredLocked:log-only":                 {1, "markFailedLocked already set FAILED in memory; a failed record save opens TASK_RECORDS_FAILED/write (ADR 0010)"},
	"internal/tasks/task_records.go:Scheduler.recordFollowLocked:log-only":                 {1, "saveRecordsLocked opens TASK_RECORDS_FAILED/write; the next save carries this change (ADR 0010)"},
	"internal/tasks/task_records.go:Scheduler.restoreRecordsLocked:log-only":               {1, "a stale .tasks.enc.tmp-* is only a leftover temp; the record file itself is written by rename"},
	"internal/tasks/scheduler_dump_cleanup.go:Scheduler.noteDumpCleanup:log-only":          {1, persistReported},
	"internal/tasks/scheduler_dump_cleanup.go:Scheduler.retryPendingDumpCleanups:log-only": {1, "the pass runs again on the next tick; a stale list only delays a KILL"},
	"internal/tasks/disk_files.go:leaveDiskTombstone:blank-call":                           {1, "best-effort directory marker; the task-record tombstone is what suppresses TASK_UNADOPTED, and a missing directory is not an error"},
	"internal/tasks/ownership_bridge.go:Scheduler.deleteStoredRefusalsLocked:log-only":     {1, "a failed delete leaves the refusal row, so the next claim stays blocked; Start and DumpReady try again"},
	"internal/tasks/scheduler_lifecycle.go:Scheduler.claimOwnedIdleTasks:blank-call":       {1, "follow-up: StopTask after an invalid source config; its persist failure is reported by persistTaskLocked, other errors are not"},
	"internal/tasks/scheduler_lifecycle.go:Scheduler.completeIdleStop:blank-call":          {1, "settleForeignStop persists through persistTaskLocked (reported) and is retried on the next lifecycle pass"},
	"internal/tasks/scheduler_lifecycle.go:Scheduler.releaseTaskLease:log-only":            {1, "follow-up: an unreleased lease expires by TTL, but the takeover waits for it; worth a WARNING finding"},
	"internal/tasks/scheduler_lifecycle.go:Scheduler.runTask:blank-call":                   {1, "convergeTask errors land on the task (state/last_error) and are retried by the lifecycle loop"},
	"internal/tasks/scheduler_lifecycle.go:Scheduler.settleForeignStop:log-only":           {1, persistReported},
	"internal/tasks/scheduler_task_ops.go:Scheduler.DeleteTask:log-only":                   {1, "follow-up: the task row is gone; an unreleased lease expires by TTL"},
	"internal/tasks/scheduler_task_ops.go:Scheduler.ListTasks:log-only":                    {1, "listMemoryAndDiskTasks reports DISK_LIST_FAILED (S15) for every list path; ListTasks still returns the memory tasks"},
	"internal/tasks/scheduler_task_ops.go:Scheduler.UpdateTask:blank-call":                 {1, "convergeTask errors land on the task (state/last_error) and are retried by the lifecycle loop"},
	"internal/tasks/scheduler_transitions.go:logTransitionPersistError:log-only":           {1, persistReported},
	"internal/tasks/drill.go:Verifier.drillCheck:blank-call":                               {1, "best-effort close of the drill instance handle after the verdict; no backup state changes"},
	"internal/tasks/drill.go:Verifier.drillFetch:blank-call":                               {1, "read-side close of the fetched object body; no backup state changes"},
	"internal/tasks/drill.go:Verifier.drillTask:blank-call":                                {1, "best-effort remove of the scratch staging dir; a leftover only leaks temp files until the host sweeps them"},
	"internal/tasks/drill.go:drillSHA256:blank-call":                                       {1, "read-side close of the file being hashed; the digest does not depend on it"},
	"internal/tasks/segment_download.go:Scheduler.openLocalTaskSegment:blank-call":         {2, cleanupOnErrorPath + "; read-only file"},
	"internal/tasks/segment_download.go:Scheduler.openUploadedTaskSegment:blank-call":      {1, cleanupOnErrorPath + "; read-only object"},
	"internal/upload/s3_uploader.go:S3Uploader.OpenObject:blank-call":                      {2, cleanupOnErrorPath + "; read-only object"},
}
