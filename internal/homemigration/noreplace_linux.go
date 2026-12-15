// Linux no-replace rename: renameat2(RENAME_NOREPLACE).
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package homemigration

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames oldName in dirFd to newName in the same directory, failing with EEXIST
// instead of replacing anything. A filesystem that cannot honour the flag reports
// errNoReplaceUnsupported and has renamed nothing.
func renameNoReplace(dirFd int, oldName, newName string) error {
	err := unix.Renameat2(dirFd, oldName, dirFd, newName, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return errNoReplaceUnsupported
	}
	return err
}
