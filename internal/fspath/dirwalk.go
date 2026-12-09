package fspath

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrInvalidName is returned (wrapped) by OpenChildDir and WriteFileAt for a name that is not a
// single path component: "", ".", "..", or anything containing "/". O_NOFOLLOW covers only the
// last component of a path, so a multi-component name would follow links in its leading
// components and the descriptor-relative guarantee would not hold.
var ErrInvalidName = errors.New("fspath: name is not a single path component")

// checkName returns a wrapped ErrInvalidName unless name is a single path component.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

// permMask is the permission bits WriteFileAt honours from WriteOptions.Perm; setuid, setgid and
// sticky are dropped.
const permMask = 0o777

// ChildKind names what a refused walk component is.
type ChildKind int

const (
	// ChildSymlink is a symbolic link.
	ChildSymlink ChildKind = iota + 1
	// ChildNotDir is any other non-directory.
	ChildNotDir
	// ChildChanged is a component that was a directory at the stat but whose no-follow open
	// then failed, and that a re-stat shows is gone, unreadable, or a directory again.
	ChildChanged
)

// RefusedError reports that OpenChildDir would not open a component because it is (or, swapped
// mid-open, became) Kind rather than a directory, or (ChildChanged) because it changed between its
// stat and its open. It carries no path: callers word their own refusal.
type RefusedError struct{ Kind ChildKind }

func (e *RefusedError) Error() string {
	switch e.Kind {
	case ChildSymlink:
		return "fspath: component is a symbolic link"
	case ChildChanged:
		return "fspath: component changed during the walk"
	default:
		return "fspath: component is not a directory"
	}
}

// OpError is a system-call failure in OpenChildDir. Op is "create", "stat" or "open".
type OpError struct {
	Op  string
	Err error
}

func (e *OpError) Error() string { return e.Op + ": " + e.Err.Error() }

// Unwrap returns the underlying system-call error.
func (e *OpError) Unwrap() error { return e.Err }

// ChildDirOptions configures OpenChildDir.
type ChildDirOptions struct {
	// Mode is the permission bits a missing child is created with (subject to umask).
	Mode uint32
	// Access is the open access flag: unix.O_RDONLY, or unix.O_PATH on Linux.
	// O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC are always added.
	Access int
	// OpenAt replaces unix.Openat when non-nil.
	OpenAt func(dirFd int, name string, flags int, mode uint32) (int, error)
}

// TempName shapes WriteFileAt's temp file name: "." + name + Infix + 16 lowercase hex digits + Suffix.
type TempName struct{ Infix, Suffix string }

// WriteOptions configures WriteFileAt.
type WriteOptions struct {
	// Perm is the mode the temp file is created with and then Fchmod-ed to exactly, after masking
	// to 0o777 (setuid, setgid and sticky bits are never set).
	Perm uint32
	// Temp shapes the temp file name.
	Temp TempName
	// Write replaces unix.Write when non-nil.
	Write func(fd int, b []byte) (int, error)
	// Fsync replaces unix.Fsync for the temp file when non-nil.
	Fsync func(fd int) error
	// DirFsync replaces unix.Fsync for the directory sync after the rename when non-nil.
	DirFsync func(fd int) error
}

// classify returns nil for a directory mode and a *RefusedError otherwise.
func classify(mode uint32) error {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return nil
	case unix.S_IFLNK:
		return &RefusedError{Kind: ChildSymlink}
	default:
		return &RefusedError{Kind: ChildNotDir}
	}
}

// OpenChildDir opens directory name inside dirFd without following a link, creating it with o.Mode
// when missing. name must be a single path component; any other name yields a wrapped
// ErrInvalidName before any system call. On any error no descriptor is returned and none leaks;
// the caller keeps ownership of dirFd. A component that is not a directory yields *RefusedError;
// a system-call failure yields *OpError.
func OpenChildDir(dirFd int, name string, o ChildDirOptions) (int, error) {
	if err := checkName(name); err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := statOrCreateChild(dirFd, name, o.Mode, &st); err != nil {
		return -1, err
	}
	if r := classify(uint32(st.Mode)); r != nil {
		return -1, r
	}
	openAt := o.OpenAt
	if openAt == nil {
		openAt = unix.Openat
	}
	fd, err := openAt(dirFd, name, o.Access|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, swappedChildRefusal(dirFd, name)
		}
		return -1, &OpError{Op: "open", Err: err}
	}
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, &OpError{Op: "stat", Err: err}
	}
	if r := classify(uint32(st.Mode)); r != nil {
		_ = unix.Close(fd)
		return -1, r
	}
	return fd, nil
}

