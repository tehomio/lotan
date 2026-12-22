## ADDED Requirements

### Requirement: Release pipeline CLI subcommands preserving legacy run teardown

`lotan release` SHALL dispatch the sub-verbs `plan`, `qualify`, `status`, `promote`, `waive`, and `golden` (`validate|scaffold|run|graduate`), emitting versioned `lotan.release.*/v1` JSON documents under `--json`, while preserving existing `lotan release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]` run-teardown behavior when invoked with flags or no arguments.

#### Scenario: Legacy run teardown coexists with release pipeline subcommands

- **WHEN** an operator invokes `lotan release --run bead-1` alongside `lotan release plan --local --json` and `lotan release golden validate --json`
- **THEN** `lotan release --run bead-1` executes existing run teardown cleanly with exit `0`
- **AND** `lotan release plan --local --json` emits `lotan.release.plan/v1` with deterministic risk score and migration collision diagnostics, while `lotan release golden validate --json` validates `.agents/benchmarks/release-regression/` offline

### Requirement: Two-tier Golden Bug-Bead Regression CLI execution and cost gating

`lotan release golden run --tier deterministic` SHALL execute all active Tier A deterministic bug replays with zero model calls under a `<=5m` wall-clock cap without requiring `--approve-model-run`. `lotan release golden run --tier agentic` SHALL refuse with exit code `2` without `--approve-model-run`, select at most `--max-tasks` (default `8` on RC) tasks deterministically by risk, component match, and recency, and enforce fail-closed `--max-cost-usd`.

#### Scenario: Tier A runs offline while Tier B enforces model-run approval and USD cap

- **WHEN** an operator runs `lotan release golden run --tier deterministic` against a compiled RC binary, and then runs `lotan release golden run --tier agentic` without `--approve-model-run`
- **THEN** Tier A executes all active deterministic replays with zero model calls and fails closed on any non-zero replay/grader exit
- **AND** Tier B exits with code `2` without starting any trial until `--approve-model-run` is passed and halts unstarted trials if `--max-cost-usd` is reached
