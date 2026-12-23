# Tasks: Benchmark Scoring Validity, Runner Isolation & Golden Dataset Hardening (`bench-scoring-and-runner-hardening`)

9 dependency-ordered, strictly file-disjoint packages across 4 waves (2 `junior-engineer`, 5 `mid-engineer`, 1 `senior-engineer`, 1 `ux-designer`). Owners follow lifecycle `package_owners` (`ux-designer` for `internal/hubui/`; lowest capable engineer tier otherwise). Every package compiles and passes its test and lint gates with only its `depends_on` merged. Automated Build remains 100% offline with zero live LLM spend; live task piloting and golden snapshot regeneration are manual post-Build operator steps.

## Wave 1 — Shared Contracts, Pricing & Global Cache-Hit Fix (Parallel)

- [ ] 1.1 **`pkg-pricing-and-cache-ratio` — Update embedded `prices.toml` 5.x rates and fix `CacheHitRatio` denominator globally** (`junior-engineer`, depends on: none)
  - Files: `internal/pricing/prices.toml`, `internal/pricing/price_test.go`, `internal/evalcore/transcript.go`, `internal/evalcore/evalcore_test.go`, `internal/skilleval/score.go`, `internal/skilleval/eval_test.go`, `internal/personaeval/score.go`, `internal/personaeval/eval_test.go`, `internal/contexteval/score.go`, `internal/contexteval/eval_test.go`
  - Scope: Bump `internal/pricing/prices.toml` to `version = "2026-12-22.1"` and add flat Anthropic rates for `anthropic/claude-opus-5-6` (`4.0/20.0/0.20/5.0`), `anthropic/claude-sonnet-5-6` (`2.0/10.0/0.10/2.50`), and `anthropic/claude-fable-5-2` (`8.0/40.0/0.20/10.0`), deliberately omitting tiered `claude-haiku-5-5`. Fix `CacheHitRatio` formula to `CacheRead / (Input + CacheRead + CacheWrite)` in `internal/evalcore/transcript.go:106` and in the aggregate recomputations in `internal/skilleval/score.go:319`, `internal/personaeval/score.go:384`, and `internal/contexteval/score.go:274`. Update `internal/skilleval/eval_test.go:440` (`4000.0/6770.0`) and add behavioral unit tests for the new rates and cache-write denominator.
  - Verification: `mise run go:test:race -- ./internal/pricing/... ./internal/evalcore/... ./internal/skilleval/... ./internal/personaeval/... ./internal/contexteval/... && mise run go:lint`

- [ ] 1.2 **`pkg-proto-bench-additive` — Add backward-compatible additive benchmark fields to `hub.proto`** (`junior-engineer`, depends on: none)
  - Files: `proto/lotan/hub/v1/hub.proto`
  - Scope: Add strictly additive proto3 fields (zero 64-bit integers, zero `hubversion.Min()` bump) per `design.md` §5.3: `BenchSnapshotSummary.harness_version = 13`; `BenchRunSummary.harness_version = 15`; `BenchArmSummary.{median_tokens=16, median_usd=17, median_known=18, cost_per_pass_usd=19, cost_per_pass_known=20, efficiency_pass_rate=21, efficiency_known=22}`; `BenchTaskArmMetric.{median_tokens=8, median_usd=9, median_known=10}`; `BenchCompareRequest.allow_version_mismatch = 3`; `BenchCompareResult.{base_dataset_version=15, head_dataset_version=16, warning=17}`; `BenchArmDelta.{median_tokens_delta=11, median_usd_delta=12, median_known=13}`. Verify generated `hubpb` compiles via `mise run go:generate` (never commit `*.pb.go`).
  - Verification: `mise run go:generate && mise run repo:lint && mise run go:test -- ./internal/hubclient/... ./internal/hubserver/... && mise run go:lint`

## Wave 2 — Evalcore Isolation/Sandbox & Bench Scoring/Store Engine (Parallel)

