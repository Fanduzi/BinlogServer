# Binlog Server v0.7.2

Binlog Server `v0.7.2` is a patch release hardening cluster health recovery, standalone checkpoint and upload catalog persistence, stop/start lease concurrency, and replay/E2E safeguards.

## Highlights

- **Cluster health, stale-owner dump cleanup & split retention (#510, #451, #456, #455, #558, #438, #446):** Non-owner `/api/health` now recovers once an owner closes `SEGMENT_MISSING`; `_cluster` `HEALTH_STALE` grants a one-sweep grace window after metadata read outages or host pauses; stale resumed owners no longer adopt or kill a newer epoch's live dump connection; split-retention marker failures avoid duplicate `RETENTION_REMOVED` events and align catch-up with `mtime` deletion; rehash cursor `ErrSchemaAbsent` logging is throttled.
- **Standalone checkpoints, upload catalog & shared-meta guard (#494, #514, #488, #559):** Standalone mode without `meta_dsn` wires an in-memory checkpoint store (fixing empty `task_id` on `binlog_server_checkpoint_age_seconds` and 404 on `GET /api/tasks/{id}/checkpoint` after restart) and persists sealed upload metadata in `{data_dir}/{task_id}/.catalog.json` so `GET /files` reflects `UPLOADED` across restarts and the verifier HEADs objects; standalone with `meta_dsn` enforces exclusive `data_dir` lock + `worker_registrations` ownership and skips foreign-directory upload retries.
- **Missing-segment warning on `/replay` (#406):** Plain `GET /api/tasks/{id}/replay` preserves all selected `paths` while emitting a `warning` naming any segment missing locally with no uploaded object.
- **Stop/start concurrency & E2E/CI hardening (#540, #573, #556, #528, #503):** Prevented `commitTransitionLocked` from regressing an already-converged `STOPPED`/`FAILED` task back to `STOPPING`, released an exiting run's lease before closing `done` so back-to-back restarts never lose their lease, hardened `smoke-worker-crash-recovery` to fail fast on takeover regressions, locked `mysql84`/`mysql57` D4 coverage in CI, and fixed mutant runner error classification.

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No config key changes.
- API: `GET /api/tasks/{id}/replay` may now populate `warning` when a selected catalog segment is missing both locally and in object storage (`paths` and `locations` are unchanged).
- Observability: Standalone mode without `meta_dsn` now exports real `task_id` labels on `binlog_server_checkpoint_age_seconds` instead of `task_id=""`, and `TASK_NO_PROGRESS` details for unowned tasks name both `unowned_after` and `no_progress_after`.

## Operator Impact

- In-place rolling upgrades from `v0.7.1`, `v0.7.0`, and `v0.6.0` are supported with zero schema changes.
- Standalone deployments using object storage without `meta_dsn` now show `UPLOADED` catalog status across restarts and automatically verify uploaded objects via HEAD checks.
- Misconfigured secondary standalone processes pointing at an already-in-use `meta_dsn` now fail fast on startup instead of uploading another node's segments.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v0.7.2/docs/releases/v0.7.2.zh-CN.md
