package fspath

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// AppDirName is the directory under the user's home that holds everything the
// scheduler owns outside a repository: per-repository config and state, the
// user-wide usage snapshot, its lease and the migration journals.
// LegacyAppDirName is the pre-Lotan name of the same directory, still honoured
// while ~/.lotan does not exist (ActivePrivateRoot).
const (
	AppDirName       = ".lotan"
	LegacyAppDirName = ".shachar"
)

// ErrOutsidePrivateRoot reports a path that is not inside the canonical
// <home>/.lotan or legacy <home>/.shachar subtree, the only trees the private helpers will touch.
var ErrOutsidePrivateRoot = errors.New("fspath: path is outside the private home subtree")

// ErrUnsafePrivatePath reports a component of the private subtree that is a symlink, not owned by
// this user, a hardlinked or special file, or has broader permissions than a private path may.
// The message names the path and the reason, never file contents.
var ErrUnsafePrivatePath = errors.New("fspath: unsafe private path")

// dirOwnerUID and fileOwnerUID are the owners every directory, respectively file, of the private
// subtree (and the home directory above it) must have. Variables, and two of them, so a test can
// stand in a foreign owner for exactly one kind of object without root: with trusted parents the
// file-owner check is reached on its own.
var (
	dirOwnerUID  = os.Geteuid
	fileOwnerUID = os.Geteuid
)

// legacyRootWarning is where ActivePrivateRoot reports, once per process, that it fell back to the
// legacy ~/.shachar. A variable so a test can capture it.
var (
	legacyRootWarning     io.Writer = os.Stderr
	legacyRootWarningOnce sync.Once
)

// canonicalHome is the user's home as ExpandUser sees it, with symlinks in its existing prefix
// resolved.
func canonicalHome() (string, error) {
	home, ok := ExpandUser("~")
	if !ok || !filepath.IsAbs(home) {
		return "", errors.New("fspath: the user's home directory is unavailable or not absolute")
	}
	canonical, err := ResolvePrefix(home)
	if err != nil {
		return "", fmt.Errorf("fspath: resolve home directory: %w", err)
	}
	return canonical, nil
}

// PrivateRootUnder returns the private root ActivePrivateRoot selects under home, an already
// canonical home directory, and whether it is the legacy <home>/.shachar. It only lstats, so a
// symlink, file or unreadable entry at <home>/.lotan still selects <home>/.lotan, where the
// private helpers then refuse it (O_NOFOLLOW): a planted ~/.lotan never silently diverts to
// ~/.shachar. <home>/.shachar is selected only when <home>/.lotan is absent (ENOENT) and
// <home>/.shachar exists in any form; with neither present the answer is <home>/.lotan. The
// legacy selection warns once per process on stderr.
func PrivateRootUnder(home string) (root string, legacy bool) {
	current := filepath.Join(home, AppDirName)
	if _, err := os.Lstat(current); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return current, false
	}
	old := filepath.Join(home, LegacyAppDirName)
	if _, err := os.Lstat(old); err != nil {
		return current, false
	}
	legacyRootWarningOnce.Do(func() {
		_, _ = fmt.Fprintln(legacyRootWarning,
			"lotan: warning: using legacy ~/.shachar; run 'lotan migrate-home' to move to ~/.lotan")
	})
	return old, true
}

// ActivePrivateRoot returns the private root of this user (it need not exist): the canonical
// <home>/.lotan, or the legacy <home>/.shachar while only that exists (legacy=true; see
// PrivateRootUnder). The home is the user's home as ExpandUser sees it, with symlinks in its
// existing prefix resolved. It is read-only.
func ActivePrivateRoot() (path string, legacy bool, err error) {
	home, err := canonicalHome()
	if err != nil {
		return "", false, err
	}
	path, legacy = PrivateRootUnder(home)
	return path, legacy, nil
}

// PrivateRoot returns ActivePrivateRoot's path.
func PrivateRoot() (string, error) {
	path, _, err := ActivePrivateRoot()
	return path, err
}

func unsafef(path, format string, a ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrUnsafePrivatePath, path, fmt.Sprintf(format, a...))
}

