# scripts/soak — H1 24h 长跑证据线（ADR 0009 §6）

独立 soak harness：在 `deploy/soak/` 的双源 GTID 拓扑上跑 ≥500 TPS 混合
负载 ≥24h，按计划注入故障（每类 ≥3 次），采集资源/健康样本，最后
由 `verdict.py` 用 **mysqlbinlog + 源库 GTID_EXECUTED + 独立 MySQL 回放**
产出结论——不依赖 BinlogServer 自身的 /window 或内部断言。
完整故障集已可执行：clock 注入通过 `vmworker/` 的私有无网卡 VM worker 完成
（±300s guest 时钟跳变，agent 认证，一次性、自恢复），full 档要求先备好
`SOAK_VM_BASE` 与 `SOAK_VM_ARTIFACTS`，否则启动前拒绝。判定器独立计算
源写入延迟（`lag.tsv`）与保留期磁盘增长。短跑与冒烟不是 H1 证据：
H1 仍 NOT MET，直到一次 ≥24h、≥500 TPS、含全部故障的孤立长跑被独立复核。

## 成员

| 文件 | 角色 |
|---|---|
| `run-soak.sh` | 编排器：拓扑拉起 → 任务创建 → 负载/采样/轮转/快照/注入并发 → verdict |
| `inject.sh` | 故障注入层：每个故障执行+恢复+写 `injections.tsv`（seq fault target start end expect_kinds） |
| `internal_forward.py` | 仅冒烟用：通过本地 `docker exec` 在 internal 网络与 localhost 之间转发 TCP |
| `test_internal_forward.py` | 离线转发回归：二进制流、固定目标、端口冲突和退出回收 |
| `load.go` | TPS 驱动：共享令牌桶控速，DML 混合（55% insert / 25% update / 15% delete / 5% marker）+ DDL 旁路；输出 TPS 和脱敏失败分类 |
| `load_test.go` | 负载错误分类回归：保留 MySQL 错误码，不记录原始错误、SQL 或凭据 |
| `verdict.py` | 独立验证：GTID 连续性/无重叠、N 点回放校验、注入↔finding 交叉、健康分钟比、资源有界 |
| `verdict_fixture.py` | 判定器变异校验：对一份冻结的金标准证据副本分别做"整段丢失/字节篡改/伪造 checksum"三种变异，每种都必须使判定失败——金标准证明判定器不冤枉好证据，变异证明它不放过坏证据 |
| `gtid_intervals.py` | 判定器的 GTID 区间集合和保序事件段，避免把连续序号逐个保留在内存中 |
| `test_gtid_intervals.py` / `test_verdict_gtids.py` | 区间集合、事件顺序及 GTID 判项的离线等价与规模回归 |
| `test_shutdown.py` | 不启动容器的退出回归：信号、证据丢失或采样退出时回收负载和后台任务 |
| `test_replica_start.py` | 启动回归：兼容新旧 MySQL 复制状态，IO 或 SQL 线程未就绪时拒绝继续 |
| `test_inject_diskfull.py` | 模拟 Docker 检查：未显式隔离、设备共享或无法验证时不填盘 |
| `test_inject_clock.py` | 模拟 Docker 检查：未配置时钟 VM 工件/端口时拒绝注入，不执行任何 Docker 调用 |
| `vmworker/` | 私有 VM worker 子模块（`vmworker.py` 驱动、`clock_window.py` 编排、GatewayVM/agent/bridge/probe 源与 `build.sh`），README 见子目录 |
| `test_inject_network.py` | 模拟代理双向切换后网络故障目标，拒绝未知源 |
| `test_inject_object.py` | 模拟对象篡改/删除后的 finding、恢复、异常和中断 |
| `test_inject_s3_outage.py` | 模拟对象 503 路由、故障中断及恢复失败 |
| `test_proxy_control.py` | 验证代理条件切换能力及目标变化时拒绝覆盖 |
| `test_inject_switchover.py` | 模拟 Docker/代理：双向切换、目标落后及读锁失效时拒绝切换 |
| `test_schedule.py` | 模拟时间和健康状态，验证注入最小间隔及恢复门 |
| `test_snapshot.py` | 模拟快照采集，验证采集失败不记成功，重复标签和 worker 盘回退不会覆盖证据 |
| `test_verdict_injections.py` | 离线判定回归：注入计划缺失、格式错误或故障次数不匹配时失败 |
| `test_verdict_collection.py` | 离线采集回归：保留旧证据、拒绝不完整列表和不一致副本 |
| `test_verdict_health.py` | 离线健康判定回归：未采样分钟与全豁免窗口不能假绿 |
| `test_verdict_load.py` | 离线负载判定回归：吞吐、时长和轮转证据须覆盖运行窗口 |
| `test_verdict_resources.py` | 离线资源判定回归：缺失、稀疏、无效或超限样本失败 |
| `test_verdict_replays.py` | 离线回放回归：快照证据不完整、有损回放或无有效 GTID/checksum 时失败 |

配套：`deploy/soak/`（compose 拓扑：src-a/src-b GTID 源、meta、s3mock
对象存储、可重指 TCP 代理 soak-proxy 承载源/对象腿、专用 soak-proxy-meta
承载 meta 腿、cp、w1、w2、独立 restore 实例）。

