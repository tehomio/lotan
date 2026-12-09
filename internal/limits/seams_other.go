//go:build !linux

// The non-Linux half of the seam split seams_linux.go describes. CPU affinity,
// nice, and cgroup v2 are Linux concepts, so on any other platform all three
// seams report a drop instead of crashing, through the same error return
// applyCPU already handles. Nothing here is compiled on Linux, which is also the
// only environment CI builds, so `GOOS=darwin go build ./...` is what proves
// this file still compiles.
//
// (Detached from the package clause by a blank line on purpose: the package doc
// comment lives on limits.go and nowhere else — bead tevel-m9zu6.12.)

package limits

import (
	"fmt"
	"runtime"
)

// unsupported is the one error every seam in this file returns, naming the
// platform so the journal says which host refused rather than only that one
// did.
func unsupported(name string) error {
	return fmt.Errorf("%s is not available on %s", name, runtime.GOOS)
}

// onlineCPUs is unavailable off Linux; see seams_linux.go for the real one.
func onlineCPUs() ([]int, error) {
	return nil, unsupported("sched_getaffinity")
}

// setAffinity is unavailable off Linux; see seams_linux.go for the real one.
func setAffinity(cpus []int) error {
	return unsupported("sched_setaffinity")
}

// setNice is unavailable off Linux; see seams_linux.go for the real one.
func setNice(increment int) (int, error) {
	return 0, unsupported("nice")
}
