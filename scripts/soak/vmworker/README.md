# scripts/soak/vmworker — 私有无网卡 VM worker 时钟隔离

为 ADR 0009 §6 `clock` 注入行提供的 worker 承载体：一个运行在
Virtualization.framework 下的 Linux/arm64 guest，其全部流量经原生
`vsock-bridge` 进出宿主 localhost——guest 没有网卡、没有 NTP、时钟完全
私有。`inject.sh clock` 不触碰任何共享内核的时钟。

## 成员

| 文件 | 角色 |
|---|---|
| `vmworker.py` | Python 驱动：`prepare` 固化 run 身份/令牌、拷贝并校验 pinned 工件、构建 rootfs/双数据盘、写 guest 路由/worker 配置；`boot`/`kill`/`shutdown`/`status`/`inject_clock` 生命周期 |
| `clock_window.py` | 编排：`inject.sh clock` 的实际执行体——冻结源 GTID 边界 → 停双 compose worker → VM 认领 → ±300s 时钟跳变 → 二次边界 → 断电 VM → compose 收回；证据写 `$SOAK_WORK/vmclock/` |
| `GatewayVM.swift` | macOS VM 宿主：VZLinuxBootLoader + 三块 virtio 盘 + vsock 设备，无网络设备；按 `gateway-routes.json` 起 `vsock-bridge` 路由 |
| `vsock_bridge.go` | 原生 Go vsock↔TCP 双向桥（guest 出向到宿主发布端口、宿主入向到 guest agent/worker API） |
| `worker_agent.go` | guest 内 agent：`/status`、`/shutdown`、`/faults/clock`；bearer 令牌 + run 身份 + 盘序列 + 只读根校验，时钟任务一次性、有界 |
| `supervisor_core.go` | agent 共用的生命周期/配置/子进程与启动标识、序列校验基础 |
| `clock_probe.go` | guest 内一次性探针：记录 `CLOCK_REALTIME/MONOTONIC`，`clock_settime(+300s)` → 等待 → 恢复，输出 `SOAK_CLOCK_*` 事件与 `pass` 结果，自校验 |
| `diskfull_probe.go` | guest 内预留的满盘探针（当前 clock 窗口不使用） |
| `build.sh` | 构建全部二进制（GatewayVM 需 codesign + Virtualization entitlement），产物写 `manifest.json`（sha256 清单） |
| `entitlements.plist` | GatewayVM 签名所需 entitlement |
| `go.mod` / `go.sum` | Go 源依赖锁定（`x/sys`） |

## 环境与工件

- `SOAK_VM_BASE`：冻结的 VM 基座目录，必须含 `guest-root.ext4`（pinned
  内容）；`prepare` 时逐字节校验并复制，绝不原地修改。
- `SOAK_VM_ARTIFACTS`：`build.sh` 输出目录，含 `manifest.json` 及全部二进制；
  `prepare` 按清单校验每个 sha256。
- `SOAK_RUN_ID`：run 身份，agent 只认该身份 + 随本轮生成的 bearer 令牌。
- `SOAK_VM_AGENT_PORT` / `SOAK_VM_API_PORT`：宿主入向端口（agent / worker API），
  孤立运行必须显式互不相同。
- VM worker 出向经 `proxy` 主机名映射到 `SOAK_PROXY_SRC_PORT`、
  `SOAK_PROXY_META_PORT`、`SOAK_PROXY_OBJ_PORT` 三条 localhost 发布腿。

## 接管确定性

两侧接管都要求被弃方的 open 尾可证零事件：`clock_window.seal_boundary`
在活源持锁会话里 `FLUSH TABLES WITH READ LOCK` 冻结写入并
`FLUSH BINARY LOGS` 轮出全新文件，等到 owner 在最新源文件上落出
`end_pos<=start_pos` 的零事件 open 行后，才在持锁状态下停
worker/杀 VM——写冻结使孤 open 行不可能再获得已提交事件，接管落在
`internal/tasks/resume.go` 的 superseded（a576449 及其空段泛化）
路径而非 Missing。杀 VM 前重复一次同样边界，compose 收回才确定。

## 失败语义

任何一步（prepare 校验、boot、认领、探针、边界、收回、CRITICAL finding）
失败即中止且不写 `injections.tsv` 成功行；证据 JSON 保留在
`$SOAK_WORK/vmclock/` 与 `round-<ts>/` 下，不覆盖既有文件。