## 接口

```bash
# 完整 24h 验收跑（须配置隔离时钟 VM 与隔离的 worker 数据卷；示例见下）
SOAK_DISKFULL_ISOLATED=1 \
  SOAK_W1_DATA_DIR=/Volumes/soakdf-w1 SOAK_W2_DATA_DIR=/tmp/soakdf-w2 \
  SOAK_DISKFULL_MAX_KIB=136314880 \
  bash scripts/soak/run-soak.sh

# 冒烟验证机制本身（30 分钟，不作为生产验收证据；同样要求隔离数据卷）
SOAK_DISKFULL_ISOLATED=1 SOAK_VERDICT_PROFILE=smoke \
  SOAK_DUR_SEC=1860 SOAK_MIN_DUR_SEC=1800 SOAK_TPS=50 SOAK_TPS_MIN=45 SOAK_MIN_SNAPSHOTS=2 \
  SOAK_FAULT_SET=smoke SOAK_FAULT_ROUNDS=1 SOAK_FAULT_DUR_SEC=10 \
  SOAK_INJECT_GAP_SEC=5 SOAK_SNAPSHOTS=2 SOAK_WARMUP_SEC=30 \
  SOAK_SETTLE_SEC=30 bash scripts/soak/run-soak.sh

# 与旧栈并存的只读预检；端口须事先按本机情况选择
SOAK_CONTAINER_PREFIX=isolated SOAK_WORK=/tmp/binlog-soak-isolated \
  SOAK_SRC_A_PORT=34306 SOAK_SRC_B_PORT=34307 SOAK_S3_PORT=30001 \
  SOAK_PROXY_CTRL_PORT=30999 SOAK_PROXY_SRC_PORT=34316 SOAK_API_PORT=19080 \
  SOAK_W1_HEALTH_PORT=19081 SOAK_W2_HEALTH_PORT=19082 \
  SOAK_FAULT_SET=smoke SOAK_DISKFULL_ISOLATED=1 SOAK_PREFLIGHT_ONLY=1 \
  bash scripts/soak/run-soak.sh
```

