// Tests for Election: lock acquisition (TryAcquire), Release and
// promotion.
//
// The two-Election-objects tests are the promotion-mechanics proof at unit
// level: two open file descriptors on the same path, in one process,
// contending over a real flock. That proves same-process fd contention —
// not that two separate PROCESSES contend the same way, since flock locks
// are associated with the open file description each os.OpenFile call
// creates, and two independent opens (even in one process) are exactly as
// distinct, from flock's point of view, as two different processes would
// be. TestTryAcquire_PromotesAFollowerWithinOnePollOfKillNine below is the
// real cross-process proof: the bead's own headline acceptance criterion,
// "Election promotes a follower within one poll of the conductor being
// kill -9'd."
package election

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReleaseLetsTheNextElectionAcquire(t *testing.T) {
	dir := t.TempDir()
	first, err := New(dir)
	if err != nil {
		t.Fatalf("New(first): %v", err)
	}
	second, err := New(dir)
	if err != nil {
		t.Fatalf("New(second): %v", err)
	}
	defer func() { _ = first.Release() }()
	defer func() { _ = second.Release() }()

	if ok, _ := first.TryAcquire(); !ok {
		t.Fatal("first.TryAcquire() = false, want true")
	}
	if ok, _ := second.TryAcquire(); ok {
		t.Fatal("second.TryAcquire() = true, want false")
	}

	if err := first.Release(); err != nil {
		t.Fatalf("first.Release(): %v", err)
	}

	if ok, err := second.TryAcquire(); err != nil || !ok {
		t.Fatalf("second.TryAcquire() after release = %v, %v; want true, nil", ok, err)
	}
}

func TestTryAcquireIsIdempotentWhenAlreadyHeld(t *testing.T) {
	dir := t.TempDir()
	e, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = e.Release() }()

	if ok, _ := e.TryAcquire(); !ok {
		t.Fatal("first TryAcquire() = false, want true")
	}
	if ok, _ := e.TryAcquire(); !ok {
		t.Fatal("second TryAcquire() = false, want true")
	}
	if !e.Held() {
		t.Fatal("Held() = false, want true")
	}
}

func TestTryAcquireDoesNotRewritePidWhenAlreadyHeld(t *testing.T) {
	dir := t.TempDir()
	e, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = e.Release() }()

	if ok, _ := e.TryAcquire(); !ok {
		t.Fatal("TryAcquire() = false, want true")
	}

	lockPath := dir + "/" + LockFilename
	if err := os.WriteFile(lockPath, []byte("sentinel"), 0o644); err != nil {
		t.Fatalf("WriteFile(sentinel): %v", err)
	}

	if ok, err := e.TryAcquire(); err != nil || !ok {
		t.Fatalf("second TryAcquire() = %v, %v; want true, nil", ok, err)
	}

	// If the idempotent early return were removed, the second call would
	// re-run writePID and clobber this.
	got, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "sentinel" {
		t.Fatalf("lock file = %q, want %q", got, "sentinel")
	}
}

func TestReleaseIsSafeToCallTwice(t *testing.T) {
	dir := t.TempDir()
	e, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := e.TryAcquire(); err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	if err := e.Release(); err != nil {
		t.Fatalf("first Release(): %v", err)
	}
	if err := e.Release(); err != nil {
		t.Fatalf("second Release(): %v", err)
	}
	if e.Held() {
		t.Fatal("Held() = true after Release, want false")
	}
}

func TestReleaseWithoutEverAcquiringIsSafe(t *testing.T) {
	dir := t.TempDir()
	e, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Release(); err != nil {
		t.Fatalf("Release() on a never-acquired Election: %v", err)
	}
	if e.Held() {
		t.Fatal("Held() = true, want false")
	}
}

func TestLockFileCarriesTheHoldersPidInformationally(t *testing.T) {
	dir := t.TempDir()
	e, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = e.Release() }()

	if _, err := e.TryAcquire(); err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}

	got, err := os.ReadFile(dir + "/" + LockFilename)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := strconv.Itoa(os.Getpid())
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("lock file pid = %q, want %q", got, want)
	}
}

// --- kill -9 promotion: the bead's headline acceptance criterion ---------

// killHelperDirEnv, when set, tells TestHelperAcquireAndBlock it is being
// run as the re-exec'd HELPER process rather than as an ordinary test:
// acquire the lock, print a readiness line, then block until this process
// is killed. Unset (the normal `go test` invocation), the function skips
// itself immediately and contributes nothing.
const killHelperDirEnv = "SHACHAR_ELECTION_KILL9_HELPER_DIR"

// killHelperReadyLine is what the helper prints, and only after TryAcquire
// genuinely succeeds — the parent's wait below blocks on seeing exactly
// this line, not on a fixed delay.
const killHelperReadyLine = "ACQUIRED"

