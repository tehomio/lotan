//go:build linux

// Tests for the production syscall seams. Every test here is ROOT-PROOF: none
// of them is guarded on uid, because CI runs as uid 0 (infra/images/ci-mise's
// Dockerfile has no USER directive) and `go test -count=1 ./...` runs without -v, so a
// uid-guarded skip contributes zero coverage in the environment that gates the
// merge and prints nothing while doing it. The provocations below were measured
// under `unshare -r` (id -u -> 0) as well as as an ordinary user.
//
// (Detached from the package clause by a blank line on purpose: the package doc
// comment lives on limits.go and nowhere else — bead tevel-m9zu6.12.)

package limits

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// procCurrentThreadNice reads the calling thread's REAL nice value out of
// /proc/thread-self/stat. Its callers lock the goroutine to its OS thread for
// the entire set-and-observe sequence: Linux niceness is per thread, while
// /proc/self/stat describes the thread-group leader. Reading the latter after a
// migratable goroutine calls setNice can therefore observe a different thread.
//
// This is an INDEPENDENT source for the number setNice claims to return.
// Asserting setNice's answer against syscall.Getpriority would re-derive the
// same `20 - raw` conversion inside the test, so an implementation that dropped
// the conversion and a test that dropped it too would agree with each other and
// stay green. /proc/thread-self/stat field 19 is the nice value directly — no
// conversion, no shared arithmetic.
//
// Field 2 (comm) is parenthesised and may itself contain spaces and
// parentheses, so the scan starts after the LAST ')' — which is what every
// correct /proc/<pid>/stat parser does. After that separator the first token is
// field 3, so the nice value (field 19) is index 16.
func procCurrentThreadNice(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/thread-self/stat")
	if err != nil {
		t.Fatalf("read /proc/thread-self/stat: %v", err)
	}
	text := string(raw)
	commEnd := strings.LastIndex(text, ")")
	if commEnd < 0 {
		t.Fatalf("/proc/thread-self/stat has no comm field: %q", text)
	}
	fields := strings.Fields(text[commEnd+1:])
	if len(fields) <= 16 {
		t.Fatalf("/proc/thread-self/stat has %d fields after comm, want > 16", len(fields))
	}
	nice, err := strconv.Atoi(fields[16])
	if err != nil {
		t.Fatalf("nice field %q is not an int: %v", fields[16], err)
	}
	return nice
}

// TestSetNiceReturnsTheRealNiceValueNotTheRawKernelValue is acceptance
// criterion 11, in-process half.
//
// syscall.Getpriority returns the RAW kernel value, 20 - nice, and NOT the nice
// value — glibc's getpriority(3) does the subtraction, Go's syscall package
// does not. MEASURED on go1.26.5/linux/amd64: 20 at nice 0, 15 after
// Setpriority(PRIO_PROCESS, 0, 5). An implementation that skips the conversion journals
// cpu.nice=15 for a nice of 5.
//
// Increment 0 only, so this can never permanently renice the test binary:
// raising niceness is IRREVERSIBLE without privileges, and Go runs a package's
// whole test suite in ONE process, so a test that renices here would poison
// every test after it. The NONZERO case — where the assertion cannot be
// satisfied by an off-by-a-constant — is the subprocess test below.
//
// This is honest rather than vacuous because the expected value comes from
// /proc/self/stat, not from another Getpriority call: at the ordinary nice 0
// the raw value is 20 and the nice value is 0, so an unconverted
// implementation returns 20 where this asserts 0.
func TestSetNiceReturnsTheRealNiceValueNotTheRawKernelValue(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	want := procCurrentThreadNice(t)

	got, err := setNice(0)
	if err != nil {
		t.Fatalf("setNice(0): %v", err)
	}

	if got != want {
		t.Fatalf("setNice(0) = %d, want %d (current thread's real nice from /proc/thread-self/stat)", got, want)
	}
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatalf("Getpriority: %v", err)
	}
	if raw != 20-want {
		t.Fatalf("Getpriority returned %d at nice %d — the measured `20 - nice` relationship this seam converts by no longer holds", raw, want)
	}
}

// niceSubprocessEnv gates the helper below. Go's canonical re-exec pattern: the
// test binary runs itself with -test.run pointed at the helper and this
// variable set, so the helper's IRREVERSIBLE renice happens in a process that
// exits immediately afterwards instead of in the one running the rest of the
// suite.
const niceSubprocessEnv = "SHACHAR_LIMITS_NICE_SUBPROCESS"

