# 部署与运维指南

本文档面向负责生产运维的 DBA 及基础设施工程师，详细介绍 BinlogServer 的环境准备、版本下载、三种部署拓扑（单机模式、控制面+Worker 集群、一体化节点）、安全加固以及日常运维规范。

---

## 1. 架构拓扑概览

根据业务高可用级别与备份规模，BinlogServer 支持三种标准部署形态：

| 拓扑模式 | 适用场景 | 核心组件规划 | 高可用与容灾能力 |
|---|---|---|---|
| **1. 单机独立模式 (Standalone)** | 单机轻量备份、测试验证环境 | 单进程（包含 API、Web 控制台与复制引擎）。配置 `meta_dsn` 后元数据持久化，重启自动续传。 | 单机故障时停机，依赖宿主机守护进程重启。 |
| **2. 控制面 + Worker 集群 (推荐)** | 中大规模生产集群、多源实例集中备份 | 独立部署 2+ Control Plane 节点专职 API/调度，部署 2+ Headless Worker 节点执行拉取，后端接独立元数据 MySQL。 | Worker 崩溃后健康节点租约超时自动接管，API 节点无状态水平扩展。 |
| **3. 一体化集群节点 (All-in-one)** | 资源紧凑的生产高可用环境（2~3 台服务器） | 每台机器运行一个进程，同时承担 API 与 Worker 功能，共同接入后端元数据 MySQL。 | 任何单机故障均不影响其余节点的任务认领与控制面访问。 |

---

## 2. 环境前置条件

### 2.1 依赖与操作系统要求

- **运行平台：** Linux (x86_64, arm64) 或 macOS (darwin-amd64, darwin-arm64)。
- **CGO 规范：** Linux 生产环境直接使用官方发布的静态构建二进制（`CGO_ENABLED=0`，兼容 `glibc 2.17+`）。
- **源 MySQL 要求：** MySQL 5.7、8.0、8.4 LTS，或 MariaDB 10.3+（CI 在 11.4 上还原），开启 `log_bin=ON` 且为 `ROW` 模式。MySQL 8.4 不再提供 `SHOW MASTER STATUS`，位点读取使用 `SHOW BINARY LOG STATUS`。
- **元数据库 (可选/集群必需)：** 独立部署的高可用 MySQL 5.7+ / 8.0+。

### 2.2 源 MySQL 配置与复制账号授权

确认源 MySQL 开启 Binlog 及 ROW 格式：

```sql
SHOW VARIABLES LIKE 'log_bin';       -- 期望: ON
SHOW VARIABLES LIKE 'binlog_format';  -- 期望: ROW
SHOW VARIABLES LIKE 'binlog_row_image'; -- 推荐: FULL
```

在源库创建专职复制账号（密码请按企业规范生成强随机密码）：

```sql
CREATE USER 'repl_binlog'@'%' IDENTIFIED BY 'YourStrongReplPassword';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'repl_binlog'@'%';
FLUSH PRIVILEGES;
```

### 2.3 元数据库隔离红线 (Mandatory Isolation)

> ⚠️ **DBA 铁律：** `meta_dsn` 连接的 MySQL 实例必须专职专用于存放控制面元数据，**严禁**将元数据库所在实例自身纳管为 binlog 备份目标库。
> BinlogServer 在启动和创建任务时会强行校验端点，拒绝完全相同的 TCP `host:port` 以及各类 Loopback 别名（`localhost`、`127/8`、`::1`）。

---

## 3. 安装与产物准备 (v1.0.0)

生产部署无需安装 Go 编译器，直接下载带有校验签名的官方 Release 归档。

> ⚠️ **v0.5.67 新增可选迁移 `000009`（健康评估器，只增），加上 v0.5.65 的 `000007_task_findings`、`000008_binlog_files_seal_facts`，地板仍是 schema 6。schema 6 的库可直接启动；建议 `./migrate up` 到 9。还不是 schema 6 时，先按 v0.5.58 升级。standalone 升级重启之前先配置任务密钥（`task-key generate` + `standalone.task_key_file`），重启后每个任务目录用 `scripts/adopt-leftovers.sh`（在压缩包里）adopt 一次；存活探针用 `/healthz`，`/api/health` 有 CRITICAL finding 时返回 503。见 [v0.5.67 发布说明](../../releases/release-notes-v0.5.67.md)。** `minRequiredSchemaVersion` 仍是 6。v0.5.67 在 schema 5 上不会启动，以退出码 1 结束，还没开始监听。提示含 `schema version too old` 和 `./migrate up`。这与 v0.5.58 的拒绝相同。地板仍是 v0.5.51。v0.5.51 是第一版同时带上第 6 步和第 7 步的发布。v0.5.50 只有第 6 步。v0.5.51 和 v0.5.52 在 schema 6 上拒绝启动。日志含 `missing index` 和 `uk_task_file_epoch`。`./migrate up` 到 schema 6 之前先停掉它们。这一版不是新的 ADR 步骤。第 9 步在 v0.5.53 发出。换二进制之前确认任务地址仍连到写下现有无前缀文件的那台 MySQL。VIP 已经切走时，不要在新主库上启动这条旧任务。在 v0.5.57 或 0a84917a 上做过真实回切（A→B→A）的任务，第一次 Start 修复目录或拒绝且什么都不改，见下面「早期版本回切过的目录」。从 v0.5.57 升级后，检查每个 GTID 任务有没有 `storage_alert`；显示它的任务不要再 Start，按 `restart_gtid_set` 新建任务（见 [排障](troubleshooting.md)）。v0.5.56 的可恢复窗口和 v0.5.55 的 `start_gtid_set` 仍成立。`/replay` 和 `/replay/archive` 不带 `limit` 时现在返回全部文件，不再静默停在 200 个（#305）；带 `limit` 时看 `omitted_files`。`limit` 不合法时 `/replay` 现在返回 400（#307）。凭证错误现在一律返回 401（以前部分是 403），bearer 模式带 `WWW-Authenticate`；新增不需要凭证的 `GET /auth/config`，按路径过滤的代理要放行。细节见 [v0.5.62 发布说明](../../releases/release-notes-v0.5.62.md)。v0.5.63 修复轮转期间 `/replay/archive` 偶发 500（#322），见 [v0.5.63 发布说明](../../releases/release-notes-v0.5.63.md)。v0.5.64 把新 Console 放到 `/ui/`，Vue 控制台在 `/ui-classic/` 保留一个版本，见 [v0.5.64 发布说明](../../releases/release-notes-v0.5.66.md)。v0.5.65 交付 ADR 0009 finding 与不变量（`METADATA_WRITE_BLOCKED`、`DUMP_STALLED`、`SEGMENT_UNREADABLE`、`TASK_TRANSITION_STALLED`）、租约栅栏和先落库的状态转换；MariaDB 11.4+ 之前没有保存行事件（#359），升级后请重新全量备份，见 [v0.5.65 发布说明](../../releases/release-notes-v0.5.66.md)。v0.5.66 能发现重复封存段（`SEGMENT_OVERLAP`，#370），见 [v0.5.66 发布说明](../../releases/release-notes-v0.5.66.md)。v0.5.67 增加 standalone 任务记录与自动恢复（ADR 0010）、`TASK_UNADOPTED` 和 `/api/health` 降级，见 [v0.5.67 发布说明](../../releases/release-notes-v0.5.67.md)。v0.5.70 让任务 runner 归进程运行所有，SIGTERM 关停有界（30 秒，超时退出码 2，再发一次信号立即退出），见 [v0.5.70 发布说明](../../releases/release-notes-v0.5.70.md)。schema 4（`000004_pending_dump_cleanup`）仍在迁移链上。旧二进制留在任务目录里的 `.takeover-*`，会在跑这一版的 worker 启动时删掉。v0.5.49 的封存位点规则仍成立（#189）。故障切换之后，目录里已经有过的源文件再封存同名分段时，`start_pos` 和 `end_pos` 按文件里的第一个和最后一个事件来写。已经是 `UPLOADED` 的行保持原样。

```bash
VER=1.0.0
OS=linux          # linux 或 darwin
ARCH=amd64        # amd64 或 arm64

curl -fsSL -O "https://github.com/Fanduzi/BinlogServer/releases/download/v${VER}/binlog-server_${VER}_${OS}_${ARCH}.tar.gz"
curl -fsSL -O "https://github.com/Fanduzi/BinlogServer/releases/download/v${VER}/checksums.txt"
sha256sum -c checksums.txt --ignore-missing

tar -xzf "binlog-server_${VER}_${OS}_${ARCH}.tar.gz"
cd "binlog-server_${VER}_${OS}_${ARCH}"
```

请使用 `v1.0.0` GitHub Release 页面附带的 `checksums.txt` 校验归档完整性。

解压后的标准目录结构如下：
```text
binlog-server_1.0.0_linux_amd64/
├── binlog-server                  # 服务核心二进制（已内嵌 Web 控制台）
├── migrate                        # 数据库 Schema 迁移工具
├── migrations/                    # SQL 迁移脚本目录 (000001_init_schema, 000002_binlog_file_epoch_key, 000003_task_desired_and_retry_budget, 000004_pending_dump_cleanup, 000005_binlog_source_epoch_key, 000006_drop_task_file_epoch_key)
├── config.example.yaml            # 完整参数参考配置
├── config.production.example.yaml # 生产安全基线模板
├── README.md                      # 英文说明
├── README_ZH.md                   # 中文说明
├── CHANGELOG.md                   # 版本记录
└── docs/guide/                    # 运维指南，含本地分段回放
```

### 3.1 Docker Compose 容器化部署（自带元库 MySQL）

除二进制归档外，仓库根目录提供官方多架构 `Dockerfile`（`linux/amd64`、`linux/arm64`，内置 `binlog-server`、`migrate` 与 `migrations/`）及两套开箱即用的 Compose 编排（详见 `deploy/docker/README.md`）：

- **单节点 + 专用元库 MySQL**：`cp .env.example .env`（设置强密码、32 字节 `BINLOG_SERVER_ENCRYPTION_KEY` 与 `BINLOG_SERVER_API_AUTH_BEARER_TOKEN`）后执行 `docker compose up -d`，自动完成 `meta-mysql` 就绪检查、`./migrate up` 建表并启动服务。
- **高可用集群（`control-plane` + `worker-1` + `worker-2` + `meta-mysql`）**：执行 `docker compose --env-file .env -f deploy/docker/docker-compose.cluster.yml up -d`。
- 镜像发布地址：`ghcr.io/fanduzi/binlogserver`（随发布 tag 自动构建推送多架构镜像；也可用 `docker compose up -d --build` 从源码本地构建）。

---

## 4. 拓扑部署实施步骤

> **v0.5.46 启动前元数据至少是 schema 3（ADR 0005 第 4 步，一共 9 步）。** `minRequiredSchemaVersion` 仍是 3。schema 2 上这个二进制以退出码 1 结束，不会监听端口。提示含 `schema version too old`，并告诉操作员执行 `./migrate up`。这句话写进配置的日志文件（#245）。没有新的配置项。集群要迁移 `000004`。单进程可以不跑。细节见 [docs/releases/release-notes-v0.5.46.md](../../releases/release-notes-v0.5.46.md)。

