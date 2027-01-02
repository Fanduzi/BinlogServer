# 配置参数详解

本文档详细说明所有配置参数及其作用。

## 1. 配置优先级

```
默认值 < 配置文件 < 环境变量
```

环境变量命名规则：`BINLOG_SERVER_<FIELD_NAME>`

例如：
- `listen_addr` → `BINLOG_SERVER_LISTEN_ADDR`
- `meta_dsn` → `BINLOG_SERVER_META_DSN`

### 1.1 敏感信息保护（重要）

**推荐使用环境变量占位符**，避免在配置文件中明文存储敏感信息：

```yaml
# 推荐：使用 ${ENV_VAR} 占位符
meta_dsn: "${BINLOG_SERVER_META_DSN}"
upload:
  access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"
  secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"

# 不推荐：明文存储敏感信息（启动时会警告）
meta_dsn: "root:password123@tcp(127.0.0.1:3306)/db"
```

**占位符语法：** `${ENV_VAR_NAME}`

启动时，系统会自动将 `${ENV_VAR}` 替换为对应的环境变量值。如果环境变量未设置，则保留原占位符。

**安全警告：** 如果配置文件中包含明文敏感信息（DSN、密码、密钥），启动时会打印警告：

```
config warning: key "meta_dsn" appears to contain plaintext sensitive value; prefer ${ENV_VAR} or environment injection
```

**敏感字段列表：**
- `meta_dsn` - 元数据库连接串
- `upload.access_key` - 对象存储 Access Key
- `upload.secret_key` - 对象存储 Secret Key
- `api.auth.bearer_token` - API Bearer Token
- `api.auth.api_key` - API Key

明文告警比较的是配置文件原文，不是展开后的值。所以 `api.auth.bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"` 在环境变量已经设成具体令牌时也不会告警。

### 1.2 数字必须能解析

整型和浮点配置写成非数字时，进程拒绝启动，不再把值当成 0。例如 `health.sweep_interval_sec: abc`、`1.5` 或 `""` 的错误分别是 `health.sweep_interval_sec: invalid integer "abc"`、`invalid integer "1.5"` 和 `invalid integer ""`。浮点字段的错误是 `tracing.sample_ratio: invalid number "abc"`。同一个键经环境变量写入非数字时同样拒绝。

### 1.3 布尔只接受 true 或 false

布尔配置只接受 `true` 和 `false`（大小写不限，环境变量同理）。`yes`、`no`、`on`、`off`、`1`、`0` 都会在启动时拒绝，错误形如 `api.auth.enabled: invalid boolean "yes"`。这样 `yes` 不会被当成 `false` 而把鉴权关掉。环境变量覆盖同样校验，错误里的键名仍是 YAML 键。

## 2. 完整配置示例

```yaml
# 服务监听地址
listen_addr: ":8080"

# 数据存储目录
data_dir: "./data"

# 元数据库连接串（推荐使用环境变量占位符）
meta_dsn: "${BINLOG_SERVER_META_DSN}"

# 运行模式：standalone 或 cluster
mode: "standalone"

# 集群配置（cluster 模式）
cluster:
  role: "all-in-one"           # control-plane / worker / all-in-one
  worker_id: ""                # 可选，不配置则自动生成并持久化
  worker_health_listen_addr: "" # 仅 role=worker 时生效
  lease_ttl_sec: 15            # 租约有效期（秒）
  lease_renew_interval_sec: 5  # 续租间隔（秒）
  lease_grace_sec: 30          # 宽限期（秒）
  failover_policy: "rebuild_current_file"
  side_kill: "off"             # off | auto。auto 只用于到 meta 的直连

# 上传配置（可选）
upload:
  endpoint: ""
  bucket: ""
  access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"  # 推荐使用环境变量
  secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"  # 推荐使用环境变量
  region: ""
  prefix: ""
  use_ssl: true               # 默认 true（HTTPS）。明文 HTTP 端点必须写 false

# API 鉴权配置
api:
  auth:
    enabled: false             # 是否启用鉴权（默认不启用）
    mode: "bearer"             # 鉴权模式：bearer | api_key
    bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
    api_key: ""
    api_key_header: "X-API-Key"
    protect_api: false         # 是否保护 /api/* 路由
    protect_metrics: false     # 是否保护 /metrics 路由

# HTTP 超时配置
http:
  control_plane:               # control-plane API 服务超时
    read_header_timeout_sec: 5
    read_timeout_sec: 30
    write_timeout_sec: 30
    idle_timeout_sec: 120
  worker_health:               # worker 健康检查服务超时
    read_header_timeout_sec: 3
    read_timeout_sec: 10
    write_timeout_sec: 10
    idle_timeout_sec: 30

# 日志配置
log:
  level: "info"                # debug / info / warn / error
  encoding: "json"             # json / console
  file: "./logs/binlog-server.log"
  max_size_mb: 100             # 单文件最大大小（MB）
  max_backups: 7               # 保留旧文件最大数量
  max_age_days: 30             # 保留旧文件最大天数
  compress: false              # 是否压缩旧文件
  rotate_interval: "24h"       # 定时轮转间隔
```

## 3. 参数详解

### 3.1 基础配置

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `listen_addr` | string | `:8080` | HTTP API 监听地址 |
| `data_dir` | string | `./data` | binlog 文件存储目录 |
| `mode` | string | `standalone` | 运行模式 |

### 3.2 元数据库配置

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `meta_dsn` | string | - | MySQL 连接字符串。cluster 模式必需。standalone 为空时任务加密写在 `{data_dir}/.tasks.enc`。写成 `${BINLOG_SERVER_META_DSN}` 而该变量没有设置时，启动失败并指出变量名（`BINLOG_SERVER_META_DSN is not set; leave meta_dsn empty for standalone mode`）。把变量设成空字符串则是 standalone。 |
| `meta.tls.mode` | string | `disabled` | 到 meta 的 TLS：`disabled`、`preferred`、`required`、`verify-ca`、`verify-identity`。省略等于 `disabled`，DSN 原样使用，包括 DSN 里已有的 `tls=`。其它模式拒绝 DSN 里已有的 `tls=`。`meta_dsn` 为空时，非 `disabled` 拒绝启动（`meta.tls is set but meta_dsn is empty`）。standalone 和 cluster 用同一套改写。 |
| `meta.tls.ca` | string | - | PEM 文件路径。`verify-ca` 和 `verify-identity` 必需。其它模式拒绝。启动时读取；错误写路径，不写文件内容。 |
| `meta.tls.cert` | string | - | 客户端证书 PEM。和 `meta.tls.key` 同时设置或同时为空。`disabled` 和 `preferred` 拒绝。 |
| `meta.tls.key` | string | - | 客户端私钥 PEM。和 `meta.tls.cert` 同时设置或同时为空。解析失败只报 `meta.tls: invalid client certificate or key`，不把私钥写进日志或错误。 |
| `meta.tls.server_name` | string | 拨号主机 | 只用于 `verify-identity`。证书主机名必须匹配它；为空则用 DSN 里的主机。其它模式拒绝。 |