关键 env：`SOAK_DUR_SEC`（86400）、`SOAK_MIN_DUR_SEC`（86400）、
`SOAK_TPS`（500）、`SOAK_ROTATE_SEC`
（240，≤5min）、`SOAK_SNAPSHOTS`（10 随机点）、`SOAK_FAULT_ROUNDS`（3）、
`SOAK_FAULT_DUR_SEC`（60）、`SOAK_INJECT_GAP_SEC`（360，注入结束后的最小间隔）、
`SOAK_OBJECT_WAIT_SEC`（1800，等待对象 finding 的上限）、
`SOAK_LATENCY_MAX_SEC`（120，checkpoint 追上源 GTID 的上限）、
`SOAK_DISK_SLACK_BYTES` / `SOAK_DISK_PEAK_SLACK`（默认各 4GiB，worker
磁盘用量超出已采内容字节的余量）、
`SOAK_VERDICT_PROFILE`（默认 `h1`，冒烟须显式设为 `smoke`）、
`SOAK_W1_DATA_DIR` / `SOAK_W2_DATA_DIR`（worker `/data` 的独立有界文件系统
挂载点，diskfull 在故障集时必填，须互不同设备且不同于根文件系统；
属本轮专用暂存盘——`dc down` 不清 bind mount，预检通过设备核验后
会清空残留内容，防止新任务 id 继承上一轮的任务目录/.source-chain）、
`SOAK_DISKFULL_MAX_KIB`（worker 数据盘容量上限，默认 1048576 KiB）、
`SOAK_CACHE_FLUSH_SEC`（可选；每隔该秒数在特权容器中执行一次
`sync; echo 3 > /proc/sys/vm/drop_caches`，让 virtiofs 释放钉在
guest 已删文件上的宿主机 fd 与块——worker `/data` 挂在 sparse dmg 等
virtiofs 有界盘时建议设置，否则这些幻影占用会随运行时长累积；
原生文件系统与 named volume 不需要）、
`SOAK_WORK`（证据目录，默认 `tmp/soak`）、`SOAK_KEEP_UP=1`（跑完不拆栈）。
`SOAK_CONTAINER_PREFIX` 默认为 `soak`；使用其他前缀时，Compose 项目固定
为 `binlog-<前缀>`，须显式设置互不相同且未被占用的 `SOAK_SRC_A_PORT`、
`SOAK_SRC_B_PORT`、`SOAK_S3_PORT`、`SOAK_PROXY_CTRL_PORT`、
`SOAK_PROXY_SRC_PORT`、`SOAK_PROXY_META_PORT`、`SOAK_PROXY_OBJ_PORT`、
`SOAK_API_PORT`、`SOAK_W1_HEALTH_PORT` 和 `SOAK_W2_HEALTH_PORT`。
后两者是 metadata/object 支路发布端口（meta 发布在 proxy-meta 容器上），
供时钟 VM worker 经 vsock 桥直连 `proxy` 主机名。控制 API、代理、对象存储、负载和 worker 指标
只能连接这些本机端口；配置不一致时在启动前拒绝。
`SOAK_INTERNAL_FORWARD=1` 仅用于 `SOAK_VERDICT_PROFILE=smoke` 的隔离项目：
Compose 必须只含项目独有的 internal 网络且不能发布任何端口；编排器启动
localhost 转发器并在退出时回收它。每个连接通过新 proxy 的 `docker exec`
转发，开销可能导致采样或吞吐不达标，不能用于 H1 证据。
`SOAK_PREFLIGHT_ONLY=1` 只检查已有资源、端口和 Compose 配置，不启动拓扑；
它不验证磁盘隔离，检查通过也不代表可以进行满盘注入。
为防止覆盖证据，`SOAK_WORK` 必须不存在或为空；不合法的故障集或轮数在启动前拒绝。
启动前还会检查 Compose 项目、容器名和声明的卷及网络，发现已有资源则拒绝复用，
不停止容器或删除数据；Docker 状态无法读取时同样拒绝启动。
拓扑启动后必须在限时内观察到 source B 的复制 IO 和 SQL 线程均为 `Yes`；
新旧 MySQL 状态字段均可识别；查询保留字段名，缺失、歧义或不可读取时停止而不是继续。
同机同项目用 `/tmp/binlogserver-soak-<project>.lock` 防止并发启动；
异常强杀可能遗留锁，需先确认没有运行中的编排器再手工处理。此锁不跨宿主机。
负载先编译为临时二进制并直接启动；退出或收到 INT/TERM 时，编排器停止并
等待自己启动的负载、采样、轮转和注入任务，然后删除刚创建的临时二进制。
独立判定器使用单独进程组；退出时只停止带本轮随机标记的 binlog 工具容器。
判定中断或判定器因信号退出时，还停止身份匹配的本轮源库、metadata 和 restore
容器，避免容器内客户端残留；
即使 `SOAK_KEEP_UP=1` 也有此例外。已写出的报告、容器和数据卷保留。
运行时并发检查本次证据标记、关键文件、编排脚本及负载、采样、轮转进程；缺失或进程
提前退出时直接停止负载并中止编排，即使主流程正在预热或等待注入。
所有计时统一走 bash 内建 `%T` printf（`ts()`），不 fork `date`：fork 瞬时失败
会把空值喂进 `(( ))` 触发算术错误直接杀死采样/轮转子shell，曾在长跑中途
误判"采样进程退出"中止整轮。后台采样、轮转、flush、看门狗子shell 均在
`set +e` 下运行：单个采样 tick 的失败（grep 无匹配、exec 瞬时失败）只降级
为一条坏行，不会退出子shell；`wait` 回收 sleep/pause 也容忍非零，否则
同类瞬时失败会杀死注入器或主编排器。
负载每 10 秒及结束时输出累计 `[load-errors]` 分类；MySQL 错误仅记录错误码，
其他错误仅记录连接、超时等类别，不记录原始消息。这些计数用于诊断，不改变吞吐门槛。
更新事务按最近 ID 窗口选取最多 10 个连续主键，而不是扫描随机 `u` 的次级索引；
后者实测与插入互锁，造成负载自身持续产生 MySQL 1213 死锁。
更新先定位实际存在的主键；更新或删除必须实际影响至少一行，空表或并发删除
导致没有变更时计入 `no_rows` 失败，不把空事务算作成功吞吐。
默认拆栈不删除 Docker 卷；重跑需要单独准备干净的拓扑与数据卷，避免把
旧数据当成本轮证据。
下一次注入须等最小间隔结束且任务为 RUNNING、`/api/health` 返回 200；
等待期间仍采样和安排快照。若长跑结束时仍未恢复，未执行的计划故障使判定失败。
快照标签必须是新目录；worker 已退出时复制到新建的唯一目录，不递归删除旧证据。
快照只有在 checkpoint、对象列表和目标 worker 文件清单采集成功后才写入
`snapshots.tsv`，并在目录中保存 `owner.txt` 与 `source.txt`（锁表时刻的
src_now，供判定器归因快照属于哪一侧源表）；失败时保留已采集文件但不记成功。

## 依赖

- `deploy/soak/docker-compose.yml`：唯一拓扑定义；worker 健康口 8081 含
  `/metrics`（go_goroutines/process_*，H1 资源证据源）。
- `deploy/soak/proxy.py`：soak-proxy 容器内 TCP 转发+`/point` 重指 API；
  源/对象腿走它，netem/iptables 故障打在它的 eth0。meta 腿单独走
  soak-proxy-meta（同一 proxy.py，`PROXY_LINKS=meta`)——worker/cp 的
  META_DSN 指向它；追赶积压时 bulk 腿的 GIL 饱和不会饿死控制面 MySQL
  写入。meta-cut 的 iptables 打在 proxy-meta 的 eth0。
- `netem`、`netcut`、`halfopen` 从代理读取当前源并在注入记录中保存目标；
  切到 B 后不会继续只扰动 A，代理目标未知时直接失败。
