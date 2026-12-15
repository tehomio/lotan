package install

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	legacyLotanPath   = ".shachar/harness/pi/extensions/tevel-telemetry"
	legacyLotanDigest = "85518ea8f1f5d4528c271e3cb8d22609083b78b422cb078f989e281a6d29707c"
	legacyLotanSize   = 494020
	legacyRecoverable = "approved legacy bundle; recoverable retirement required"
	legacyConflict    = "legacy conflict; stopped-session manual backup or relocation required"
)

type legacyState int

const (
	legacyAbsent legacyState = iota
	legacyApproved
	legacyUnsafe
	legacyAncestorUnsafe
)

// lotanPrefix and lotanCorePrefix are the payload prefixes of the user-scope
// Lotan bundle under the legacy and the .lotan/ core directory.
const (
	lotanPrefix     = ".shachar/harness/pi/extensions/lotan/"
	lotanCorePrefix = ".lotan/harness/pi/extensions/lotan/"
)

// isLotanEntry reports whether payload path p is part of the Lotan bundle, in
// either core directory.
func isLotanEntry(p string) bool {
	return strings.HasPrefix(p, lotanPrefix) || strings.HasPrefix(p, lotanCorePrefix)
}

// maxRetiredTxns bounds how many retirement transactions are examined.
const maxRetiredTxns = 256

// writableByOthers reports whether the object can be modified by a principal
// other than its owner: any other-write bit, or a group-write bit on a group
// that is not the caller's own primary group (the private group of a user-private
// group setup, where umask 002 makes every directory group-writable). Retirement
// only ever applies to an object nobody else can change.
func writableByOthers(st *unix.Stat_t) bool {
	mode := uint32(st.Mode) //nolint:unconvert // uint16 on darwin
	return mode&0o002 != 0 || (mode&0o020 != 0 && st.Gid != uint32(os.Getegid()))
}

// openDestNoFollow opens the resolved destination path without creating or
// following anything: every component is opened relative to its parent with
// O_NOFOLLOW, starting at "/". Each is a path-only descriptor where the platform
// has one, so a search-only directory on the way (or the destination itself) can
// be passed through without read permission, as the pathname walk always could.
// Only walkOK returns a descriptor.
func openDestNoFollow(path string) (int, walkResult, error) {
	if !filepath.IsAbs(path) {
		return -1, walkNotDir, nil
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, 0, err
	}
	for _, c := range strings.Split(strings.TrimPrefix(filepath.Clean(path), "/"), "/") {
		if c == "" {
			continue
		}
		next, err := unix.Openat(fd, c, openPathFlag|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			kind, ferr := openDirFailure(fd, c, err)
			_ = unix.Close(fd)
			switch {
			case ferr != nil:
				return -1, 0, ferr
			case kind == dirAbsent:
				return -1, walkAbsent, nil
			case kind == dirSymlink:
				return -1, walkSymlink, nil
			case kind == dirNotDir:
				return -1, walkNotDir, nil
			}
			return -1, 0, err
		}
		_ = unix.Close(fd)
		fd = next
	}
	return fd, walkOK, nil
}

// sameDir reports whether the resolved path still names the directory fd holds,
// judged by a fresh no-follow walk. A path that is gone, replaced or behind a
// link is not the same directory.
func sameDir(path string, fd int) (bool, error) {
	live, result, err := openDestNoFollow(path)
	if err != nil || result != walkOK {
		return false, err
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(live) }()
	var a, b unix.Stat_t
	if err := unix.Fstat(live, &a); err != nil {
		return false, err
	}
	if err := unix.Fstat(fd, &b); err != nil {
		return false, err
	}
	return a.Dev == b.Dev && a.Ino == b.Ino, nil
}

// classifyLegacyLotan inspects only the old managed root below the resolved Pi
// destination. The destination is opened by a read-only no-follow walk and the
// legacy root is judged relative to that descriptor; a link or non-directory on
// the way is an unsafe path, never something inspected through.
func classifyLegacyLotan(pi string) (legacyState, error) {
	if pi == "" {
		return legacyAbsent, nil
	}
	fd, result, err := openDestNoFollow(pi)
	if err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	switch result {
	case walkOK:
		// Closing a read-only handle is best-effort; it cannot change the completed operation.
		defer func() { _ = unix.Close(fd) }()
		return classifyLegacyLotanFD(fd)
	case walkAbsent:
		return legacyAbsent, nil
	}
	// A link or non-directory in the destination path blocks every Pi entry;
	// the write path refuses it by name. It is not evidence about the legacy root.
	return legacyAncestorUnsafe, nil
}

