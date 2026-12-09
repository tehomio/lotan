package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/install"
)

// withDeadline runs fn and fails the test if it has not returned within a
// generous bound, so a regression to a blocking lock cannot hang the suite.
func withDeadline(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("call did not return: lock acquisition appears to block")
	}
}

func shortLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := RecordLockWait
	RecordLockWait = d
	t.Cleanup(func() { RecordLockWait = old })
}

// holdLock takes tg's record lock on a raw fd (an *os.File's flock is released
// when the GC finalizes it) and returns the lock path and a release func.
func holdLock(t *testing.T, tg install.Target) (string, func()) {
	t.Helper()
	dir, err := RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, RecordName(tg)+".lock")
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("hold %s: %v", path, err)
	}
	closed := false
	release := func() {
		if !closed {
			closed = true
			_ = unix.Close(fd)
		}
	}
	t.Cleanup(release)
	return path, release
}

func TestReconcileRecordedFailsOnHeldScopeLock(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	edit()
	shortLockWait(t, 200*time.Millisecond)
	path, _ := holdLock(t, tg)
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	withDeadline(t, func() { _, err = ReconcileRecorded(tg, "1.2.0", entries) })
	var busy *RecordLockBusyError
	if !errors.Is(err, ErrRecordLockBusy) || !errors.As(err, &busy) {
		t.Fatalf("err = %v, want a busy error", err)
	}
	if busy.Path != path || busy.Wait != 200*time.Millisecond {
		t.Errorf("busy = %+v, want path %s wait 200ms", busy, path)
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "still held after") {
		t.Errorf("error text %q", err)
	}
	if runtime.GOOS == "linux" {
		if f, ferr := os.Open("/proc/locks"); ferr == nil {
			_ = f.Close()
			if busy.HolderPID != os.Getpid() {
				t.Errorf("HolderPID = %d, want %d", busy.HolderPID, os.Getpid())
			}
			if want := fmt.Sprintf("by pid %d", os.Getpid()); !strings.Contains(err.Error(), want) {
				t.Errorf("error text %q lacks %q", err, want)
			}
		}
	}
	if got := recorded(t, tg); got != "" {
		t.Errorf("recorded %q", got)
	}
	if readString(t, edited) != "deliberate local edit" {
		t.Error("held lock still let the reconcile write")
	}
}

func TestInstallRecordedFailsOnHeldScopeLock(t *testing.T) {
	isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	shortLockWait(t, 100*time.Millisecond)
	holdLock(t, tg)
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	var ierr error
	withDeadline(t, func() { _, ierr = InstallRecorded(tg, "1.2.0", entries) })
	if err := ierr; !errors.Is(err, ErrRecordLockBusy) {
		t.Fatalf("err = %v", err)
	}
	for _, e := range entries {
		if p := tg.Path(e.Path); p != "" {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s written: %v", p, err)
			}
		}
	}
	if got := recorded(t, tg); got != "" {
		t.Errorf("recorded %q", got)
	}
}

func TestStartReconcileReportsHeldLock(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	edit()
	shortLockWait(t, 200*time.Millisecond)
	path, release := holdLock(t, tg)
	w, calls, notes := startWatch(t, "1.2.0", tg)
	withDeadline(t, func() { w.Poll() })
	if *calls != 0 {
		t.Errorf("reconciles = %d", *calls)
	}
	if len(*notes) != 1 || !strings.Contains((*notes)[0], "failed") || !strings.Contains((*notes)[0], path) {
		t.Fatalf("notes = %q", *notes)
	}
	if got := recorded(t, tg); got != "" {
		t.Errorf("recorded %q", got)
	}
	release()
	if readString(t, edited) != "deliberate local edit" || recorded(t, tg) != "" {
		t.Error("state changed after release")
	}
}

func TestRecordLockAcquiredWhenReleasedWithinBudget(t *testing.T) {
	isolateState(t)
	tg, _, _ := editedInstall(t)
	shortLockWait(t, 10*time.Second)
	_, release := holdLock(t, tg)
	go func() {
		time.Sleep(100 * time.Millisecond)
		release()
	}()
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	var rerr error
	withDeadline(t, func() { _, rerr = ReconcileRecorded(tg, "1.2.0", entries) })
	if rerr != nil {
		t.Fatal(rerr)
	}
	if got := recorded(t, tg); got != "1.2.0" {
		t.Errorf("recorded %q", got)
	}
}