- `minio-tamper` / `minio-delete` 作用于最新 sealed 对象（verify pass
  先哈希 recent 档，最老对象可能在等待窗口内轮不到）；先保存原对象，
  等待目标对象对应的 `OBJECT_CORRUPT` / `I6_MISSING_OBJECT` 打开后
  恢复原字节；超时或中断不记录成功并尝试恢复。持久化 subject 形态
  因 kind 而异（`OBJECT_CORRUPT` 存裸段名，缺失/尺寸类对象 finding
  带 `#object` 后缀），等待谓词两种都接受。备份留在证据目录，检测到其他版本不覆盖。
  检查和恢复不是原子操作，必须独占测试桶；这些路径目前只有离线桩测试。
- 对象存储是 `adobe/s3mock`（不校验签名）：对象枚举/下载/篡改/删除全部
  走宿主机 `$SOAK_S3_HTTP`（默认 `http://127.0.0.1:29001`）的无签名 HTTP，
  不需要 mc/aws-cli 辅助镜像。故障名沿用 `minio-*`（语义=对象存储）。
- 故障→证据期望表在 inject.sh 各分支 `record` 行，四类期望可混写：
  finding kind（`task_findings` 开窗）、`EVT:<type>`（`task_events` 行）、
  `METRIC:<name>`（cp `/metrics` 应用指标在窗口内相对上一样本上涨——
  计数器随进程/任务重启归零，历史峰值不作基线；如
  `binlog_server_upload_failures_total` 是短暂对象故障的持久证据）、
  `LAG_TXN_GT:<n>`（独立采样 `lag.tsv` 的捕获积压 = 源与 durable
  checkpoint 共有 uuid 的未覆盖 txn 数，窗口内超过 n 才算证据：
  netem 降质不中断时 `replication_lag_seconds` 恒 ~0，真实信号是
  积压上涨）。verdict 直读 meta 库核对，不走 API。
  `record` 统一把窗口定义为"故障 + 恢复尾"：写入 `end_ts` 前先等
  `/api/health` 回 200（上限 10 分钟）再等捕获积压降到 ~54k txn 且
  不再上涨（上限 20 分钟）；任一信号不可测（健康端点连续 3 次无
  HTTP 应答、源/checkpoint 不可读）即放行不猜，逃逸的尾巴由 verdict
  判。恢复中的 503/积压若漏出窗口就计入稳态坏分钟或 >120s 延迟
  （a35：kill-worker 的 503 尾、clock 腿后 ~259k txn 排空）。
- 网络故障的每一步安装及恢复都必须成功才记注入；中断会回收等待进程并
  尝试移除本次规则，不会清空代理中的其他 iptables 规则。
- 对象 503 注入要求代理支持原子条件切换及本轮所有者令牌，并确认原路由、
  故障路由、源轮转和恢复路由；中断时仅恢复本轮设置的 503 路由。
- `switchover-good` 根据代理当前源选择另一侧晋升：对当前源加 FTWRL，
  确认专属持锁会话、等对端覆盖当前 GTID、停对端复制并再次确认锁仍在后切代理。
  释放只针对本次已识别的会话；如果无法确认持锁会话，注入失败，启动的
  会话可能仍需等待自身超时，不能把失败记录为成功。锁检查与代理切换
  不是原子操作，正式长跑前还需解决这一竞态并实测。
- `minio-throttle` 对代理→s3mock 链路加 `tc netem rate 64kbit`：上传在
  窗口内排队积压，拉流不受影响；恢复网络后期望上传恢复。期望证据与
  其他对象故障相同（`UPLOAD_LATE`/`UPLOAD_UNVERIFIED`/`UPLOAD_RECORD_FAILED`
  或上传失败计数器在窗口内上涨）。
- `switchover-stale` 读取代理当前源、停非活侧复制，先向活源写一条
  marker 并**等任务 durable checkpoint 覆盖其 GTID**（等不到拒绝注入）：
  覆盖探针在切点本身必然拒绝（stale 侧缺 marker），链尾留在活源。
  恢复段按**实际链尾**回指——拒绝切换时尾在活源则切回活源并 resync；
  若任务曾合法 continue 到 stale 侧（尾=stale），则承认 stale 升格为新主、
  只 resync 不回指，再 `/start`。无条件 `to=$cur` 回指在 continue 之后
  会使覆盖探针永久拒绝（sw0001 实证：任务死亡且 latency 门随之失效）。
  拒切窗口内负载经代理真实写进 stale 侧（陈旧主承接客户端写即发散）；
  `resync_replica` 因此以 `replica_exec_mode=IDEMPOTENT` 重连——回放冲突
  行被活源流覆盖收敛，而非 1062 卡死 applier（dv0001 实证：发散未处理
  时 purged 追平探测必超时）。
- `switchover-purged` 先把非活源 resync 到覆盖活源全部 GTID（等不到追平
  拒绝注入），停其复制后经同一 marker 覆盖闸保证切点拒绝，再两次
  FLUSH 后 `PURGE BINARY LOGS TO` 次新文件制造混合 purge 态。切代理后
  期望防护拒绝（`SOURCE_SWITCHOVER` 事件 + 终态 FAILED），恢复同样
  按链尾回指、resync 并对任务 `/start`。
