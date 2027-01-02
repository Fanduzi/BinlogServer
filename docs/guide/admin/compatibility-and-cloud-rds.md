# Compatibility Matrix & Cloud RDS Practical Guide / 兼容性矩阵与云 RDS 实战指南

This guide documents every database version, protocol feature, minimal MySQL privilege, TLS mode, and managed Cloud RDS configuration supported by BinlogServer—strictly verified against the replication codebase (`internal/replication/`, `internal/mysqltls/`) and automated CI gates.

> **中文摘要：** 本文档清晰区分**CI 持续实测验证（CI-Verified）**与**协议兼容（Protocol-Compatible）**的源库版本与特性，逐条核对代码真实发出的 SQL/复制命令与最小权限集，并提供 AWS RDS / Aurora MySQL、阿里云 RDS MySQL 与腾讯云 CDB MySQL 的生产接入实战配置与避坑指南。

---

## 1. Database & Feature Compatibility Matrix / 数据库与特性兼容性矩阵

Status definitions:
- **CI-Verified:** Exercised automatically against real database containers in GitHub Actions CI on every PR (see [`docs/production-readiness.md`](../../production-readiness.md)).
- **Script-Verified:** Exercised by tracked E2E/unit suites in the repo (not in the default PR quick profile; runnable via `make e2e-full` / `go test`).
- **Protocol-Compatible:** Uses the same verified MySQL/MariaDB wire protocol and SQL statements; no automated cloud-vendor account runs in GitHub Actions CI.

### 1.1 Source Databases / 源数据库版本矩阵

