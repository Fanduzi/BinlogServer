# Benchmark & Scale Report / 性能基准与规模测试报告

This report summarizes BinlogServer's **verified** soak, scale, and data-plane benchmark evidence in the repository. Every figure below comes directly from tracked test gates and architecture code—no synthetic marketing numbers or unverified hardware SLAs are claimed.

> **中文摘要：** 本文档汇总仓库内可溯源、可复现的真实稳定性浸泡（H1 24h 全故障注入）、规模冒烟门禁（`smoke-scale.sh`）、Go 微基准套件及高吞吐数据面架构设计要点，所有数据均严格来源于仓库验收记录与源码实现，不虚构任何未实测的性能指标。

---

## 1. Verified 24-Hour Fault-Injected Soak Results (`H1`) / 24 小时全故障浸泡实测

Source of record: [`docs/production-readiness.md`](../../production-readiness.md) (Item **H1**, status `MET`) and acceptance design in [`docs/adr/0009-backup-assurance.md`](../../adr/0009-backup-assurance.md) (§6).

### 1.1 Test Conditions & Acceptance Criteria (ADR 0009 §6)

- **Workload bar:** Continuous mixed DML + DDL source write load at `>= 500 TPS`, with binary log rotation at least once every 5 minutes, sustained for `>= 24 hours`.
- **Fault classes:** Network flaps / latency / half-open TCP drops, local disk exhaustion (`ENOSPC`) & space recovery, object storage outages / 503s / deleted or mutated objects, source VIP switchover (GTID-consistent vs missing/purged), worker & metadata `kill -9` with dual-worker takeover, metadata read-only / temporary outage, and clock jumps.
- **Independent adjudication:** Completeness is verified **independently** outside BinlogServer's own `/window` API—by parsing backed-up segments with `mysqlbinlog`, reconciling against the source's `@@gtid_executed`, and validating table checksums (`CHECKSUM TABLE`) on restored instances.

### 1.2 Observed H1 Verification Results

| Metric | ADR 0009 §6 Gate | Verified H1 Result | Status |
| :--- | :--- | :--- | :--- |
| Main soak window | `>= 86,400 s` (24 h) | **86,400+ s** | Passed |
| Sustained write throughput | `>= 500 TPS` | **525+ TPS** | Passed |
| Fault injections executed | All fault classes `>= 3` rounds | **51 injections** (17 fault types × 3 rounds) | Passed |
| Maximum recovery lag across all fault rounds | `< 120 s` | **80 s** | Passed |
| Per-event GTID consistency | 100% match, 0 gaps, 0 divergence | **100% match** (0 missing, 0 divergence) | Passed |
| Process resource stability | Bounded RSS, fd, and goroutines | **Bounded** (no monotonic growth) | Passed |

> **Scope note:** These results validate correctness, bounded recovery lag, and leak-free stability under sustained mixed load and aggressive fault injection on the H1 verification rig. Production throughput and recovery time depend on your storage IOPS (`fdatasync` latency), network bandwidth to source/S3, and average transaction size.

---

## 2. Verified Scale Smoke Gate (`scripts/e2e/smoke-scale.sh`) / 规模冒烟测试门禁

Source of record: [`scripts/e2e/smoke-scale.sh`](../../../scripts/e2e/smoke-scale.sh) and [`scripts/e2e/README.md`](../../../scripts/e2e/README.md).

`smoke-scale.sh` is an opt-in, reproducible E2E harness that exercises control-plane pagination, dashboard aggregation, concurrent replication stream convergence, failure isolation, and API/metrics latency under 1,000 managed tasks and 100+ concurrent live streams.

### 2.1 Methodology & Enforced Gates