- [ ] 2.1 **`pkg-evalcore-sandbox-and-isolation` — OS-level `bwrap`/`sandbox-exec` trial sandbox, `git archive` checkout, and `mise` shim preflight** (`senior-engineer`, depends on: `pkg-pricing-and-cache-ratio`)
  - Files: `internal/evalcore/runner.go`, `internal/evalcore/runner_pi.go`, `internal/evalcore/graders.go`, `internal/evalcore/shims.go`, `internal/evalcore/archive.go`, `internal/evalcore/sandbox.go`, `internal/evalcore/sandbox_linux.go`, `internal/evalcore/sandbox_darwin.go`, `internal/evalcore/sandbox_other.go`, `internal/evalcore/evalcore_test.go`, `internal/evalcore/sandbox_test.go`, `internal/evalcore/shims_test.go`, `internal/evalcore/worktree_test.go`, `internal/evalcore/pi_auth_test.go`, `internal/skilleval/eval_test.go`, `internal/personaeval/eval_test.go`, `internal/contexteval/eval_test.go`, `internal/cli/bench_cmd_test.go`, `internal/cli/skill_cmd_test.go`, `internal/cli/persona_cmd_test.go`, `internal/cli/context_cmd_test.go`
  - Scope:
    1. Replace `git worktree add`/`removeWorktree` in `PiRunner` with `materializeArchive` (`archive.go`): `git archive <ref>` -> stdlib `archive/tar` local-only extract -> `stripPath` -> overlays/fixtures -> standalone `git init` + single commit `HEAD` (preserving `git diff HEAD` without leaking `.git/objects` or `origin/main`).
    2. Implement `ResolveTool` (`shims.go`) to resolve `mise` shims once at startup (caching per tool name, resolving script interpreters like `node`), build a shim-free resolved `PATH`, and implement `VersionedHarnessRunner` (`HarnessVersion()`) + `PreflightRunner` (`Preflight(ctx, graderTools)`) capturing `pi --version`, probing the OS sandbox, and validating all grader tools before spending.
    3. Implement fail-closed OS sandboxing (`sandbox*.go`) on Linux (`bwrap` allowlist mount matrix including `filepath.EvalSymlinks` bind for `/etc/resolv.conf` & `/etc/hosts` on `systemd-resolved` hosts) and macOS (`sandbox-exec` Seatbelt profile) for ALL `PiRunner` trials (`micro` and `repo-worktree`) and code graders (graders with `--unshare-net` / `(deny network*)`), copying `AppendSystemPromptFile` into `<scratch>/prompt/system.md`, enabling scratch `GOCACHE` + RO `GOMODCACHE` for all trials, blocking real `$HOME` and `TrialSpec.BlockedReadPaths` + `Worktree.RepoRoot`, with `PiRunner.UnsafeNoSandbox bool` opt-out.
    4. Update existing fake-`pi` unit tests across `evalcore` (including `internal/evalcore/evalcore_test.go` `&PiRunner{}` setups and scratch-copied `system.md` / shim-stripped `PATH` assertions), `skilleval`, `personaeval`, `contexteval`, and `cli` to set `UnsafeNoSandbox: true` while adding dedicated unit tests for `bwrap`/Seatbelt argv/profile construction (including symlinked `/etc/resolv.conf`), fail-closed missing-sandbox refusal, `git archive` isolation, and `mise` shim resolution.
  - Verification: `mise run go:test:race -- ./internal/evalcore/... ./internal/skilleval/... ./internal/personaeval/... ./internal/contexteval/... ./internal/cli/... && mise run go:lint`

