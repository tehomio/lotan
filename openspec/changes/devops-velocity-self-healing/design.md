# Design: DevOps Velocity Monitoring, Statistical Regression Detection & Self-Healing (`devops-velocity-self-healing`)

## 1. Architectural Route Comparisons & Load-Bearing Assumptions

### Route comparisons
1. **Detection engine & history storage:**
   - **Route A (Chosen):** Pure-Go detection engine (`internal/devops`) + additive `hubstore` migration v10 (4 indexed tables, 90-day TTL) + OTel OTLP export of bounded-cardinality metrics. Keeps `lotan-server` a single distroless binary with zero external runtime deps, runs commit-ordered per-SHA/per-test analysis deterministically without exploding Mimir cardinality, and works identically offline in standalone CLI mode.
   - **Route B (Rejected):** Query Mimir via PromQL from `lotan-server`. Couples control-plane detection to external observability availability, fails standalone repos, and cannot index per-SHA/per-test timings without Mimir series explosion.
   - **Route C (Rejected):** External Python Apache Otava sidecar. Breaks distroless `lotan-server` and offline `lotan devops check`.
2. **Hub vs. standalone SQLite schema sharing:**
   - **Route A (Chosen):** Single `hubstore.DevOpsStore` interface and dialect-neutral migration v10 DDL with **no FK to `hub_repos`** (matching `hub_action_audit` in `internal/hubstore/migrations.go`), plus `hubstore.OpenDevOpsSQLite(ctx, path)` for standalone `~/.lotan/repos/<key>/devops.sqlite`. `sqlStore.DeleteRepo` cleans up `hub_devops_*` rows explicitly, and `PruneDevOps` enforces the TTL. Zero SQL or timestamp-layout drift across Postgres, hub SQLite, and local SQLite.
   - **Route B (Rejected):** Duplicate SQLite schema in `internal/devops`. Doubles migration/query maintenance.
3. **Reading committable `[devops]` SLOs on `lotan-server`:**
   - **Route A (Chosen):** Read raw `.agents/lifecycle.toml` directly from bare mirrors via `git -C <mirror> show origin/<default>:.agents/lifecycle.toml` (64 KiB cap, zero worktree checkout, zero git hooks, zero command execution) inside `Mirrors.WithContext`, decoded by pure-data `lifecycleconfig.ParseDevOpsFromTOML` and layered under trusted `--supervisor-config` `[repos."owner/repo".devops]` overrides.
   - **Route B (Rejected):** Store SLOs only in Helm `--supervisor-config`. Breaks repo-owned SLO versioning and offline PR gating (`lotan devops check`).

### Load-bearing assumptions
1. Single active `lotan-server` writer per `hubstore`; `Host` per-flow semaphore serializes `devops` ticks while concurrent `POST /devops/ingest` uses idempotent `ON CONFLICT DO UPDATE` upserts.
2. Untrusted-repo isolation remains absolute: committable `[devops]` contains strictly numeric SLOs and bounded names — zero shell commands, URLs, file paths, or secrets; `lotan-server` never executes repo code or `gh`.
3. `internal/telemetry.Install` accepts in-cluster HTTP OTLP (`OTEL_EXPORTER_OTLP_ENDPOINT=http://alloy.prod.svc.cluster.local:4318`) via container env because `planFileHeaders` (`internal/telemetry/otlpselect.go`) restricts the loopback-only cleartext rule to file-sourced headers.
4. GitHub Actions API quota safety: Layer 1 polling uses `If-None-Match` ETags (0 cost on `304`), fetches per-attempt `/jobs` only for newly discovered completed runs, caps requests at `max_api_calls_per_tick` (default `100`), and stops paging for the tick when `X-RateLimit-Remaining < 100`.
5. Zero `proto/lotan/hub/v1/hub.proto` changes: wakes travel over existing `SupervisorConnect` / `SupervisorWake`.
6. Mimir cardinality guard: `lotan.devops.*` OTel metrics never carry `head_sha`, `run_id`, `pr_number`, `bead_id`, or `test_name`; workflow and suite labels cap at 32 per repo with `"other"` overflow (`< 350` active series fleet-wide).

---

## 2. Pure-Go Detection Engine & Parsers (`internal/devops/`)

Zero new third-party dependencies.

