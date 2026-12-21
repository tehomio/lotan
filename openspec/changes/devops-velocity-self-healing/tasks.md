# Tasks: DevOps Velocity Monitoring, Statistical Regression Detection & Self-Healing (`devops-velocity-self-healing`)

Tasks are dependency-ordered and file-disjoint. Owners follow lifecycle `package_owners` (`ux-designer` for `internal/hubui/`; lowest capable engineer tier otherwise). Sequence this epic after `lotan-3f9v` (`server-supervisor-alerts`).

## 1. Foundations (Parallel Wave 1)

- [ ] 1.1 **T1 — Add `hubstore` migration v4 (`hub_devops_*`), `DevOpsStore`, `OpenDevOpsSQLite`, and TTL pruning** (`junior-engineer`, depends on: none)
  - Files: `internal/hubstore/migrations.go`, `internal/hubstore/devops.go`, `internal/hubstore/devops_test.go`, `internal/hubstore/store.go`, `internal/hubstore/store_test.go`
  - Scope: Append additive migration v4 creating `hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, and `hub_devops_regressions` with identical SQLite + Postgres DDL (no FK to `hub_repos`). Implement `DevOpsStore` embedded in `Store` (`Upsert*/List*/Resolve*/PruneDevOps`), export `OpenDevOpsSQLite(ctx, path)` reusing migration v4 DDL for standalone mode, clean up `hub_devops_*` in `DeleteRepo`, and add all 4 tables to `postgresBackend` cleanup in `store_test.go`.
  - Verification: `go test -race ./internal/hubstore/...`

- [ ] 1.2 **T2 — Add committable numeric-only `[devops]` SLO table to `lifecycleconfig`, schema, and `status` report** (`junior-engineer`, depends on: none)
  - Files: `internal/lifecycleconfig/devops.go`, `internal/lifecycleconfig/devops_test.go`, `internal/lifecycleconfig/resolve.go`, `internal/lifecycleconfig/validate.go`, `.lotan/schemas/lifecycle.schema.yaml`, `.lotan/adapters/lifecycle.toml`, `internal/cli/lifecycle_report.go`
  - Scope: Implement numeric-only `[devops]` layering (`Core -> Global -> Repo -> HomeLocal`), bounds validation (p90 >= p50, max 32 workflows/suites, zero commands/URLs/paths/secrets), `ResolveDevOpsLayered`, and `ParseDevOpsFromTOML` (for bare-mirror server reads). Update schema, core defaults, and `renderLifecycle`.
  - Verification: `go test -race ./internal/lifecycleconfig/... ./internal/cli/... -run 'Test.*Lifecycle|Test.*DevOps'`

- [ ] 1.3 **T3 — Implement `internal/devops` (report/v1, JUnit/`go test -json`/generic parsers, E-Divisive + Welch t-test CPD, SLO & flake scorers)** (`senior-engineer`, depends on: none)
  - Files: `internal/devops/doc.go`, `internal/devops/report.go`, `internal/devops/parse_junit.go`, `internal/devops/parse_gotest.go`, `internal/devops/parse_generic.go`, `internal/devops/cpd.go`, `internal/devops/slo.go`, `internal/devops/flake.go`, `internal/devops/report_test.go`, `internal/devops/parsers_test.go`, `internal/devops/cpd_test.go`, `internal/devops/slo_flake_test.go`
  - Scope: Build `lotan.devops.report/v1` validation, JUnit XML / streaming `go test -json` / generic JSON parsers, pure-Go deterministic E-Divisive + Welch's t-test (regularized incomplete beta) CPD with `(last_good_sha, first_bad_sha)` attribution and auto-recovery, rolling p50/p90 SLO evaluator with queue-vs-run split and error budgets, and cross-run flake/rerun minute-waste scorer.
  - Verification: `go test -race ./internal/devops/...`

- [ ] 1.4 **T4 — Add `ComponentServer` option and bounded-cardinality `lotan.devops.*` OTel instruments** (`junior-engineer`, depends on: none)
  - Files: `internal/telemetry/attrs.go`, `internal/telemetry/providers.go`, `internal/telemetry/devops.go`, `internal/telemetry/devops_test.go`
  - Scope: Add `ComponentServer = "server"` and optional `Options.Component` in `internal/telemetry`. Implement never-fatal `RecordDevOpsSnapshot` / `RecordDevOpsEvent` covering all 18 closed-set bounded-cardinality `lotan.devops.*` instruments (max 32 workflows/suites per repo with `"other"` overflow; zero SHA/run/PR/bead/test labels).
  - Verification: `go test -race ./internal/telemetry/...`

- [ ] 1.5 **T5 — Add Layer 1 GitHub Actions run/job polling (ETag, rate-limit backoff, queue split) to `hubforge` and standalone `forge`** (`mid-engineer`, depends on: none)
  - Files: `internal/hubforge/actions.go`, `internal/hubforge/actions_test.go`, `internal/forge/actions.go`, `internal/forge/actions_test.go`
  - Scope: Implement `ListWorkflowRuns` (`If-None-Match` ETag + `X-RateLimit-Remaining < 100` guard) and `ListRunJobs` (per-attempt jobs/steps, queue vs. run split, `slowest_step`, closed-set `runner_class`, non-fabricated `cache_hit *bool`) in `internal/hubforge`, plus standalone `gh api` parity in `internal/forge`. Zero `statusCheckRollup` usage.
  - Verification: `go test -race ./internal/hubforge/... ./internal/forge/...`

## 2. Deterministic Flow, Hub API & Server Wiring (Waves 2–3)

- [ ] 2.1 **T6 — Add `[supervisor.devops]` config schema/validation and deterministic `supervisorflows.DevOpsFlow`** (`mid-engineer`, depends on: T1, T2, T3, T4)
  - Files: `internal/config/supervisor.go`, `internal/config/supervisor_devops.go`, `internal/config/supervisor_test.go`, `internal/supervisorflows/devops.go`, `internal/supervisorflows/devops_test.go`
  - Scope: Add local-only `SupervisorDevOps` (`[supervisor.devops]`, refused in `.agents/lotan.toml`) and deterministic `DevOpsFlow` (`Name() = "devops"`, `LevelKinds() = ["devops-source-unavailable"]`) orchestrating daily TTL pruning, Layer 1/2/3 collection, CPD/SLO/flake evaluation, OTel emission, open-bead cap, per-fingerprint cooldowns, `never_unattended` → `needs_human`, and bounded `WakeException` emission (zero wakes on steady state).
  - Verification: `go test -race ./internal/config/... ./internal/supervisorflows/...`

- [ ] 2.2 **T7 — Add `POST /devops/ingest` (scoped Bearer + audit), `GET /devops/{summary,series,regressions}`, and `ChangeDevOps` SSE** (`mid-engineer`, depends on: T1, T2, T3, T4)
  - Files: `internal/hubserver/devops.go`, `internal/hubserver/devops_test.go`, `internal/hubserver/http.go`, `internal/hubserver/auth.go`, `internal/hubserver/auth_test.go`, `internal/hubserver/registry.go`, `internal/hubserver/api.go`, `internal/itaudit/manifests.go`
  - Scope: Register the 4 HTTP routes in `hubserver`, add `devops` to `supervisorRoute` allowlist, add strictly route-and-repo-scoped constant-time ingest Bearer auth in `requireAuth` (`RoleWorker` → `403`, wrong repo/route → `401`), enforce 4 MiB body cap (`413`) and `devops.ingest` audit logging, return `501` when unwired and `hasData: false` when empty, wire `ChangeDevOps` SSE, and add initial `Routes` entries in `internal/itaudit/manifests.go`.
  - Verification: `go test -race ./internal/hubserver/... && mise run go:it:audit`

- [ ] 2.3 **T8 — Implement `hubsupervisor` DevOps adapter, extend `--supervisor-config`, and wire `lotan-server` OTLP meter** (`senior-engineer`, depends on: T5, T6, T7)
  - Files: `internal/hubsupervisor/devops_adapter.go`, `internal/hubsupervisor/devops_adapter_test.go`, `internal/hubsupervisor/host.go`, `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/supervisor_config_test.go`, `internal/hubcmd/supervisor_wire.go`, `internal/hubcmd/hubcmd.go`, `internal/hubcmd/hubcmd_test.go`
  - Scope: Implement `HubDevOpsStateStore`, `DoltDevOpsBeads`, `MirrorDevOpsSLOResolver` (bare-mirror `git show`, 64 KiB cap), `HubFactoryVelocitySource`, `DevOpsIngestRegistry` (symlink-friendly live-reloading `secret_file` XOR `secret_env`), and `Host.IngestDevOpsReport`. Extend `--supervisor-config` with `[flows.devops]`, `[devops]`, `[devops.ingest."owner/repo"]`, and `[repos."owner/repo".devops]` with fail-closed exit-`2` validation. Wire never-fatal `telemetry.Install` (`service.name="lotan-server"`, `ComponentServer`) and `DevOpsFlow` into `hubcmd.go`.
  - Verification: `go test -race ./internal/hubsupervisor/... ./internal/hubcmd/...`

- [ ] 2.4 **T9 — Add `lotan devops record|check|status|report`, register 9th built-in plugin (`devops`), standalone `DevOpsFlow`, and update goldens & manifest** (`mid-engineer`, depends on: T5, T6, T7)
  - Files: `internal/config/supervisor_plugins.go`, `internal/config/supervisor_plugins_test.go`, `internal/supervisorrun/validate.go`, `internal/supervisorrun/validate_test.go`, `internal/cli/devops_cmd.go`, `internal/cli/devops_cmd_test.go`, `internal/cli/dispatch.go`, `internal/cli/supervisor_cmd.go`, `internal/cli/supervisor_flows.go`, `internal/cli/supervisor_contract_test.go`, `internal/cli/config_cmd.go`, `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`, `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`, `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`, `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`, `internal/itaudit/manifests.go`
  - Scope: Register `devops` as the 9th built-in supervisor plugin (`lotan supervisor devops --json`, `lotan supervisor plugins --json`), wire standalone `DevOpsFlow` in `supervisor_flows.go`, implement `lotan devops record|check|status|report`, update config goldens and `internal/itaudit/manifests.go` (`Plugins["devops"]`, `Commands["devops"]`).
  - Verification: `go test -race ./internal/config/... ./internal/supervisorrun/... ./internal/cli/... && mise run go:it:audit`

## 3. Hub Web UI, Supervisor Skill & Dogfooding / ITs (Waves 3–5)

- [ ] 3.1 **T10 — Build read-only `Velocity` tab on Hub Web UI `RepoPage` with empty/error/501 states and WCAG 2.2 AA verification** (`ux-designer`, depends on: T7)
  - Files: `internal/hubui/web/src/screens/Velocity.tsx`, `internal/hubui/web/src/screens/Velocity.test.tsx`, `internal/hubui/web/src/screens/RepoPage.tsx`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/hub.ts`, `internal/hubui/web/src/types.ts`, `internal/hubui/web/e2e/velocity.spec.ts`, `internal/hubui/web/e2e/fixtures.ts`
  - Scope: Add read-only `Velocity` tab (`/repos/:client/velocity`) subscribing to SSE `devops`, showing window selector, KPI strip, accessible SVG trend chart with SLO overlay, change-point markers, and tabular fallback toggle, Confirmed Regressions and Top Flakes tables, plus explicit `501`/empty/error states in dark & light themes across desktop & mobile viewports.
  - Verification: `mise run hubui:build && mise run hubui:test && mise run hubui:verify`

