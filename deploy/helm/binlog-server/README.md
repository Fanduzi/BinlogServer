# BinlogServer Helm Chart

Official Kubernetes Helm chart for [BinlogServer](https://github.com/Fanduzi/BinlogServer) — centralized MySQL binlog continuous backup and point-in-time recovery (PITR).

## Supported Topologies

| Mode | Workloads | Storage | Metadata MySQL |
| :--- | :--- | :--- | :--- |
| `standalone` (default) | 1-replica `StatefulSet` (`control-plane` + `worker`) + `Service` + headless `Service` | Per-pod PVC (`ReadWriteOnce`) | Optional (`meta.enabled=true` + pre-install/pre-upgrade `migrate up` Hook Job) |
| `cluster` (`per_node`, default) | Stateless `control-plane` `Deployment` + `worker` `StatefulSet` | `volumeClaimTemplates` (`ReadWriteOnce` per worker pod, deterministic `worker_id = pod name`) | Required (`migrate up` pre-install/pre-upgrade Hook Job) |
| `cluster` (`shared`) | Stateless `control-plane` `Deployment` + `worker` `StatefulSet` | Shared `ReadWriteMany` PVC (`worker.persistence.existingClaim` or chart-managed PVC) | Required (`migrate up` pre-install/pre-upgrade Hook Job) |

## Production-Safe Defaults

- **Fail-closed auth & encryption:** `production: true`, `config.api.auth.enabled: true` (`bearer` mode, protecting `/api/*`, `/metrics`, and `/swagger/*`).
- **Safe probes:** Liveness and readiness probes always target unauthenticated `GET /healthz` (port `8080` on standalone/control-plane; port `18081` on workers). Probes **never** hit `/api/health`, which requires authentication and returns `503` whenever a `CRITICAL` backup finding is open.
- **Graceful shutdown:** `terminationGracePeriodSeconds: 40` matches BinlogServer's internal 30-second shutdown watchdog (`HTTP 5s + runners 10s + background 5s + findings 5s`, capped at 30s) with 10s of headroom.
- **Hardened non-root containers:** Runs as `uid=1000` / `gid=1000` (`binlog` user from `Dockerfile`), `readOnlyRootFilesystem: true` (writable `emptyDir` mounts at `/app/logs` and `/tmp`), `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, `seccompProfile: RuntimeDefault`, and `automountServiceAccountToken: false`.
- **Clean secret handling:** No credentials are stored in the `ConfigMap` or hardcoded in `values.yaml`. Use `secrets.existingSecret` in production.

## Prerequisites

- Kubernetes `>= 1.24`
- Helm `>= 3.10`
- For `mode=cluster` (or `mode=standalone` with `meta.enabled=true`): a **dedicated** MySQL 8.0 / 8.4 metadata database (never back up the metadata MySQL itself).
- Optional: S3-compatible object storage (AWS S3, MinIO, etc.) for decoupled cold-storage archiving.
- Optional: Prometheus Operator CRDs (`monitoring.coreos.com/v1`) if enabling `ServiceMonitor` / `PrometheusRule`.

## 1. Create the Secrets Object

Create a Kubernetes Secret before installing (recommended for production):

```bash
kubectl create namespace binlog-server

kubectl -n binlog-server create secret generic binlog-server-secrets \
  --from-literal=encryption-key="$(openssl rand -hex 16)" \
  --from-literal=api-bearer-token="$(openssl rand -hex 24)" \
  --from-literal=meta-dsn="binlog_meta:<meta-password>@tcp(meta-mysql.db.svc:3306)/binlog_server_meta?parseTime=true"
```

Add optional keys to the same Secret when enabling S3 upload, alert webhooks, standalone encrypted task records, or restore drills:

- `upload-access-key` / `upload-secret-key` (when `config.upload.endpoint` and `config.upload.bucket` are set)
- `notify-webhook-token` (when `config.notify.webhookUrl` is set)
- `standalone-task-key` (when `mode=standalone` without metadata MySQL; generate with `binlog-server task-key generate`)
- `verify-drill-dsn` (optional isolated restore-drill MySQL DSN)

## 2. Install

### Standalone (local PVC only, encrypted `.tasks.enc`)

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server \
  --set mode=standalone \
  --set secrets.existingSecret=binlog-server-secrets
```

### Standalone + Dedicated Metadata MySQL

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server \
  --set mode=standalone \
  --set meta.enabled=true \
  --set secrets.existingSecret=binlog-server-secrets
```

### Cluster HA (`per_node` storage, default)

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server \
  --set mode=cluster \
  --set controlPlane.replicaCount=2 \
  --set worker.replicaCount=2 \
  --set controlPlane.podDisruptionBudget.enabled=true \
  --set worker.podDisruptionBudget.enabled=true \
  --set secrets.existingSecret=binlog-server-secrets
```

### Cluster HA (`shared` RWX PVC storage)

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server \
  --set mode=cluster \
  --set config.cluster.storage=shared \
  --set worker.persistence.storageClass=efs-sc \
  --set secrets.existingSecret=binlog-server-secrets
```

### Enable Prometheus Operator Monitoring

```bash
helm upgrade --install binlog-server ./deploy/helm/binlog-server \
  --namespace binlog-server \
  --set mode=cluster \
  --set secrets.existingSecret=binlog-server-secrets \
  --set monitoring.serviceMonitor.enabled=true \
  --set monitoring.serviceMonitor.labels.release=kube-prometheus-stack \
  --set monitoring.prometheusRule.enabled=true \
  --set monitoring.prometheusRule.labels.release=kube-prometheus-stack
```

In `cluster` mode, two `ServiceMonitor` resources are created automatically:
- `<release>-binlog-server` scrapes the control-plane `/metrics` (port `8080`).
- `<release>-binlog-server-worker` scrapes every worker pod's `/metrics` (port `18081`) via the headless worker Service, ensuring per-task health and verifier metrics are scraped from each owning worker (ADR 0013).

When `config.api.auth.mode=bearer` and `config.api.auth.protectMetrics=true`, both `ServiceMonitor` resources automatically attach `bearerTokenSecret` pointing at the release's Secret (`api-bearer-token`).

## 3. Schema Migrations & Upgrades

When metadata MySQL is active (`mode=cluster` or `meta.enabled=true`) and `migrate.enabled=true`, a `pre-install,pre-upgrade` Helm Hook `Job` runs:

```text
/usr/local/bin/migrate up --path /app/migrations
```

If you prefer managing schema migrations outside Helm (for example, during major protocol upgrades that enforce the live-registration fence), pass `--set migrate.enabled=false`.

## 4. Key Configuration Reference

| Value | Default | Description |
| :--- | :--- | :--- |
| `mode` | `standalone` | `standalone` or `cluster` |
| `production` | `true` | Sets `PRODUCTION` env var (requires 32-byte encryption key and protected API/metrics) |
| `image.repository` | `ghcr.io/fanduzi/binlogserver` | Container image repository |
| `image.tag` | `""` (Chart `appVersion`) | Container image tag |
| `terminationGracePeriodSeconds` | `40` | Pod graceful shutdown grace period (10s above 30s internal watchdog) |
| `secrets.existingSecret` | `""` | Existing Secret name for runtime credentials |
| `meta.enabled` | `false` | Enable metadata MySQL in `standalone` mode (always active in `cluster` mode) |
| `migrate.enabled` | `true` | Run `migrate up` pre-install/pre-upgrade Hook Job when metadata MySQL is active |
| `config.cluster.storage` | `per_node` | `per_node` (StatefulSet `volumeClaimTemplates`) or `shared` (RWX PVC) |
| `config.upload.endpoint` | `""` | S3/MinIO `host[:port]` without URL scheme |
| `config.upload.bucket` | `""` | S3/MinIO bucket name |
| `config.upload.useSsl` | `true` | Use HTTPS for object storage (`false` for plaintext HTTP MinIO) |
| `controlPlane.replicaCount` | `2` | Control-plane Deployment replicas (`mode=cluster`) |
| `worker.replicaCount` | `2` | Worker StatefulSet replicas (`mode=cluster`) |
| `monitoring.serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor`(s) |
| `monitoring.prometheusRule.enabled` | `false` | Create `PrometheusRule` aligned with `deploy/prometheus/binlog-server-alerts.yml` |
| `ingress.enabled` | `false` | Create Kubernetes `Ingress` for Web Console and HTTP API |
