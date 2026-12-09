package limits

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/process"
)

// SliceOptions are EnsureSlice's two size strings.
//
// A struct rather than two adjacent string parameters, for the same reason
// cgroupRequest is: nothing can tell two size strings apart, and transposing
// them applies the swap ceiling as the memory ceiling and vice versa —
// silently, with the read-back reporting both applied.
type SliceOptions struct {
	MemoryHigh    string
	MemorySwapMax string
}

// sliceProperties is the unit-property name paired
// with the requested-map key it corresponds to, in the order the
// `systemctl set-property` argv lists them.
var sliceProperties = []struct{ property, key string }{
	{"MemoryHigh", "memory.high"},
	{"MemorySwapMax", "memory.swap.max"},
}

// SliceCgroupDir resolves the cgroup directory systemd created for
// "<name>.slice", or reports not-found.
//
// Resolved via `systemctl --user show -p ControlGroup --value <name>.slice`
// rather than joined by hand from name: systemd's dash-nesting can place
// "<name>.slice" under an implicit parent slice that the name alone does not
// reveal — only systemd itself knows where a given unit actually ended up.
//
// The bool covers both "the command failed" (a Run error, a non-zero exit, an
// injected seam returning an error) and "the command succeeded with an empty
// answer" (a unit that does not exist yet) — the caller cannot tell those
// apart from this return alone and, per EnsureSlice's contract, must not try:
// either one is "failed to observe", never "observed empty".
//
// PRECONDITION on name, which this package does not itself check: it must
// already have been through internal/config's RequireSliceName, whose
// sliceNamePattern (validate.go, `^[A-Za-z0-9_][A-Za-z0-9_.-]*$`) is applied
// to fleet.slice in load.go. name goes below as a bare positional argv word,
// so a leading "-" would be read by systemctl as a flag rather than as a unit
// — "-Hevil.example.com" is --host, and aims this command over SSH at a host
// a config file named. That anchored first character is the whole defense;
// nothing here re-checks it, and any other caller owes it the same.
//
// root is injectable exactly like readCgroup's, so a test can point this at a
// fake filesystem under a tmpdir instead of the real /sys/fs/cgroup.
func SliceCgroupDir(name string, platform Platform, root string) (string, bool) {
	result, err := platform.Run.Run(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", name + ".slice"},
		process.Options{NoCheck: true, Timeout: SystemdTimeout},
	)
	if err != nil || !result.OK() {
		return "", false
	}
	controlGroup := strings.TrimSpace(result.Stdout)
	if controlGroup == "" {
		return "", false
	}
	return filepath.Join(root, "sys/fs/cgroup", strings.TrimLeft(controlGroup, "/")), true
}