| Engine / Service | Versions | `source.flavor` | Verification Level | Automated Evidence / Operational Notes |
| :--- | :--- | :--- | :--- | :--- |
| **MySQL Community / Enterprise** | **5.7** | `mysql` | **CI-Verified** | [`smoke.sh`](../../../scripts/e2e/smoke.sh) streaming + [`smoke-version-restore.sh`](../../../scripts/e2e/smoke-version-restore.sh) `mysqlbinlog` full replay & `CHECKSUM TABLE` on `mysql:5.7` every PR. Uses `SHOW MASTER STATUS`. |
| **MySQL Community / Enterprise** | **8.0** | `mysql` | **CI-Verified** | Every PR: streaming, compressed transactions ([`smoke-compression.sh`](../../../scripts/e2e/smoke-compression.sh)), GTID PITR ([`smoke-gtid-pitr.sh`](../../../scripts/e2e/smoke-gtid-pitr.sh)), coverage/restore-plan ([`smoke-coverage.sh`](../../../scripts/e2e/smoke-coverage.sh)), VIP switchover/failback ([`smoke-source-switchover.sh`](../../../scripts/e2e/smoke-source-switchover.sh)), TLS (`e2e-tls`), standalone restart ([`smoke-standalone-restart.sh`](../../../scripts/e2e/smoke-standalone-restart.sh)). |
| **MySQL Community / Enterprise** | **8.4 LTS** | `mysql` | **CI-Verified** | [`smoke.sh`](../../../scripts/e2e/smoke.sh) + [`smoke-version-restore.sh`](../../../scripts/e2e/smoke-version-restore.sh) full replay & `CHECKSUM TABLE` on `mysql:8.4` every PR. Automatically detects `VERSION()` and uses `SHOW BINARY LOG STATUS` (MySQL 8.4 removed `SHOW MASTER STATUS`). |
| **Percona Server for MySQL** | **5.7**, **8.0** | `mysql` | **CI-Verified** | [`smoke.sh`](../../../scripts/e2e/smoke.sh) on `percona/percona-server:5.7` and `8.0`; [`smoke-compression.sh`](../../../scripts/e2e/smoke-compression.sh) byte-identical MD5 on `percona80` every PR. |
| **Percona Server for MySQL** | **8.4** | `mysql` | **Protocol-Compatible** | Identical MySQL 8.4 `SHOW BINARY LOG STATUS` & binlog protocol (CI uses `percona/percona-server:8.4` `mysqlbinlog` to replay `mysql:8.4` backups). |
| **MariaDB** | **11.4** | `mariadb` (required) | **CI-Verified** | [`smoke-standalone-restart.sh`](../../../scripts/e2e/smoke-standalone-restart.sh) streaming, `kill -9` resume, and `mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum` restore & `CHECKSUM TABLE` on `mariadb:11.4`, plus `smoke-session-kill.sh` every PR. Includes `LogPos=0` stamping fix (`mariadb11_dump_test.go`). |
| **MariaDB** | **10.3 – 11.3** | `mariadb` (required) | **Protocol-Compatible** | Unit-tested for 10.11 (`mariadb11_dump_test.go`) and `SHOW MASTER STATUS` / `SHOW BINLOG STATUS` fallback (`binlog_status_test.go`). **Must set `"flavor": "mariadb"`** (leaving `mysql` fails with `SOURCE_IDENTITY_UNAVAILABLE` because MariaDB has no `@@server_uuid`). |
| **AWS RDS for MySQL / Aurora MySQL** | 5.7 / 8.0 / 8.4 | `mysql` | **Protocol-Compatible** | Standard MySQL replication protocol + `source.tls` + GTID failover. See [Section 4.1](#41-aws-rds-for-mysql--amazon-aurora-mysql). |
| **Alibaba Cloud ApsaraDB RDS MySQL** | 5.7 / 8.0 | `mysql` | **Protocol-Compatible** | Standard MySQL replication protocol + `source.tls` + VIP failover. See [Section 4.2](#42-alibaba-cloud-apsaradb-rds-for-mysql--阿里云-rds-mysql). |
| **Tencent Cloud TencentDB (CDB) MySQL** | 5.7 / 8.0 | `mysql` | **Protocol-Compatible** | Standard MySQL replication protocol + `source.tls` + VIP failover. See [Section 4.3](#43-tencent-cloud-tencentdb-for-mysql-cdb--腾讯云-cdb-mysql). |

> **Metadata Database (`meta_dsn`):** Supports dedicated MySQL 5.7 / 8.0 / 8.4 LTS, Percona Server 5.7 / 8.0, and MariaDB 11.4 (tested in CI `e2e-meta-failover`, `smoke-session-kill`, and `docker-compose.yml` with MySQL 8.4). **Never** add the `meta_dsn` instance itself as a backup source.

### 1.2 Protocol & Feature Matrix / 协议与核心特性矩阵

| Feature | MySQL 5.7 | MySQL 8.0 / Percona 8.0 | MySQL 8.4 LTS | MariaDB 10.3–11.4 | Verification Level |
| :--- | :---: | :---: | :---: | :---: | :--- |
| `SHOW BINARY LOG STATUS` / `SHOW MASTER STATUS` auto-selection | `SHOW MASTER STATUS` | `SHOW MASTER STATUS` | `SHOW BINARY LOG STATUS` | `SHOW MASTER STATUS` (fallback `SHOW BINLOG STATUS`) | **CI-Verified** (`binlog_status.go`, `smoke-version-restore.sh`) |
| `start.mode`: `LATEST` & `FILE_POS` | Yes | Yes | Yes | Yes | **CI-Verified** |
| `start.mode`: `GTID` (`COM_BINLOG_DUMP_GTID` / `@slave_connect_state`) | Yes | Yes | Yes (incl. tagged GTID) | Yes (`@slave_gtid_strict_mode=1`) | **CI-Verified** (MySQL) / Unit-tested (MariaDB) |
| Compressed Transactions (`binlog_transaction_compression=ON`) | N/A (not in 5.7) | Yes (byte-identical MD5) | Yes | N/A | **CI-Verified** (`smoke-compression.sh` on MySQL 8.0 & Percona 8.0) |
| Semi-Sync Replication (`source.semi_sync: true`) | Yes | Yes (batched group-commit ACK) | Yes (`rpl_semi_sync_source_*`) | Protocol-Compatible | **Script-Verified** (`smoke-semisync.sh`, `perf_bench_test.go`) |
| `source.tls` (`disabled`/`preferred`/`required`/`verify-ca`/`verify-identity`) | Yes | Yes | Yes | Yes | **CI-Verified** (`e2e-tls`: `TestLiveMySQLTLS`, `TestLiveAppTLS`) |
| PITR by UTC time (`stop_datetime`, `/coverage?at=`, `/restore-plan`) | Yes | Yes | Yes | Yes | **CI-Verified** (`e2e-coverage`, `e2e-gtid-pitr`) |
| PITR by exact GTID (`stop_gtid`, `start_gtid_set`, `/coverage?gtid=`) | Yes | Yes | Yes | **No** (HTTP 400 `not supported for this flavor`) | **CI-Verified** (`smoke-gtid-pitr.sh`, `smoke-gtid-executed.sh`) |
| Automatic VIP Switchover & Failback (`A→B→A`) | Yes (requires GTID) | Yes (requires GTID) | Yes (requires GTID) | **No** (fails safely with `SOURCE_SWITCHOVER`) | **CI-Verified** (`e2e-source-switchover`, `e2e-upgrade-failback`) |
| Required Restore Client | MySQL / Percona `mysqlbinlog` | MySQL / Percona `mysqlbinlog` | MySQL / Percona `mysqlbinlog` | `mariadb-binlog --skip-gtid-strict-mode` | **CI-Verified** (`smoke-version-restore.sh`, `smoke-standalone-restart.sh`) |

> **Critical Restore-Client Warning / 回放客户端避坑提示：** Never replay MySQL binlogs with MariaDB's `mysqlbinlog` binary (e.g., Debian's `/usr/bin/mysqlbinlog` symlink to `mariadb-binlog`). It injects `SET @@session.check_constraint_checks=1`, causing MySQL to abort with `ERROR 1193` and apply zero rows. Always check `mysqlbinlog --version` first; see [Deployment Guide §7.3](deployment.md#replay-local-segments).

---

## 2. Exact Required MySQL Privileges & Commands (Code-Verified) / 最小权限与真实命令核对

### 2.1 Minimal Source Grants / 源库最小授权

BinlogServer follows strict least privilege on source databases. It requires **only** standard replication privileges—**no `SUPER`, no `PROCESS`, no `RELOAD`, and no `SELECT` on any user database**:

```sql
CREATE USER 'binlog_repl'@'%' IDENTIFIED BY '<strong-random-password>';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'binlog_repl'@'%';
FLUSH PRIVILEGES;
```

### 2.2 Complete Audit of Commands Sent to Source / 源库真实发出命令清单

Every SQL query and wire protocol command BinlogServer sends to a source instance is accounted for below:

| Operation | Exact SQL / Wire Command | Code Reference | Privilege Needed |
| :--- | :--- | :--- | :--- |
| Server version detection | `SELECT VERSION()` | [`internal/replication/binlog_status.go`](../../../internal/replication/binlog_status.go) | Connect only |
| Current binlog coordinates & `Executed_Gtid_Set` | `SHOW BINARY LOG STATUS` (MySQL 8.4+), `SHOW MASTER STATUS` (MySQL 5.7/8.0, MariaDB), fallback `SHOW BINLOG STATUS` (MariaDB) — cached per `host:port` | [`internal/replication/binlog_status.go`](../../../internal/replication/binlog_status.go) | `REPLICATION CLIENT` |
| Startup identity & `log_bin` check (reuses 1 TCP conn) | `SHOW VARIABLES LIKE 'log_bin'`, `'server_uuid'`, `'server_id'`, `'gtid_domain_id'` | [`internal/replication/source_probe.go`](../../../internal/replication/source_probe.go), [`mysql_runner.go`](../../../internal/replication/mysql_runner.go) | Connect only |
| Checksum & semi-sync capability probe | `SHOW GLOBAL VARIABLES LIKE 'BINLOG_CHECKSUM'`; `SHOW VARIABLES WHERE Variable_name IN ('rpl_semi_sync_master_enabled', 'rpl_semi_sync_source_enabled')` | [`internal/replication/raw_dump_reader.go`](../../../internal/replication/raw_dump_reader.go) | Connect only |
| Dump session user variables (session-scoped only) | `SET @master_binlog_checksum='NONE', @source_binlog_checksum='NONE'`; `SET @master_heartbeat_period=..., @source_heartbeat_period=...`; `SET @slave_uuid=..., @replica_uuid=...`; MariaDB: `SET @mariadb_slave_capability=4`, `@slave_connect_state`, `@slave_gtid_strict_mode=1`; Semi-sync: `SET @rpl_semi_sync_slave=1, @rpl_semi_sync_replica=1` | [`internal/replication/raw_dump_reader.go`](../../../internal/replication/raw_dump_reader.go) | Connect only |
| `source.tls.mode=preferred` cipher check | `SHOW STATUS LIKE 'Ssl_cipher'` | [`internal/replication/source_conn.go`](../../../internal/replication/source_conn.go) | Connect only |
| Replica registration & binlog dump stream | `COM_REGISTER_SLAVE`, `COM_BINLOG_DUMP` (`FILE_POS` / `LATEST` / MariaDB), `COM_BINLOG_DUMP_GTID` (MySQL GTID) | [`internal/replication/raw_dump_reader.go`](../../../internal/replication/raw_dump_reader.go) | `REPLICATION SLAVE` |
| VIP switchover GTID continuity check | `SELECT GTID_SUBSET('...', @@global.gtid_executed), GTID_SUBTRACT(@@global.gtid_executed, '...'), GTID_SUBSET(GTID_SUBTRACT(@@global.gtid_executed, '...'), @@global.gtid_purged)` | [`internal/replication/source_switch.go`](../../../internal/replication/source_switch.go) | Connect only |
| Leftover own-dump thread cleanup after Stop / lease loss | `SELECT COMMAND FROM information_schema.processlist WHERE ID=<id> AND USER='<self>'` followed by `KILL <id>` (only if `COMMAND` starts with `Binlog Dump`) | [`internal/replication/mysql_runner.go`](../../../internal/replication/mysql_runner.go) | Own thread only (no `PROCESS` or `SUPER` required) |

**Explicitly NOT executed on the source:** BinlogServer never runs `SHOW BINARY LOGS`, `FLUSH BINARY LOGS`, `PURGE BINARY LOGS`, `RESET MASTER`, or any `SELECT` / DML / DDL against application tables.

### 2.3 Minimal Metadata Database Grants / 元数据库最小授权

When using `meta_dsn` (mandatory in `cluster` mode, recommended in `standalone` production):

```sql
CREATE DATABASE binlog_server_meta DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'binlog_meta'@'%' IDENTIFIED BY '<strong-random-password>';
GRANT ALL PRIVILEGES ON binlog_server_meta.* TO 'binlog_meta'@'%';
FLUSH PRIVILEGES;
```

- `GRANT ALL ON binlog_server_meta.*` is sufficient for `./migrate up` (through schema 12, even when `log_bin=ON` on meta), lease management, and ADR 0011 row-lock stall detection (`META_LOCK_STALLED` via `ER_LOCK_WAIT_TIMEOUT` / 1205).
- `PROCESS` and `SUPER` are **not** required. Without read access to `performance_schema.data_lock_waits`, `/api/health` notes `lock_detail=reduced` (omitting blocker thread names) and stays HTTP `200` while healthy.

### 2.4 Required & Recommended Source Server Parameters / 源库关键参数建议

| Parameter | Requirement | Recommended Value | Why |
| :--- | :--- | :--- | :--- |
| `log_bin` | **Mandatory** | `ON` | Startup fails permanently with `SOURCE_LOG_BIN_OFF` when off. |
| `binlog_format` | **Mandatory for PITR** | `ROW` | Required for deterministic row-event PITR replay (default in MySQL 8.4). |
| `binlog_row_image` | Recommended | `FULL` | Ensures complete before/after row images for safe PITR and forensic auditing. |
| `gtid_mode` & `enforce_gtid_consistency` | Strongly Recommended | `ON` / `ON` | Unlocks GTID `start.mode`, `stop_gtid`, `start_gtid_set`, `GTID_HOLE` detection, and automatic VIP switchover/failback. |
| `binlog_checksum` | Default | `CRC32` | Verified end-to-end by `segmentStreamTap`, the periodic verifier, and `mysqlbinlog --verify-binlog-checksum`. |
| `source.server_id` (task config) | **Must be unique** | Distinct `uint32` per task | Must not collide with primary, read replicas, or other binlog consumers (BinlogServer auto-derives `200000..1199999` from `task_id` when omitted). |
| Binlog retention on source | **Operational safety** | `>= 24–72 hours` | Must exceed worst-case network/worker outage or maintenance duration so reconnects never encounter MySQL `1236` (purged binlog). |
| `max_binlog_size` / scheduled `FLUSH BINARY LOGS` | Optional RPO tuning | e.g., `256M–512M` or flush every 5–15 min | Segments upload to S3 upon rotation (seal); periodic rotation bounds the unsealed local open-tail RPO if local `data_dir` disk is lost ([#530](https://github.com/Fanduzi/BinlogServer/issues/530)). |

---

## 3. Source & Meta TLS Configuration Reference (`internal/mysqltls`) / TLS 连接配置参考

Full specification: [`docs/adr/0012-connection-tls.md`](../../adr/0012-connection-tls.md) and [`internal/mysqltls/tls.go`](../../../internal/mysqltls/tls.go).

Both `source.tls` (per-task JSON/Console field) and `meta.tls` (process YAML / `BINLOG_SERVER_META_TLS_*` env vars) share the exact same 5 modes and enforce a minimum protocol version of **TLS 1.2** (`tls.VersionTLS12`):

| `mode` | Encrypted | Verifies CA Chain (`ca`) | Verifies Hostname (`server_name` or `host`) | Allowed Extra Keys |
| :--- | :---: | :---: | :---: | :--- |
| `disabled` (default) | No | No | No | None (any extra key rejected) |
| `preferred` | If server sets `CLIENT_SSL` | No | No | None (peeks greeting on same socket; zero `Aborted_connects`) |
| `required` | Yes (fails if unavailable) | No | No | Optional `cert` + `key` pair (mTLS) |
| `verify-ca` | Yes | **Yes** (`ca` required) | No | `ca` (required), optional `cert` + `key` |
| `verify-identity` | Yes | **Yes** (`ca` required) | **Yes** (`server_name` or `source.host`) | `ca` (required), optional `server_name`, `cert` + `key` |

Key operational behaviors:
- **Cluster worker mount requirement:** `source.tls.ca`, `cert`, and `key` are local filesystem paths validated by **worker** nodes when dialing—not by the control plane at task creation. Mount your cloud CA bundle at the exact same path on every worker (e.g., via Kubernetes ConfigMap/Secret volume or `/etc/binlog-server/certs/`).
- **No silent downgrade:** Certificate errors (`x509:`) on `verify-ca` / `verify-identity` fail fast (`FAILED` with `x509` text); `preferred` is vulnerable to active MITM stripping `CLIENT_SSL`, so production Cloud RDS deployments should use `verify-ca` or `verify-identity`.
- **Update preservation:** `PUT /api/tasks/{id}` that omits `source.tls` preserves the previously saved TLS block; pass `"tls": {"mode": "disabled"}` explicitly to clear it.
- **S3 TLS default:** `upload.use_ssl` defaults to `true` (HTTPS). Use `upload.tls.ca_file` for private-CA S3 endpoints, or set `upload.use_ssl: false` explicitly for plaintext HTTP MinIO/RGW.

---

## 4. Cloud Managed MySQL Practical Guides / 云托管 MySQL 实战接入指南

### 4.1 AWS RDS for MySQL & Amazon Aurora MySQL

#### 1. Prerequisites & Parameter Group
- **RDS for MySQL:** Enable automated backups (`backup_retention_period > 0`) to ensure `log_bin = ON`. In your DB Parameter Group, set `binlog_format = ROW`, `binlog_row_image = FULL`, `gtid_mode = ON`, and `enforce_gtid_consistency = ON`.
- **Aurora MySQL:** Binary logging is **`OFF` by default**! Create/attach a custom **DB Cluster Parameter Group**, set `binlog_format = ROW` (plus `gtid_mode = ON` and `enforce_gtid_consistency = ON`), and **reboot the Aurora DB cluster** so `log_bin` becomes `ON`.

#### 2. Configure Binlog Retention (Mandatory!)
AWS RDS and Aurora purge binary logs as soon as possible by default (`NULL`), which causes MySQL error `1236` on even brief reconnects. Set retention explicitly via AWS's stored procedure:

```sql
-- Retain local binlogs for 48 hours (RDS MySQL max: 168h; Aurora MySQL v2/v3 max: 2160h)
CALL mysql.rds_set_configuration('binlog retention hours', 48);
CALL mysql.rds_show_configuration();
```

#### 3. Create Minimal Replication Account

```sql
CREATE USER 'binlog_repl'@'%' IDENTIFIED BY '<strong-password>';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'binlog_repl'@'%';
FLUSH PRIVILEGES;
```

#### 4. Configure `source.tls` with AWS `global-bundle.pem`
Download the official AWS RDS CA bundle (`global-bundle.pem` or regional bundle) onto all worker hosts (for example `/etc/binlog-server/certs/rds-global-bundle.pem`) and create the task:

```bash
curl -fsS -X POST http://127.0.0.1:8080/api/tasks \
  -H "Authorization: Bearer ${TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "aws-prod-orders",
    "cluster_key": "aws-prod-orders",
    "source": {
      "host": "prod-orders.cluster-xxxxxxxxxxxx.us-east-1.rds.amazonaws.com",
      "port": 3306,
      "user": "binlog_repl",
      "password": "<strong-password>",
      "flavor": "mysql",
      "server_id": 300101,
      "semi_sync": false,
      "tls": {
        "mode": "verify-identity",
        "ca": "/etc/binlog-server/certs/rds-global-bundle.pem"
      }
    },
    "start": {
      "mode": "GTID",
      "gtid_set": "<initial-gtid-executed>"
    },
    "storage": {
      "retention_days": 30,
      "local_retention_days": 3,
      "bucket_retention_days": 30
    }
  }'
```

> **Tip when dialing via private IP / NLB / CNAME:** If `source.host` is an internal CNAME or IP whose name does not match the RDS certificate SAN, either set `"server_name": "prod-orders.cluster-xxxx.us-east-1.rds.amazonaws.com"` with `mode: "verify-identity"`, or use `mode: "verify-ca"`.

#### 5. Failover, Semi-Sync & Managed Caveats
- **Multi-AZ & Aurora failover endpoints:** Always point `source.host` at the **RDS DB instance endpoint** or **Aurora cluster writer endpoint** (never a reader endpoint or resolved IP). With `gtid_mode = ON` and `start.mode = GTID`, DNS cutover to a promoted primary with a new `server_uuid` triggers BinlogServer's GTID continuity check (`SOURCE_SWITCHOVER`, `outcome="continued"`), sealing the old segment and naming new files `{new_server_uuid}.{binlog}` automatically. Without GTID (`LATEST` / `FILE_POS`), a `server_uuid` change stops safely with `SOURCE_SWITCHOVER` instead of mixing streams.
- **Semi-sync:** Keep `"semi_sync": false`. Aurora replicates at the distributed storage layer and RDS Multi-AZ DB Clusters manage semi-sync internally; external binlog consumers should run asynchronously. (Even if enabled, BinlogServer probes `rpl_semi_sync_*_enabled` and falls back to async if absent.)
- **Leftover dump cleanup & no `SUPER`:** BinlogServer's cleanup only issues `KILL <id>` against its **own** replication user's `Binlog Dump` connection, which MySQL permits without `SUPER` or `mysql.rds_kill`.

---

### 4.2 Alibaba Cloud ApsaraDB RDS for MySQL / 阿里云 RDS MySQL

#### 1. Minimal Replication Account Grants
Create a dedicated **standard account (普通账号)** via the RDS Console (or from the high-privileged account) and grant only replication privileges—do not reuse the high-privileged account (高权限账号) for BinlogServer:

```sql
CREATE USER 'binlog_repl'@'%' IDENTIFIED BY '<strong-password>';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'binlog_repl'@'%';
FLUSH PRIVILEGES;
```

Alibaba Cloud RDS does not expose `root`/`SUPER`, and BinlogServer does not require them.

#### 2. Local Binlog Retention & Log Backup Caveats (Critical! / 重要避坑)
- Alibaba Cloud RDS rotates binlogs roughly at **512 MB** or **6 hours** and asynchronously backs them up to OSS.
- **Pitfall:** By default, local binlog retention can be `0` hours (purged shortly after OSS upload) or aggressively trimmed when instance storage utilization crosses the cleanup threshold (~70%–80%). Once local binlogs are purged, `COM_BINLOG_DUMP` cannot pull from RDS OSS log backups and fails with MySQL error `1236`.
- **Action:** In the RDS Console, go to **Backup and Restoration (备份恢复) -> Local Log Retention Policy (本地日志保留策略)** and set local binlog retention to at least **24–72 hours** (with adequate disk headroom / storage ratio) so BinlogServer can survive worker maintenance or transient network outages without hitting purged logs.

#### 3. SSL / TLS CA Configuration
- Enable SSL in **Data Security (数据安全性) -> SSL**, download the CA certificate archive, and extract the **`.pem`** file (do not use `.p7b` or `.jks`).
- Mount the `.pem` file on all workers and configure `source.tls`:

```json
"tls": {
  "mode": "verify-ca",
  "ca": "/etc/binlog-server/certs/aliyun-rds-ca.pem"
}
```

Use `"mode": "verify-identity"` with `"server_name"` matching the RDS SSL domain when strict hostname verification is required.
- **Certificate rotation warning:** Alibaba Cloud RDS cloud SSL certificates typically have a **1-year validity**. Track expiration dates and update the mounted PEM before rotating the RDS certificate (note that changing SSL settings on some RDS versions may briefly restart the instance).

#### 4. HA Switchover & VIP Behavior
- Point `source.host` directly at the **primary intranet endpoint / VIP**—do **not** route binlog dump traffic through a read/write splitting database proxy (数据库代理) unless verified to pass `COM_BINLOG_DUMP*` and `SHOW MASTER/BINARY LOG STATUS` directly to the primary.
- Enable `gtid_mode = ON` and start tasks with `start.mode = "GTID"` so primary/secondary VIP switchovers continue seamlessly across the new `server_uuid`.
- Keep `"semi_sync": false` (RDS manages primary-standby semi-sync internally).

---

### 4.3 Tencent Cloud TencentDB for MySQL (CDB) / 腾讯云 CDB MySQL

#### 1. Minimal Replication Account Grants
Create a dedicated replication user via Console or SQL:

```sql
CREATE USER 'binlog_repl'@'%' IDENTIFIED BY '<strong-password>';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'binlog_repl'@'%';
FLUSH PRIVILEGES;
```

Unlike snapshot-based CDC tools, BinlogServer does **not** need `SELECT` privileges on application tables.

#### 2. Local Binlog Retention Policy
- TencentDB for MySQL keeps binlogs permanently enabled (typically rotating around **256 MB** and uploading to COS). Standard dual/three-node instances commonly retain local binlogs for **120 hours** by default (configurable **6–168 hours**, or **120–168 hours** when disaster-recovery instances are attached), swept every 60 seconds by retention time and disk-usage limits.
- Configure via **Backup and Restoration (备份恢复) -> Local Binlog Settings (本地 Binlog 设置)** or API (`ModifyLocalBinlogConfig`). Ensure at least **24–72 hours** of local retention and keep instance disk utilization comfortably below the space-cleanup watermark.

#### 3. SSL / TLS Setup
- Enable SSL under **Instance Details / Database Connection (实例详情 / 数据库连接) -> SSL**, download the CA root certificate (`.pem`), mount it on all worker nodes, and configure `source.tls`:

```json
"tls": {
  "mode": "verify-ca",
  "ca": "/etc/binlog-server/certs/tencent-cdb-ca.pem"
}
```

Use `"mode": "verify-identity"` (with `"server_name"` when dialing an IP/VIP) when full SAN hostname verification is required.

#### 4. HA VIP Switchover & Network Migration Notes
- Point `source.host` directly at the **primary intranet VIP** (avoid RO endpoints or SQL-only read/write proxies).
- Enable `gtid_mode = ON` and use `start.mode = "GTID"` so dual-node / multi-node HA VIP failovers continue automatically across the promoted primary's `server_uuid`.
- **VPC / intranet IP change:** When changing an instance's VIP/subnet/VPC in TencentDB (where the old IP is retained for 24 hours by default), stop the task (`POST /api/tasks/{id}/stop`), update `source.host` (`PUT /api/tasks/{id}`), and restart (`POST /api/tasks/{id}/start`) before the old IP expires.
- Keep `"semi_sync": false` for external BinlogServer backup streams.

---

## 5. Cloud RDS Quick-Reference Summary / 云 RDS 配置速查表

| Dimension | AWS RDS / Aurora MySQL | Alibaba Cloud RDS MySQL | Tencent Cloud CDB MySQL |
| :--- | :--- | :--- | :--- |
| **Enable `log_bin` & `ROW`** | RDS: enable automated backups; Aurora: set `binlog_format=ROW` in Cluster Parameter Group + reboot | Enabled by default; verify `binlog_format=ROW` & `gtid_mode=ON` | Always enabled; verify `binlog_format=ROW` & `gtid_mode=ON` |
| **Local Binlog Retention** | Default `NULL` (immediate purge!) — **must run** `CALL mysql.rds_set_configuration('binlog retention hours', 48);` | Console -> 备份恢复 -> 本地日志保留策略 (`>= 24–72h`, avoid `0h` default & disk pressure) | Console -> 备份恢复 -> 本地 Binlog 设置 or `ModifyLocalBinlogConfig` (`>= 24–72h`, default ~120h) |
| **Required Grants** | `REPLICATION SLAVE, REPLICATION CLIENT ON *.*` | `REPLICATION SLAVE, REPLICATION CLIENT ON *.*` (dedicated standard account) | `REPLICATION SLAVE, REPLICATION CLIENT ON *.*` (no `SELECT` needed) |
| **TLS CA Bundle** | `global-bundle.pem` (`verify-identity` or `verify-ca`) | Console SSL `.pem` (`verify-ca`/`verify-identity`; watch 1-yr cert expiry) | Console SSL `.pem` (`verify-ca`/`verify-identity`) |
| **Endpoint for HA Failover** | RDS instance endpoint / Aurora cluster **writer** endpoint + `GTID` mode | Primary intranet endpoint / VIP (bypass R/W proxy) + `GTID` mode | Primary intranet VIP (bypass R/W proxy) + `GTID` mode |
| **`source.semi_sync`** | `false` | `false` | `false` |

See also: [Deployment Guide](deployment.md) · [Configuration Reference](configuration.md) · [Troubleshooting Runbook](troubleshooting.md) · [API Reference](../reference/api.md) · [Benchmark & Scale Report](../reference/benchmarks.md)
