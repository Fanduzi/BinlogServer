# Binlog Server v1.0.0

Binlog Server `v1.0.0` is the first general-availability (GA) release, closing the cluster health proxy stale-cache blind spot, preserving refusal exponential backoff, hardening API/replay/timeline contracts, and dropping `swaggo/swag` from the production binary.

## Highlights

- **Cluster health & refusal reliability:** `_health` proxy candidate discovery now inspects fresh store rows even when in-memory `s.tasks` caches a stale owner after a worker yields or fails (`TASK_NO_PROGRESS`/`TASK_FAILED` and `/api/health` 503 stay accurate); dated refusal backoff preserves `attempts` across claim checks, restarts, and pre-progress `EventDumpReady` (`2s -> 4s -> 8s -> refusal_retry_cap`); unowned `STOPPED` tasks close stale `DUMP_STALLED`/`SOURCE_UNREACHABLE` findings (#366).
- **Leaner binary & accurate runtime Swagger version:** Embedded `swagger.json` served via `swaggo/files` injects the binary's effective build version into `/swagger/doc.json` at runtime (#571) and removes `github.com/swaggo/swag`, `gin-swagger`, `golang.org/x/tools`, and `testing` from the production binary (#538).
- **Source connection & API/Console polish:** Startup read-only probes reuse one source TCP connection (#539); read-only metadata rejections return HTTP 400 instead of 500 (#365); `/replay` and `/replay/archive` strictly validate a single positive integer `limit` in `[1, 100000]` (#312); single-segment download falls back to the sealed successor for just-rotated `.open.eN` files (#363); task event timelines sort chronologically by `event_time` (#368); Console skips `/checkpoint` 404 probes for never-started `CREATED` tasks (#367).
- **GA milestone:** Completes the backup stability and trust program across MySQL 5.7/8.0/8.4 LTS and MariaDB 10.3+, backed by high-throughput replication, ADR 0009/0011 invariants, 24h fault-injected soak verification, and 29 automated CI/E2E gates.

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No config key changes.
- API: No breaking API contract changes (`limit` on `/replay` and `/replay/archive` now strictly requires one plain integer in `[1, 100000]`; read-only metadata write rejections return HTTP 400).
- Observability: None.

## Operator Impact

- In-place rolling upgrades from `v0.7.x` and `v0.6.0` are supported with zero schema or config changes.
- Starting with `v1.0.0`, Binlog Server enters stable maintenance mode with full compatibility guarantees on schema 11+ and documented APIs.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v1.0.0/docs/releases/v1.0.0.zh-CN.md
