// Package releasegolden drives the two-tier Golden Bug-Bead Regression Suite
// (.agents/benchmarks/release-regression/) atop internal/bench:
//
//   - Tier A (RunTierA): zero-LLM deterministic replay of active deterministic
//     bug-bead tasks under a <=5m aggregate wall-clock cap, exporting RC binary
//     variables into a scrubbed environment and running deterministic code graders.
//   - Tier B (SelectTierBSlice, RunTierB): deterministic risk/component/recency
//     priority ranking and fail-closed agentic execution through bench.Execute
//     with explicit model-run approval and USD spend caps.
//   - Feedback loop (ScaffoldTask, GraduateTask): auto-scaffolding validated
//     regression tasks from confirmed release bugs and graduating mature tasks
//     once permanently covered by fast unit or integration tests.
package releasegolden