| Parameter / Gate | Default / Bound | Verification Enforced by Script |
| :--- | :--- | :--- |
| Control-plane tasks (`E2E_SCALE_CONTROL_TASKS`) | `1000` (`>= 1000`, multiple of `100`) | Created in 100-item batches via `POST /api/tasks/batch`; every batch item must succeed with zero errors. |
| Pagination & dashboard accuracy | `limit=100` across all pages | Reassembles all task IDs via `GET /api/tasks?limit=100&offset=...` (`cmp` verifies zero gaps and zero duplicates); verifies `GET /api/dashboard?limit=100&offset=0` `total`, `summary.total`, and summed `sources[].task_count`. |
| Concurrent live streams (`E2E_SCALE_LIVE_STREAMS`) | `100` (tunable `1..300`, `<= CONTROL_TASKS`) | Started at `E2E_SCALE_START_RATE` (`10/s` default, `1..25/s`); must converge to `running == LIVE_STREAMS`, `failed == 0`, `retry_backoff == 0` within `180 s`. |
| End-to-end checkpoint advancement | 100% of live streams | Writes a priming marker, snapshots all live checkpoints, writes a second marker, and verifies **every** live stream (`progress_missing == 0`) advances its checkpoint and produces a unique non-empty segment file on disk. |
| Failure isolation under load | 1 unreachable task (`127.0.0.1:1`) | Converges cleanly to `FAILED` (`SOURCE_UNREACHABLE`) within `300 s` without degrading healthy streams. |
| Host & fixture preflight | `ulimit -n >= LIVE_STREAMS*4 + 256`, disk `>= 1024 MiB` | Configures `SET GLOBAL max_connections = LIVE_STREAMS + 20` on disposable `mysql57` and `meta-primary` containers and confirms the server honored the setting. |
| Sampled HTTP latency & capacity evidence | 20 samples each, zero `429`/`5xx` | Records p50/p95 seconds for `/api/tasks?limit=100&offset=0`, `/api/dashboard?limit=100&offset=0`, and `/metrics`, plus `process_rss_kb`, `source_threads_connected`, `meta_threads_connected`, and `server_log_delta_bytes` into a JSON report (`tmp/e2e/scale-report-<ts>.json`). |

> **Important methodological caveat (quoted directly from `smoke-scale.sh`):**
> *"One MySQL fixture supplies many clients; this does not model independent source clusters. No performance SLA is asserted."*
> Because `smoke-scale.sh` alters `max_connections` on the disposable E2E Docker Compose containers, run it only inside the isolated E2E environment.

### 2.2 Reproducing the Scale Gate Locally

Requires Docker, `curl`, `jq`, and Go (and adequate `ulimit -n`, e.g., `ulimit -n 4096`):

```bash
# Default: 1,000 control tasks + 100 concurrent live streams
make e2e-scale

# Custom concurrency (up to 300 live streams) and custom JSON report path
E2E_SCALE_CONTROL_TASKS=1000 \
E2E_SCALE_LIVE_STREAMS=100 \
E2E_SCALE_START_RATE=10 \
E2E_SCALE_REPORT=./tmp/e2e/scale-report.json \
  ./scripts/e2e/run-suite.sh --scenarios smoke-scale
```

---

## 3. Reproducible Go Benchmarks & Sustained Stress Tests / 可复现 Go 基准与压测套件

To benchmark BinlogServer on your own target CPU and NVMe/SSD storage before production rollout, run the tracked Go benchmarks and stress tests directly from the repository:

