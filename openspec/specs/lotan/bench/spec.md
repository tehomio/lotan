# lotan/bench Specification

## Purpose

Defines the portable `lotan bench` N-arm agentic benchmark suite, dataset format, ablation execution contract, Pareto cost/quality verdict policy, persistence formats, and read-only Hub inspection contract.

## Requirements

### Requirement: Portable Benchmark Dataset & Offline Validation
The system SHALL load and validate benchmark datasets from a directory containing `bench.toml` and `tasks/*.toml` (defaulting to `.agents/benchmarks/golden/`). `bench.toml` SHALL accept optional `default_judge_model` (overridden by `--judge-model`) and optional `guardrails.max_sign_test_p` in `(0, 1]` (default `0.10`; `1.0` disables significance gating).

#### Scenario: Offline validation passes on a well-formed dataset
- **GIVEN** a dataset directory with a valid `bench.toml` (including optional `default_judge_model` and `guardrails.max_sign_test_p`), tasks covering `micro` and `repo-worktree` tiers, valid relative fixture paths, valid 40-character pinned git commit SHAs present in the repository, and valid compact JSON snapshots under `snapshots/`
- **WHEN** an operator or CI runs `lotan bench validate [<path>] [--json]`
- **THEN** the command MUST perform zero network calls and zero LLM invocations, emit `lotan.bench.validate/v1` when `--json` is set, and exit `0`.

#### Scenario: Offline validation catches broken fixture or unpinned ref
- **GIVEN** a task whose `fixture.dir` escapes the dataset root or does not exist, a `repo-worktree` task whose `fixture.ref` is not a valid commit SHA, or `guardrails.max_sign_test_p` outside `(0, 1]`
- **WHEN** `lotan bench validate` runs
- **THEN** the command MUST report the offending task ID or manifest key and reason and exit `1` (or `2` on malformed TOML/schema refusal).

### Requirement: N-Arm Ablation Matrix & Counterbalanced Planning
The system SHALL provide a built-in 4-arm ablation preset (`ablation-4`: `bare`, `context-only`, `skills-only`, `full-baseline`), support an optional `candidate` arm overlay, and support custom TOML matrices.

#### Scenario: Cyclic-shift counterbalancing across N arms
- **GIVEN** a dataset of C tasks, N >= 2 arms, and R >= 1 repeats
- **WHEN** `lotan bench plan` generates a trial schedule via `evalcore.AssignMatrixTrials`
- **THEN** every `(task, repeat)` block MUST contain exactly one opaque trial ID per arm, blocks MUST be shuffled with cryptographic randomness, and arm execution order across blocks MUST rotate cyclically to counterbalance order effects.

### Requirement: Isolated Two-Tier Fixture Execution & Model-Run Approval Gate
The system SHALL execute trials through `evalcore.HarnessRunner` (v1: `PiRunner`) with bounded parallelism, `0700` scratch isolation, fail-closed OS sandboxing (`bwrap` on Linux, `sandbox-exec` on macOS) for all trials and code graders unless `--unsafe-no-sandbox` is passed, single-commit `git archive` checkouts for `repo-worktree`, startup `mise` shim resolution and grader preflight, `harness_version` capture, secret masking, and an explicit approval gate.

#### Scenario: Execution refused without explicit model-run approval
- **GIVEN** a valid dataset and matrix
- **WHEN** `lotan bench run` is invoked without `--approve-model-run`
- **THEN** the command MUST refuse before creating scratch directories, preflighting tools, or invoking any harness and MUST exit `2`.

#### Scenario: Surface isolation per ablation arm
- **GIVEN** a `repo-worktree` task executed across `bare`, `context-only`, `skills-only`, and `full-baseline`
- **WHEN** each trial runs in its isolated checkout inside a `0700` scratch directory
- **THEN** `bare` MUST strip context files, skills, and persona prompts and keep `--no-context-files`; `context-only` MUST preserve `AGENTS.md`/`.agents/docs/` with context discovery enabled while stripping skills/personas; `skills-only` MUST strip context files and mount skills via `--skill`; `full-baseline` MUST mount all applicable surfaces; provider API keys MUST NOT be passed to code graders and MUST be masked as `***` in all persisted outputs.

#### Scenario: Detached single-commit checkout prevents host repository and git-history leakage
- **GIVEN** a `repo-worktree` task pinned to commit `<ref>`
- **WHEN** `PiRunner` materializes the trial workspace
- **THEN** it MUST populate the workspace via `git archive <ref>`, strip arm-excluded surfaces, apply overlays/fixtures, and initialize a standalone single-commit Git repository at `HEAD` so `git diff HEAD` works while host `.git/objects`, `origin/main`, and future commits are absent.

