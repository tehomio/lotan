# Proposal: DevOps Velocity Monitoring, Statistical Regression Detection & Self-Healing (`devops-velocity-self-healing`)

## Problem

Lotan functions effectively as a software factory for building features and triaging production alerts, but it lacks active awareness and self-healing for **how long it takes to build, test, verify, and land software**:

1. **Brittle static "test-sla" checks instead of continuous regression detection:** Today the repository relies on static wall-clock caps (the 60-second bash `SECONDS` timer in `.github/workflows/ci.yml` for `go-integration`, the 15-second per-scenario ceiling in `internal/itest`, and scenario count limits in `internal/itaudit`). Static ceilings miss gradual multi-PR latency creep until a hard limit suddenly breaks unrelated PRs, cry wolf on transient GitHub runner queue spikes, and do not generalize across workflows, jobs, test suites, or other managed repositories.
2. **No automated attribution, flake-waste ranking, or self-healing loop:** `internal/runrecord`, `internal/telemetry`, and `internal/baseline` already classify finished runs into `ci_merge_wait`, `agent_active`, `human_wait`, and `scheduler_overhead`, and `internal/hubforge` already speaks pure-Go GitHub REST `/actions/runs`. Yet nothing continuously ingests CI workflow/job/step timings, per-test durations, cache efficiency, or flake/rerun waste; nothing pinpoints latency jumps to the offending commit/PR; and nothing wakes the supervisor to diagnose and drain targeted optimization or flake-remediation beads.
3. **No server-side OTLP export or Grafana SLO dashboard:** `lotan-server` does not yet wire `internal/telemetry`, leaving no Mimir-backed SLO compliance, error-budget, CI/queue latency, flake-waste, or factory-velocity visualization in `tevel`'s Grafana Terraform stack (`lotan/dashboard`).

