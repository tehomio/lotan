// Package bench is the portable engine behind `shachar bench`: the dataset
// schema (bench.toml plus tasks/*.toml), its offline validator, the N-arm
// ablation matrices (the built-in ablation-4 preset, an optional candidate
// arm, and custom TOML matrices), and the dataset scaffolder.
//
// Everything here is offline: loading and validating a dataset performs no
// network call and no model invocation. Load refuses a malformed dataset
// (unreadable or unknown TOML, wrong schema version) with an error matching
// ErrInvalid; Validate additionally reports every semantic defect — a broken
// fixture path, an unpinned git ref, a rubric digest mismatch, a bad snapshot
// — as an Issue naming the offending task.
//
// Execute runs a matrix over a dataset with an evalcore.Runner after explicit
// model-run approval: every arm's surfaces (context files, skills, persona
// prompt, candidate overlay) are materialized per trial, trials run blind and
// counterbalanced on a bounded pool (evalcore.RunParallel), rubric tasks are
// judged by the blinded evalcore.Judge, and usage is priced through
// internal/pricing. Bind resolves the model from the tier ladder. Summarize,
// MarkPareto and DecideBench turn trials into per-arm metrics, the
// cost/pass-rate Pareto frontier and a keep/revise/reject/run-more verdict;
// Compare diffs two runs or snapshots, and WriteReport and WriteCompare render
// JSON, markdown or a text table.
//
// Results persist in a local SQLite Store (<state_dir>/bench.sqlite, 0600,
// WAL) and are exported as compact, deterministic shachar.bench.snapshot/v1
// JSON (NewSnapshot, WriteSnapshot, ReadSnapshot) that carries summary metrics
// only: never raw transcripts or local paths.
package bench
