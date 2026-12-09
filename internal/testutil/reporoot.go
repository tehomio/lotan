// Package testutil holds test-only helpers the Go suites share: RepoRoot, the
// Golden file helper, the reflective projection used by goldens, and the
// in-process mutation-ladder harness. It is TEST-ONLY: nothing outside tests
// imports it — the //shachar:testonly directive below is what
// internal/beads/fake_containment_test.go reads.
//
//shachar:testonly
package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// RepoRoot walks up from this file's own source directory until it finds a
// directory containing the regular file go.mod and directory cmd/shachar, and
// returns it.
//
// Walking up from the SOURCE path (runtime.Caller) rather than the working
// directory or a hardcoded path is what makes tests work identically in the
// main checkout and in any git worktree.
func RepoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed to report this file's path")
	}
	dir := filepath.Dir(thisFile)
	for {
		goMod := filepath.Join(dir, "go.mod")
		cmdDir := filepath.Join(dir, "cmd", "shachar")
		if info, err := os.Stat(goMod); err == nil && !info.IsDir() {
			if cmdInfo, err := os.Stat(cmdDir); err == nil && cmdInfo.IsDir() {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repo root: no ancestor of %s contains go.mod and cmd/shachar", filepath.Dir(thisFile))
		}
		dir = parent
	}
}
