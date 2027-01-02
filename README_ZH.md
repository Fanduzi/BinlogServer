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

[![English](https://img.shields.io/badge/docs-English-inactive.svg)](README.md)
[![中文](https://img.shields.io/badge/docs-中文-blue.svg)](README_ZH.md)
[![更新日志](https://img.shields.io/badge/docs-更新日志-informational.svg)](CHANGELOG.md)
[![安全策略](https://img.shields.io/badge/docs-安全策略-critical.svg)](SECURITY.md)

[3 分钟快速上手](#3-分钟快速上手) · [性能基准与规模报告](docs/guide/reference/benchmarks.md) · [兼容性矩阵与云 RDS 指南](docs/guide/admin/compatibility-and-cloud-rds.md) · [Helm Chart](deploy/helm/binlog-server/README.md) · [Grafana 仪表盘](deploy/grafana/README.md) · [完整文档索引](docs/guide/README.md)

</div>

**BinlogServer** 是面向数据库可靠性与 DBA 团队打造的**集中式 MySQL / MariaDB Binlog 持续备份与时间点恢复（PITR）控制平面**。它以 `fsync`/`fdatasync` 强一致检查点拉取并落盘 binlog 流，通过分布式租约实现多节点高可用自动接管，提供解耦的 S3 异步归档、全链路完整性持续巡检，并开箱自带内嵌 Web 控制台、REST/Swagger API、Kubernetes Helm Chart 以及 Prometheus/Grafana 可观测套件。

---

## 为什么选择 BinlogServer？

在许多生产环境中，MySQL binlog 备份仍停留在脆弱的 `mysqlbinlog --raw` + Crontab 散装脚本阶段：缺乏位点一致性校验，对象存储抖动会反压阻断拉流，备份缺口与对象损坏往往直到真正需要恢复时才被发现。

BinlogServer 将 binlog 持续备份收敛为可验证、可观测的标准控制面基础设施：
- **零虚假进度：** Checkpoint 位点与半同步 ACK 严格在本地可靠刷盘（Linux `fdatasync(2)` / 跨平台 `fsync`）后才推进。
- **解耦异步归档：** S3 / MinIO 限流或中断绝不阻断本地核心拉流；启用元数据库目录时，保留期清理绝不会误删尚未上传校验成功的过期本地段。
- **零静默故障保障：** 七条备份链不变量（`I1–I7`）、持久化 `task_findings` 告警结论、周期性本地+对象 SHA-256 巡检（含集群 `STOPPED` 任务）以及可选自动还原演练，把静默损坏转化为即时告警。
- **一站式 PITR 与运维体验：** 内嵌 Web 控制台（含还原计划向导、`GTID_HOLE` 告警豁免与 `source.tls` 配置）、Swagger API、Prometheus `/metrics` 与官方 Grafana 仪表盘。

### 控制台与运维界面预览

![控制台任务列表](docs/images/console-dashboard.png)
*控制台概览：实时展示所有源实例的复制延迟、Worker 租约归属、健康状态徽标与任务状态分布。*

![任务详情](docs/images/task-detail.png)
*任务详情抽屉：精确查看 GTID / File-Pos 位点、源切换链、可恢复时间窗口、还原计划向导及一键补传。*

![Swagger 文档](docs/images/swagger.png)
*Swagger API 浏览器：完整的 OpenAPI 规范，便于对接内部 CMDB 与自动化运维平台。*

---

## 核心能力与架构保证

| 能力维度 | 底层工程实现 | 为什么 DBA 能放心上线 |
| :--- | :--- | :--- |
| **高吞吐强一致数据面** | `rawDumpSyncer` 直读拉流、Linux `fdatasync(2)` 组提交（`4 MiB` / `5 ms`）、半同步批量 ACK、写时单遍 `segmentStreamTap`、`O(1)` `.seal-gtids-v1` 封存索引。 | 严格保证 `checkpoint <= fsync` 的同时支撑高 TPS 持续写入，内存/fd/goroutine 平稳。已通过 24h 全故障浸泡验收（**525+ TPS**、**51 次故障注入**、最大恢复延迟 **≤80s**、**100% GTID 一致**），详见 [性能基准报告](docs/guide/reference/benchmarks.md)。 |
| **集群高可用与租约所有权（ADR 0011）** | 基于独立元数据库的分布式行级租约与数据面 epoch 写栅栏，支持 `per_node`（默认，无需共享存储）与 `shared` 拓扑、`META_LOCK_STALLED` 有界锁检测、VIP 自动切主与 `A→B→A` 回切。 | 杜绝同一源库出现多条并发拉流脑裂；Worker 宕机或 `SIGSTOP` 自动安全接管；GTID 源 VIP 切主无缝续拉，绝不混写不同源库字节。 |
| **集群 + 单机 PITR 覆盖与还原计划** | `/api/tasks/{id}/coverage`、跨任务 `/api/coverage`、带自动预检的 `/api/tasks/{id}/restore-plan`、Console 还原计划向导、`stop_datetime` / `stop_gtid` / `start_gtid_set` 回放与 tar 打包下载。 | 同时覆盖单机与集群（`shared` 与 `per_node`，对未上传本地尾段显式标注断点与告警），不再静默截断 200 段。 |
| **持续巡检与零静默失败（ADR 0009）** | 恒运行健康评估器、持久化 `task_findings`、周期性本地+对象 SHA-256 巡检（覆盖活动任务与集群 `STOPPED` 任务）、`GTID_HOLE` 告警豁免/取消豁免、可选自动还原演练（`verify.drill_dsn`）。 | 缺失本地文件、S3 对象被删或篡改、GTID 空洞、半开连接卡死均会在控制台、`/api/health`（`503`）、Prometheus 指标与 Webhook 即时暴露。 |
| **端到端 TLS 与 Fail-Closed 安全（ADR 0012）** | `source.tls`（API + 控制台）与 `meta.tls`（`disabled`/`preferred`/`required`/`verify-ca`/`verify-identity`）、S3 默认 HTTPS（`upload.use_ssl: true`、`upload.tls.ca_file`）、AES-256-GCM 密文存储（`binlog-server config encrypt`）、非 Loopback 强鉴权与 `PRODUCTION=true` 门禁。 | 源库仅需最小复制权限（`REPLICATION SLAVE, REPLICATION CLIENT`，无需 `SUPER` 或 `SELECT`）；全链路凭据静态加密（`enc:aes256:`）与传输加密，适配自建库与各大云 RDS。 |
| **云原生交付与开箱可观测** | 多架构 Docker 镜像与三套 Compose 编排（单节点、高可用集群、一键本地沙盒）、官方 Kubernetes Helm Chart（`deploy/helm/binlog-server/`）、代码强校验 Grafana 仪表盘、`promtool` 校验告警规则、OTel Tracing 与通用 Webhook。 | 3 分钟完成本地全链路体验；生产可直接落地 K8s `StatefulSet`/`Deployment`、`ServiceMonitor`、`PrometheusRule` 与 Grafana 看板。 |

---

## 与常见方案对比

以下对比严格基于 BinlogServer 已实现的工程能力与常见的 `mysqlbinlog --raw` + Crontab 散装脚本方案：

| 对比维度 | BinlogServer | `mysqlbinlog --raw` + Cron / 自研脚本 |
| :--- | :--- | :--- |
| **检查点强一致性** | 严格在 `fdatasync(2)`/`fsync` 后推进位点，重启自动完成 open 尾段对账与未提交事务截断。 | 依赖脚本状态文件或人工追踪，崩溃后容易出现半截事务或位点漂移。 |
| **集群高可用与防脑裂** | 元库分布式租约 + 数据面 epoch 写栅栏（支持 `per_node` 与 `shared`），节点故障自动接管。 | 单机守护进程或外部脚本拉起，缺少数据面写栅栏，容易产生重复拉流或覆盖。 |
| **对象存储归档与保留** | 异步 S3/MinIO 并发分片上传、原生 SHA-256 校验、自动后台补传、本地/桶双保留期且保护未上传段。 | 自写上传脚本，对象存储异常易阻塞拉流或导致上传失败文件被定时清理误删。 |
| **VIP 切主与 `A→B→A` 回切** | GTID 连续性自动校验续拉，按 `{server_uuid}` / `{server_uuid}~{n}` 分段命名防冲突；不满足条件则 fail-closed 停机。 | 需人工介入重启，新旧主库同名文件（如 `mysql-bin.000001`）极易互相覆盖。 |
| **备份完整性持续巡检** | 7 条链不变量、周期性本地+对象 SHA-256 校验（含 `STOPPED` 任务）、持久化告警与可选还原演练。 | 依赖人工抽查，归档损坏或生命周期误删往往直到恢复演练才暴露。 |
| **时间点恢复（PITR）** | `/coverage` 覆盖反查、`/restore-plan` 自动预检、Console 还原向导、`stop_gtid` / `start_gtid_set` 与 tar 打包。 | 事故现场手工翻找 binlog 文件并手工拼装 `mysqlbinlog` 命令，易出错。 |
| **安全合规与云 RDS 适配** | Fail-closed 鉴权、AES-256-GCM 凭据加密、`source.tls`（`verify-ca`/`verify-identity`）与最小权限集。 | 常以明文 `.my.cnf` 存放密码，缺乏统一的 TLS 校验证书与密文治理。 |

---

## 3 分钟快速上手

选择最适合你当前环境的部署方式。支持 MySQL 5.7 / 8.0 / 8.4 LTS、Percona Server 5.7 / 8.0、MariaDB 10.3+（CI 在 11.4 验证还原；必须配置 `"flavor":"mariadb"`）以及主流云托管 RDS（详见 [兼容性矩阵与云 RDS 实战指南](docs/guide/admin/compatibility-and-cloud-rds.md)）。

### 方式 A：一键本地全链路沙盒（零前置依赖）

无需准备 `.env`、源库或对象存储，一条命令拉起 GTID MySQL 8.4 源库、专用元库 MySQL、MinIO、BinlogServer、Prometheus（内置告警规则）与预置看板的 Grafana：

```bash
docker compose -f deploy/docker/docker-compose.demo.yml up -d
```

- **Web 控制台：** `http://127.0.0.1:8080/ui/`（Bearer Token：`demo-binlog-server-token`）
- **Grafana 仪表盘：** `http://127.0.0.1:3000/`（已开启匿名只读；管理员 `admin`/`admin`）
- **MinIO 控制台：** `http://127.0.0.1:9001/`（`minioadmin`/`minioadmin`）
- 完整演示任务创建与清理命令见 [`deploy/docker/README.md`](deploy/docker/README.md)。

### 方式 B：Docker Compose 部署（单节点 / 高可用集群）

自带独立 `meta-mysql` 容器并自动执行 `./migrate up`：

```bash
cp .env.example .env   # 设置强密码、32 字节加密密钥与 Bearer Token
docker compose up -d
```

一键拉起多节点高可用集群（`control-plane` + 2×`worker` + `meta-mysql`）：

```bash
docker compose --env-file .env -f deploy/docker/docker-compose.cluster.yml up -d
```

GHCR 多架构镜像说明、连接宿主机 MySQL（`host.docker.internal`）及 S3 归档配置见 [`deploy/docker/README.md`](deploy/docker/README.md)。

### 方式 C：Kubernetes Helm Chart 部署

支持 `standalone` 与 `cluster` 高可用模式（`per_node` 或 `shared` PVC）、非 root 安全加固、升级前自动迁移 Hook、`ServiceMonitor` 与 `PrometheusRule`：

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server --create-namespace \
  --set mode=cluster \
  --set secrets.existingSecret=binlog-server-secrets
```

Secret 创建、参数参考与 Prometheus Operator 接入见 [`deploy/helm/binlog-server/README.md`](deploy/helm/binlog-server/README.md)。

### 方式 D：下载、校验并解压 v1.1.0

无需 Go 或 Docker，直接使用官方编译的静态二进制（`CGO_ENABLED=0`）：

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

请使用 `v1.1.0` GitHub Release 页面附带的 `checksums.txt` 校验归档完整性。发布包内含 `binlog-server`、`migrate`、`migrations/`、`config.example.yaml`、`config.production.example.yaml`、`docs/guide/`、`docs/security.md`、`docs/releases/` 及 `scripts/adopt-leftovers.sh`。

### 本地快速验证与首个任务（二进制）

未配置 `meta_dsn` 的单机模式将任务加密持久化至 `{data_dir}/.tasks.enc`。请先生成任务密钥（存放于 `data_dir` 目录之外，详见 [docs/security.md](docs/security.md)）：

```bash
./binlog-server task-key generate --out ./task.key
export BINLOG_SERVER_STANDALONE_TASK_KEY_FILE="$PWD/task.key"
export BINLOG_SERVER_LISTEN_ADDR=127.0.0.1:8080
export BINLOG_SERVER_DATA_DIR=./data
./binlog-server
```

验证健康端点、创建并启动首个备份任务：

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

浏览器打开 `http://127.0.0.1:8080/ui/` 访问控制台，或访问 `http://127.0.0.1:8080/swagger/index.html` 调试 API。如需通过 `PUT /api/tasks/{id}` 修改 `source`、`start`、`storage` 或 `cluster_key`，请先停止运行中的任务。

---

## 部署拓扑与生产基线

| 拓扑模式 | 适用场景 | 存储与元数据规划 |
| :--- | :--- | :--- |
| **单机模式（无 `meta_dsn`）** | 本地评估或轻量化单机备份（加密 `.tasks.enc`） | 本地 `data_dir` + `standalone.task_key_file` |
| **单机模式 + `meta_dsn`** | 单机生产部署、完整目录与双保留期 | 本地 `data_dir` + 独立元数据 MySQL |
| **控制面 + Worker 集群（推荐）** | 中大规模生产高可用，集中托管数十至数百源库 | 无状态 `control-plane` + `worker` 节点池（默认 `cluster.storage: per_node` 或 `shared`）+ 独立元数据 MySQL |
| **一体化集群节点（`cluster.role: all-in-one`）** | 资源紧凑的 2–3 节点高可用架构 | 每节点同时承载 API 与 Worker + 独立元数据 MySQL |

### 生产上线检查清单

1. **Fail-Closed 鉴权与加密密钥：** 非 Loopback 监听强制要求开启 `api.auth.enabled: true`、`protect_api: true` 与 `protect_metrics: true`。`PRODUCTION=true` 下未传入 32 字节 `--encryption-key`（`openssl rand -hex 16`）将拒绝启动；元库 `backup_tasks.source_json` 源库口令自动以 AES-256-GCM（`enc:aes256:`）密文存储，YAML 敏感字段可用 `binlog-server config encrypt` 加密。存活/就绪探针请始终使用免鉴权的 `/healthz`，不要指向 `/api/health`（存在任意 `CRITICAL` finding 时返回 `503`）。详见 [docs/security.md](docs/security.md)。
2. **元数据库隔离与 Schema 地板：** 严禁将 `meta_dsn` 实例本身加入备份任务（启动与创建时强校验拒绝）。启动前须用新版 `./migrate up --dsn "$META_DSN" --path ./migrations` 完成迁移（最小要求 **schema 11**，推荐同步升级可选索引迁移 `000012_perf_indexes`）。元库账号仅需 `GRANT ALL ON binlog_server_meta.*` 即可完成迁移、租约管理与 ADR 0011 行锁卡住检测，无需 `SUPER` 或 `PROCESS`。详见 [部署指南](docs/guide/admin/deployment.md) 与 [ADR 0011 PR-2](docs/releases/adr-0011-pr2.zh-CN.md)。
3. **源库最小权限与连接 TLS：** 源库仅需 `GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.*`；MariaDB 源库必须设置 `"flavor": "mariadb"`。生产及云 RDS 接入请配置 `source.tls`（`verify-ca` / `verify-identity`）与 `meta.tls`，详见 [兼容性矩阵与云 RDS 实战指南](docs/guide/admin/compatibility-and-cloud-rds.md)。
4. **解耦 S3 归档、双保留期与 RPO：** `upload.use_ssl` 默认为 `true`（HTTPS；明文 HTTP MinIO/RGW 请显式写 `false`）。配置对象存储与 `meta_dsn` 时支持独立配置 `storage.local_retention_days` 与 `storage.bucket_retention_days`，且不会误删尚未上传校验成功的过期本地段（`RETENTION_SKIPPED_NOT_UPLOADED`）。为限定本地 `data_dir` 丢盘时的未封存尾段 RPO（[#530](https://github.com/Fanduzi/BinlogServer/issues/530)），建议在源库定时执行 `FLUSH BINARY LOGS`（例如每 5–15 分钟）或调小 `max_binlog_size`。
5. **PITR 覆盖反查、还原计划与回放：** 通过 `/window` 与 `/coverage` 检查连续性，经 `/restore-plan` 或控制台还原计划向导生成带预检的恢复步骤，或使用 `/replay`（`stop_datetime`、`stop_gtid`、`start_gtid_set`）与 `/replay/archive` 获取回放命令与 tar 归档。详见 [API 参考](docs/guide/reference/api.md) 与 [部署指南 §7](docs/guide/admin/deployment.md#replay-local-segments)。
6. **生产配置模板与监控告警：** 直接基于 [`config.production.example.yaml`](config.production.example.yaml) 起步，接入 [`deploy/prometheus/binlog-server-alerts.yml`](deploy/prometheus/binlog-server-alerts.yml) 告警规则并导入 [`deploy/grafana/binlog-server-dashboard.json`](deploy/grafana/README.md)。

---

## 升级

最新版本：`v1.1.0`。支持从上一版本原地升级；新增集群 PITR 覆盖/还原计划与 STOPPED 巡检、控制台向导/告警豁免/TLS、Helm Chart、Grafana 仪表盘与 `config encrypt` CLI。

升级前，按 [升级指南](docs/guide/admin/upgrade.zh-CN.md) 读完从你的版本到最新版本之间的每一条说明；有迁移的版本，先用新版 `migrate` 执行 `./migrate up` 再启动。完整内容见 [发布说明](docs/releases/) 和 [CHANGELOG](CHANGELOG.md)。

---

## 架构

```text
  MySQL / Percona / MariaDB / 云 RDS（REPLICATION SLAVE, REPLICATION CLIENT + 可选 TLS）
                                    │  COM_BINLOG_DUMP*（rawDumpSyncer + 组提交 fdatasync）
                                    ▼
  ┌─────────────────────────────────────────────────────────────────────┐
  │  Worker 节点池（cluster.role: worker / all-in-one）                  │
  │  • 强一致本地落盘分段（.open.eN -> 封存）+ .seal-gtids-v1 索引       │
  │  • 租约栅栏保护 + 周期性本地/S3 SHA-256 巡检器                       │
  └──────────┬───────────────────────────────────┬──────────────────────┘
             │ 异步 S3 分片上传 + SHA-256 校验     │ 租约、Checkpoint、文件目录、Findings
             ▼                                   ▼
   S3 / MinIO 对象存储                 独立元数据 MySQL（schema 11+）
                                                 ▲
                                                 │ REST API、控制台 /ui/、Swagger、/coverage、/restore-plan
  ┌──────────────────────────────────────────────┴──────────────────────┐
  │  Control Plane 控制面（cluster.role: control-plane）                 │
  │  • 任务生命周期收敛（desired_run / spec_revision）+ 健康与告警评估    │
  └──────────────────────────┬──────────────────────────────────────────┘
                             ▼
            Prometheus /metrics + 告警规则 + Grafana 仪表盘 + Webhook
```

在元数据库模式下，`backup_tasks.desired_run` 与 `spec_revision` 记录操作意图；Worker 控制回路基于排他租约驱动拉流启停，严格在 `Close()` 返回后写入 `STOPPED`，并通过 `pending_dump_cleanup` 追踪未确认清理的残留 dump 连接直到 `KILL` 成功。当前二进制要求元库 **schema >= 11**（`000011_cluster_ownership`；推荐同步执行可选索引迁移 `000012_perf_indexes`）。

### 模块

| 模块 | 职责 | 入口 |
| :--- | :--- | :--- |
| `cmd` | 服务顶层启动与迁移命令 | [cmd/README.md](cmd/README.md) |
| `internal/api` | HTTP 路由、请求校验、Swagger、metrics、tracing hook | [internal/api/README.md](internal/api/README.md) |
| `internal/app` | 运行时装配与角色生命周期编排 | [internal/app/README.md](internal/app/README.md) |
| `internal/assurance` | 备份链不变量（`I1–I7`）、巡检纯校验、覆盖查询与还原计划引擎 | [internal/assurance/README.md](internal/assurance/README.md) |
| `internal/binlog` | 本地 binlog 强一致写入（`fdatasync`）、`.seal-gtids-v1` 索引与位点辅助 | [internal/binlog/README.md](internal/binlog/README.md) |
| `internal/config` | 基于 YAML 与环境变量的配置加载与启动校验 | [internal/config/README.md](internal/config/README.md) |
| `internal/logging` | Zap + lumberjack 结构化日志与轮转 | [internal/logging/README.md](internal/logging/README.md) |
| `internal/meta` | 元数据存储、schema 校验、ADR 0011 会话超时与分布式租约 | [internal/meta/README.md](internal/meta/README.md) |
| `internal/mysqltls` | 源库复制连接与 meta DSN 的 TLS 模式（ADR 0012） | [internal/mysqltls/README.md](internal/mysqltls/README.md) |
| `internal/notify` | 健康状态与 CRITICAL finding 通用 JSON Webhook 通知 | [internal/notify/README.md](internal/notify/README.md) |
| `internal/ownership` | 任务所有权状态转换模型与安全性不变量（ADR 0011） | [internal/ownership/README.md](internal/ownership/README.md) |
| `internal/replication` | 直读拉流引擎（`rawDumpSyncer`）、组提交、VIP 切源与写时流式摘要 | [internal/replication/README.md](internal/replication/README.md) |
| `internal/tasks` | 任务状态机、调度、巡检器与还原演练编排 | [internal/tasks/README.md](internal/tasks/README.md) |
| `internal/ui` | 内嵌 Web 控制台静态资源服务（`/ui/`） | [internal/ui/README.md](internal/ui/README.md) |
| `internal/upload` | S3 兼容并发分片上传、校验和验证与保留期对象清理 | [internal/upload/README.md](internal/upload/README.md) |
| `scripts` | 本地构建辅助、Release 产物打包、认领脚本与 E2E 入口 | [scripts/README.md](scripts/README.md) |
| `console` | 内嵌控制台的 React + TypeScript + shadcn/ui 前端源码 | [console/README.md](console/README.md) |

---

## 文档与落地指南

| 主题 | 文档入口 |
| :--- | :--- |
| 文档索引与学习路径 | [docs/guide/README.md](docs/guide/README.md) |
| 性能基准与规模测试报告（H1 24h 浸泡 / `smoke-scale`） | [docs/guide/reference/benchmarks.md](docs/guide/reference/benchmarks.md) |
| 兼容性矩阵与云 RDS 实战指南（AWS / 阿里云 / 腾讯云） | [docs/guide/admin/compatibility-and-cloud-rds.md](docs/guide/admin/compatibility-and-cloud-rds.md) |
| 完整部署与本地回放手册 | [docs/guide/admin/deployment.md](docs/guide/admin/deployment.md) |
| 配置参数详解 | [docs/guide/admin/configuration.md](docs/guide/admin/configuration.md) |
| REST API 参考手册 | [docs/guide/reference/api.md](docs/guide/reference/api.md) |
| 故障排查与 CRITICAL 处置手册 | [docs/guide/admin/troubleshooting.md](docs/guide/admin/troubleshooting.md) |
| 升级指南 | [docs/guide/admin/upgrade.zh-CN.md](docs/guide/admin/upgrade.zh-CN.md) |
| 可观测性、监控指标与告警 | [docs/guide/admin/observability.md](docs/guide/admin/observability.md) |
| Docker Compose 与一键本地沙盒 | [deploy/docker/README.md](deploy/docker/README.md) |
| Kubernetes Helm Chart | [deploy/helm/binlog-server/README.md](deploy/helm/binlog-server/README.md) |
| 官方 Grafana 仪表盘 | [deploy/grafana/README.md](deploy/grafana/README.md) |
| 生产级验收清单 | [docs/production-readiness.md](docs/production-readiness.md) |
| 安全指南与安全策略 | [docs/security.md](docs/security.md) · [SECURITY.md](SECURITY.md) |
| 版本更新记录 | [CHANGELOG.md](CHANGELOG.md) |

---

## 开发与源码构建

从源码构建要求 Go `1.26.12+`。Docker 仅在运行自动化 E2E 场景测试时需要。

```bash
# 编译当前平台二进制（含内嵌控制台）
make build

# 静态交叉编译 Linux 二进制 (CGO_ENABLED=0)
make build-linux

# 执行单元测试与代码检查
go test ./...
go vet ./...

# 运行自动化 E2E 快速回归套件 (依赖 Docker)
make e2e-quick
```
