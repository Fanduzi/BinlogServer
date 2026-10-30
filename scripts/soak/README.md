# scripts/soak — H1 24h 长跑证据线（ADR 0009 §6）

独立 soak harness：在 `deploy/soak/` 的双源 GTID 拓扑上跑 ≥500 TPS 混合
负载 ≥24h，按计划注入 15 类故障（每类 ≥3 次），采集资源/健康样本，最后
由 `verdict.py` 用 **mysqlbinlog + 源库 GTID_EXECUTED + 独立 MySQL 回放**
产出结论——不依赖 BinlogServer 自身的 /window 或内部断言。

## 成员

| 文件 | 角色 |
|---|---|
| `run-soak.sh` | 编排器：拓扑拉起 → 任务创建 → 负载/采样/轮转/快照/注入并发 → verdict |
| `inject.sh` | 故障注入层：每个故障执行+恢复+写 `injections.tsv`（seq fault target start end expect_kinds） |
| `load.go` | TPS 驱动：共享令牌桶控速，DML 混合（55% insert / 25% update / 15% delete / 5% marker）+ DDL 旁路；末尾输出 avg tps |
| `verdict.py` | 独立验证：GTID 连续性/无重叠、N 点回放校验、注入↔finding 交叉、健康分钟比、资源有界 |

配套：`deploy/soak/`（compose 拓扑：src-a/src-b GTID 源、meta、minio、
可重指 TCP 代理 soak-proxy、cp、w1、w2、独立 restore 实例）。

## 接口

```bash
# 完整 24h 验收跑（ADR §6 参数全默认即合规）
bash scripts/soak/run-soak.sh

# 冒烟验证机制本身（10 分钟、故障集减半、每类 1 次）
SOAK_DUR_SEC=600 SOAK_FAULT_SET=smoke SOAK_FAULT_ROUNDS=1 \
  SOAK_WARMUP_SEC=30 SOAK_SETTLE_SEC=30 bash scripts/soak/run-soak.sh
```

关键 env：`SOAK_DUR_SEC`（86400）、`SOAK_TPS`（500）、`SOAK_ROTATE_SEC`
（240，≤5min）、`SOAK_SNAPSHOTS`（10 随机点）、`SOAK_FAULT_ROUNDS`（3）、
`SOAK_FAULT_DUR_SEC`（60）、`SOAK_INJECT_GAP_SEC`（360 恢复窗口）、
`SOAK_WORK`（证据目录，默认 `tmp/soak`）、`SOAK_KEEP_UP=1`（跑完不拆栈）。

## 依赖

- `deploy/soak/docker-compose.yml`：唯一拓扑定义；worker 健康口 8081 含
  `/metrics`（go_goroutines/process_*，H1 资源证据源）。
- `deploy/soak/proxy.py`：soak-proxy 容器内 TCP 转发+`/point` 重指 API；
  所有源/meta/对象流量唯一通道，netem/iptables 故障都打在它的 eth0。
- `minio/mc` 以 `docker run --network binlog-soak_default` 辅助容器调用
  （minio server 镜像不含 mc）。
- 故障→finding 期望表在 inject.sh 各分支 `record` 行；verdict 直读
  meta 库 `task_findings`/`task_events` 核对开/关时间，不走 API。

## verdict 判项（ADR §6）

- `tps`：load.log 平均 ≥475（500 的 95% 容忍抖动）。
- `rotation`：相邻 FLUSH 间隔 ≤320s（5min+缓冲）。
- `gtid_no_gap` / `gtid_no_overlap` / `gtid_no_extra` /
  `gtid_monotone_files`：归档 binlog 的 GTID 集 == 源 committed ∖ baseline。
- `replay_checksums`：10 随机点 + latest/final 的 baseline+逐文件回放到
  `snapshots/<n>/gtid_executed.txt` 后 `CHECKSUM TABLE soak.t` 等于快照值。
- `injection_findings`：每次注入在 [start-60, end+grace] 内有期望 finding
  开启且已关闭（或对应事件）；`STABLE` 类（clock）要求窗口内零新增。
- `healthy_minutes`：注入窗口外的分钟粒度健康率 ≥99.9%（API 200 +
  RUNNING + 无 open CRITICAL）。
- `resource_bounded`：go_goroutines/process RSS/fd 末分位不超首分位
  1.5×，且绝对值在 cap 内；磁盘 du 记录备查。
