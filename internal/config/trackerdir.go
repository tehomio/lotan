// Where bd keeps one repository's tracker.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"os"
	"path/filepath"
)

// TrackerDir is the directory bd runs in for the layout's repository, the one rule every reader
// shares (assetroots.Resolve, the tracker identity): the checkout, except in a consumer repository
// whose checkout has no .beads/ while the externalized <RepoDir>/tracker/.beads exists (`lotan
// init` created it). The Lotan source checkout and a layout ResolveLayout did not produce (no
// RepoDir) keep the checkout. It is read-only: it stats, never creates.
func TrackerDir(l Layout) string {
	if IsLotanSource(l) || l.RepoDir == "" || isDir(filepath.Join(l.RepoRoot, ".beads")) {
		return l.RepoRoot
	}
	external := filepath.Join(l.RepoDir, TrackerDirName)
	if isDir(filepath.Join(external, ".beads")) {
		return external
	}
	return l.RepoRoot
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