- [ ] 3.2 **T11 — Author hidden `lotan-supervisor-devops` skill + eval suite, update `lotan-supervisor`, render adapters, and run mandatory skill eval** (`mid-engineer`, depends on: T9)
  - Files: `.lotan/skills/lotan-supervisor-devops.md`, `.lotan/skills/lotan-supervisor-devops/evals/evals.json`, `.lotan/skills/lotan-supervisor-devops/evals/graders/check.py`, `.lotan/skills/lotan-supervisor-devops/evals/fixtures/`, `.lotan/skills/lotan-supervisor.md`, `.agents/skills/lotan-supervisor/SKILL.md`, `.agents/skills/lotan-supervisor-devops/SKILL.md`
  - Scope: Author hidden `lotan-supervisor-devops.md` (`disable-model-invocation: true`) enforcing read-only `capable`-tier diagnostic subagent triage, deduplicated bounded bead filing/draining, `needs-human` + `lotan supervisor escalation` recording, and zero auto-reverts/direct infra mutations. Update `lotan-supervisor.md`, render adapters, and run the full behavioral skill eval suite.
  - Verification: `mise run go:adapters:render && mise run go:adapters:check && mise run go:skills:lint && lotan skill eval prepare --affected origin/main && lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10 && lotan skill eval score --plan <dir> --json`

