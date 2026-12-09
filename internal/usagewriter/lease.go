// Package usagewriter holds the user-wide usage-writer lease and its
// diagnostic record. The lease lets a single Shachar conductor sample
// subscription usage and replace the shared snapshot under ~/.shachar.
//
// The lease is an exclusive, non-blocking, close-on-exec flock on the fixed
// file ~/.shachar/usage.lock. It is never the snapshot's inode (that is
// replaced on every publication), never a repository, state directory or PID
// file, and the file's contents are never read, written, truncated or
// unlinked: holding the open descriptor IS the lease, and closing it —
// explicitly, by process exit or by a successful exec (the descriptor is
// close-on-exec) — releases it.
//
// Election is lease-first. A subscription-mode conductor that wins its local
// election calls Acquire; the holder is the writer. Every other conductor is a
// follower that calls Acquire again once per poll and takes over when the
// holder exits, so a contended or failed Acquire leaves no descriptor open.
// The writer records its repository key with WriteRecord in
// ~/.shachar/usage-writer, which ReadRecord reads without touching the lease.
// The record names the last holder (it can be stale) and decides no role.
package usagewriter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// LockFileName is the lease file's fixed name inside the private Shachar home.
const LockFileName = "usage.lock"

// The error categories Acquire returns. Each is a fixed sentinel: none embeds
// a path, a descriptor number or file contents.
var (
	// ErrContended reports that another open descriptor holds the lease.
	ErrContended = errors.New("usagewriter: the usage writer lease is held by another process")
	// ErrMissing reports that the private Shachar home does not exist. The
	// lease never creates it: the home resolver that precedes acquisition
	// establishes it.
	ErrMissing = errors.New("usagewriter: the private Shachar home is missing")
	// ErrUnsafe reports a home or lock file that is not a private, same-user
	// object reached without a symbolic link: a symlink, a foreign owner, a
	// broader mode, a non-regular or hard-linked lock file. Nothing is
	// repaired.
	ErrUnsafe = errors.New("usagewriter: the usage writer lease location is unsafe")
	// ErrUnavailable reports any other failure to open, check or lock.
	ErrUnavailable = errors.New("usagewriter: the usage writer lease cannot be opened or locked")
)

// euid is the owner the lock file must have; a variable so a test can stand
// in a foreign owner without privileges (and so a root test run still reaches
// the ownership refusal).
var euid = os.Geteuid

// Lease is a held usage-writer lease. Its only resource is the lock file's
// descriptor; the Lease must stay reachable for as long as the lease is meant
// to be held, since an unreachable *os.File is eventually finalized and its
// descriptor closed.
type Lease struct {
	mu sync.Mutex
	f  *os.File
}

// Acquire takes the usage-writer lease of homeRoot, the canonical private
// ~/.shachar directory the home layout resolved. The directory is opened
// without following a symbolic link and must be owned by this user and
// owner-only (fspath's private-directory walk, fstat-checked). The lock file is
// opened relative to it with O_CREAT|O_RDWR|O_CLOEXEC|O_NOFOLLOW|O_NONBLOCK at
// 0600 and must be a regular file owned by the effective user, exactly 0600,
// with a single link; then an exclusive non-blocking flock is taken.
//
// Acquire is safe to call repeatedly (followers call it once per poll): on
// every error path each descriptor it opened is closed before it returns.
//
// Contention is ErrContended. Every other failure is one of ErrMissing,
// ErrUnsafe or ErrUnavailable, after every descriptor opened on the way was
// closed. On success only the lock file's descriptor stays open.
func Acquire(homeRoot string) (*Lease, error) {
	dir, err := fspath.OpenPrivateDir(homeRoot, false)
	if err != nil {
		return nil, classifyHome(err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), LockFileName,
		unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, classifyOpen(err)
	}
	if err := checkLockFile(fd); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrContended
		}
		return nil, ErrUnavailable
	}
	return &Lease{f: os.NewFile(uintptr(fd), filepath.Join(homeRoot, LockFileName))}, nil
}

// Close releases the lease by closing its descriptor. It is idempotent: a
// second call (or a call on a nil Lease) does nothing and returns nil. The lock
// file is left in place, untouched.
func (l *Lease) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

// checkLockFile validates the opened lock file: a regular file owned by the
// effective user, exactly 0600 (no special bits), one link.
func checkLockFile(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return ErrUnavailable
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return ErrUnsafe
	case st.Nlink != 1:
		return ErrUnsafe
	case int(st.Uid) != euid():
		return ErrUnsafe
	case st.Mode&0o7777 != 0o600:
		return ErrUnsafe
	}
	return nil
}

// classifyHome maps an fspath private-directory error to a lease category.
func classifyHome(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrMissing
	case errors.Is(err, fspath.ErrUnsafePrivatePath), errors.Is(err, fspath.ErrOutsidePrivateRoot):
		return ErrUnsafe
	default:
		return ErrUnavailable
	}
}

// classifyOpen maps an openat error on the lock file to a lease category. An
// existing object this user may not open read-write is not a lock file it owns
// privately, so permission errors are ErrUnsafe like the other foreign shapes.
func classifyOpen(err error) error {
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO),
		errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return ErrUnsafe
	case errors.Is(err, unix.ENOENT):
		return ErrMissing
	default:
		return ErrUnavailable
	}
}