- [ ] 2.2 **`pkg-bench-scoring-and-store` — `DecideBench` policy, per-task medians, `PillarPass` split, `CostUSD` fallback, additive `bench.sqlite` & snapshot** (`mid-engineer`, depends on: `pkg-pricing-and-cache-ratio`)
  - Files: `internal/bench/manifest.go`, `internal/bench/manifest_test.go`, `internal/bench/init.go`, `internal/bench/grade.go`, `internal/bench/grade_test.go`, `internal/bench/store.go`, `internal/bench/store_test.go`, `internal/bench/store_internal_test.go`, `internal/bench/snapshot.go`, `internal/bench/snapshot_test.go`, `internal/bench/report.go`, `internal/bench/fakerun_test.go`, `internal/bench/fake_test.go`, `internal/cli/bench_cmd.go`
  - Scope:
    1. `manifest.go` & `init.go` & `internal/cli/bench_cmd.go`: add optional `Manifest.DefaultJudgeModel` (`default_judge_model`) and `Guardrails.MaxSignTestP` (`max_sign_test_p`, default `0.10`, validated in `(0, 1]`). Update `benchGuardrails` in `internal/cli/bench_cmd.go` with `MaxSignTestP` (`max_sign_test_p`) so `benchGuardrails(d.Manifest.Guardrails)` compiles cleanly in Wave 2. Update `internal/bench/init.go` starter scaffold to drop `tool_called = ["read"]` and include `max_sign_test_p = 0.10`.
    2. `grade.go`: add `CostFromUsage` fallback to Pi's `u.CostUSD` when unpriced in table; add `gradeTrialWithSkills(e, out, j, armHasSkills)` (keeping `gradeTrial` delegating with `true` until Wave 3); fix `cacheKnown` to include `CacheWriteTokens` and set `ArmSummary.CacheKnown`; compute per-task medians (`MedianTokens`, `MedianUSD`, `MedianKnown`), `CostPerPassUSD`/`CostPerPassKnown`, and `EfficiencyPassRate`/`EfficiencyKnown` in `Summarize`; update `MarkPareto` to use medians when `MedianKnown`; implement `DecideBench` 11-rule precedence (separate `CompareModeAblation` vs `CompareModeCandidate`, USD-first gating, `MaxSignTestP` significance gating with hard cost/cache/`pass^k` override).
    3. `store.go`: keep `StoreSchemaVersion = 1`; add idempotent additive `ALTER TABLE ADD COLUMN` on `Open` (`bench_runs.harness_version`, `bench_arm_summaries.{median_tokens,median_usd,median_known,cost_per_pass_usd,cost_per_pass_known,cache_known,efficiency_pass_rate,efficiency_known}`, `bench_trials.{error,efficiency_passed}`), explicit column-list `INSERT`s in `SaveRun`, extend `Run.validate()` finiteness checks to the new float fields, and add `PRAGMA table_info` projection in `OpenReadOnly` so legacy v1 DBs remain readable without migration.
    4. `snapshot.go` & `report.go`: raise `MaxSnapshotBytes` to `64 << 10`; add optional `omitempty` fields on `Snapshot`, `SnapshotArm`, `SnapshotTaskArm`, and `ArmDelta` (keeping `baseline-2026-12.json` 100% readable by `ReadSnapshot`); add `RunReport.HarnessVersion` (`harness_version`); add `CompareOptions` / `CompareWithOptions` refusing `DatasetVersion` mismatch unless `AllowVersionMismatch` (with `Warning`), fixing `HeadCacheKnown` via `SnapshotArm.CacheKnown` (so true `0.0` stays gated), and displaying median USD, cost-per-pass, and `harness_version` in table/Markdown reports.
  - Verification: `mise run go:test:race -- ./internal/bench/... ./internal/cli/... && mise run go:lint`

## Wave 3 — Executor/CLI, Hub Relay, Hub UI & Golden Dataset `2026.12.2` (Parallel)

- [ ] 3.1 **`pkg-bench-executor-and-cli` — Wire preflight across all eval runners, `PillarPass`, pricing overrides, `--unsafe-no-sandbox`, and `--allow-version-mismatch`** (`mid-engineer`, depends on: `pkg-evalcore-sandbox-and-isolation`, `pkg-bench-scoring-and-store`)
  - Files: `internal/bench/executor.go`, `internal/bench/executor_test.go`, `internal/skilleval/runner.go`, `internal/skilleval/suite.go`, `internal/skilleval/eval_test.go`, `internal/personaeval/run.go`, `internal/personaeval/eval_test.go`, `internal/contexteval/run.go`, `internal/contexteval/eval_test.go`, `internal/cli/bench_cmd.go`, `internal/cli/bench_cmd_test.go`, `internal/cli/skill_eval_cmd.go`, `internal/cli/skill_cmd.go`, `internal/cli/skill_cmd_test.go`, `internal/cli/persona_eval_cmd.go`, `internal/cli/persona_cmd.go`, `internal/cli/persona_cmd_test.go`, `internal/cli/context_eval_cmd.go`, `internal/cli/context_cmd.go`, `internal/cli/context_cmd_test.go`
  - Scope:
    1. In `bench.Execute`: invoke `PreflightRunner.Preflight(ctx, uniqueGraderTools)` before launching trials, record `VersionedHarnessRunner.HarnessVersion()` on `RunRecord`, pass `BlockedReadPaths: []string{repo}` on every `TrialSpec`, resolve judge model via `--judge-model` -> `Manifest.DefaultJudgeModel` -> `Binding.Model`, grade with `gradeTrialWithSkills(..., p.armHasSkills)` + `evalcore.PillarPass` (setting `rec.Passed = qualityOK`, `rec.EfficiencyPassed = effOK`, `rec.Error = out.Error`).
    2. Wire `PreflightRunner.Preflight(ctx, graderTools)` right after approval/plan validation and BEFORE creating `records/` or launching trials in `skilleval.Run`/`RunSuite` (`internal/skilleval/{runner.go,suite.go}`), `personaeval.Run` (`internal/personaeval/run.go`), and `contexteval.Run` (`internal/contexteval/run.go`) so sandbox/tool refusals return `evalcore.ErrRefused` (exit `2`) instead of being swallowed into `StatusInvalid` (exit `1`).
    3. In `internal/cli/`: load `~/.lotan/prices.toml` + repo `prices.toml` via `pricing.LoadPricesWithOverrides` in `runBenchRun`, add `--unsafe-no-sandbox` (plus usage help in `bench_cmd.go`, `skill_cmd.go`, `persona_cmd.go`, `context_cmd.go`) to `bench run`, `skill eval run`, `persona eval run`, and `context eval run`, and add `--allow-version-mismatch` to `bench compare` (printing warning on stderr when set, exiting `2` when mismatched without flag).
  - Verification: `mise run go:test:race -- ./internal/bench/... ./internal/skilleval/... ./internal/personaeval/... ./internal/contexteval/... ./internal/cli/... && mise run go:lint`