// TestSetNiceAtANonzeroNiceIsHelper is not a test — it is the body the test
// below re-execs. It skips itself in an ordinary run.
//
// Everything it does is available to ANY uid: RAISING niceness needs no
// privilege, which is what makes this root-proof rather than uid-guarded.
//
// Every assertion is stated RELATIVE TO THE INHERITED NICE rather than against
// the literals 3/6/14. The process does not necessarily start at nice 0: a
// fleet worker pane is itself reniced by the very code under test (limits.go's
// CPU layer applies `nice` to each pane), so running this suite from inside a
// pane starts the binary at a nonzero nice and absolute literals fail there
// while CI at nice 0 stays green. Reading the base and adding to it keeps every
// property the test exists to pin — increment-not-set, compounding, and the
// `20 - nice` conversion measured at a NONZERO nice — and drops only the
// assumption about the parent.
//
// The nonzero-nice premise is NOT unconditional, so it is CHECKED rather than
// assumed. A privileged process may start at a negative nice (`nice -n -10`
// works as root, and CI here runs as uid 0), and the compounded value this
// helper measures the conversion at is base+6: at base == -6 that is exactly
// 0, and the `20 - (base+6)` assertion below degenerates into `raw == 20` —
// the nice-0-only check TestSetNiceAtANonzeroNiceIsCorrectAndCompounds's doc
// comment rejects as insufficient. The guard below turns that into a loud
// failure instead of a silently weaker test.
func TestSetNiceAtANonzeroNiceIsHelper(t *testing.T) {
	if os.Getenv(niceSubprocessEnv) == "" {
		t.Skip("helper process for TestSetNiceAtANonzeroNiceIsCorrectAndCompounds")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	base := procCurrentThreadNice(t)
	if base+6 == 0 {
		t.Fatalf("inherited nice is %d, so the compounded value is 0 and the "+
			"`20 - (base+6)` row below would degenerate into the nice-0-only "+
			"check this test exists to be stronger than; re-run from a nice "+
			"other than %d", base, base)
	}

	// First call: the inherited nice, incremented by 3.
	first, err := setNice(3)
	if err != nil {
		t.Fatalf("setNice(3): %v", err)
	}
	if want := procCurrentThreadNice(t); first != want {
		t.Fatalf("setNice(3) = %d, want %d (current thread's real nice from /proc/thread-self/stat)", first, want)
	}
	if first != base+3 {
		t.Fatalf("setNice(3) from nice %d = %d, want %d", base, first, base+3)
	}

	// Second call, SAME argument: it must compound, because the seam takes an
	// INCREMENT and reports the resulting ABSOLUTE value.
	second, err := setNice(3)
	if err != nil {
		t.Fatalf("second setNice(3): %v", err)
	}
	if want := procCurrentThreadNice(t); second != want {
		t.Fatalf("second setNice(3) = %d, want %d (current thread's real nice from /proc/thread-self/stat)", second, want)
	}
	if second != base+6 {
		t.Fatalf("second setNice(3) = %d, want %d — the seam echoed the increment instead of adding", second, base+6)
	}

	// And the raw kernel value at a NONZERO nice: 20 - (base+6). This is the row
	// that a test pinned only at nice 0 cannot provide, because at nice 0 an
	// unconverted implementation is wrong by exactly the same 20 everywhere.
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatalf("Getpriority: %v", err)
	}
	if raw != 20-(base+6) {
		t.Fatalf("Getpriority at nice %d = %d, want %d (20 - %d)", base+6, raw, 20-(base+6), base+6)
	}
}

