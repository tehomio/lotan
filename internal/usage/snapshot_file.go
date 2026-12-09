package usage

import (
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// SnapshotFileName is the snapshot's name inside the private Shachar home.
const SnapshotFileName = "usage.json"

// ErrSnapshotNotDurable reports that the complete replacement was renamed into
// place but a later directory fsync failed. The new bytes are published and are
// not rolled back; the writer must not treat the publication as durable. It is
// an ErrSnapshotIO.
var ErrSnapshotNotDurable = errors.Join(ErrSnapshotIO, errors.New("usage: snapshot replaced but not made durable"))

// ReadSnapshot reads and decodes the published snapshot of shacharHome, the
// absolute ~/.shachar directory resolved by the home layout. The directory must
// be a same-user 0700 real directory and usage.json a same-user 0600 regular
// file reached without a symlink; nothing is created, repaired or read through
// the working directory, agent directory, state directory or environment. The
// returned Snapshot is zero on every error, and every error is one of the
// snapshot sentinels.
func ReadSnapshot(shacharHome string, now time.Time) (Snapshot, error) {
	dir, err := fspath.OpenPrivateDir(shacharHome, false)
	if err != nil {
		return Snapshot{}, classifyFileError(err)
	}
	_ = dir.Close()
	f, err := fspath.OpenPrivateRegular(filepath.Join(shacharHome, SnapshotFileName))
	if err != nil {
		return Snapshot{}, classifyFileError(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Snapshot{}, ErrSnapshotIO
	}
	if info.Size() > MaxSnapshotBytes {
		return Snapshot{}, ErrSnapshotInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxSnapshotBytes+1))
	if err != nil {
		return Snapshot{}, ErrSnapshotIO
	}
	return DecodeSnapshot(raw, now)
}

func classifyFileError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrSnapshotMissing
	case errors.Is(err, fspath.ErrUnsafePrivatePath), errors.Is(err, fspath.ErrOutsidePrivateRoot):
		return ErrSnapshotUnsafe
	default:
		return ErrSnapshotIO
	}
}

// WriteSnapshot validates s against now and atomically replaces the published
// snapshot of shacharHome: a unique 0600 temp file in the same directory is
// written completely, fsynced and renamed over usage.json, then the directory
// is fsynced. The private directory is created 0700 when missing; an untrusted
// owner, mode or link is refused and never repaired. A failure before the
// rename leaves the previous bytes in place and removes the temp file. A
// directory fsync failure after the rename is ErrSnapshotNotDurable and does not
// undo the replacement.
func WriteSnapshot(shacharHome string, s Snapshot, now time.Time) error {
	if err := validateSnapshot(s, now); err != nil {
		return err
	}
	return withSnapshotPublication(shacharHome, now, func(previous Snapshot, readErr error) error {
		if readErr == nil && s.Antigravity == nil {
			s.Antigravity = previous.Antigravity
		}
		return writeSnapshot(shacharHome, s, maxTime(now, time.Now()), fspath.WriteOptions{})
	})
}

// PublishAgy updates just the optional quota section. It never advances a Pi
// generation or resolves Pi credentials. A scheduler does not use this cache
// for admission: it cannot prove that it belongs to the current CLI login.
func PublishAgy(shacharHome string, sample AgySample, now time.Time) error {
	return withSnapshotPublication(shacharHome, now, func(s Snapshot, err error) error {
		if errors.Is(err, ErrSnapshotMissing) {
			s = Snapshot{PublishedAt: now, Rotations: [2]RotationObservation{
				{Provider: Anthropic, Members: []Observation{}}, {Provider: Codex, Members: []Observation{}},
			}}
		} else if err != nil {
			return err
		}
		if s.Antigravity != nil && s.Antigravity.SampledAtMs > sample.SampledAtMs {
			return nil
		}
		s.Antigravity = &sample
		return writeSnapshot(shacharHome, s, maxTime(now, time.Now()), fspath.WriteOptions{})
	})
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func withSnapshotPublication(home string, now time.Time, update func(Snapshot, error) error) error {
	dir, err := fspath.OpenPrivateDir(home, true)
	if err != nil {
		return classifyFileError(err)
	}
	defer func() { _ = dir.Close() }()
	// Lock the stable private directory, not the replaceable snapshot inode.
	// No sampling or provider I/O is performed under the lock.
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		return ErrSnapshotIO
	}
	prev, err := ReadSnapshot(home, maxTime(now, time.Now()))
	return update(prev, err)
}

func writeSnapshot(shacharHome string, s Snapshot, now time.Time, o fspath.WriteOptions) error {
	raw, err := EncodeSnapshot(s, now)
	if err != nil {
		return err
	}
	dir, err := fspath.OpenPrivateDir(shacharHome, true)
	if err != nil {
		return classifyFileError(err)
	}
	defer func() { _ = dir.Close() }()
	o.Perm = 0o600
	o.Temp = fspath.TempName{Infix: ".tmp-"}
	inner := o.DirFsync
	if inner == nil {
		inner = unix.Fsync
	}
	renamed := false
	o.DirFsync = func(fd int) error {
		renamed = true
		return inner(fd)
	}
	if err := fspath.WriteFileAt(int(dir.Fd()), SnapshotFileName, raw, o); err != nil {
		if renamed {
			return ErrSnapshotNotDurable
		}
		return ErrSnapshotIO
	}
	return nil
}
