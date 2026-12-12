# internal/health Module

P2-5.4（设计 0009 §26）：`ORPHAN_ROW` 为 Managed 且 `Confirm`；卸掉对象存储时以 `CONFIG` 关闭。`SEAL_FACTS_ABSENT` 为 Managed、不设 Confirm，由 `StoreFacts.SealFactsAbsent` 派生，一轮打开、列回来即关闭。
- P2-5.2（设计 0009 §21）：对象来源实例的 subject 是 `seg#object`（`ObjectSubject`），关闭只需该段 prefix 列举完整；`Instance.Confirm` 让 UPLOAD_UNVERIFIED 的链部分两轮确认；UPLOAD_LATE 受管，超过 `UploadLateCriticalAfter`（默认 24h）升为 CRITICAL；`NoObjectStorage` 以 `CONFIG` 原因关闭对象实例；`Facts.Produced` 按任务覆盖全局 Produced。

健康评估的纯类型与生命周期函数（ADR 0009 阶段 2 P2-1，设计见 `docs/design/0009-phase2-health-evaluator.md`）。只依赖 `internal/assurance`，不做 I/O，尚未接线。

P2-5.3（设计 §22）：`GTID_HOLE`（Waivable）与 `CHECKPOINT_AHEAD` 为 Managed。

§27（#436）：`HEALTH_STORE_UNAVAILABLE`（信号 S18，CRITICAL，Managed，无 Confirm，task `_cluster`，subject 为本节点）不从 assurance 派生。评估器 `on` 且 000009 不可用时由 `tasks` 从内存列出。

阶段 3 巡检的 kind（`VERIFY_FAILED`、`OBJECT_CORRUPT`、`UPLOAD_CLOCK_SKEW`、`LOCAL_UNREADABLE`、`DRILL_FAILED`、`DRILL_REFUSED`）在注册表里，Unmanaged，`Derive` 为空。`Produced` 不含 `verify`：工人经 finding 汇报告，CRITICAL 由 `/api/health` 降级。

`META_LOCK_STALLED` 不是本包的受管 kind。`Reconcile` 遇到不在表里的种类会跳过，所以 `_cluster` 那一轮不会关掉它。