- `diskfull` 必须先为每个 worker 的 `/data` 配置有容量上限的隔离文件系统：
  `SOAK_W1_DATA_DIR`/`SOAK_W2_DATA_DIR` 各指向一个独立挂载的有界文件系统
  （macOS 上可用 sparse dmg；virtiofs 按共享域呈现设备号，两盘必须落在
  不同共享域如 /Volumes 与 /tmp，同一域内的两个 dmg 在容器内 st_dev 相同；
  未设置时回退 named volume，仅适用于非 diskfull 的故障集）。预检要求
  两路径为绝对路径且位于互不相同、也不同于根文件系统的设备上，
  确认底层存储有足够余量后显式设置 `SOAK_DISKFULL_ISOLATED=1`。注入前还须
  检查实际文件系统总容量不超过 `SOAK_DISKFULL_MAX_KIB`（默认 1048576 KiB）；
  较大限额须明确配置并先独立核实底层空间和隔离。仅配置 Docker 写层 size
  不证明限额生效。还须
  验证 owner 与另一个 worker、控制面、源库、meta、restore 和对象存储的设备号
  均不同；设备号不同本身不能证明底层空间独立。检查失败时拒绝注入，不计成功。
  通过后用 `dd` 真实占满 owner `/data`（count 按卷容量过冲到真实 ENOSPC；
  APFS 的 available 统计跑得比真实可写余量快，按可用量定 count 可能写完
  仍剩 GiB 级空间——a34 手动腿 dd 写满 count 后仍有 ~14GiB 空闲）；
  不用 `fallocate`——
  在 virtiofs 直挂的 APFS 卷上它可能以稀疏文件"成功"（逻辑大小、近零块），
  既不写真实块也不产生 ENOSPC（attempt-27 round 3 假满事故，blocker ck0018）；
  注意 APFS 即便在 ENOSPC 时也保留 ~32MiB 显示剩余，故"已填满"的判定
  阈值必须明显高于几个 MiB，64MiB 余量仍只给负载数十秒的写入窗口。
  临时填充文件由本次注入创建：`/data` 为宿主 bind 挂载时在宿主侧 `dd`
  写到**共享目录的同级卷根**（`dirname` 数据目录，先校验同一设备）——
  经 virtiofs 创建的文件在 unlink 后会被 Virtualization.framework VM
  进程的宿主 fd 钉住 ~10 分钟，卷面保持真实 ENOSPC 越过腿窗口（a34
  手动腿 50/51 与 rehearsal1 腿 9 实证）；而宿主侧创建但落在共享树
  **内**的文件同样会被 VM 打开并钉住（2026-11-15 探针实证），只有
  共享树之外的文件 VM 无从打开，宿主 `rm` 秒级回收，故数据目录必须
  是隔离卷内的 `data/` 子目录而不能是卷根本身；卷挂载时才回退
  在只挂载同一 `/data` 的独立、无网络容器中填充；
  失败或中断时先停止并核对该容器（或终止宿主 dd 作业），再清理文件，
  不重启 worker。
  负载持续写入时填充常先撞到 ENOSPC 而以非零码退出——这是预期终态，
  助手退出码不裁决成败，填充后 df 低剩余空间检查才是裁决；virtiofs 的
  statfs 可能滞后甚至分钟级发散于宿主侧真实满盘点（guest 报数 GiB 空闲
  时写入已撞真 ENOSPC，attempt-28 round 1 烧槽事故，blocker ck0019），
  故 `/data` 为宿主 bind 挂载时 df 与填充块数一律在宿主侧路径上读取，
  卷挂载才回退容器内 df；裁决为三仲裁：df 低水位（≤512MiB+1MiB，按卷族
  真实 ENOSPC 水位校准）、产品侧降级证据（任务离开 RUNNING /
  DISK_LIST_FAILED / CHECKPOINT_AHEAD / OPEN_TAIL_CUT_FAILED）、或
  经 worker 的 16MiB 探测写失败（ENOSPC 不可伪造）任一；填充后按 ~90s
  轮询取最低观测值判定。
  不能共享的直接 tmpfs、无法确认助手容器或挂载时拒绝填充或保留文件并报错。
  注入必须达到预期低剩余空间，清理必须观察到至少一半文件占用空间被回收；
  仅 unlink 成功而空间未释放时不记录成功。注意 macOS 上 virtiofs
  （Virtualization.framework）会为 guest 打开过的文件持有宿主机 fd，
  guest 内 unlink 只删名字、fd 与块被钉住直到 guest 驱逐该 inode；
  且真·满盘上宿主侧 `truncate -s 0` 返回成功也不归还 extents（实测
  ~10 秒仍零回收，extent 释放被推迟），`rm` 反而即刻回收。
  bind 挂载的宿主侧填充用宿主 `rm` 释放；卷挂载清理为
  "尽力截断 + unlink + df 轮询"：先尝试 `truncate -s 0`
  （有余量时在宿主文件系统上即刻归还 extents、不留可钉住的块），随后
  `rm` 删名，再按 df 轮询验证回收；每次轮询不通过即以特权容器执行
  `sync; echo 3 > /proc/sys/vm/drop_caches`（触发 FUSE forget、释放 fd
  与块）后复测，最终仍不回收才判失败。原生 Linux 文件系统 unlink 即回收，
  首个轮询即通过、不会执行该特权调用。同一钉住效应也适用于 worker 正常删除的文件：
  有删除发生的环境里，卷内空间可能比 du 所见更满，且需要 guest 侧 inode
  驱逐才归还；拆卸或回收 dmg 前若空间未释放，同样先做一次特权
  drop_caches。释放后 `record` 的通用恢复尾等待（捕获积压 = 源
  GTID_EXECUTED 减 durable checkpoint 覆盖位，上限 20 分钟）把
  ENOSPC 期间按源速率排空的积压倒流尾留在记录窗口内，否则样本落到
  稳态被判不可解释的 >120s 延迟。不用产品 `delay_seconds`：它依赖
  runner 进度采样，重启后是 `NO_PROGRESS` 永远缺席。
  集群下证据是
  runner error 事件 + LEASE_DEGRADED/接管链。