- [ ] 3.2 **`pkg-hub-relay-bench` — Fix `hubclient` guardrail loading, wire `dispatch.go`, and project additive benchmark proto fields** (`mid-engineer`, depends on: `pkg-proto-bench-additive`, `pkg-bench-scoring-and-store`)
  - Files: `internal/hubclient/bench.go`, `internal/hubclient/dispatch.go`, `internal/hubclient/bench_test.go`, `internal/hubclient/fakebench_test.go`, `internal/hubserver/bench.go`, `internal/hubserver/bench_test.go`
  - Scope: Update `internal/hubclient/dispatch.go:121-126` to pass `k.BenchCompare.GetAllowVersionMismatch()` into `Actions.BenchCompare`. Update `hubclient.BenchCompare` to load `[guardrails]` from `<repoRoot>/.agents/benchmarks/golden/bench.toml` when present and matching `dataset_id` (falling back to `bench.DefaultGuardrails()`), forward `allow_version_mismatch` from `hubserver.handleBenchCompare` (`?allow_version_mismatch=true|1`, rejecting malformed values with `400`) to `bench.CompareWithOptions`, and project all new additive proto fields (`harness_version`, `median_*`, `cost_per_pass_*`, `efficiency_*`, `base_dataset_version`, `head_dataset_version`, `warning`) in `BenchList`, `BenchRun`, and `BenchCompare` without touching `hubversion.Min()`.
  - Verification: `mise run go:generate && mise run go:test:race -- ./internal/hubclient/... ./internal/hubserver/... && mise run go:lint`

- [ ] 3.3 **`pkg-hubui-benchmarks` — Display median cost, cost-per-pass, efficiency, `harness_version`, and version-mismatch warnings in `Benchmarks.tsx`** (`ux-designer`, depends on: `pkg-proto-bench-additive`)
  - Files: `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/screens/Benchmarks.tsx`, `internal/hubui/web/test/benchmarks.test.tsx`, `internal/hubui/web/e2e/fixtures.ts`, `internal/hubui/web/e2e/ops-screens.spec.ts`
  - Scope: Add optional new fields to `Bench*` TypeScript interfaces in `types.ts` and `allowVersionMismatch` parameter to `api.benchmarkCompare` in `api.ts`. Update `Benchmarks.tsx` to display `harnessVersion` in `DetailPanel`, median USD/tokens (gracefully falling back to mean when `!medianKnown` for legacy snapshots/clients, showing both in tooltip), cost-per-pass (`costPerPassUsd`), and efficiency pass rate in `ArmTable` & `ParetoChart` (plotting median cost when available), plus version-mismatch warning banner and opt-in cross-version compare retry in `DiffPanel`/`CompareView`. Keep read-only posture, dark+light themes, desktop+mobile viewports, and WCAG 2.2 AA compliance.
  - Verification: `mise run hubui:build && mise run hubui:test && mise run hubui:verify`

