# Proposal: Agentic Benchmark Suite (`shachar bench`)

## Problem

Shachar provides single-artifact 2-arm blinded evaluations for skills (`shachar skill eval`), personas (`shachar persona eval`), and—via `lotan-3s8`—context files (`shachar context eval`), all built on `internal/evalcore`. However, three gaps prevent empirical, regression-proof measurement of an entire agentic repository setup:

1. **No N-arm ablation or cross-surface measurement:** Single-artifact 2-arm evals cannot isolate the marginal lift and token/cost tax of `AGENTS.md` context vs. skills vs. personas vs. their combined interactions (`bare` → `context-only` → `skills-only` → `full-baseline` → `candidate`).
2. **No portable golden dataset or real-repo task harness:** `evalcore.PiRunner` copies static files into a scratch directory with `--no-context-files` unconditionally; it cannot mount pinned git-worktree repo snapshots, selectively strip or overlay context/skill/persona surfaces per arm, or run bounded parallel matrices with real `go test` / `mise` graders.
3. **No longitudinal benchmark persistence, Pareto cost guardrails, or dashboard visibility:** Eval outputs live in ad-hoc directories with no SQLite trial history, no committed compact golden baseline snapshots for git-tracked regression checks, no USD cost / KV-cache / `pass^k` Pareto verdict policy, and no read-only Hub UI surface to inspect results across repositories.

## Scope

### In scope
- **Shared report-time pricing (`internal/pricing/`):** Extract `prices.toml` and `PriceTable`/`Cost` from `internal/baseline/` into `internal/pricing/` (keeping backwards-compatible wrappers in `internal/baseline/price.go`) so both `baseline` and `bench` compute USD cost from one versioned table.
- **`internal/evalcore/` N-arm & fixture generalization (100% backwards-compatible):** Add `AssignMatrixTrials` (cyclic-shift N-arm counterbalancing), `HarnessRunner` interface (implemented by `PiRunner`), optional `MountSpec` + `WorktreeFixture` on `TrialSpec`, and `RunParallel` bounded concurrency—leaving existing 2-arm callers (`skilleval`, `personaeval`, `contexteval`) unchanged.
- **Portable benchmark engine (`internal/bench/`):** Dataset manifest (`bench.toml` + `tasks/*.toml` + optional `fixtures/`), built-in 4-arm ablation preset (`bare`, `context-only`, `skills-only`, `full-baseline`) + optional `candidate` arm + custom TOML matrices, Shachar tier/provider binding + explicit API key support, deterministic code/trajectory grading + optional blinded LLM-as-judge, Pareto verdict engine (`pass_rate`, `pass^k`, exact sign-test, USD cost, token tax, KV-cache hit ratio), committed compact JSON golden snapshots (`.agents/benchmarks/golden/snapshots/*.json`), and local SQLite run store (`<state_dir>/bench.sqlite`).
- **CLI family (`cmd/shachar/bench_cmd.go`):** `shachar bench {init, validate, plan, run, report, compare, snapshot}` with `shachar.bench.*/v1` JSON schemas, exit codes `0`/`1`/`2`, and mandatory `--approve-model-run` gate for `run`.
- **Read-only Hub UI Benchmarks tab:** Additive protobuf request/reply messages in `proto/shachar/hub/v1/hub.proto`, client relay handlers in `internal/hubclient/`, read-only HTTP routes in `internal/hubserver/`, and a read-only `Benchmarks` tab in `internal/hubui/web/` (golden baselines, run history, N-arm comparison tables, inline-SVG Pareto cost/pass-rate chart, candidate-vs-baseline diffs).
- **Lotan reference golden dataset (`.agents/benchmarks/golden/`) & offline CI gate:** Initial 12-task corpus spanning context, skills, personas, and cross-surface interactions (both fast micro-tasks and pinned repo-worktree tasks) validated offline by `mise run go:bench:validate` in `.github/workflows/ci.yml`.

### Out of scope
- Non-Pi harness implementations (`claude`, `codex`, `agy` runners are deferred behind `HarnessRunner`).
- Triggering or mutating benchmark runs from the Hub UI (v1 is strictly read-only).
- Running live LLM benchmark trials in CI (CI runs offline `go:bench:validate` only).
- Replacing `shachar {skill,persona,context} eval` for fast single-artifact 2-arm checks.