### Canonical ingest contract (`report.go`)
- `ReportSchemaV1 = "lotan.devops.report/v1"`, `MaxIngestBytes = 4 << 20`, `MaxTestsPerReport = 5000`, `MaxJobsPerReport = 200`, `MaxNameBytes = 256`.
- `Report`: `Schema`, `Repo`, `RunID`, `Attempt` (`>= 1`), `Workflow`, `Suite`, `Branch`, `HeadSHA` (empty or 7..64 hex), `Event`, `Conclusion` (`success|failure|cancelled|timed_out|skipped|unknown`), `StartedAt`, `CompletedAt`, `DurationMS` (`>= 0`), `QueueMS` (`>= 0`), `CacheHit *bool`, `Source` (`junit|go-test-json|generic|github-actions`), `Tests []TestCase`, `Jobs []JobTiming`.
- `TestCase`: `Suite`, `Name`, `Package`, `Status` (`pass|fail|skip|flaky`), `DurationMS`, `RetryCount`.
- `JobTiming`: `JobID`, `Name`, `RunnerClass` (`ubuntu|macos|windows|self_hosted|other`), `Conclusion`, `QueueMS`, `RunMS`, `CacheHit *bool`, `SlowestStep`, `SlowestStepMS`.
- `ValidateReport(r Report) error`: rejects control chars, oversized strings/slices, unknown enums, and negative durations.

### Layer 2 parsers (`parse_junit.go`, `parse_gotest.go`, `parse_generic.go`)
- `ParseJUnit(r io.Reader) ([]TestCase, int64, error)`: `encoding/xml` supporting `<testsuites>` and `<testsuite>`, mapping `<failure>`/`<error>` → `fail`, `<skipped>` → `skip`, and `<flakyFailure>` or fail+pass duplicate testcase in the same report → `flaky` (`RetryCount++`).
- `ParseGoTestJSON(r io.Reader) ([]TestCase, int64, error)`: streaming `bufio.Scanner` (1 MiB line cap) over `go test -json` NDJSON (`Time`, `Action`, `Package`, `Test`, `Elapsed`); records leaf `pkg/Test` cases (plus package-level failure if no leaf tests), within-run fail→pass as `flaky`, and total wall-clock from earliest→latest `Time` (fallback: sum of package `Elapsed`).
- `ParseGenericJSON(r io.Reader) (Report, error)`: decodes native `lotan.devops.report/v1` and validates via `ValidateReport`.

### Deterministic Change-Point Detection (`cpd.go` — Otava/Hunter E-Divisive + Welch's t-test)
- Input: commit/completion-ordered `[]Sample{CommitSHA, RunID string; Timestamp time.Time; Value float64}`.
- `CPDOptions`: `WindowSize = 50` (`10..200`), `MinSegmentSize = 5` (`5..50`, requiring `>= 10` samples before any detection), `MaxPValue = 0.005` (`0.0001..0.05`), `MinRelativeDelta = 0.15` (`0.05..2.0`), `MinAbsoluteDelta` (`5000.0` ms for CI/workflow/job; `500.0` ms for per-test; `0.15` for cache hit ratio), `Direction` (`DirectionIncrease` | `DirectionDecrease`), `MaxDepth = 5`.
- **Stage 1 (Exact 1D E-Divisive split, zero RNG):** On slice `X[l:r]` (`len >= 2*MinSegmentSize`), evaluate energy distance for every $\tau \in [l+\text{MinSeg}, r-\text{MinSeg}]$:
  $$Q(\tau) = \frac{n_1 n_2}{n_1+n_2}\left(\frac{2}{n_1 n_2}\sum_{i\in A,j\in B}|x_i-x_j| - \frac{1}{n_1^2}\sum_{i,i'\in A}|x_i-x_{i'}| - \frac{1}{n_2^2}\sum_{j,j'\in B}|x_j-x_{j'}|\right)$$
  Select $\tau^* = \arg\max_\tau Q(\tau)$ (earliest $\tau$ breaks ties deterministically).
