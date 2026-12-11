//go:build darwin

// Tests for the darwin syscall seams. Run only on macOS; the Linux counterpart
// is seams_linux_test.go.
//
// (Detached from the package clause by a blank line on purpose: the package doc
// comment lives on limits.go and nowhere else — bead tevel-m9zu6.12.)

package limits

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// psNice reads this process's niceness from ps(1), an independent source for
// the number setNice claims to return: it shares no arithmetic with the seam,
// so a regression to Linux's `20 - raw` inversion cannot agree with it.
func psNice(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("ps", "-o", "nice=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Fatalf("ps nice: %v", err)
	}
	nice, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("ps nice %q is not an int: %v", out, err)
	}
	return nice
}

// TestSetNiceUsesDirectSignedPriority pins that Darwin's priority is used
// as-is: a zero increment returns exactly ps's niceness. The renicing half
// lives in a subprocess (below) because setpriority(2) raising niceness is
// irreversible for the process that did it.
func TestSetNiceUsesDirectSignedPriority(t *testing.T) {
	before := psNice(t)

	got, err := setNice(0)
	if err != nil {
		t.Fatalf("setNice(0): %v", err)
	}
	if got != before {
		t.Fatalf("setNice(0) = %d, want ps niceness %d", got, before)
	}
}

// niceSubprocessEnv gates the helper below: the test binary re-runs itself with
// this set so the irreversible renice happens in a process that exits right
// after, not in the one running the rest of the suite.
const niceSubprocessEnv = "SHACHAR_LIMITS_NICE_SUBPROCESS"

// TestSetNiceIncrementsFromTheInheritedNiceHelper is not a test — it is the
// body the test below re-execs. It skips itself in an ordinary run.
func TestSetNiceIncrementsFromTheInheritedNiceHelper(t *testing.T) {
	if os.Getenv(niceSubprocessEnv) == "" {
		t.Skip("helper process for TestSetNiceIncrementsFromTheInheritedNice")
	}

	before := psNice(t)
	got, err := setNice(1)
	if err != nil {
		t.Fatalf("setNice(1): %v", err)
	}
	want := min(before+1, maxNice)
	if got != want {
		t.Fatalf("setNice(1) = %d, want %d", got, want)
	}
	if after := psNice(t); after != want {
		t.Fatalf("ps niceness after setNice(1) = %d, want %d", after, want)
	}
}

// TestSetNiceIncrementsFromTheInheritedNice runs the helper in a subprocess.
func TestSetNiceIncrementsFromTheInheritedNice(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetNiceIncrementsFromTheInheritedNiceHelper$", "-test.v")
	cmd.Env = append(os.Environ(), niceSubprocessEnv+"=1")

	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("nice subprocess failed: %v\n%s", err, output)
	}
	// A skipped helper also exits 0; insist it actually ran.
	if !strings.Contains(string(output), "PASS: TestSetNiceIncrementsFromTheInheritedNiceHelper") {
		t.Fatalf("the nice helper did not run to a PASS; output was:\n%s", output)
	}
}

// TestDarwinAffinityIsACleanPlatformDrop pins, through the public entry point
// and the real darwin seams, that a CPU request reports affinity as dropped
// and never as applied.
func TestDarwinAffinityIsACleanPlatformDrop(t *testing.T) {
	plan := Apply(ApplyOptions{CPU: true}, nil)

	assertAny(t, plan.Dropped, "cpu.affinity")
	assertNone(t, plan.Applied, "cpu.affinity=")
}
