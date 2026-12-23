## ADDED Requirements

### Requirement: Golden Bug-Bead Regression metadata, auto-scaffolding, and graduation atop `internal/bench`

`internal/bench` SHALL accept optional `kind` on `bench.toml` and optional `[regression]` metadata on `tasks/*.toml` without altering `lotan.bench.*/v1` schemas or `bench.sqlite` schema v1. `bench.Validate` SHALL validate `.agents/benchmarks/release-regression/` offline (requiring `graduated_test` when `status = "graduated"`), and `bench.Execute` SHALL enforce fail-closed `MaxCostUSD` and `TaskFilter`.

#### Scenario: Existing golden dataset remains unchanged while regression tasks validate and graduate

- **WHEN** `lotan bench validate` runs against `.agents/benchmarks/golden` and `.agents/benchmarks/release-regression` after `lotan release golden scaffold` and `lotan release golden graduate`
- **THEN** `.agents/benchmarks/golden` validates identically with zero schema changes
- **AND** `.agents/benchmarks/release-regression` rejects missing `bead_id`, `escaped_version`, `regression_tier`, `replay_command` (Tier A), or `graduated_test` (graduated), skips `graduated` tasks on RC runs, and halts unstarted Tier B trials if `MaxCostUSD` is reached or the model is unpriced