#### Scenario: Fail-closed OS sandbox blocks host repo and real home reads
- **GIVEN** any `micro` or `repo-worktree` trial executed through `PiRunner` without `--unsafe-no-sandbox`
- **WHEN** the trial agent or a code grader executes on Linux (`bwrap`) or macOS (`sandbox-exec`)
- **THEN** only the trial scratch directory MUST be writable, only OS/toolchain/read-only `GOMODCACHE` subtrees MUST be readable outside scratch, reads of real `$HOME` and the host repository MUST be denied, code graders MUST run with network denied, and missing/unavailable sandbox capabilities MUST refuse before spending model calls (exit `2`).

#### Scenario: Startup mise shim resolution and grader tool preflight before spend
- **GIVEN** a host environment where `pi` or a code grader tool (`go`, `buf`, `lotan`) resolves through a `mise` shim, or where a required code grader tool is missing
- **WHEN** `bench.Execute` starts after `--approve-model-run`
- **THEN** `evalcore` MUST resolve shims once at startup to concrete binaries, record `harness_version` from `pi --version`, and refuse with exit `2` before starting any LLM trial if any required code grader tool is absent.

### Requirement: Deterministic-First Grading, Cost Accounting & Pareto Verdict
The system SHALL grade trials via `evalcore.PillarPass` (quality pillars determine `PassRate`; `efficiency` is reported separately; `skill_read` is skipped on arms without skills), compute USD via `pricing.LoadPricesWithOverrides` with `Usage.CostUSD` fallback, compute `CacheHitRatio = CacheRead / (Input + CacheRead + CacheWrite)`, aggregate arm cost by per-task medians with cost-per-pass, and decide `keep`/`revise`/`reject`/`run-more`.

#### Scenario: Guardrail breach downgrades positive lift to `revise`
- **GIVEN** a `candidate` vs `full-baseline` comparison (or cross-run `bench compare`) with positive pass-rate lift and zero incomplete trials
- **WHEN** per-task median USD cost exceeds `full-baseline` by more than `guardrails.max_usd_delta_pct` (or, only when unpriced, median token tax exceeds `guardrails.max_token_tax_pct`), or KV-cache hit ratio falls below `guardrails.min_cache_hit_ratio`
- **THEN** `DecideBench` MUST return verdict `revise` with the breached guardrail recorded in `verdict_reason`, and `lotan bench run` / `compare` MUST exit `1`.

#### Scenario: Regression or zero-lift cost tax returns `reject`
- **GIVEN** a comparison with statistically significant negative pass-rate lift (`sign_test_p <= guardrails.max_sign_test_p`), `pass^k` delta below `guardrails.min_pass_pow_k_delta`, negative lift with a hard cost/cache breach, or zero pass-rate lift accompanied by a candidate cost increase or cache breach
- **WHEN** `DecideBench` evaluates the comparison
- **THEN** it MUST return verdict `reject` and exit `1`.

#### Scenario: Incomplete or invalid trials return `run-more`
- **GIVEN** any compared arm containing an invalid, timed-out, or missing trial
- **WHEN** `DecideBench` evaluates the comparison
- **THEN** it MUST return verdict `run-more` (highest precedence) and exit `1`.

#### Scenario: Within-run ablation reports cost without gating on candidate caps
- **GIVEN** a completed `ablation-4` run comparing `full-baseline` vs `bare` with zero incomplete trials
- **WHEN** `DecideBench` evaluates the ablation comparison
- **THEN** it MUST report `usd_delta_pct` and `token_tax_pct` without breaching `max_usd_delta_pct` or `max_token_tax_pct`.

#### Scenario: Paired sign-test significance gates pass-rate verdicts unless a hard guardrail is breached
- **GIVEN** two compared arms with zero incomplete trials and `guardrails.max_sign_test_p = 0.10`
- **WHEN** pass-rate lift is non-zero with `sign_test_p > max_sign_test_p` and no hard cost, cache, or `pass^k` guardrail is breached
- **THEN** `DecideBench` MUST return `run-more` citing non-significance;
- **AND WHEN** `guardrails.max_sign_test_p = 1.0`
- **THEN** significance gating MUST be disabled.

#### Scenario: True zero cache-hit ratio remains gated
- **GIVEN** a head arm with cache telemetry (`Input + CacheRead + CacheWrite > 0`) whose `MeanCacheHitRatio` is `0.0`
- **WHEN** `CompareArms` or `bench.Compare` evaluates against `min_cache_hit_ratio > 0`
- **THEN** `HeadCacheKnown` MUST be `true` and the cache-hit guardrail breach MUST be reported.

### Requirement: Local SQLite Store & Committed Compact Golden Snapshots
The system SHALL persist full trial runs (including `harness_version`, per-task median costs, cost-per-pass, efficiency pass rate, `cache_known`, and invalid-trial `error` stderr tails) to `<state_dir>/bench.sqlite` (`0600`) via additive schema-v1 columns readable by `OpenReadOnly`, and SHALL export deterministic `lotan.bench.snapshot/v1` JSON with backward-compatible optional fields while keeping `baseline-2026-12.json` readable.

