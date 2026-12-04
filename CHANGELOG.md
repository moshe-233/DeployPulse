# Changelog

All notable changes to DeployPulse are documented in this file.

## [v1.0.1] - 2026-12-04

### Fixed
- **GitHub Actions CI (`.github/workflows/ci.yml`)**: Switched CI Python provisioning to `astral-sh/setup-uv` with managed Python 3.12 (`UV_PYTHON_PREFERENCE=only-managed`) so contract validation runs with bundled SQLite `>= 3.51.3` on Ubuntu 24.04 runners.

### Changed
- **GitHub Actions CI (`.github/workflows/ci.yml`)**: Upgraded `actions/checkout@v7`, `actions/setup-go@v7`, and `astral-sh/setup-uv@v10.4.2` to native Node.js 24 runtimes, eliminating Node.js 20 deprecation warnings.
- **SDLC Stage Closeout (`README.md`)**: Closed Stage 5 (Release & Delivery) and advanced the repository stage indicator to Stage 6 (Operations & Maintenance).

## [v1.0.0] - 2026-12-04

### Added
- **Control Plane & State Machine (`cmd/deploypulsed`, `internal/deploy`, `internal/domain`, `internal/store`)**
  - Strict 7-state / 10-transition deployment lifecycle with SQLite WAL persistence across 4 core tables (`services`, `deployments`, `service_locks`, `incident_reports`), per-connection `WAL`/`foreign_keys=1`/`busy_timeout>=5000`/`NORMAL` PRAGMAs, CAS updates, and single-transaction `T10` fault-to-rollback lock handover.
  - Traffic-first startup crash reconciliation (`S10a`, `S10b`, `S10c`, `S10d`, `S10e`, `S10-dual-fail`) with `flock` single-instance lock.
- **Direct Docker Engine SDK & Atomic Nginx Switching (`internal/docker`, `internal/nginx`)**
  - Direct `github.com/moby/moby/client` integration (API auto-negotiation, build/inspect/digest pinning, ownership-verified cleanup, live event loop).
  - Atomic Nginx full-config candidate rendering, `nginx -t -c` gate, `fsync` + `rename` + `reload`, worker generation tracking, and zero-`SIGKILL` graceful drain.
- **Observability, Evidence Preservation & Anti-Avalanche Rollback (`internal/observability`, `internal/rollback`, `deploy/`)**
  - Bounded `<= 2 MiB` sampler RingBuffer with `Freeze -> Inspect` ordering, distinct `memory.events` / `memory.events.local`, declared container netns TCP view, non-forged `unavailable` `/proc` degradation, and canonical JSON-first + Markdown incident reports persisted before container deletion.
  - Anti-avalanche circuit breaker (`cooldown`, `failure_threshold`, no timed half-open, no recursive rollback) and Prometheus `file_sd` target discovery + control-plane `/metrics` (16 contract metrics, CIDR-restricted).
  - Four-component Docker Compose stack (Nginx, Prometheus, Alertmanager, Grafana) with provisioned dashboard and runtime verification scripts.
- **HTTP Thin Client CLI & Demo App (`cmd/deploypulse`, `internal/client`, `demo-app/`)**
  - Pure HTTP thin client (`deploy`, `status`, `history`, `rollback`, `unlock`, `report`) with zero Docker SDK / SQLite transitive dependencies.
  - Multi-stage `demo-app` (`9.20 MiB`, `98.13%` smaller than single-stage `490.83 MiB`) with 4 fault modes (`probe_fail`, `slow`, `error_5xx`, `oom`) plus isolated bounded `/api/slow` for zero-502 flood benchmarks.
- **Verification, Delivery & Documentation (`Makefile`, `scripts/`, `.github/workflows/ci.yml`, `docs/`)**
  - Zero-502 benchmark (`scripts/bench_zero_502.py`), core E2E drill (`scripts/e2e_drill.sh`), 18-scenario real-stack matrix drill (`scripts/e2e_matrix_drill.sh`), cross-cutting checker (`scripts/collect_crosscutting_evidence.py`), and GitHub Actions CI workflow.
  - Curated 28/28 real-stack verification archive in `docs/verification/2026-12-04/` and single-host operations runbook in `docs/operations/quickstart-and-runbook.md`.
  - Apache License 2.0 (`LICENSE`).
