//go:build !linux

// Platforms without a supported no-replace directory rename: the migration
// refuses before touching anything.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

// noReplaceSupported says whether this platform has a no-replace directory rename at all.
const noReplaceSupported = false

// renameNoReplace is unsupported here: a portable rename may replace an empty directory, which
// the migration must never do. Nothing is renamed.
func renameNoReplace(int, string, int, string) error {
	return errNoReplaceUnsupported
}