// splitPrivate returns the canonical private root path lies under — <home>/.lotan or the legacy
// <home>/.shachar, whichever path names; both get the same checks — and path's components below
// it ("" components excluded). The root itself yields no components.
func splitPrivate(path string) (root string, parts []string, err error) {
	home, err := canonicalHome()
	if err != nil {
		return "", nil, err
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return "", nil, fmt.Errorf("%w: %s", ErrOutsidePrivateRoot, path)
	}
	for _, name := range []string{AppDirName, LegacyAppDirName} {
		root = filepath.Join(home, name)
		rel, rerr := filepath.Rel(root, clean)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if rel == "." {
			return root, nil, nil
		}
		return root, strings.Split(rel, string(filepath.Separator)), nil
	}
	return "", nil, fmt.Errorf("%w: %s", ErrOutsidePrivateRoot, path)
}

// openDirNoFollow opens name inside dirFd as a directory without following a link, creating it
// 0700 first when create is set.
func openDirNoFollow(dirFd int, name, display string, create bool) (int, error) {
	if create {
		if err := unix.Mkdirat(dirFd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, fmt.Errorf("fspath: create %s: %w", display, err)
		}
	}
	fd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
			return -1, fmt.Errorf("fspath: %s: %w", display, fs.ErrNotExist)
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
			return -1, unsafef(display, "not a directory, or a symbolic link")
		}
		return -1, fmt.Errorf("fspath: open %s: %w", display, err)
	}
	return fd, nil
}

// checkDir validates the directory fd refers to. Every component below the root must be private
// (owner-only); the root and the home are ancestors and need only be owned and not writable by
// group or others, so the installer's 0755 root is accepted. A destination must be private.
func checkDir(fd int, display string, private bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("fspath: stat %s: %w", display, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unsafef(display, "not a directory")
	}
	if int(st.Uid) != dirOwnerUID() {
		return unsafef(display, "owned by another user")
	}
	mode := st.Mode & 0o777
	if private && mode&0o077 != 0 {
		return unsafef(display, "mode %04o is broader than owner-only; run `chmod 700 %s` after checking its contents", mode, display)
	}
	// An ancestor (the home directory, an installer-made private root) must not be writable by group
	// or others. Group membership is deliberately not inspected: a local group file cannot show
	// the members a directory service adds, so a group-writable directory is untrusted whoever
	// is in the group.
	if !private && mode&0o022 != 0 {
		return unsafef(display, "mode %04o is writable by group or others", mode)
	}
	return nil
}

// walkPrivate opens the directory that contains path's last component (or, with self, path
// itself), validating every app-owned component and creating missing ones 0700 when create is set.
// The returned descriptor belongs to the caller.
func walkPrivate(path string, create, self bool) (fd int, name string, err error) {
	root, parts, err := splitPrivate(path)
	if err != nil {
		return -1, "", err
	}
	if !self {
		if len(parts) == 0 {
			return -1, "", fmt.Errorf("%w: %s is the private root, not a file", ErrOutsidePrivateRoot, path)
		}
		name = parts[len(parts)-1]
		parts = parts[:len(parts)-1]
	}
	home := filepath.Dir(root)
	cur, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", fmt.Errorf("fspath: open home directory %s: %w", home, err)
	}
	// The home directory controls the private-root entry itself: whoever can write to it can rename
	// or replace that entry, whatever the modes below it. Validate the opened descriptor before
	// traversing or creating anything, so an unsafe home is refused even when the private root is absent.
	if cerr := checkDir(cur, home, false); cerr != nil {
		_ = unix.Close(cur)
		return -1, "", cerr
	}
	// The root is the first component; everything after it is private.
	components := append([]string{filepath.Base(root)}, parts...)
	display := home
	for i, component := range components {
		display = filepath.Join(display, component)
		last := i == len(components)-1
		next, oerr := openDirNoFollow(cur, component, display, create)
		_ = unix.Close(cur)
		if oerr != nil {
			return -1, "", oerr
		}
		cur = next
		// Below the root everything must be private; the root itself only when it is the
		// destination of the walk.
		if cerr := checkDir(cur, display, i > 0 || (last && self)); cerr != nil {
			_ = unix.Close(cur)
			return -1, "", cerr
		}
	}
	return cur, name, nil
}

