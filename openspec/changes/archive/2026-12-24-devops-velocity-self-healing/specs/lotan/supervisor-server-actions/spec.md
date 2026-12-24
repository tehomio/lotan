## ADDED Requirements

### Requirement: Server-hosted deterministic DevOps flow and migration v10 time-series store

`lotan-server` SHALL host the deterministic `devops` flow when `[flows.devops] enabled = true` (default `false`), backed by `hubstore` migration v10 (`hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, `hub_devops_regressions` on SQLite and Postgres with 90-day TTL and `DeleteRepo` cleanup) and `hub_flow_state`. It SHALL separate queue wait from run time, run E-Divisive + Welch's t-test CPD, SLO, and flake scoring, and gate wakes by bead caps, cooldowns, and guardrails.

#### Scenario: Confirmed CI latency regression emits an attributed wake while healthy ticks emit none

- **WHEN** `DevOpsFlow` polls GitHub Actions runs via pure-Go `hubforge` (using ETags and rate-limit guards) and detects a statistically significant commit-attributed execution-time regression (separate from queue spikes)
- **THEN** it persists the regression in `hub_devops_regressions` with `last_good_sha` and `first_bad_sha`, emits a bounded `ci-latency-regression` `SupervisorWake`, suppresses repeat wakes during cooldown, and survives server restarts
- **AND** when subsequent ticks observe healthy runs within SLO, zero `SupervisorWake`s are emitted

#### Scenario: Open velocity-bead cap and `never_unattended` guardrails bound self-healing

- **WHEN** a repository already holds `max_open_beads_per_repo` open `devops-velocity` beads or a detected regression matches a `never_unattended` token
- **THEN** `DevOpsFlow` suppresses excess auto-drain wakes past the cap and stamps `needs_human: true` on guardrailed wakes

### Requirement: Scoped DevOps telemetry ingestion and read-only query API

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/devops/ingest` (4 MiB cap, `lotan.devops.report/v1`), authenticated by a constant-time per-repo scoped Bearer token (`secret_file` XOR `secret_env`) OR `RoleAdmin`/repo-scoped `RoleSupervisor` (`RoleWorker` returns `403`), audited as `devops.ingest`. It SHALL expose read-only `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}` (`501` when unwired; `200` with `hasData: false` when empty) and SSE `devops` events.

#### Scenario: Per-repo ingest token is strictly isolated and live-reloads through symlinks

- **WHEN** a caller sends `POST /api/v1/repos/{repoId}/devops/ingest` with that repo's symlinked `secret_file` token (including after atomic symlink rotation)
- **THEN** `lotan-server` persists the report, runs incremental SLO/flake evaluation, records an `ok` `devops.ingest` audit row, publishes a `devops` SSE event, and returns `200`
- **AND** presenting that same token to another repository's ingest route or to `GET /api/v1/repos/{repoId}/devops/summary` fails with HTTP `401`