meta 的 `preferred` 是驱动自带的 `tls=preferred`，不能带客户端证书。能改明文问候包的攻击者去掉 `CLIENT_SSL` 后，`preferred` 会降级为明文；需要防护时用 `required`、`verify-ca` 或 `verify-identity`。`required` 必须加密，不校验证书。`verify-ca` 必须加密，证书链必须接到 `meta.tls.ca`，不检查主机名。`verify-identity` 在此之上还检查主机名。拨号错误带 `meta.tls:` 前缀；`server_name` 写成 `metadb.example` 也不会省掉这个前缀。环境变量是 `BINLOG_SERVER_META_TLS_MODE`、`BINLOG_SERVER_META_TLS_CA`、`BINLOG_SERVER_META_TLS_CERT`、`BINLOG_SERVER_META_TLS_KEY`、`BINLOG_SERVER_META_TLS_SERVER_NAME`。决定见 `docs/adr/0012-connection-tls.md`。

没配 `meta_dsn`，或该任务的 `binlog_files` 一条目录都没有时，`GET /api/tasks/{id}/files` 扫描 `{data_dir}/{task_id}/`，列出封存文件和 `.open.e<epoch>` 分段。standalone 用同一个 `data_dir` 重启后，任务列表和 dashboard 会列出仍有这些分段的目录，id 就是目录名，files 用同一套扫描；没有源库账号，不能启动。配了 `meta_dsn` 时不从磁盘发现任务。`file_name` 是源文件名，`file_path` 是磁盘路径，open 分段的 `file_path` 保留 `.open.e<epoch>`。`start_pos` 和 `end_pos` 是 0。磁盘扫描不编造 checkpoint：没有位点行时 `GET /api/tasks/{id}/checkpoint` 仍是 `404`，正文是 `checkpoint not found`。该任务已有目录行时以目录为准，磁盘上多出来的文件不会列出。store 出错不会退回磁盘。用磁盘分段回放见 [部署指南「源库不可用时，用本地分段回放」](deployment.md#replay-local-segments)（English: [Replay local segments when the source is gone](deployment.md#replay-local-segments-en)）。

**DSN 格式：**

```
user:password@tcp(host:port)/database?parseTime=true
```

**推荐：使用环境变量占位符避免明文密码**

```yaml
meta_dsn: "${BINLOG_SERVER_META_DSN}"
```

```bash
# 设置环境变量
export BINLOG_SERVER_META_DSN="root:pass@tcp(127.0.0.1:3306)/binlog_server_meta?parseTime=true"
```

### 3.3 集群配置

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `cluster.role` | string | all-in-one | 角色：control-plane / worker / all-in-one |
| `cluster.worker_id` | string | 自动生成 | Worker 唯一标识（可选，不配置则自动生成并持久化） |
| `cluster.worker_health_listen_addr` | string | - | Worker 健康检查地址（仅 role=worker 时生效） |
| `cluster.lease_ttl_sec` | int | 15 | 租约有效期（秒） |
| `cluster.lease_renew_interval_sec` | int | 5 | 续租间隔（秒） |
| `cluster.lease_grace_sec` | int | 30 | 宽限期（秒） |
| `cluster.failover_policy` | string | rebuild_current_file | 仍接受该值。接管不靠这个键切换。分段目录是 `binlog_files.file_path`，见[部署指南 6.3 第 2 节](deployment.md) |
| `cluster.side_kill` | string | off | `off` 或 `auto`。缺省不演练。`auto` 只用于到 meta 的直连；会解析 SQL 的代理后面不要开 |
| `cluster.storage` | string | per_node | `per_node` 或 `shared`。登记进 meta 后，另一边的值拒绝认领 |

**角色说明：**

| 角色 | 职责 |
|------|------|
| `control-plane` | 提供 API、管理任务状态机、不执行任务 |
| `worker` | 接管并执行任务、不提供 API（仅健康检查） |
| `all-in-one` | 同时提供 API 和执行任务 |

**worker_id 自动生成：**

如果 `cluster.worker_id` 为空，系统会自动生成 UUID 并持久化到 `{data_dir}/.worker-id` 文件，重启后保持不变。

### 3.3.1 参数关系与推荐值（租约/认领/注册）

下表给出术语与真实配置项映射，避免把逻辑名和 YAML 名混淆：

| 逻辑名 | 真实配置项/实现 | 语义 |
|------|------|------|
| `lease.ttl` | `cluster.lease_ttl_sec` | 任务 lease 和 worker registration 的租期 |
| `lease.renew_interval` | `cluster.lease_renew_interval_sec` | 任务 lease 续租周期；worker registration 续租周期也复用该值 |
| `lease.grace_period` | `cluster.lease_grace_sec` | lease 续租报错后允许继续运行的宽限窗口 |
| `cluster.claim_interval` | 固定值 `2s`（`internal/app/app.go`） | worker 轮询认领 `STARTING` 任务的间隔（当前无配置项） |
| `worker registration ttl/renew` | 复用 `cluster.lease_ttl_sec`/`cluster.lease_renew_interval_sec` | 注册租期与续租周期，无独立 YAML 参数 |

推荐关系（至少满足）：

```text
lease_renew_interval_sec < lease_ttl_sec < lease_grace_sec
```

推荐起步值：

- `cluster.lease_ttl_sec = 15`
- `cluster.lease_renew_interval_sec = 5`
- `cluster.lease_grace_sec = 30`

说明：

- 以上也是当前默认值（见 `internal/config/config.go`）。
- worker registration 的 TTL/续租周期复用 cluster lease 参数（见 `internal/app/app.go` 的 `effectiveWorkerRegistrationTTL` 与 `effectiveWorkerRegistrationRenewInterval`）。
- 当 `lease_renew_interval_sec >= lease_ttl_sec` 时，worker registration 续租周期会被自动收敛到 `ttl/2`（`internal/app/app.go`），但任务 lease 仍建议显式配置成 `renew < ttl`。

哪些是“租期”，哪些是“单次调用超时”：

- 租期/周期参数：`cluster.lease_ttl_sec`、`cluster.lease_renew_interval_sec`、`cluster.lease_grace_sec`、claim interval(2s)。
- 单次调用超时（固定代码值，不是配置项）：worker registration `Renew` / `Release` 与 heartbeat `Upsert` 都使用 `context.WithTimeout(..., 2*time.Second)`（`internal/app/app.go`）。

反模式示例：

- `renew_interval` 过短（如 `1s`，且实例较多）会导致 MySQL 元数据写放大，出现续租抖动与日志风暴。
- `ttl` 接近 `renew_interval`（如 `ttl=6, renew=5`）在短时网络抖动下容易误判失租。
- `grace_period <= ttl` 会让续租瞬断时过快触发 `TASK_LEASE_GRACE_EXCEEDED`，增加非必要停机。

### 3.4 上传配置

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `upload.endpoint` | string | - | S3 兼容端点 |
| `upload.bucket` | string | - | 存储桶名称 |
| `upload.access_key` | string | - | Access Key（推荐使用环境变量占位符） |
| `upload.secret_key` | string | - | Secret Key（推荐使用环境变量占位符） |
| `upload.region` | string | - | 区域 |
| `upload.prefix` | string | - | 对象前缀 |
| `upload.use_ssl` | bool | true | 是否使用 HTTPS。省略等于 true。明文 HTTP 端点（MinIO、没开 TLS 的 RGW）必须写成 `false`，否则上传和 HEAD 会在 TLS 握手失败。失败原文是 `first record does not look like a TLS handshake` 或 `server gave HTTP response to HTTPS client`，并提示设置 `upload.use_ssl: false` 或改端点，不会提示 `upload.tls.ca_file`。已经写成 `true` 或 `false` 的配置不变。`upload.endpoint` 是 `host[:port]`，不能带 `://`；写成 `http://...` 时启动失败，错误说明默认已是 HTTPS，并提示对明文端点设置 `upload.use_ssl: false`。 |
| `upload.tls.ca_file` | string | - | 对象存储的 PEM CA。空则用系统信任库。设置后，这个客户端只信任该文件里的证书，主机名仍然检查。只在 `upload.use_ssl: true` 时允许；明文客户端配了它会启动失败。文件在创建客户端时读取。文件不存在或里面没有证书，启动错误写出路径，不写出 PEM。环境变量是 `BINLOG_SERVER_UPLOAD_TLS_CA_FILE`。HTTPS 客户端从 minio-go 的默认传输建起（环境变量代理、拨号和读头超时），设置了 `ca_file` 时只替换 `RootCAs`。私有 CA 的 HTTPS 端点不把这份 CA 放进系统信任库时，上传和 HEAD 第一次就返回原文 x509，并提示设置 `upload.tls.ca_file`，启动探针不会把它写成 2 秒超时。主机名不匹配（`x509.HostnameError`）提示主机名不符，不提示 `ca_file`。协议版本不匹配和 `remote error: tls:` 这类握手 alert 保留原文、不加提示，同样是 `UPLOAD_TLS` 并计入 `binlog_server_upload_tls_failures_total`，启动探针不写成 2 秒超时。其它 TLS 错误保留原文、不加提示。每次 TLS 传输失败打 WARN，`/api/health` 变为 degraded（503），reason 以 `UPLOAD_TLS` 开头。校验和匹配的上传或补传成功，或探针文本被换成非 TLS 错误，这个 reason 就清掉，`/api/health` 回到 200。非 TLS 的上传失败不清。桶不存在这类探针失败仍只写 detail，status 保持 ok。 |
| `upload.grace_sec` | int | 900 | 上传落后超过这么多秒才算 UPLOAD_LATE。不能为负 |
| `upload.grace_task_sec` | map | 空 | 按任务 id 覆盖 `upload.grace_sec`。每个值必须是正整数 |

**推荐配置：**

```yaml
upload:
  endpoint: "s3.amazonaws.com"
  bucket: "my-bucket"
  access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"
  secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"
  region: "us-east-1"
  prefix: "binlog-backup/"
  use_ssl: true
```

```bash
# 设置环境变量
export BINLOG_SERVER_UPLOAD_ACCESS_KEY="AKIAXXXX"
export BINLOG_SERVER_UPLOAD_SECRET_KEY="secret"
```

### 3.5 日志配置

日志使用 zap + lumberjack，支持**按大小 + 按时间**双重轮转。

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `log.level` | string | info | 日志级别：debug / info / warn / error |
| `log.encoding` | string | json | 输出格式：json / console |
| `log.file` | string | - | 日志文件路径（为空则输出到 stdout） |
| `log.max_size_mb` | int | 100 | 单文件最大大小（MB），超过则轮转 |
| `log.max_backups` | int | 7 | 保留旧文件的最大数量 |
| `log.max_age_days` | int | 30 | 保留旧文件的最大天数 |
| `log.compress` | bool | false | 是否压缩旧文件 |
| `log.rotate_interval` | duration | 24h | 定时轮转间隔（0 则禁用定时轮转） |

**配置示例：**

```yaml
log:
  level: "info"
  encoding: "json"
  file: "./logs/binlog-server.log"
  max_size_mb: 100      # 单文件超过 100MB 自动轮转
  max_backups: 7        # 最多保留 7 个旧文件
  max_age_days: 30      # 旧文件超过 30 天自动删除
  compress: false       # 不压缩旧文件
  rotate_interval: "24h" # 每 24 小时强制轮转一次
```

**轮转机制说明：**

| 触发条件 | 行为 |
|----------|------|
| 文件大小 > max_size_mb | 立即轮转（lumberjack 自动处理） |
| 距上次轮转 > rotate_interval | 定时器触发 Rotate()（即使文件很小） |
| 文件数量 > max_backups | 删除最旧文件 |
| 文件年龄 > max_age_days | 删除过期文件 |

**环境变量：**

```bash
export BINLOG_SERVER_LOG_LEVEL="debug"
export BINLOG_SERVER_LOG_ENCODING="console"
export BINLOG_SERVER_LOG_FILE="/var/log/binlog-server/app.log"
export BINLOG_SERVER_LOG_MAX_SIZE_MB="200"
export BINLOG_SERVER_LOG_MAX_BACKUPS="14"
export BINLOG_SERVER_LOG_MAX_AGE_DAYS="60"
export BINLOG_SERVER_LOG_COMPRESS="true"
export BINLOG_SERVER_LOG_ROTATE_INTERVAL="12h"
```

### 3.6 API 鉴权配置

**鉴权默认行为与安全约束：**
- **Loopback 监听：** 监听 `127.0.0.1` / `localhost` / `::1` 时，鉴权默认可关闭（`api.auth.enabled=false`），方便本地开发调试。
- **非 Loopback 监听：** 监听 `:8080`、`0.0.0.0:8080` 或任何内网/公网 IP 时，系统启动时严格检查：`api.auth.enabled` 必须为 `true`，且 `protect_api` 与 `protect_metrics` 必须同时为 `true`，否则严格退出。
- **保护标志默认值行为：** 当配置 `api.auth.enabled: true` 时，若未显式指定 `protect_api` 与 `protect_metrics`，配置加载器会自动将它们缺省视为 `true`（无需手动冗余指定）。若显式配置为 `false`，则非 Loopback 监听与 `PRODUCTION=true` 均会报错拦截。

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `api.auth.enabled` | bool | false | 是否启用鉴权（非 Loopback 监听必须为 true） |
| `api.auth.mode` | string | bearer | 鉴权模式：`bearer` 或 `api_key` |
| `api.auth.bearer_token` | string | - | Bearer Token（推荐使用环境变量占位符，保护开启时必填） |
| `api.auth.api_key` | string | - | API Key（推荐使用环境变量占位符，保护开启时必填） |
| `api.auth.api_key_header` | string | X-API-Key | API Key 所在的请求头名称 |
| `api.auth.protect_api` | bool | false (enabled 时缺省视为 true) | 是否保护 `/api/*` 路由 |
| `api.auth.protect_metrics` | bool | false (enabled 时缺省视为 true) | 是否保护 `/metrics` 路由 |

**鉴权模式说明：**

| 模式 | 客户端使用方式 | 适用场景 |
|------|--------------|----------|
| `bearer` | `Authorization: Bearer <token>` | 标准 Bearer 认证，适合微服务与 Web 客户端 |
| `api_key` | `X-API-Key: <key>`（可自定义头名） | 简单自动化脚本调用 |

**路由保护范围矩阵 (v0.5.6)：**

| 路由 | 未开启鉴权 (`enabled=false`, 仅限 Loopback) | 开启鉴权 (`enabled=true`) |
|------|---------|-------------------|
| `/healthz` | **始终开放 (无鉴权)** | **始终开放 (无鉴权)**，供 LB/K8s 探活 |
| `/metrics` | 开放 | **受保护** (要求 Token / Key) |
| `/api/*` | 开放 | **受保护** (要求 Token / Key) |
| `/swagger/*` | 开放 | **受保护** (跟从 `api.auth.enabled` 拦截，不跟 `protect_api`) |
| `/ui/*` | 开放 | **开放**（页面和静态资源不鉴权；页面里的 `/api/*` 仍要 Token） |

> 浏览器打开 `/ui/` 不需要事先带 `Authorization`。`/api/*` 返回 401 时，控制台弹出设置框，填入 bearer token。Swagger 没有这个输入框，`/swagger/*` 仍用 curl 或反向代理注入请求头。`/healthz` 始终开放。控制台启动时读一次匿名的 `GET /auth/config`（返回 `enabled`、`mode`、请求头名和 scheme，不含任何凭证）：bearer 模式发 `Authorization: Bearer <token>`，api_key 模式把设置框里的值放进 `api_key_header` 配置的头。服务端按 RFC 7235 不区分大小写匹配 `Bearer` scheme（`bearer`、`BEARER` 都可以）。

**开发环境配置（默认，无鉴权）：**

```yaml
api:
  auth:
    enabled: false
    protect_api: false
    protect_metrics: false
```

**生产环境配置（启用鉴权）：**

```yaml
api:
  auth:
    enabled: true
    mode: "bearer"
    bearer_token: "${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
    protect_api: true
    protect_metrics: true
```

```bash
# 设置环境变量
export BINLOG_SERVER_API_AUTH_BEARER_TOKEN="your-secure-token-here"
```

**使用 Bearer Token 调用 API：**

```bash
curl -H "Authorization: Bearer your-secure-token-here" \
  http://localhost:8080/api/tasks
```

浏览器打开 `http://<host>:<port>/ui/`，在设置里粘贴同一个 bearer token。不需要在地址栏或 curl 之外先准备 `Authorization` 头。



**使用 API Key 调用 API：**

```yaml
# 配置
api:
  auth:
    enabled: true
    mode: "api_key"
    api_key: "${BINLOG_SERVER_API_AUTH_API_KEY}"
    api_key_header: "X-API-Key"
    protect_api: true
```

```bash
# 调用
curl -H "X-API-Key: your-api-key-here" \
  http://localhost:8080/api/tasks
```

**配置验证规则：**

- `enabled=false` 时，`protect_api` 和 `protect_metrics` 必须为 `false`（否则启动报错）
- `enabled=true` 且启用保护时，必须配置对应的凭证（`bearer_token` 或 `api_key`）
- `mode` 只能是 `bearer` 或 `api_key`

**生产环境认证警告：**

当 `api.auth.enabled=false` 时，启动时会显示黄色警告：

```
⚠️  SECURITY WARNING: API authentication is DISABLED
   For production, set api.auth.enabled=true and configure your auth method.
   See docs/security.md for details.
```

如果设置环境变量 `PRODUCTION=true`，则服务拒绝在未启用认证时启动：

```bash
export PRODUCTION=true
./binlog-server --config config.yaml
# Error: api.auth.enabled must be true in PRODUCTION mode
```

### 3.7 API 限流配置

为防止 API 滥用，Binlog Server 内置了基于 IP 的令牌桶限流器：

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `api.rate_limit.enabled` | bool | true | 是否启用限流 |
| `api.rate_limit.requests_per_second` | float | 100 | 每秒请求数上限 |
| `api.rate_limit.burst` | int | 200 | 突发容量 |

**限流机制说明：**

- 基于**客户端 IP** 维度限流（支持 `X-Forwarded-For` 和 `X-Real-IP` 头）
- 使用令牌桶算法，允许短时突发流量（burst）
- 超过限制返回 HTTP 429：`{"error":"rate limit exceeded","code":429}`

**配置示例：**

```yaml
api:
  rate_limit:
    enabled: true
    requests_per_second: 100  # 100 req/s
    burst: 200                # 允许短时突发到 200
```

**环境变量：**

```bash
export BINLOG_SERVER_API_RATE_LIMIT_ENABLED=true
export BINLOG_SERVER_API_RATE_LIMIT_REQUESTS_PER_SECOND=100
export BINLOG_SERVER_API_RATE_LIMIT_BURST=200
```

### 3.8 配置值加密与 `--encryption-key` 生产强校验

BinlogServer 支持使用 AES-256-GCM 对敏感配置值进行加解密，同时也使用该密钥对元数据库中的源库连接密码进行落盘加密：

**核心安全规则：**
1. **`PRODUCTION=true` 必须提供密钥：** 当设置环境变量 `PRODUCTION=true` 时，启动时必须通过命令行参数 `--encryption-key` 提供 32 字节的 AES 密钥。如果 key 为空，服务将拒绝启动，甚至不会打开网络监听端口。
2. **源库密码透明落盘加密：** 只要提供了 `--encryption-key`，所有通过 API 创建或更新的任务，其源库密码在存入 MySQL `backup_tasks.source_json` 字段时，均会自动加密为 `enc:aes256:<base64-encoded-ciphertext>` 密文。非生产环境若未提供密钥，则保持旧版本兼容的明文 JSON 存储。
3. **配置文件字段解密：** 配置文件中任何标有 `enc:aes256:...` 的值，在加载时会自动使用传入的密钥解密。

**加密密钥生成与启动示例：**

1. **生成 32 字节强随机密钥（AES-256 需要）：**
   ```bash
   # 生成 32 字节十六进制字符密钥
   export BINLOG_SERVER_ENCRYPTION_KEY="$(openssl rand -hex 16)"
   ```

2. **在生产环境启动服务：**
   ```bash
   export PRODUCTION=true
   export BINLOG_SERVER_API_AUTH_BEARER_TOKEN="$(openssl rand -hex 32)"
   
   ./binlog-server --config config.production.example.yaml --encryption-key "$BINLOG_SERVER_ENCRYPTION_KEY"
   ```

**安全建议：**
- 密钥请通过受控的注入渠道（如 Kubernetes Secrets、HashiCorp Vault、AWS Secrets Manager）直接作为环境变量或命令行参数传递。
- 绝不要将密钥写入 git 版本控制或硬编码在镜像中。

### 3.9 HTTP 超时配置

HTTP 超时配置用于防止慢连接拖垮服务，**两个独立的 HTTP 服务**各有独立配置：

| 服务 | 配置块 | 监听地址 | 用途 |
|------|--------|---------|------|
| Control Plane | `http.control_plane` | `listen_addr` | API/UI/Swagger/Metrics |
| Worker Health | `http.worker_health` | `cluster.worker_health_listen_addr` | 健康检查（仅 worker 角色） |

**超时参数说明：**

| 参数 | 默认值（Control Plane） | 默认值（Worker Health） | 说明 |
|------|----------------------|----------------------|------|
| `read_header_timeout_sec` | 5 | 3 | 读取请求头的超时（秒） |
| `read_timeout_sec` | 30 | 10 | 读取整个请求体的超时（秒） |
| `write_timeout_sec` | 30 | 10 | 写入响应的超时（秒） |
| `idle_timeout_sec` | 120 | 30 | Keep-Alive 连接空闲超时（秒） |

**超时参数的意义：**

```
┌─────────────────────────────────────────────────────────────────┐
│                      HTTP 请求生命周期                           │
│                                                                 │
│  客户端 ──────► 建立连接 ──────► 发送请求头 ──────► 发送请求体    │
│                    │                 │                  │       │
│                    │                 │                  │       │
│                    │                 ▼                  ▼       │
│                    │         ReadHeaderTimeout    ReadTimeout   │
│                    │                                        │    │
│                    ▼                                        ▼    │
│               IdleTimeout                           WriteTimeout │
│              (Keep-Alive)                              (响应)    │
└─────────────────────────────────────────────────────────────────┘
```

**推荐配置：**

```yaml
http:
  control_plane:
    read_header_timeout_sec: 5    # 防止慢速攻击
    read_timeout_sec: 30          # 允许较大请求体
    write_timeout_sec: 30         # 允许较大响应
    idle_timeout_sec: 120         # 支持连接复用
  worker_health:
    read_header_timeout_sec: 3    # 健康检查要求快速响应
    read_timeout_sec: 10
    write_timeout_sec: 10
    idle_timeout_sec: 30          # 健康检查不需要长连接复用
```

**环境变量：**

```bash
export BINLOG_SERVER_HTTP_CONTROL_PLANE_READ_TIMEOUT_SEC="60"
export BINLOG_SERVER_HTTP_CONTROL_PLANE_WRITE_TIMEOUT_SEC="60"
export BINLOG_SERVER_HTTP_WORKER_HEALTH_READ_TIMEOUT_SEC="10"
```

**为什么需要超时配置？**

| 问题 | 没有超时 | 有超时 |
|------|---------|--------|
| 慢速攻击（Slowloris） | 连接堆积，耗尽资源 | `ReadHeaderTimeout` 快速断开 |
| 大文件上传阻塞 | 长时间占用连接 | `ReadTimeout` 限制时间 |
| 慢客户端阻塞响应 | 其他请求排队 | `WriteTimeout` 释放连接 |
| 空闲连接占用 | 连接池耗尽 | `IdleTimeout` 回收连接 |

完整键名是 `http.control_plane.read_header_timeout_sec`、`http.control_plane.read_timeout_sec`、`http.control_plane.write_timeout_sec`、`http.control_plane.idle_timeout_sec`，以及 `http.worker_health.read_header_timeout_sec`、`http.worker_health.read_timeout_sec`、`http.worker_health.write_timeout_sec`、`http.worker_health.idle_timeout_sec`。

### 3.10 元数据库超时（`meta.timeout`）

内部访问元数据库的超时，单位秒，都必须大于 0。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `meta.timeout.read_sec` | 3 | 读超时 |
| `meta.timeout.write_sec` | 5 | 写超时 |
| `meta.timeout.lease_sec` | 2 | 租约读写超时 |
| `meta.timeout.upload_sec` | 30 | 上传相关元数据超时 |

### 3.11 健康评估（`health`）

健康评估器始终在运行（v0.5.x 的 `health.evaluator` 开关已移除：仍然设置它的配置只会在启动时打一条警告，不会改变行为）。评估器接管它管理的 finding。负数拒绝启动。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `health.sweep_interval_sec` | 60 | 评估周期，秒 |
| `health.rehash_bytes_per_sec` | 4194304 | 全局 sha256 复查预算，字节/秒（4 MiB/s） |
| `health.unreachable_after_sec` | 90 | 源库无进展多久算 SOURCE_UNREACHABLE，秒 |
| `health.unreachable_after_task_sec` | 空 | 按任务 id 覆盖上一行。每个值必须是正整数 |
| `health.no_progress_after_sec` | 120 | 期望 RUN 的任务多久没有本地进展算 TASK_NO_PROGRESS，秒 |
| `health.stale_after_sec` | 0 | 0 表示 5 倍 sweep。集群健康行过期则 HEALTH_STALE |
| `health.node_gone_after_sec` | 0 | 0 表示 max(3×sweep, lease_ttl+2×sweep)。显式值低于 lease_ttl+2×sweep 时拒绝启动 |
| `health.refusal_retry_cap_sec` | 600 | shared 的尾巴拒绝和 EpochLost 再次认领前的等待上限。负值拒绝启动 |
| `health.signal_stale_after_sec` | 86400 | 信号多久没有新消息就降为 INFO，秒 |
| `health.upload_late_critical_after_sec` | 86400 | 上传落后多久升级为 CRITICAL，秒 |
| `health.upload_late_critical_after_task_sec` | 空 | 按任务 id 覆盖上一行。每个值必须是正整数 |
| `health.object_list_interval_sec` | 300 | 列举对象存储的间隔，秒 |
| `health.object_list_limit` | 10000 | 一次列举的对象上限 |

### 3.11.1 周期巡检（`verify`）

进程内巡检的周期和预算。负数拒绝启动。`verify.recent_share_percent` 只接受 1–100，0 也拒绝。`verify.budget_bytes_per_sec` 为 0 时工人用默认 4 MiB/s，不表示不限速。同尺寸的对象损坏（`OBJECT_CORRUPT`）要等到该段的轮换槽才会被哈希，最坏检测延迟是 `verify.rotation_periods` × `verify.every_sec`（默认 20 × 86400 秒）。`verify.drill_dsn` 为空则演练关闭；这一版不拨号。它按源密码的方式保护，不要明文写进日志。配了对象存储时，启动对桶做一次 HEAD，最多等 2 秒。端点是黑洞时，开始监听会晚大约这 2 秒。失败打 warn（不是把 `WARN` 写进 info 消息），写在 `GET /api/health` 的 `detail` 里，并带上桶名和端点，不写访问密钥。`status` 仍是 `ok`，HTTP 仍是 200。不因此拒绝启动。桶 HEAD 看得到 ListBucket，看不到「能 PUT、不能 GetObject」。启动时目录还没装上，探针不 HEAD 已知对象。之后某一轮对已上传对象 HEAD 失败时，这一轮的 INFO 行 `object_incomplete=true`，并打一条 warn，带上原因。连续 3 轮都这样（没有配置项；默认周期下是 3 天），`detail` 再写一条，`status` 仍是 ok。有一轮把对象范围查完就清掉这一条。这条连续计数只在进程内存里，不写进 `.verify.json`，重启从 0 再数。默认 `verify.every_sec` 为 86400 时，重启会把这条 detail 再推迟大约 3 天。INFO 行带 `skipped`。任务数为 0（`tasks=0 skipped=0`）不增加计数，也不清零，但清掉对象 detail：没有任务可报告。任务回来后续着数，已经满 3 的话下一轮失败会立刻再写 detail。任务还在、但每一个都被跳过（`tasks=0 skipped=N`：`Allows` 不允许，或列出目录失败）不增加、不清零、也不清 detail。截止时间没排到的任务算 `cut_short`，不算 skipped。原因里写任务 id，有对象 key 时写对象 key（没有 key 时用段名），有桶名时写桶名，例如 `task 1 object k bucket binlogs: Access Denied.`。没有逐对象的错误行时不写空的 object 字段，桶名为空时不写 bucket 字段。损坏的 `.verify.json`、把这个路径建成目录、列出目录失败、读保留标记失败、单个任务的 Verify 失败、进度编码失败，都是 zap warn，巡检继续。配了 meta DSN 时进程不锁 `{data_dir}`（standalone 才对 `{data_dir}/.tasks.lock` 做 flock）。两个进程共用一个 data_dir 不受支持，包括第二个进程清扫 `.verify-*.tmp`。临时文件名带本进程 pid，避免撞名，也便于认出留下的文件；这不把共用目录变成受支持的用法。启动探针的 detail 留到进程退出。每一轮还有一行 info：`verifier: pass tasks` 查过的任务数，`bytes` 读过的字节，`findings_opened` 这一轮新开的 finding，`findings_open` 当前开着的总数，`findings_closed` 这一轮关闭的，`cut_short` 是否被截止或取消截断，`object_incomplete` 对象存储是否让这一轮的对象范围没查完，`duration` 耗时。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `verify.every_sec` | 86400 | 巡检周期，秒。必须为正 |
| `verify.budget_bytes_per_sec` | 4194304 | 进程级读预算，字节/秒。0 用这个默认 |
| `verify.rotation_periods` | 20 | 轮换长度，按周期数。0 用默认 |
| `verify.recent_share_percent` | 25 | 最近档最多占一轮容量的百分之几。1–100 |
| `verify.pass_deadline_sec` | 0 | 一轮截止时间，秒。0 等于 `verify.every_sec` |
| `verify.pass_max_bytes` | 0 | 一轮最多读多少字节。0 不设上限 |
| `verify.object_recent_sec` | 86400 | 最近上传窗口，秒。0 用默认 24 小时 |
| `verify.drill_dsn` | 空 | 演练实例的地址。空就是关 |
| `verify.drill_every_sec` | 604800 | 演练周期，秒 |
| `verify.drill_check_sql` | 空 | 演练通过后可选的校验 SQL |

### 3.11.2 告警 webhook（`notify`）

一个通用 JSON POST（ADR 0009 决定 1）。不对接各家 IM。`notify.webhook_url` 为空则不发送。评估器始终运行，本轮写入成功后，健康状态变化或 CRITICAL finding 的打开、关闭、升级才发一批；第一次看到 HEALTHY 不发，状态不变也不发。集群里只有正在评估该任务的节点发送。令牌放在请求头 `X-BinlogServer-Token`，不要明文写进会被收集的日志。投递失败按 `notify.attempts` 指数退避重试（传输错误、5xx、429）；其它 4xx 不重试。不跟随重定向。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `notify.webhook_url` | 空 | `http` 或 `https`，必须带主机。空就是关 |
| `notify.webhook_token` | 空 | 可选。非空时放在 `X-BinlogServer-Token` |
| `notify.timeout_sec` | 5 | 单次请求超时，秒。1–60 |
| `notify.attempts` | 3 | 一次投递最多试几次。1–8 |
| `notify.backoff_ms` | 200 | 第一次重试前等待，毫秒，之后翻倍。1–30000 |

示例模板见仓库根目录 `config.example.yaml`（`notify:` 段）与 `config.production.example.yaml`（注释态 `# notify:` 段，使用 `${BINLOG_SERVER_NOTIFY_WEBHOOK_URL}` 与 `${BINLOG_SERVER_NOTIFY_WEBHOOK_TOKEN}`）。

### 3.12 无元数据库时的任务记录（`standalone`）

没有 `meta_dsn` 时，任务加密写在 `{data_dir}/.tasks.enc`。密钥用 `binlog-server task-key generate --out <path>` 生成，不写进这个文件。详见 `docs/security.md`。

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `standalone.task_records` | on | `on` 或 `off` |
| `standalone.task_key_file` | 空 | 模式 `0600` 或 `0400` 的密钥文件。环境变量 `BINLOG_SERVER_STANDALONE_TASK_KEY_FILE`。也可以用 `BINLOG_SERVER_TASK_KEY` |
| `standalone.task_key_previous_file` | 空 | 轮换期间的旧密钥文件。环境变量 `BINLOG_SERVER_STANDALONE_TASK_KEY_PREVIOUS_FILE`。密钥内容本身用 `BINLOG_SERVER_TASK_KEY_PREVIOUS` |

### 3.13 链路追踪（`tracing`）

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `tracing.enabled` | false | 是否导出 |
| `tracing.exporter` | disabled | `disabled`、`otlp-http`、`otlp-grpc`、`jaeger`。打开且不是 disabled 时，当前只接受 `otlp-http` |
| `tracing.endpoint` | `http://127.0.0.1:4318/v1/traces` | 导出地址。打开且 exporter 不是 disabled 时不能为空 |
| `tracing.sample_ratio` | 0.1 | 采样率，必须在 0 到 1 之间 |
| `tracing.service_name` | binlog-server | 服务名，不能为空 |

## 4. 任务配置参数

创建任务时通过 API 指定，不在配置文件中。

### 4.1 创建任务

创建任务通过 `POST /api/tasks` 提交。`source.tls` 与 `meta.tls` 是同一块（`docs/adr/0012-connection-tls.md`）：`mode`（默认 `disabled`）、`ca`、`cert`、`key`、`server_name`。复制 SQL 和 binlog dump 用同一套。`disabled` 明文。`preferred` 在将要认证的那条连接上读问候包：有 `CLIENT_SSL` 就继续 TLS，没有就在同一条连接上继续明文，不先断开，所以没有 TLS 的源上重试和并发任务不会增加 `Aborted_connects` 或 `host_cache.SUM_CONNECT_ERRORS`，也不会触发 ERROR 1129。能改这份问候包的攻击者去掉 `CLIENT_SSL` 后，连接会降级为明文；需要防护时用 `required`、`verify-ca` 或 `verify-identity`。读不到问候包、认证失败或证书错误不另拨明文。`required` 必须加密，不校验证书。`verify-ca` 校验证书链、不查主机名。`verify-identity` 再查 `server_name`，为空则用 `source.host`。证书文件在 worker 拨号时读取，创建和更新只检查形状，不读文件。更新任务时省略 `source.tls` 保留已保存的块（控制台编辑不会清掉它）；`"tls": {"mode": "disabled"}` 才清除。集群写在 `source_json`，standalone 写在加密任务记录里，重启后还在。私钥路径可以出现在 API 响应里，文件内容不会。

其中存储与保留策略参数由 `storage` 对象控制：
- `storage.retention_days`: 保留天数（有效范围 `1` 到 `3650` 天，默认 `7` 天）。省略下面两个键时，这一个数同时是本地磁盘保留和桶保留，清理行为与只配这一个键时相同。
- `storage.local_retention_days`: 可选。封存文件留在本地磁盘的天数。`0` 或省略等于 `retention_days`。范围 `1` 到 `3650`。
- `storage.bucket_retention_days`: 可选。已上传对象和目录行留下的天数。`0` 或省略等于 `retention_days`。范围 `1` 到 `3650`。有效桶保留短于有效本地保留时，创建和更新返回 HTTP 400，正文含 `shorter than local retention`。桶保留只在同时配了对象存储和 `meta_dsn` 时生效。没有目录时，上传仍按本地天数把对象和本地文件一起删除。

过期且已封存的分段由复制循环在打开文件时清理。正在写入的 `OPEN` 分段绝不会被清理，也不会删它的对象。只配 `retention_days`，或本地天数与桶天数相同：已经上传的封存分段先从桶里删除，再删目录行，再删本地文件。还在这个保留期内的对象不删。配了上传和目录，且桶保留更长时：修改时间早于本地保留、但仍在桶保留之内的 `UPLOADED` 封存文件只删本地磁盘。对象和目录行留下。`GET /api/tasks/{id}/files` 的 `location` 为 `bucket`（还在磁盘上是 `local` 或 `both`）。`file_path` 仍是目录路径，本机已经没有这个文件。分段下载、`GET /api/tasks/{id}/replay`（`limit` 和 `stop_datetime`）和 `replay/archive` 仍从对象读字节。回放 JSON 的 `locations` 与 `paths` 对齐，值为 `bucket` 时不要把该路径交给 `mysqlbinlog`，先下载。文件还在磁盘上时，两个截止时间都看修改时间。本地文件已经删掉之后，桶年龄用 `sealed_at`，没有则用 `uploaded_at`；两个都空则留下。超过桶保留后，对象、目录行和还在的本地文件一起删。配了对象存储且有目录时，过期的 `UPLOAD_FAILED` 或 `LOCAL_ONLY` 封存文件和目录行留下，复制不因此进入重试；同一文件只记一次 `RETENTION_SKIPPED_NOT_UPLOADED`。年龄截止是本地保留。行变成 `UPLOADED` 后，下次清理按上面的规则处理。`binlog_server_retention_blocked_files{task_id}` 仍是这次留下的过期未上传文件数。没配 `meta_dsn` 的单机没有目录行，按本地年龄清理仍会删掉没进桶的本地封存文件。对象删除失败时本地文件留下，任务 `last_error` 以 `OBJECT_PURGE_FAILED` 开头，下次打开文件会再试；这次删除后来成功时，复制从下一个 binlog 文件继续，不会因为刚封存的文件已在磁盘上而停在 `sealed file already exists`。该删除失败不改变目录行的 `checksum`（`match`、`mismatch` 与空值均保持原样，空值既不是 `match` 也不是 `mismatch`）。有目录且无远端副本时，同一次保留清理会删除本任务目录中已经没有本地文件的过期封存目录行（本次清理刚删掉的文件，或上一次清理留下、按 `sealed_at`——为空则 `created_at`——已超过本地保留的行），并追加一条 `RETENTION_REMOVED` 事件；本地文件消失但仍在本地保留期内（或两个时间都为空）的目录行会被保留，以便 `SEGMENT_MISSING` 判定，Start、重启或接管不会清除该 finding。不做 schema migration。

**从最新位置开始（LATEST）：**

```bash
curl -X POST http://localhost:8080/api/tasks \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ${TOKEN}" \
  -d '{
    "name": "backup-mysql-prod",
    "cluster_key": "prod-cluster",
    "source": {
      "host": "10.0.0.1",
      "port": 3306,
      "user": "repl",
      "password": "secret"
    },
    "start": {
      "mode": "LATEST"
    },
    "storage": {
      "retention_days": 30,
      "local_retention_days": 3,
      "bucket_retention_days": 30
    }
  }'
```

**从指定文件位置开始（FILE_POS）：**

```bash
curl -X POST http://localhost:8080/api/tasks \
  -H "Content-Type: application/json" \
  -d '{
    "name": "backup-mysql-prod",
    "cluster_key": "prod-cluster",
    "source": {
      "host": "10.0.0.1",
      "port": 3306,
      "user": "repl",
      "password": "secret"
    },
    "start": {
      "mode": "FILE_POS",
      "file": "mysql-bin.000010",
      "pos": 12345
    }
  }'
```

**从指定 GTID 开始（GTID）：**

```bash
curl -X POST http://localhost:8080/api/tasks \
  -H "Content-Type: application/json" \
  -d '{
    "name": "backup-mysql-prod",
    "cluster_key": "prod-cluster",
    "source": {
      "host": "10.0.0.1",
      "port": 3306,
      "user": "repl",
      "password": "secret"
    },
    "start": {
      "mode": "GTID",
      "gtid_set": "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100"
    }
  }'
```

### 4.2 启动模式

| 模式 | 说明 |
|------|------|
| `LATEST` | 从最新位置开始（默认） |
| `FILE_POS` | 从指定文件和位置开始 |
| `GTID` | 从指定 GTID 开始 |

### 4.3 cluster_key 规则

- 必需字段
- 全局唯一
- 只允许 `[a-zA-Z0-9._-]`
- 不能包含 `/` 或 `..`

用途：
- 区分不同集群的备份
- 作为对象存储路径的一部分

### 4.4 常用操作 CURL 示例

**列出所有任务：**

```bash
curl http://localhost:8080/api/tasks
```

**获取单个任务：**

```bash
curl http://localhost:8080/api/tasks/{task_id}
```

**启动任务：**

```bash
curl -X POST http://localhost:8080/api/tasks/{task_id}/start
```

**停止任务：**

```bash
curl -X POST http://localhost:8080/api/tasks/{task_id}/stop
```

**删除任务：**

```bash
curl -X DELETE http://localhost:8080/api/tasks/{task_id}
```

**查看任务复制状态：**

```bash
curl http://localhost:8080/api/tasks/{task_id}/replication
```

**查看任务 Checkpoint：**

```bash
curl http://localhost:8080/api/tasks/{task_id}/checkpoint
```

**查看任务事件：**

```bash
curl "http://localhost:8080/api/tasks/{task_id}/events?limit=20"
```

**列出任务文件：**

```bash
curl http://localhost:8080/api/tasks/{task_id}/files
```

**重试上传失败的文件 (解耦归档与手动补传)：**

S3 / 对象存储上传是完全异步解耦的，上传网络波动不会中断复制。上传成功并且核对完成之后，任务文件清单的 `checksum` 为 `match` 或 `mismatch`。`mismatch` 表示字节不同，不是已校验，也不会把拉流停掉。对象 HEAD 失败时 `checksum` 为空，这一行仍是 `UPLOADED`，不算已校验。若遇到失败文件，可通过 API 或 Web 控制台手动触发重传：

```bash
# 重试当前任务失败的文件（支持 limit 参数，默认或最大按批次触发）
curl -X POST "http://localhost:8080/api/tasks/{task_id}/files/retry-upload?limit=100" \
  -H "Authorization: Bearer ${BINLOG_SERVER_API_AUTH_BEARER_TOKEN}"
```

**查看集群状态：**

```bash
curl http://localhost:8080/api/cluster/overview
```

**查看在线 Workers：**

```bash
curl http://localhost:8080/api/workers
```

**健康检查：**

```bash
curl http://localhost:8080/healthz
```

## 5. 环境变量示例

**推荐方式：配置文件 + 环境变量占位符**

```yaml
# config.yaml
meta_dsn: "${BINLOG_SERVER_META_DSN}"
upload:
  access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"
  secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"
```

```bash
# 敏感信息通过环境变量注入
export BINLOG_SERVER_META_DSN="root:pass@tcp(127.0.0.1:3306)/binlog_server_meta?parseTime=true"
export BINLOG_SERVER_UPLOAD_ACCESS_KEY="AKIAXXXX"
export BINLOG_SERVER_UPLOAD_SECRET_KEY="secret"

# 启动服务
./binlog-server --config config.yaml
```

**备选方式：完全使用环境变量**

```bash
# 基础配置
export BINLOG_SERVER_LISTEN_ADDR=":8080"
export BINLOG_SERVER_DATA_DIR="/data/binlog"
export BINLOG_SERVER_MODE="cluster"

# 元数据库（敏感）
export BINLOG_SERVER_META_DSN="root:pass@tcp(127.0.0.1:3306)/binlog_server_meta?parseTime=true"

# 集群配置
export BINLOG_SERVER_CLUSTER_ROLE="worker"
export BINLOG_SERVER_CLUSTER_WORKER_ID="worker-1"

# 上传配置（敏感）
export BINLOG_SERVER_UPLOAD_ACCESS_KEY="AKIAXXXX"
export BINLOG_SERVER_UPLOAD_SECRET_KEY="secret"
```

**Kubernetes Secret 示例：**

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: binlog-server-secrets
type: Opaque
stringData:
  META_DSN: "root:pass@tcp(mysql:3306)/binlog_server_meta?parseTime=true"
  UPLOAD_ACCESS_KEY: "AKIAXXXX"
  UPLOAD_SECRET_KEY: "secret"
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: binlog-server-config
data:
  config.yaml: |
    listen_addr: ":8080"
    mode: "cluster"
    meta_dsn: "${BINLOG_SERVER_META_DSN}"
    upload:
      access_key: "${BINLOG_SERVER_UPLOAD_ACCESS_KEY}"
      secret_key: "${BINLOG_SERVER_UPLOAD_SECRET_KEY}"
```

## 6. 配置验证

启动时会自动验证配置，常见错误：

| 错误 | 原因 |
|------|------|
| `worker_id is already in use: <worker-id>` | 同一 `worker_id` 被其他活跃实例占用 |
| `storage.retention_days must be 1-3650` | 保留天数超出范围 |
| `storage.bucket_retention_days (N) is shorter than local retention (M)` | 创建或更新任务时，有效桶保留短于有效本地保留 |
| `invalid cluster_key format` | cluster_key 包含非法字符 |
| `api.auth.enabled=false cannot protect api or metrics routes` | `enabled=false` 但 `protect_api` 或 `protect_metrics` 为 `true` |
| `api.auth.bearer_token is required when protection is enabled` | 启用保护但未配置 `bearer_token` |
| `api.auth.api_key is required when protection is enabled` | 启用保护但未配置 `api_key` |
| `api.auth.mode must be bearer or api_key` | `mode` 值非法 |
| `http.control_plane.read_timeout_sec must be > 0` | 超时参数必须大于 0 |
| `http.worker_health.read_header_timeout_sec must be > 0` | 超时参数必须大于 0 |

## 7. 下一步

- 阅读 [故障排查](./troubleshooting.md) 学习如何诊断配置问题
- 阅读 [可观测性](./observability.md) 了解如何监控服务状态
