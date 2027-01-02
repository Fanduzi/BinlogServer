# Binlog Server v1.1.0

Binlog Server `v1.1.0` is a minor release unlocking cluster-mode PITR coverage, restore plans, and `STOPPED` task verification alongside Console recovery workflows, Kubernetes Helm deployment, and a code-verified Grafana dashboard.

## Highlights

- **Cluster-mode PITR & `STOPPED` task verification:** Removes the HTTP `501` gate on `GET /api/coverage`, `GET /api/tasks/{id}/coverage`, and `POST /api/tasks/{id}/restore-plan` across `shared` and `per_node` cluster topologies with truthful remote-tail breaks, and coordinates periodic verification of `STOPPED` tasks without acquiring replication leases (#655).
- **Embedded Console PITR Wizard, alert waive & TLS:** Adds the interactive Coverage & Restore-Plan Wizard (`at`/`gtid`/`latest`, prechecks, SHA-256 manifest, `restore.sh`, and bundle download), `GTID_HOLE` Waive/Un-waive dialogs, `source.tls` task configuration, and Verification/Drill status views in `/ui/` (#654).
- **Cloud-native deployment & observability pack:** Ships the official Kubernetes Helm chart (`deploy/helm/binlog-server/` for standalone and HA cluster modes), an AST-verified Grafana dashboard covering all 32 `binlog_server_*` metrics, and a one-command Docker Compose local sandbox demo (`deploy/docker/docker-compose.demo.yml`) (#653).
- **`config encrypt` CLI, Swagger & probe fixes:** Adds `binlog-server config encrypt` (AES-256-GCM `enc:aes256:` helper), preserves Go symbol tables in `Dockerfile` (`-w`), standardizes Kubernetes probes on `/healthz`, and updates `swagger.json` and `api.md` for coverage, restore-plan, findings, waive, and `/auth/config` (#652).
- **Adoption docs, benchmarks & Cloud RDS guide:** Publishes the evidence-backed Benchmark & Scale Report (`docs/guide/reference/benchmarks.md`), Compatibility Matrix & Cloud RDS Guide (`docs/guide/admin/compatibility-and-cloud-rds.md`), tightened bilingual READMEs, and the bilingual product demo film on the landing page (#656, #643).
- **Dependency, license & release-gate hygiene:** Updates `go-mysql` to `v1.17.1` (malformed binary-row and `TABLE_MAP` fixes), confirms Apache 2.0 licensing, and optimizes `release-prep-selftest` to skip binary/media assets (#650, #647, #651).

## Upgrade Notes

- Schema: No database migration is required (`minRequiredSchemaVersion` stays 11; optional schema 12 indexes unchanged).
- Config: No breaking config key changes; adds the `binlog-server config encrypt` CLI subcommand for generating `enc:aes256:` values.
- API: Cluster-mode `/api/coverage`, `/api/tasks/{id}/coverage`, and `/api/tasks/{id}/restore-plan` now return `200 OK` (with explicit breaks for unreachable `per_node` tails) instead of `501 Not Implemented`.
- Observability: Ships `deploy/grafana/binlog-server-dashboard.json`; cluster `STOPPED` tasks now run periodic verification and may open `VERIFY_FAILED`, `OBJECT_CORRUPT`, or `I6_MISSING_OBJECT` findings on pre-existing corruption or missing objects.

## Operator Impact

- In-place upgrade from `v1.0.1`, `v1.0.0`, `v0.7.x`, or `v0.6.0` with zero schema or config breakage; cluster operators immediately gain fleet-wide PITR coverage, restore plans, and Console recovery workflows.
- Pre-existing corrupt segments or missing objects on `STOPPED` cluster tasks are now surfaced by periodic verification (returning HTTP `503` on `/api/health` when `CRITICAL`).
- Kubernetes and evaluation users can adopt the official Helm chart, Grafana dashboard, and one-command Docker Compose sandbox directly from the repository.

## Known Issues

- None.

## Chinese Release Notes

https://github.com/Fanduzi/BinlogServer/blob/v1.1.0/docs/releases/v1.1.0.zh-CN.md
