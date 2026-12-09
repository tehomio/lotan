//go:build linux

// The affinity seams go through golang.org/x/sys/unix's SchedGetaffinity,
// SchedSetaffinity and CPUSet (tevel-m9zu6.140). Before that they were raw
// syscall.RawSyscall calls with a hand-built mask and uintptr(unsafe.Pointer(...)),
// the module's only unsafe import, kept solely because a since-retired
// stdlib-plus-one-dependency rule ruled x/sys out (see
// .agents/docs/decisions/shachar-go-dependencies.md). x/sys makes the same two
// syscalls with the same 128-byte mask, so the kernel sees an identical
// request. The measured facts this file relies on:
//
//   - An ALL-ZERO mask returns EINVAL — for uid 0 as well as uid 1000
//     (measured under `unshare -r`). That is the failure CpuPool's clamp
//     exists to avoid.
//   - syscall.Getpriority / Setpriority / PRIO_PROCESS are all stdlib on Linux.
//
// The //go:build split with seams_other.go is how the package keeps its
// promise that on a non-Linux host every seam reports a drop instead of
// crashing, through the same error return applyCPU already handles.
//
// (Detached from the package clause by a blank line on purpose: the package doc
// comment lives on limits.go and nowhere else — bead tevel-m9zu6.12.)

package limits

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// affinityMaskWords is unix.CPUSet's capacity in 64-bit words: 16 words =
// 1024 CPUs, which is glibc's own default CPU_SETSIZE and comfortably past
// anything the fleet runs on. CPUSet holds CPU IDs 0 through 1023 on every
// Linux GOARCH (16 uint64 words on 64-bit, 32 uint32 words on 32-bit), and
// TestCPUSetCapacityMatchesAffinityMaskWords pins that against the x/sys
// version in go.mod.
const affinityMaskWords = 16

// maxAffinityCPUs is the number of CPU IDs a unix.CPUSet can represent.
const maxAffinityCPUs = affinityMaskWords * 64

// onlineCPUs is the set of CPUs this process may actually use right now,
// sorted ascending.
//
// Deliberately sched_getaffinity, not runtime.NumCPU: this is the set an outer
// taskset or an enclosing cgroup has already restricted us to, and treating it
// as ground truth means we narrow further rather than silently overwriting a
// constraint someone else already imposed.
func onlineCPUs() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, err
	}
	// Ascending by construction: the scan walks CPU IDs in order.
	cpus := []int{}
	for cpu := range maxAffinityCPUs {
		if set.IsSet(cpu) {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}

// setAffinity pins this process to exactly the given CPUs.
//
// An EMPTY cpus is passed through to the kernel rather than rejected here, so
// the caller sees the kernel's own EINVAL: CpuPool is what guarantees a
// non-empty pool, and a seam that quietly substituted its own error would hide
// a broken clamp.
//
// The range check stays here rather than being left to CPUSet.Set, because Set
// silently IGNORES an out-of-range CPU: [0, 5000] would quietly pin to CPU 0
// alone instead of failing.
func setAffinity(cpus []int) error {
	var set unix.CPUSet
	for _, cpu := range cpus {
		if cpu < 0 || cpu >= maxAffinityCPUs {
			return syscall.EINVAL
		}
		set.Set(cpu)
	}
	return unix.SchedSetaffinity(0, &set)
}

// setNice applies a niceness INCREMENT and returns the resulting ABSOLUTE
// niceness.
//
// os.nice ADDS to the current value rather than setting it, so its return value
// — not the increment argument — is the only honest thing to journal: two Apply
// calls in one process compound to +10 while the increment argument itself
// never changes. Go has no os.nice, so the add is done here.
//
// THE CONVERSION IS LOAD-BEARING. syscall.Getpriority returns the RAW KERNEL
// value, which is 20 - nice, NOT the nice value; glibc's getpriority(3) does
// that subtraction for its caller and Go's syscall package does not. MEASURED
// on go1.26.5/linux/amd64: Getpriority(PRIO_PROCESS, 0) is 20 at nice 0 and 15
// after Setpriority(PRIO_PROCESS, 0, 5). syscall.Setpriority, by contrast, takes
// the real nice value. Skipping the `20 - raw` here journals cpu.nice=15 for a
// nice of 5, and every test that round-trips through the same unconverted
// reader agrees with itself.
func setNice(increment int) (int, error) {
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		return 0, err
	}
	current := 20 - raw
	target := current + increment
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, target); err != nil {
		return 0, err
	}
	// Re-read rather than trusting `target`: the kernel clamps to [-20, 19],
	// so what was asked for and what took can differ, and this seam's whole
	// contract is that it reports what RESULTED.
	settled, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		return 0, err
	}
	return 20 - settled, nil
}
