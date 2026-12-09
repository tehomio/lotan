// Descriptor-relative filesystem primitives for the migration: no-follow
// directory walks, object identities, emptiness checks and durable syncs.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// ident is a filesystem object's identity: device and inode.
type ident struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func (i ident) zero() bool { return i.Dev == 0 && i.Ino == 0 }

func identOf(st *unix.Stat_t) ident {
	return ident{Dev: uint64(st.Dev), Ino: st.Ino}
}

// ownerUID is the owner every object the migration reads or creates must have. A variable so a
// test can stand in a foreign owner without root.
var ownerUID = os.Geteuid

// lstatAt stats name inside dirFd without following a final symlink. ok=false means it does not
// exist.
func lstatAt(dirFd int, name string) (st unix.Stat_t, ok bool, err error) {
	err = unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	return st, true, nil
}

// openDirAt opens name inside dirFd as a directory without following a link.
func openDirAt(dirFd int, name string) (int, error) {
	return unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openAbsDir opens the absolute, clean path one component at a time from the root with no-follow
// directory opens, so a symlink at any component is refused.
func openAbsDir(path string) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return -1, fmt.Errorf("%s: not an absolute, clean path", path)
	}
	cur, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("cannot open the filesystem root: %w", err)
	}
	for _, component := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if component == "" {
			continue
		}
		next, oerr := openDirAt(cur, component)
		_ = unix.Close(cur)
		if oerr != nil {
			if errors.Is(oerr, unix.ELOOP) || errors.Is(oerr, unix.ENOTDIR) {
				return -1, fmt.Errorf("%s: a component is a symlink or not a directory", path)
			}
			return -1, fmt.Errorf("%s: %w", path, oerr)
		}
		cur = next
	}
	return cur, nil
}

// requireTrustedDir refuses a directory not owned by this user, or writable by group or others
// (private additionally refuses any group or other permission).
func requireTrustedDir(fd int, display string, private bool) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return st, fmt.Errorf("%s: cannot examine the directory: %w", display, err)
	}
	mode := uint32(st.Mode)
	switch {
	case mode&unix.S_IFMT != unix.S_IFDIR:
		return st, fmt.Errorf("%s: not a directory", display)
	case int(st.Uid) != ownerUID():
		return st, fmt.Errorf("%s: owned by another user", display)
	case private && mode&0o077 != 0:
		return st, fmt.Errorf("%s: mode %04o is broader than owner-only", display, mode&0o777)
	case mode&0o022 != 0:
		return st, fmt.Errorf("%s: mode %04o is writable by group or others", display, mode&0o777)
	}
	return st, nil
}

// listNames returns the entry names of the directory fd refers to, leaving fd open.
func listNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "dir")
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return f.Readdirnames(-1)
}

// dirEmptyAt reports whether name inside dirFd is an empty directory with identity want (any
// identity when want is zero). ok=false means it is absent.
func dirEmptyAt(dirFd int, name string, want ident) (empty, ok bool, err error) {
	fd, err := openDirAt(dirFd, name)
	if errors.Is(err, unix.ENOENT) {
		return false, false, nil
	}
	if err != nil {
		return false, true, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, true, err
	}
	if !want.zero() && identOf(&st) != want {
		return false, true, nil
	}
	names, err := listNames(fd)
	if err != nil {
		return false, true, err
	}
	return len(names) == 0, true, nil
}

// identAt returns the identity of name inside dirFd (no-follow), ok=false when absent.
func identAt(dirFd int, name string) (ident, bool, error) {
	st, ok, err := lstatAt(dirFd, name)
	if err != nil || !ok {
		return ident{}, ok, err
	}
	return identOf(&st), true, nil
}

// mkdirPrivateAt creates name inside dirFd 0700 (it must not exist) and returns its identity.
func mkdirPrivateAt(dirFd int, name string) (ident, error) {
	if err := unix.Mkdirat(dirFd, name, 0o700); err != nil {
		return ident{}, err
	}
	fd, err := openDirAt(dirFd, name)
	if err != nil {
		return ident{}, err
	}
	defer func() { _ = unix.Close(fd) }()
	// The umask may have narrowed it further, never widened it; make it exactly 0700.
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return ident{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return ident{}, err
	}
	return identOf(&st), nil
}

// ensurePrivateDirAt opens name inside dirFd, creating it 0700 when absent; an existing one must be
// a private directory of this user's.
func ensurePrivateDirAt(dirFd int, name, display string) (int, error) {
	if err := unix.Mkdirat(dirFd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("%s: cannot create: %w", display, err)
	}
	fd, err := openDirAt(dirFd, name)
	if err != nil {
		return -1, fmt.Errorf("%s: cannot open (a symlink or not a directory?): %w", display, err)
	}
	if _, err := requireTrustedDir(fd, display, true); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}
