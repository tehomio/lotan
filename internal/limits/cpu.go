package limits

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// CpuPool returns the shared worker pool and the reserve actually honoured.
//
// The reserve is clamped to min(reserve, len(available)-1) so at least one CPU
// always survives into the pool: an empty affinity mask makes sched_setaffinity
// fail with EINVAL (MEASURED — see seams_linux_test.go, which provokes it for
// real under any uid), which would kill every spawn on a small machine or a
// reserve set too high. The clamp is RETURNED, not swallowed, so the caller can
// put it in the journal when it fires — a reserve that could not be honoured
// has to be visible.
//
// Every pane gets the same pool (a shared pool, not disjoint per-pane slices),
// so an idle pane costs nothing and a busy one can use the whole pool when
// others are idle.
func CpuPool(available []int, reserve int) ([]int, int) {
	avail := slices.Clone(available)
	slices.Sort(avail)
	avail = slices.Compact(avail)
	if len(avail) == 0 {
		return nil, 0
	}
	effective := max(0, min(reserve, len(avail)-1))
	return avail[effective:], effective
}

// DescribeCpus renders a sorted CPU list as compact ranges, e.g. "4-31",
// "0,2,4".
func DescribeCpus(cpus []int) string {
	ordered := slices.Clone(cpus)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	if len(ordered) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ordered))
	start, prev := ordered[0], ordered[0]
	for _, cpu := range ordered[1:] {
		if cpu == prev+1 {
			prev = cpu
			continue
		}
		parts = append(parts, describeRange(start, prev))
		start, prev = cpu, cpu
	}
	parts = append(parts, describeRange(start, prev))
	return strings.Join(parts, ",")
}

// describeRange renders one run: a bare number when it is a single CPU, and
// "start-end" otherwise.
func describeRange(start, prev int) string {
	if start == prev {
		return strconv.Itoa(start)
	}
	return strconv.Itoa(start) + "-" + strconv.Itoa(prev)
}

// applyCPU imposes Layer 1 — affinity, then niceness — appending to applied and
// dropped in place.
//
// Every seam failure is a drop, never a returned error: an injected Platform
// must never kill a spawn.
func applyCPU(platform *Platform, reserveCores, nice int, applied, dropped *[]string) {
	applyAffinity(platform, reserveCores, applied, dropped)

	// Niceness is independent of affinity: a host with no CPU affinity at all
	// (macOS) reports that as a drop above and still gets its nice applied.
	if nice != 0 {
		resulting, err := platform.SetNice(nice)
		if err != nil {
			*dropped = append(*dropped, fmt.Sprintf("cpu.nice: %s", err))
			return
		}
		// Journal the ABSOLUTE niceness SetNice returned, not the increment
		// argument: nice ADDS, so a second call in the same process would
		// otherwise misreport a compounded +10 as the +5 it was only just
		// asked for.
		*applied = append(*applied, fmt.Sprintf("cpu.nice=%d", resulting))
	}
}

// applyAffinity pins the process to the online CPUs minus the reserve, recording
// any seam failure as a drop.
func applyAffinity(platform *Platform, reserveCores int, applied, dropped *[]string) {
	available, err := platform.OnlineCPUs()
	if err != nil {
		*dropped = append(*dropped, fmt.Sprintf("cpu.affinity: %s", err))
		return
	}
	if len(available) == 0 {
		*dropped = append(*dropped, "cpu.affinity: the machine reports no usable CPUs")
		return
	}

	pool, effective := CpuPool(available, reserveCores)
	if err := platform.SetAffinity(pool); err != nil {
		*dropped = append(*dropped, fmt.Sprintf("cpu.affinity: %s", err))
		return
	}
	*applied = append(*applied, fmt.Sprintf("cpu.affinity=%s (%d of %d)", DescribeCpus(pool), len(pool), len(available)))
	if effective != reserveCores {
		*applied = append(*applied, fmt.Sprintf("cpu.reserve clamped from %d to %d", reserveCores, effective))
	}
}
