package install

import "golang.org/x/sys/unix"

func renameNoReplace(from int, old string, to int, new string) error {
	return unix.RenameatxNp(from, old, to, new, unix.RENAME_EXCL)
}

// openPathFlag has no O_PATH here: the directory is opened read-only.
const openPathFlag = unix.O_RDONLY
