# Binlog Server v0.7.0

Binlog Server `v0.7.0` is a minor release delivering a high-throughput replication and storage engine rewrite, optional additive schema 12 performance indexes, real-time GTID backlog observability, and retirement of the legacy Vue UI and `sqlc` layer.

## Highlights

- **High-throughput replication data plane:** Introduced `rawDumpSyncer` direct wire reading with batched semi-sync ACKs, zero-allocation binary GTID tracking, lock-free lease fencing, and async coalesced single-transaction checkpoints.
- **Write-path & object-storage pipeline:** Added Linux `fdatasync(2)` group commit, write-time single-pass `segmentStreamTap`, `O(1)` `.seal-gtids-v1` seal journals, concurrent S3 multipart uploads, and native `x-amz-checksum-sha256` verification with automatic GET fallback.
- **Control-plane & metadata scaling:** Streamed `O(segments)` recovery windows with true-LRU caches, added optional additive migration `000012_perf_indexes`, and batched rehash/schema probes.
- **Observability & security updates:** Added `binlog_server_replication_backlog_transactions` paired with source GTID probing, and upgraded to Go `1.26.12` and `golang.org/x/net` `v0.64.0`.
- **Legacy retirement & hardening:** Retired `/ui-classic/`, `frontend/`, and `sqlcgen`; switched API routing to explicit Gin templates; fixed large download timeouts, idle raw-dump wake on async checkpoint failures, and split-store checkpoint ordering.

## Upgrade Notes

- Schema: `minRequiredSchemaVersion` stays 11. Migration `000012_perf_indexes` is additive and optional (indexes only); run `./migrate up` before or after restarting to accelerate catalog queries.
- Config: No required config key changes; removed dead legacy config aliases.
- API: Retired `/ui-classic/` (`/ui/` embedded Console is now the only UI). Explicit Gin route registration changes OTel server span names from `POST /api/tasks/*path` to per-route templates such as `POST /api/tasks/:id/start`.
- Observability: Added `binlog_server_replication_backlog_transactions{task_id}` Prometheus gauge reporting committed source GTIDs ahead of the persisted checkpoint.

## Operator Impact

- In-place rolling upgrades from `v0.6.0` are supported; `v0.6.0` continues to run on schema 12 if rollback is needed.
- Higher-TPS async and semi-sync workloads sustain substantially lower checkpoint and upload lag with flat memory and goroutine profiles.
- Update any dashboards, proxies, or trace queries referencing `/ui-classic/` or the old wildcard span name `POST /api/tasks/*path`.

## Known Issues

- #513 (P2): Old owner `busy buffer` checkpoint errors after takeover remain tracked separately from `row_generation` lease-loss fencing.
- #580, #581, #583, #599: `per_node` dead-owner `LEASE_DEGRADED` signaling, copied-directory path namespacing, and empty `.open` kill-9 tail refusal gaps remain open.
- #549: `cluster.role: worker` still does not export per-task `binlog_server_task_*` metrics on its health port (only runtime `go_*`/`process_*`).

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v0.7.0/docs/releases/v0.7.0.zh-CN.md