| Test / Benchmark | Location | What It Measures |
| :--- | :--- | :--- |
| `BenchmarkWireIngest_Async`<br>`BenchmarkWireIngest_Async_20k` | [`internal/replication/perf_bench_test.go`](../../../internal/replication/perf_bench_test.go) | End-to-end `MySQLRunner.Run` ingestion of a realistic MySQL 8.0 GTID stream (~1,900 B/txn, 5 events/txn) over loopback TCP; reports `txns/s`, `MiB/s`, and allocations. |
| `BenchmarkWireIngest_SemiSync_Serial`<br>`BenchmarkWireIngest_SemiSync_GroupCommit64/256/512/1024` | [`internal/replication/perf_bench_test.go`](../../../internal/replication/perf_bench_test.go) | Batched semi-sync group-commit ingestion at in-flight windows 1..1024; reports `txns/s`, `MiB/s`, and `acks/txn`. |
| `BenchmarkGTIDHotPath` | [`internal/replication/perf_bench_test.go`](../../../internal/replication/perf_bench_test.go) | Zero-allocation binary GTID deduplication, interval tracking, and `txnBoundary` commit detection in `RawMode`. |
| `BenchmarkSeal64MiB`<br>`BenchmarkSeal64MiB_WithTap` | [`internal/replication/perf_bench_test.go`](../../../internal/replication/perf_bench_test.go) | Sealing a 64 MiB (~34,000-txn) segment with post-seal disk re-read vs zero-reread write-time `segmentStreamTap`. |
| `BenchmarkWireIngest_Sustained100k_MultiRotate`<br>`TestSustainedMultiSegmentIngest_AsyncAndSemiSync` | [`internal/replication/perf_bench_test.go`](../../../internal/replication/perf_bench_test.go) | 100,000 transactions across multiple real 64 MiB rotations (both async and `semisync_gc512`), verifying CRC32, SHA-256, `.seal-sha256` ledger, and 100% GTID completeness. |
| `BenchmarkRecoveryWindow_100Segments_100kTxns_Cold`<br>`BenchmarkRecoveryWindow_100Segments_100kTxns_Warm` | [`internal/tasks/window_bench_test.go`](../../../internal/tasks/window_bench_test.go) | Recovery window construction over 100 segments × 1,000 txns (100k txns total), cold disk parse vs warm LRU cache. |
| `TestEvaluator_1500SegmentsNearLinear` | CI `race-and-vet` (`go test -race ./...`) | Verifies cold health-evaluator walks scale near-linearly across 1,500 segments (also bounded by strace syscall/byte budgets in CI). |

### Running Benchmarks on Your Hardware

```bash
# 1. Wire-speed async & batched semi-sync ingestion benchmarks
go test -bench=BenchmarkWireIngest -benchmem -run=^$ ./internal/replication

# 2. 64 MiB segment sealing (disk re-read vs write-time stream tap) and GTID hot path
go test -bench='Benchmark(Seal64MiB|GTIDHotPath)' -benchmem -run=^$ ./internal/replication

# 3. 100k-txn multi-rotation sustained stress test (async + batched semi-sync)
go test -v -run=TestSustainedMultiSegmentIngest ./internal/replication

# 4. Recovery window scan across 100 segments / 100k transactions (cold & warm)
go test -bench=BenchmarkRecoveryWindow -benchmem -run=^$ ./internal/tasks
```

---

## 4. Data-Plane Architecture Factors / 高吞吐数据面架构解析

Why BinlogServer sustains high-TPS ingestion with bounded memory, low checkpoint lag, and strict crash safety (`checkpoint <= fsync`):