1. **schema 1 → 2（v0.5.34）要停进程。** 还在 schema 1 上的库，先按 [v0.5.34 中文发布说明](../../releases/v0.5.34.zh-CN.md) 停掉连着这套元数据库的每一台 binlog-server，再执行 `./migrate up`，然后只启动 v0.5.34 或更新的二进制。
2. **schema 2 → 3（`000003_task_desired_and_retry_budget`）在线。** v0.5.44 还没做过时，进程保持运行，执行 `./migrate up`。这次迁移不需要重启。确认 `SELECT version, dirty FROM schema_migrations` 为 `(3, 0)`。`SHOW COLUMNS FROM backup_tasks` 列出 `desired_run`、`spec_revision`、`applied_spec_revision`、`failed_spec_revision`、`retry_attempt`、`consecutive_source_failures`。
3. **停掉全部 v0.5.44 / v0.5.45。** 不要和 v0.5.46 混跑。v0.5.46 在 schema 3 之前不会启动。v0.5.46 还在跑时不要 `./migrate down` 回到 schema 2。
4. **`000004_pending_dump_cleanup` 只加一列，在线。单进程可选，集群必做。** 集群在启动 v0.5.46 之前执行 `./migrate up`。它给 `backup_tasks` 加 `pending_dump_cleanup VARCHAR(512) NOT NULL DEFAULT ''`。确认 `SELECT version, dirty FROM schema_migrations` 为 `(4, 0)`。已经在跑的 v0.5.46，迁移之后重启，才会读这一列。然后只启动 v0.5.46。集群还停在 schema 3 时也能启动，日志写明需要 `000004`，不会接管别的 worker 的 dump。单进程停在 schema 3 仍能启动，标记只在本进程，`process_local` 为 true。
5. **地板 schema 6，000007/000008/000009 可选。** v0.5.67 要求 schema 6。已经是 v0.5.58 / schema 6 时，没有 `./migrate`，确认 `(6, 0)` 后只启动 v0.5.67。schema 5 上以退出码 1 结束，还没开始监听。提示含 `schema version too old` 和 `./migrate up`。这与 v0.5.58 的拒绝相同。还不是 schema 6 时，执行 `./migrate up` 到 6 之前，确认每一台还在跑的进程都是 v0.5.51 或更新。v0.5.51 是第一版同时带上 ADR 0005 第 6 步和第 7 步的发布（v0.5.50 只有第 6 步）。v0.5.51 和 v0.5.52 仍要求索引 `uk_task_file_epoch`。删掉这个索引之后，这两个二进制启动失败，日志含 `missing index` 和 `uk_task_file_epoch`。先停掉它们，再 `./migrate up`。确认 `SELECT version, dirty FROM schema_migrations` 为 `(6, 0)`。`SHOW INDEX FROM binlog_files` 有 `uk_task_source_epoch`，没有 `uk_task_file_epoch`。`file_name` 列还在。然后只启动 v0.5.67。`000007`、`000008`、`000009` 只增且可选，可以在启动后再 `./migrate up` 到 9。临时库上 `./migrate down --steps 1` 仍是 v0.5.53 的那次 down，把 `uk_task_file_epoch` 加回来，`binlog_files` 行数不变。生产环境的 down 仍要 `ALLOW_DESTRUCTIVE_MIGRATE=1`。

   English: v0.5.67 requires schema 6. A database already on schema 6 from v0.5.58 needs no `./migrate` step. Confirm `(6, 0)`, then start only v0.5.67. Schema 5 exits 1 before it listens. The message contains `schema version too old` and `./migrate up`. That is the same refusal as v0.5.58. Before `./migrate up` to 6, confirm every running process is v0.5.51 or newer. v0.5.51 is the first release that ships both ADR 0005 step 6 and step 7. v0.5.50 shipped step 6 only. v0.5.51 and v0.5.52 still require `uk_task_file_epoch` and refuse to start after it is dropped. The log contains `missing index` and `uk_task_file_epoch`. Stop those processes, run `./migrate up`, confirm `schema_migrations` is `(6, 0)`, then start only v0.5.67. `SHOW INDEX FROM binlog_files` lists `uk_task_source_epoch` and does not list `uk_task_file_epoch`. The `file_name` column stays. `000007`, `000008` and `000009` are additive and optional; `./migrate up` to 9 can follow.

没有元数据库的 standalone 不跑这次迁移。重试计数只在进程内存里，进程退出就没了。