func TestLockHolderFromProcLocks(t *testing.T) {
	proc := t.TempDir()
	old := procDir
	procDir = proc
	t.Cleanup(func() { procDir = old })

	fd, err := unix.Open(filepath.Join(t.TempDir(), "x.lock"), unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	dev := uint64(st.Dev) //nolint:unconvert // int32 on darwin
	id := fmt.Sprintf("%02x:%02x:%d", unix.Major(dev), unix.Minor(dev), st.Ino)
	locks := fmt.Sprintf("1: -> FLOCK  ADVISORY  WRITE 1111 %s 0 EOF\n"+
		"2: FLOCK  ADVISORY  WRITE 2222 %02x:%02x:%d 0 EOF\n"+
		"3: FLOCK  ADVISORY  WRITE 4242 %s 0 EOF\n",
		id, unix.Major(dev), unix.Minor(dev), st.Ino+1, id)
	if err := os.WriteFile(filepath.Join(proc, "locks"), []byte(locks), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proc, "4242"), 0o700); err != nil {
		t.Fatal(err)
	}
	const comm = "evil\x1b[31m"
	if err := os.WriteFile(filepath.Join(proc, "4242", "comm"), []byte(comm+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, cmd := lockHolder(fd)
	if pid != 4242 || cmd != comm {
		t.Fatalf("lockHolder = %d %q", pid, cmd)
	}
	msg := (&RecordLockBusyError{Path: "/x.lock", Wait: time.Second, HolderPID: 4242, HolderCommand: comm}).Error()
	if !strings.Contains(msg, `by pid 4242 ("evil\x1b[31m")`) || strings.ContainsRune(msg, 0x1b) {
		t.Errorf("message %q", msg)
	}
	if m := (&RecordLockBusyError{Path: "/x", Wait: time.Second}).Error(); !strings.Contains(m, "(holder unknown)") {
		t.Errorf("message %q", m)
	}
	if m := (&RecordLockBusyError{Path: "/x", Wait: time.Second, HolderPID: 4242}).Error(); !strings.Contains(m, "by pid 4242;") {
		t.Errorf("message %q", m)
	}
	if !strings.Contains(msg, "check which process holds the lock before stopping it") || strings.Contains(msg, "stop the holder") {
		t.Errorf("message %q: the hint must say to check the holder, not stop it outright", msg)
	}
	if err := os.Remove(filepath.Join(proc, "locks")); err != nil {
		t.Fatal(err)
	}
	if pid, cmd := lockHolder(fd); pid != 0 || cmd != "" {
		t.Errorf("no locks file: %d %q", pid, cmd)
	}
}

func TestLockHolderRealProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc/locks")
	}
	if f, err := os.Open("/proc/locks"); err != nil {
		t.Skip("no /proc/locks")
	} else {
		_ = f.Close()
	}
	path := filepath.Join(t.TempDir(), "h.lock")
	fd1, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd1) })
	if err := unix.Flock(fd1, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	fd2, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd2) })
	if pid, _ := lockHolder(fd2); pid != os.Getpid() {
		t.Errorf("holder pid = %d, want %d", pid, os.Getpid())
	}
}

func TestParseFlockLine(t *testing.T) {
	cases := []struct {
		name         string
		line         string
		pid          int
		maj, mn, ino uint64
		ok           bool
	}{
		{"holder", "1: FLOCK  ADVISORY  WRITE 42 08:11:1234 0 EOF", 42, 8, 0x11, 1234, true},
		{"waiter", "1: -> FLOCK  ADVISORY  WRITE 42 08:11:1234 0 EOF", 0, 0, 0, 0, false},
		{"posix", "1: POSIX  ADVISORY  WRITE 42 08:11:1234 0 EOF", 0, 0, 0, 0, false},
		{"short", "1: FLOCK ADVISORY", 0, 0, 0, 0, false},
		{"zero pid", "1: FLOCK  ADVISORY  WRITE 0 08:11:1234 0 EOF", 0, 0, 0, 0, false},
		{"bad id", "1: FLOCK  ADVISORY  WRITE 42 08:11 0 EOF", 0, 0, 0, 0, false},
		{"bad inode", "1: FLOCK  ADVISORY  WRITE 42 08:11:zz 0 EOF", 0, 0, 0, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pid, maj, mn, ino, ok := parseFlockLine(c.line)
			if pid != c.pid || maj != c.maj || mn != c.mn || ino != c.ino || ok != c.ok {
				t.Fatalf("got %d %d %d %d %v", pid, maj, mn, ino, ok)
			}
		})
	}
}

// stubProc points procDir at an empty temp dir for the test and returns it.
func stubProc(t *testing.T) string {
	t.Helper()
	proc := t.TempDir()
	old := procDir
	procDir = proc
	t.Cleanup(func() { procDir = old })
	return proc
}