// statOrCreateChild lstat-s name in dirFd into st, creating it with mode when missing (an
// already-existing name from a racing creator is tolerated). Failures are *OpError.
func statOrCreateChild(dirFd int, name string, mode uint32, st *unix.Stat_t) error {
	err := unix.Fstatat(dirFd, name, st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		if merr := unix.Mkdirat(dirFd, name, mode); merr != nil && !errors.Is(merr, unix.EEXIST) {
			return &OpError{Op: "create", Err: merr}
		}
		err = unix.Fstatat(dirFd, name, st, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return &OpError{Op: "stat", Err: err}
	}
	return nil
}

// swappedChildRefusal reports the refusal for a component whose no-follow directory open failed
// with ELOOP or ENOTDIR after it was stat-ed as a directory. Which errno a link yields at such an
// open depends on the platform and flags (verified on Linux: O_DIRECTORY|O_NOFOLLOW gives
// ENOTDIR for a symlink, with or without O_PATH), so the component is re-stat-ed and named for
// what it now is; if it is gone, cannot be stat-ed, or is a directory again, it is reported as
// changed.
func swappedChildRefusal(dirFd int, name string) error {
	var st unix.Stat_t
	if unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
		if r := classify(uint32(st.Mode)); r != nil {
			return r
		}
	}
	return &RefusedError{Kind: ChildChanged}
}

// writeAll writes all of b to fd (write nil means unix.Write). It retries EINTR, advances over
// short writes, and refuses a write that makes no progress with io.ErrShortWrite.
func writeAll(fd int, b []byte, write func(int, []byte) (int, error)) error {
	if write == nil {
		write = func(fd int, b []byte) (int, error) { return unix.Write(fd, b) }
	}
	for len(b) > 0 {
		n, err := write(fd, b)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// WriteFileAt atomically replaces name in dirFd with content: it writes an exclusive temp file in
// dirFd, fsyncs it, and renames it within dirFd, so a reader never sees a partial file. The temp
// file is removed on any failure after it is created. Errors after the temp name is drawn are
// returned unwrapped (raw errno or io.ErrShortWrite). After the rename it fsyncs dirFd's directory
// (see syncDir); an fsync error there is returned although the new content is already in place.
// name must be a single path component; any other name yields a wrapped ErrInvalidName before
// any system call. o.Perm is masked to 0o777.
func WriteFileAt(dirFd int, name string, content []byte, o WriteOptions) (err error) {
	if err := checkName(name); err != nil {
		return err
	}
	perm := o.Perm & permMask
	var rnd [8]byte
	if _, rerr := rand.Read(rnd[:]); rerr != nil {
		return fmt.Errorf("fspath: temp name: %w", rerr)
	}
	tmp := "." + name + o.Temp.Infix + hex.EncodeToString(rnd[:]) + o.Temp.Suffix
	fd, err := unix.Openat(dirFd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
	if err != nil {
		return err
	}
	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = unix.Close(fd)
		}
		if err != nil && !renamed {
			_ = unix.Unlinkat(dirFd, tmp, 0)
		}
	}()
	// The create's mode was masked by the umask; Fchmod sets perm exactly.
	if err = unix.Fchmod(fd, perm); err != nil {
		return err
	}
	if err = writeAll(fd, content, o.Write); err != nil {
		return err
	}
	fsync := o.Fsync
	if fsync == nil {
		fsync = unix.Fsync
	}
	if err = fsync(fd); err != nil {
		return err
	}
	closed = true
	if err = unix.Close(fd); err != nil {
		return err
	}
	if err = unix.Renameat(dirFd, tmp, dirFd, name); err != nil {
		return err
	}
	renamed = true
	return syncDir(dirFd, o.DirFsync)
}

// syncDir fsyncs the directory dirFd refers to, through a fresh read-only descriptor for "." in it
// (dirFd may be an O_PATH descriptor, which fsync refuses). It returns nil without syncing when
// that open fails, and ignores EINVAL and ENOTSUP from fsync (a filesystem without directory
// sync). Whether a successful fsync makes the rename durable is the filesystem's guarantee, not
// this function's.
func syncDir(dirFd int, fsync func(int) error) error {
	if fsync == nil {
		fsync = unix.Fsync
	}
	fd, err := unix.Openat(dirFd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = unix.Close(fd) }()
	if err := fsync(fd); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	return nil
}