// TestSetNiceAtANonzeroNiceIsCorrectAndCompounds is acceptance criterion 11's
// nonzero row and criterion 5's "two consecutive calls produce two DIFFERENT
// absolute results", against the REAL seam.
//
// It runs in a subprocess because raising niceness cannot be undone without
// privileges and Go runs a package's tests in one process. A subprocess is
// the option chosen over a t.Cleanup restore (which cannot actually restore —
// lowering nice needs CAP_SYS_NICE, so the "cleanup" would silently fail under
// an ordinary uid and silently succeed under CI's root, giving the two
// environments different coverage) and over a nice-0-only assertion (which
// cannot pin the conversion at a value where the constant is exercised).
//
// Root-proof: raising niceness is permitted for every uid, so nothing here
// skips.
func TestSetNiceAtANonzeroNiceIsCorrectAndCompounds(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetNiceAtANonzeroNiceIsHelper$", "-test.v")
	cmd.Env = append(os.Environ(), niceSubprocessEnv+"=1")

	output, err := cmd.CombinedOutput()

	if err != nil {
		t.Fatalf("nice subprocess failed: %v\n%s", err, output)
	}
	// A helper that SKIPPED would also exit 0, which would make this whole
	// test vacuous — the exact failure mode a uid guard produces in CI. Insist
	// the helper actually ran.
	if !strings.Contains(string(output), "PASS: TestSetNiceAtANonzeroNiceIsHelper") {
		t.Fatalf("the nice helper did not run to a PASS; output was:\n%s", output)
	}
}

// TestSetAffinityRefusesAnEmptyMaskUnderAnyUID is acceptance criterion 5's
// root-proof companion.
//
// An EMPTY CPU mask is EINVAL from the kernel for uid 0 exactly as for uid 1000
// — MEASURED both ways, the second under `unshare -r`. That makes it a
// provocation of setAffinity's real error path with NO privilege dependency, so
// this test cannot vanish in CI the way a `if os.Geteuid() == 0 { t.Skip() }`
// guard would. It is also the failure CpuPool's clamp exists to avoid, so it
// pins the reason that clamp is there rather than asserting the clamp's
// arithmetic twice.
func TestSetAffinityRefusesAnEmptyMaskUnderAnyUID(t *testing.T) {
	err := setAffinity(nil)

	if err == nil {
		t.Fatal("setAffinity(nil) succeeded; an empty affinity mask must be EINVAL")
	}
	if err != syscall.EINVAL {
		t.Fatalf("setAffinity(nil) = %v, want EINVAL", err)
	}
}

// TestSetAffinityRejectsAnOutOfRangeCPU pins the bounds check rather than
// letting an out-of-range index scribble past the mask array. Root-proof: it
// never reaches the kernel.
func TestSetAffinityRejectsAnOutOfRangeCPU(t *testing.T) {
	for _, cpu := range []int{-1, affinityMaskWords * 64} {
		if err := setAffinity([]int{cpu}); err != syscall.EINVAL {
			t.Errorf("setAffinity([%d]) = %v, want EINVAL", cpu, err)
		}
	}
}

// TestOnlineCPUsRoundTripsThroughSetAffinity exercises both syscalls for real,
// under any uid: NARROWING an affinity mask to a subset of the CPUs a process
// already has needs no privilege at all.
//
// It restores the original mask afterwards, which — unlike nice — actually
// works, because widening back to a set the process already held is permitted.
//
// Both seams act on the CALLING OS THREAD (sched_{get,set}affinity with tid 0),
// so the goroutine is locked to its thread for the whole set-observe-restore
// sequence: unlocked, it can resume on another M between the narrowing and the
// read-back and observe that thread's untouched mask (bead tevel-1x31yn). The
// unlock is a t.Cleanup registered BEFORE the restore, and cleanups run last-in
// first-out, so the restore also runs on the narrowed thread rather than on
// whichever thread the goroutine reaches after a deferred unlock.
func TestOnlineCPUsRoundTripsThroughSetAffinity(t *testing.T) {
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)

	original, err := onlineCPUs()
	if err != nil {
		t.Fatalf("onlineCPUs: %v", err)
	}
	if len(original) == 0 {
		t.Fatal("onlineCPUs returned nothing; this process must be able to run somewhere")
	}
	for i := 1; i < len(original); i++ {
		if original[i] <= original[i-1] {
			t.Fatalf("onlineCPUs = %v, want strictly ascending", original)
		}
	}
	t.Cleanup(func() {
		if err := setAffinity(original); err != nil {
			t.Errorf("restoring the original affinity mask failed: %v", err)
		}
	})

	narrowed := original[:1]
	if err := setAffinity(narrowed); err != nil {
		t.Fatalf("setAffinity(%v): %v", narrowed, err)
	}

	got, err := onlineCPUs()
	if err != nil {
		t.Fatalf("onlineCPUs after narrowing: %v", err)
	}
	if len(got) != 1 || got[0] != narrowed[0] {
		t.Fatalf("onlineCPUs after narrowing to %v = %v", narrowed, got)
	}
}