- [ ] 3.3 **T12 — Dogfood `[devops]` SLOs in `tehomio/lotan` CI, sync canonical OpenSpecs, add `IT-HUB-11`/`IT-SUP-08` & `IT-LIVE-04` v4, and seal manifests** (`mid-engineer`, depends on: T8, T9, T10, T11)
  - Files: `.agents/lifecycle.toml`, `.config/mise/conf.d/go.toml`, `.github/workflows/ci.yml`, `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/supervisor-server-actions/spec.md`, `openspec/specs/lotan/observability/spec.md`, `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/web/spec.md`, `openspec/specs/lotan/payload/spec.md`, `openspec/specs/lotan/dashboard/spec.md`, `openspec/specs/lotan/README.md`, `internal/itest/seam_hub_test.go`, `internal/itest/seam_supervisor_test.go`, `internal/itest/live/seam_postgres_live_test.go`, `internal/itaudit/manifests.go`
  - Scope: Declare `[devops]` SLOs in `.agents/lifecycle.toml`, add optional `${GO_TEST_FLAGS:-}` to `go:test:it` in `.config/mise/conf.d/go.toml`, replace the naive bash 60s timer in `.github/workflows/ci.yml` (`go-integration`) with `lotan devops record` + `lotan devops check` (fork-PR safe), sync all 7 capability spec deltas + `openspec/specs/lotan/README.md`, implement `IT-HUB-11` and `IT-SUP-08` (zero `time.Sleep`), extend `IT-LIVE-04` for Postgres migration v4, and seal `internal/itaudit/manifests.go` coverage refs to `it:IT-HUB-11` / `it:IT-SUP-08`.
  - Verification: `mise run go:generate && mise run go:test:race && mise run go:test:it && mise run go:it:audit && mise run go:lint && mise run repo:lint && mise run go:adapters:check && mise run go:skills:lint && mise run hubui:verify`