## Files
- `types.go`: `Kind`（封闭集合，16 种 v0.5.66 kind + 阶段 2 新增）、`Severity`、`Scope`、`Key`、`Instance`、`ClearRule`、`KindSpec`（含 `Scopes`、`Managed`、`Confirm`、`Version`、`Waivable`）、`Produced`（本阶段有评估器产生的 scope）、`Registry`、`Facts`（`TaskFacts`、`ChainFacts`、`SignalState`、`StoreFacts`、`Waiver`；§30 增加 `NodeGone`；ADR 0011 PR-3 增加 `DirectoryNode`、`NameChainOwner`，只给读到目录的那一轮，供 `I6_MISSING_LOCAL` 点名）、`Mute`、`Finding`、`Transition`（原因集合在 `types.go`，PR-5 删掉了 `OWNER_CHANGED`——所有权变化不再是 finding 的开关，打开区间保持单调）、`Desired`、`TaskHealth`（`UnknownDetail` 不入库）。`ChainFacts.UploadLag` 由评估器填入：对象存储开启时，最老一条未 `UPLOADED` 且校验和不是 match 的封存行的年龄；本包不计算它。
- `registry.go`: `withDirectoryNode` 只改 `I6_MISSING_LOCAL` 的 detail（集群 `chain_owner=<node>`，standalone `node=<node>`；空节点或 detail 里已经有这两个词则不动；大小不等和对象来源的 `SEGMENT_MISSING` 不点名）。`HEALTH_STORE_UNAVAILABLE`（§27，信号 kind S18，CRITICAL，Managed，无 Confirm）。`TASK_RECORDS_FAILED`（ADR 0010，信号 kind S16，CRITICAL，Managed）。`DefaultRegistry()`（设计 §6 的 kind 表；P2-3 起 `SEGMENT_UNREADABLE`、`SEGMENT_OVERLAP`、`SEGMENT_EMPTY_LEFTOVER`（INFO，来自 `I4_EMPTY_LEFTOVER`）是 Managed；P2-4 起除 SEGMENT_* 外的信号与任务状态 kind 以及新增的 SOURCE_UNREACHABLE、TASK_FAILED 也是 Managed，#385 起 TASK_UNADOPTED（CRITICAL，standalone 残留目录）也是 Managed，P2-5.1 起 SEGMENT_DAMAGED、CHAIN_INDEX_GAP、LEGACY_FAILBACK、SEGMENT_MISSING（暂只 chain.local）是 Managed 且 `Confirm`（连续两轮推导才打开），I2_SWITCH_UNRECORDED、I6_MISSING_ROW、I6_MISSING_OBJECT、I6_OBJECT_SIZE_MISMATCH 暂不推导（设计 §20.1），`ManagedKinds()` 列出全部）、`FromAssurance`（每个 `assurance.Kind` 映射到一个 finding kind）、`LegacyKinds`、`CanonicalGTIDRanges`（waiver evidence 规范格式：MySQL `uuid:a-b`（十六进制 uuid），接受 `uuid:1-5:7-9` 与 8.4 tag `uuid:tag:a-b`；MariaDB `domain-server:a-b`，接受 `d-s-n`）。
- `p27_health_store_test.go`: §27（#436）：`HEALTH_STORE_UNAVAILABLE` 在 Managed 表里，CRITICAL，无 Confirm，不从 assurance 派生。
- `runbook_doc_test.go`: I2 文档契约——`DefaultRegistry()` 里每个 CRITICAL kind 加上表外 CRITICAL（`MIXED_VERSION`、`META_LOCK_STALLED`、`RETRY_LOOP_FAILED`、`FINDINGS_PERSIST_FAILED`、`UPLOAD_LATE`）都必须在 `docs/guide/admin/troubleshooting.md` 的 finding runbook 节有 `### KIND` 小节且带命令块；该节全部 bash 块过 `bash -n`。
- `stale.go`: §28（P2-6.1）：`healthStaleDerive`。`HEALTH_STALE`（WARNING，Managed，无 Confirm，scope `task.state`）在 `evaluated_at` 或「没有行时的 knownSince」达到 `Facts.StaleAfter` 时打开，subject 是任务 id；`_cluster` 和 `_health` 不是 subject；detail 不含会变的年龄。
- `p261_stale_test.go`: §28（P2-6.1）：注册表与派生表（恰好 5×sweep 打开、4×sweep 与未来的 `evaluated_at` 不开、任务消失关闭、detail 稳定）。
- `signal_factat_test.go`: §25.8 R3：带 `SuccessFactAt` 的信号关闭时 CLOSE `FactAt` 是它，不带或晚于本轮时是本轮时间。
- `signals.go`: P2-4 信号与任务状态 kind 的派生/关闭规则：信号在失败后打开、首次成功或探针证明时关闭、过期显示为 INFO；DUMP_STALLED 与 SOURCE_UNREACHABLE 作用域均为 `task.state`、由 `TaskFacts.Liveness`（源存活时钟）派生：静默 ≥45s 为 DUMP_STALLED（任何状态），最近一次失败距最后读到字节 ≥90s 为 SOURCE_UNREACHABLE（退避不计入），同一轮以 HANDED_OFF 交接；关闭时，任务已停/失败/他处持有无需时钟即可关闭（使 `_health` 代评在旧 worker 被 kill -9 且任务收敛到 STOPPED 后立即关掉残留告警），而无时钟的 `desired=RUN` 代评轮不误关。另有 TASK_FAILED（按 `ClassifyFailure` 的类别）、TASK_TRANSITION_STALLED（任务行派生）、TASK_UNADOPTED（详情文本 `TaskUnadoptedDetail` 与旧 sink 共用；`TaskFacts.Unadopted`：无任务库的 standalone 下，任务只是 data_dir 里有分段的目录，本进程没有它的记录，复制停着直到 adopt；#385）。
- `pr5_property_test.go`: ADR 0011 PR-5 / 清单 C6 的属性测试——不完整 `chain.local` 对链 finding 零转移（不开不关）；仍被推导的 key 任何一轮都不产生 CLOSE（单调打开）；事实消失且目录完整时以 `EVAL` 关一次且不再开。
- `reconcile.go`: `Registry.Desire`、`Registry.Reconcile`（只对 Managed kind 产生转移；所需 scope 不全完整（也不 UPDATE/DOWNGRADE，ESCALATE 照常）、`ClearRule.Holds` 不成立或在 HoldDown 内（从 `Facts.AbsentSince` 起算）不关闭；降级是显式 DOWNGRADE；同 key 重复行只产生一条转移；转移带 `FactAt`；精确 waiver 以 WAIVED 关闭；generation 留给存储分配）、`Registry.Candidates`/`Registry.Pending`（设计 §20.3：Confirm kind 的新实例只有上一轮也推导出（`Facts.Confirmed`）才进入 Desired，已打开的不受影响）、`Registry.HealthOf`（CRITICAL→UNHEALTHY、WARNING→DEGRADED、INFO 不计；Managed kind 的非信号、且在 `Produced` 中的 scope 不完整→UNKNOWN；信号的内部 unknown 不进健康）。 信号的 CLOSE 在 `SignalState.SuccessFactAt` 存在时以它为 `FactAt`（§25.8 R3）。ADR 0011 PR-5：finding 的打开区间保持单调——事实还在就不关，换 owner 只改谁有权关与归因，没有 `OWNER_CHANGED` 关闭路径；不完整的观察既不开也不关。`SEGMENT_MISSING` 随统一规则：文件回到同一份已验证目录、且该 key 不再被推导时以 `EVAL` 关闭。`Facts.NodeGone` 时这些 finding 不参与严重级别，`chain.local` 强制进 Unknown，状态为 UNKNOWN 且 `UnknownDetail` 为 `node gone`；非链 CRITICAL 仍是 UNHEALTHY。
- `p262_owner_test.go`: §30 + PR-5。不完整的链观察零转移、仍被推导的 key 不先关再开、`UPLOAD_UNVERIFIED` 不走链路径；`NodeGone` 把链上的 CRITICAL 打成 UNKNOWN(node gone)，另有 `TASK_FAILED` 时仍是 UNHEALTHY。
- `fence.go`: `Fence`（cluster / standalone / never-leased，Proxy、Delegated）和 `TransitionDigest`。ADR 0011 PR-3：`ChainVerified` 由评估器在持有者读到目录后置位；`RecordChainOwner` 只在集群、非 Proxy、非 Delegated、且 `ChainVerified` 时为真。MySQL 与内存租约存储都用它决定是否写 `chain_owner`。
- `segment_missing_owner_test.go`: ADR 0011 PR-3 + PR-5。`RecordChainOwner` 在未验证、Proxy、Delegated、standalone 时为假。`SEGMENT_MISSING` 在所有权变化时不关也不再开（PR-5 起这是所有链 finding 的统一语义）。200 个组合里，只有「`chain.local` 完整、违规消失」才以 `EVAL` 关闭。`I6_MISSING_LOCAL` 的 detail 在集群点名 `chain_owner`、standalone 点名 `node`，大小不等和对象来源不点名。

