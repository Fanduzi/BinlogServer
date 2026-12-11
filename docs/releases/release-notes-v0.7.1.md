# Binlog Server v0.7.1

Binlog Server `v0.7.1` is a patch release hardening cluster lease fencing, `per_node` takeover and recovery, worker Prometheus metrics, and example configuration coverage.

## Highlights

- **Worker-role Prometheus metrics (#549):** `cluster.role: worker` now exports per-task `binlog_server_task_*` and `binlog_server_verify_*` metrics alongside runtime metrics on its health port, and enforces `api.auth.protect_metrics` consistently.
- **Fenced holder transitions & SIGSTOP hardening (#513):** Classified `busy buffer` as a transient metadata error, routed all holder task transitions through `(owner, epoch)` fenced upserts with lease-loss yield, and atomically closed superseded runs inside `CommitYield`.
- **Dead-owner `CHAIN_OWNER_GONE` & `ChainOwnerBack` fold-back (#580):** Persisted `failed_reason`, `failed_at`, and `tail_unreadable_since` across store reads/writes, surfaced `FAILED / CHAIN_OWNER_GONE` (HTTP 503 `UNHEALTHY`) after `node_gone_after`, and folded back automatically when the returning owner verifies its local directory.
- **Local tail & copied-directory takeover (#581, #583):** Repaired `LOCAL_ONLY` rows left `OPEN` across crash/rename boundaries, enabled same-owner restart over empty/sealed tails, and verified copied `per_node` task directories by binlog header, size, and SHA-256.
- **Config examples, macOS test fixes & Go module updates (#551, #575):** Added `notify.*` sections to both shipped config templates, fixed macOS-local test portability, and updated 11 Go module dependencies.

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No required config key changes; `config.example.yaml` and `config.production.example.yaml` now include `notify.*` examples.
- API: No backend API contract changes.
- Observability: `cluster.role: worker` `/metrics` now exposes per-task health, progress, upload lag, and verify gauges (matching `all-in-one` and `control-plane`) and honors `api.auth.protect_metrics`.

## Operator Impact

- In-place rolling upgrades from `v0.7.0` and `v0.6.0` are supported with zero schema changes.
- Prometheus scrapers targeting worker health ports now collect per-task health and verify series without extra configuration; enable `api.auth.protect_metrics` if credentials are required on worker ports.
- Under `cluster.storage: per_node`, dead-owner tasks whose open tail cannot be read by siblings now fail loudly with `CHAIN_OWNER_GONE` (`/api/health` 503) and self-recover automatically once the original owner returns with its local directory intact.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v0.7.1/docs/releases/v0.7.1.zh-CN.md