// classifyLegacyLotanFD is classifyLegacyLotan relative to an already opened
// Pi destination descriptor. It does not follow links below that descriptor and
// never reads an unbounded file. An approved bundle that another principal could
// modify, or an earlier retirement that was not verified, is unsafe: the first
// is not retired automatically and the second must be resolved by hand.
func classifyLegacyLotanFD(pi int) (legacyState, error) {
	ext, kind, err := openDirNoFollow(pi, "extensions")
	if err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	state := legacyAbsent
	switch kind {
	case dirAbsent:
	case dirDirectory:
		state, err = classifyLegacyAt(ext, "tevel-telemetry")
		if err == nil && state == legacyApproved && !retirementSafe(pi, ext) {
			state = legacyUnsafe
		}
		_ = unix.Close(ext)
		if err != nil {
			return legacyAbsent, err
		}
	default:
		// The shared ancestor blocks both paths; it is not evidence that the
		// legacy root exists. The payload entry reports the unsafe path.
		return legacyAncestorUnsafe, nil
	}
	if state == legacyAbsent || state == legacyApproved {
		bad, err := unverifiedRetirement(pi)
		if err != nil {
			return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
		}
		if bad {
			return legacyUnsafe, nil
		}
	}
	return state, nil
}

// retirementSafe reports whether the Pi destination and its extensions
// directory belong to this user and cannot be modified by anyone else.
func retirementSafe(pi, ext int) bool {
	for _, fd := range []int{pi, ext} {
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || writableByOthers(&st) {
			return false
		}
	}
	return true
}

// unverifiedRetirement reports whether shachar-retired holds a retirement
// transaction whose result was never verified: a lotan-* directory that is not
// empty or exactly the approved bundle. Such a move may have displaced an
// unapproved directory out of discovery, so it stays a refusal on every retry.
func unverifiedRetirement(pi int) (bool, error) {
	fd, kind, err := openDirNoFollow(pi, "shachar-retired")
	if err != nil || kind != dirDirectory {
		return false, err
	}
	dir := os.NewFile(uintptr(fd), "shachar-retired")
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(maxRetiredTxns + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if len(names) > maxRetiredTxns {
		return true, nil
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "lotan-") {
			continue
		}
		txn, kind, err := openDirNoFollow(fd, name)
		if err != nil {
			return false, err
		}
		if kind != dirDirectory {
			continue
		}
		bad, err := txnUnverified(txn)
		_ = unix.Close(txn)
		if err != nil || bad {
			return bad, err
		}
	}
	return false, nil
}

func txnUnverified(txn int) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(txn, &st); err != nil {
		return false, err
	}
	if st.Uid != uint32(os.Geteuid()) {
		return true, nil
	}
	dup, err := unix.Dup(txn)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(dup), "shachar-retired transaction")
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if len(names) == 0 {
		return false, nil
	}
	if len(names) != 1 || names[0] != "tevel-telemetry" {
		return true, nil
	}
	state, err := classifyLegacyAt(txn, "tevel-telemetry")
	return state != legacyApproved, err
}

func classifyLegacyAt(parent int, name string) (legacyState, error) {
	fd, kind, err := openDirNoFollow(parent, name)
	if err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if kind == dirAbsent {
		return legacyAbsent, nil
	}
	if kind != dirDirectory {
		return legacyUnsafe, nil
	}
	dir := os.NewFile(uintptr(fd), legacyLotanPath)
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = dir.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if st.Uid != uint32(os.Geteuid()) || writableByOthers(&st) {
		return legacyUnsafe, nil
	}
	items, err := dir.ReadDir(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if len(items) != 1 || items[0].Name() != "index.js" {
		return legacyUnsafe, nil
	}
	return classifyLegacyIndex(fd, st)
}

func classifyLegacyIndex(fd int, st unix.Stat_t) (legacyState, error) {
	if err := unix.Fstatat(fd, "index.js", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if absent(err) {
			return legacyUnsafe, nil
		}
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) || writableByOthers(&st) || st.Size != legacyLotanSize {
		return legacyUnsafe, nil
	}
	filefd, err := unix.Openat(fd, "index.js", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) || absent(err) {
		return legacyUnsafe, nil
	}
	if err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	f := os.NewFile(uintptr(filefd), legacyLotanPath+"/index.js")
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = f.Close() }()
	var opened unix.Stat_t
	if err := unix.Fstat(filefd, &opened); err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFREG || opened.Uid != uint32(os.Geteuid()) || writableByOthers(&opened) || opened.Size != legacyLotanSize || opened.Ino != st.Ino || opened.Dev != st.Dev {
		return legacyUnsafe, nil
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, legacyLotanSize+1))
	if err != nil {
		return legacyAbsent, fmt.Errorf("%s: %w", legacyLotanPath, err)
	}
	if n != legacyLotanSize || hex.EncodeToString(h.Sum(nil)) != legacyLotanDigest {
		return legacyUnsafe, nil
	}
	return legacyApproved, nil
}
