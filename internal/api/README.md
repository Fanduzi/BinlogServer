# internal/api Module

## Files
| File | Responsibility |
|------|---------------|
| `server.go` | HTTP server/router 组装、路由注册（含 `/healthz`、`/auth/config` 与 `/api/health`） |
| `auth.go` | 路由级鉴权配置与认证中间件、ServerOption 定义 |
| `task_records_status_test.go` | 任务记录不可用时改动请求返回 503 `TASK_RECORDS_UNAVAILABLE`、状态冲突返回 409，不再 500 |
| `health_degraded_test.go` | 打开的 CRITICAL finding（含未能持久化的）使 `/api/health` 返回 503 degraded，`/healthz` 不受影响 |
| `health_upload_tls_test.go` | 启动探针的 x509 使 `/api/health` 返回 503 `UPLOAD_TLS`；校验和匹配的补传成功后 `resolveFinding` 清掉它，回到 200 |
| `findings.go` | `GET /api/tasks/{id}/findings` 与 `GET /api/findings`（ADR 0009 结论汇的读取面） |
| `metrics_findings.go` | 结论汇指标：`binlog_server_finding_open` 始终至少一条序列，另有 reported/sink_errors/sink_pending/store_active |
| `metrics_health.go` | F2：`binlog_server_task_healthy{task_id,reason}` 以及 progress age、upload lag、open CRITICAL。没有评估结果时输出一条 `task_id=""`、`reason="ok"`、值为 1 的序列 |
| `metrics_health_test.go` | 评估器（恒运行，无模式开关）写出的 verdict 变成 `task_healthy` 序列 |
| `metrics_verify.go` | 阶段 3 巡检指标：`binlog_server_task_last_verified_timestamp`、`binlog_server_verify_bytes_total`、`binlog_server_verify_pass_incomplete`，以及 unverifiable、digest backfill、size unverifiable、deferred。`binlog_server_restore_drill_last_success_timestamp{task_id}` 只在有演练通过后才发射（没开或没通过过都不出序列，ADR 0009 阶段 3 §12） |
| `verifier_api_test.go` | 工人发现缺本地文件或坏对象后，`GET /api/tasks/{id}/findings` 返回该 finding，`/api/health` degraded，`/metrics` 带巡检序列 |
| `auth_status_test.go` | 鉴权失败状态码回归测试（一律 401） |
| `rate_limiter.go` | 基于 IP 的令牌桶限流器 |
| `metrics_prometheus.go` | `/metrics` 采集与输出：一次 scrape 只读一份 `ListClusterObservation`，失败 5xx，不在 Collect 里再读一遍后记日志并吐空计数。`binlog_server_replication_backlog_transactions{task_id}` 为源 GTID 最大序号减去持久化 checkpoint 最大序号（按两集合共同存在的 GTID key 求和、不小于 0，跳过 `STOPPED`/`STOPPING`/`FAILED` 任务以免输出陈旧积压，优先采用与 `SourceGTIDSet` 同一探测时刻快照的 `SourceGTIDCheckpointSet` 以消除高吞吐下的抓取时间偏斜，无可用样本时输出空 `task_id` 哨兵 0）。`upload_retry` 计数包含后台对已封存失败文件的补传。`binlog_server_upload_tls_failures_total` 是上传 TLS 握手失败次数。`binlog_server_retention_blocked_files{task_id}` 是 runner 最近一次成功保留清理仍留下的过期未上传封存文件数，清理掉之后变为 0。`binlog_server_recovery_breaks{task_id}` 是该任务保留链的缺口数。`binlog_server_recovery_earliest_age_seconds{task_id}` 是最早可恢复事件距现在的秒数。`binlog_server_source_switchovers{task_id,outcome}` 按 `source_chain` 计：`continued` 是继续复制的切换数（相同的相邻事件只算一次），`stopped` 是仍未解决的停止数，任务恢复运行后回到 0；读到的任务两个序列都有。同一个 scrape 还注册 Go/Process 采集器（`go_goroutines`、`process_resident_memory_bytes`、`process_open_fds` 等），所以控制面的 `/metrics` 也带运行时序列；`WorkerMetricsHandler(src, auth)` 供 `cluster.role=worker` 健康口挂载，输出运行时 + 本 worker 负责任务的 `binlog_server_task_*` / `binlog_server_verify_*` 序列并在启用 `api.auth.protect_metrics` 时校验凭证 |
| `metrics_backlog_test.go` | 验证事件持续流入但持久化 checkpoint 落后时 `binlog_server_replication_backlog_transactions` 报非零积压、追平后归零，验证高吞吐突发下同刻配对快照不被时间偏斜压零，以及控制面无本地事件进度时仍可由源 GTID 探测与持久化 checkpoint 计算积压 |
| `tracing.go` | HTTP 入站 tracing middleware（OTel span） |
| `handlers_tasks.go` | 任务相关 API 处理（CRUD、批量创建、启动停止（`OperatorError` 按 409/503 返回）、`POST /api/tasks/{id}/adopt`、checkpoint 返回下次 Start 的 file/pos 与匹配时的 gtid_set（GTID 任务含打开分段里已完整的事务，还没有 checkpoint 行时不返回 `updated_at`）、`/replay` 在有损坏分段时停在它之前并带 `warning`、`GET /api/tasks/{id}/files` 带 `location` 和算出的 `source_identity`、`GET /api/tasks/{id}/files/{name}` 分段字节（本地优先，缺失时可读已上传封存对象）、`GET /api/tasks/{id}/replay` 的 `locations` 与 `paths` 对齐，在带 `stop_datetime` 时返回 UTC 定点窗口和命令（`set -o pipefail`，客户端加 `--verify-binlog-checksum`，MariaDB 另加 `--skip-gtid-strict-mode`，注释要求同一 shell 管道并核对行数或 GTID；标准输出仍是 SQL），在带 `stop_gtid` 时停在该 MySQL GTID 事件之前，在带 `start_gtid_set` 时从恢复库已执行集合续上并跳过已包含事务、`storage_alert` 在列表、dashboard 和 `GET /api/tasks/{id}` 上出现：checkpoint 或分段与已落盘事务不一致时 `code` 为 `STORAGE_INCONSISTENT`。任务 JSON 含 `desired_run`（`RUN` 或 `STOP`）。`GET /api/tasks/{id}/window` 返回保留链最早/最晚 UTC 事件时间、连续性和缺口，同一个分段里的 GTID 序号空洞也是缺口、`GET /api/tasks/{id}/replay/archive` 把同一回放窗口打成一个 ustar、source lookup 读集群观测同一份 store 抄本再 `SameSourceHost` 过滤、summary/dashboard 用状态与按源 GROUP BY 计数，任务行走 LIMIT/OFFSET；启动/停止失败的 HTTP 状态映射收拢在 `writeTaskActionError`） |
| `handlers_cluster.go` | 集群观测：overview / workers 任务计数读 `ListClusterObservation`（有 store 时全库所有权抄本，不是任务页过滤，也不是启动内存名单）。无心跳的进程内主人 `standalone` 不计入 `worker_count`，overview 置 `single_process` |
| `cluster_observation_test.go` | HTTP 缝测试：过滤后的 dashboard 汇总 ≠ 集群人数；store 主人/状态变化反映到 overview/workers/metrics；单机 + meta 的 overview `worker_count` 与 `/api/workers` 一致；lookup 读同一份 store 抄本；无 store 仍用内存名单；`/metrics` 一次 scrape 只读一份 store 抄本 |
| `gettask_fail_loud_test.go` | HTTP 缝测试：有 store 时 `GET /api/tasks/{id}` store 未找到 404、其它 store 错误 5xx，不退回内存旧主人/epoch 抄本；没有 store 仍读内存名单 |
| `source_chain_test.go` | HTTP 缝测试：继续和停止的 `source_chain`、重复停止只算一次、文件 `source_identity` 与 `source_server`，以及 `binlog_server_source_switchovers` 的两个 outcome；没有任务时空 `task_id` 为 0 |
| `swagger.go` | Swagger UI 与嵌入式 `swagger.json` 处理器，运行时将 `info.version` 注入为当前二进制版本，无 `swaggo/swag` 运行时依赖 |
| `swagger_test.go` | 验证 `/swagger/doc.json` 版本注入、静态资源与生产二进制不链接 `testing` / `golang.org/x/tools` / `swaggo/swag` |
| `swagger_docs_only.go` | swagger 注释占位 |
| `server_test.go` | HTTP 测试替身。内存 task store 用互斥锁保护，后台 runner 和 HTTP 读可以同时碰到同一份 map |
| `replay_archive_test.go` | 回放 tar 的 HTTP 覆盖。本包测试进程把 `TMPDIR` 指到自己的目录，泄漏计数只看这个目录。只数缝目录、不看进程临时目录的回归在 `internal/tasks` |