// EnsureSlice imposes the fleet-wide slice ceiling and reads back whether it
// took.
//
// "systemctl --user set-property --runtime <name>.slice MemoryHigh=…
// MemorySwapMax=…" has the exact same silent-no-op failure mode Apply's
// package doc describes for "systemd-run --scope": it can exit 0 against a
// slice that ends up with no memory.high file in it at all, because the
// memory controller was never delegated to this user session. From the exit
// code alone that is indistinguishable from a limit that took, so this needs
// the same read-back the per-pane confirm does — resolved via SliceCgroupDir
// rather than a poll, because there is no spawned process here to wait for.
//
// Classification follows classify's trichotomy, with one deliberate
// difference for the "unreadable" case: classify only ever reads a cgroup it
// has already PROVEN (by polling) is the target process's own, so
// a missing control file there is real signal about delegation and is
// reported dropped. Here there is no such proof — only a resolved directory —
// so a missing or unreadable control file is unknown ("failed to observe"),
// never dropped; only a control file that is readable and still shows the
// kernel default "max" is dropped. Like Apply, this never panics on a caller's
// behalf via an error return: set-property failing (a Run error, a non-zero
// exit, or an injected seam returning an error) drops every requested key
// with a reason naming the failure, rather than propagating.
//
// Only the non-empty values among opts.MemoryHigh/opts.MemorySwapMax are
// requested; with neither set, this is a no-op and returns an entirely empty
// Plan without calling platform.Run at all — nothing was asked for, so there
// is nothing to journal.
//
// name carries the same PRECONDITION SliceCgroupDir's doc comment states, for
// the same reason and against the same argv: "<name>.slice" is a bare
// positional word in the set-property command below, so name must already
// have passed internal/config's RequireSliceName (sliceNamePattern in
// validate.go, applied to fleet.slice in load.go). This package accepts any
// string.
//
// Requested keeps whatever spelling the caller passed ("max" or "infinity")
// — it is what classification and the journal show. The set-property argv is
// built separately, through toPropertyValue, because only "infinity" is valid
// there; see that function for why.
func EnsureSlice(name string, opts SliceOptions, platform Platform, root string) Plan {
	unit := name + ".slice"

	var requested []RequestedLimit
	for _, pair := range []RequestedLimit{
		{"memory.high", opts.MemoryHigh},
		{"memory.swap.max", opts.MemorySwapMax},
	} {
		if pair.Value != "" {
			requested = append(requested, pair)
		}
	}
	if len(requested) == 0 {
		return Plan{}
	}

	properties := make([]string, 0, len(requested))
	for _, pair := range sliceProperties {
		if value, ok := requestedValue(requested, pair.key); ok {
			properties = append(properties, pair.property+"="+toPropertyValue(value))
		}
	}

	argv := append([]string{"systemctl", "--user", "set-property", "--runtime", unit}, properties...)
	result, err := platform.Run.Run(argv, process.Options{NoCheck: true, Timeout: SystemdTimeout})
	if err != nil {
		return sliceAllDropped(unit, requested, fmt.Sprintf("set-property: %s", err))
	}
	if !result.OK() {
		return sliceAllDropped(unit, requested, fmt.Sprintf("set-property: %s", result.Describe()))
	}

	cgroupDir, ok := SliceCgroupDir(name, platform, root)
	if !ok {
		return sliceAllUnknown(unit, requested, fmt.Sprintf("could not resolve %s's ControlGroup", unit))
	}

	return classifySlice(unit, requested, cgroupDir)
}

// requestedValue looks key up in an ordered requested slice.
func requestedValue(requested []RequestedLimit, key string) (string, bool) {
	i := slices.IndexFunc(requested, func(r RequestedLimit) bool { return r.Key == key })
	if i < 0 {
		return "", false
	}
	return requested[i].Value, true
}

// sliceAllDropped reports every requested key dropped for one shared reason —
// "observed missing". One entry per key rather than a single undifferentiated
// line, matching applyCgroup: the journal has to show exactly which keys did
// not take.
func sliceAllDropped(unit string, requested []RequestedLimit, reason string) Plan {
	dropped := make([]string, 0, len(requested))
	for _, r := range requested {
		key, value := r.Key, r.Value
		dropped = append(dropped, fmt.Sprintf("%s=%s: %s", key, value, reason))
	}
	return Plan{Dropped: dropped, Requested: requested, Unit: unit}
}

// sliceAllUnknown reports every requested key unknown for one shared reason —
// "failed to observe". Never dropped: see EnsureSlice's doc comment for why
// the two are not interchangeable here.
func sliceAllUnknown(unit string, requested []RequestedLimit, reason string) Plan {
	unknown := make([]string, 0, len(requested))
	for _, r := range requested {
		key := r.Key
		unknown = append(unknown, fmt.Sprintf("%s: failed to observe — %s", key, reason))
	}
	return Plan{Unknown: unknown, Requested: requested, Unit: unit}
}