| Mechanism | Implementation | Performance & Reliability Effect |
| :--- | :--- | :--- |
| **Direct wire reader (`rawDumpSyncer`)** | [`internal/replication/raw_dump_reader.go`](../../../internal/replication/raw_dump_reader.go) | Reads MySQL/MariaDB packet frames directly from a pooled `2 MiB` `bufio.Reader` over an `8 MiB` TCP receive buffer with zero-copy `Peek`/`Discard` framing, pre-allocated event containers, zero per-event channel hops, and zero per-event `SetReadDeadline` syscalls. |
| **Group commit + Linux `fdatasync(2)`** | [`internal/replication/group_commit.go`](../../../internal/replication/group_commit.go), [`internal/binlog/sync_linux.go`](../../../internal/binlog/sync_linux.go) | Coalesces concurrent committed transactions up to `4 MiB` (`groupCommitMaxBytes`) or `5 ms` (`groupCommitMaxDelay`) into a single `write(2)` + `fdatasync(2)` on Linux (skipping unnecessary inode mtime/atime journal flushes; falls back to `f.Sync()` on non-Linux). Checkpoints advance strictly **after** `fdatasync` succeeds. |
| **Batched semi-sync ACK waves** | [`internal/replication/raw_dump_reader.go`](../../../internal/replication/raw_dump_reader.go) | Drains buffered concurrent commits (capped at `semiSyncMaxBatchTxns = 1024`), executes one `fdatasync(2)`, and sends one `seq=0` high-water semi-sync ACK covering the durable wave—eliminating per-transaction fsync serialization while preserving durability before ACK. |
| **Zero-allocation binary GTID hot path** | [`internal/replication/gtid_binary.go`](../../../internal/replication/gtid_binary.go) | Maintains sorted binary GTID intervals (`binaryGTIDSet`) with `O(1)` tail append, `O(1)`/`O(log R)` duplicate detection, and lazy string formatting, avoiding per-event string parsing and allocations. |
| **Write-time `segmentStreamTap`** | [`internal/replication/segment_tap.go`](../../../internal/replication/segment_tap.go), [`internal/binlog/seal_prime.go`](../../../internal/binlog/seal_prime.go) | Computes whole-file hardware-accelerated SHA-256, S3 16 MiB multipart composite SHA-256, IEEE CRC32, `EventSpan` offsets, event time span, GTID summary, and damage flags in one L1-cache pass during ingest—eliminating post-seal disk re-reads and priming all `internal/binlog` caches immediately on rotation. |
| **`O(1)` `.seal-gtids-v1` seal journal** | [`internal/binlog/seal_gtids.go`](../../../internal/binlog/seal_gtids.go) | Append-only `BSGJ1` per-line SHA-256-verified seal journal (`O(1)` single-line append on rotate, automatic compaction at `4 MiB`, fail-closed fallback to disk scan on corruption/truncation), avoiding full directory re-scans on restart or takeover. |
| **Async coalesced checkpoints & S3 uploads** | [`internal/replication/async_checkpoint.go`](../../../internal/replication/async_checkpoint.go), [`internal/replication/async_upload.go`](../../../internal/replication/async_upload.go) | Moves steady-state `200 ms` latest-wins checkpoint/OPEN updates (single fenced transaction on metadata MySQL) and concurrent S3 multipart uploads (`16`-slot FIFO queue per task, `NumThreads=4`, native `x-amz-checksum-sha256` zero-GET verification) off the hot replication loop while draining synchronously at boundaries. |
| **Real-time backlog telemetry & schema 12 indexes** | [`internal/replication/source_gtid.go`](../../../internal/replication/source_gtid.go), `migrations/000012_perf_indexes.*` | Probes source `Executed_Gtid_Set` every 2s to expose `binlog_server_replication_backlog_transactions{task_id}` continuously under sustained load; optional additive schema 12 indexes speed up metadata catalog lookups at scale. |

---

## 5. Production Capacity & Monitoring Pointers / 生产容量与观测建议

- **Watch real-time backlog & lag:** Track `binlog_server_replication_backlog_transactions`, `binlog_server_replication_lag_seconds`, `binlog_server_task_progress_age_seconds`, and `binlog_server_task_upload_lag_seconds` via the [Observability Guide](../admin/observability.md) and the official [Grafana Dashboard](../../../deploy/grafana/README.md).
- **Disk IOPS drives steady-state ceiling:** Because every committed batch is flushed via `fdatasync(2)` before checkpoints or semi-sync ACKs advance, place `data_dir` on low-latency local NVMe/SSD rather than high-latency network filesystems whenever high TPS is required.
- **Scale horizontally with `control-plane` + `worker` pools:** In `cluster` mode, add stateless `worker` nodes (default `cluster.storage: per_node`, no shared filesystem required) to distribute hundreds of MySQL sources across separate disks and NICs.

See also: [Documentation Index](../README.md) · [Production Readiness Checklist](../../production-readiness.md) · [Compatibility Matrix & Cloud RDS Guide](../admin/compatibility-and-cloud-rds.md)
