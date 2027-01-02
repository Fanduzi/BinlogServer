# Binlog Server 学习指南

本文档面向两类读者：
- **运维人员**：学习如何部署、配置、排查故障
- **开发人员**：理解架构设计、深入代码实现

## 文档结构

```
docs/guide/
├── README.md                    # 本文档，学习路径指引
│
├── concepts/                    # 核心概念（问题驱动）
│   ├── 01-what-problem-we-solve.md    # 我们要解决什么问题
│   ├── 02-mvp-architecture.md         # 最小可行架构
│   ├── 03-why-we-need-persistence.md  # 为什么需要持久化
│   ├── 04-why-we-need-lease.md        # 为什么需要租约
│   └── 05-cluster-problems.md         # 集群模式解决的问题
│
├── admin/                       # 运维指南
│   ├── deployment.md            # 部署指南
│   ├── configuration.md         # 配置参数详解（含 CURL 示例）
│   ├── compatibility-and-cloud-rds.md # 兼容性矩阵与云 RDS 实战指南（AWS/阿里云/腾讯云）
│   ├── troubleshooting.md       # 故障排查
│   ├── upgrade.md               # 升级指南（English，逐版本说明）
│   ├── upgrade.zh-CN.md         # 升级指南（中文）
│   └── observability.md         # 可观测性
│
├── dev/                         # 开发指南
│   ├── 00-overview.md           # 概览：从 main() 到 app.Run()
│   ├── startup-flow.md          # 启动流程
│   ├── task-state-machine.md    # 任务状态机
│   ├── replication-flow.md      # 复制数据流
│   ├── metadata-layer.md        # 元数据层
│   ├── cluster-mode.md          # 集群模式
│   └── database-migrations.md   # 数据库迁移规范
│
└── reference/                   # 参考
    ├── api.md                   # API 参考
    ├── benchmarks.md            # 性能基准与规模测试报告（H1 24h 浸泡 / smoke-scale）
    ├── data-model.md            # 数据模型
    └── glossary.md              # 术语表
```

## 相关入口（guide 目录外）

- [`docs/production-readiness.md`](../production-readiness.md)：生产级验收清单（35 项 CI/E2E 门禁状态）
- [`docs/security.md`](../security.md)：鉴权、配置加密（`config encrypt`）与 standalone 任务密钥
- [`deploy/docker/README.md`](../../deploy/docker/README.md)：Docker Compose 单节点 / 高可用集群 / 一键本地沙盒演示
- [`deploy/helm/binlog-server/README.md`](../../deploy/helm/binlog-server/README.md)：Kubernetes 官方 Helm Chart
- [`deploy/grafana/README.md`](../../deploy/grafana/README.md)：官方代码校验 Grafana Dashboard
- [`docs/swagger-api-guide.md`](../swagger-api-guide.md)：Swagger UI 使用与调试说明
- [`docs/develop/TODO.md`](../develop/TODO.md)：开发 TODO 与里程碑（工程计划）

## 学习路径

### 运维人员路径

```
concepts/01 → admin/compatibility-and-cloud-rds → admin/deployment → admin/configuration → admin/observability → admin/troubleshooting
```

1. **确定定位与兼容性：** 理解系统要解决什么问题（[`concepts/01`](concepts/01-what-problem-we-solve.md)），查阅 [`admin/compatibility-and-cloud-rds`](admin/compatibility-and-cloud-rds.md) 核对 MySQL/MariaDB/云 RDS 最小权限、TLS 与参数，并参考 [`reference/benchmarks`](reference/benchmarks.md) 了解吞吐与容量特征。
2. **选择拓扑并部署：** 深入阅读 `admin/deployment`，根据规模在 Standalone、Control Plane + Worker、All-in-one 中选定部署拓扑并执行安全基线配置。源库不可用、只剩本地分段时，用同一篇的「源库不可用时，用本地分段回放」按文件顺序一次回放，并加 `set -o pipefail` 和 `--verify-binlog-checksum`。MySQL 源用 MySQL 自带的 `mysqlbinlog`，MariaDB 源用 `mariadb-binlog --skip-gtid-strict-mode`。回放后核对行数或 GTID。`mysqlbinlog --version` 印着 MariaDB 时不要拿它回放 MySQL：管道在 `check_constraint_checks` 处失败，返回 1193，一条数据都不进，文件没有坏。
3. **核对生产参数：** 查阅 `admin/configuration` 确认 `api.auth`、`--encryption-key`、`storage.retention_days`（以及可选的 `local_retention_days` / `bucket_retention_days`）与 S3 解耦上传配置。
4. **配置监控告警：** 接入 `admin/observability` 暴露的 Prometheus 指标与 `/healthz` 探针。
5. **版本升级：** 升级前按 `admin/upgrade.zh-CN`（English: `admin/upgrade`）读完从正在运行的版本到目标版本之间的每一条说明。
6. **故障应急与自愈：** 参考 `admin/troubleshooting` 处理源库权限变更、Worker 租约切换以及 S3 补传。

### 开发人员路径

```
concepts/ (全部) → dev/00-overview → dev/ (其余) → admin/ (选读)
```

1. 完整理解概念层（为什么这样设计）
2. **从 dev/00-overview 开始**，建立全局认知（main → config → app.Run）
3. 深入各模块代码实现
4. 了解运维视角

## 阅读建议

### 如果你是运维

你可能不关心代码细节，但需要理解：
- 各组件是做什么的
- 配置参数如何影响行为
- 出问题时看哪些指标、查哪些日志

**从 `concepts/01-what-problem-we-solve.md` 开始**，了解系统边界。

### 如果你是开发

你需要理解：
- 为什么引入这个组件
- 它解决什么问题
- 实现上有什么细节和坑

**推荐顺序：**

1. **概念层**：完整阅读 `concepts/` 目录
2. **概览**：`dev/00-overview.md` - 理解代码是怎么跑起来的
3. **深入**：按需阅读其他 dev 文档
4. **参考**：`reference/` 目录用于查阅

**修改表结构前必读**：`dev/database-migrations.md` - 定义了迁移规范和代码同步要求
