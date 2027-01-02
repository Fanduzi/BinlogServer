<div align="center">
  <div style="display:inline-block; text-align:left;">
    <pre>
 ____                  ___                       ____
/\  _`\    __         /\_ \                     /\  _`\
\ \ \L\ \ /\_\    ___ \//\ \     ___      __    \ \,\L\_\     __   _ __   __  __     __   _ __
 \ \  _ <'\/\ \ /' _ `\ \ \ \   / __`\  /'_ `\   \/_\__ \   /'__`\/\`'__\/\ \/\ \  /'__`\/\`'__\
  \ \ \L\ \\ \ \/\ \/\ \ \_\ \_/\ \L\ \/\ \L\ \    /\ \L\ \/\  __/\ \ \/ \ \ \_/ |/\  __/\ \ \/
   \ \____/ \ \_\ \_\ \_\/\____\ \____/\ \____ \   \ `\____\ \____\\ \_\  \ \___/ \ \____\\ \_\
    \/___/   \/_/\/_/\/_/\/____/\/___/  \/___L\ \   \/_____/\/____/ \/_/   \/__/   \/____/ \/_/
                                          /\____/
                                          \_/__/
    </pre>
  </div>
</div>

<div align="center">

# BinlogServer

[![Release](https://img.shields.io/github/v/release/Fanduzi/BinlogServer?display_name=tag)](https://github.com/Fanduzi/BinlogServer/releases)
![Platform](https://img.shields.io/badge/platform-darwin%20amd64%20%7C%20darwin%20arm64%20%7C%20linux%20amd64%20%7C%20linux%20arm64-blue)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

[![English](https://img.shields.io/badge/docs-English-blue.svg)](README.md)
[![中文](https://img.shields.io/badge/docs-中文-inactive.svg)](README_ZH.md)
[![Changelog](https://img.shields.io/badge/docs-Changelog-informational.svg)](CHANGELOG.md)
[![Security](https://img.shields.io/badge/docs-Security-critical.svg)](SECURITY.md)

[3-Minute Quick Start](#3-minute-quick-start) · [Benchmarks](docs/guide/reference/benchmarks.md) · [Compatibility & Cloud RDS](docs/guide/admin/compatibility-and-cloud-rds.md) · [Helm Chart](deploy/helm/binlog-server/README.md) · [Grafana Dashboard](deploy/grafana/README.md) · [Documentation Index](docs/guide/README.md)

</div>

**BinlogServer** is a centralized MySQL & MariaDB binlog continuous backup and point-in-time recovery (PITR) control plane built for database reliability teams. It streams binary logs into durable local segments (`fsync`/`fdatasync` before checkpoint), coordinates multi-node HA failover via distributed leases, archives asynchronously to S3-compatible storage, verifies chain integrity continuously, and ships an embedded Web Console, REST/Swagger API, Kubernetes Helm chart, and Prometheus/Grafana observability out of the box.

---

## Why BinlogServer?

Most production MySQL binlog backups still rely on fragile `mysqlbinlog --raw` cron wrappers, untracked checkpoint drift, and synchronous upload scripts that halt replication whenever object storage hiccups—leaving silent recovery gaps discovered only during an incident.

BinlogServer replaces ad-hoc scripts with an observable, verifiable backup control plane:
- **Zero phantom progress:** Checkpoints and semi-sync ACKs advance strictly after durable disk flush (`fdatasync(2)` on Linux, `fsync` elsewhere).
- **Decoupled S3 archiving:** S3/MinIO rate limits or outages never stall local replication capture; expired unuploaded segments are never purged locally when a metadata catalog is active.
- **Zero-silent-failure assurance:** Seven continuous backup-chain invariants (`I1–I7`), persistent findings, periodic local+object SHA-256 verification (including `STOPPED` tasks in cluster mode), and optional automated restore drills turn silent corruption into immediate alerts.
- **One-step PITR & operator clarity:** Embedded Web Console (with Restore-Plan Wizard, `GTID_HOLE` alert waive/un-waive, and `source.tls` configuration), Swagger API, Prometheus `/metrics`, and Grafana dashboard.

### Live Console Preview

![Console overview](docs/images/console-dashboard.png)
*Console Dashboard: Real-time replication lag, worker lease ownership, health badges, and task state classification.*

![Task detail](docs/images/task-detail.png)
*Task Detail: GTID / file-pos coordinates, source-switchover chain, recovery window, restore-plan wizard, and upload retry.*

![Swagger API](docs/images/swagger.png)
*Swagger Explorer: Complete OpenAPI specification for CMDB automation and programmatic orchestration.*

---

## Key Capabilities & Guarantees

| Pillar | Implemented Architecture | Why DBAs Trust It |
| :--- | :--- | :--- |
| **High-Throughput Durable Data Plane** | Direct `rawDumpSyncer` wire reader, Linux `fdatasync(2)` group commit (`4 MiB` / `5 ms`), batched semi-sync ACK waves, write-time `segmentStreamTap`, `O(1)` `.seal-gtids-v1` journal. | Sustains high TPS with flat memory/fd/goroutines while preserving `checkpoint <= fsync`. Verified in 24h fault-injected soak (**525+ TPS**, **51 faults**, **≤80s** max recovery lag, **100% GTID match**). See [Benchmarks](docs/guide/reference/benchmarks.md). |
| **Cluster HA & Lease Ownership (ADR 0011)** | Distributed MySQL leases with data-plane epoch write fencing, `per_node` (no shared FS required) and `shared` storage topologies, bounded `META_LOCK_STALLED` detection, automatic VIP switchover & `A→B→A` failback. | Eliminates split-brain dumpers on the same source. Automatic takeover on worker crash or `SIGSTOP`; VIP failover continues seamlessly under GTID without mixing servers. |
| **Cluster + Standalone PITR Coverage & Restore-Plan** | `/api/tasks/{id}/coverage`, cross-task `/api/coverage`, `/api/tasks/{id}/restore-plan` with prechecks, Console Restore-Plan Wizard, `stop_datetime` / `stop_gtid` / `start_gtid_set` replay & tar archive download. | Works in both standalone and cluster (`shared` + `per_node`, explicitly flagging any unuploaded local worker tail). No silent 200-file truncation. |
| **Continuous Verification & Zero Silent Failures (ADR 0009)** | Always-on health evaluator, persistent `task_findings`, periodic local+object SHA-256 verifier (active + `STOPPED` cluster tasks), `GTID_HOLE` alert waive/un-waive, optional restore drills (`verify.drill_dsn`). | Missing local files, deleted/corrupted S3 objects, GTID holes, and stalled dumps immediately surface in Console Alerts, `/api/health` (`503`), Prometheus metrics, and webhooks. |
| **End-to-End TLS & Fail-Closed Security (ADR 0012)** | `source.tls` (API + Console) and `meta.tls` (`disabled`/`preferred`/`required`/`verify-ca`/`verify-identity`), S3 HTTPS by default (`upload.use_ssl: true`, `upload.tls.ca_file`), AES-256-GCM encryption (`binlog-server config encrypt`), fail-closed non-loopback auth & `PRODUCTION=true` enforcement. | Least-privilege source grants (`REPLICATION SLAVE, REPLICATION CLIENT` only—no `SUPER` or `SELECT`). Protects credentials at rest (`enc:aes256:`) and in transit across self-hosted and Cloud RDS sources. |
| **Cloud-Native Packaging & Observability** | Multi-arch Docker image & Compose stacks (single-node, HA cluster, 1-command sandbox), official Kubernetes Helm Chart (`deploy/helm/binlog-server/`), code-verified Grafana Dashboard, `promtool`-tested Prometheus alert rules, OTel tracing, and webhook notifications. | Fast evaluation in 3 minutes; production-ready K8s `StatefulSet`/`Deployment`, `ServiceMonitor`, `PrometheusRule`, and Grafana panels out of the box. |

---

## How BinlogServer Compares

Factual comparison grounded strictly in implemented BinlogServer capabilities vs typical DIY `mysqlbinlog --raw` + cron/script pipelines:

| Capability | BinlogServer | `mysqlbinlog --raw` + Cron / Custom Scripts |
| :--- | :--- | :--- |
| **Durable checkpointing** | Persists checkpoints strictly after `fdatasync(2)`/`fsync`; automatic crash & open-tail reconciliation. | File-based or ad-hoc tracking; risk of partial tails or skipped positions after crash. |
| **Cluster HA & split-brain fence** | MySQL lease ownership + epoch write fence (`per_node` or `shared` storage); automatic takeover. | Single-host daemon or external pacemaker/cron scripts without data-plane fencing. |
| **Object storage archiving** | Asynchronous S3/MinIO multipart upload, native SHA-256 check, auto retry, split local/bucket retention. | Custom sync scripts; S3 errors often stall capture or silently drop failed uploads. |
| **VIP failover & `A→B→A` failback** | Automatic GTID-verified continuation with `{server_uuid}` / `{server_uuid}~{n}` stint naming; fails closed if inconsistent. | Manual restart; high risk of filename collisions (`mysql-bin.000001`) overwriting old primary files. |
| **Continuous integrity verification** | 7 chain invariants, periodic local+S3 SHA-256 verifier (including `STOPPED` tasks), persistent findings, optional restore drills. | Manual spot checks; corrupt or missing archived files often go unnoticed until restore. |
| **Point-in-time recovery (PITR)** | `/coverage`, `/restore-plan` with prechecks, Console Wizard, `stop_gtid` / `start_gtid_set`, tar bundle download. | Manual file inspection and hand-assembled `mysqlbinlog` commands under incident pressure. |
| **Security & Cloud RDS readiness** | Fail-closed auth, AES-256-GCM encrypted secrets, `source.tls` (`verify-ca`/`verify-identity`), least-privilege grants. | Often relies on plaintext `.my.cnf` files and ad-hoc TLS flags per host. |

---

## 3-Minute Quick Start

Pick the fastest path for your environment. All paths support MySQL 5.7 / 8.0 / 8.4 LTS, Percona Server 5.7 / 8.0, MariaDB 10.3+ (11.4 restored in CI; requires `"flavor":"mariadb"`), and managed Cloud RDS (see [Compatibility & Cloud RDS Guide](docs/guide/admin/compatibility-and-cloud-rds.md)).

### Option A: One-Command Local Sandbox (Zero Prerequisites)

Try BinlogServer immediately with a bundled GTID MySQL 8.4 source, dedicated metadata MySQL, MinIO, Prometheus (with alert rules), and pre-provisioned Grafana dashboard—no `.env` or external database required:

```bash
docker compose -f deploy/docker/docker-compose.demo.yml up -d
```

- **Web Console:** `http://127.0.0.1:8080/ui/` (Bearer token: `demo-binlog-server-token`)
- **Grafana Dashboard:** `http://127.0.0.1:3000/` (anonymous Viewer enabled; admin `admin`/`admin`)
- **MinIO Console:** `http://127.0.0.1:9001/` (`minioadmin`/`minioadmin`)
- Full walkthrough & teardown commands: [`deploy/docker/README.md`](deploy/docker/README.md).

### Option B: Docker Compose (Single-Node or HA Cluster)

Run BinlogServer with an isolated `meta-mysql` container and automatic `./migrate up`:

```bash
cp .env.example .env   # set strong passwords, 32-byte encryption key, and bearer token
docker compose up -d
```

For a multi-node HA cluster (`control-plane` + 2 workers + `meta-mysql`):

```bash
docker compose --env-file .env -f deploy/docker/docker-compose.cluster.yml up -d
```

See [`deploy/docker/README.md`](deploy/docker/README.md) for GHCR image details, host MySQL connectivity (`host.docker.internal`), and S3 setup.

### Option C: Kubernetes Helm Chart

Deploy hardened non-root workloads in `standalone` or `cluster` HA mode (`per_node` or `shared` PVC) with pre-upgrade migration hooks, `ServiceMonitor`, and `PrometheusRule`:

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server --create-namespace \
  --set mode=cluster \
  --set secrets.existingSecret=binlog-server-secrets
```

Full secret creation, values reference, and monitoring setup: [`deploy/helm/binlog-server/README.md`](deploy/helm/binlog-server/README.md).

### Option D: Download, verify, and unpack v1.1.0

Deploy official static binaries (`CGO_ENABLED=0`) without needing Go or Docker:

```bash
VER=1.1.0
OS=linux          # linux | darwin
ARCH=amd64        # amd64 | arm64

curl -fsSL -O "https://github.com/Fanduzi/BinlogServer/releases/download/v${VER}/binlog-server_${VER}_${OS}_${ARCH}.tar.gz"
curl -fsSL -O "https://github.com/Fanduzi/BinlogServer/releases/download/v${VER}/checksums.txt"
sha256sum -c checksums.txt --ignore-missing

tar -xzf "binlog-server_${VER}_${OS}_${ARCH}.tar.gz"
cd "binlog-server_${VER}_${OS}_${ARCH}"
```

Verify archive integrity against the `checksums.txt` attached to the `v1.1.0` GitHub Release. Each tarball bundles `binlog-server`, `migrate`, `migrations/`, `config.example.yaml`, `config.production.example.yaml`, `docs/guide/`, `docs/security.md`, `docs/releases/`, and `scripts/adopt-leftovers.sh`.

### Local Loopback Verification & First Task (Binary)

A standalone process without `meta_dsn` persists encrypted tasks in `{data_dir}/.tasks.enc`. Generate a task key first (keep it outside `data_dir`; see [docs/security.md](docs/security.md)):

```bash
./binlog-server task-key generate --out ./task.key
export BINLOG_SERVER_STANDALONE_TASK_KEY_FILE="$PWD/task.key"
export BINLOG_SERVER_LISTEN_ADDR=127.0.0.1:8080
export BINLOG_SERVER_DATA_DIR=./data
./binlog-server
```

Verify health, create a task, and start replication:

```bash
curl -fsS http://127.0.0.1:8080/healthz      # ok
curl -fsS http://127.0.0.1:8080/api/health   # {"status":"ok",...}

TASK_ID=$(curl -fsS -X POST http://127.0.0.1:8080/api/tasks \
  -H 'Content-Type: application/json' \
  -d '{
    "name": "prod-mysql-01",
    "cluster_key": "prod-cluster-main",
    "source": {
      "host": "192.168.1.50",
      "port": 3306,
      "user": "repl",
      "password": "your_repl_password",
      "flavor": "mysql"
    },
    "start": { "mode": "LATEST" },
    "storage": { "retention_days": 7 }
  }' | jq -r '.id')

curl -i -X POST "http://127.0.0.1:8080/api/tasks/${TASK_ID}/start"
```

Open the Web Console at `http://127.0.0.1:8080/ui/` or Swagger UI at `http://127.0.0.1:8080/swagger/index.html`. Stop a running task before changing `source`, `start`, `storage`, or `cluster_key` via `PUT /api/tasks/{id}`.

---

## Deployment Topologies & Production Baseline

| Topology | When to Choose | Storage & Metadata |
| :--- | :--- | :--- |
| **Standalone (no `meta_dsn`)** | Local evaluation or single-host backup with encrypted `.tasks.enc` | Local `data_dir` + `standalone.task_key_file` |
| **Standalone + `meta_dsn`** | Single-host production with durable catalog & split retention | Local `data_dir` + dedicated metadata MySQL |
| **Control Plane + Worker Pool (Recommended)** | Production multi-node HA across dozens/hundreds of sources | Stateless `control-plane` + `worker` pool (`cluster.storage: per_node` default or `shared`) + dedicated metadata MySQL |
| **All-in-One Cluster (`cluster.role: all-in-one`)** | Compact 2–3 node HA clusters | Combined API + worker per node + dedicated metadata MySQL |

### Production Checklist

1. **Fail-Closed Auth & Encryption:** Any non-loopback bind mandates `api.auth.enabled: true`, `protect_api: true`, and `protect_metrics: true`. Setting `PRODUCTION=true` refuses startup without a 32-byte `--encryption-key` (`openssl rand -hex 16`), which encrypts `backup_tasks.source_json` passwords with AES-256-GCM (`enc:aes256:`); encrypt YAML secrets via `binlog-server config encrypt`. Use `/healthz` (unauthenticated) for liveness/readiness probes—never `/api/health` (returns `503` on any open `CRITICAL` finding). See [docs/security.md](docs/security.md).
2. **Metadata Isolation & Schema Floor:** Never point a backup task at the `meta_dsn` instance (strictly rejected). Run `./migrate up --dsn "$META_DSN" --path ./migrations` before startup (`minRequiredSchemaVersion = 11`; additive `000012_perf_indexes` recommended). `GRANT ALL ON binlog_server_meta.*` is sufficient for migrations, leases, and ADR 0011 session-timeout lock detection—no `SUPER` or `PROCESS` needed. See [Deployment Guide](docs/guide/admin/deployment.md) and [ADR 0011 PR-2](docs/releases/adr-0011-pr2.md).
3. **Least-Privilege Source Grants & TLS:** Grant only `REPLICATION SLAVE, REPLICATION CLIENT ON *.*` on source instances; set `"flavor": "mariadb"` for MariaDB sources. Configure `source.tls` (`verify-ca` / `verify-identity`) and `meta.tls` per [Compatibility & Cloud RDS Guide](docs/guide/admin/compatibility-and-cloud-rds.md).
4. **Decoupled S3 Archiving, Split Retention & RPO:** `upload.use_ssl` defaults to `true` (HTTPS; set `false` explicitly for plaintext HTTP MinIO/RGW). Configure independent `storage.local_retention_days` and `storage.bucket_retention_days` when using object storage + `meta_dsn`; expired unuploaded local segments are protected from purge (`RETENTION_SKIPPED_NOT_UPLOADED`). To bound RPO if a local `data_dir` disk is lost before segment rotation ([#530](https://github.com/Fanduzi/BinlogServer/issues/530)), schedule `FLUSH BINARY LOGS` (e.g., every 5–15 min) or tune `max_binlog_size`.
5. **PITR Coverage, Restore-Plan & Replay:** Inspect `/window` and `/coverage`, build prechecked recovery bundles via `/restore-plan` or the Console Restore-Plan Wizard, and download segments/tarballs via `/replay` (`stop_datetime`, `stop_gtid`, `start_gtid_set`) and `/replay/archive`. See [API Reference](docs/guide/reference/api.md) and [Deployment Guide §8](docs/guide/admin/deployment.md#replay-local-segments-en).
6. **Production Baseline & Observability:** Start from [`config.production.example.yaml`](config.production.example.yaml), deploy [`deploy/prometheus/binlog-server-alerts.yml`](deploy/prometheus/binlog-server-alerts.yml), and import [`deploy/grafana/binlog-server-dashboard.json`](deploy/grafana/README.md).

---

## Upgrading

Latest release: `v1.1.0`. In-place upgrade from the previous release; adds cluster PITR coverage/restore-plan, STOPPED verify, Console Wizard/TLS/waive, Helm chart, Grafana dashboard, and `config encrypt`.

Before upgrading, read every note between your version and the latest release in the [upgrade guide](docs/guide/admin/upgrade.md); when a release has a migration, run `./migrate up` with the new `migrate` before you start it. Full detail is in the [release notes](docs/releases/) and the [CHANGELOG](CHANGELOG.md).

---

## Architecture

```text
  MySQL / Percona / MariaDB / Cloud RDS (REPLICATION SLAVE, REPLICATION CLIENT + optional TLS)
                                    │  COM_BINLOG_DUMP* (rawDumpSyncer + group commit fdatasync)
                                    ▼
  ┌─────────────────────────────────────────────────────────────────────┐
  │  Worker Pool (cluster.role: worker / all-in-one)                    │
  │  • Durable local segments (.open.eN -> sealed) + .seal-gtids-v1     │
  │  • Lease-fenced ownership + periodic local/S3 SHA-256 verifier      │
  └──────────┬───────────────────────────────────┬──────────────────────┘
             │ Async S3 multipart + SHA-256      │ Leases, checkpoints, catalog, findings
             ▼                                   ▼
   S3 / MinIO Object Storage           Dedicated Metadata MySQL (schema 11+)
                                                 ▲
                                                 │ REST API, Console /ui/, Swagger, /coverage, /restore-plan
  ┌──────────────────────────────────────────────┴──────────────────────┐
  │  Control Plane (cluster.role: control-plane)                        │
  │  • Task lifecycle (desired_run / spec_revision) + Health & Alerts   │
  └──────────────────────────┬──────────────────────────────────────────┘
                             ▼
            Prometheus /metrics + Alert Rules + Grafana Dashboard + Webhook
```

In metadata mode, `backup_tasks.desired_run` and `spec_revision` express operator intent; workers reconcile dump sessions against exclusive leases, record `STOPPED` strictly after `Close()` returns, and track unconfirmed dump teardowns via `pending_dump_cleanup` until `KILL` succeeds. Binaries require **schema 11** (`000011_cluster_ownership`; optional additive `000012_perf_indexes` recommended).

### Modules

| Module | Responsibility | Entry |
| :--- | :--- | :--- |
| `cmd` | Top-level service startup and migration commands | [cmd/README.md](cmd/README.md) |
| `internal/api` | HTTP routes, request validation, Swagger, metrics, tracing hooks | [internal/api/README.md](internal/api/README.md) |
| `internal/app` | Runtime assembly and role lifecycle orchestration | [internal/app/README.md](internal/app/README.md) |
| `internal/assurance` | Backup chain invariants (`I1–I7`), verifier pure checks, coverage & restore-plan engine | [internal/assurance/README.md](internal/assurance/README.md) |
| `internal/binlog` | Durable local segment writing (`fdatasync`), `.seal-gtids-v1` index, checkpoint helpers | [internal/binlog/README.md](internal/binlog/README.md) |
| `internal/config` | YAML and environment-based configuration loading & validation | [internal/config/README.md](internal/config/README.md) |
| `internal/logging` | Zap + lumberjack structured logging and rotation | [internal/logging/README.md](internal/logging/README.md) |
| `internal/meta` | Metadata MySQL storage, schema checks, ADR 0011 session timeouts & leases | [internal/meta/README.md](internal/meta/README.md) |
| `internal/mysqltls` | TLS modes for source replication and metadata connections (ADR 0012) | [internal/mysqltls/README.md](internal/mysqltls/README.md) |
| `internal/notify` | Generic JSON webhook delivery for health transitions and CRITICAL findings | [internal/notify/README.md](internal/notify/README.md) |
| `internal/ownership` | Task-ownership state transition model & safety invariants (ADR 0011) | [internal/ownership/README.md](internal/ownership/README.md) |
| `internal/replication` | Direct wire dump reader (`rawDumpSyncer`), group commit, VIP switchover, stream tap | [internal/replication/README.md](internal/replication/README.md) |
| `internal/tasks` | Task state machine, scheduling, verifier & restore-drill orchestration | [internal/tasks/README.md](internal/tasks/README.md) |
| `internal/ui` | Embedded Web Console static asset serving (`/ui/`) | [internal/ui/README.md](internal/ui/README.md) |
| `internal/upload` | S3-compatible concurrent multipart upload, checksum verification & purge | [internal/upload/README.md](internal/upload/README.md) |
| `scripts` | Build helpers, release packaging, adoption & E2E suites | [scripts/README.md](scripts/README.md) |
| `console` | React + TypeScript + shadcn/ui source for the embedded Console | [console/README.md](console/README.md) |

---

## Documentation & Adoption Guides

| Topic | Documentation Entry |
| :--- | :--- |
| Documentation Index & Learning Paths | [docs/guide/README.md](docs/guide/README.md) |
| Benchmark & Scale Report (H1 24h Soak & `smoke-scale`) | [docs/guide/reference/benchmarks.md](docs/guide/reference/benchmarks.md) |
| Compatibility Matrix & Cloud RDS Guide (AWS / Alibaba / Tencent) | [docs/guide/admin/compatibility-and-cloud-rds.md](docs/guide/admin/compatibility-and-cloud-rds.md) |
| Full Deployment & Replay Guide | [docs/guide/admin/deployment.md](docs/guide/admin/deployment.md) |
| Configuration Reference | [docs/guide/admin/configuration.md](docs/guide/admin/configuration.md) |
| REST API Reference | [docs/guide/reference/api.md](docs/guide/reference/api.md) |
| Troubleshooting & CRITICAL Finding Runbooks | [docs/guide/admin/troubleshooting.md](docs/guide/admin/troubleshooting.md) |
| Upgrade Guide | [docs/guide/admin/upgrade.md](docs/guide/admin/upgrade.md) |
| Observability, Metrics & Alerting | [docs/guide/admin/observability.md](docs/guide/admin/observability.md) |
| Docker Compose & Local Sandbox Demo | [deploy/docker/README.md](deploy/docker/README.md) |
| Kubernetes Helm Chart | [deploy/helm/binlog-server/README.md](deploy/helm/binlog-server/README.md) |
| Grafana Dashboard | [deploy/grafana/README.md](deploy/grafana/README.md) |
| Production Readiness Checklist | [docs/production-readiness.md](docs/production-readiness.md) |
| Security Guide & Policy | [docs/security.md](docs/security.md) · [SECURITY.md](SECURITY.md) |
| Release History | [CHANGELOG.md](CHANGELOG.md) |

---

## Source Build &amp; Verification

Building from source requires Go `1.26.12+`. Docker is required only for automated E2E tests.

```bash
# Compile local binaries (with embedded Console)
make build

# Compile Linux static binaries (CGO_ENABLED=0)
make build-linux

# Run unit tests and vetting
go test ./...
go vet ./...

# Run fast automated E2E suite (requires Docker)
make e2e-quick
```
