package logging

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"binlog_server/internal/config"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Setup 初始化全局日志：使用 zap 输出，并把标准库 log 重定向到 zap。
// 返回的 cleanup 需要在进程退出前调用以停止轮转协程并 flush 缓冲。
func Setup(ctx context.Context, cfg config.LogConfig) (*zap.Logger, func(), error) {
	level := zap.NewAtomicLevel()
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, nil, fmt.Errorf("invalid log level %q: %w", cfg.Level, err)
	}

	if cfg.File == "" {
		return nil, nil, fmt.Errorf("log file is empty")
	}
	if cfg.Encoding == "" {
		return nil, nil, fmt.Errorf("log encoding is empty")
	}
	if cfg.MaxSizeMB <= 0 {
		return nil, nil, fmt.Errorf("log max_size_mb must be > 0")
	}
	if cfg.RotateInterval == "" {
		return nil, nil, fmt.Errorf("log rotate_interval is empty")
	}

	interval, err := time.ParseDuration(cfg.RotateInterval)
	if err != nil {
		return nil, nil, fmt.Errorf("parse log rotate_interval %q: %w", cfg.RotateInterval, err)
	}
	if interval <= 0 {
		return nil, nil, fmt.Errorf("log rotate_interval must be > 0")
	}

	if err := os.MkdirAll(filepath.Dir(cfg.File), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create log dir: %w", err)
	}

	rotatingFile := &lumberjack.Logger{
		Filename:   cfg.File,
		MaxSize:    cfg.MaxSizeMB,
		MaxBackups: cfg.MaxBackups,
		MaxAge:     cfg.MaxAgeDays,
		Compress:   cfg.Compress,
		LocalTime:  true,
	}

	stdoutEncoder, fileEncoder, err := buildEncoders(cfg.Encoding)
	if err != nil {
		return nil, nil, err
	}

	core := zapcore.NewTee(
		zapcore.NewCore(stdoutEncoder, zapcore.AddSync(os.Stdout), level),
		zapcore.NewCore(fileEncoder, zapcore.AddSync(rotatingFile), level),
	)
	logger := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))
	undoStdLog := zap.RedirectStdLog(logger)
	zap.ReplaceGlobals(logger)

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = rotatingFile.Rotate()
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			}
		}
	}()

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			close(stopCh)
			<-doneCh
			undoStdLog()
			_ = logger.Sync()
			_ = rotatingFile.Close()
		})
	}
	return logger, cleanup, nil
}

func buildEncoders(encoding string) (zapcore.Encoder, zapcore.Encoder, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "json":
		encoderCfg := zap.NewProductionEncoderConfig()
		encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder
		encoderCfg.TimeKey = "ts"
		encoderCfg.LevelKey = "level"
		encoderCfg.MessageKey = "msg"
		encoderCfg.CallerKey = "caller"
		encoderCfg.EncodeLevel = zapcore.LowercaseLevelEncoder
		enc := zapcore.NewJSONEncoder(encoderCfg)
		return enc, enc, nil
	case "console":
		stdoutCfg := zap.NewDevelopmentEncoderConfig()
		stdoutCfg.EncodeTime = zapcore.ISO8601TimeEncoder
		stdoutCfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
		fileCfg := zap.NewDevelopmentEncoderConfig()
		fileCfg.EncodeTime = zapcore.ISO8601TimeEncoder
		fileCfg.EncodeLevel = zapcore.CapitalLevelEncoder
		return zapcore.NewConsoleEncoder(stdoutCfg), zapcore.NewConsoleEncoder(fileCfg), nil
	default:
		return nil, nil, fmt.Errorf("invalid log encoding %q, allowed: json|console", encoding)
	}
}
