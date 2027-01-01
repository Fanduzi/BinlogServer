# BinlogServer Grafana Dashboard

Out-of-the-box, code-verified Grafana dashboard for [BinlogServer](https://github.com/Fanduzi/BinlogServer).

Every `binlog_server_*` metric and label in [`binlog-server-dashboard.json`](binlog-server-dashboard.json) is automatically verified against the Prometheus collectors in `internal/api/metrics_*.go` by [`dashboard_test.go`](dashboard_test.go) during `go test ./...`.

## Dashboard Sections

1. **Service & Cluster Health Overview** — Scrape targets up (`up`), healthy/unhealthy task counts, open `CRITICAL` findings, online cluster workers, upload failed file count, metric source scrape health (`binlog_server_metric_source_up`), finding store persistence (`binlog_server_finding_store_active`), and finding sink pending/error rates.
2. **Task Status, Health & Findings** — Task counts by lifecycle state (`binlog_server_task_state_count`), per-task health verdicts with reason (`binlog_server_task_healthy`), open findings table (`binlog_server_finding_open`), and findings reported rate (`binlog_server_findings_reported_total`, `binlog_server_task_open_critical`).
3. **Replication Lag, GTID Backlog & Recovery Chain** — Replication lag (`binlog_server_replication_lag_seconds`), GTID transaction backlog (`binlog_server_replication_backlog_transactions`), checkpoint age (`binlog_server_checkpoint_age_seconds`), task progress age (`binlog_server_task_progress_age_seconds`), earliest restorable event age (`binlog_server_recovery_earliest_age_seconds`), recovery breaks (`binlog_server_recovery_breaks`), and source switchovers (`binlog_server_source_switchovers`).
4. **S3 / Object Storage Uploads & Retention** — Upload lag (`binlog_server_task_upload_lag_seconds`), upload retry outcomes (`binlog_server_upload_retry_total`), TLS handshake failures (`binlog_server_upload_tls_failures_total`), retention-blocked local files (`binlog_server_retention_blocked_files`), and background retry freshness (`binlog_server_upload_retry_pass_last_ts`, `binlog_server_upload_retry_last_ts`).
5. **Verifier & Restore Drill Health** — Last clean verification age (`binlog_server_task_last_verified_timestamp`), verifier read throughput (`binlog_server_verify_bytes_total`), incomplete passes / deferred / unverifiable / digest-backfill counts (`binlog_server_verify_*`), and restore drill freshness (`binlog_server_restore_drill_last_success_timestamp`).
6. **Cluster Workers, Ownership & Process Runtime** — Worker heartbeat status (`binlog_server_worker_online`), lease-degraded / rebuilding / retry / failed task states, resident memory (`process_resident_memory_bytes`), goroutines (`go_goroutines`), and CPU usage (`process_cpu_seconds_total`).

## Import into Grafana

### Option 1: Grafana UI

1. Open Grafana and go to **Dashboards -> New -> Import**.
2. Upload [`binlog-server-dashboard.json`](binlog-server-dashboard.json).
3. Select your Prometheus datasource from the **Prometheus** dropdown at the top of the dashboard.

### Option 2: Kubernetes ConfigMap Sidecar (`kube-prometheus-stack`)

```bash
kubectl -n monitoring create configmap binlog-server-grafana-dashboard \
  --from-file=binlog-server-dashboard.json=deploy/grafana/binlog-server-dashboard.json
kubectl -n monitoring label configmap binlog-server-grafana-dashboard grafana_dashboard=1
```

### Option 3: Local One-Command Sandbox

The local demo stack in [`deploy/docker/docker-compose.demo.yml`](../docker/docker-compose.demo.yml) auto-provisions Prometheus (with [`deploy/prometheus/binlog-server-alerts.yml`](../prometheus/binlog-server-alerts.yml)) and this Grafana dashboard out of the box.

## Scraping Notes

- When `api.auth.protect_metrics: true` (required in production and non-loopback binds), configure Prometheus `authorization` / `bearer_token` (or `ServiceMonitor` `bearerTokenSecret` in the Helm chart).
- In `cluster` mode, scrape both control-plane (`/metrics` on `:8080`) **and** every worker (`/metrics` on `:18081`) so per-task health (`binlog_server_task_*`) and verifier (`binlog_server_verify_*`, `binlog_server_restore_drill_*`) series are collected from each owning worker (ADR 0013).