#### Scenario: Snapshot export excludes raw transcripts and local paths
- **GIVEN** a completed run in `bench.sqlite`
- **WHEN** an operator runs `lotan bench snapshot <run-id>`
- **THEN** the emitted `lotan.bench.snapshot/v1` JSON MUST contain dataset metadata, `harness_version`, arm summaries (including `median_tokens`, `median_usd`, `cost_per_pass_usd`, `efficiency_pass_rate`, `cache_known`), Pareto flags, per-task arm metrics, and verdict, MUST NOT include raw model transcripts, code-grader stdout/stderr, trial error tails, API keys, or host filesystem paths, and `ReadSnapshot` MUST still accept legacy `baseline-2026-12.json`.

### Requirement: Read-Only Hub Inspection Relay & UI
The system SHALL expose read-only benchmark inspection over the existing `lotan-server` <-> `lotan` client relay with additive `hub.proto` fields only (without bumping `hubversion.Min()`), loading dataset guardrails from `bench.toml` during `BenchCompare`, and displaying median cost, cost-per-pass, efficiency pass rate, `harness_version`, and version-mismatch warnings in `internal/hubui`.

#### Scenario: Hub UI displays baselines, runs, Pareto chart, and diffs read-only
- **GIVEN** a connected `lotan` client with committed golden snapshots and/or local `bench.sqlite` runs (both new and legacy)
- **WHEN** a user opens the `Benchmarks` tab in `internal/hubui`
- **THEN** `lotan-server` MUST relay `GET /api/v1/clients/{clientId}/benchmarks{,/runs/{runId},/compare}` over `Connect`, the client MUST open `bench.sqlite` read-only (`?mode=ro`) and load dataset guardrails from `bench.toml`, and the UI MUST render baselines, run history, `harness_version`, median cost (falling back to mean cost for legacy snapshots), cost-per-pass, inline-SVG Pareto plot, and diffs with zero run/mutation controls.

#### Scenario: Older client without benchmark RPC support degrades cleanly
- **GIVEN** a connected `lotan` client predating the benchmark proto messages (or predating the new additive fields)
- **WHEN** `lotan-server` sends benchmark inspection requests
- **THEN** a client predating benchmark RPCs MUST reply `ERROR_CODE_UNSUPPORTED` with a non-fatal upgrade hint, and a client omitting the new additive fields MUST render cleanly using mean cost without `harness_version`.

### Requirement: Benchmark JSON document schemas (`lotan.bench.*/v1`)
All benchmark JSON documents (`init`, `validate`, `plan`, `run`, `judgment`, `snapshot`, `report`, `compare`) and committed golden snapshots SHALL use the `lotan.bench.<kind>/v1` schema identifier, and readers SHALL accept only that prefix.

#### Scenario: Benchmark validator rejects legacy `shachar.bench.snapshot/v1`
- **WHEN** a dataset snapshot carries `"schema": "shachar.bench.snapshot/v1"`
- **THEN** `lotan bench validate` rejects the snapshot with a schema mismatch error

### Requirement: Dataset Version Mismatch Guard on Benchmark Compare
`bench.Compare` and `lotan bench compare` SHALL refuse comparisons when `base.DatasetVersion != head.DatasetVersion` unless explicitly overridden, preventing silent apples-to-oranges verdicts across dataset revisions.

#### Scenario: Cross-version compare refused by default and allowed with explicit override
- **GIVEN** a base snapshot with `dataset_version = "2026.12.1"` and a head run with `dataset_version = "2026.12.2"` for the same `dataset_id`
- **WHEN** `lotan bench compare <base> <head>` runs without `--allow-version-mismatch`
- **THEN** the command MUST refuse with exit `2` naming both dataset versions;
- **AND WHEN** `--allow-version-mismatch` is passed (or `allow_version_mismatch=true` on the Hub compare endpoint)
- **THEN** the comparison MUST proceed and emit a non-empty version-mismatch warning in output and JSON/proto responses.

### Requirement: Golden Bug-Bead Regression metadata, auto-scaffolding, and graduation atop `internal/bench`

`internal/bench` SHALL accept optional `kind` on `bench.toml` and optional `[regression]` metadata on `tasks/*.toml` without altering `lotan.bench.*/v1` schemas or `bench.sqlite` schema v1. `bench.Validate` SHALL validate `.agents/benchmarks/release-regression/` offline (requiring `graduated_test` when `status = "graduated"`), and `bench.Execute` SHALL enforce fail-closed `MaxCostUSD` and `TaskFilter`.

#### Scenario: Existing golden dataset remains unchanged while regression tasks validate and graduate

- **WHEN** `lotan bench validate` runs against `.agents/benchmarks/golden` and `.agents/benchmarks/release-regression` after `lotan release golden scaffold` and `lotan release golden graduate`
- **THEN** `.agents/benchmarks/golden` validates identically with zero schema changes
- **AND** `.agents/benchmarks/release-regression` rejects missing `bead_id`, `escaped_version`, `regression_tier`, `replay_command` (Tier A), or `graduated_test` (graduated), skips `graduated` tasks on RC runs, and halts unstarted Tier B trials if `MaxCostUSD` is reached or the model is unpriced
