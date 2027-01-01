# cmd/binlog-server/cmd Module

binlog-server CLI 子命令定义目录。

## Files

| File | Responsibility |
|------|---------------|
| root.go | Cobra root command，负责参数绑定、根命令参数校验与应用启动调用；`--encryption-key` 同时用于配置值解密和 meta 源库密码加密；bind 失败不刷 Usage |
| version.go | `version` 子命令、`--version` 输出与 ASCII banner 版本信息渲染；启动失败在日志重定向撤掉之前写入配置的日志文件；SIGINT/SIGTERM 后恢复默认信号处理（再发一次立即退出），30s 内 Run 未返回则以退出码 2 结束（`shutdownWatchdog`） |
| task_key.go | `task-key generate --out <path>`：生成 32 字节随机 standalone 任务密钥（base64）写入新的 0600 文件，已存在则拒绝；只打印路径和 key id，从不打印密钥（ADR 0010） |
| config_encrypt.go | `config encrypt`：使用 AES-256-GCM 加密配置敏感值并输出 `enc:aes256:<base64>`；支持 `--value` 或 stdin（避免明文进入 shell 历史），密钥支持 `--encryption-key` 或 `BINLOG_SERVER_ENCRYPTION_KEY` |
| root_test.go | CLI 回归测试，覆盖 `version`、`--version`、`task-key generate` 与位置参数校验 |
| config_encrypt_test.go | `config encrypt` 子命令单测，覆盖 flag/stdin/env、配置加载端到端往返与错误处理 |

## Exports

- `NewRootCommand() *cobra.Command`
- `binlog-server version`
- `binlog-server --version`
- `binlog-server task-key generate`
- `binlog-server config encrypt`

## Dependencies

- Upstream: `cmd/binlog-server/main.go`。
- Downstream: `internal/config`, `internal/app`, `internal/logging`。
