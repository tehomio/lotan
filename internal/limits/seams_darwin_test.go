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
// as-is: the returned value matches ps, and an increment adds to it.
func TestSetNiceUsesDirectSignedPriority(t *testing.T) {
	before := psNice(t)

	got, err := setNice(0)
	if err != nil {
		t.Fatalf("setNice(0): %v", err)
	}
	if got != before {
		t.Fatalf("setNice(0) = %d, want ps niceness %d", got, before)
	}

	got, err = setNice(1)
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

// TestDarwinAffinityIsACleanPlatformDrop pins that affinity reports a drop
// while niceness still applies through applyCPU.
func TestDarwinAffinityIsACleanPlatformDrop(t *testing.T) {
	if _, err := onlineCPUs(); err == nil || !strings.Contains(err.Error(), "cpu-affinity") {
		t.Fatalf("onlineCPUs error = %v, want a cpu-affinity drop", err)
	}
	if err := setAffinity([]int{0}); err == nil || !strings.Contains(err.Error(), "cpu-affinity") {
		t.Fatalf("setAffinity error = %v, want a cpu-affinity drop", err)
	}
}
