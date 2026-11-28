# internal/logging Module

## Files
- `logger.go`: zap 初始化、轮转与重定向。
- `logger_test.go`: 日志初始化测试。

## Exports
- `Setup(ctx, cfg)`：初始化全局日志。

## Dependencies
- Upstream: `cmd/binlog-server`。
- Downstream: `zap`, `lumberjack`。
