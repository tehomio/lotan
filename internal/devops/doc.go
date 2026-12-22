// Package devops is Lotan's pure, deterministic DevOps-velocity engine.
//
// It defines the lotan.devops.report/v1 ingest contract (Report, TestCase,
// JobTiming and ValidateReport), parses Layer 2 test telemetry from JUnit XML
// (ParseJUnit), streaming go test -json output (ParseGoTestJSON) and native
// report JSON (ParseGenericJSON), and scores commit-ordered history:
//
//   - DetectChangePoints and DetectRegressions run an exact 1D E-Divisive
//     segmentation confirmed by Welch's t-test (Apache Otava/Hunter style),
//     attributing each confirmed shift to (LastGoodSHA, FirstBadSHA), and
//     IsRecovered decides when an open regression auto-resolves.
//   - EvaluateSLO and EvaluateScalarSLO compute rolling p50/p90 compliance and
//     error budgets, with RunMS keeping runner queue wait apart from execution.
//   - ScoreFlakes ranks rerun and flaky-test offenders by wasted minutes.
//
// The package uses only the standard library, never reads the wall clock and
// uses no randomness: callers pass "now" explicitly and identical inputs always
// produce identical outputs. It performs no I/O beyond the readers it is given.
package devops
