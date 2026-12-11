package app

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"

	"binlog_server/internal/api"
	"binlog_server/internal/config"
)

func apiAuthConfig(cfg config.APIAuthConfig) api.AuthConfig {
	return api.AuthConfig{
		Enabled:        cfg.Enabled,
		Mode:           api.AuthMode(strings.ToLower(strings.TrimSpace(cfg.Mode))),
		BearerToken:    cfg.BearerToken,
		APIKey:         cfg.APIKey,
		APIKeyHeader:   cfg.APIKeyHeader,
		ProtectAPI:     cfg.ProtectAPI,
		ProtectMetrics: cfg.ProtectMetrics,
	}
}

// startWorkerHealthServer 启动 worker 专用健康检查与指标端点（/healthz、/readyz、/metrics）。
func startWorkerHealthServer(ctx context.Context, listenAddr string, timeoutCfg config.HTTPServerTimeoutConfig, metricsSrc any, authCfg api.AuthConfig) (string, error) {
	// 该服务只做最小探活与本节点指标输出，不承载控制面读写 API。
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	// Export runtime (go_*/process_*) plus this worker's local per-task health
	// and verify series (ADR 0013) without exposing task/source configs.
	mux.Handle("/metrics", api.WorkerMetricsHandler(metricsSrc, authCfg))

	server, closeIdle := buildHTTPServer(mux, timeoutCfg)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return "", err
	}

	go func() {
		<-ctx.Done()
		shutdownHTTP(server, closeIdle)
	}()

	go func() {
		err := server.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("worker health server stopped err=%v", err)
		}
	}()

	return ln.Addr().String(), nil
}