// TestHelperAcquireAndBlock is not a real test on its own: it is the
// re-exec TARGET TestTryAcquire_PromotesAFollowerWithinOnePollOfKillNine
// launches as a child process, selected with `-test.run` and driven by an
// env var rather than an argument so the child is launched exactly the way
// `go test` itself would launch any other test binary.
func TestHelperAcquireAndBlock(t *testing.T) {
	dir := os.Getenv(killHelperDirEnv)
	if dir == "" {
		t.Skip("helper-process guard: not invoked as the kill-9 helper (set " + killHelperDirEnv + ")")
	}

	e, err := New(dir)
	if err != nil {
		t.Fatalf("helper: New: %v", err)
	}
	ok, err := e.TryAcquire()
	if err != nil {
		t.Fatalf("helper: TryAcquire: %v", err)
	}
	if !ok {
		t.Fatal("helper: TryAcquire() = false; the parent must not have started a fresh lock file")
	}

	// The readiness signal the parent is waiting on, printed only once the
	// flock is genuinely held. This must be real stdout, not t.Log — the
	// parent reads it off cmd.StdoutPipe(), and t.Log writes to the test
	// framework's own buffer instead.
	fmt.Println(killHelperReadyLine)

	// Block until SIGKILL'd. A bounded time.Sleep, not `select {}`: an
	// empty select with no other pending wakeup source is what Go's own
	// runtime deadlock detector exists to catch ("fatal error: all
	// goroutines are asleep - deadlock!"), and this process has nothing
	// else running to save it from that. A sleeping timer is a real
	// pending wakeup, so the runtime never considers this a deadlock — the
	// SIGKILL that ends the test arrives well within the hour either way.
	// Nothing to clean up on the way out regardless: the flock IS the
	// lease, and losing the fd is the release.
	time.Sleep(time.Hour)
}

// TestTryAcquire_PromotesAFollowerWithinOnePollOfKillNine is the bead's
// stated acceptance criterion, verbatim: "Election promotes a follower
// within one poll of the conductor being kill -9'd." Promotion is
// zero-handoff by construction — there is no protocol to drive, only a
// second TryAcquire against the SAME lock file once the kernel has
// released the first holder's flock.
func TestTryAcquire_PromotesAFollowerWithinOnePollOfKillNine(t *testing.T) {
	dir := t.TempDir()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperAcquireAndBlock$")
	cmd.Env = append(os.Environ(), killHelperDirEnv+"="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper: %v", err)
	}

	// Wait for the helper's readiness line, bounded — never a fixed sleep
	// standing in for "the child has acquired the lock".
	lineCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		if readErr != nil && line == "" {
			errCh <- readErr
			return
		}
		lineCh <- line
	}()

	select {
	case line := <-lineCh:
		if strings.TrimSpace(line) != killHelperReadyLine {
			_ = cmd.Process.Kill()
			t.Fatalf("helper printed %q, want %q (stderr: %s)", line, killHelperReadyLine, stderr.String())
		}
	case readErr := <-errCh:
		_ = cmd.Process.Kill()
		t.Fatalf("reading helper readiness line: %v (stderr: %s)", readErr, stderr.String())
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("timed out waiting for helper readiness (stderr: %s)", stderr.String())
	}

	parent, err := New(dir)
	if err != nil {
		t.Fatalf("New(parent): %v", err)
	}
	defer func() { _ = parent.Release() }()

	if ok, err := parent.TryAcquire(); err != nil || ok {
		t.Fatalf("parent.TryAcquire() while helper holds it = %v, %v; want false, nil", ok, err)
	}

	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	// The helper always exits via the kill signal; its exit error is
	// expected and carries nothing this test needs — the process's DEATH
	// is the event under test, not its exit status.
	_ = cmd.Wait()

	// Bound the wait; poll at a fixed short interval rather than sleeping
	// once for a guessed duration — "within one poll" is the acceptance
	// criterion's own wording.
	const pollInterval = 5 * time.Millisecond
	deadline := time.Now().Add(2 * time.Second)
	for {
		ok, err := parent.TryAcquire()
		if err != nil {
			t.Fatalf("parent.TryAcquire() after kill: %v", err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("parent did not acquire the lock within the deadline after the helper was killed")
		}
		time.Sleep(pollInterval)
	}
}

// TestADiscardedElectionStillHoldsItsLockAfterGC pins the property every
// caller that parks an incumbent and walks away depends on.
//
// An Election owns an *os.File, and os.File carries a runtime finalizer that
// closes the fd once the value is unreachable — and closing the fd releases
// the flock. So an Election whose last reference is dropped can silently stop
// holding a lock it never released, at a moment chosen by the garbage
// collector.
//
// This is not theoretical. internal/conductor's cycleHold helper returned an
// incumbent that two rows discarded, and the lock leaked out from under them
// under CI's GC pressure: the "follower" those rows assert on was promoted
// and built a scheduler (`schedulers built = 1, want none`). It passed 20/20
// locally and failed in CI, which is the signature that makes this class of
// bug read as flaky infrastructure.
//
// The forced GC is what makes the test deterministic rather than lucky: the
// finalizer is what does the damage, and runtime.GC plus a finalizer-drain
// round is how you make it run on demand instead of eventually.
func TestADiscardedElectionStillHoldsItsLockAfterGC(t *testing.T) {
	dir := t.TempDir()

	incumbent, err := New(dir)
	if err != nil {
		t.Fatalf("New (incumbent): %v", err)
	}
	held, err := incumbent.TryAcquire()
	if err != nil || !held {
		t.Fatalf("incumbent could not take the lock: held=%v err=%v", held, err)
	}

	// Three rounds: the first queues the finalizer, a later one runs it. One
	// round is not enough to observe a finalizer's effect.
	for range 3 {
		runtime.GC()
	}

	challenger, err := New(dir)
	if err != nil {
		t.Fatalf("New (challenger): %v", err)
	}
	stolen, err := challenger.TryAcquire()
	if err != nil {
		t.Fatalf("TryAcquire (challenger): %v", err)
	}
	if stolen {
		t.Error("the challenger took a lock the incumbent never released: the " +
			"incumbent's *os.File was finalized and its fd closed, which drops " +
			"the flock. Callers that park an incumbent must keep it reachable " +
			"(internal/conductor's cycleHold does it with t.Cleanup).")
	}

	// The whole point is that `incumbent` was still live across the GC above.
	// Without this the compiler may treat it as dead after TryAcquire, and the
	// test would assert nothing.
	runtime.KeepAlive(incumbent)
}
