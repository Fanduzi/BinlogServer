# BinlogServer Docker Deployment Guide / 容器化部署指南

Three ready-to-run Docker Compose stacks are provided so you do not have to install or migrate the metadata MySQL manually:

1. **Single node + dedicated metadata MySQL** ([`docker-compose.yml`](../../docker-compose.yml)) — runs `meta-mysql` (MySQL 8.4), an automatic `migrate up` init container, and `binlog-server` with embedded Web Console (`/ui/`), Swagger (`/swagger/`), and Bearer auth enabled.
2. **Multi-node HA cluster** ([`docker-compose.cluster.yml`](docker-compose.cluster.yml)) — runs `meta-mysql`, `migrate`, `control-plane`, `worker-1`, and `worker-2` (`per_node` storage by default; lease-based failover across workers).
3. **One-command local sandbox demo** ([`docker-compose.demo.yml`](docker-compose.demo.yml)) — zero-prerequisite local playground with a sample GTID MySQL source (`source-mysql`), isolated `meta-mysql`, `migrate`, MinIO (`binlog-demo` bucket), `binlog-server`, Prometheus (with [`binlog-server-alerts.yml`](../prometheus/binlog-server-alerts.yml)), and Grafana (auto-provisioned with [`binlog-server-dashboard.json`](../grafana/binlog-server-dashboard.json)).

> **Metadata Isolation:** Never point a backup task at the bundled `meta-mysql` instance. It stores BinlogServer's own task state, leases, file catalog, and health findings only.

## 1. Prepare `.env`

From the repository root, create `.env` from `.env.example` and generate real secrets:

```bash
cp .env.example .env
# Generate a 32-byte AES-256 key and strong passwords/tokens:
openssl rand -hex 16   # paste into BINLOG_SERVER_ENCRYPTION_KEY (must be 32 bytes)
openssl rand -hex 24   # paste into BINLOG_SERVER_API_AUTH_BEARER_TOKEN / META_MYSQL_*
```

## 2. Start Single-Node + Meta MySQL

```bash
# Pull the official multi-arch image from GHCR and start:
docker compose up -d

# Or build directly from local source:
docker compose up -d --build
```

Verify health and open the Console:

```bash
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS -H "Authorization: Bearer <your-token>" http://127.0.0.1:8080/api/health
```

Open `http://127.0.0.1:8080/ui/` in your browser and enter `BINLOG_SERVER_API_AUTH_BEARER_TOKEN` when prompted.

## 3. Start Multi-Node HA Cluster

```bash
docker compose --env-file .env -f deploy/docker/docker-compose.cluster.yml up -d
# Or build locally:
docker compose --env-file .env -f deploy/docker/docker-compose.cluster.yml up -d --build
```

Verify workers registered with the control plane:

```bash
curl -fsS -H "Authorization: Bearer <your-token>" http://127.0.0.1:8080/api/workers
```

## 4. Connecting to External or Host MySQL Sources

- **Remote / company dev MySQL:** Enter its reachable IP/hostname and port in the Console or `POST /api/tasks`. Grant the backup account only read-only replication privileges (`REPLICATION SLAVE, REPLICATION CLIENT`) and choose a unique `server_id` that does not collide with existing replicas.
- **MySQL running on the Docker host:** Use `host.docker.internal` as `source.host` (both Compose files wire `host.docker.internal:host-gateway` for macOS and Linux).
- **Optional S3 / MinIO archiving:** Fill `BINLOG_SERVER_UPLOAD_*` in `.env` and recreate the container (`docker compose up -d`).

## 5. Upgrades & Persistence

- Named volumes (`meta-mysql-data`, `binlog-data`, `cluster-*`) persist metadata and binlog segments across container recreations.
- To upgrade, bump `BINLOG_SERVER_IMAGE` in `.env` and run `docker compose up -d`: the `migrate` service runs `./migrate up` automatically before `binlog-server` starts.
- To tear down completely (including volumes): `docker compose down -v`.

## 6. One-Command Local Sandbox Demo

For quick local evaluation (no `.env` file or external MySQL/S3 needed), start the all-in-one sandbox from the repository root:

```bash
docker compose -f deploy/docker/docker-compose.demo.yml up -d
# Or build binlog-server from local source:
docker compose -f deploy/docker/docker-compose.demo.yml up -d --build
```

Services exposed on `127.0.0.1` (demo credentials are for local evaluation only):

| Service | URL / Endpoint | Demo Credentials |
| :--- | :--- | :--- |
| BinlogServer Web Console | `http://127.0.0.1:8080/ui/` | Bearer token: `demo-binlog-server-token` |
| Grafana (pre-loaded dashboard) | `http://127.0.0.1:3000/` | Anonymous Viewer enabled; admin login `admin` / `admin` |
| Prometheus (pre-loaded alerts) | `http://127.0.0.1:9090/` | — |
| MinIO Console (`binlog-demo` bucket) | `http://127.0.0.1:9001/` | `minioadmin` / `minioadmin` |
| Sample Source MySQL 8.4 (GTID ON) | `127.0.0.1:13306` | `root` / `demo_source_root_pass`; replication user `repl` / `demo_repl_pass` |

Create and start a sample backup task against `source-mysql` (or do the same in the Console UI):

```bash
TASK_ID=$(curl -fsS -X POST http://127.0.0.1:8080/api/tasks \
  -H "Authorization: Bearer demo-binlog-server-token" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "demo-shop",
    "cluster_key": "demo-shop",
    "source": {
      "host": "source-mysql",
      "port": 3306,
      "user": "repl",
      "password": "demo_repl_pass",
      "flavor": "mysql",
      "server_id": 201
    },
    "start": { "mode": "LATEST" },
    "storage": { "retention_days": 7 }
  }' | jq -r '.id')

curl -fsS -X POST -H "Authorization: Bearer demo-binlog-server-token" \
  "http://127.0.0.1:8080/api/tasks/${TASK_ID}/start"
```

Tear down and remove all sandbox volumes when finished:

```bash
docker compose -f deploy/docker/docker-compose.demo.yml down -v
```
