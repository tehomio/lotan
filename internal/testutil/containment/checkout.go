package containment

import (
	"io/fs"
	"path"
)

// IsNestedCheckout reports whether dir, a directory inside fsys, is the root
// of a separate git checkout: it holds a .git entry, a file for a linked
// worktree or a directory for a clone. The module's source guards walk the
// whole module and skip such a directory, because its Go files belong to
// another checkout and a violation found there is not this module's (bead
// tevel-k9ta3). The marker is the test, not the directory's name: a nested
// worktree can be named anything.
//
// The walk root "." is never a nested checkout, whatever it holds: it is the
// module being policed.
//
// It lives here rather than in internal/testutil because this package's own
// non-test walk (isSkippedDir) calls it, and a non-test file of a test-only
// package may not import another test-only package (bead tevel-m9zu6.88).
// The other guards reach it from their _test.go files, which may.
func IsNestedCheckout(fsys fs.FS, dir string) bool {
	if dir == "." {
		return false
	}
	_, err := fs.Stat(fsys, path.Join(dir, ".git"))
	return err == nil
}
