package limits

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// cgroupKeys are the control files the read-back cares about, in the order
// they are read.
var cgroupKeys = []string{"memory.high", "memory.max", "memory.swap.max"}

// scopeDir is the directory whose control files describe unit's scope.
//
// Not necessarily the process's own leaf directory. cgroup v2 control files
// always report a cgroup's *local* setting and never a limit inherited from an
// ancestor, so reading them out of the leaf is wrong in exactly the case the
// own-scope check was widened to accept: a process the no-internal-processes
// rule has pushed one or more levels BELOW its own scope. That leaf reports
// memory.high == "max", or carries no memory.high file at all when the
// controller was never enabled in the subtree, and the read-back would then call
// a limit fully in force on the enclosing scope either "still the kernel
// default" or "not delegated" — crying wolf about a delegation problem that does
// not exist.
//
// So walk back up to the <unit>.scope component and read there. Matching is
// exact-component equality for the same reason the own-scope check uses it: a
// prefix or substring match would find a colliding sibling unit. With no unit,
// or a path the unit does not appear in, this is the leaf — the caller has
// nothing better to go on, and the read-back refuses to classify such a read
// anyway.
func scopeDir(root, cgroupPath, unit string) string {
	components := strings.Split(strings.TrimLeft(cgroupPath, "/"), "/")
	scope := unit + ".scope"
	if unit != "" {
		if i := slices.Index(components, scope); i >= 0 {
			components = components[:i+1]
		}
	}
	// filepath.Join cleans the result. The cgroup path already has its leading
	// "/" trimmed, so nothing absolute is joined.
	return filepath.Join(root, "sys/fs/cgroup", strings.Join(components, "/"))
}

// readCgroup reads the control files of the scope pid is running under.
//
// "cgroup" is always the process's own membership path — the read-back matches
// and reports on that, verbatim — but the memory.* values come from the
// <unit>.scope directory that path sits at or below. See scopeDir for why those
// are not the same directory. Only the keys that EXIST are included; a scope
// directory with no control files in it at all still yields {"cgroup": path},
// which is what lets the read-back call an undelegated controller `dropped`
// rather than `unknown`.
//
// Any failure along the way — the process is gone, /proc is unreadable, the
// cgroup hierarchy is not v2 — collapses to an EMPTY map. A cgroup that cannot
// be read is not a crash; it is exactly the "unknown" case the read-back exists
// to handle.
//
// The utf8.Valid checks are load-bearing: cgroup path components may contain
// arbitrary non-UTF-8 bytes, and os.ReadFile is perfectly happy to hand them
// back. Without the explicit check the read-back would classify a limit
// against an undecodable path.
func readCgroup(pid int, unit string, root string) map[string]string {
	empty := map[string]string{}

	cgroupFile := filepath.Join(root, "proc", strconv.Itoa(pid), "cgroup")
	raw, err := os.ReadFile(cgroupFile)
	if err != nil || !utf8.Valid(raw) {
		return empty
	}

	path := ""
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "0::") {
			path = line[len("0::"):]
			break
		}
	}
	if path == "" {
		return empty
	}

	dir := scopeDir(root, path, unit)
	result := map[string]string{"cgroup": path}
	for _, key := range cgroupKeys {
		controlFile := filepath.Join(dir, key)
		// Any stat failure means the control file is "absent", not a failure —
		// only a file that exists and then fails to READ collapses the whole
		// result.
		if _, err := os.Stat(controlFile); err != nil {
			continue
		}
		value, err := os.ReadFile(controlFile)
		if err != nil || !utf8.Valid(value) {
			return empty
		}
		result[key] = strings.TrimSpace(string(value))
	}
	return result
}
