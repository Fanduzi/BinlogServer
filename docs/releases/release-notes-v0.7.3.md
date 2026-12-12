# Binlog Server v0.7.3

Binlog Server `v0.7.3` is a patch release protecting historical remote backups on standalone S3 upgrades and closing lease-release, foreground dump-cleanup, finding-merge, and retention attribution races.

## Highlights

- **Protect existing remote backups on standalone S3 upgrades:** Startup sealed-segment enrollment now preserves existing `.seal-sha256` digests without overwriting them and checks remote objects before PUT—promoting intact matching remote copies directly to `UPLOADED` without redundant uploads and refusing automatic overwrite when local bytes disagree with the seal ledger or remote object.
- **Close lease-release and foreground dump-cleanup races:** `StartTask`, `convergeTask`, and `startTask` now flush any queued failed `pendingRelease` before acquiring or reusing a lease so subsequent claim sweeps cannot revoke a live run's lease; foreground startup also rejects newer-epoch rows or held dumps and proves active lease ownership before issuing a leftover `KILL`.
- **Standalone catalog, session isolation, and checkpoint recovery:** `FileCatalogStore` rebases persisted `UPLOAD_FAILED` paths when `data_dir` moves and fsyncs the parent directory after catalog rename; standalone `worker_registrations` scopes its deterministic `session_id` to `node_id + hostname + abs(data_dir)`; `GET /api/tasks/{id}/checkpoint` now exposes validated disk resume positions for restored stopped or source-unreachable standalone tasks.
- **Retention attribution, finding merge, stale-clock grace, and mutant preflight:** Split-retention catch-up no longer stamps unexpected local deletions inside `local_retention_days` as `RETENTION_REMOVED`; `OpenFindings`/`ListFindings`/`OpenFindingCounts` snapshot unsaved and per-key in-flight findings before store reads; `HEALTH_STALE` recovery grace compares outage duration on one clock; and 5 drifted assurance mutant anchors are fixed and enforced via `lintguard` preflight.

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No config key changes.
- API: No backend API contract changes (`GET /api/tasks/{id}/checkpoint` now returns 200 with the validated disk resume position for restored stopped standalone tasks instead of 404).
- Observability: None.

## Operator Impact

- Recommended immediate upgrade for standalone deployments using S3 without `meta_dsn` (especially when upgrading from `v0.7.1`) to avoid redundant historical re-uploads and protect remote objects against damaged local copies.
- In-place rolling upgrades from `v0.7.2`, `v0.7.1`, `v0.7.0`, and `v0.6.0` are supported with zero schema or config changes.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v0.7.3/docs/releases/v0.7.3.zh-CN.md
