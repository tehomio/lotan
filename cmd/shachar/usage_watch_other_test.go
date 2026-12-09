//go:build !linux

package main

import "testing"

// watchUsageOpens has no kernel open notification off Linux; the callers still
// check that the snapshot's contents never reach the report.
func watchUsageOpens(t *testing.T, _ string) func() []string {
	t.Helper()
	return nil
}