## Cross-Repo Companion Epic: `tehomio/tevel` (Filed in `tevel` at Publish Time)

Executed after the `lotan` / `lotan-server` release containing T1–T12 is tagged and published:

1. **`tevel-T1` — `lotan-server` Helm chart OTLP export & Alloy egress NetworkPolicy:** Bump `lotan-server` image tag/appVersion, add `hub.telemetry` (`otlpEndpoint: "http://alloy.prod.svc.cluster.local:4318"`, `otlpProtocol: "http/protobuf"`, `serviceName: "lotan-server"`) emitting `OTEL_EXPORTER_OTLP_*` env vars, and add `networkPolicy.alloy` egress peer (namespace `prod`, `alloy` pod labels, TCP `4318`).
2. **`tevel-T2` — `prod` namespace Alloy ingress NetworkPolicy:** Add `allow-lotan-server-to-alloy.yaml` in `infra/instances/prod/network-policies/` admitting `infra/lotan-server` → `prod/alloy` TCP `4318` (mirroring `allow-asherah-to-alloy.yaml` with single-element namespace+pod AND guards).
3. **`tevel-T3` — Enable `[flows.devops]` + `[devops]` + VSO ingest secret mounts in `lotan-server`:** Render `[flows.devops] enabled = true`, `[devops]`, and directory-mounted VSO secrets (no `subPath`) for `[devops.ingest."tehomio/<repo>"]` in `configmap-supervisor.yaml` & `vault-secrets.yaml`.
4. **`tevel-T4` — Authoritative Grafana SLO dashboard (`lotan-devops-slo`):** Add normalized `infra/layers/50-platform/terraform/grafana/dashboards/lotan/devops-slo.json` (`uid: "lotan-devops-slo"`, 5 rows, visualization-only, zero alert rules, consuming only `lotan/observability` metrics) and `resource "grafana_dashboard" "lotan_devops_slo"` (`overwrite = true`, no `ignore_changes`) in `dashboards-lotan.tf`; verify via Terraform plan/apply.
5. **`tevel-T5` — Enable `[devops]` SLOs in `tehomio/tevel`:** Add committable numeric-only `[devops]` SLOs to `tevel/.agents/lifecycle.toml`.