Industry engineering-productivity leaders (Google TAP/EngProd, Meta DevInfra/Sandcastle, MongoDB/Netflix Hunter & Apache Otava, Uber/Spotify) treat build/test/CI latency as a first-class SLO-governed service: separating runner queue wait from execution time, detecting commit-attributed step regressions deterministically via non-parametric change-point detection (E-Divisive + Welch's t-test) rather than noisy fixed thresholds, ranking flaky tests by wasted developer/agent minutes, and keeping steady-state monitoring 100% deterministic while invoking reasoning only on confirmed exceptions.

## Scope

### In scope
- **3-layer DevOps signal monitoring:**
  - **Layer 1 (Zero-config CI):** Pure-Go `hubforge` polling of GitHub Actions workflow runs and per-attempt jobs/steps (`GET /actions/runs`, `GET /actions/runs/{id}/attempts/{attempt}/jobs`) with `If-None-Match` ETags, rate-limit backoff, and explicit runner-queue vs. execution-time separation — plus standalone `gh` parity in `internal/forge`.
  - **Layer 2 (Per-test & build-step telemetry):** Authenticated `POST /api/v1/repos/{repoId}/devops/ingest` on `lotan-server` (constant-time per-repo scoped Bearer token via `secret_file` XOR `secret_env`, or `RoleSupervisor`/`RoleAdmin`, audited as `devops.ingest`) paired with `lotan devops record --format junit|go-test-json|generic` CLI parser/emitter producing `lotan.devops.report/v1`.
  - **Layer 3 (Factory velocity):** Computing Lotan delivery latency (`ci_merge_wait` p90, build wall-clock p90, retry/exhaustion waste ratio) from `hub_leases`/`hub_drains` on the hub and archived `summary.json` runs locally.
- **Deterministic statistical detection engine (`internal/devops`):**
  - Pure-Go **Apache Otava / Hunter-style Change-Point Detection** (exact 1D E-Divisive segmentation with deterministic Welch's t-test over commit-ordered time-series) pinpointing step regressions to `(last_good_sha, first_bad_sha)` while ignoring single-run jitter.
  - **Rolling p50/p90 SLO budget & error-budget evaluation** separating queue wait from execution time and detecting chronic multi-PR drift.
  - **Cross-run flake & rerun minute-waste scoring** across Layer 1 reruns and Layer 2 test outcomes.
- **Server-hosted & standalone deterministic supervisor flow + bounded LLM self-healing:**
  - New deterministic `devops` flow (`internal/supervisorflows/devops.go`, `internal/hubsupervisor/devops_adapter.go`, 9th built-in supervisor plugin) running with **zero LLM cost on steady state**, persisting watermarks/cooldowns in `hub_flow_state` (`lotan-3f9v`), and emitting bounded `lotan.supervisor.wake/v1` exceptions only on confirmed regressions, chronic SLO breaches, cache collapse, or high-waste flakes.
  - Hidden plugin skill `.lotan/skills/lotan-supervisor-devops.md` (`disable-model-invocation: true`, 0 passive bytes) + updated `lotan-supervisor.md` + mandatory behavioral `lotan skill eval` suite. On wake, supervisor delegates read-only root-cause diagnosis to a `capable`-tier subagent and files/auto-drains targeted fix/optimization beads capped by `max_open_beads_per_repo`, cooldowns, `drain_mode`, `max_drain_priority`, and `never_unattended`/`needs-human` guardrails (recording durable escalations for runner/infra/policy issues; never auto-reverting commits or mutating infra directly).
- **Durable time-series storage (`internal/hubstore` migration v10 + local SQLite):**
  - Sequenced after `lotan-3f9v` (`server-supervisor-alerts`, migration v3). Additive migration v10 (identical SQLite & Postgres DDL) adding TTL-pruned indexed tables `hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, and `hub_devops_regressions` (default 90-day retention), reused locally via `hubstore.OpenDevOpsSQLite` in `~/.lotan/repos/<key>/devops.sqlite`.
- **Configuration & trust boundary:**
  - Committable numeric-only `[devops]` SLO table in `.agents/lifecycle.toml` (zero commands, URLs, paths, or secrets), read on `lotan-server` directly from bare mirrors via `git show` with zero worktree checkout or hook execution.
  - Local-only `[supervisor.devops]` and server `--supervisor-config` (`[flows.devops]`, `[devops]`, `[devops.ingest."owner/repo"]`, `[repos."owner/repo".devops]`) with fail-closed exit-`2` startup validation.
- **Visibility surfaces, `lotan-server` OTLP & Grafana SLO dashboard (`lotan/dashboard`):**
  - CLI: `lotan devops record|check|status|report` and `lotan supervisor devops [--json]`.
  - Never-fatal `internal/telemetry` OTLP wiring in `lotan-server` (`service.name="lotan-server"`, `lotan.component="server"`) + 18 closed-set, bounded-cardinality `lotan.devops.*` OTel metrics.
  - Hub HTTP query API (`GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`, SSE `devops`) + read-only Hub Web UI `Velocity` tab (`/repos/:client/velocity`, WCAG 2.2 AA, verified by `mise run hubui:verify`).
  - Canonical `lotan/dashboard` specification for a dedicated authoritative Grafana dashboard **`Lotan DevOps & Velocity SLOs`** (`uid: lotan-devops-slo`, folder `Lotan`, 5 rows, visualization-only with zero duplicate Grafana alert rules), plus a concrete companion `tevel` rollout plan to be filed in `tevel` at publish time.
- **Dogfooding in `tehomio/lotan`:**
  - Configure `[devops]` SLOs in `tehomio/lotan`'s `.agents/lifecycle.toml` and replace the naive bash `SECONDS` timer in `.github/workflows/ci.yml` (`go-integration`) with `lotan devops record` (`go test -json`) + `lotan devops check` while preserving the 60s Tier-1 ceiling and `mise run go:test:it`.

### Out of scope
- Automatic git reverts of regressing commits or unreviewed quarantine PRs bypassing normal Build drain cycles.
- Executing repo-declared build or test commands on `lotan-server` (untrusted-repo isolation remains absolute).
- Downloading and extracting arbitrary GitHub Actions artifacts on `lotan-server` (Layer 2 telemetry enters via the schema-validated ingest endpoint / CLI).
- New gRPC protobuf definitions in `proto/lotan/hub/v1/hub.proto` (existing `SupervisorConnect`/`SupervisorWake` suffice).
- Editing `tehomio/tevel` Helm/NetworkPolicy/Terraform files inside this `lotan` repository (tracked via the companion `tevel` epic filed at publish time once the `lotan` release lands).

## Settled decisions

1. **Signal layers:** Full 3-layer stack — Layer 1 zero-config GitHub Actions workflow/job/step timings, queue wait, and rerun/attempt rates via pure-Go `hubforge` (and `gh` in standalone mode); Layer 2 optional per-test/build timing ingestion (JUnit XML / `go test -json` / generic JSON); Layer 3 Lotan factory latency (`ci_merge_wait`, build wall-clock, retry/exhaustion waste).
2. **Hosting & config split:** Server-hosted deterministic `devops` supervisor flow on `lotan-server` + standalone local fallback, with committable numeric-only `[devops]` SLOs in `.agents/lifecycle.toml` (zero shell commands or secrets) and local-only / `--supervisor-config` operational & secret settings (`[supervisor.devops]`, `[flows.devops]`, `[devops]`).
3. **Detection algorithm:** Hybrid deterministic pure-Go engine combining Apache Otava/Hunter-style statistical change-point detection (E-Divisive segmentation with deterministic Welch's t-test over commit-ordered series), rolling p50/p90 SLO budgets (separating queue wait from execution time), and cross-run flake/rerun minute-waste scoring.
4. **Self-healing autonomy:** Bounded closed-loop via Supervisor LLM + Build factory — deterministic flow wakes LLM only on confirmed regressions, chronic SLO breaches, cache collapse, or high-waste flakes; LLM delegates read-only root-cause diagnosis to a `capable`-tier subagent and files/auto-drains targeted fix/optimization beads capped by per-repo open-bead limits, cooldowns, `drain_mode`, `max_drain_priority`, and `never_unattended`/`needs-human` guardrails (no auto-reverts or direct infra mutations).
5. **Layer 2 ingestion:** Authenticated `POST /api/v1/repos/{repoId}/devops/ingest` on `lotan-server` (constant-time per-repo scoped Bearer token via `secret_file` XOR `secret_env`, or `RoleSupervisor`/`RoleAdmin`) paired with `lotan devops record --format junit|go-test-json|generic` CLI parser/emitter producing `lotan.devops.report/v1`.
6. **Storage & sequencing:** Sequenced after `lotan-3f9v` (`server-supervisor-alerts`, migration v3 `hub_flow_state`); additive `hubstore` migration v10 with TTL-pruned indexed tables (`hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, `hub_devops_regressions`, default 90-day retention) on SQLite + Postgres, reusing the same Go schema locally in `~/.lotan/repos/<key>/devops.sqlite`.
7. **Visibility surfaces & `lotan-server` OTLP:** Full surface — CLI (`lotan devops status|report|check|record`, `lotan supervisor devops`), OTel metrics (`lotan.devops.*` emitted from both `lotan-server` via newly wired never-fatal OTLP meter and `lotan` CLI), Hub HTTP query API (`GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`), and a read-only Hub Web UI `Velocity` tab verified via `mise run hubui:verify`.
8. **Dogfooding in `tehomio/lotan`:** Declare `[devops]` SLOs in `tehomio/lotan`'s `.agents/lifecycle.toml` and modernize `.github/workflows/ci.yml` to replace the naive 60s bash wall-clock timer with `lotan devops record` (`go test -json`) + `lotan devops check`.
9. **Grafana SLO dashboard (`lotan/dashboard` + `tevel` companion portion):** Define a dedicated authoritative Grafana dashboard `Lotan DevOps & Velocity SLOs` (`uid: lotan-devops-slo`, folder `Lotan`, managed as `grafana_dashboard.lotan_devops_slo` from `dashboards/lotan/devops-slo.json` in `tevel`'s `infra/layers/50-platform/terraform/grafana/dashboards-lotan.tf`) with 5 rows (SLO Compliance & Error Budgets, CI Pipeline & Queue Latency, Test Suite & Flake Waste, Change-Point Regressions & Self-Healing, Factory Delivery Velocity) consuming only `lotan/observability` metrics. Keep SLO breach/regression detection and wakes inside `lotan-server`'s deterministic `devops` flow (visualization-only Grafana dashboard, zero duplicate alerts), and file a companion `tevel` implementation epic/bead at publish time to wire `lotan-server` OTLP -> `alloy.prod.svc.cluster.local:4318` -> Mimir, enable `[flows.devops]`, and deploy `devops-slo.json` + `dashboards-lotan.tf`.

## Sequencing, Blast-Radius & Rollback

- **Sequencing:** Published `lotan` epic depends on `lotan-3f9v` (`server-supervisor-alerts`), building cleanly on migration v3 (`hub_flow_state`) and server-hosted flow infrastructure while staying collision-free with `lotan-64ns` (`epic-acceptance-and-scope-integrity`, distinct IT IDs `IT-HUB-14`/`IT-SUP-08` and zero migration conflict).
- **Blast radius:** Additive migration v10 (`CREATE TABLE` ×4 + indexes; zero edits to v1–v9 tables); backwards-compatible config defaults (`[devops] enabled = false`, `[supervisor.devops] enabled = false`, `[flows.devops] enabled = false`); zero `hub.proto` changes; silent no-op `lotan-server` OTLP wiring unless `OTEL_EXPORTER_OTLP_*` is explicitly set; fork-safe optional push in `.github/workflows/ci.yml`.
- **Safe Rollout (expand-then-contract):** Land `lotan-3f9v` → land `devops-velocity-self-healing` → cut `lotan`/`lotan-server` release → execute companion `tevel` epic (`lotan-server` OTLP + Alloy NetworkPolicies → verify `lotan_devops_*` in Mimir → apply `grafana_dashboard.lotan_devops_slo` → enable `[flows.devops]` & `tevel` `[devops]` SLOs).
- **Rollback:** Instant config disable (`[flows.devops] enabled = false`, unset `OTEL_EXPORTER_OTLP_ENDPOINT`, or `[devops] enabled = false`). Binary rollback to a pre-v10 `lotan-server` is safe: `hub_devops_*` tables sit dormant and untouched by v9 queries.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`, this change updates 7 registered domains:
- `lotan/configuration` — committable numeric-only `[devops]` lifecycle table, local-only `[supervisor.devops]`, `--supervisor-config` `[flows.devops]`/`[devops]`/`[devops.ingest.*]`/`[repos.*.devops]`.
- `lotan/supervisor-server-actions` — server-hosted `devops` flow, migration v10 (`hub_devops_*` + TTL), scoped `POST /devops/ingest` + `devops.ingest` audit, read-only `GET /devops/{summary,series,regressions}`, SSE `devops`.
- `lotan/observability` — never-fatal `lotan-server` OTLP meter (`service.name="lotan-server"`, `lotan.component="server"`) and 18 bounded-cardinality `lotan.devops.*` metrics.
- `lotan/cli` — `lotan devops record|check|status|report`, `lotan supervisor devops`, `lotan supervisor plugins` (`devops`), `lotan status` lifecycle `[devops]` rendering.
- `lotan/web` — read-only `Velocity` tab on `RepoPage` (`/repos/:client/velocity`) verified by `mise run hubui:verify`.
- `lotan/payload` — hidden `.lotan/skills/lotan-supervisor-devops.md` (`disable-model-invocation: true`), updated `lotan-supervisor.md`, generated adapters, and behavioral skill evals.
- `lotan/dashboard` — authoritative visualization-only Grafana dashboard `Lotan DevOps & Velocity SLOs` (`uid: lotan-devops-slo`, 5 rows, managed in `tevel`'s `dashboards-lotan.tf`).