## Exports
- `NewServer(taskService, ...ServerOption) http.Handler` - 创建 API 服务器
- `WithAuth(AuthConfig) ServerOption` - 注入认证配置
- `WithTracing(TracingConfig) ServerOption` - 注入 tracing 配置
- `WithRateLimit(RateLimiterConfig) ServerOption` - 注入限流配置
- `WithVersion(string) ServerOption` - 注入当前二进制版本号供 Swagger 文档展示
- `GET /api/summary` - 返回兼容既有字段的任务计数；`starting` 单独统计 STARTING，`running` 仅统计 runner ready 后的 RUNNING。有 `TaskDashboardRollup` 时状态计数走 SQL `GROUP BY`，不把匹配行整表读入内存。
- `GET /api/dashboard` - 控制台任务观测唯一读取：返回同口径 summary（`starting` 与 `running` 独立）、任务明细与 source 聚合。状态计数与按源 `task_count`/`running`/`starting` 来自 `CountTaskStates` / `CountTasksBySource`；任务行是 `ListTasksPage` 的 LIMIT/OFFSET 页，复制进度只取该页。`normal`/`delayed` 与 RUNNING 的 `abnormal` 用 RUNNING id 引用分类，不加载整行。`total`、`summary.total` 与按源 `task_count` 仍是同一过滤集。无 rollup 的 store 仍用一次过滤读取做计数。没有 task store 时，这一页包含仍有分段的磁盘目录，Console 用现有任务表和文件表展示它们。
- `GET /api/sources/lookup` - 按 host/port 查任务 id。有 store 时读集群观测同一份 `ListClusterObservation`（`store.ListTasks`）抄本，再用 `SameSourceHost` 过滤；store 错误返回 5xx，不退回启动时的内存名单。没有 store 时仍读同一份名单，含仍有分段的磁盘目录。
- `GET /api/cluster/overview` / `GET /api/workers` / `GET /metrics` 的任务与主人计数共用 `ListClusterObservation`：有 store 时读 `store.ListTasks` 全库抄本，store 错误返回 5xx，不退回启动时的内存名单；没有 store 时仍读同一份名单，含仍有分段的磁盘目录。主人计数不把无 owner 的磁盘目录算进 worker。`/metrics` 一次 scrape 只读一份抄本。任务页 dashboard 过滤汇总不是集群人数。单机进程的主人 `standalone` 在没有心跳时不进入 overview 的 worker 列表，`worker_count` 为 0 且 `single_process` 为 true（与 `/api/workers` 的空列表同一人数）；该 id 一旦有心跳，overview 与 `/api/workers` 用同一条在线状态和 `last_seen_at`。
- `GET /api/tasks/{id}` - 按 id 读单个任务。源库不可达的 Stop，或还没确认 KILL 掉的残留连接，会带 `pending_dump_cleanup`（`connection_id`、`host`、`port`、`warning`，schema 3 还有 `process_local`）。正在拉的 dump 用 `held` 记在列里，响应里不出现。`RUNNING` 上的残留也会出现这个字段。`STOPPED` 之后这个字段还在。没有这一列时只有拉过这条 dump 的进程能返回它。没有残留连接时这个字段不出现。有 store 时 store 未找到返回 404，其它 store 错误返回 5xx，不把内存里的旧主人/epoch 抄本当成 200，也不改扫磁盘。没有 store 时先读内存名单；没有该 id 但 `{data_dir}/{id}` 仍有分段时返回只读身份（`STOPPED`，无 source）。有服务器链或 `SOURCE_SWITCHOVER` 时多一个 `source_chain`，否则该字段不出现，已有字段仍在顶层。
- `GET /api/tasks` - 返回 `{items,total,limit,offset}` 任务页，不是控制台任务观测来源。页序为数字 id 升序；支持 host/port/state 过滤，host 与 lookup/dashboard 共用 `SameSourceHost`；cluster/mysql 走 `ListTasksPage`（COUNT + `ORDER BY CAST(id AS UNSIGNED), id LIMIT/OFFSET`），standalone 切内存快照，并在没有 store 时并上仍有分段的 `{data_dir}/<id>`。默认 limit=100，limit 必须为 1..500，超过 500 返回 400 `invalid limit`。
- `POST /api/tasks/batch` - 接收 `items` 数组（1..100 个现有创建请求），整包 envelope 错误返回 400 且不创建；合法 envelope 按顺序逐项调用 `CreateTaskFromSpec`，返回 200 的 `{index,cluster_key,task|error}` 结果数组。

