//go:build integration || integration_live

// Package itest is the shared scenario registry of the scheduler integration
// suite. Tier-1 journeys (internal/itest/*_test.go, package itest_test, build
// tag integration) and Tier-2 live journeys (internal/itest/live, build tag
// integration_live) bind every scenario to an OpenSpec requirement or a named
// invariant through Register, and park a flaky scenario only behind a
// time-boxed, bead-tracked Quarantine.
//
// The package compiles only under those two build tags, so a bare
// `go test ./...` builds nothing here, and it imports the standard library
// alone: no internal/testutil, no fake*.go. It is TEST-ONLY — the
// //shachar:testonly directive below is what
// internal/beads/fake_containment_test.go reads.
//
//shachar:testonly
package itest