## Settled decisions

1. **Scope & portability:** Portable Shachar capability (`shachar bench`) any repo can use, shipping Lotan's own versioned golden dataset (`.agents/benchmarks/golden/`) as the reference/dogfood suite.
2. **Fixture model:** Two-tier hybrid — fast self-contained fixture directories + pinned git-worktree repo snapshots (running real `go test` / `mise` graders).
3. **Harness & execution (v1):** Extend `evalcore` `PiRunner` first (configurable context-file/skill/persona mounting, bounded parallelism, Shachar tier/provider binding + explicit API key support) behind a clean `HarnessRunner` interface for future harnesses (`claude`, `codex`, `agy` deferred).
4. **Relationship to `lotan-3s8` (`context-frontier-suite`) & `evalcore`:** Follow-on epic depending on `lotan-3s8`. Generalize `evalcore` for N-arm matrices & repo fixtures; keep `shachar {skill,persona,context} eval` for quick 2-arm single-artifact checks; `shachar bench` owns multi-arm ablation matrices, golden datasets, and regression history.
5. **Built-in ablation matrix & coverage:** Built-in 4-arm ablation preset (`bare`, `context-only`, `skills-only`, `full-baseline`) + optional `candidate` arm (plus custom TOML matrices); golden dataset covers context, skills, personas, and cross-surface interactions.
6. **Golden dataset sourcing & maintenance:** Versioned in-repo corpus (`.agents/benchmarks/golden/`) mixing deterministic micro-tasks and real repo tasks grounded in Lotan conventions/skills/past fixes, with CLI scaffolding/snapshotting and offline CI validation (`mise` gate).
7. **Grading, cost & verdict policy:** Deterministic code/trajectory graders first + optional blinded LLM-as-judge for open-ended rubrics; verdict combines statistical pass-rate/`pass^k` lift with configurable USD cost (shared `prices.toml`), token-tax, and KV-cache hit-ratio guardrails (Pareto summary).
8. **Persistence & surfacing (v1):** Committed compact JSON golden baseline snapshots in-repo + local SQLite run store for full trial history and regressions; CLI (`--json` + markdown/table reports) plus a **read-only** Hub UI Benchmarks dashboard tab (browse golden baselines, run history, N-arm comparison tables, Pareto cost/pass-rate charts, and candidate-vs-baseline diffs) in v1.

## Sequencing & Dependencies

- **Blocked by `lotan-3s8` (`openspec/changes/archive/2026-12-10-context-frontier-suite/`):** `lotan-3s8` lands `internal/context*`, `shachar context`, and Lotan's `AGENTS.md` / `.agents/docs/` conventions that the golden dataset's context and cross-surface tasks benchmark. `agentic-benchmark-suite` implementation starts after `lotan-3s8` merges to `main`.

## Blast Radius & Rollback Posture

- **Zero breaking changes to existing CLI, proto, or SQLite consumers:**
  - `internal/evalcore`: all additions (`AssignMatrixTrials`, `HarnessRunner`, `MountSpec`, `WorktreeFixture`, `RunParallel`) are strictly additive; zero-value `TrialSpec` runs the exact existing `PiFlags` argv.
  - `internal/baseline`: `internal/baseline/price.go` delegates to `internal/pricing/` via type aliases/wrappers so `shachar baseline` behavior is byte-for-byte preserved.
  - `proto/shachar/hub/v1/hub.proto`: only adds new `oneof` field numbers (`Request.kind` 10–12, `Reply.result` 11–13). Older `shachar` clients cleanly return `ERROR_CODE_UNSUPPORTED` (`internal/hubclient/dispatch.go:85`); `hubversion.Min()` is NOT bumped.
  - Local SQLite store (`<state_dir>/bench.sqlite`) is a standalone file separate from `baseline` and scheduler state.
- **Rollback:** Reverting the epic cleanly removes `shachar bench`, `.agents/benchmarks/golden/`, the read-only Hub UI tab, and the additive proto fields with no data migration or client upgrade hazard.