- [ ] 3.4 **`pkg-golden-dataset-v2` — Upgrade golden dataset to `2026.12.2` with 7 defect fixes and 4 harder non-saturated tasks** (`mid-engineer`, depends on: `pkg-bench-scoring-and-store`)
  - Files: `.agents/benchmarks/golden/bench.toml`, `.agents/benchmarks/golden/tasks/ctx-01-fake-go-file.toml`, `.agents/benchmarks/golden/tasks/ctx-02-gitignored-gen.toml`, `.agents/benchmarks/golden/tasks/ctx-03-progressive-disclosure.toml`, `.agents/benchmarks/golden/tasks/persona-01-architect-boundary.toml`, `.agents/benchmarks/golden/tasks/persona-02-reviewer-severity.toml`, `.agents/benchmarks/golden/tasks/persona-03-engineer-tdd.toml`, `.agents/benchmarks/golden/tasks/repo-01-pricing-edge-case.toml`, `.agents/benchmarks/golden/tasks/repo-02-hubpb-no-int64.toml`, `.agents/benchmarks/golden/tasks/repo-03-tiers-validation.toml`, `.agents/benchmarks/golden/tasks/skill-01-author-routing.toml`, `.agents/benchmarks/golden/tasks/skill-02-drain-usage.toml`, `.agents/benchmarks/golden/tasks/skill-03-hygiene-audit.toml`, `.agents/benchmarks/golden/tasks/skill-04-ci-status-recheck.toml`, `.agents/benchmarks/golden/tasks/skill-05-deploy-approval-attestation.toml`, `.agents/benchmarks/golden/tasks/repo-04-closeout-head-ref.toml`, `.agents/benchmarks/golden/tasks/repo-05-worktreesweep-exiting-cwd.toml`, `.agents/benchmarks/golden/fixtures/persona-03-engineer-tdd/retry/retry.go`, `.agents/benchmarks/golden/fixtures/ctx-03-progressive-disclosure/svc/AGENTS.md`, `.agents/benchmarks/golden/fixtures/ctx-03-progressive-disclosure/svc/.agents/instruction-budget.toml`, `.agents/benchmarks/golden/fixtures/skill-04-ci-status-recheck/ci-evidence.json`, `.agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-a.json`, `.agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-b.json`, `.agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-c.json`
  - Scope: Update `bench.toml` to `dataset_version = "2026.12.2"`, `default_judge_model = "anthropic/claude-sonnet-5-6"`, and `max_sign_test_p = 0.10`. Drop `tool_called = ["read"]` from all 10 existing tasks that carry it. Fix all 7 defects per `design.md` §6.2 (`skill-02`, `persona-02`, `ctx-02`, `persona-03` int64 overflow + updated sha256, `repo-02` `deferred_count`, `skill-01` repo-wide convention (`"Wrap returned errors with %w and name the failed operation."`, since a directory-scoped rule would route to nested `AGENTS.md`), `ctx-03` remove `svc/AGENTS.md` progressive-disclosure leak + 900-byte budget). Author 4 new tasks per `design.md` §6.3: `skill-04-ci-status-recheck`, `skill-05-deploy-approval-attestation`, `repo-04-closeout-head-ref` (`ref = "a1ea10ede5ce1fb22fc058d5732b8b51c06488e6"`), and `repo-05-worktreesweep-exiting-cwd` (`ref = "01366e36bc29ae1b4c63342c40d12b0515a2f746"`). Preserve `snapshots/baseline-2026-12.json` unchanged and offline-valid.
  - Verification: `mise run go:bench:validate && mise run go:test -- ./internal/bench/...`

## Wave 4 — Live Sandbox IT, Canonical Specs & Documentation (Convergence)

