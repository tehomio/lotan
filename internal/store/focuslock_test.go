package store

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

const focusLockHelperEnv = "SHACHAR_FOCUS_LOCK_HELPER"

func focusLockStore(t *testing.T) *Store {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	return New(cfg, nil)
}

// probeFocusLock tries a non-blocking exclusive flock on a fresh descriptor.
func probeFocusLock(t *testing.T, s *Store) error {
	t.Helper()
	f, err := os.OpenFile(s.FocusLockPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open probe: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// collectAndRunFinalizers runs rounds garbage collections and waits, after
// each, for the runtime's finalizer goroutine to run a sentinel finalizer
// queued by that collection. runtime.GC only queues finalizers; they run
// later on that one goroutine, which finishes a queued batch before taking
// the next. So once a later round's sentinel has run, every finalizer queued
// by an earlier round — an unreachable *os.File's, which closes the fd and
// drops its flock — has run too, and a probe that follows observes it. rounds
// must be at least 2.
func collectAndRunFinalizers(t *testing.T, rounds int) {
	t.Helper()
	for range rounds {
		ran := make(chan struct{})
		// 64 bytes keeps the sentinel out of the tiny allocator, whose
		// objects may never be finalized.
		runtime.SetFinalizer(new([64]byte), func(*[64]byte) { close(ran) })
		runtime.GC()
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatal("finalizer goroutine did not run the sentinel within 5s")
		}
	}
}

func TestFocusLockExcludesASecondHolderUntilReleased(t *testing.T) {
	s1 := focusLockStore(t)
	s2 := New(s1.cfg, nil)
	r1, err := s1.LockFocusAdmission()
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(r1)
	acquired := make(chan func(), 1)
	go func() {
		r2, err := s2.LockFocusAdmission()
		if err != nil {
			r2 = func() {}
		}
		acquired <- r2
	}()
	select {
	case <-acquired:
		t.Fatal("second holder acquired while the first was held")
	case <-time.After(150 * time.Millisecond):
	}
	collectAndRunFinalizers(t, 3)
	select {
	case <-acquired:
		t.Fatal("second holder acquired after GC: the fd was finalized")
	case <-time.After(50 * time.Millisecond):
	}
	r1()
	select {
	case r2 := <-acquired:
		r2()
	case <-time.After(5 * time.Second):
		t.Fatal("second holder never acquired after release")
	}
}

func TestFocusLockHelperProcess(t *testing.T) {
	dir := os.Getenv(focusLockHelperEnv)
	if dir == "" {
		t.Skip("helper process only")
	}
	cfg := config.DefaultConfig(dir)
	cfg.StateDir = dir
	release, err := New(cfg, nil).LockFocusAdmission()
	if err != nil {
		if _, err := os.Stderr.WriteString(err.Error() + "\n"); err != nil {
			t.Errorf("I/O: %v", err)
		}
		os.Exit(2)
	}
	if _, err := os.Stdout.WriteString("locked\n"); err != nil {
		t.Errorf("I/O: %v", err)
	}
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
	release()
}

func TestFocusLockHeldByARealSecondProcess(t *testing.T) {
	s := focusLockStore(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestFocusLockHelperProcess$")
	cmd.Env = append(os.Environ(), focusLockHelperEnv+"="+s.cfg.StateDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	type readResult struct {
		line string
		err  error
	}
	readCh := make(chan readResult, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		readCh <- readResult{line, err}
	}()
	select {
	case r := <-readCh:
		if r.err != nil || strings.TrimSpace(r.line) != "locked" {
			t.Fatalf("helper did not lock: %q %v", r.line, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("helper never reported locked")
	}
	if err := probeFocusLock(t, s); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("probe while helper holds = %v, want EWOULDBLOCK", err)
	}
	_ = stdin.Close()
	waited = true
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exit: %v", err)
	}
	if err := probeFocusLock(t, s); err != nil {
		t.Fatalf("probe after helper exit = %v", err)
	}
}

func TestFocusLockHeldAcrossGC(t *testing.T) {
	s := focusLockStore(t)
	release, err := s.LockFocusAdmission()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	collectAndRunFinalizers(t, 5)
	if err := probeFocusLock(t, s); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("probe after GC = %v, want EWOULDBLOCK", err)
	}
}

func TestFocusLockReleaseIsIdempotent(t *testing.T) {
	s := focusLockStore(t)
	release, err := s.LockFocusAdmission()
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if err := probeFocusLock(t, s); err != nil {
		t.Fatalf("probe after release = %v", err)
	}
}

func TestFocusLockErrorPathAndRunDiscovery(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(cfg.StateDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	release, err := New(cfg, nil).LockFocusAdmission()
	if err == nil || release != nil || !strings.HasPrefix(err.Error(), "store: focus lock ") {
		t.Fatalf("got release=%v err=%v", release != nil, err)
	}

	s := focusLockStore(t)
	rel, err := s.LockFocusAdmission()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.Runs) != 0 {
		t.Fatalf("focus.lock discovered as a run: %v", board.Runs)
	}
}