- **Stage 2 (Exact Welch's t-test confirmation):** Compute means $\mu_1,\mu_2$ and unbiased variances $s_1^2,s_2^2$. If $s_1^2 = s_2^2 = 0$, $p = 0$ iff delta thresholds hold (else $p = 1$). Otherwise $SE = \sqrt{s_1^2/n_1 + s_2^2/n_2}$, $t = (\mu_2-\mu_1)/SE$, Welch–Satterthwaite $\nu = \frac{(s_1^2/n_1 + s_2^2/n_2)^2}{(s_1^2/n_1)^2/(n_1-1) + (s_2^2/n_2)^2/(n_2-1)}$, two-tailed $p = I_{\nu/(\nu+t^2)}(\nu/2, 1/2)$ via pure-Go regularized incomplete beta (Lentz continued fraction, verified against reference Student-t quantiles).
- **Stage 3 (Guards, attribution & auto-recovery):** Accept iff $p \le \text{MaxPValue}$, directional relative shift $\ge \text{MinRelativeDelta}$, and $|\mu_2-\mu_1| \ge \text{MinAbsoluteDelta}$; recurse left/right up to `MaxDepth`. Emit `ChangePoint` with `FirstBadSHA`, `LastGoodSHA`, `FirstBadRunID`, `BeforeMean`, `AfterMean`, `BeforeP50`, `AfterP50`, `DeltaPct`, `PValue`, and deterministic `Fingerprint = hex(sha256(repo|kind|subject|first_bad_sha))[:16]`. Auto-resolve an open regression when a newer downward shift returns within `10%` of `before_value` OR the trailing `MinSegmentSize` samples are all within SLO and below `before_value * (1 + MinRelativeDelta)`.

### Rolling SLO & Flake/Waste Scorers (`slo.go`, `flake.go`)
- **Queue vs. execution split:** Compute `run_ms = max(0, duration_ms - queue_ms)` separately from `queue_ms` so runner congestion triggers `ci_queue` (runner/infra escalation) rather than false `ci_latency` code-regression wakes.
- **Rolling SLO evaluation (`slo.go`):** Evaluates 7-day rolling window (min 5 samples for p90, min 10 observations for cache hit rate) across `ci_wall`, `ci_queue`, `test_suite`, `cache_hit`, `flake_waste`, `factory_ci_wait`, and `factory_build_wall`, outputting `ComplianceRatio` and `ErrorBudgetRemaining = clamp01(1 - (1 - compliance)/(1 - targetCompliance))`.
- **Flake & minute-waste scorer (`flake.go`):** Layer 1 identifies `attempt > 1` and same-`(workflow, head_sha)` failure+success flips (`RerunRate`, `RerunWastedMinutes`). Layer 2 identifies per-`(suite, test_name)` same-SHA pass+fail, `status == "flaky"`, or `retry_count > 0`, ranking offenders descending by `WastedMinutes`.

---

## 3. `hubstore` Migration v10 & Shared Local SQLite (`internal/hubstore/`)

Append `version: 10` to `migrations` (`internal/hubstore/migrations.go`, after main's v9 release pipeline tables; renumbered from v4/v5 when main took v5..v9) using shared `statements` only (identical on SQLite & Postgres; fixed-width RFC3339 UTC `TEXT` timestamps):

```sql
CREATE TABLE hub_devops_runs (
  hub_repo_id   TEXT NOT NULL,
  run_id        TEXT NOT NULL,
  attempt       INTEGER NOT NULL DEFAULT 1,
  workflow      TEXT NOT NULL,
  branch        TEXT NOT NULL DEFAULT '',
  head_sha      TEXT NOT NULL DEFAULT '',
  event         TEXT NOT NULL DEFAULT '',
  conclusion    TEXT NOT NULL DEFAULT '',
  source        TEXT NOT NULL DEFAULT 'github-actions',
  started_at    TEXT NOT NULL,
  completed_at  TEXT NOT NULL,
  duration_ms   INTEGER NOT NULL DEFAULT 0,
  queue_ms      INTEGER NOT NULL DEFAULT 0,
  cache_hit     INTEGER,
  html_url      TEXT NOT NULL DEFAULT '',
  ingested_at   TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, run_id, attempt)
);
CREATE INDEX idx_hub_devops_runs_repo_wf_time ON hub_devops_runs (hub_repo_id, workflow, completed_at DESC);
CREATE INDEX idx_hub_devops_runs_repo_sha ON hub_devops_runs (hub_repo_id, head_sha);
CREATE INDEX idx_hub_devops_runs_completed ON hub_devops_runs (completed_at);

CREATE TABLE hub_devops_jobs (
  hub_repo_id     TEXT NOT NULL,
  run_id          TEXT NOT NULL,
  attempt         INTEGER NOT NULL DEFAULT 1,
  job_id          TEXT NOT NULL,
  job_name        TEXT NOT NULL,
  runner_class    TEXT NOT NULL DEFAULT '',
  conclusion      TEXT NOT NULL DEFAULT '',
  started_at      TEXT NOT NULL,
  completed_at    TEXT NOT NULL,
  queue_ms        INTEGER NOT NULL DEFAULT 0,
  run_ms          INTEGER NOT NULL DEFAULT 0,
  cache_hit       INTEGER,
  slowest_step    TEXT NOT NULL DEFAULT '',
  slowest_step_ms INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hub_repo_id, run_id, attempt, job_id)
);
CREATE INDEX idx_hub_devops_jobs_repo_name_time ON hub_devops_jobs (hub_repo_id, job_name, completed_at DESC);
CREATE INDEX idx_hub_devops_jobs_completed ON hub_devops_jobs (completed_at);

CREATE TABLE hub_devops_tests (
  hub_repo_id   TEXT NOT NULL,
  run_id        TEXT NOT NULL,
  attempt       INTEGER NOT NULL DEFAULT 1,
  suite         TEXT NOT NULL,
  test_name     TEXT NOT NULL,
  package_name  TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('pass','fail','skip','flaky')),
  duration_ms   INTEGER NOT NULL DEFAULT 0,
  retry_count   INTEGER NOT NULL DEFAULT 0,
  head_sha      TEXT NOT NULL DEFAULT '',
  recorded_at   TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, run_id, attempt, suite, test_name)
);
CREATE INDEX idx_hub_devops_tests_repo_suite_time ON hub_devops_tests (hub_repo_id, suite, recorded_at DESC);
CREATE INDEX idx_hub_devops_tests_repo_name_time ON hub_devops_tests (hub_repo_id, test_name, recorded_at DESC);
CREATE INDEX idx_hub_devops_tests_recorded ON hub_devops_tests (recorded_at);

CREATE TABLE hub_devops_regressions (
  regression_id    TEXT PRIMARY KEY,
  hub_repo_id      TEXT NOT NULL,
  fingerprint      TEXT NOT NULL,
  kind             TEXT NOT NULL,
  subject          TEXT NOT NULL,
  status           TEXT NOT NULL CHECK (status IN ('open','resolved','suppressed')),
  severity         TEXT NOT NULL CHECK (severity IN ('warn','critical')),
  first_bad_sha    TEXT NOT NULL DEFAULT '',
  last_good_sha    TEXT NOT NULL DEFAULT '',
  first_bad_run_id TEXT NOT NULL DEFAULT '',
  before_value     REAL NOT NULL DEFAULT 0,
  after_value      REAL NOT NULL DEFAULT 0,
  delta_pct        REAL NOT NULL DEFAULT 0,
  p_value          REAL NOT NULL DEFAULT 1,
  wasted_minutes   REAL NOT NULL DEFAULT 0,
  bead_id          TEXT NOT NULL DEFAULT '',
  detected_at      TEXT NOT NULL,
  last_seen_at     TEXT NOT NULL,
  resolved_at      TEXT,
  detail_json      TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
);
CREATE INDEX idx_hub_devops_regressions_repo_status ON hub_devops_regressions (hub_repo_id, status, detected_at DESC);
```

- Embed `DevOpsStore` in `hubstore.Store` (inherited by `hubserver.NotifyStore`): `UpsertDevOpsRun`, `ListDevOpsRuns`, `UpsertDevOpsJobs`, `ListDevOpsJobs`, `UpsertDevOpsTests`, `ListDevOpsTests`, `UpsertDevOpsRegression`, `ListDevOpsRegressions`, `ResolveDevOpsRegression`, `PruneDevOps(ctx, olderThan) (DevOpsPruneStats, error)`, `Close()`.
- Export `hubstore.OpenDevOpsSQLite(ctx, path string) (DevOpsStore, error)` sharing the exact migration v10 DDL for local standalone `~/.lotan/repos/<key>/devops.sqlite`.
- Extend `sqlStore.DeleteRepo` to delete matching `hub_devops_*` rows, and add all 4 tables to `postgresBackend` cleanup in `store_test.go`.

---

## 4. Configuration & Trust Boundaries

### Committable numeric-only `[devops]` in `lifecycle.toml` (`internal/lifecycleconfig/devops.go`)
Layered `Core -> Global -> Repo -> HomeLocal`, zero commands/URLs/paths/secrets:
- `enabled` (default `false`), `default_branch` (`""`), `ci_wall_p50_seconds` (`0` or `1..14400`), `ci_wall_p90_seconds` (`0` or `1..14400`, `>= p50` when both set), `ci_queue_p90_seconds` (`0` or `1..3600`), `min_cache_hit_ratio` (`0` or `0.05..1.0`), `max_flake_rate` (`0` or `0.001..0.5`), `max_flake_waste_minutes_per_week` (`0` or `1..10000`), `max_ci_merge_wait_p90_seconds` (`0` or `1..86400`), `max_build_wall_p90_seconds` (`0` or `1..86400`), `min_slo_compliance_ratio` (`0.5..1.0`, default `0.95`).
- `workflows.<name>` (max 32 keys matching `^[A-Za-z0-9._:/ -]{1,128}$`): `wall_p50_seconds`, `wall_p90_seconds`, `queue_p90_seconds`, `min_cache_hit_ratio`, `max_flake_rate`.
- `suites.<name>` (max 32 keys): `max_duration_seconds`, `p90_seconds`, `max_test_seconds`, `max_flake_rate`.
- Expose `ResolveDevOpsLayered` and `ParseDevOpsFromTOML` (for bare-mirror server reads). Update `.lotan/schemas/lifecycle.schema.yaml`, `.lotan/adapters/lifecycle.toml`, and `internal/cli/lifecycle_report.go`.

### Local-only `[supervisor.devops]` & `--supervisor-config`
- **Local-only `[supervisor.devops]`** (`internal/config/supervisor_devops.go`, refused in `.agents/lotan.toml`): `enabled` (`false`), `poll_interval_minutes` (`5..1440`, default `30`), `retention_days` (`7..365`, default `90`), `max_open_beads_per_repo` (`1..20`, default `3`), `cooldown_hours` (`1..168`, default `24`), `drain_mode` (`auto|ask|bead-only`, default `auto`), `max_drain_priority` (`0..4`), `parent_epic`, CPD sensitivity bounds (`cpd_min_samples`, `cpd_window_size`, `cpd_max_p_value`, `cpd_min_relative_delta`, `cpd_min_absolute_ms`), `ingest_url`, `ingest_token_file` XOR `ingest_token_env`. Registered as the 9th built-in supervisor plugin (`devops`, verb `devops`, schema `lotan.supervisor.devops/v1`).
- **Server `--supervisor-config`** (`internal/hubcmd/supervisor_config.go`): adds `"devops"` to `[flows.<name>]` (default `false`), `[devops]` (`poll_interval`, `github_poll` default `true`, `retention_days`, `max_open_beads_per_repo`, `cooldown`, `drain_mode`, `max_drain_priority`, `parent_epic`, `max_api_calls_per_tick` `10..500` default `100`, CPD bounds), `[devops.ingest."owner/repo"]` (`enabled`, symlink-friendly `secret_file` XOR `secret_env`), and optional `[repos."owner/repo".devops]` overrides. Startup fails closed (exit `2`) on unknown keys, XOR violations, invalid bounds, or `[flows.devops] enabled = true` with `github_poll = true` and no server forge.

---

## 5. Layer 1 Polling, Deterministic Flow & Server Adapters

### Layer 1 GitHub Actions polling (`internal/hubforge/actions.go`, `internal/forge/actions.go`)
- `hubforge.Client`: `ListWorkflowRuns` (`GET /repos/{owner}/{repo}/actions/runs?status=completed&per_page=100` with `If-None-Match` ETag + `X-RateLimit-Remaining < 100` stop) and `ListRunJobs` (`GET /repos/{owner}/{repo}/actions/runs/{run_id}/attempts/{attempt}/jobs?per_page=100`, max 2 pages). Computes `queue_ms = max(0, run_started_at - created_at)`, `duration_ms = max(0, updated_at - run_started_at)`, `slowest_step`, closed-set `runner_class`, and non-fabricated `cache_hit *bool`.
- `internal/forge/actions.go`: standalone `gh api` equivalents returning identical structs.

### Deterministic `DevOpsFlow` (`internal/supervisorflows/devops.go`) & Server Adapter (`internal/hubsupervisor/devops_adapter.go`)
- `DevOpsFlowName = "devops"`.
- **Self-deduping wake kinds (NOT in `LevelKinds()`):** `ci-latency-regression`, `test-latency-regression`, `slo-budget-breach` (chronic breach: `>= 2` consecutive windows or `error_budget_remaining <= 0`), `flaky-test-waste`, `cache-hit-collapse`, `factory-velocity-regression`.
- **Level wake kind (in `LevelKinds()`):** `devops-source-unavailable`.
- **Per-tick execution:**
  1. Daily TTL prune (`PruneDevOps`, gated in `hub_flow_state` `state_key = "prune"`).
  2. Layer 1 ETag/watermark poll (jobs fetched only for newly discovered runs, bounded by `max_api_calls_per_tick`), Layer 2 read (`hub_devops_tests`), Layer 3 compute (`hub_leases`/`hub_drains` on hub; archived `summary.json` locally).
  3. Run `internal/devops` CPD + SLO + flake scorers; upsert/auto-resolve `hub_devops_regressions`.
  4. Record bounded-cardinality `lotan.devops.*` OTel metrics + emit SSE `ChangeDevOps`.
  5. Gate wakes: enforce `open_devops_beads < max_open_beads_per_repo` (counting open `devops-velocity` beads via `doltbeads.Unfinished` / local `bd`), per-fingerprint cooldown, and `never_unattended` → `needs_human: true`. Emit bounded `WakeException` (`lotan.supervisor.wake/v1`) only on confirmed exceptions; steady state emits zero wakes and spends zero LLM tokens.
- **Server adapter (`internal/hubsupervisor/devops_adapter.go`):** `HubDevOpsStateStore` (`hub_flow_state`, `flow_name = "devops"`), `DoltDevOpsBeads`, `MirrorDevOpsSLOResolver` (`git show origin/<default>:.agents/lifecycle.toml` via `Mirrors.WithContext`), `HubFactoryVelocitySource`, `DevOpsIngestRegistry` (constant-time symlink-friendly per-repo secret check), and `Host.IngestDevOpsReport` (persists report, runs incremental check + metrics + SSE, routes confirmed wakes through `Host.route`).

---

## 6. Hub HTTP API, Auth, Telemetry, CLI & Hub Web UI

### Hub HTTP routes & scoped auth (`internal/hubserver/`)
- `POST /api/v1/repos/{repoId}/devops/ingest`: accepts `RoleAdmin`, repo-scoped `RoleSupervisor`, OR constant-time per-repo ingest Bearer token strictly scoped to that route and `repoId` (after `RoleWorker` → `403`, resolving `{repoId}` via `Store.GetRepo` → case-insensitive `repo.RepoName` and returning `401` on `ErrNotFound` or mismatch with no existence oracle; `401` everywhere else). 4 MiB body cap (`413`), schema validation (`400`), audited as `devops.ingest` in `hub_action_audit`, returns `200 {hubRepoId, runId, attempt, jobsStored, testsStored, regressionsDetected, wakes}` (`503` if unconfigured).
- `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`: `RoleAdmin` or repo-scoped `RoleSupervisor` only (`401` for ingest token; `501` `unsupported` when DevOps store is unwired; `200` with `hasData: false` when empty).
- SSE: add `ChangeDevOps ChangeKind = "devops"` on `/api/v1/events`.

### `lotan-server` OTLP & bounded-cardinality metrics (`internal/telemetry/`, `internal/hubcmd/`)
- Add `ComponentServer = "server"` and `Options.Component` in `internal/telemetry`; wire never-fatal `telemetry.Install` in `hubcmd.go` (`service.name="lotan-server"`, `lotan.component="server"`, `defer Shutdown(5s)`).
- Emit 18 closed-set, bounded-cardinality instruments (`lotan.devops.ci.run.duration` (`s`), `lotan.devops.ci.queue.duration` (`s`), `lotan.devops.ci.runs` (`{run}`), `lotan.devops.ci.reruns` (`{run}`), `lotan.devops.ci.cache_hit_ratio` (`1`), `lotan.devops.test.suite.duration` (`s`), `lotan.devops.test.flake_rate` (`1`), `lotan.devops.flake.waste` (`min`), `lotan.devops.slo.compliance_ratio` (`1`), `lotan.devops.slo.error_budget_remaining` (`1`), `lotan.devops.slo.target` (`s`), `lotan.devops.regressions.open` (`{regression}`), `lotan.devops.regressions.detected` (`{regression}`), `lotan.devops.self_heal.wakes` (`{wake}`), `lotan.devops.self_heal.open_beads` (`{bead}`), `lotan.devops.factory.ci_merge_wait_p90` (`s`), `lotan.devops.factory.build_wall_p90` (`s`), `lotan.devops.factory.retry_waste_ratio` (`1`)). Unit-bearing names avoid redundant `_seconds`/`_minutes` suffixes so Prometheus/Mimir receives exact `lotan_devops_slo_target_seconds` and `lotan_devops_flake_waste_minutes` (verified in `devops_test.go`). Workflow/suite labels cap at 32 per repo (`"other"` overflow); SHA/run/PR/bead/test names are forbidden on metrics.

### CLI (`internal/cli/`)
- `lotan devops record --format junit|go-test-json|generic --suite <name> [--workflow W] [--run-id ID] [--attempt N] [--branch B] [--sha SHA] [--input <path|->] [--output <path>] [--store] [--push] [--ingest-url URL] [--token-env VAR | --token-file PATH] [--json]`
- `lotan devops check [--input <report.json>] [--suite <name>] [--window 7d] [--hub-repo R] [--local] [--fail-on-regression] [--json]` (exit `0` pass/disabled, `1` SLO breach/regression, `2` usage/config/parse error)
- `lotan devops status|report [--window 7d|14d] [--hub-repo R] [--local] [--refresh] [--json]`
- `lotan supervisor devops [--json]` (`lotan.supervisor.devops/v1`) and `devops` in `lotan supervisor plugins --json`.

### Hub Web UI (`internal/hubui/web/`, owner: `ux-designer`)
- Read-only `Velocity` tab (`["velocity", "Velocity"]`) on `RepoPage` (`/repos/:client/velocity`) subscribing to SSE `devops` (`devopsVersion`).
- Shows window selector (`7d|14d|30d`), Refresh, explicit standalone/`501`, empty (`hasData: false`), and `LoadError`+Retry states, KPI strip (SLO compliance, error budget, CI run vs queue p90, cache hit %, flake waste, factory velocity), accessible SVG trend chart with SLO line, change-point markers, and tabular toggle, plus Confirmed Regressions and Top Flakes tables. Verified with `vitest` + Playwright/axe-core WCAG 2.2 AA (`mise run hubui:verify`).

---

## 7. Supervisor Skill, Dogfooding & Grafana SLO Dashboard (`tevel`)

### Hidden supervisor plugin skill (`.lotan/skills/lotan-supervisor-devops.md`)
- Rendered with `disable-model-invocation: true` (0 passive bytes); loaded only when `devops` is `active: true` or wake `flow: "devops"`.
- Treats `<untrusted-flow-data>` strictly as data. Delegates every confirmed regression/SLO/flake wake to an isolated **read-only `capable`-tier diagnostic subagent** (inspecting `git diff <last_good_sha>..<first_bad_sha>`, workflow YAML/cache keys, test output, and existing open `devops-velocity` beads) before any bead write.
- Files/drains deduplicated `devops-velocity` beads through `lotan supervisor bead create --hub-repo R ...` within `open_devops_beads < max_open_beads`, obeying `drain_mode`/`max_drain_priority`/`parent_epic`. Enforces `needs-human` + `lotan supervisor escalation record|update` (never `--drain`) for `needs_human: true`, runner/infra/billing issues, or `never_unattended` surfaces. Never auto-reverts commits or mutates infra directly.
- Ships with `.lotan/skills/lotan-supervisor-devops/evals/` (`evals.json`, `fixtures/`, `graders/check.py`) passing mandatory `lotan skill eval`.

### Dogfooding in `tehomio/lotan`
- Enable `[devops]` in `.agents/lifecycle.toml` (`ci_wall_p50_seconds = 240`, `ci_wall_p90_seconds = 480`, `ci_queue_p90_seconds = 60`, `min_cache_hit_ratio = 0.80`, `max_flake_rate = 0.02`, `max_flake_waste_minutes_per_week = 30`, `[devops.suites.tier1-integration] max_duration_seconds = 60, p90_seconds = 45, max_test_seconds = 30`).
- Support optional `${GO_TEST_FLAGS:-}` in `.config/mise/conf.d/go.toml`'s `go:test:it` task so local invocations stay unchanged while `.github/workflows/ci.yml` (`go-integration`) builds `$RUNNER_TEMP/lotan` in the compile step, runs `GO_TEST_FLAGS="-json" mise run -q --skip-deps go:test:it` capturing `$RUNNER_TEMP/itest.jsonl` (preserving failing `go test` exit status), feeds it into `$RUNNER_TEMP/lotan devops record` (optional `--push` only when ingest URL & token are present, fork-PR safe), and enforces the 60s Tier-1 ceiling via `$RUNNER_TEMP/lotan devops check`.

### Grafana SLO Dashboard (`lotan/dashboard`) & Companion `tevel` Plan
- Canonical dashboard **`Lotan DevOps & Velocity SLOs`** (`uid: lotan-devops-slo`, folder `Lotan`, authoritative `grafana_dashboard.lotan_devops_slo` in `tevel`'s `infra/layers/50-platform/terraform/grafana/dashboards-lotan.tf`, `overwrite = true`, no `ignore_changes`, datasource `grafanacloud-prom`, template vars `$repo` & `$workflow`, **visualization-only with zero Grafana alert rules**).
- 5 rows: **SLO Compliance & Error Budgets** (`lotan_devops_slo_compliance_ratio`, `lotan_devops_slo_error_budget_remaining`), **CI Pipeline & Queue Latency** (`lotan_devops_ci_run_duration_seconds_bucket` p50/p90, separate `lotan_devops_ci_queue_duration_seconds_bucket` p90, `lotan_devops_ci_cache_hit_ratio`, `lotan_devops_ci_runs_total`), **Test Suite & Flake Waste** (`lotan_devops_test_suite_duration_seconds_bucket` p90, `lotan_devops_test_flake_rate`, `lotan_devops_ci_reruns_total`, `lotan_devops_flake_waste_minutes`), **Change-Point Regressions & Self-Healing** (`lotan_devops_regressions_open`, `lotan_devops_regressions_detected_total`, `lotan_devops_self_heal_wakes_total`, `lotan_devops_self_heal_open_beads`), and **Factory Delivery Velocity** (`lotan_devops_factory_ci_merge_wait_p90_seconds`, `lotan_devops_factory_build_wall_p90_seconds`, `lotan_devops_factory_retry_waste_ratio`), each overlaid with `lotan_devops_slo_target_seconds`.
- Companion `tevel` epic (filed in `tevel` at publish time): `tevel-T1` `lotan-server` Helm chart OTLP env + Alloy egress NetworkPolicy (`prod/alloy:4318`), `tevel-T2` `prod` Alloy ingress NetworkPolicy (`infra/lotan-server -> alloy:4318`), `tevel-T3` `[flows.devops]` + `[devops]` + VSO ingest secret mounts in `configmap-supervisor.yaml` & `vault-secrets.yaml`, `tevel-T4` `dashboards/lotan/devops-slo.json` + `dashboards-lotan.tf`, `tevel-T5` `tevel/.agents/lifecycle.toml` `[devops]` SLOs.

---

## 8. Testing Strategy & IT Impact

Per `docs/testing.md`, unit tests (`mise run go:test:race`) remain the default boundary for E-Divisive + Welch's t-test math (verified against reference Student-t quantiles and synthetic step/jitter/recovery datasets), JUnit/`go test -json`/generic parsers, SLO/flake scorers, `hubstore` migration v10 + TTL pruning, `lifecycleconfig` layering, `--supervisor-config` exit-`2` refusals, `hubforge` ETag/rate-limit paging, `hubserver` token isolation, `telemetry` cardinality caps, and `test/velocity.test.tsx` vitest specs. Manifests in `internal/itaudit/manifests.go` register `Plugins["devops"]`, `Commands["devops"]`, and the 4 `Routes` (`/api/v1/repos/{repoId}/devops/{ingest,summary,series,regressions}`).

## IT Impact

- **Action:** `add` **2** Tier-1 journeys (34 current → 36 post-`lotan-3f9v` → 40 post-`lotan-64ns` → **42** total, within the 25–45 target / 50 warn / 60 fail budget), `update` **1** Tier-2 journey, `retire` **0**. Zero `time.Sleep` anywhere under `internal/itest/`.
- **`IT-HUB-14`** (`internal/itest/seam_hub_test.go`, `Boundary: "hub"`, `SpecRefs: [openspec/specs/lotan/supervisor-server-actions/spec.md#Server-hosted deterministic DevOps flow and migration v10 time-series store, openspec/specs/lotan/supervisor-server-actions/spec.md#Scoped DevOps telemetry ingestion and read-only query API, openspec/specs/lotan/observability/spec.md#Server-side OTLP telemetry and bounded-cardinality DevOps velocity metrics]`): compiled `lotan-server` with `[flows.devops] enabled = true`, symlink-swapped `[devops.ingest."owner/repo"]` `secret_file`, loopback fake GitHub Actions API (ETag + runs/jobs with injected latency regression and queue spike), loopback OTLP/HTTP collector, and loopback Dolt — verifying fail-closed exit `2` without forge, ingest token isolation (`200`/`401`/`403` + `devops.ingest` audit), `GET /devops/{summary,series,regressions}` (`501` unwired; `200` with queue vs. run split, CPD attribution, and survival across restart), `SupervisorConnect` `ci-latency-regression` wake within open-bead cap/cooldown, and OTLP collector receipt of `lotan.devops.*` metrics with `service.name="lotan-server"`, `lotan.component="server"`, and zero high-cardinality labels.
- **`IT-SUP-08`** (`internal/itest/seam_supervisor_test.go`, `Boundary: "supervisor"`, `SpecRefs: [openspec/specs/lotan/cli/spec.md#DevOps velocity record, check, status, and report subcommands, openspec/specs/lotan/configuration/spec.md#Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy]`): compiled `lotan` CLI + standalone supervisor verifying `lotan supervisor plugins --json` & `lotan supervisor devops --json` (local-only refusal in `.agents/lotan.toml`), `lotan devops record` (`go-test-json` & `junit`) persisting to local `~/.lotan/repos/<key>/devops.sqlite`, `lotan devops check` passing under SLO and failing exit `1` on breach/regression, `lotan devops status|report --local --json`, and standalone `DevOpsFlow` via `gh` shim respecting `never_unattended`.
- **`IT-LIVE-04` (update)** (`internal/itest/live/seam_postgres_live_test.go`): verify `hubstore` migration v10 (`hub_devops_{runs,jobs,tests,regressions}`) upsert, list, `DeleteRepo` cascade cleanup, and `PruneDevOps` on real Postgres.
- **External-repo dashboard waiver note:** Once `lotan-64ns`'s `[spec_tests]` is active, `openspec/specs/lotan/dashboard/spec.md` requirements for `lotan-devops-slo` carry explicit external-repo waivers in `.agents/spec-waivers.toml` (implemented and Terraform-verified in `tehomio/tevel`).