## Dependencies
- Upstream: `internal/app` - 应用启动时注入
- Downstream: `internal/tasks` - 任务服务接口
- Metrics: `github.com/prometheus/client_golang`
- Tracing: `go.opentelemetry.io/otel`

## Features
- 认证：支持 Bearer Token 或 API Key；凭证缺失、格式错误或不匹配一律 401（Bearer 模式带 `WWW-Authenticate`），不返回 403；`/healthz` 与 `/ui/*` 默认匿名，`/metrics` 与 `/api/*` 可配置保护。`/ui/*` 不挂鉴权中间件，浏览器可以打开 Console，在设置里粘贴凭证；Console 先读匿名的 `GET /auth/config`（`enabled`/`mode`/`header`/`scheme`，不含凭证）决定发哪个头。Bearer scheme 不区分大小写（RFC 7235），scheme 与 token 之间可用空格或 tab。`api.auth.enabled=true` 时 `/swagger/*` 使用保护 `/api/*` 的同一鉴权中间件（跟 `enabled`，不跟 `protect_api`）。`sanitizeTask` 在响应中清空 `source.password`（解密仅供内部使用）。
- 创建任务：`CreateTaskFromSpec` 整包校验通过后才落库；400 返回 JSON `{"error","code"}`（元数据只读拒绝写库同样返回 400，通用 store 错误保持 500，standalone 任务记录文件锁定或保存失败仍返回 503 `TASK_RECORDS_UNAVAILABLE`）。批量创建复用同一入口，单项错误不阻塞后续项，成功任务脱敏返回。
- 更新任务：`PUT /api/tasks/{id}` 改 source、start、storage 或 `cluster_key` 时返回 200，并让 `spec_revision` 加一（元数据只读拒绝写库返回 400 且状态不变，通用 store 错误保持 500，standalone 记录不可用仍返回 503）。正在拉流的那一条仍用旧配置，直到 Close 返回；控制回路再用新配置开一条。只改 `name` 不增加修订号。响应里的 `source.password` 仍被清空。
- 源身份：`GET /api/sources/lookup` 与 dashboard/summary/list 的 host 过滤共用 `tasks.SameSourceHost`。lookup 任务名单有 store 时走集群观测同一份 `ListClusterObservation` 抄本，不是启动内存快照。回环别名（localhost、127/8、::1，含括号 IPv6）是同一台源，端口仍严格匹配；非回环 host 保持修剪后的原文精确匹配且不做 DNS 解析。
- 健康检查：`GET /healthz` 文本 `ok`（存活探针）；`GET /api/health` JSON `{"status":"ok"}`，有打开的 CRITICAL finding 时 503 `{"status":"degraded","reasons":[...]}`（#395）。启动探针的非 TLS 失败，以及连续 3 轮对象范围没查完，都写在 `detail`，不改变 `status`，HTTP 仍是 200。探针或上传的 TLS 传输失败是 `UPLOAD_TLS`，HTTP 503；上传或补传成功，或探针文本被替换之后，回到 200（`health_upload_tls_test.go`）。已经 degraded 时 `detail` 仍在
- 可恢复窗口：`GET /api/tasks/{id}/window` 只读。任务不存在是 404 `task not found`。响应含 `continuous`、`earliest`、`latest`、`breaks`；MySQL 且链里有 GTID 事件时还有 `gtid_set`。不改变 `GET /replay` 的选出和错误。
- 覆盖与还原计划：`GET /api/tasks/{id}/coverage?at=` 或 `?gtid=`（恰一个），`GET /api/coverage?source=host:port` 带同样的点，`POST /api/tasks/{id}/restore-plan`（`at`、`gtid`、`latest` 恰一个，可带 `full_backup_gtid`）。窗口外是 200 且 `covered: false`。错误的方法是 405。集群模式是 501 `coverage is not supported in cluster mode yet`。`limit` 被忽略。
- 文件观测：`GET /api/tasks/{id}/files` 返回当前 `OPEN` segment 与历史 `SEALED` 文件。配置了 file store 且该任务有目录行时，仍返回元数据结果，顺序与磁盘扫描相同：源序号升序，同一序号先封存再 open epoch，`limit` 保留序号最大的窗口。未配置 file store，或该任务目录为空时，扫描 `{data_dir}/{task_id}` 的封存文件、`.sealed.e<epoch>` 和 `.open.e<epoch>`，按源序号升序；`file_name` 是源文件名，`file_path` 是磁盘路径。同一源文件名的每个 epoch 各是一行，Console 文件表一行一段。`GET /api/tasks/{id}/checkpoint` 返回下次 Start 会继续的 file/pos。本地 open 分段有完整事件时用该事件，不用文件大小，也不用文件行里的 0。存储的 checkpoint 与该 file+pos 相同则响应带 `gtid_set`。没有本地事件时返回存储的 checkpoint。epoch 大于 1 只有在目录里没有这段尾部的行时才把 pos 回拨到 4。能读到 `binlog_files.file_path` 时，从该目录最后一个完整事件续。checkpoint 已在封存 `UPLOADED` 对象内时不回拨。open 分段读不到时仍返回存储的 checkpoint，Start 以 `SEGMENT_NOT_ON_WORKER` 失败，不新建目录。两者都没有仍是 404 `checkpoint not found`。文件列表里未知的 `end_pos` 是 JSON null，Console 对应单元格为空。本进程能读到的分段，目录终点未知或只是续传光标（start 等于 end）时，改成文件事件的真实区间；已经记下的真实区间（end 大于 start）保持原值。只有对象、本机没有文件的行保持库存值，历史 0 在 JSON 里是 null。`file_name` 仍是源文件名。没有 task store 时，重启后 dashboard 与 `GET /api/tasks` 列出仍有分段的目录，该 id 的 files 用同一扫描；Console 任务表点开即可看到磁盘路径，表从上到下就是接口返回的顺序。`GET /api/tasks/{id}/files/{name}` 下载清单里的一个文件名（封存名或 `*.open.e*`），响应是 `application/octet-stream`，`Content-Disposition` 的 filename 就是这个 basename。本进程 `{data_dir}/{id}/{name}` 存在时只读本地，正文长度是打开时的文件大小，OPEN 分段在 RUNNING 和 STOPPED 都可下。本地没有这个文件时，封存行 `upload_state=UPLOADED` 且 `object_key` 非空，并且本进程已配置对象上传，则从该对象读取，正文长度是打开对象时的大小。`LOCAL_ONLY`、`UPLOAD_FAILED`、空 `object_key`、没有本地文件的 open 分段、未配置上传，仍是 404 `segment not found on this process`。不跟 catalog `file_path`。`/`、`\`、`..` 返回 400。任务不存在是 404。`GET /api/tasks/{id}/replay` 在同一窗口上每个序号只返回一条 `file_path`：封存名和 `.open.e*` 同时存在时取 epoch 最大的 open 路径；`paths` 为空数组表示没有分段。`client` / `client_hint` 来自 `source.flavor`（`mysql` → `mysqlbinlog` / `MySQL mysqlbinlog`，`mariadb` → `mariadb-binlog`）。`GET /api/tasks/{id}/replay` 带 `stop_datetime` 时改为 UTC 定点窗口：可选 `start_datetime`，每个序号仍一条路径，`command` 带 `--stop-datetime` 和按需的 `--start-datetime`。无法解析的时间是 400 纯文本。空窗口是 200，`paths` 为 `[]`，`command` 为空；`start_datetime` 等于 `stop_datetime` 也是这个空窗口，不是 400。开始时间晚于停止时间仍是纯文本 400。不带这两个参数时仍是 `limit` 窗口，响应没有 `command`。`limit` 不是单个 `[1, 100000]` 范围内的纯十进制正整数（拒绝重复 `limit` 参数、前导 `+`/空格/零及超大值）时 `/replay` 和 `/replay/archive` 都是 400 `invalid limit: must be a positive integer`；和定点参数同时给时忽略，并在 `warning`（archive 为 `X-Replay-Warning`）里说明（#307、#312，`replay_limit.go` / `replay_limit_test.go`）。`GET /api/tasks/{id}/replay/archive` 用同一个 `limit` 把这些 basename 打成一个 `application/x-tar`（ustar），`Content-Disposition` 文件名是 `task-{id}-replay.tar`。带了 `stop_datetime` 时 tar 成员改为定点窗口。每个成员的字节与 `GET /api/tasks/{id}/files/{name}` 相同：本地文件优先，本地没有时只读封存且 `UPLOADED`、`object_key` 非空的对象。没有分段时 200 且是空 tar。任一选中分段打不开，响应该错误且正文不是半个 tar。鉴权与其它 `/api/tasks/*` 相同。不带时间参数时，files 列表和原来的 JSON replay 窗口不变。更新或启动这种只读身份返回 400 `on-disk backup has no task metadata`。`POST /api/tasks/{id}/adopt` 把 `cluster_key` 和 source 接到同一 id，返回 200，密码脱敏，状态仍是 `STOPPED`。没传 `start.mode` 时起点是最高分段字节大小的 `FILE_POS`。有 task store 时不从磁盘发现任务，也不从磁盘 adopt。
- 状态汇总：summary/dashboard 保留既有计数键，并新增 `starting`；STARTING 不混入 `running`。有元数据 rollup 时计数是 SQL `GROUP BY`。
- Source 聚合：dashboard source 项保留 `running`，并新增独立 `starting` 状态计数。按源计数同样是 `GROUP BY` 存储的 host/port，回环别名不并成一行。
- 任务观测：控制台只信 dashboard。任务列表与 dashboard 任务行走 SQL LIMIT/OFFSET；dashboard/summary 不再为计数调用 `Limit=0` 的整表读取。`total`、`summary.total` 与按源计数仍是同一过滤集。非法 state/limit/offset/port 返回 400，limit 超过 500 返回 `invalid limit`。
- 限流：基于 IP 的令牌桶限流，默认 100 req/s，burst 200
- Tracing：OTel HTTP span（可选）

## Validation Pilot (P4)
- Gin binding + validator 校验：
  - `/api/sources/lookup`（`host`/`port` 必填 + 端口格式校验）
  - `/api/tasks/{id}/files/retry-upload`（`limit` 范围 1..1000，默认 100）
  - `/api/tasks/{id}/upload-failures/reasons`（`limit` 范围 1..200，默认 20）
- task、replication 与 dashboard 响应保留 `FAILED` 状态及稳定的 `last_error`，供管理台直接展示。源错误包括 `SOURCE_ACCESS_DENIED`、`SOURCE_UNREACHABLE`、`SOURCE_LOG_BIN_OFF`、`SOURCE_IDENTITY_UNAVAILABLE`、`SEGMENT_NOT_ON_WORKER`。本地不可恢复错误是 `SEALED_FILE_EXISTS` 与 `CHECKPOINT_WRITE_FAILED`。租约 epoch 不匹配不会把任务行写成 `FAILED`。
- RUNNING 且 dump 已在源 tip（`ReplicationProgress.AtTip`）时，`delay_seconds` 是 JSON 数字 0（字段在，不是省略）且 `status` 为 `NORMAL`，即使 `last_event_at` 仍是旧 event header。还没有事件时间样本时省略 `delay_seconds`，Console 继续显示 `--`。仍在追位点的 catch-up 继续按 `now - last_event_at` 计算 DELAYED。阈值仍是 30 秒。

## Maintenance

- GET /api/tasks 和 /api/tasks/{id} 的任务带 `open_findings`（与 /api/dashboard 相同的计数，0 也显示）。
- GET /api/tasks/{id}/replay 对 `location` 为空（本机缺失且无已上传对象）的选中分段保留 `paths`，并在 `warning` 中点名提示。