> **ADR 0005 第 4 步（v0.5.46，这一步没有新迁移）：** `desired_run`（`RUN` / `STOP`）和 `spec_revision` 是操作意图。Start 写 `RUN` 并让 `spec_revision` 加一，Stop 写 `STOP` 并加一，改源、起点、保留或 `cluster_key` 也加一。Worker 的控制回路对比期望和现状，负责拉起、停止，以及规格变化后关掉再开一条 dump。只有所有权真正变化才 `Acquire`；同一个 worker 续租不增加 epoch。`STOPPED` 只在 dump 连接 `Close()` 返回之后写入，`owner_worker_id` 也是空的。源库可达时，源上不应再留下这条任务的 Binlog Dump。没有元数据库的 standalone 以内存任务为准，同样等 Close 返回再写 `STOPPED`。schema 仍是 3。这一步不添加迁移。没有新的配置项。版本低于 3 时进程不会监听端口。拒绝原因写在配置的日志文件里，也包含 `schema version too old` 和 `./migrate up`。
>
> **源库不可达时的 Stop（#249，#252）：** Stop 不会一直堵在连不上的源库上，任务仍写成 `STOPPED`。`GET /api/tasks/{id}` 带 `pending_dump_cleanup`，Console 任务详情显示警告：源库 Binlog Dump 连接还可能开着，源库可达后会 `KILL`。这个警告在 `STOPPED` 之后还在。Worker 用任务当前密码重试，先等 5 秒，失败则加倍，最长 30 秒，直到 `KILL` 成功、MySQL 返回 `ER_NO_SUCH_THREAD`、processlist 里已经没有这条 Binlog Dump，或任务被删。不等这条 KILL 才写 `STOPPED`。集群里（#255）拉着 dump 的 worker 在 Close 返回前一直续租，租约丢了会马上停掉自己的 dump。没拉过这条 dump 的进程不会把它写成 `STOPPED`。连接还开着时 schema 4 把连接号记成 `held`，API 不显示成警告。租约先过期就把该号改成普通 pending，任何认领到这行的 worker 在 `RUNNING` 等任何状态都会重试 `KILL`。新的 dump 要等这次 `KILL` 确认之后才开；确认不了就停在 `RETRY_BACKOFF` 并留下警告。集群还在 schema 3 时，日志和任务错误写明要先跑迁移 `000004`，不会替别的 worker 收尾或接管。单进程 schema 3 不变。`./migrate up` 执行 `000004_pending_dump_cleanup`，只给 `backup_tasks` 加一列 `pending_dump_cleanup VARCHAR(512) NOT NULL DEFAULT ''`。`000004` 发布时 `minRequiredSchemaVersion` 仍是 3，没跑这次迁移也能启动。从这份源码编译的进程要求 schema 6，schema 6 已包含这一列。schema 5 上以退出码 1 结束，提示含 `schema version too old` 和 `./migrate up`。没有这一列时，标记只在拉过这条 dump 的那个进程里，runner 拆掉之后还在，重启就没了。集群里控制面看不到，警告带 `process_local: true`，说明是当时那个 worker 的本进程标记。跑完迁移再重启，各进程才读这一列，重启也还在。没有新的配置项。源上不想等的话，DBA 可以按 `connection_id` 手动 `KILL`。
>
> Dump 会设置 `master_heartbeat_period` 为 15 秒。对端收到 FIN 或 RST 时，源库大约一个心跳周期拆掉这条 dump（实测 FIN 大约 26–29 秒）。半开路径（包被丢掉，没有 FIN/RST）上，心跳很小，写进发送缓冲区就返回，`net_write_timeout` 不会触发。源库要等多久取决于那台主机自己的 TCP 重传设置。Linux `tcp_retries2` 默认约 15 分钟（实测半开大约 957 秒）。路径一直不通时，本进程缩短不了这段等待。警告和 `KILL` 重试会一直留到确认线程消失。
>
> English: A Stop that cannot reach the source still becomes `STOPPED`. `GET /api/tasks/{id}` includes `pending_dump_cleanup`, and the Console task detail warns that the source Binlog Dump connection may still be open and will be killed when the source is reachable. The warning stays after `STOPPED`. The worker retries `KILL` with the current task password, first after 5s, then doubling up to 30s, until `KILL` succeeds, MySQL returns `ER_NO_SUCH_THREAD`, the id is no longer a Binlog Dump in the process list, or the task is deleted. `STOPPED` is not delayed for that `KILL`. In a cluster (#255) the worker that holds the dump renews its lease until `Close()` returns, and stops its own dump as soon as the lease is lost. A process that did not hold the dump does not write `STOPPED` for it. While the dump is open, schema 4 stores the connection id as `held`, and the API does not show it as a warning. If that lease expires first, the id becomes a normal pending cleanup and any worker that claims the task retries `KILL` on every state, including `RUNNING`. A new dump waits until that `KILL` is confirmed; otherwise the task stays in `RETRY_BACKOFF` with the warning. Cluster mode on schema 3 logs that migration `000004` is required and does not finish or take over another worker's dump. Single-process schema 3 is unchanged. `./migrate up` applies `000004_pending_dump_cleanup`, which only adds `backup_tasks.pending_dump_cleanup VARCHAR(512) NOT NULL DEFAULT ''`. When `000004` shipped, `minRequiredSchemaVersion` stayed 3, so a process could start without that migration. A build of this source requires schema 6, which already includes the column. Schema 5 exits 1 before it listens; the message contains `schema version too old` and `./migrate up`. The marker then lives only in the process that held the dump, including after the runner is gone, and a restart clears it. In cluster mode the control plane does not show it. `process_local` is true, and the warning says it is that worker's copy. Restart after the migration so every process reads the column; that copy survives a restart. No new config key. A DBA can `KILL` the `connection_id` on the source instead of waiting. The dump sets `master_heartbeat_period` to 15s. A clean close, where FIN or RST reaches the source, is about one heartbeat period (a FIN close was observed around 26–29s). A half-open path does not block the small heartbeat write, so `net_write_timeout` does not abort the thread. How long the source keeps it depends on that host's TCP retransmission settings (Linux `tcp_retries2`, about 15 minutes by default; one half-open close was measured at about 957s). This process cannot shorten that wait while the path stays blackholed. The warning and the `KILL` retry stay until the thread is confirmed gone.
>
> **不能和 v0.5.44 / v0.5.45 同时连同一套元数据库。** 那两个版本不维护 `desired_run`。混跑会让任务被一边拉起、另一边停掉。先停掉连着这套库的全部旧进程，再只启动 v0.5.46。启动时（认领循环也会再跑一次）只改 `spec_revision=0` 且 `applied_spec_revision=0` 的行：`RUNNING`、`STARTING`、`RETRY_BACKOFF`、`LEASE_DEGRADED`、`REBUILDING_FILE` 的 `desired_run` 写成 `RUN`，其余写成 `STOP`。修订号保持 0。已经对齐的行再跑一次不会被改。本版本 Start、Stop 或改规格之后 `spec_revision>0`，不会被这次对齐盖掉。这样，旧二进制留下的、状态仍是 `RUNNING` 但 `desired_run=STOP` 的任务在升级后继续跑，而不会被控制回路停掉。

### 4.1 拓扑一：单机模式 (Standalone)

适合单机评估或节点资源独立的独立备份场景。

#### 4.1.1 配置文件规划 (`config.standalone.yaml`)

```yaml
listen_addr: ":8080"
data_dir: "/data/binlog-server/data"
mode: "standalone"

# 持久化元数据库（推荐配置，重启可自动恢复任务）
meta_dsn: "${BINLOG_SERVER_META_DSN}"

api:
  auth:
    enabled: true
    mode: "bearer"
    bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
    protect_api: true
    protect_metrics: true

http:
  control_plane:
    read_header_timeout_sec: 5
    read_timeout_sec: 30
    write_timeout_sec: 30
    idle_timeout_sec: 120

log:
  level: "info"
  encoding: "json"
  file: "/data/binlog-server/logs/app.log"
  max_size_mb: 100
  max_backups: 7
  max_age_days: 30
  compress: true
```

#### 4.1.2 初始化元数据库与启动

```bash
# 1. 执行 Schema 迁移
export META_DSN="binlog_meta:YourPassword@tcp(10.0.0.20:3306)/binlog_server_meta?parseTime=true"
./migrate up --dsn "$META_DSN" --path ./migrations

# 2. 注入敏感密钥并启动服务
export BINLOG_SERVER_META_DSN="$META_DSN"
export BINLOG_SERVER_API_AUTH_BEARER_TOKEN="$(openssl rand -hex 32)"
export BINLOG_SERVER_ENCRYPTION_KEY="$(openssl rand -hex 16)" # 32 bytes

./binlog-server --config config.standalone.yaml --encryption-key "$BINLOG_SERVER_ENCRYPTION_KEY"
```

---

### 4.2 拓扑二：控制面 + Worker 集群架构 (推荐生产方案)

将流量入口与后台拉流执行彻底解耦，提供高可用的容灾能力。

#### 4.2.1 初始化元数据库

在独立的元数据库中创建数据库并执行迁移（只需执行一次）：

```sql
CREATE DATABASE binlog_server_meta DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
```

```bash
export META_DSN="binlog_meta:YourPassword@tcp(10.0.0.20:3306)/binlog_server_meta?parseTime=true"
./migrate up --dsn "$META_DSN" --path ./migrations
```

元数据库账号授 `ALL ON binlog_server_meta.*`（库名按上面的库，与发布说明里的 `binlog_server_meta` 是同一个名字）。不要为了卡住检测再授 `PROCESS`。每一条拿锁的语句各自有客户端期限，等于 `innodb_lock_wait_timeout` 再加 2 秒，从这条语句开始时算起，所以行锁通常以服务器错误 1205 结束，没有 `PROCESS` 也能打开 `META_LOCK_STALLED`。这条语句自己的期限若在已经跑满 `innodb_lock_wait_timeout` 之后先到，也按锁等待计，并记下是按已经过去的时间分类的。整次健康写入的外层期限只做兜底。池满、并且已经有一条元数据写入在等锁或超过了自己的语句期限时，等不到连接也算同一种卡住；池只是慢则不算。

只授 `PROCESS` 的 MySQL 8 给不出挡住的会话名字。点名要 `performance_schema.data_lock_waits` 或 `information_schema.innodb_lock_waits` 真正答得上。答不上时启动打一条警告，`/api/health` 带 `lock_detail=reduced`，状态仍按有没有 CRITICAL 结论决定，这个字段本身不算 degraded。启动还会在一条新的池连接上回读武装过的会话变量；代理剥掉其中任意一个，从启动起就是 degraded，不必等到第一次租约写入。

#### 4.2.2 Control Plane 节点配置 (`control-plane.yaml`)

Control Plane 专职提供 API、Swagger 与 Web 控制台，不拉取复制流：

```yaml
listen_addr: ":8080"
data_dir: "/data/binlog-server/data"
mode: "cluster"

cluster:
  role: "control-plane"

meta_dsn: "${BINLOG_SERVER_META_DSN}"

api:
  auth:
    enabled: true
    mode: "bearer"
    bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
    protect_api: true
    protect_metrics: true

http:
  control_plane:
    read_header_timeout_sec: 5
    read_timeout_sec: 30
    write_timeout_sec: 30
    idle_timeout_sec: 120

log:
  level: "info"
  encoding: "json"
  file: "/data/binlog-server/logs/control-plane.log"
```

启动 Control Plane 节点：
```bash
export PRODUCTION=true
export BINLOG_SERVER_META_DSN="binlog_meta:YourPassword@tcp(10.0.0.20:3306)/binlog_server_meta?parseTime=true"
export BINLOG_SERVER_API_AUTH_BEARER_TOKEN="your-shared-bearer-token"
export BINLOG_SERVER_ENCRYPTION_KEY="0123456789abcdef0123456789abcdef" # 32 bytes

./binlog-server --config control-plane.yaml --encryption-key "$BINLOG_SERVER_ENCRYPTION_KEY"
```

#### 4.2.3 Worker 节点配置 (`worker.yaml`)

Worker 节点专注于拉流，不开放外部控制面 API（仅暴露本地 `/healthz` 供心跳探活）：

```yaml
data_dir: "/data/binlog-server/data"
mode: "cluster"

cluster:
  role: "worker"
  # 推荐显式指定 worker_id 便于识别；如留空则系统自动生成 wk-<host>-<ip>-<random> 并持久化至 .worker-id
  worker_id: "${BINLOG_SERVER_CLUSTER_WORKER_ID}"
  worker_health_listen_addr: "127.0.0.1:8081"
  lease_ttl_sec: 15
  lease_renew_interval_sec: 5
  lease_grace_sec: 30
  failover_policy: "rebuild_current_file"

meta_dsn: "${BINLOG_SERVER_META_DSN}"

# 可选：S3 / MinIO 远端对象存储上传
upload:
  endpoint: "s3.us-east-1.amazonaws.com"
  bucket: "prod-mysql-binlogs"
  access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"
  secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"
  use_ssl: true

http:
  worker_health:
    read_header_timeout_sec: 3
    read_timeout_sec: 10
    write_timeout_sec: 10
    idle_timeout_sec: 30

log:
  level: "info"
  encoding: "json"
  file: "/data/binlog-server/logs/worker.log"
```

启动 Worker 节点（可启动多个 Worker 实例）：
```bash
export PRODUCTION=true
export BINLOG_SERVER_CLUSTER_WORKER_ID="worker-node-01"
export BINLOG_SERVER_META_DSN="binlog_meta:YourPassword@tcp(10.0.0.20:3306)/binlog_server_meta?parseTime=true"
export BINLOG_SERVER_ENCRYPTION_KEY="0123456789abcdef0123456789abcdef"
export BINLOG_SERVER_UPLOAD_ACCESS_KEY="AKIA..."
export BINLOG_SERVER_UPLOAD_SECRET_KEY="..."

./binlog-server --config worker.yaml --encryption-key "$BINLOG_SERVER_ENCRYPTION_KEY"
```

#### 4.2.4 集群元数据库会话超时（ADR 0011 PR-2）

本节同样适用于 4.3 的一体化节点。集群的元数据库连接池在每条连接上设置 `wait_timeout`、`net_read_timeout` 和 `net_write_timeout`，MariaDB 还设置 `idle_transaction_timeout`。上界是 `min(5s, lease_ttl/2)`，最少 1 秒。`innodb_lock_wait_timeout` 取这个上界向下取整，最少 1 秒。每条加锁语句另有自己的客户端期限，等于该超时加 2 秒，所以即使事务里前面的操作已经用掉了时间，行锁仍以服务器错误 1205 结束。语句期限在锁超时之后才触发，也是同一种卡住，按耗时归类记录。这种检测只需要 `binlog_server_meta` 上的 `ALL` 权限。只授了 `PROCESS` 的 MySQL 8 无法识别锁的持有者；在某个点名视图答上之前，`/api/health` 报 `lock_detail=reduced`，没有打开的 CRITICAL finding 时仍返回 200。启动时在一条新取出的池连接上回读已设置的会话变量。`cluster.side_kill` 默认 `off`。仍持有 `FOR UPDATE` 的休眠事务会被空闲超时断开。健康写入在以下情况算锁卡住：遇到 1205；该会话等待 `task_leases` 或 `task_health` 时语句期限触发；或者在已确认的锁等待后面取池连接超时。慢语句，以及没有锁证据的慢连接池，都不算。公式和授权见 [adr-0011-pr2.zh-CN.md](../../releases/adr-0011-pr2.zh-CN.md)（English: [adr-0011-pr2.md](../../releases/adr-0011-pr2.md)）。

---

### 4.3 拓扑三：一体化集群节点 (All-in-one)

单进程同时提供 API 控制面与本地 Worker 执行引擎，两台或多台机器接入同一个元数据库即可构成高可用对。

配置要点：
```yaml
listen_addr: ":8080"
data_dir: "/data/binlog-server/data"
mode: "cluster"

cluster:
  role: "all-in-one"
  worker_id: "${BINLOG_SERVER_CLUSTER_WORKER_ID}"
  lease_ttl_sec: 15
  lease_renew_interval_sec: 5
  lease_grace_sec: 30

meta_dsn: "${BINLOG_SERVER_META_DSN}"

api:
  auth:
    enabled: true
    mode: "bearer"
    bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
    protect_api: true
    protect_metrics: true
```

启动方式同 Control Plane，各节点需分配唯一的 `BINLOG_SERVER_CLUSTER_WORKER_ID`。

---

## 5. 生产安全与配置加固规范

### 5.1 Fail-Closed 启动安全门禁

1. **非 Loopback 端口强鉴权：**
   若配置的 `listen_addr` 为 `:8080`、`0.0.0.0:8080` 或任何公网/内网 IP，启动时必须满足：
   - `api.auth.enabled: true`
   - `protect_api: true`
   - `protect_metrics: true`
   - 凭证已正确配置（非空且已解析环境变量占位符）
2. **`PRODUCTION=true` 模式强制校验：**
   若设置了环境变量 `PRODUCTION=true`，服务在未传入 `--encryption-key` 启动参数时直接报错并退出，坚决不进行网络监听。
3. **敏感凭证防明文落盘：**
   启动时若检测到配置文件中有明文密码或 Token，服务会在日志中打印警示信息。所有凭证应使用 `${ENV_VAR}` 占位符通过环境变量或 Secret 管理工具注入。

### 5.2 Systemd 守护进程托管示例

在 Linux 生产宿主机上推荐通过 systemd 进行常驻与自启动管理：

#### 1. 建立环境文件 `/etc/binlog-server/binlog.env` (权限设为 600)
```bash
sudo mkdir -p /etc/binlog-server
sudo tee /etc/binlog-server/binlog.env << 'EOF'
PRODUCTION=true
BINLOG_SERVER_META_DSN=binlog_meta:SecretPassword@tcp(10.0.0.20:3306)/binlog_server_meta?parseTime=true
BINLOG_SERVER_API_AUTH_BEARER_TOKEN=YourVerySecureRandomToken32BytesLong
BINLOG_SERVER_ENCRYPTION_KEY=0123456789abcdef0123456789abcdef
BINLOG_SERVER_UPLOAD_ACCESS_KEY=AKIAXXXXXXXXXXXX
BINLOG_SERVER_UPLOAD_SECRET_KEY=XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX
EOF
sudo chmod 600 /etc/binlog-server/binlog.env
sudo chown -R binlog:binlog /etc/binlog-server
```

#### 2. 创建 Unit 文件 `/etc/systemd/system/binlog-server.service`
```ini
[Unit]
Description=BinlogServer Centralized MySQL Backup Control Plane
After=network.target

[Service]
Type=simple
User=binlog
Group=binlog
WorkingDirectory=/data/binlog-server
EnvironmentFile=/etc/binlog-server/binlog.env
ExecStart=/usr/local/bin/binlog-server --config /data/binlog-server/config.production.yaml --encryption-key ${BINLOG_SERVER_ENCRYPTION_KEY}
Restart=always
RestartSec=5s
LimitNOFILE=65536
LimitNPROC=32768

[Install]
WantedBy=multi-user.target
```

#### 3. 启用并启动
```bash
sudo systemctl daemon-reload
sudo systemctl enable binlog-server
sudo systemctl start binlog-server
sudo systemctl status binlog-server
```

### 5.3 连接 TLS

源库复制和 meta 的 TLS 见 `docs/adr/0012-connection-tls.md` 与配置指南的 `meta.tls.*`、`source.tls`。两边默认都是 `disabled`：旧配置不写这些键时仍是明文，包括 `meta_dsn` 里已经带的 `tls=`。

`upload.use_ssl` 的默认从 `false` 改为 `true`。端点写了、这个键没写的配置，升级后走 HTTPS。明文 HTTP 的对象存储（MinIO、没开 TLS 的 RGW）会在握手失败，上传和 HEAD 都失败。错误保留传输层原文，并提示设置 `upload.use_ssl: false` 或改端点，不会提示 `upload.tls.ca_file`。升级前对每个明文端点写上 `upload.use_ssl: false`。已经写成 `true` 或 `false` 的配置不变。`upload.endpoint` 只能是 `host[:port]`；带 `://` 的值启动即失败，错误说明默认已是 HTTPS。

私有 CA 的 HTTPS 端点设置 `upload.tls.ca_file` 为该 CA 的 PEM。空着则用系统信任库。设置后这个客户端只信任该文件，主机名仍然检查。传输从 minio-go 的默认传输建起，只替换根证书。`upload.use_ssl: false` 时不能再写这个键。文件缺失或没有证书，启动失败，错误里是路径。错误 CA 在启动探针上直接是 x509 和 `UPLOAD_TLS`（503），并提示 `upload.tls.ca_file`。主机名不匹配提示主机名，不提示这份 CA。修好之后，校验和匹配的上传或补传成功，`/api/health` 回到 200，不必重启。非 TLS 的上传失败不会把这条 reason 清掉。

`./migrate` 读同一份 `meta.tls`：`./migrate up --config /path/config.yaml --path ./migrations`。`--dsn` 和 `META_DSN` 覆盖文件里的 `meta_dsn`，TLS 块仍来自文件。不传 `--config` 时 DSN 原样使用，包括已经写上的 `tls=`。`disabled` 不改 DSN。其它模式拒绝 DSN 里已有的 `tls=`。

证书校验失败（改任务的 `verify-identity` 后，残留 dump 的 KILL 握手失败）把任务写成 `FAILED`，`last_error` 是 x509 文本，日志是 warn。连不上源库的 KILL 仍是 `RETRY_BACKOFF` 和「连接可能还开着」。

证书和私钥是文件路径。日志、错误和 API 响应不包含 PEM 内容。

---

## 6. 日常运维、探活与监控

### 6.1 健康检查与状态排查端点

| 端点 | 鉴权要求 | 适用对象 | 预期响应与说明 |
|---|---|---|---|
| `GET /healthz` | **无鉴权** | 负载均衡探活、K8s Liveness/Readiness 探针 | `200 OK`，响应文本 `ok`。服务只要正常监听即返回。 |
| `GET /api/health` | 受保护 (需 Bearer Token) | 内部组件集成、自动化流水线 | `200 OK`，JSON `{"status":"ok"}`。 |
| `GET /api/summary` | 受保护 (需 Bearer Token) | 监控巡检大盘、仪表盘全局状态 | 统计所有任务各状态数量、Worker 分布与复制延迟聚合。 |
| `GET /api/cluster/overview` | 受保护 (需 Bearer Token) | 集群健康巡检 | 查看当前在线 Worker 节点列表、持有租约分布及心跳时间戳。 |
| `GET /metrics` | 受保护 (需 Bearer Token) | Prometheus 采集器 | 标准 OpenMetrics 指标（延迟、任务状态分布、上传重试统计等）。 |

### 6.2 Prometheus 核心告警指标

- `binlog_server_replication_lag_seconds{task_id="..."}`: 复制延迟（秒）。若该值超过阈值（如 300 秒），表明拉流严重落后主库。
- `binlog_server_task_state_count{state="FAILED"}`: 失败任务计数。大于 0 应立即触发 P1/P2 告警介入排查。
- `binlog_server_worker_online{worker_id="..."}`: Worker 在线状态（1 在线，0 离线）。
- `binlog_server_upload_failures_total`: 上传失败待补传的文件累计数。
- `binlog_server_upload_tls_failures_total`: 上传时 TLS 握手失败的次数。上涨时看 warn 日志，明文端点写 `upload.use_ssl: false`，私有 CA 写 `upload.tls.ca_file`。
- `binlog_server_source_switchovers{task_id="...",outcome="stopped"}`: 任务地址换到另一台后停了，而且现在仍停在那里。同一次切换重复 Start 不会累加；任务恢复运行后回到 0，之后普通 Stop 或重启进程也不会变回 1。大于 0 先看 Console 任务详情里的原因，再按故障处理第 3 节处理。不要删 `.source-chain`。
- `binlog_server_source_switchovers{task_id="...",outcome="continued"}`: 同一地址换到另一台后，这条任务还在复制。大于 0 时核对可恢复窗口是否连续，回放是否先旧服务器、再新服务器。

### 6.3 常见运维故障自愈与处理

#### 1. 复制任务因源库账号问题进入 `FAILED`
- **现象：** 任务状态变为 `FAILED`，查看任务详情 `last_error` 包含 `SOURCE_ACCESS_DENIED`。
- **处理：** 修复源库授权后，调用启动接口 `POST /api/tasks/{id}/start` 即可重新进入同步。

#### 2. Worker 异常退出与自动接管
- **前提（必须）：集群里所有会运行任务的节点（`worker`、`all-in-one`）共享同一个 `data_dir`**：同一路径挂同一块共享存储（NFS / CephFS / 云盘多挂载等），每个节点都能按 `binlog_files.file_path` 读到别的节点写下的分段。做不到时，owner 换到另一台机器后读不到 open 分段与未上传的封存分段，任务进入 `FAILED`（`SEGMENT_NOT_ON_WORKER`），**备份从这一刻停止**，直到运维把目录挂过来或拷过来再 Start。从 #421 起这个 `FAILED` 会打开 CRITICAL `TASK_FAILED`、`/api/health` 不再是 ok（由 `_health` lease 选出的节点评估无主任务），不会再静默；旧 owner 醒来也不会把它改写成 `STOPPED`。但这只是告警，不能代替共享存储。不共享存储的替代方案（启动检查、相对路径 + 从对象续写）见设计文档 0009 阶段 2 §24.5，尚未实现。
- **现象：** 运行任务的 Worker 进程消失，租约到期后另一台 Worker 认领该任务。
- **数据在哪：** 租约会转到活着的 worker。分段目录不会跟着租约走。目录记在 `binlog_files.file_path` 里，就是死掉的 worker 当时写入的路径。没有新的配置项，也不需要改表。`cluster.failover_policy` 仍接受 `rebuild_current_file`，接管不靠这个键切换。
- **磁盘能读到：** 接管从那个目录里最后一个完整事件接着写。同一个源文件名只保留一段，不另起 `{data_dir}/{task_id}/` 从位置 4 重拉，也不把已经封存的文件再封一次。
- **磁盘读不到：** open 分段读不到，或者还有未上传（不是 `UPLOADED`）的封存分段读不到，而且 checkpoint 还没有落在已上传的封存对象里：任务变成 `FAILED`。`last_error` 以 `SEGMENT_NOT_ON_WORKER` 开头，并写出缺失的分段路径。不会在新 worker 上新建目录继续拉。把该路径挂到这台 worker 上，或把分段拷过来，再 `POST /api/tasks/{id}/start`。
- **对象里已经有这段：** checkpoint 已经落在 `UPLOADED` 的封存对象里时，可以从对象接着拉。本地没有那个文件时，正在跑的进程用已经配好的上传客户端把对象读回来（和删除对象是同一个客户端），再从对象里的最后一个完整事件继续，不从位置 4 重拉这一份，也不因为本地文件不在就变成 `FAILED`。checkpoint 已经在下一个文件的位置 4，且已封存的行都是 `UPLOADED`，仍从下一个文件的位置 4 开始。
- **同一台机器：** `kill -9` 之后 adopt 再 start，仍用原来的 `{data_dir}/{task_id}/`，行为不变。保留策略不变：先删对象，再删目录行，再删本地文件。对象删除失败时 `last_error` 以 `OBJECT_PURGE_FAILED` 开头，本地文件留下；下次打开文件从下一个 binlog 文件继续，不会停在 `sealed file already exists`。

English: Precondition: every node that runs tasks (`worker`, `all-in-one`) must share one `data_dir` (the same path on the same shared storage), so each node can read the segments another node wrote at `binlog_files.file_path`. Without it, a takeover on another machine cannot read the open segment or sealed segments that are not `UPLOADED`, the task goes `FAILED` (`SEGMENT_NOT_ON_WORKER`) and backups stop until an operator mounts or copies the directory and starts the task. Since #421 that `FAILED` opens a CRITICAL `TASK_FAILED` finding and `/api/health` is not ok (the node holding the `_health` lease evaluates unowned tasks), and the old owner no longer rewrites it as `STOPPED`; that is an alert, not a substitute for shared storage. Alternatives for non-shared storage are listed in design 0009 phase 2 §24.5 and not implemented.

The lease moves to a live worker. The segment directory stays where the dead worker wrote it. That path is `binlog_files.file_path`. There is no new config key and no schema change. If this worker can read that directory, it continues from the last complete event there, keeps one file per source name, and does not open a fresh directory or seal the same file again. If the open segment, or a sealed segment that is not `UPLOADED`, is not readable and the checkpoint is not already inside a sealed `UPLOADED` object, the task stays `FAILED`. `last_error` starts with `SEGMENT_NOT_ON_WORKER` and names the missing path. Mount or copy that path here, then `POST /api/tasks/{id}/start`. A checkpoint already covered by a sealed `UPLOADED` object is read back by the running process, using the upload client already configured for deletes, and continued from its last complete event. The task does not fail only because the local file is gone. Same-host kill -9, adopt, then start still uses this worker's own directory. Retention is unchanged.

#### 3. 任务地址是 VIP，切换后指向了另一台 MySQL

- **能继续：** 源是 MySQL，GTID 已打开，新主库的 `@@gtid_executed` 包含这份任务已经存下的每一个事务，并且新主库多出来、备份还没有的事务仍在 binlog 里，而不只在 `@@gtid_purged`。任务封存旧主库的 open 分段，再用已执行 GTID 集合继续。旧主库的文件名不变。新主库的文件名是 `{server_uuid}.{原文件名}`。对象键里的身份也是写下该文件的那台服务器。`GET /api/tasks/{id}/events` 有一条 `SOURCE_SWITCHOVER`，`message` 写出旧身份、新身份，以及从已执行 GTID 集合继续。`GET /api/tasks/{id}/window` 在 GTID 链没有缺口时 `continuous` 为 true。`stop_datetime` 或 `stop_gtid` 跨过这次切换时，回放命令先列出旧主库的文件，再列出新主库的文件。
- **必须停下：** 没有 GTID（`LATEST` 或 `FILE_POS`）、新主库缺少备份里已经有的事务、这些事务已经被 purge，或源是 MariaDB。任务变成 `FAILED`。`last_error` 以 `SOURCE_SWITCHOVER` 开头，同时写出两台身份，并说明要对新主库新建任务、保留这份备份。不会把两台服务器的字节写进同一个文件。再次 `POST /api/tasks/{id}/start` 仍是这个错误。
- **Console 和指标：** 任务详情列出每一台服务器、哪一台是当前的，以及每次切换的旧身份、新身份、`file:pos` 和 GTID 集合。继续复制的运行中任务有一条说明，和普通运行中任务分开。停下的任务用白话写出原因，以及下一步：对新主库新建任务，保留这份备份，不要删除 `.source-chain`。文件表的「服务器」列写出第几台和完整身份，不只有文件名前缀。`GET /metrics` 的 `binlog_server_source_switchovers{task_id,outcome}` 里，`outcome` 是 `continued` 或 `stopped`。每种原因怎么处理、以及指回旧主库时不要做什么，见 [故障排查 5.4](troubleshooting.md#54-vip-换到了另一台-mysql)。
- **升级：** 没有新迁移，schema 仍是 6。升级后第一次启动把当时这个地址连上的 `server_uuid` 记成磁盘上已有文件的主人。升级前确认 VIP 仍指向写下这些文件的那台服务器。VIP 已经切走时，新建任务，不要让旧任务在新主库上续。
- **早期版本回切过的目录：** v0.5.57 或 0a84917a 上做过真实回切（A→B→A）的任务，A 回切后的文件沿用了 A 切走前的名字，目录行也被改指到后一份文件。升级后第一次 Start（含进程启动时自动续跑）先按切换事件里的 GTID 集合核对每个文件属于哪一段：能证明时把后一段改名为 `{A 的身份}~2.{binlog 文件名}`，补回第一段的目录行并重新上传核对，修 checkpoint 里的文件名，`.source-chain` 写成 A、B、A，事件里记一条 `STORAGE_REPAIRED`，不删任何文件；第一段那份文件本地已被清掉、只剩对象时，Start 先从对象存储取回并核对，再修复；修复完成前后台补传不碰这些行。不能证明（或取不回）时任务 `FAILED`，`last_error` 以 `STORAGE_INCONSISTENT` 开头并列出文件，`storage_alert` 同样列出，`/replay` 停在第一份有问题的文件之前，文件、目录行和对象存储都不改。修复后旧 build 写下的对象不再被引用，`STORAGE_REPAIRED` 的 `orphaned_objects=` 列出它们，确认恢复无误后可手工删除。检测靠切换事件：meta 库从较早备份恢复过的任务认不出来，按拒绝处理。处理和手工取回步骤见 [故障排查 5.4](troubleshooting.md#54-vip-换到了另一台-mysql)「早期版本写下的回切目录」。

English: A VIP that moves to a new MySQL primary keeps this task copying when GTID shows the new primary still has every stored transaction and has not purged the rest. The old open segment is sealed. New files are named `{server_uuid}.{binlog file}`. One `SOURCE_SWITCHOVER` event names both servers. `GET /window` reports whether the chain is continuous across that point. The Console task view lists each server, which one is current, and the switch file:pos and GTID set. A continued running task is marked as still copying. A stopped task states the reason and the next step: start a new task against the new primary, keep this backup, and do not delete `.source-chain`. The files table names the server that wrote each file. `binlog_server_source_switchovers{task_id,outcome}` is `continued` or `stopped`. The runbook for each stop reason and for failing back to the old primary is in troubleshooting section 5.4. Without GTID, when the new primary is missing or has purged transactions, or on MariaDB, the task fails with `SOURCE_SWITCHOVER` and does not mix the files. No schema change. Before upgrading, confirm the address still reaches the server that wrote the files on disk. A task directory that v0.5.57 or 0a84917a wrote across a real failback (A→B→A) reused A's first-stint names for the third stint. The first Start after the upgrade, including the automatic resume at process start, checks each file against the GTID sets recorded at each switch. When that proves the order it renames the third stint to `{A identity}~2.{binlog file}`, lists A's first-stint file in the catalog again and re-uploads it for verification, fixes the checkpoint file name, writes `.source-chain` as A, B, A, records `STORAGE_REPAIRED`, and deletes nothing. When A's first-stint file survives only as an object, Start fetches it back and checks it before repairing; until the repair the upload retry leaves those rows alone. When it cannot prove the order (or fetch the file) the task fails with `STORAGE_INCONSISTENT` naming the files, `storage_alert` names them too, `/replay` stops before the first one, and neither the files, the catalog, nor object storage change. After a repair the old build's objects are unreferenced; `STORAGE_REPAIRED` lists them after `orphaned_objects=` for manual deletion once a restore is verified. Detection relies on the switch events: a task whose meta database was restored from an older backup is not recognized; treat it as refused. See troubleshooting 5.4 for the steps, including fetching the file by hand.

#### 4. 远端对象存储抖动导致上传堆积
- **现象：** `binlog_server_upload_failures_total` 指标上涨。
- **说明：** 本地 binlog 复制流**不受任何影响**，仍在持续写入本地磁盘。
- **处理：** 待 S3 服务恢复后，调用补传接口重试：
  ```bash
  curl -X POST http://localhost:8080/api/tasks/{task_id}/files/retry-upload?limit=100 \
    -H "Authorization: Bearer ${TOKEN}"
  ```

---

## 7. 源库不可用时，用本地分段回放

<a id="replay-local-segments"></a>

English: [Replay local segments when the source is gone](#replay-local-segments-en).

源库已经不可用、手里只剩落盘文件时，用这一节按序号回放。回放 MySQL 源必须用 MySQL 自带的 `mysqlbinlog`，不要用 MariaDB 的。回放 MariaDB 源必须用 `mariadb-binlog`。7.3 在管道之前用 `mysqlbinlog --version` 确认客户端。下面写的是当前代码的行为。

### 7.1 文件在哪

分段在 `{data_dir}/{task_id}/`。`data_dir` 默认是进程工作目录下的 `./data`，对应环境变量 `BINLOG_SERVER_DATA_DIR`。`task_id` 是创建任务返回的 id，Quick Start 的第一个任务是 `1`。VIP 换到新主库之后，新主库的文件名是 `{server_uuid}.mysql-bin.NNNNNN`，不会覆盖旧主库的 `mysql-bin.NNNNNN`。回放先放旧主库的文件，再放新主库的文件。

单机模式下目录就在这个进程所在的机器上。集群模式下目录在执行该任务的 worker 本机，不在 control plane 上。

Day-1 已经拉到数据并在源上 `FLUSH LOGS` 之后，常见内容是：

```text
./data/1/mysql-bin.000003
./data/1/mysql-bin.000004.open.e1
```

`mysql-bin.NNNNNN` 是源库自己的 binlog 文件名。源库的 `log_bin` 前缀不同时，这里的前缀跟着变。

### 7.2 封存名和 `.open.e<epoch>`

不带 `.open.e<epoch>` 的文件已经封存。源库发出真实 rotate（例如 `FLUSH LOGS`）后，服务把当前文件 `rename` 成源文件名，字节不改。

`mysql-bin.000004.open.e1` 是还没封存的分段。`e` 后面的数字是这次运行的租约 epoch，单机第一次 `start` 是 `1`。后缀只在文件名上。文件从 4 字节 magic header `fe 62 69 6e`（`0xfe` + `bin`）开始，后面是已经 `fsync` 的事件原文。封存前后是同一串字节。

`mysqlbinlog` / `mariadb-binlog` 认这 4 个字节，不认文件名。把 `.open.e1` 的路径原样放进命令。`stop` 只关闭文件，不会做这次 `rename`。文件若只有这 4 个字节，说明还没有事件落盘，命令能打开它，输出里没有业务事件。

从源文件中部开始时（常见的 `LATEST`），源库会先下发 format description，它的 `end_log_pos` 常常是 126，小于当时的位点。第一个业务事件落盘时，这条 description 写在它前面，字节是源库下发的原文，所以 `mysqlbinlog --verify-binlog-checksum` 能解析后面的行事件。它不推进 checkpoint，也不拿它的时间算延迟。还没有业务事件时，文件仍只有这 4 个字节，停止后再启动不会退回 126。已经有事件的分段，下次 start 不会再写第二条。

每个序号只传一个文件，按序号从小到大：

- 这个序号只有封存名：传封存名。
- 这个序号只有 `.open.e<epoch>`：原样传这个路径。同一序号有多个 epoch 时，传数字最大的那个。
- 同一序号封存名和 `.open.e*` 都在：只传 epoch 最大的 `.open.e*`。正常 rotate 之后旧名字不会留下；两个都在，说明后一次写入没有覆盖已经封存的文件。

`GET /api/tasks/{id}/replay` 按这三条选出回放集。`paths` 每个序号一条，值就是 files API 的 `file_path`，open 分段仍带 `.open.e*`，原样交给 `mysqlbinlog` / `mariadb-binlog`。`limit` 与 files API 是同一窗口（默认 200，超出时保留序号最大的那段），窗口里仍是每个序号一条。`source.flavor` 为 `mysql` 时 `client` 是 `mysqlbinlog`，`client_hint` 是 `MySQL mysqlbinlog`；为 `mariadb` 时 `client` 和 `client_hint` 都是 `mariadb-binlog`。目录里没有分段时 `paths` 是 `[]`。files API 仍列出封存名和每个 epoch。Console 任务详情显示这条命令，点一次即可复制。

### 7.3 回放命令

先停止任务，让当前分段不再追加。监听地址按实际替换。开启了 API 鉴权时加上 `Authorization: Bearer`。进程已经退出时，跳过 `stop`，直接读磁盘。任务已经是 `FAILED` 或 `STOPPED` 时，这个 `stop` 返回 HTTP 400，正文 `cannot stop from state ...`，文件当时没有被打开，直接回放。

```bash
curl -fsS -X POST http://127.0.0.1:8080/api/tasks/1/stop
```

回放 MySQL 源必须用 MySQL 自带的 `mysqlbinlog`，不要用 MariaDB 的。回放 MariaDB 源必须用 `mariadb-binlog`。名叫 `mysqlbinlog` 的程序经常就是 MariaDB。Debian 上 `/usr/bin/mysqlbinlog` 与 `mariadb-binlog` 是同一个文件。管道之前先确认厂商：

```bash
mysqlbinlog --version
```

输出印着 MariaDB（例如 `mysqlbinlog from 11.8.6-MariaDB`）时，不要拿它回放 MySQL。这个客户端退出码是 0，并注入 binlog 文件里没有的 `SET @@session.check_constraint_checks=1`。MySQL 8.0 回答 `ERROR 1193 (HY000) Unknown system variable 'check_constraint_checks'`，管道在 `check_constraint_checks` 这里失败，一条数据都不进。文件没有坏。换成 `--version` 印着 MySQL 的官方 `mysqlbinlog`（例如 `Ver 8.0.46`）再执行下面的命令。

然后按源文件名序号从小到大，一次把全部文件交给同一个 `mysqlbinlog`。不要按文件循环。`set -o pipefail` 让客户端失败时整条管道失败，否则 shell 只看 `mysql` 的退出码。`--verify-binlog-checksum` 让中间文件被改坏时客户端非 0 退出，而不是 rc 0 写入错误数据。回放之后核对行数或 `@@gtid_executed`。下面就是上一节那两个文件：

```bash
set -o pipefail
mysqlbinlog --verify-binlog-checksum \
  ./data/1/mysql-bin.000003 \
  ./data/1/mysql-bin.000004.open.e1 \
  | mysql -h 127.0.0.1 -u root -p
mysql -h 127.0.0.1 -u root -p -Nse "SELECT COUNT(*) FROM db.tbl; SELECT @@gtid_executed"
```

MariaDB 源用 `mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum`，恢复端用 `mariadb`，文件顺序不变。`mariadb-binlog --version` 应印着 MariaDB。不加 `--skip-gtid-strict-mode` 时，MariaDB 11.4 的客户端在第一个文件后停下（`Binary logs are missing data for domain`），管道仍可能显示成功，后面的文件不会进库。MySQL 的 `mysqlbinlog` 没有 `--skip-gtid-strict-mode`。两个客户端都要 `--verify-binlog-checksum`。

```bash
set -o pipefail
mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum \
  ./data/1/mysql-bin.000003 \
  ./data/1/mysql-bin.000004.open.e1 \
  | mariadb -h 127.0.0.1 -u root -p
mariadb -h 127.0.0.1 -u root -p -Nse "SELECT COUNT(*) FROM db.tbl; SELECT @@gtid_current_pos"
```

管道右侧是恢复库。生产环境把 `./data` 换成 `data_dir`（部署示例里是 `/data/binlog-server/data`）。文件里已有的 GTID 事件会跟着这段输出执行。整段回放按上面的文件顺序，一次调用即可。

`LATEST` 从订阅成功之后的事件开始写。本地第一段不包含订阅之前已经写在源库该文件里的事件。

### 7.4 源已经没了，信磁盘、files API，还是对象存储

回放信磁盘上的字节。`{data_dir}/{task_id}/` 里仍保留的封存文件，加上还没封存的 `.open.e<epoch>`，就是已经 `fsync` 的全部分段。

standalone 没配 `meta_dsn` 时，任务和位点仍只在内存，分段在磁盘上：

- 进程还在、任务还在：`GET /api/tasks/{id}/files` 扫描 `{data_dir}/{task_id}/`。返回封存文件和 `.open.e<epoch>`。`file_name` 是源文件名，`file_path` 是磁盘路径，open 分段的 `file_path` 带 `.open.e<epoch>`，可直接交给 `mysqlbinlog` / `mariadb-binlog`。顺序按源文件序号升序；同一序号先封存名，再按 epoch 从小到大。`limit` 默认 200，超出时保留序号最大的那段，窗口内仍是升序。目录里没有分段时正文是 `[]`。磁盘扫描不知道事件位点，`start_pos` 和 `end_pos` 是 0，不要当成 checkpoint。Console 任务文件表的「文件」列是磁盘文件名，「磁盘路径」列是这些 `file_path`。
- 没有位点行时，`GET /api/tasks/{id}/checkpoint` 仍是 `404`，正文 `checkpoint not found`。磁盘扫描不编造 checkpoint。
- 进程退出后，用同一个 `data_dir` 再启动：`GET /api/tasks` 和 dashboard 列出仍有封存或 `.open.e<epoch>` 分段的 `{data_dir}/<task_id>/`，id 就是目录名。`GET /api/tasks/{id}/files` 与上面同一份磁盘扫描。没有位点行时 checkpoint 仍是 `404 checkpoint not found`。这一行没有源库账号。先 adopt，再 start。adopt 之前，`PUT /api/tasks/{id}` 和 `POST /api/tasks/{id}/start` 返回 `400`，正文是 `on-disk backup has no task metadata`，不会开始复制。
- `POST /api/tasks/{id}/adopt` 把 `cluster_key` 和 source 接到这个已经列出的遗留目录 id。请求体需要 `cluster_key` 和 `source`（`host`、`port`、`user`、`password`、`flavor`）。`name`、`start`、`storage` 可选。成功是 `200`，状态是 `STOPPED`，响应不返回密码。adopt 不会开始复制。没传 `start`，或 `start.mode` 为空时，保存的位点是 `FILE_POS`：`file` 是最高封存分段或 `.open.e*` 分段的源文件名，`pos` 是该分段的字节大小。显式 `start.mode` 会覆盖这个默认值。然后 `POST /api/tasks/{id}/start` 返回 `204`，新分段写在同一目录。原来的封存文件和 open 分段还在。配了 `meta_dsn` 时不会从磁盘发现这些目录，adopt 也不会从目录创建任务。对不是目录任务的目录做 adopt，返回 `404`，正文是 `task not found`。Console 任务详情对这条已列出的遗留目录显示「认领」，提交的就是这次 POST。界面保持 `STOPPED`，不回显密码。认领不会开始复制。启动仍是单独的启动操作。目录任务的编辑仍走 `PUT`。

`checkpoint not found` 表示没有位点行。分段仍在磁盘上。回放命令仍按 7.2：每个序号只传一个文件。files API 把同一序号的封存名和各个 epoch 都列出来，方便核对；不要把同一序号的每一行都塞进命令。要直接拿这组路径，用 `GET /api/tasks/{id}/replay`，或在 Console 任务详情复制回放命令。

配了 `meta_dsn` 时，files API 仍读 `binlog_files`。该任务有目录行时，顺序与上面的磁盘扫描相同：按源文件序号升序；同一序号先封存名，再按 epoch 从小到大。默认最多 200 条，超出时保留序号最大的那段，窗口内仍是升序。Console 任务文件表从上到下就是这个顺序。`OPEN` 行的 `file_name` 是源文件名，`file_path` 才是带 `.open.e<epoch>` 的磁盘路径。该任务一条目录都没有时，改用上面的磁盘扫描。checkpoint 的 `file` 和 `pos` 仍是最后一次 `fsync` 的源文件名和位点；没有位点行时仍是 404。选进回放命令的文件仍按 7.2。`GET /api/tasks/{id}/replay` 用的就是这份目录窗口。

对象存储只保存已经封存并且上传成功的文件。对象键是 `{upload.prefix/}{cluster_key}/{source_identity}/{封存文件名}`，没有 `.open.e`。`source_identity` 在 MySQL 上是 `server_uuid`，在 MariaDB 上是 `mariadb:<server_id>:<gtid_domain_id>`。正在写的分段不会出现在桶里。`UPLOAD_FAILED` 的封存文件仍在磁盘上。没配上传时桶是空的。

**丢盘时的 RPO（[#530](https://github.com/Fanduzi/BinlogServer/issues/530)）：** 分段只在源库切到下一个 binlog 文件时（`FLUSH BINARY LOGS`、写满 `max_binlog_size` 等）封存，封存之后才上传。正在写的 `.open.e<epoch>` 只在 `data_dir` 里。`data_dir` 所在的盘丢了，对象存储只能恢复到最后一次切换为止，之后已经 `fsync` 的事务全部丢失；写入少的源库可能几个小时都不切换。要限定这个窗口，在源库上定时执行 `FLUSH BINARY LOGS`（例如每 5–15 分钟），或调小 `max_binlog_size`。

English: **RPO if the disk is lost ([#530](https://github.com/Fanduzi/BinlogServer/issues/530)):** a segment is sealed, and only then uploaded, when the source moves to its next binlog file (`FLUSH BINARY LOGS`, reaching `max_binlog_size`, and so on). The open `.open.e<epoch>` segment exists only in `data_dir`. If the disk holding `data_dir` is lost, object storage restores only up to the last rotation; every transaction since then is lost, even though it was `fsync`ed, and a quiet source may not rotate for hours. To bound the window, run `FLUSH BINARY LOGS` on the source on a schedule (for example every 5–15 minutes), or lower `max_binlog_size`.

封存分段上传之后，`GET /api/tasks/{id}/files` 和 Console 任务文件表的「校验」列给出 `checksum`。`match` 表示桶里该对象和这份封存文件是同一串字节：对象 HEAD 的 ETag 与本地文件一致（不超过 16MiB 时是整文件 MD5，更大时是与这次上传相同的 16MiB 分片 ETag）。`mismatch` 表示这次核对已经完成且字节不同。`checksum` 写成 `match` 只发生在这次 ETag 核对通过之后。对象 HEAD 失败时 `checksum` 留空，这一行仍是 `UPLOADED`，空值不是已校验。`mismatch` 或 HEAD 失败时拉流继续。

复制循环下次打开文件时，会删掉修改时间早于 `storage.retention_days` 的其它已封存本地文件。当前这个 `.open.e<epoch>` 不删。保留清理也不删其它 open 分段，也不碰它们的对象。已经上传的封存分段会在同一次清理里从桶中删除，并删掉目录行。还在保留期内的对象不删。对象删除失败时本地文件留下，任务 `last_error` 以 `OBJECT_PURGE_FAILED` 开头，下次打开文件会再试。这次删除后来成功时，复制从下一个 binlog 文件继续，不会因为刚封存的文件已在磁盘上而停在 `sealed file already exists`。

配了对象存储、并且任务有目录（`meta_dsn`）时，过期的封存文件如果目录行是 `UPLOAD_FAILED` 或 `LOCAL_ONLY`，本地文件和目录行都留下。这是唯一一份拷贝，要等它上传成功。复制继续跑。这次跳过不写 `last_error`，也不进入 `RETRY_BACKOFF`。每个留下的文件追加一条任务事件 `RETENTION_SKIPPED_NOT_UPLOADED`。`message` 里有文件名和 `upload_state`，`GET /api/tasks/{id}/events` 能看到。本进程还在跑时，之后再打开别的 binlog 文件，不会为同一个文件再追加这条事件。跑保留清理的进程上，`GET /metrics` 的 `binlog_server_retention_blocked_files{task_id}` 是最近一次成功清理仍留下的这类过期文件数。下次清理把它们删掉后，这个数变为 0。进程重启后，在下一次打开文件并跑完保留清理之前，这个数是 0。后台补传或手动补传把行变成 `UPLOADED` 之后，下一次打开文件仍按原来的顺序删：先删对象，再删目录行，再删本地文件。已经是 `UPLOADED` 的行，以及 `OBJECT_PURGE_FAILED`，行为不变。没配上传时，本地清理也不变。

没配 `meta_dsn` 的单机没有目录行，保留清理看不出这个封存文件从没上传成功。按年龄清理仍会删掉本地封存文件，包括没进桶的那一份。对象存储中断超过本地保留天数时，不要把这种单机当成唯一副本。只跑控制面的进程不做保留清理，那边的这个 gauge 保持 0；任务事件仍在 `GET /api/tasks/{id}/events`。

`storage.local_retention_days` 和 `storage.bucket_retention_days` 可以分开配。省略或 `0` 等于 `storage.retention_days`，这时上面的单截止时间不变。桶保留短于本地保留时，创建或更新任务返回 HTTP 400。配了上传和目录，且桶保留更长时：修改时间早于本地保留、但仍在桶保留之内的 `UPLOADED` 封存文件只删本地。对象和目录行留下。文件列表的 `location` 是 `bucket`。`file_path` 仍是目录里的路径，磁盘上已经没有这个文件。分段下载、`replay`（`limit` 和 `stop_datetime`）和 `replay/archive` 仍从对象读。`locations` 里的 `bucket` 表示不要把该路径直接交给 `mysqlbinlog`，先下载。本地文件删掉之后，桶年龄用 `sealed_at`，没有则用 `uploaded_at`；都空则留下。超过桶保留后，对象、目录行和还在的本地文件一起删。未上传的 `UPLOAD_FAILED` / `LOCAL_ONLY` 仍按本地保留留下。没有目录时，更长的桶保留不生效。Console 任务详情里的本地保留和桶保留是这两个有效天数；文件表的位置列是 `location`。

源库以后又恢复、任务再次 `start` 并且连上源时，新的 epoch 会删掉其他 epoch 的 `.open.e*`。封存文件还在。要留住当前这段未封存的尾部，先把 `{data_dir}/{task_id}/` 复制出来。源已经连不上时，`start` 在打开本地文件之前失败，不会走到删除这一步。

### 7.5 恢复到一个时间点

全量备份由你自己恢复。Binlog Server 只给出从那个备份追到某个时间点所需的分段，以及一条 `mysqlbinlog` / `mariadb-binlog` 命令。

时间是 UTC。`stop_datetime` 必填，`start_datetime` 可选。`YYYY-MM-DD HH:MM:SS` 按 UTC 理解。每个序号仍只传一个文件，规则与 7.2 相同。选中的分段是事件头时间落在这个窗口里的那些：停止时间是开区间右端，与 `--stop-datetime` 相同；给了开始时间时，左端含这个时刻。这条查询看整份清单，不用回放接口的 `limit`。本地文件优先；本地没有时，只读封存且 `UPLOADED`、`object_key` 非空的对象。某个已选序号打不开时，响应是错误。窗口里没有分段时 `paths` 是 `[]`，`command` 是空字符串。

```bash
curl -G -sS "http://127.0.0.1:8080/api/tasks/1/replay" \
  --data-urlencode "stop_datetime=2024-01-01 01:30:00"
```

响应里的 `command` 已经带 `TZ=UTC` 和 `--stop-datetime`。给了开始时间时还有 `--start-datetime`。先恢复你自己的全量备份，再执行这条命令，把输出管道到恢复库。Console 任务详情可以填写这两个时间并复制同一条命令，也可以下载这个窗口的 tar：`GET /api/tasks/1/replay/archive` 使用同一对参数。参数和错误句子见 [API 参考「按时间点选取分段」](../reference/api.md#pitr-replay)。

同一秒里有多条事务时，用 `stop_gtid=<server_uuid>:<序号>` 停在那条事务之前。`command` 带 `--stop-position`，列出的分段收到这条 GTID 所在的文件为止。这条事务和它后面的事务都不放进去。`start_datetime` 可以和 `stop_gtid` 一起用。`stop_datetime` 与 `stop_gtid` 同时出现是 HTTP 400，正文 `stop_datetime and stop_gtid cannot both be set`。参数和错误句子见 [API 参考「停在某个 GTID 之前」](../reference/api.md#gtid-replay)。

---

## 8. Replay local segments when the source is gone

<a id="replay-local-segments-en"></a>

中文：[源库不可用时，用本地分段回放](#replay-local-segments).

Use this section when the source is gone and the only copy is the files on disk. Replaying a MySQL source requires MySQL's own `mysqlbinlog`, not MariaDB's. Replaying a MariaDB source requires `mariadb-binlog`. Section 8.3 checks the client with `mysqlbinlog --version` before the pipe. The behavior below is what the current code does.

### 8.1 Where the files are

Segments live in `{data_dir}/{task_id}/`. `data_dir` defaults to `./data` under the process working directory (`BINLOG_SERVER_DATA_DIR`). `task_id` is the id returned when the task was created. The first Quick Start task is `1`. After a VIP moves to a new primary, that server's files are named `{server_uuid}.mysql-bin.NNNNNN` and do not replace the old server's `mysql-bin.NNNNNN`. Replay lists the old server's files first.

On a standalone process the directory is on that machine. In cluster mode it is on the worker that is running the task, not on the control plane.

After a Day-1 pull and a source `FLUSH LOGS`, the directory usually looks like this:

```text
./data/1/mysql-bin.000003
./data/1/mysql-bin.000004.open.e1
```

`mysql-bin.NNNNNN` is the source's own binlog file name. A different `log_bin` prefix shows up here unchanged.

### 8.2 Sealed names and `.open.e<epoch>`

A file with no `.open.e<epoch>` suffix is sealed. After a real rotate from the source (for example `FLUSH LOGS`), the server `rename`s the current file to the source file name. The bytes stay the same.

`mysql-bin.000004.open.e1` is the segment that is still open. The number after `e` is the lease epoch of this run. The first `start` in a standalone process is `1`. The suffix is only on the name. The file starts with the 4-byte magic header `fe 62 69 6e` (`0xfe` + `bin`) and then the raw events that have been `fsync`ed. Sealing does not rewrite them.

`mysqlbinlog` and `mariadb-binlog` accept that header. Pass the `.open.e1` path as it is. `stop` closes the file and leaves the name in place. A file that is only those 4 bytes has no events yet. The tool opens it and prints no row or statement events.

A start in the middle of a source file, which is what `LATEST` does, receives a format description whose `end_log_pos` is often 126 and behind the dump cursor. That description is written in front of the first copied event, using the bytes MySQL sent, so `mysqlbinlog --verify-binlog-checksum` can decode the row events that follow. It does not move the checkpoint, and its timestamp is not lag. Until a later event arrives the file stays those 4 bytes, and stop then start does not rewind to 126. A segment that already has events does not gain a second description on the next start.

Pass one file per index, in ascending index order:

- Index has only the sealed name: pass that name.
- Index has only `.open.e<epoch>`: pass that path unchanged. If several epochs exist for one index, pass the highest epoch.
- Index has both a sealed name and `.open.e*`: pass only the highest-epoch `.open.e*` file. A successful rotate does not leave the old name behind. Both names mean a later write did not replace the sealed file.

`GET /api/tasks/{id}/replay` applies these three rules. `paths` is one entry per index. Each value is the files API `file_path`. An open segment still ends in `.open.e*` and is passed to `mysqlbinlog` or `mariadb-binlog` unchanged. `limit` is the same window as the files API (default 200; past that, the highest indexes). Inside the window there is still one path per index. When `source.flavor` is `mysql`, `client` is `mysqlbinlog` and `client_hint` is `MySQL mysqlbinlog`. When it is `mariadb`, `client` and `client_hint` are both `mariadb-binlog`. An empty directory returns `paths: []`. The files API still lists the sealed name and every epoch. The Console task detail shows this command and copies it in one click.

### 8.3 Replay command

Stop the task first so the current segment stops growing. Change the listen address to match the process. Add `Authorization: Bearer` when API auth is on. If the process has already exited, skip `stop` and read the files. When the task is already `FAILED` or `STOPPED`, this `stop` returns HTTP 400 with body `cannot stop from state ...`. The file is not open then. Replay it directly.

```bash
curl -fsS -X POST http://127.0.0.1:8080/api/tasks/1/stop
```

Replaying a MySQL source requires MySQL's own `mysqlbinlog`, not MariaDB's. Replaying a MariaDB source requires `mariadb-binlog`. The binary named `mysqlbinlog` is often MariaDB. On Debian, `/usr/bin/mysqlbinlog` is the same file as `mariadb-binlog`. Check the client before the pipe:

```bash
mysqlbinlog --version
```

If that prints MariaDB (for example `mysqlbinlog from 11.8.6-MariaDB`), do not use it against MySQL. The client exits 0 and injects `SET @@session.check_constraint_checks=1`, which is not in the binlog file. MySQL 8.0 answers `ERROR 1193 (HY000) Unknown system variable 'check_constraint_checks'`. The pipe fails at `check_constraint_checks` with 1193, and no rows land. The files are not corrupt. Use the official MySQL `mysqlbinlog` (`--version` prints MySQL, for example `Ver 8.0.46`), then run the command below.

Replay in source-file index order. Pass every file to one `mysqlbinlog`. Do not loop one file at a time. `set -o pipefail` makes a client failure fail the pipeline; without it the shell only reports `mysql`. `--verify-binlog-checksum` makes a corrupted file exit non-zero instead of loading the wrong rows with rc 0. After the pipe, check a row count or `@@gtid_executed`. These are the two files from the layout above:

```bash
set -o pipefail
mysqlbinlog --verify-binlog-checksum \
  ./data/1/mysql-bin.000003 \
  ./data/1/mysql-bin.000004.open.e1 \
  | mysql -h 127.0.0.1 -u root -p
mysql -h 127.0.0.1 -u root -p -Nse "SELECT COUNT(*) FROM db.tbl; SELECT @@gtid_executed"
```

On a MariaDB source, use `mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum` and `mariadb` with the same files in the same order. `mariadb-binlog --version` should print MariaDB. Without `--skip-gtid-strict-mode`, the MariaDB 11.4 client stops after the first file (`Binary logs are missing data for domain`) while the pipe can still look successful, so later files never land. MySQL's `mysqlbinlog` does not have `--skip-gtid-strict-mode`. Both clients take `--verify-binlog-checksum`.

```bash
set -o pipefail
mariadb-binlog --skip-gtid-strict-mode --verify-binlog-checksum \
  ./data/1/mysql-bin.000003 \
  ./data/1/mysql-bin.000004.open.e1 \
  | mariadb -h 127.0.0.1 -u root -p
mariadb -h 127.0.0.1 -u root -p -Nse "SELECT COUNT(*) FROM db.tbl; SELECT @@gtid_current_pos"
```

The right-hand side is the restore server. In production, replace `./data` with `data_dir` (the deployment samples use `/data/binlog-server/data`). GTID events already stored in the files are part of this output. Replay the files in this order, in one invocation.

A `LATEST` task writes events from the moment the subscription is up. The first local segment does not contain events that were already in that source file before the subscription.

### 8.4 Disk, the files API, or object storage

Replay the bytes on disk. Sealed files still under `{data_dir}/{task_id}/`, plus the `.open.e<epoch>` segment that has not been sealed, are the segments that have been `fsync`ed.

Standalone with no `meta_dsn` still keeps tasks and checkpoints in memory. The segments are on disk:

- While the process is up and the task still exists, `GET /api/tasks/{id}/files` scans `{data_dir}/{task_id}/`. It returns sealed files and `.open.e<epoch>` segments. `file_name` is the source file name. `file_path` is the on-disk path. An open segment's `file_path` includes `.open.e<epoch>` and is the path to pass to `mysqlbinlog` or `mariadb-binlog`. Order is ascending source index. The same index lists the sealed name first, then open epochs from low to high. `limit` defaults to 200 and, past that, keeps the highest indexes, still ascending inside the window. An empty directory returns `[]`. The disk scan does not know event offsets, so `start_pos` and `end_pos` are 0. Do not treat them as a checkpoint. The Console task files table shows the on-disk name in the file column and these `file_path` values in the on-disk path column.
- With no checkpoint row, `GET /api/tasks/{id}/checkpoint` stays `404` with body `checkpoint not found`. The disk scan does not invent a checkpoint.
- After the process exits and a new one starts with the same `data_dir`, `GET /api/tasks` and the dashboard list `{data_dir}/<task_id>/` directories that still contain sealed or `.open.e<epoch>` segments. The id is the directory name. `GET /api/tasks/{id}/files` uses the same disk scan. With no checkpoint row, checkpoint stays `404 checkpoint not found`. The row has no source credentials. `PUT /api/tasks/{id}` and `POST /api/tasks/{id}/start` return `400` with body `on-disk backup has no task metadata` and do not start replication.
- `POST /api/tasks/{id}/adopt` attaches source identity to that same id. The body requires `cluster_key` and `source` (`host`, `port`, `user`, `password`, `flavor`). `name`, `start`, and `storage` are optional. Success is `200`. The response shows that id, the source fields with `password` omitted, and state `STOPPED`. Adopt does not start replication. When `start` is omitted, or `start.mode` is empty, the saved start is `FILE_POS`: `file` is the source name of the highest sealed or `.open.e*` segment under `{data_dir}/{id}/`, and `pos` is that file's size in bytes. An explicit `start.mode` of `LATEST`, `FILE_POS`, or `GTID` overrides that. Then `POST /api/tasks/{id}/start` returns `204`. The task enters `STARTING` or `RUNNING`, and new bytes are written in the same directory as the next `.open.e<epoch>`. The sealed files and the open segments that were already there stay. A configured `meta_dsn` does not discover these directories, and adopt does not create a task from a directory in that mode. Adopting an id that is not a catalog task returns `404` with body `task not found`. The Console task detail shows Adopt for that listed leftover row and submits this same POST. The task stays `STOPPED`, the password is not shown, and replication does not start. Start is still the separate start action. Edit on a catalog task still uses `PUT`.

`checkpoint not found` means there is no checkpoint row. The segments are still on disk. The replay command still follows section 8.2: one file per index. The files API lists every sealed name and every epoch for that index so you can see them. Do not pass every row for one index. For the selected paths, use `GET /api/tasks/{id}/replay`, or copy the replay command from the Console task detail.

With `meta_dsn`, the files API still reads `binlog_files` when that task has catalog rows. Order matches the disk scan above: ascending source index, and for one index the sealed name before open epochs. It returns at most 200 rows by default and, past that, keeps the highest indexes, still ascending inside the window. An `OPEN` row's `file_name` is the source file name. `file_path` is the on-disk path that includes `.open.e<epoch>`. When the catalog has no rows for that task, the API uses the disk scan above. Checkpoint `file` and `pos` are still the source file name and position of the last `fsync`. A missing checkpoint row is still 404. Choose replay arguments with section 8.2. `GET /api/tasks/{id}/replay` uses this same catalog window. The Console files table lists these rows from top to bottom in this order.

Object storage receives a file only after it is sealed and the upload succeeds. The object key is `{upload.prefix/}{cluster_key}/{source_identity}/{sealed file name}`, with no `.open.e`. `source_identity` is the MySQL `server_uuid`, or `mariadb:<server_id>:<gtid_domain_id>` for MariaDB. The segment still being written is not in the bucket. A sealed file in `UPLOAD_FAILED` is still on disk. With upload unconfigured, the bucket is empty.

After that upload, `GET /api/tasks/{id}/files` and the Checksum column in the Console task files table show `checksum`. `match` means the object in the bucket is the same bytes as that sealed file: the object HEAD ETag equals the local file (the whole-file MD5 at or under 16MiB, and the same 16MiB multipart ETag as the upload when the file is larger). `mismatch` means that comparison finished and the bytes differ. `checksum` is `match` only after the ETag comparison holds. When the object HEAD fails, `checksum` is empty, the row stays `UPLOADED`, and that empty value is not verified. Replication keeps pulling for `mismatch` and for a failed HEAD.

The next time the replication loop opens a file, it deletes other sealed local files whose modification time is older than `storage.retention_days`. The current `.open.e<epoch>` file stays. Retention does not delete other open segments, and it does not delete an object for an open segment. A sealed segment that was uploaded is deleted from the bucket in that same purge, and its catalog row is removed. A segment still inside retention stays in the bucket. If the object delete fails, the local file stays, `last_error` begins with `OBJECT_PURGE_FAILED`, and the next file open tries the delete again. When that delete succeeds, replication continues on the next binlog file. It does not stay in retry with `sealed file already exists` for the file just sealed.

When object storage is configured and the task has a catalog (`meta_dsn`), an expired sealed file whose row is `UPLOAD_FAILED` or `LOCAL_ONLY` stays on disk with its catalog row. That file is the only copy until a later upload succeeds. Replication keeps running. The skip does not set `last_error` and does not enter `RETRY_BACKOFF`. Each kept file appends one task event `RETENTION_SKIPPED_NOT_UPLOADED`. The message names the file and its `upload_state`. `GET /api/tasks/{id}/events` returns it. While this process keeps running, opening another binlog file does not append that event again for the same file. On the process that runs retention, `GET /metrics` exposes `binlog_server_retention_blocked_files{task_id}` as how many of those expired files the latest successful pass is still keeping. The gauge drops when a later pass deletes them. After a restart it stays 0 until the next file open runs retention again. After background retry or a manual retry makes the row `UPLOADED`, the next file open purges that segment as before: the object, then the catalog row, then the local file. Already-`UPLOADED` rows and `OBJECT_PURGE_FAILED` are unchanged. With upload not configured, local retention is unchanged.

Standalone without `meta_dsn` has no catalog row, so retention cannot tell that the sealed file never uploaded. Age retention still deletes the local sealed file, including one that never reached the bucket. Do not use that mode as the only copy of binlogs you still need when object storage is down for longer than the local retention. A control-plane-only process does not run retention, so this gauge stays 0 there. The task event is still on `GET /api/tasks/{id}/events`.

`storage.local_retention_days` and `storage.bucket_retention_days` can be set apart. Omitted or `0` means `storage.retention_days`, and the single cutoff above is unchanged. Create or update rejects a bucket retention shorter than the local retention with HTTP 400. With upload and a catalog, and a longer bucket retention, a sealed `UPLOADED` file whose modification time is past the local retention and still inside the bucket retention is removed from local disk only. The object and the catalog row stay. The files list `location` is `bucket`. `file_path` remains the catalog path and the file is not on disk. Segment download, `replay` (limit and `stop_datetime`), and `replay/archive` still read the object. A `bucket` entry in `locations` means do not pass that path to `mysqlbinlog` until you download it. After the local file is gone, bucket age is `sealed_at`, or `uploaded_at` when `sealed_at` is empty. A row with neither timestamp stays. Past the bucket retention, the object, the catalog row, and any remaining local file are purged together. An unuploaded `UPLOAD_FAILED` or `LOCAL_ONLY` file still stays, aged by the local retention. Without a catalog, a longer bucket retention is not applied. The Console task detail shows both effective retentions. The files table location column is `location`.

If the source comes back and a later `start` connects for a task that already has metadata, the new epoch deletes `.open.e*` files from other epochs. Sealed files stay. Copy `{data_dir}/{task_id}/` first when you still need the unsealed tail. A task adopted from a leftover directory does not do that delete: start opens the next `.open.e<epoch>` in the same directory and leaves the existing sealed and open segments in place. When the source is unreachable, `start` fails before it opens a local file, so it does not reach that delete. Files older than `storage.retention_days` can still be removed when a file is opened, except an unuploaded sealed file that a catalog is keeping as described above.

### 8.5 Restore to a datetime

You restore the full backup yourself. Binlog Server returns the segments that carry that backup forward to a datetime, and one `mysqlbinlog` or `mariadb-binlog` command.

Times are UTC. `stop_datetime` is required. `start_datetime` is optional. `YYYY-MM-DD HH:MM:SS` is read as UTC. One file per index still follows section 8.2. A segment is included when its event-header times meet the window: the stop time is the exclusive end, the same rule as `--stop-datetime`. When a start time is set, that instant is included, the same rule as `--start-datetime`. This query reads the whole inventory. It does not apply the replay `limit`. A local file wins. A missing local sealed file is read from object storage only when that row is `UPLOADED` and `object_key` is non-empty. If one selected segment cannot be opened, the response is an error. An empty window returns `paths: []` and an empty `command`.

```bash
curl -G -sS "http://127.0.0.1:8080/api/tasks/1/replay" \
  --data-urlencode "stop_datetime=2024-01-01 01:30:00"
```

`command` already includes `TZ=UTC` and `--stop-datetime`. A start time adds `--start-datetime`. Restore your own full backup, then run that command and pipe it into the restore server. The Console task detail accepts both times, copies the same command, and can download that window: `GET /api/tasks/1/replay/archive` takes the same parameters. The parameter list and error sentences are in [API reference section 5.7](../reference/api.md#pitr-replay).

When several transactions share that second, pass `stop_gtid=<server_uuid>:<n>` to stop before that one transaction. The command uses `--stop-position` and lists segments through the file that contains the GTID. That transaction and everything after it stay out. `start_datetime` can be combined with `stop_gtid`. Sending `stop_datetime` and `stop_gtid` together is HTTP 400 with the body `stop_datetime and stop_gtid cannot both be set`. The parameter list and error sentences are in [API reference section 5.8](../reference/api.md#gtid-replay).
