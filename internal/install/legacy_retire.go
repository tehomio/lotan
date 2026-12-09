package install

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// retireBeforeMove runs after the last pre-move identity recheck so a test can
// replace the source; nothing outside a test reassigns it.
var retireBeforeMove = func() {}

// markUnverified leaves a persistent, never-removed note in a transaction whose
// move could not be verified, so a retry refuses instead of treating the
// vanished source as a successful retirement. The moved object stays put.
func markUnverified(txn int) error {
	fd, err := unix.Openat(txn, "unverified", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	if err == nil {
		_ = unix.Close(fd)
	}
	return unix.Fsync(txn)
}

// retireLegacy preserves the approved directory in a private, non-discovery
// location. The caller holds the Pi destination lock throughout the transition;
// stable reports whether the Pi pathname still names the locked descriptor pi.
// Retirement is refused when another principal could modify the Pi destination,
// its extensions directory or the bundle, since a rename moves whatever sits at
// the name. A move that cannot be verified afterwards is never undone or
// deleted: it is marked so the next run refuses.
func retireLegacy(pi int, stable func() (bool, error)) (done bool, err error) {
	ext, kind, err := openDirNoFollow(pi, "extensions")
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(ext) }()
	if !retirementSafe(pi, ext) {
		return false, nil
	}
	if ok, err := stable(); err != nil || !ok {
		return false, err
	}
	state, err := classifyLegacyAt(ext, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var source unix.Stat_t
	if err := unix.Fstatat(ext, "tevel-telemetry", &source, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if err := unix.Mkdirat(pi, "shachar-retired", 0700); err != nil && err != unix.EEXIST {
		return false, err
	}
	retired, kind, err := openDirNoFollow(pi, "shachar-retired")
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(retired) }()
	var st unix.Stat_t
	if err := unix.Fstat(retired, &st); err != nil {
		return false, err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0777 != 0700 {
		return false, nil
	}
	if err := unix.Fsync(pi); err != nil {
		return false, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return false, err
	}
	name := "lotan-" + hex.EncodeToString(random[:])
	if err := unix.Mkdirat(retired, name, 0700); err != nil {
		return false, err
	}
	txn, kind, err := openDirNoFollow(retired, name)
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(txn) }()
	moved := false
	defer func() {
		if moved && !done {
			err = errors.Join(err, markUnverified(txn))
		}
	}()
	if err := unix.Fsync(retired); err != nil {
		return false, err
	}
	// Recheck content and identity immediately before the atomic move.
	state, err = classifyLegacyAt(ext, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var current unix.Stat_t
	if err := unix.Fstatat(ext, "tevel-telemetry", &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if source.Dev != current.Dev || source.Ino != current.Ino {
		return false, nil
	}
	retireBeforeMove()
	if ok, err := stable(); err != nil || !ok {
		return false, err
	}
	if err := renameNoReplace(ext, "tevel-telemetry", txn, "tevel-telemetry"); err != nil {
		return false, fmt.Errorf("retire %s: %w", legacyLotanPath, err)
	}
	moved = true
	if err := unix.Fsync(ext); err != nil {
		return false, err
	}
	if err := unix.Fsync(txn); err != nil {
		return false, err
	}
	return verifyRetiredLegacy(pi, ext, txn, source)
}

func verifyRetiredLegacy(pi, ext, txn int, source unix.Stat_t) (bool, error) {
	// A concurrent non-cooperating writer may have swapped the source; never
	// activate unless the saved object is still the one that was approved.
	var current unix.Stat_t
	if err := unix.Fstatat(txn, "tevel-telemetry", &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if source.Dev != current.Dev || source.Ino != current.Ino {
		return false, nil
	}
	state, err := classifyLegacyAt(txn, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var live unix.Stat_t
	if err := unix.Fstatat(pi, "extensions", &live, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(ext, &st); err != nil {
		return false, err
	}
	if live.Dev != st.Dev || live.Ino != st.Ino {
		return false, nil
	}
	state, err = classifyLegacyAt(ext, "tevel-telemetry")
	return state == legacyAbsent, err
}