## Exports
- 见上；调用方（P2-3 起的 `tasks.Evaluator`）只用 `DefaultRegistry().Reconcile/HealthOf`。

## Dependencies
- Upstream: 尚无（P2-3 起 `internal/tasks`）。
- Downstream: `internal/assurance`。

## Maintenance

- 新增 kind 必须在 `DefaultRegistry` 有完整 spec（severity、scope、invariant、clears_when 文本、Version ≥ 1）；`assurance` 新增 kind 必须在 `fromAssurance` 有映射，否则 `TestRegistryComplete` 失败。
- 把 kind 翻成 Managed 的 PR 必须同时把该 kind 的 `Report/Resolve` 调用改为 `Signal`。
- P2-6d / #424（设计 §24.9）：`TASK_NO_PROGRESS`（CRITICAL，Managed，作用域 `task.state`，不变量 `lease`）。`TaskFacts.Progress`（`RunSince`、`LastAdvance`、`File`、`InDataDir`）与 `Facts.NoProgressAfter`（`DefaultNoProgressAfter` = 120s）。desired RUN、非 FAILED、非他处持有、没有打开的 `SOURCE_UNREACHABLE` 时：本进程有 run 则从 max(run 开始, 最后一次在 data_dir 下的推进) 起算，没有 run 则从任务行 `updated_at` 起算，超过阈值打开；推进或停止、FAILED、被他处持有时关闭。`p26d_no_progress_test.go` 覆盖注册与派生/关闭表。`TaskFacts.LeaseExpired`（P2-6e）：行上的 owner 的任务 lease 已过期，详情里 owner 显示为 `n1 (lease expired)`。§29：没有本进程 run 时，若 `Facts.UnownedAfter` 大于 0，时钟用它（评估器填 `min(sweep, no_progress_after)`），0 仍用 `no_progress_after`。本进程有 run 的仍用 `no_progress_after`。
- #427（设计 §25）：`META_UNREACHABLE`（信号 kind S17，CRITICAL，Managed，作用域 `signals`，task `_cluster`，subject 是观察到不可达的节点 id）。下一次 ping 或读有应答时关闭。
