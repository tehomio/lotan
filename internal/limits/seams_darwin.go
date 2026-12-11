//go:build darwin

// The darwin half of the seam split seams_linux.go describes. macOS has no CPU
// affinity API and no cgroups, so those seams report a clean platform drop
// through the error return applyCPU already handles, while niceness is real:
// setpriority(2) works the same way it does on Linux, with one difference that
// matters (see setNice).
//
// (Detached from the package clause by a blank line on purpose: the package doc
// comment lives on limits.go and nowhere else — bead tevel-m9zu6.12.)

package limits

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/unix"
)

// Darwin's nice range. setpriority(2) accepts [-20, 20] here, one past Linux's
// upper bound of 19.
const (
	minNice = -20
	maxNice = 20
)

// unsupported is the one error the unavailable seams return, naming the
// platform so the journal says which host refused rather than only that one
// did.
func unsupported(name string) error {
	return fmt.Errorf("%s is not available on %s", name, runtime.GOOS)
}

// onlineCPUs is unavailable on darwin: there is no affinity API, so there is
// no restricted set to read. applyCPU records the drop and still applies nice.
func onlineCPUs() ([]int, error) {
	return nil, unsupported("cpu-affinity")
}

// setAffinity is unavailable on darwin; see onlineCPUs.
func setAffinity(cpus []int) error {
	return unsupported("cpu-affinity")
}

// setNice applies a niceness INCREMENT and returns the resulting ABSOLUTE
// niceness, the same contract as the Linux seam.
//
// Unlike Linux, there is NO `20 - raw` conversion. Linux's raw getpriority
// syscall returns 20 - nice and Go's syscall package passes that through;
// Darwin's getpriority returns the signed nice value itself, so Getpriority and
// Setpriority speak the same number and the value is used as read.
func setNice(increment int) (int, error) {
	current, err := getpriority()
	if err != nil {
		return 0, err
	}
	target := min(max(current+increment, minNice), maxNice)
	if err := unix.Setpriority(unix.PRIO_PROCESS, 0, target); err != nil {
		return 0, err
	}
	// Re-read rather than trusting `target`: the kernel may clamp or refuse to
	// lower, and this seam's contract is that it reports what RESULTED.
	return getpriority()
}

// getpriority reads this process's niceness, normalised through int32: the
// result is a signed 32-bit nice value and must not be sign-extension-sensitive
// when widened to int.
func getpriority() (int, error) {
	v, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
	if err != nil {
		return 0, err
	}
	return int(int32(v)), nil
}