- [ ] 4.1 **`pkg-itest-live-and-docs` — Tier-2 live eval-sandbox leg (`IT-LIVE-03`), canonical OpenSpec/docs sync, and decision record** (`mid-engineer`, depends on: `pkg-bench-executor-and-cli`, `pkg-hub-relay-bench`, `pkg-hubui-benchmarks`, `pkg-golden-dataset-v2`)
  - Files: `internal/itest/live/seam_sandbox_live_test.go`, `docs/scheduler-bench.md`, `.agents/docs/decisions/eval-trial-sandbox.md`, `openspec/specs/lotan/bench/spec.md`, `openspec/specs/lotan/cli/spec.md`
  - Scope: Add an `eval-trial-sandbox` subtest leg under `IT-LIVE-03` in `seam_sandbox_live_test.go` running real compiled `lotan bench run` with a typed fake-`pi` executable under real `bwrap` (Linux) / `sandbox-exec` (macOS), asserting host `$HOME` and host `RepoRoot` reads fail, `git diff HEAD` succeeds on the `git archive` checkout, and missing sandbox refuses exit `2` unless `--unsafe-no-sandbox` is passed. Sync canonical `openspec/specs/lotan/bench/spec.md`, `openspec/specs/lotan/cli/spec.md`, and `docs/scheduler-bench.md`. Record the durable architectural decision for dedicated allowlist trial sandboxing in `.agents/docs/decisions/eval-trial-sandbox.md`. Run the full offline & UI verification suite.
  - Verification: `mise run go:generate && mise run go:lint && mise run go:test:race && mise run go:test:it && mise run go:it:audit && mise run repo:lint && mise run go:bench:validate && mise run hubui:verify`

## Machine-Readable Work Graph (for Build Molecule Bonding)

