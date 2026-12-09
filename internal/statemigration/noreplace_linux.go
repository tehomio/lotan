// Linux no-replace rename: renameat2(RENAME_NOREPLACE).
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"errors"

	"golang.org/x/sys/unix"
)

// noReplaceSupported says whether this platform has a no-replace directory rename at all.
const noReplaceSupported = true

// renameNoReplace renames oldName in oldDir to newName in newDir, failing with EEXIST instead of
// replacing anything at the destination. A filesystem that cannot honour the flag (EINVAL,
// ENOSYS, EOPNOTSUPP) reports errNoReplaceUnsupported and has renamed nothing.
func renameNoReplace(oldDir int, oldName string, newDir int, newName string) error {
	err := unix.Renameat2(oldDir, oldName, newDir, newName, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return errNoReplaceUnsupported
	}
	return err
}
