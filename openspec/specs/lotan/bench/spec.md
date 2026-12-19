# lotan/bench Specification

## Purpose

Defines the portable `lotan bench` N-arm agentic benchmark suite, dataset format, ablation execution contract, Pareto cost/quality verdict policy, persistence formats, and read-only Hub inspection contract.

## Requirements

### Requirement: Portable Benchmark Dataset & Offline Validation
The system SHALL load and validate benchmark datasets from a directory containing `bench.toml` and `tasks/*.toml` (defaulting to `.agents/benchmarks/golden/`).

#### Scenario: Offline validation passes on a well-formed dataset
- **GIVEN** a dataset directory with a valid `bench.toml`, tasks covering `micro` and `repo-worktree` tiers, valid relative fixture paths, valid 40-character pinned git commit SHAs present in the repository, and valid compact JSON snapshots under `snapshots/`
- **WHEN** an operator or CI runs `lotan bench validate [<path>] [--json]`
- **THEN** the command MUST perform zero network calls and zero LLM invocations, emit `lotan.bench.validate/v1` when `--json` is set, and exit `0`.

#### Scenario: Offline validation catches broken fixture or unpinned ref
- **GIVEN** a task whose `fixture.dir` escapes the dataset root or does not exist, or a `repo-worktree` task whose `fixture.ref` is not a valid commit SHA
- **WHEN** `lotan bench validate` runs
- **THEN** the command MUST report the offending task ID and reason and exit `1` (or `2` on malformed TOML/schema refusal).

### Requirement: N-Arm Ablation Matrix & Counterbalanced Planning
The system SHALL provide a built-in 4-arm ablation preset (`ablation-4`: `bare`, `context-only`, `skills-only`, `full-baseline`), support an optional `candidate` arm overlay, and support custom TOML matrices.

#### Scenario: Cyclic-shift counterbalancing across N arms
- **GIVEN** a dataset of C tasks, N >= 2 arms, and R >= 1 repeats
- **WHEN** `lotan bench plan` generates a trial schedule via `evalcore.AssignMatrixTrials`
- **THEN** every `(task, repeat)` block MUST contain exactly one opaque trial ID per arm, blocks MUST be shuffled with cryptographic randomness, and arm execution order across blocks MUST rotate cyclically to counterbalance order effects.

### Requirement: Isolated Two-Tier Fixture Execution & Model-Run Approval Gate
The system SHALL execute trials through `evalcore.HarnessRunner` (v1: `PiRunner`) with bounded parallelism, `0700` scratch isolation, secret masking, and an explicit approval gate.

#### Scenario: Execution refused without explicit model-run approval
- **GIVEN** a valid dataset and matrix
- **WHEN** `lotan bench run` is invoked without `--approve-model-run`
- **THEN** the command MUST refuse before creating worktrees or invoking any harness and MUST exit `2`.

#### Scenario: Surface isolation per ablation arm
- **GIVEN** a `repo-worktree` task executed across `bare`, `context-only`, `skills-only`, and `full-baseline`
- **WHEN** each trial runs in its detached worktree inside a `0700` scratch directory
- **THEN** `bare` MUST strip context files, skills, and persona prompts and keep `--no-context-files`; `context-only` MUST preserve `AGENTS.md`/`.agents/docs/` with context discovery enabled while stripping skills/personas; `skills-only` MUST strip context files and mount skills via `--skill`; `full-baseline` MUST mount all applicable surfaces; provider API keys MUST NOT be passed to code graders and MUST be masked as `***` in all persisted outputs.

### Requirement: Deterministic-First Grading, Cost Accounting & Pareto Verdict
The system SHALL grade trials with deterministic code/trajectory/efficiency checks first, optionally invoke a blinded LLM judge (`evalcore.Judge`) for tasks with `[expect.rubric]`, compute USD cost from the shared `internal/pricing` table, and decide a mutually exclusive verdict (`keep`, `revise`, `reject`, `run-more`).