- `clock`（需 `SOAK_VM_BASE` + `SOAK_VM_ARTIFACTS` + `SOAK_RUN_ID`）：不在容器
  上执行 `date -s`（共享内核不安全），而是让一个私有无网卡
  Virtualization.framework worker 运行专属第二任务：`vmworker/clock_window.py`
  创建 `vm-clock-<run>`（同一 proxy 源、GTID start 于冻结的 GTID_EXECUTED、
  独立 server_id）→ boot VM → operator `/stop` 主任务并停双 compose
  worker 钉死认领 → `/start` 时钟任务由 VM 认领 → 恢复 compose 与主任务 →
  agent `/faults/clock` 在 guest 内跑一次性 ±300s `clock-probe`（必须
  exit 0、`SOAK_CLOCK_RESULT passed`、RESTORE 事件齐全、启动标识不变）→
  `/stop` 时钟任务并断电 VM。窗口内任一任务新开 CRITICAL finding 使注入
  失败；所有超时/认领失败/探针异常都不记录成功注入。`SOAK_VM_AGENT_PORT`、
  `SOAK_VM_API_PORT` 是宿主机上 agent/worker-health 的唯一入向端口，孤立运行
  必须显式指定互不相同端口。快照槽位在 VM 持任务期间延期（不消耗、不伪造）。

## 判定器金标准夹具

判定器的 mock 单测只能测编码者的心智模型；双源互复制 + 对象丢失 +
本地副本的真实证据在 a40 上连续揪出多轮回放缺陷（ck0029）。金标准
夹具用真实编排器跑一次短跑（示例：`deploy/soak/docker-compose.yml`
经 `SOAK_NET_PREFIX` 并开第二项目，故障集含三种换源+对象删除+worker
断电，快照各源至少一次），冻结证据、栈与 golden verdict：

- 原样重判必须全绿（含 `replay_checksums`）；之后每次改 verdict.py 先
  跑它再跑 24h 判定，把"判定器缺陷"的反馈环从 24h 缩到分钟级。
- `verdict_fixture.py <work> <s3> <w1> <w2>` 在证据副本上跑三种变异
  （整段删除、S3 blob 字节篡改、伪造快照 checksum），任一变异判过即
  fail-closed 失效，退出码非零；判定器中途崩溃或留下陈旧
  `verdict.json` 也计为失效。调用方须按重判同款环境导出
  `SOAK_CONTAINER_PREFIX`/`COMPOSE_PROJECT_NAME`/`SOAK_S3_HTTP` 及
  profile 阈值（见夹具 `launch.sh`），脚本只覆盖三个数据目录变量。
- 夹具证据与启动脚本放在证据仓 `verdict-fixture.<prefix>/`（本次实例：
  `verdict-fixture.gold1`，含 `launch.sh` 完整环境记录）。

## verdict 判项（ADR §6）

- `tps` / `duration`：负载日志须有唯一终态，实际运行 ≥24h，成功事务除以
  全部运行时间 ≥500 TPS；不以故障窗口缩短分母。目标 TPS 和运行时间须给
  启动及故障留余量，否则默认配置可能因未达到门槛而失败。
- `rotation`：运行窗口首尾及相邻 FLUSH 间隔均 ≤300s。
- `gtid_no_gap` / `gtid_no_overlap` / `gtid_no_extra` /
  `gtid_chain_satisfiable`：归档 binlog 的 GTID 集 == 源 committed ∖ baseline；
  即使缺失发生在捕获尾部、滞后量低于诊断阈值，也不能判定无缺口。
  每个文件的 Previous-GTIDs 声明必须是 committed 历史且被捕获或可解释的
  损失覆盖；记录的 baseline GTID 计入"可解释"（pre-join 历史），对
  目录归属不可判定的对端 uuid 声明同样生效（ck0026）。
  判定器流式解析 mysqlbinlog，对连续 GTID 保存区间和保序事件段，而非每个
  GTID 一个 Python 集合项；碎片化序列仍消耗与实际输入相关的内存。
  mysqlbinlog 容器禁用网络和镜像拉取，所需镜像必须预先存在本机。
  故障记录可解释缺口来源，但不能豁免缺失事务；已收集的段不会因曾遭故障
  而从回放链中跳过。
