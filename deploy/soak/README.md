# deploy/soak — H1 长跑证据拓扑（ADR 0009 §6）

`scripts/soak/run-soak.sh` 的 compose 拓扑：GTID 双源、meta 库、s3mock
对象存储、可重指 TCP 代理、控制面 + 两 worker、独立 restore 实例。
所有源/对象流量过 soak-proxy、meta 流量过专用 soak-proxy-meta，
故障注入才有各腿的单一控制点；分开承载是因为 bulk 腿在追赶积压时会
把单进程 proxy 的 GIL 打满，meta 控制面写入随之饿死。

## 成员

| 文件 | 角色 |
|---|---|
| `docker-compose.yml` | 唯一拓扑定义：src-a/src-b（GTID 双源）、meta、s3mock、http503、proxy、proxy-meta、cp、w1、w2、restore；固定子网 `${SOAK_NET_PREFIX:-10.99.88}.0/24`（`SOAK_NET_PREFIX` 让判定器金标准夹具等第二个项目与长跑栈并存） + 每服务静态 IP + 每服务 `extra_hosts` 全量栈内映射——内嵌 DNS 的 TTL=0 应答在重连风暴下间歇超时、拖死租约续期与 checkpoint 覆盖（ck0010），静态化后栈内解析不再走 DNS，且容器重启重生成 `/etc/hosts` 仍带条目 |
| `Dockerfile` | binlog-server/migrate 一体化镜像（builder 默认 `golang:1.26-bookworm`，跟随 go.mod） |
| `proxy.Dockerfile` | 代理镜像：python + iproute2/iptables/curl（netem/断连/重指需要） |
| `proxy.py` | TCP 转发 + `/point` 控制 API：重指上游、`cut=1` 断活连接、`/status` 查当前指向；`PROXY_LINKS` env 限定本进程服务的腿（proxy 跑 `source,minio`，proxy-meta 跑 `meta`）；上游连接仅建连限时 10s，建连后解除超时（binlog dump 空闲 >10s 不得被掐断） |
| `config.yaml` | cp/w1/w2 共用配置：meta DSN、对象端点 `proxy:29000`（无 scheme、`use_ssl:false`）、API auth |
| `src-a.cnf` / `src-b.cnf` | 源库 GTID+ROW+binlog 参数；双侧对称开 `log_replica_updates` 与并行回放调优（任一侧都可能在切换轮当副本）；`binlog_expire_logs_seconds=86400` 覆盖整个 24h 运行（~500MiB/h≈12GiB/侧）——4h 曾在长故障窗口里过期掉对侧中转的待恢复 GTID（a33 级联死）；src-a/src-b/meta 在 compose 里带 `oom_score_adj:-500`，共享 Docker VM 受压时内核不先选这三个数据关键容器 |
| `meta.cnf` | 元数据库参数（`MYSQL_DATABASE=soak_meta`） |

## 接口

- 代理对外端口：源 `23306`（宿主 `SOAK_PROXY_SRC_PORT`）、meta `23316`
  （宿主 `SOAK_PROXY_META_PORT`，发布在 proxy-meta 上）、对象 `29000`；
  控制 API `SOAK_PROXY_CTRL`（默认 `http://127.0.0.1:29999`）。
- `/point` 在锁内检查 `if=<原目标>` 和 `if_owner=<原注入令牌>`；新目标
  可附 `owner=<注入令牌>`，普通切换清除令牌。不匹配时返回 409。
  `/capabilities` 声明条件和所有者保护，旧代理不能用于 503 注入。
- `proxy.py` 转发目标表：`source→a|b`、`meta→meta`、`minio→s3mock|http503|gone`。
- s3mock 不校验签名：宿主 `$SOAK_S3_HTTP`（默认 `http://127.0.0.1:29001`）
  无签名 HTTP 即可列/下/改/删 `binlog-soak` 桶对象。
- worker 健康口 8081/8082（宿主 18081/18082）暴露 `/metrics`
  （go_goroutines/process_*），是 H1 资源证据源。
- worker 不授予 `SYS_TIME`；单 worker 时钟故障尚无隔离原语，full 档被阻止。
- `SOAK_CONTAINER_PREFIX` 为每个容器及 worker ID 指定独立前缀，默认 `soak`；
  非默认前缀使用 `binlog-<前缀>` Compose 项目。宿主端口只绑定 `127.0.0.1`，
  每个隔离项目须配置独立端口和独立数据卷，不能复用旧实例。
- API 走 `Authorization: Bearer`（compose 内 `soak-token`）；healthz 公开。

## 依赖

- 镜像：`mysql:8.0`（src/meta/restore）、`adobe/s3mock`（对象存储，
  无需 mc/aws-cli 辅助镜像）、`golang:1.26-bookworm`（builder）、
  `python:3.12-slim`（代理基底）。
- 运行依赖 `scripts/soak/` 三个脚本；对象故障名沿用 `minio-*`。
- s3mock 数据目录可经 `SOAK_S3MOCK_DATA_DIR` 换到宿主专用卷（a39：24h 上传
  ~86G 与双源 binlog 一起撑爆 246G 的 vda1 → meta ENOSPC；缺省仍是命名卷）。
- meta schema 必须先 `migrate up` 再起 cp/w1/w2（run-soak.sh phase1 负责）。
