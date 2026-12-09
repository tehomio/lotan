package install

import "golang.org/x/sys/unix"

func renameNoReplace(from int, old string, to int, new string) error {
	return unix.Renameat2(from, old, to, new, unix.RENAME_NOREPLACE)
}

// openPathFlag opens a directory without needing read permission on it.
const openPathFlag = unix.O_PATH
