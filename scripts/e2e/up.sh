#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE_FILE="$ROOT_DIR/deploy/e2e/docker-compose.yml"
source "$ROOT_DIR/scripts/e2e/lib-topology.sh"

# 这里只拉起 source MySQL 和独立 metadata MySQL，避免启动 orchestrator 等按需服务。
services=(mysql57 mysql80 mysql84 percona57 percona80 meta-primary)

cd "$ROOT_DIR"
docker compose -f "$COMPOSE_FILE" up -d "${services[@]}"

for svc in "${services[@]}"; do
  echo "[e2e] waiting for $svc ..."
  for i in {1..60}; do
    # 用容器内 mysqladmin 做健康探活，确保实例已可接受连接。
    if docker compose -f "$COMPOSE_FILE" exec -T "$svc" mysqladmin ping -h127.0.0.1 -proot >/dev/null 2>&1; then
      echo "[e2e] $svc is ready"
      break
    fi
    if [[ $i -eq 60 ]]; then
      echo "[e2e] $svc not ready in time" >&2
      exit 1
    fi
    sleep 2
  done
done

echo "[e2e] all sources ready"
