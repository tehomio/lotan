//go:build darwin

package pressure

import (
	"context"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

// vmStatTimeout bounds the vm_stat subprocess so a wedged host cannot stall a
// scheduler tick.
const vmStatTimeout = 2 * time.Second

// Probe reads a fresh Snapshot from sysctl and vm_stat. proc and sliceDir are
// Linux concepts (/proc, cgroup slice) and are ignored.
//
// Every read is best effort: an unavailable sysctl or a failing vm_stat leaves
// only the figures that depend on it nil, and the tick carries on. Probe
// returns nil only when nothing at all could be measured. Available memory is
// left nil, not zero, when vm_stat fails, because a zero would read as an
// exhausted machine and hold every spawn.
func Probe(proc string, sliceDir string) *Snapshot {
	totalBytes, _ := unix.SysctlUint64("hw.memsize")
	pageSize := sysctlSize("hw.pagesize")
	level := 0
	if v, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil {
		level = int(v)
	}

	var free, inactive, purgeable uint64
	haveCounters := false
	ctx, cancel := context.WithTimeout(context.Background(), vmStatTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "vm_stat").Output(); err == nil {
		var vmPageSize uint64
		if vmPageSize, free, inactive, purgeable, haveCounters = ParseVMStat(string(out)); haveCounters {
			pageSize = vmPageSize
		}
	}

	snap := ParseDarwinVMStats(totalBytes, pageSize, free, inactive, purgeable, level)
	if !haveCounters {
		snap.AvailableMB = nil
	}
	if snap.TotalMB == nil && snap.AvailableMB == nil && snap.SomeAvg10 == nil {
		return nil
	}
	return snap
}

// sysctlSize reads an integer sysctl that Darwin may export as either a 64-bit
// or a 32-bit value (hw.pagesize is 64-bit on current releases). Zero means
// unavailable.
func sysctlSize(name string) uint64 {
	if v, err := unix.SysctlUint64(name); err == nil {
		return v
	}
	if v, err := unix.SysctlUint32(name); err == nil {
		return uint64(v)
	}
	return 0
}
