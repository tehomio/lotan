// macOS no-replace rename: renameatx_np(RENAME_EXCL).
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
	err := unix.RenameatxNp(dirFd, oldName, dirFd, newName, unix.RENAME_EXCL)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
		return errNoReplaceUnsupported
	}
	return err
}