// lockFileID opens a fresh lock file and returns its fd and its procfs
// locks-line id ("MAJ:MIN:INODE").
func lockFileID(t *testing.T) (int, string) {
	t.Helper()
	fd, err := unix.Open(filepath.Join(t.TempDir(), "x.lock"), unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	dev := uint64(st.Dev) //nolint:unconvert // int32 on darwin
	return fd, fmt.Sprintf("%02x:%02x:%d", unix.Major(dev), unix.Minor(dev), st.Ino)
}

func TestFlockRecordNonContentionErrorIsNotBusy(t *testing.T) {
	// -1 is never a valid fd, so flock fails with EBADF rather than
	// contention (a just-closed fd number could be reused meanwhile).
	const path = "/state/scope.lock"
	var ferr error
	withDeadline(t, func() { ferr = flockRecord(-1, path, 10*time.Second) })
	if !errors.Is(ferr, unix.EBADF) {
		t.Fatalf("err = %v, want it to wrap EBADF", ferr)
	}
	if errors.Is(ferr, ErrRecordLockBusy) {
		t.Errorf("err = %v reads as busy", ferr)
	}
	var busy *RecordLockBusyError
	if errors.As(ferr, &busy) {
		t.Errorf("err = %v is a *RecordLockBusyError", ferr)
	}
	if !strings.Contains(ferr.Error(), path) {
		t.Errorf("err %q does not name %s", ferr, path)
	}
}

func TestFlockRecordNonPositiveWaitIsOneAttempt(t *testing.T) {
	stubProc(t)
	path := filepath.Join(t.TempDir(), "w.lock")
	holder, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(holder) })
	if err := unix.Flock(holder, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	// A second attempt would first sleep recordLockPoll; widened to an
	// hour, any retry trips withDeadline instead of a tight timing bound.
	oldPoll := recordLockPoll
	recordLockPoll = time.Hour
	t.Cleanup(func() { recordLockPoll = oldPoll })
	for _, wait := range []time.Duration{0, -time.Second} {
		var ferr error
		withDeadline(t, func() { ferr = flockRecord(fd, path, wait) })
		var busy *RecordLockBusyError
		if !errors.As(ferr, &busy) || busy.Wait != wait || busy.Path != path {
			t.Fatalf("wait %s: err = %v", wait, ferr)
		}
		if busy.HolderPID != 0 || !strings.Contains(ferr.Error(), "(holder unknown)") {
			t.Errorf("wait %s: holder with an empty procfs: %v", wait, ferr)
		}
	}
}

func TestLockHolderFstatFailure(t *testing.T) {
	proc := stubProc(t)
	fd, id := lockFileID(t)
	locks := fmt.Sprintf("1: FLOCK  ADVISORY  WRITE 4242 %s 0 EOF\n", id)
	if err := os.WriteFile(filepath.Join(proc, "locks"), []byte(locks), 0o600); err != nil {
		t.Fatal(err)
	}
	if pid, cmd := lockHolder(-1); pid != 0 || cmd != "" {
		t.Errorf("lockHolder(-1) = %d %q, want 0 \"\"", pid, cmd)
	}
	if pid, _ := lockHolder(fd); pid != 4242 {
		t.Errorf("control: lockHolder = %d, want 4242", pid)
	}
}

func TestLockHolderReadsAtMostProcLocksMax(t *testing.T) {
	proc := stubProc(t)
	fd, id := lockFileID(t)
	// The entry ends with the inode's last digit and no newline, so the
	// byte at offset procLocksMax-1 decides whether the inode reads whole.
	entry := "1: FLOCK  ADVISORY  WRITE 4242 " + id
	write := func(start int) {
		t.Helper()
		pad := strings.Repeat("#", start-1) + "\n"
		if err := os.WriteFile(filepath.Join(proc, "locks"), []byte(pad+entry), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(procLocksMax - len(entry))
	if pid, _ := lockHolder(fd); pid != 4242 {
		t.Errorf("entry ending at the cap: lockHolder = %d, want 4242", pid)
	}
	write(procLocksMax - len(entry) + 1)
	if pid, cmd := lockHolder(fd); pid != 0 || cmd != "" {
		t.Errorf("entry one byte past the cap: lockHolder = %d %q, want 0 \"\"", pid, cmd)
	}
}

func TestProcCommReadsAtMostProcCommMax(t *testing.T) {
	proc := stubProc(t)
	if err := os.MkdirAll(filepath.Join(proc, "77"), 0o700); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", procCommMax) + "TAIL"
	if err := os.WriteFile(filepath.Join(proc, "77", "comm"), []byte(long+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := procComm(77); got != long[:procCommMax] {
		t.Errorf("procComm = %q (%d bytes), want the first %d bytes", got, len(got), procCommMax)
	}
	if got := procComm(78); got != "" {
		t.Errorf("procComm(missing) = %q", got)
	}
}