- `gtid_files_parse`：每个采集段必须由 mysqlbinlog 成功解析；错误退出不能
  把之前输出的部分事件当作完整段。解析结果缓存在 `logs/file-parse.json`
  （重跑判定免去数小时解码），条目带文件大小与 mtime_ns，任一变化即重新
  解码——worker 段是原地读取的，open 尾会继续增长，被改过的文件不能沿用
  旧解析。
- `baseline_gtids` / `initial_source_gtids` / `source_identity` /
  `committed_gtids`：启动时记录双源 UUID 和 replica 的初始 GTID，
  判定时要求 baseline、两个未重建的源和最终快照的 GTID 可读且有效。
  只豁免 replica 自身在测试开始前已有的 GTID；新产生的 UUID 全部未采到
  时按缺口失败。旧证据缺少这些基线记录时不通过。
- `binlog_collection`：每次采集写入新的唯一目录，不覆盖先前证据；
  列表被截断、对象下载或 worker 复制失败、路径不安全或同名副本字节不同均失败。
  对象列表分页尚未实现，超过单页时拒绝判定而非忽略后续对象。
- `topology_identity`：启动时记录前缀、Compose 项目、对象端点和专用
  restore 容器 ID；判定前必须与当前配置及容器 ID 一致，否则不执行回放。
  历史证据缺少这些记录时拒绝判定。重新判定须沿用本次的前缀、项目和端口。
- `source_event_compare`：**权威的内容保真判项**（ck0030 之后取代回放
  的裁决地位）。运行期把每个源未被 purge 的 binlog 归档进
  `source-archive/`（见 run-soak.sh 的 archive 循环——文件轮转完成即
  拷贝，不等过期边界；归档以 `.gz` 落盘，判定器经 `zcat|mysqlbinlog -`
  解码），判定环境 `SOAK_SOURCE_ARCHIVE_DIR` 指向它。
  判定器把归档与捕获流各自按 GTID 解码成行级文本、去掉"忠实副本可以
  合法改写"的框架行（位置/服务ID/Xid/会话环境块/commit 时间戳标记/
  隔离级与版本尾标/解码器添加行/mysqlbinlog 按文件内上下文发射的
  `use` 行——中途起点副本必打、完整文件省略，a41 实证），对每事务算摘要后**按源流分组**
  比对：归档按 `source-archive/src-a|src-b` 子目录分开，捕获文件按
  对象键 uuid 归属到各自源流，同组内逐事务核对。分组是硬要求——
  互备拓扑开 `replica_exec_mode=IDEMPOTENT` 时，接力 applier 会把重复
  行的 INSERT 改写成 UPDATE 再写进自己的 binlog，同一 GTID 在两源流里
  载荷合法不同（vfy1 实测 A:3373375 原生=INSERT、relay=UPDATE）。判
  失败的条件：归档 GTID 在所有捕获流里都没有（扣除 pre-join 可解释
  段）、捕获 GTID 与其所属源流的归档副本摘要不同、同一 GTID 在**同
  一源流内**出现不同摘要、捕获文件无法归属源流。捕获集中超出归档
  覆盖的 GTID 记 `unverifiable`（归档须 purge 前做，否则只能靠
  `SOAK_ARCHIVE_COVERAGE` 下限放行）——在 vfy1 真实数据上原生↔捕获
  10676/10676、原生↔relay 副本 5066/5066 摘要一致。
- `replay_checksums`：**降级为抽查**（`SOAK_REPLAY_POINTS=N`，0=全部；
  ck0030：文件末时间戳序的跨源 PITR 回放因果不安全，命中即确定性
  `Can't find record`，不再是裁决判项）。快照在源上 FTWRL 下同点取 `gtid_executed`+
  `CHECKSUM`；回放用 `mysqlbinlog --include-gtids=<快照集>` 精确到快照
  点（快照后提交的事务不会越界应用）；文件顺序按**末事件时间**排
  （首事件序在切换后会错——新主自己的文件以旧 own-uuid 事务开头，
  会把含 CREATE 的先序文件排到后面，回放先撞 INSERT），时间戳逐字段
  补零成定长 `yymmddHHMMSS` 再比（不补零会把单位数小时的文件插进
  10-19 点区间，a40）；同秒并列按 binlog 序号排——s3 对象的序号取自
  对象键 basename（store blob 全叫 binaryData，按目录名排等于按随机
  uuid 排，新段会抢到老段前面，a40 ck0027）；序号仍并列按文件首个
  GTID 排（重复捕获的超集先于子集回放），再按路径排（按目录名排会让
  跨 worker 的同秒文件乱序，依赖方先应用时报 `Can't find record`，a31）。
  每个快照须有非空 GTID、有效 checksum、完整覆盖且 checksum 一致；
  mysqlbinlog 和 MySQL 的退出码均须成功，不使用 `--force` 忽略 SQL 错误。
  **回放按 GTID 覆盖、按源判定**：快照 checksum 取自拍摄时任务所在源
  的表，其 `gtid_executed` 同时含 own-uuid 事务与 relay 进来的对端事务
  （`log_replica_updates`），两段缺一不可。回放的文件集合按 GTID 贡献
  选——凡解析 runs 与该遍目标集相交的文件都参与，不论其对象键/目录
  属主：被 `switchover-purged` 清掉的 own-uuid 段只靠对端文件里的
  relay 副本存活，而对端发起、本源执行的事务也常只记在对端 binlog
  （h1run21：按属主过滤漏掉 B 源原生的 INSERT，A 源 delete@3809691 即
  确定性 `Can't find record`）。每文件实际发射 `--include-gtids`=
  `runs ∩ 目标 ∖ got`（同一 uuid 在一个文件里交错出现多段 run 时逐段累加，
  不得只留最后一段——a40 r9 因此漏发 B:6792-32638），got 由判定器 Python
  侧跟踪、发射成功才累加——
  同事务的原生副本与 relay 副本只会应用一次（`--disable-log-bin` 回放
  的 restore `GTID_EXECUTED` 不可靠，不能依赖服务端去重）；emit 为空
  的文件不解码直接跳过。快照源取自快照目录记录的 `source.txt`
  （run 侧在锁表时写入 src_now），老证据回退到 checkpoint 文件的
  uuid 前缀、再退到单 uuid 的 checkpoint gtid_set（互备拓扑下
  多 uuid 集合无法区分宿主，无法归因的快照不得判通过）；回放分
  源两遍、restore 重置间播种各源记录的
  baseline GTID_PURGED（baseline/source-b-gtid.txt 含 replica 的
  pre-join 集合），遍内快照 GTID 集单调时累积复用。注入能解释的数据
  丢失标为 `LOSSY`，仍不算 checksum 通过。回放重置专用 `soak-restore`
  的数据库和 GTID，禁止指向任何需保留数据的实例。
