# Binlog Server v1.0.1

Binlog Server `v1.0.1` is a patch release adding official multi-arch Docker packaging, ready-to-run Docker Compose stacks with bundled metadata MySQL, and automated GHCR image publishing.

## Highlights

- **Official multi-arch Docker image:** Adds a root `Dockerfile` (`linux/amd64` and `linux/arm64`) bundling static `binlog-server`, `migrate`, and `migrations/` on `alpine:3.21` as non-root user `binlog` with `/healthz` healthcheck, plus `.dockerignore` and `.env.example` (#641).
- **Single-node Docker Compose stack:** Root `docker-compose.yml` brings up a dedicated `mysql:8.4` metadata database (`meta-mysql`), an automatic one-shot `migrate up` init container, and a fail-closed `binlog-server` instance with embedded Console and `host.docker.internal` mapping (#641).
- **HA cluster Docker Compose stack:** Adds `deploy/docker/docker-compose.cluster.yml` and `deploy/docker/README.md` for a multi-node `control-plane` + `worker-1` + `worker-2` deployment backed by dedicated metadata MySQL (#641).
- **Automated GHCR publishing:** Extends `.github/workflows/release.yml` to build and push multi-arch images (`ghcr.io/fanduzi/binlogserver:vX.Y.Z`, `:X.Y.Z`, and `:latest`) after all CI and release gates succeed (#641).

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No config key changes.
- API: No backend API contract changes.
- Observability: None.

## Operator Impact

- Binary deployments can upgrade in place from `v1.0.0` (or `v0.7.x` / `v0.6.0`) with zero schema or config changes.
- New and existing operators can now deploy Binlog Server directly via `docker compose up -d` using published GHCR images without maintaining a separate metadata MySQL setup by hand.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v1.0.1/docs/releases/v1.0.1.zh-CN.md
