//go:build !linux && !darwin

// Platforms without a supported no-replace directory rename: the migration
// refuses before moving anything.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package homemigration

// renameNoReplace is unsupported here: a portable rename may replace an empty directory, which
// the migration must never do. Nothing is renamed.
func renameNoReplace(int, string, string) error {
	return errNoReplaceUnsupported
}
