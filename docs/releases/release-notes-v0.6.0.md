# Binlog Server v0.6.0

Binlog Server `v0.6.0` is a minor release introducing the ADR 0011 cluster ownership model (schema 11), always-on health evaluation, point-in-time coverage and restore planning, and an overhauled embedded Console.

## Highlights

- **Cluster ownership & schema 11 (ADR 0011 PR-4):** Scheduler transitions run through `ownership.Step` with `row_generation` lease fencing, `cluster.storage` (`per_node` or `shared`), `MIXED_VERSION` protocol gating, and non-terminal runner errors yielding to `LEASE_DEGRADED` while keeping `desired_run=RUN`.
- **Always-on monotonic health evaluation:** Retired the `health.evaluator` toggle (the evaluator always runs) and moved chain findings to a derived-set monotonic model without `OWNER_CHANGED` close/reopen flapping.
- **Coverage, restore planning & cluster verification (ADR 0009 Phase 3):** Added `/api/tasks/{id}/coverage`, `/api/coverage`, and `/api/tasks/{id}/restore-plan`, lease-holder periodic verification in cluster mode, optional restore drills (`verify.drill_*`), and per-kind CRITICAL finding runbooks.
- **Replication hardening & faster resume:** Persisted per-segment sealed GTID indexes and buffered segment reads, fixed GTID resume over-claiming `PREVIOUS_GTIDS` headers (#596), and added startup retry for transient metadata outages (#598).
- **Embedded Console (`/ui/`) overhaul:** Added light/dark/system OKLCH themes, instant EN/zh switching, `⌘K` command palette, unified interruptible motion, and live surfacing of `failed_reason`, task findings, and `_cluster` alerts.

## Upgrade Notes

- Schema: Stop all old nodes, run `./migrate up` (schema floor raised from 6 to 11 via `000011_cluster_ownership`), then start `v0.6.0`. New binaries refuse schema < 11, require only `ALL` on the meta schema (no triggers/procedures), and backfill stored `FAILED` rows with `desired_run=STOP` to `desired_run=RUN` (`LEGACY_UNKNOWN`); see `docs/releases/adr-0011-pr4.md`.
- Config: `health.evaluator` is retired (existing configs still start with a warning and ignore the key). Added `cluster.storage` (default `per_node`), `health.refusal_retry_cap_sec` (default `600`), and active `verify.drill_dsn` / `verify.drill_every_sec` / `verify.drill_check_sql` when `verify.drill_dsn` is set.
- API: Added standalone `GET /api/tasks/{id}/coverage`, `GET /api/coverage`, and `POST /api/tasks/{id}/restore-plan` (501 in cluster mode); `GET /api/tasks/_cluster/findings` degrades to in-memory findings during metadata outages.
- Observability: Added `binlog_server_restore_drill_last_success_timestamp{task_id}` and exposed `go_*`/`process_*` runtime `/metrics` on the worker health port; per-kind CRITICAL runbooks live in `docs/guide/admin/troubleshooting.md`.

## Operator Impact

- Rolling mixed-version upgrades across schema 11 are blocked by `MIXED_VERSION`; stop all pre-0.6.0 nodes before migrating and restarting.
- Health findings and `/api/health` degradation are active by default on every node without extra configuration, and Console task/overview views directly surface root causes and recovery actions.
- Tasks previously left `FAILED` with `desired_run=STOP` are migrated to `desired_run=RUN`; re-issue Stop on any task that should remain stopped.

## Known Issues

- #513 (P2): Old owner `busy buffer` checkpoint errors after takeover remain tracked separately from `row_generation` lease-loss fencing.
- #580, #581, #583, #599: `per_node` dead-owner `LEASE_DEGRADED` signaling, copied-directory path namespacing, and empty `.open` kill-9 tail refusal gaps remain open.
- #549: `cluster.role: worker` still does not export per-task `binlog_server_task_*` metrics on its health port (only runtime `go_*`/`process_*`).

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v0.6.0/docs/releases/v0.6.0.zh-CN.md
