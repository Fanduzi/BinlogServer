# scripts/soak/vmworker — 私有无网卡 VM worker 时钟隔离

为 ADR 0009 §6 `clock` 注入行提供的 worker 承载体：一个运行在
Virtualization.framework 下的 Linux/arm64 guest，其全部流量经原生
`vsock-bridge` 进出宿主 localhost——guest 没有网卡、没有 NTP、时钟完全
私有。`inject.sh clock` 不触碰任何共享内核的时钟。

## 成员

| 文件 | 角色 |
|---|---|
| `vmworker.py` | Python 驱动：`prepare` 固化 run 身份/令牌、拷贝并校验 pinned 工件、构建 rootfs/双数据盘、写 guest 路由/worker 配置；`boot`/`kill`/`shutdown`/`status`/`inject_clock` 生命周期 |
| `clock_window.py` | 编排：`inject.sh clock` 的实际执行体——创建专属 `vm-clock-<run>-<ts>` 任务（同 proxy 源、GTID start、独立 server_id，每窗新建+收尾留 STOPPED）→ boot VM → operator `/stop` 主任务 + 停双 compose worker 钉死认领 → `/start` 时钟任务由 VM 认领 → compose worker 恢复主任务 → agent `/faults/clock` ±300s 跳变 → `/stop` 时钟任务 → 断电 VM；证据写 `$SOAK_WORK/vmclock/` |
| `GatewayVM.swift` | macOS VM 宿主：VZLinuxBootLoader + 三块 virtio 盘 + vsock 设备，无网络设备；按 `gateway-routes.json` 起 `vsock-bridge` 路由 |
| `vsock_bridge.go` | 原生 Go vsock↔TCP 双向桥（guest 出向到宿主发布端口、宿主入向到 guest agent/worker API） |
| `worker_supervisor.go` | guest 内 agent：`/status`、`/shutdown`、`/faults/clock`；bearer 令牌 + run 身份 + 盘序列/容量(112MiB..2GiB) + 只读根校验，时钟任务一次性、有界 |
| `supervisor_core.go` | agent 共用的生命周期/配置/子进程与启动标识、序列校验基础 |
| `fault_core.go` | 故障任务一次性 job 生命周期（GET 状态 / POST 启动，exit_code 只在 child 完成后出现） |
| `clock_probe.go` | guest 内一次性探针：记录 `CLOCK_REALTIME/MONOTONIC`，`clock_settime(+300s)` → 等待 → 恢复，输出 `SOAK_CLOCK_*` 事件与 `passed` 结果，自校验 |
| `diskfull_probe.go` / `diskfull_core.go` | guest 内预留的满盘探针（当前 clock 窗口不使用） |
| `frame.go` / `relay.go` | vsock 帧协议与中继 |
| `build.sh` | 构建全部二进制（GatewayVM 需 codesign + Virtualization entitlement），产物写 `manifest.json`（sha256 清单） |
| `entitlements.plist` | GatewayVM 签名所需 entitlement |
| `go.mod` / `go.sum` | Go 源依赖锁定（`x/sys`） |

## 环境与工件

- `SOAK_VM_BASE`：冻结的 VM 基座目录，必须含 `guest-root.ext4`（pinned
  内容）；`prepare` 时逐字节校验并复制，绝不原地修改。
- `SOAK_VM_ARTIFACTS`：`build.sh` 输出目录，含 `manifest.json` 及全部二进制；
  `prepare` 按清单校验每个 sha256。
- `TOOLS_IMAGE`（`vmworker.py` 内 pin）：`prepare` 用来 `mke2fs` 双数据盘的
  e2fs 工具镜像，按 manifest digest 固定（`debian@sha256:…`）——既可复现
  又可 `docker pull` 恢复；裸 image-ID pin 被 prune 后无法拉回。
- `SOAK_RUN_ID`：run 身份，agent 只认该身份 + 随本轮生成的 bearer 令牌。
- `SOAK_VM_AGENT_PORT` / `SOAK_VM_API_PORT`：宿主入向端口（agent / worker API），
  孤立运行必须显式互不相同。
- VM worker 出向经 `proxy` 主机名映射到 `SOAK_PROXY_SRC_PORT`、
  `SOAK_PROXY_META_PORT`、`SOAK_PROXY_OBJ_PORT` 三条 localhost 发布腿。
- 数据盘 `data-a/b.ext4` 为 2 GiB sparse 镜像（root 盘 128 MiB）——
  `GatewayVM.requireImage` 硬性界 128 MiB..2 GiB，2 GiB 即上限：时钟任务
  以 soak 速率实时摄入并跨轮次复用同一目录，takeover 还要临时双写，
  128 MiB 约 100 s 即 ENOSPC（attempt-13 round-1794051488）。

## 专属任务与认领钉死

时钟窗口**不**把 soak 主任务跨主机交接：未上传的 open 尾只在写它的
worker 盘上可读，跨主机接管在产品语义里本就被 SEGMENT_NOT_ON_WORKER
诚实地拒绝——强行制造边界形态等于伪造交接。窗口改为给 VM worker 一个
专属第二任务 `vm-clock-<run>-<ts>`（同一 proxy 源、GTID start 于冻结的
GTID_EXECUTED、独立 server_id 950002），时钟跳变作用在真实运行的任务
上，保留期与健康判定走的是同一份代码路径。任务每窗新建：复用旧任务
会带着过期的源 uuid 与已存 GTID 集，当活源在轮间再次清除了该任务
缺失的事务时，产品的 SOURCE_SWITCHOVER 拒绝（正确的不变量）会让
它启动即 FAILED、不可认领（ck0021，a30 末槽）。窗口结束后任务保留
STOPPED 而不删除：deleteTask 只删 backup_tasks 行，对端调度器内存
仍留幽灵，会永动派生无人可关的 _cluster HEALTH_STALE（产品缺口，
ck0022）；stopped 无主任务由 _health 持有者代评，健康行保持新鲜，
且整行留作每窗可检视证据。

认领钉死：create 时钟任务后先 operator `/stop` 主任务（desired-STOP
不可认领），再停双 compose worker，`/start` 时钟任务时 VM 是唯一
claimant；认领成功后立即恢复 compose worker 与主任务（其 owner 本地
盘仍持有 open 尾，reclaim 是本地采用而非跨主机接管）。窗口结束：
`/stop` 时钟任务 → SIGKILL VM；stopped 时钟任务的目录残留只影响其自身。

## 失败语义

任何一步（prepare 校验、boot、认领、探针、边界、收回、CRITICAL finding）
失败即中止且不写 `injections.tsv` 成功行；证据 JSON 保留在
`$SOAK_WORK/vmclock/` 与 `round-<ts>/` 下，不覆盖既有文件。
窗内打开的 CRITICAL finding 有至多 `FINDING_SETTLE_SEC`（180s）自解
窗口——主任务在窗口内必经 stop/reclaim 抖动，瞬态不应烧槽；超时仍未
resolve 的 finding（如 VM 盘 ENOSPC 楔死）照常判负。
