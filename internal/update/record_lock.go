package update

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The bounded reconcile-record lock: flockRecord takes a scope's record lock
// within RecordLockWait, and on timeout lockHolder names the holder from
// procfs, best-effort, for the *RecordLockBusyError.
//
// It deliberately stays package-local rather than sharing a helper with
// herdr's flockWithin (internal/herdr/freshstate.go): the two differ in fd
// type (raw fd vs *os.File), syscall package and error shape (a typed busy
// error carrying the holder vs a plain wrapped error), and a shared helper
// would add a cross-package module for a short poll loop.

// RecordLockWait bounds how long a recorded reconcile (init, update, the
// update --assets-only child, the loop's start reconcile) waits for one
// record lock before failing with a *RecordLockBusyError. The bound is per
// lock: a loop start reconciling two scopes waits up to this long on each.
// A var so tests can shrink it; never set concurrently with a reconcile.
var RecordLockWait = 10 * time.Second

// recordLockPoll is the interval between non-blocking lock attempts. A var
// so tests can widen it; never set concurrently with a reconcile.
var recordLockPoll = 20 * time.Millisecond

// procLocksMax caps the procDir/locks read; a real one is far smaller.
const procLocksMax = 1 << 20

// procCommMax caps the procDir/<pid>/comm read; the kernel's is 16 bytes.
const procCommMax = 64

// procDir is the procfs mount lockHolder reads; a var for tests.
var procDir = "/proc"

// ErrRecordLockBusy is what every *RecordLockBusyError unwraps to.
var ErrRecordLockBusy = errors.New("reconcile record lock busy")

// RecordLockBusyError: a record lock still held by another process after Wait.
type RecordLockBusyError struct {
	Path          string        // absolute lock-file path
	Wait          time.Duration // the budget that expired
	HolderPID     int           // 0 when not discoverable
	HolderCommand string        // "" when not discoverable
}

// Error names the holder as `by pid N ("comm")`, a bare `by pid N` when its
// command name is unreadable, and `(holder unknown)` when no procfs entry
// names it. The pid is read after the wait expired, so it may since have been
// reused: the hint says to check it, not to stop it outright.
func (e *RecordLockBusyError) Error() string {
	var holder string
	switch {
	case e.HolderPID > 0 && e.HolderCommand != "":
		holder = fmt.Sprintf("by pid %d (%q)", e.HolderPID, e.HolderCommand)
	case e.HolderPID > 0:
		holder = fmt.Sprintf("by pid %d", e.HolderPID)
	default:
		holder = "(holder unknown)"
	}
	return "reconcile record: lock " + e.Path + " still held after " + e.Wait.String() + " " + holder +
		"; another shachar init, update or loop start may be reconciling this scope: retry when it finishes, " +
		"or, if it seems wedged, check which process holds the lock before stopping it"
}

// Unwrap makes errors.Is(err, ErrRecordLockBusy) hold.
func (e *RecordLockBusyError) Unwrap() error { return ErrRecordLockBusy }

// flockRecord takes the exclusive flock on lockFd, polling a non-blocking
// attempt every recordLockPoll until wait has elapsed (wait <= 0: one attempt).
// Any error other than contention is returned wrapped, naming path, and is
// not a *RecordLockBusyError.
func flockRecord(lockFd int, path string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := unix.Flock(lockFd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("reconcile record: lock %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			pid, cmd := lockHolder(lockFd)
			return &RecordLockBusyError{Path: path, Wait: wait, HolderPID: pid, HolderCommand: cmd}
		}
		time.Sleep(recordLockPoll)
	}
}

// lockHolder reports, best-effort and never failing, the process holding the
// flock on lockFd's file according to procDir/locks (Linux), reading at most
// procLocksMax bytes of it. The pid is the one the kernel recorded for the
// lock, translated into the reader's pid namespace, so it can differ from the
// pid in the holder's own namespace. If the process that took the lock has
// exited while a child still holds the inherited fd, the kernel hides the
// entry and the result is (0, "").
func lockHolder(lockFd int) (pid int, command string) {
	var st unix.Stat_t
	if unix.Fstat(lockFd, &st) != nil {
		return 0, ""
	}
	dev := uint64(st.Dev) //nolint:unconvert // int32 on darwin, uint64 on linux
	devMajor, devMinor := uint64(unix.Major(dev)), uint64(unix.Minor(dev))
	ino := uint64(st.Ino)
	f, err := os.Open(filepath.Join(procDir, "locks"))
	if err != nil {
		return 0, ""
	}
	defer func() { _ = f.Close() }()
	buf, err := io.ReadAll(io.LimitReader(f, procLocksMax))
	if err != nil && len(buf) == 0 {
		return 0, ""
	}
	for _, line := range strings.Split(string(buf), "\n") {
		p, lm, ln, li, ok := parseFlockLine(line)
		if ok && lm == devMajor && ln == devMinor && li == ino {
			return p, procComm(p)
		}
	}
	return 0, ""
}

// parseFlockLine parses one procfs locks line. ok is false for anything but
// a FLOCK holder entry: waiters ("->"), other lock kinds, malformed lines and
// pid <= 0. MAJ and MIN are hex; the inode is decimal.
func parseFlockLine(line string) (pid int, maj, minor, ino uint64, ok bool) {
	fs := strings.Fields(line)
	if len(fs) < 6 || fs[1] != "FLOCK" {
		return 0, 0, 0, 0, false
	}
	p, err := strconv.Atoi(fs[4])
	if err != nil || p <= 0 {
		return 0, 0, 0, 0, false
	}
	id := strings.Split(fs[5], ":")
	if len(id) != 3 {
		return 0, 0, 0, 0, false
	}
	lm, err1 := strconv.ParseUint(id[0], 16, 32)
	ln, err2 := strconv.ParseUint(id[1], 16, 32)
	li, err3 := strconv.ParseUint(id[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, 0, false
	}
	return p, lm, ln, li, true
}

// procComm is pid's command name from procDir/<pid>/comm, at most procCommMax
// bytes, "" on error.
func procComm(pid int) string {
	cf, err := os.Open(filepath.Join(procDir, strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	defer func() { _ = cf.Close() }()
	var comm [procCommMax]byte
	n, _ := io.ReadFull(cf, comm[:])
	return strings.TrimSpace(string(comm[:n]))
}