// EnsurePrivateDir makes path, a directory inside the private root (ActivePrivateRoot, or a path under the legacy <home>/.shachar), exist and be private: missing
// components are created 0700 with directory-relative no-follow calls, every existing component
// must be owned by this user and not a symlink, and path itself must be 0700.
//
// An existing private root from the installer may be 0755 as an ancestor of a deeper path.
// Asking for the root itself while it is broader than 0700 is refused with the chmod prerequisite
// in the message; the mode is never changed implicitly, and a symlinked, foreign or writable root
// is never repaired.
func EnsurePrivateDir(path string) error {
	fd, _, err := walkPrivate(path, true, true)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// OpenPrivateDir opens path, a directory inside the private root, as a verified private (0700,
// owner-owned, reached without a symlink) directory, for descriptor-relative work inside it. With
// create, missing components are created 0700 as EnsurePrivateDir does; without it a missing
// component is an error wrapping fs.ErrNotExist and nothing is created.
func OpenPrivateDir(path string, create bool) (*os.File, error) {
	fd, _, err := walkPrivate(path, create, true)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// checkFile validates the file fd refers to: regular, a single link, owned by this user, 0600.
func checkFile(fd int, display string) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("fspath: stat %s: %w", display, err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return unsafef(display, "not a regular file")
	case st.Nlink != 1:
		return unsafef(display, "has %d hard links", st.Nlink)
	case int(st.Uid) != fileOwnerUID():
		return unsafef(display, "owned by another user")
	case st.Mode&0o777 != 0o600:
		return unsafef(display, "mode %04o is not 0600", st.Mode&0o777)
	}
	return nil
}

// OpenPrivateRegular opens, read-only, the existing private regular file at path inside
// the private root. Every component is opened directory-relative with no-follow and checked, and the
// opened object is fstat-ed: it must be a regular, single-link, owner-owned 0600 file. A missing
// file or parent returns an error wrapping fs.ErrNotExist; nothing is created.
func OpenPrivateRegular(path string) (*os.File, error) {
	return openPrivateFile(path, false)
}

// CreatePrivateRegular is OpenPrivateRegular for a file that may not exist yet: missing parent
// directories are created 0700 and a missing file 0600 from the start, and it is opened read-write.
// An existing file is validated, never repaired.
func CreatePrivateRegular(path string) (*os.File, error) {
	return openPrivateFile(path, true)
}

func openPrivateFile(path string, create bool) (*os.File, error) {
	dirFd, name, err := walkPrivate(path, create, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFd) }()
	flags := unix.O_RDONLY
	if create {
		flags = unix.O_RDWR | unix.O_CREAT
	}
	// O_NONBLOCK so a FIFO planted at the name cannot hang the open; cleared below once the
	// object is known to be a regular file.
	fd, err := unix.Openat(dirFd, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil, fmt.Errorf("fspath: %s: %w", path, fs.ErrNotExist)
		case errors.Is(err, unix.ELOOP):
			return nil, unsafef(path, "a symbolic link")
		}
		return nil, fmt.Errorf("fspath: open %s: %w", path, err)
	}
	if err := checkFile(fd, path); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("fspath: open %s: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ErrAmbiguousCoreDir reports a checkout (or stealth core root) holding both the .lotan and the
// legacy .shachar core asset directory: which one the payload, tiers and adapters come from would
// be a guess.
var ErrAmbiguousCoreDir = errors.New("fspath: ambiguous core asset directory")

// CoreAssetDir returns the name of the core asset directory under root: AppDirName (".lotan"),
// which is also the answer when neither exists, or LegacyAppDirName (".shachar") while only that
// one exists. Both existing is refused with ErrAmbiguousCoreDir. It only lstats.
func CoreAssetDir(root string) (string, error) {
	_, cerr := os.Lstat(filepath.Join(root, AppDirName))
	current := cerr == nil || !errors.Is(cerr, fs.ErrNotExist)
	_, lerr := os.Lstat(filepath.Join(root, LegacyAppDirName))
	legacy := lerr == nil
	switch {
	case current && legacy:
		return "", fmt.Errorf("%w: %s holds both %s/ and %s/; remove %s/", ErrAmbiguousCoreDir,
			root, AppDirName, LegacyAppDirName, LegacyAppDirName)
	case legacy:
		return LegacyAppDirName, nil
	}
	return AppDirName, nil
}

// CoreAssetPath maps rel, a slash-separated path under the canonical (".lotan/...") or legacy
// (".shachar/...") core directory, onto the core directory CoreAssetDir selects under root. Any
// other rel is returned unchanged.
func CoreAssetPath(root, rel string) (string, error) {
	tail, ok := strings.CutPrefix(rel, AppDirName+"/")
	if !ok {
		tail, ok = strings.CutPrefix(rel, LegacyAppDirName+"/")
	}
	if !ok {
		return rel, nil
	}
	dir, err := CoreAssetDir(root)
	if err != nil {
		return "", err
	}
	return dir + "/" + tail, nil
}
