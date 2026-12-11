package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"binlog_server/internal/config"
)

func TestApp_ClusterWorkerRoleExportsTaskHealthMetrics(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		Mode:       "cluster",
		Cluster: config.ClusterConfig{
			Role:                   "worker",
			WorkerHealthListenAddr: "127.0.0.1:0",
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()

	waitReady(t, a)
	resp, err := http.Get("http://" + a.WorkerHealthAddr() + "/metrics")
	if err != nil {
		t.Fatalf("GET worker /metrics: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET worker /metrics status=%d err=%v", resp.StatusCode, readErr)
	}
	for _, want := range []string{"go_goroutines", "process_resident_memory_bytes", "binlog_server_task_healthy"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Fatalf("worker /metrics missing %q:\n%s", want, body)
		}
	}
	if bytes.Contains(body, []byte("binlog_server_task_state_count")) {
		t.Fatalf("worker /metrics must not export control-plane inventory:\n%s", body)
	}

	cancel()
	waitRunExit(t, errCh)
}

func TestApp_ClusterWorkerRoleMetricsRespectsProtectMetricsAuth(t *testing.T) {
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		Mode:       "cluster",
		Cluster: config.ClusterConfig{
			Role:                   "worker",
			WorkerHealthListenAddr: "127.0.0.1:0",
		},
		API: config.APIConfig{
			Auth: config.APIAuthConfig{
				Enabled:        true,
				Mode:           "bearer",
				BearerToken:    "worker-scrape-token",
				ProtectMetrics: true,
			},
		},
	}
	a := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- a.Run(ctx) }()

	waitReady(t, a)
	base := "http://" + a.WorkerHealthAddr()
	assertHTTPStatus(t, base+"/healthz", http.StatusOK)
	assertHTTPStatus(t, base+"/readyz", http.StatusOK)
	assertHTTPStatus(t, base+"/metrics", http.StatusUnauthorized)

	req, err := http.NewRequest(http.MethodGet, base+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer worker-scrape-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET worker /metrics with bearer: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET worker /metrics with bearer status=%d err=%v", resp.StatusCode, readErr)
	}
	if !bytes.Contains(body, []byte("binlog_server_task_healthy")) {
		t.Fatalf("authenticated worker /metrics missing binlog_server_task_healthy:\n%s", body)
	}

	cancel()
	waitRunExit(t, errCh)
}
