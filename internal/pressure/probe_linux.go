//go:build linux

package pressure

import (
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"
)

// readUTF8File reads path and validates it as UTF-8, returning an error for
// either failure. os.ReadFile has no UTF-8 check on its own, so a non-UTF-8 pressure file
// would otherwise be read "successfully" and then simply fail to match any
// avg10= line, which is a silent nil/nil rather than the fallback to the
// host file that a slice-scoped read is supposed to take on any read
// failure. See probe.
func readUTF8File(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s: not valid UTF-8", path)
	}
	return string(data), nil
}

// Probe reads a fresh Snapshot from the given /proc root. proc=="" is never
// valid input -- callers pass the real /proc root -- but sliceDir=="" selects the host-pressure-file path rather
// than a slice one.
//
// MemAvailable/MemTotal are ALWAYS read from the host-wide proc root -- the
// admission floor asks "does this machine have room at all", and scoping it
// to a cgroup would let the fleet fill the machine as long as its own
// accounting looked fine.
//
// Pressure is different: when sliceDir is given, some/full avg10 are read
// from sliceDir/"memory.pressure" instead of the host's
// /proc/pressure/memory. The slice's own pressure excludes the desktop and
// anything else running outside the fleet cgroup, so it answers "is the
// FLEET what is under pressure" rather than "is anything on this machine
// under pressure" -- the reason the conductor injects it. If the slice file
// cannot be read (including: is not valid UTF-8, see readUTF8File), this
// falls back to the host /proc/pressure/memory exactly as when sliceDir is
// "".
func Probe(proc string, sliceDir string) *Snapshot {
	meminfoText, err := readUTF8File(filepath.Join(proc, "meminfo"))
	if err != nil {
		return nil
	}
	availableMB, totalMB := ParseMeminfo(meminfoText)

	hostPressurePath := filepath.Join(filepath.Join(proc, "pressure"), "memory")
	pressurePath := hostPressurePath
	if sliceDir != "" {
		pressurePath = filepath.Join(sliceDir, "memory.pressure")
	}

	var someAvg10, fullAvg10 *float64
	if pressureText, err := readUTF8File(pressurePath); err == nil {
		someAvg10, fullAvg10 = ParsePressure(pressureText)
	} else if sliceDir != "" {
		if hostText, hostErr := readUTF8File(hostPressurePath); hostErr == nil {
			someAvg10, fullAvg10 = ParsePressure(hostText)
		}
		// hostErr != nil: both figures stay nil, same as sliceDir == "" with
		// a failing host read.
	}

	return &Snapshot{
		AvailableMB: availableMB,
		TotalMB:     totalMB,
		SomeAvg10:   someAvg10,
		FullAvg10:   fullAvg10,
	}
}