- `snapshot_plan`：逐项核对计划与实际快照（默认至少 10 个随机点，以及
  `latest`、`final`）；冒烟可设 `SOAK_MIN_SNAPSHOTS` 降低最低随机点数，
  但这不是 H1 生产验收。每个快照还须有匹配本次前缀的 worker 身份、
  非空源库和 worker 文件清单、有效 checkpoint JSON 与对象列表文件；
  历史证据缺少 `owner.txt` 时拒绝判定。
- `injection_plan`：逐项核对 `injection-plan.tsv` 的计划次数与实际成功记录；
  缺计划、计划错误或任何故障未打完时失败。H1 另要求完整故障类各至少三次；
  历史证据没有计划时不能判定完整。
- `h1_policy`：H1 不允许放宽负载、快照、健康、轮转、延迟或磁盘门槛；
  `smoke` 的结论和 `verdict.json` 会标注非 H1，即使冒烟测试通过也不能
  作为验收证据。重跑判定器时保留原 `verdict.json`，新结论和各快照
  回放日志写入独立文件。
- `source_latency_bounded`：采样器每 10 秒在 `lag.tsv` 记录当前源的
  `gtid_executed` 与任务 durable checkpoint 的 `gtid_set`；判定器对每个
  非故障窗口样本计算"源集被后续 checkpoint 覆盖"的追赶时间，超过
  `SOAK_LATENCY_MAX_SEC`（默认 120s，H1 上限 300s）即失败。运行尾部不足
  一个 bound 的未覆盖样本按删失处理不算失败；采样覆盖率要求与
  `resource_bounded` 相同，缺失证据失败。这是独立测量，不使用产品自身的
  `delay_seconds`。
- `disk_growth_bounded`：`metrics.tsv` 的 `disk` 行记录每个 worker
  `df -B1 /data` 已用块（`du` 在大目录上拖垮采样节奏）；判定器要求采样
  覆盖与 `resource_bounded` 一致，且末段与
  峰值都不超过判定器自身复制到的该 worker 内容字节 +
  `SOAK_DISK_SLACK_BYTES`（默认 4GiB，H1 上限 8GiB）与峰值余量
  `SOAK_DISK_PEAK_SLACK`（默认 4GiB）；`diskfull` 注入窗口（含 grace）内
  的灌盘占用属预期增长不计入峰值，窗口外仍超限才失败。超出即保留期
  解释不了的增长（泄漏临时文件、重复段、失控 catalog/WAL），失败。
- `injection_findings`：每次注入在 [start-60, end+grace] 内有期望 finding
  开启且在 end+grace 前关闭（或对应事件）；对象故障要求命中目标对象，
  主源切换要求 `SOURCE_SWITCHOVER` 事件，不能用普通 RUNNING 代替。
  任务 finding/事件须属于本次创建的任务，集群级 metadata finding 例外；
  任务身份缺失或 metadata 不可读时失败。`STABLE` 类要求窗口内零新增。
- `healthy_minutes`：注入窗口外的分钟粒度健康率 ≥99.9%（API 200 +
  RUNNING + 无 open CRITICAL）。按运行窗口逐分钟核对；未采样分钟计不健康，
  所有分钟都被故障窗口豁免时失败。
- `resource_bounded`：cp/w1/w2 的 goroutine、RSS 和 fd 逐项有效；
  根据 `run-window.tsv` 要求每节点至少 20 个样本、覆盖至少 80% 的十秒
  时段且首尾各在 30 秒内。任意峰值超 cap 或末分位显著增长则失败；
  旧证据缺少运行窗口时不通过。磁盘 `du` 行由 `disk_growth_bounded` 判定。