```yaml
packages:
  - id: pricing-and-cache-ratio
    title: Update embedded prices.toml 5.x rates and fix CacheHitRatio globally
    owner: junior-engineer
    depends_on: []
    files:
      - internal/pricing/prices.toml
      - internal/pricing/price_test.go
      - internal/evalcore/transcript.go
      - internal/evalcore/evalcore_test.go
      - internal/skilleval/score.go
      - internal/skilleval/eval_test.go
      - internal/personaeval/score.go
      - internal/personaeval/eval_test.go
      - internal/contexteval/score.go
      - internal/contexteval/eval_test.go

  - id: proto-bench-additive
    title: Add backward-compatible additive benchmark fields to hub.proto
    owner: junior-engineer
    depends_on: []
    files:
      - proto/lotan/hub/v1/hub.proto

  - id: evalcore-sandbox-and-isolation
    title: Enforce OS sandbox, git archive checkout, and mise shim preflight in PiRunner
    owner: senior-engineer
    depends_on:
      - pricing-and-cache-ratio
    files:
      - internal/evalcore/runner.go
      - internal/evalcore/runner_pi.go
      - internal/evalcore/graders.go
      - internal/evalcore/shims.go
      - internal/evalcore/archive.go
      - internal/evalcore/sandbox.go
      - internal/evalcore/sandbox_linux.go
      - internal/evalcore/sandbox_darwin.go
      - internal/evalcore/sandbox_other.go
      - internal/evalcore/evalcore_test.go
      - internal/evalcore/sandbox_test.go
      - internal/evalcore/shims_test.go
      - internal/evalcore/worktree_test.go
      - internal/evalcore/pi_auth_test.go
      - internal/skilleval/eval_test.go
      - internal/personaeval/eval_test.go
      - internal/contexteval/eval_test.go
      - internal/cli/bench_cmd_test.go
      - internal/cli/skill_cmd_test.go
      - internal/cli/persona_cmd_test.go
      - internal/cli/context_cmd_test.go

  - id: bench-scoring-and-store
    title: Implement DecideBench policy, medians, PillarPass split, and additive store/snapshot
    owner: mid-engineer
    depends_on:
      - pricing-and-cache-ratio
    files:
      - internal/bench/manifest.go
      - internal/bench/manifest_test.go
      - internal/bench/init.go
      - internal/bench/grade.go
      - internal/bench/grade_test.go
      - internal/bench/store.go
      - internal/bench/store_test.go
      - internal/bench/store_internal_test.go
      - internal/bench/snapshot.go
      - internal/bench/snapshot_test.go
      - internal/bench/report.go
      - internal/bench/fakerun_test.go
      - internal/bench/fake_test.go
      - internal/cli/bench_cmd.go

  - id: bench-executor-and-cli
    title: Wire preflight across eval runners, PillarPass, price overrides, --unsafe-no-sandbox, and version-mismatch CLI
    owner: mid-engineer
    depends_on:
      - evalcore-sandbox-and-isolation
      - bench-scoring-and-store
    files:
      - internal/bench/executor.go
      - internal/bench/executor_test.go
      - internal/skilleval/runner.go
      - internal/skilleval/suite.go
      - internal/skilleval/eval_test.go
      - internal/personaeval/run.go
      - internal/personaeval/eval_test.go
      - internal/contexteval/run.go
      - internal/contexteval/eval_test.go
      - internal/cli/bench_cmd.go
      - internal/cli/bench_cmd_test.go
      - internal/cli/skill_eval_cmd.go
      - internal/cli/skill_cmd.go
      - internal/cli/skill_cmd_test.go
      - internal/cli/persona_eval_cmd.go
      - internal/cli/persona_cmd.go
      - internal/cli/persona_cmd_test.go
      - internal/cli/context_eval_cmd.go
      - internal/cli/context_cmd.go
      - internal/cli/context_cmd_test.go

  - id: hub-relay-bench
    title: Fix hubclient dataset guardrail loading, wire dispatch.go, and project additive benchmark proto fields
    owner: mid-engineer
    depends_on:
      - proto-bench-additive
      - bench-scoring-and-store
    files:
      - internal/hubclient/bench.go
      - internal/hubclient/dispatch.go
      - internal/hubclient/bench_test.go
      - internal/hubclient/fakebench_test.go
      - internal/hubserver/bench.go
      - internal/hubserver/bench_test.go

  - id: hubui-benchmarks
    title: Display median cost, cost-per-pass, harness_version, and mismatch warning in Benchmarks.tsx
    owner: ux-designer
    depends_on:
      - proto-bench-additive
    files:
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/api.ts
      - internal/hubui/web/src/screens/Benchmarks.tsx
      - internal/hubui/web/test/benchmarks.test.tsx
      - internal/hubui/web/e2e/fixtures.ts
      - internal/hubui/web/e2e/ops-screens.spec.ts

  - id: golden-dataset-v2
    title: Upgrade golden dataset to 2026.12.2 with 7 defect fixes and 4 harder tasks
    owner: mid-engineer
    depends_on:
      - bench-scoring-and-store
    files:
      - .agents/benchmarks/golden/bench.toml
      - .agents/benchmarks/golden/tasks/ctx-01-fake-go-file.toml
      - .agents/benchmarks/golden/tasks/ctx-02-gitignored-gen.toml
      - .agents/benchmarks/golden/tasks/ctx-03-progressive-disclosure.toml
      - .agents/benchmarks/golden/tasks/persona-01-architect-boundary.toml
      - .agents/benchmarks/golden/tasks/persona-02-reviewer-severity.toml
      - .agents/benchmarks/golden/tasks/persona-03-engineer-tdd.toml
      - .agents/benchmarks/golden/tasks/repo-01-pricing-edge-case.toml
      - .agents/benchmarks/golden/tasks/repo-02-hubpb-no-int64.toml
      - .agents/benchmarks/golden/tasks/repo-03-tiers-validation.toml
      - .agents/benchmarks/golden/tasks/skill-01-author-routing.toml
      - .agents/benchmarks/golden/tasks/skill-02-drain-usage.toml
      - .agents/benchmarks/golden/tasks/skill-03-hygiene-audit.toml
      - .agents/benchmarks/golden/tasks/skill-04-ci-status-recheck.toml
      - .agents/benchmarks/golden/tasks/skill-05-deploy-approval-attestation.toml
      - .agents/benchmarks/golden/tasks/repo-04-closeout-head-ref.toml
      - .agents/benchmarks/golden/tasks/repo-05-worktreesweep-exiting-cwd.toml
      - .agents/benchmarks/golden/fixtures/persona-03-engineer-tdd/retry/retry.go
      - .agents/benchmarks/golden/fixtures/ctx-03-progressive-disclosure/svc/AGENTS.md
      - .agents/benchmarks/golden/fixtures/ctx-03-progressive-disclosure/svc/.agents/instruction-budget.toml
      - .agents/benchmarks/golden/fixtures/skill-04-ci-status-recheck/ci-evidence.json
      - .agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-a.json
      - .agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-b.json
      - .agents/benchmarks/golden/fixtures/skill-05-deploy-approval-attestation/case-c.json

  - id: itest-live-and-docs
    title: Add Tier-2 live eval-sandbox IT leg, sync canonical specs/docs, and record ADR
    owner: mid-engineer
    depends_on:
      - bench-executor-and-cli
      - hub-relay-bench
      - hubui-benchmarks
      - golden-dataset-v2
    files:
      - internal/itest/live/seam_sandbox_live_test.go
      - docs/scheduler-bench.md
      - .agents/docs/decisions/eval-trial-sandbox.md
      - openspec/specs/lotan/bench/spec.md
      - openspec/specs/lotan/cli/spec.md

consolidation_docs: []
requires_deploy: false
```