#### Scenario: Guardrail breach downgrades positive lift to `revise`
- **GIVEN** a candidate arm with positive pass-rate lift over `full-baseline` and zero incomplete trials
- **WHEN** candidate mean USD cost per trial exceeds `full-baseline` by more than `guardrails.max_usd_delta_pct`, or token tax exceeds `guardrails.max_token_tax_pct`, or KV-cache hit ratio falls below `guardrails.min_cache_hit_ratio`
- **THEN** `DecideBench` MUST return verdict `revise` with the breached guardrail recorded in `verdict_reason`, and `lotan bench run` / `compare` MUST exit `1`.

#### Scenario: Regression or zero-lift cost tax returns `reject`
- **GIVEN** a candidate arm with negative pass-rate lift, `pass^k` delta below `guardrails.min_pass_pow_k_delta`, or zero pass-rate lift accompanied by a positive USD/token increase
- **WHEN** `DecideBench` evaluates the comparison
- **THEN** it MUST return verdict `reject` and exit `1`.

#### Scenario: Incomplete or invalid trials return `run-more`
- **GIVEN** any compared arm containing an invalid, timed-out, or missing trial
- **WHEN** `DecideBench` evaluates the comparison
- **THEN** it MUST return verdict `run-more` (highest precedence) and exit `1`.

### Requirement: Local SQLite Store & Committed Compact Golden Snapshots
The system SHALL persist full trial runs to `<state_dir>/bench.sqlite` (`0600`) and support exporting deterministic, git-diffable compact snapshots (`lotan.bench.snapshot/v1`) into `.agents/benchmarks/golden/snapshots/`.

#### Scenario: Snapshot export excludes raw transcripts and local paths
- **GIVEN** a completed run in `bench.sqlite`
- **WHEN** an operator runs `lotan bench snapshot <run-id>`
- **THEN** the emitted `lotan.bench.snapshot/v1` JSON MUST contain dataset metadata, arm summaries, Pareto flags, per-task arm metrics, and verdict, and MUST NOT include raw model transcripts, code-grader stdout/stderr, API keys, or host filesystem paths.

### Requirement: Read-Only Hub Inspection Relay & UI
The system SHALL expose read-only benchmark inspection over the existing `lotan-server` ↔ `lotan` client relay without bumping `hubversion.Min()` and without adding run/mutation actions in v1.

#### Scenario: Hub UI displays baselines, runs, Pareto chart, and diffs read-only
- **GIVEN** a connected `lotan` client with committed golden snapshots and/or local `bench.sqlite` runs
- **WHEN** a user opens the `Benchmarks` tab in `internal/hubui`
- **THEN** `lotan-server` MUST relay `GET /api/v1/clients/{clientId}/benchmarks{,/runs/{runId},/compare}` over `Connect`, the client MUST open `bench.sqlite` read-only (`?mode=ro`), and the UI MUST render baselines, run history, N-arm metrics, inline-SVG Pareto plot, and diffs with zero run/mutation controls.

#### Scenario: Older client without benchmark RPC support degrades cleanly
- **GIVEN** a connected `lotan` client predating the benchmark proto messages
- **WHEN** `lotan-server` sends `BenchListRequest`
- **THEN** the client MUST reply `ERROR_CODE_UNSUPPORTED` and the Hub UI MUST render a non-fatal upgrade hint without affecting other tabs.

### Requirement: Benchmark JSON document schemas (`lotan.bench.*/v1`)
All benchmark JSON documents (`init`, `validate`, `plan`, `run`, `judgment`, `snapshot`, `report`, `compare`) and committed golden snapshots SHALL use the `lotan.bench.<kind>/v1` schema identifier, and readers SHALL accept only that prefix.

#### Scenario: Benchmark validator rejects legacy `shachar.bench.snapshot/v1`
- **WHEN** a dataset snapshot carries `"schema": "shachar.bench.snapshot/v1"`
- **THEN** `lotan bench validate` rejects the snapshot with a schema mismatch error