// readControlFileForJournal is the best-effort content of a control file, for
// an already-applied journal line ONLY — never consulted to decide
// applied/dropped/unknown.
//
// Mirrors classify's "unset" fallback: an explicitly unlimited
// request is applied regardless of what — if anything — the kernel's control
// file says, so a missing or unreadable file here must degrade to a less
// informative journal string, never to a different verdict. A stat failure
// that means "does not exist" reports "unset"; any other stat or read failure
// (including invalid UTF-8) reports "unreadable".
//
// Only ENOENT is distinguished (via os.IsNotExist): ENOTDIR, EBADF, and ELOOP
// report "unreadable" rather than "unset". The observable difference is
// confined to this one journal word inside an already-"applied" line; the
// verdict (applied, never dropped or unknown) is identical either way. All
// three of those errnos are unreachable in practice: cgroupfs contains no
// symlinks, which rules out ELOOP (and EBADF, which some platforms report for
// a loop), and every component of a live cgroup path is a directory, which
// rules out ENOTDIR.
func readControlFileForJournal(controlFile string) string {
	if _, err := os.Stat(controlFile); err != nil {
		if os.IsNotExist(err) {
			return "unset"
		}
		return "unreadable"
	}
	content, err := os.ReadFile(controlFile)
	if err != nil || !utf8.Valid(content) {
		return "unreadable"
	}
	return strings.TrimSpace(string(content))
}

// classifySlice judges each requested key against the slice's resolved cgroup
// directory.
//
// Mirrors classify's table — see EnsureSlice's doc comment for the one
// deliberate difference (a missing/unreadable control file here is unknown,
// not dropped, because there is no poll behind cgroupDir proving it is
// genuinely the slice's own the way confirm proves a scope). Everything else
// agrees, including this: an explicitly unlimited
// request ("max"/"infinity", case-insensitive) is always applied, checked
// FIRST and short-circuiting the file read entirely — a slice deliberately
// left uncapped must never be reported as a delegation failure just because
// there is nothing for the kernel to have written.
//
// A non-UTF-8 control file is a read error. os.ReadFile is happy with the
// bytes, so utf8.Valid is checked explicitly and takes the same unknown branch
// — never a different verdict.
func classifySlice(unit string, requested []RequestedLimit, cgroupDir string) Plan {
	var applied, dropped, unknown []string
	for _, r := range requested {
		key, value := r.Key, r.Value
		controlFile := filepath.Join(cgroupDir, key)

		if unlimitedValues[strings.ToLower(value)] {
			applied = append(applied, fmt.Sprintf(
				"%s=%s (kernel: %s)", key, value, readControlFileForJournal(controlFile),
			))
			continue
		}

		if _, statErr := os.Stat(controlFile); statErr != nil {
			if os.IsNotExist(statErr) {
				unknown = append(unknown, fmt.Sprintf(
					"%s: failed to observe — no %s file at %s", key, key, controlFile,
				))
			} else {
				unknown = append(unknown, fmt.Sprintf("%s: failed to observe — %s", key, statErr))
			}
			continue
		}

		content, err := os.ReadFile(controlFile)
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("%s: failed to observe — %s", key, err))
			continue
		}
		if !utf8.Valid(content) {
			unknown = append(unknown, fmt.Sprintf(
				"%s: failed to observe — invalid UTF-8 in %s", key, controlFile,
			))
			continue
		}

		actual := strings.TrimSpace(string(content))
		if actual == "max" {
			dropped = append(dropped, fmt.Sprintf(
				"%s: still the kernel default 'max' — "+
					"controllers not delegated to this user session, or the property was refused",
				key,
			))
		} else {
			// Deliberately NOT comparing the exact byte value: "8G" against
			// 8589934592 would mean reimplementing systemd's size grammar
			// for zero extra detection power on the one failure this exists
			// to catch — the control file not existing at all.
			applied = append(applied, fmt.Sprintf("%s=%s (kernel: %s)", key, value, actual))
		}
	}

	return Plan{
		Applied:   applied,
		Dropped:   dropped,
		Unknown:   unknown,
		Requested: requested,
		Unit:      unit,
	}
}
