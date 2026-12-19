// Command itaudit is the offline traceability, drift and budget audit for the
// integration suite in internal/itest (`mise run go:it:audit`):
//
//	go run ./internal/itaudit -repo-root <dir> [-diff-base <ref>] [-json]
//
// It reads Go source with go/parser, independent of the integration build
// tags, and checks:
//
//   - every itest.Register(t, itest.Scenario{...}) call under internal/itest
//     and internal/itest/live has a unique ID, a known Boundary and either
//     SpecRefs that resolve to an exact `### Requirement:` heading under
//     openspec/specs/lotan/ or an allowlisted Invariant;
//   - with -diff-base, every requirement the branch MODIFIED (canonical spec
//     hunks or an active change delta) whose bound scenario file the branch
//     did not touch, and every REMOVED requirement a scenario still binds;
//   - the Tier-1 scenario count budget, the time.Sleep ban outside
//     harness_test.go's WaitFor, itest.Quarantine bead and expiry bounds, and
//     orphaned internal/itest/testdata fixtures;
//   - the structural manifests in manifests.go against the built-in
//     supervisor plugins, the hub's HTTP routes and gRPC RPCs, the top-level
//     CLI commands and the committed-config trust boundary, failing on both
//     missing and stale entries.
//
// It exits 0 when clean (warnings allowed), 1 on any error finding and 2 on a
// usage error or a repository it cannot audit. A missing internal/itest is
// not an error: it audits zero scenarios.
package main
