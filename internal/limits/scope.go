package limits

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"

	"github.com/tehomio/lotan/internal/process"
)

// ScopeProperties renders the -p property values for systemd-run, one per
// non-empty input, in the order MemoryHigh, MemoryMax, MemorySwapMax.
//
// Each value is translated via toPropertyValue before rendering: the caller may
// pass "max" (accepted by parse_size and config as meaning unlimited), but only
// "infinity" is valid on a systemd unit property — see toPropertyValue for the
// measured failure this avoids.
func ScopeProperties(memoryHigh, memoryMax, memorySwapMax string) []string {
	pairs := []struct{ name, value string }{
		{"MemoryHigh", memoryHigh},
		{"MemoryMax", memoryMax},
		{"MemorySwapMax", memorySwapMax},
	}
	properties := []string{}
	for _, pair := range pairs {
		if pair.value != "" {
			properties = append(properties, pair.name+"="+toPropertyValue(pair.value))
		}
	}
	return properties
}

// ScopeArgv is the full systemd-run invocation wrapping argv.
//
// --scope (not --service) runs the command as a child of the caller, inheriting
// cwd and environment — see the package doc for why that is required. --collect
// garbage-collects the transient unit once it exits so scopes don't accumulate.
// --quiet suppresses the "Running as unit: …" line so it never lands in the
// pane's own output.
//
// executable has NO default on purpose: it is a required positional
// parameter. It must be the
// absolute path Platform.Which resolved, never the bare name: the spawn resolves
// argv[0] against the SPAWNED process's environment PATH, not the parent's,
// which is what Which searched. A bare "systemd-run" is therefore validated on
// one PATH and executed from another, and any worker env that touches PATH
// silently decouples the two. Threading the resolved path through also closes
// the window between the probe and the spawn, in which the name could come to
// resolve somewhere else. A default here would let a call site forget.
//
// sliceName, when non-empty, adds --slice=<name>.slice so the pane's scope is
// created as a child of the fleet-wide slice ensure_slice set the ceiling on,
// rather than under the default per-user slice — that parentage is what lets the
// slice's memory.pressure and reclaim actually cover the panes nested under it,
// which is what derived_ceiling sizes the fleet against; it is not a hard cap
// the kernel refuses to exceed. Empty means today's behaviour unchanged, for a
// caller that has not set up a fleet slice.
func ScopeArgv(unit string, properties []string, argv []string, executable string, sliceName string) []string {
	result := []string{executable, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit}
	if sliceName != "" {
		result = append(result, "--slice="+sliceName+".slice")
	}
	for _, prop := range properties {
		result = append(result, "-p", prop)
	}
	result = append(result, "--")
	return append(result, argv...)
}

// ScopeProbe is whether a scope can be created, and the exact binary that would
// create it.
//
// The executable rides back with the verdict rather than being re-resolved at
// the spawn site, because the whole value of the probe is that it tested *the
// binary it hands over* — see ScopeArgv for why a bare name would be validated
// against one PATH and executed against another.
//
// NEITHER field has a zero-value meaning, deliberately. The empty ScopeProbe{}
// is a SUCCESS (Reason empty) carrying no binary at all; that value becomes
// argv[0] == "" and surfaces as an unactionable exec failure. ProbeScope is the
// only constructor in this package and never produces it, and every consumer
// must keep it that way rather than hand-building one.
type ScopeProbe struct {
	// Reason is empty when a scope can be created; otherwise a one-line
	// reason it cannot.
	Reason string
	// Executable is the ABSOLUTE path to systemd-run. Only meaningful when
	// Reason is empty.
	Executable string
}

// ProbeScope answers "can a scope be created, and with which binary?".
//
// See the package doc for why this exists alongside the read-back rather than
// instead of it: this answers "will wrapping kill the pane?", not "did the limit
// apply?".
//
// sliceName must be threaded through to the probe invocation itself, not just
// the eventual spawn: a host that rejects --slice (an old systemd, a session
// with no permission to nest under it) needs to fail here, cleanly, rather than
// at the real spawn where the only recourse left is dropping the pane's own
// memory limit along with it.
//
// platform is taken BY VALUE, so there is no nil to guard. That is the whole
// of the package's split — *Platform where nil means the package default
// (Apply, Confirm), Platform everywhere else (SliceCgroupDir, EnsureSlice).
func ProbeScope(properties []string, platform Platform, sliceName string) ScopeProbe {
	found, err := platform.Which("systemd-run")
	if err != nil {
		// Which is an injected seam too; a probe that propagates its failure
		// defeats its own purpose.
		return ScopeProbe{Reason: fmt.Sprintf("systemd-run failed: %s", err), Executable: ""}
	}
	if found == "" {
		return ScopeProbe{Reason: "systemd-run is not on PATH", Executable: ""}
	}
	// A PATH carrying an EMPTY entry (a leading or trailing colon — PATH=:$PATH,
	// PATH=/usr/bin:, an ordinary operator misconfiguration) resolves against
	// the CWD and hands back the bare name, and a relative entry hands back a
	// relative path. Either one puts an argv[0] with no "/" into the spawn,
	// which sends the exec back to a PATH search against the env it was given —
	// the very mismatch ScopeArgv exists to close, reopened by the resolver
	// rather than by the caller. The worker's CWD is the run's worktree, which
	// the agent itself writes into. Making it absolute is correct rather than
	// merely safe here because the probe and the spawn share this process's CWD,
	// so it names the same file the probe actually tested.
	resolved, err := filepath.Abs(found)
	if err != nil {
		return ScopeProbe{Reason: fmt.Sprintf("systemd-run failed: %s", err), Executable: ""}
	}
	unit := ScopeUnit("probe", randomHex8())
	result, err := platform.Run.Run(
		ScopeArgv(unit, properties, []string{"true"}, resolved, sliceName),
		process.Options{NoCheck: true, Timeout: SystemdTimeout},
	)
	if err != nil {
		return ScopeProbe{Reason: fmt.Sprintf("systemd-run failed: %s", err), Executable: ""}
	}
	if !result.OK() {
		return ScopeProbe{
			Reason:     "systemd-run --user --scope failed: " + result.Describe(),
			Executable: "",
		}
	}
	return ScopeProbe{Reason: "", Executable: resolved}
}

// randomHex8 is 8 hex characters of randomness, enough to keep two concurrent
// probes from colliding on a unit name. Only the uniqueness matters, so four
// random bytes say it directly.
func randomHex8() string {
	var buf [4]byte
	// crypto/rand.Read never returns an error on any supported platform (it
	// panics instead if the OS entropy source is unavailable), so there is no
	// error path to fold into a probe reason here.
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// lookPath is the production Platform.Which: exec.LookPath, mapped onto
// a two-outcome contract.
//
// "Not on PATH" is ("", nil), and only a seam-level failure is
// a non-nil error, because ProbeScope turns those two into DIFFERENT dropped
// reasons.
//
// exec.ErrDot is treated as FOUND. Go returns a path ALONGSIDE that sentinel
// when the name resolved through a relative PATH entry (including the empty
// entry that means "."), and honouring it as an error would turn an ordinary
// operator misconfiguration into "systemd-run failed". It is found, and
// ProbeScope then makes it absolute.
func lookPath(name string) (string, error) {
	path, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrDot) {
		return path, nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return path, nil
}

// cgroupRequest carries applyCgroup's parameters.
//
// A struct rather than a parameter list: MemoryHigh, MemoryMax and MemorySwapMax
// are three adjacent strings nothing can tell apart, and the package doc spells
// out that MemoryHigh throttles via reclaim while MemoryMax SIGKILLs — a
// transposition here silently inverts which consequence a pane gets.
type cgroupRequest struct {
	RunID         string
	Token         string
	MemoryHigh    string
	MemoryMax     string
	MemorySwapMax string
	SliceName     string
}

// applyCgroup imposes Layer 2, appending to dropped in place, and returns the
// argv prefix, the unit name, and the ordered []RequestedLimit the
// read-back classifies against.
func applyCgroup(platform *Platform, req cgroupRequest, dropped *[]string) ([]string, string, []RequestedLimit) {
	var none []RequestedLimit

	properties := ScopeProperties(req.MemoryHigh, req.MemoryMax, req.MemorySwapMax)
	if len(properties) == 0 {
		*dropped = append(*dropped, "cgroup: enabled but no memory limit is configured — nothing to apply")
		return nil, "", none
	}

	probe := ProbeScope(properties, *platform, req.SliceName)
	if probe.Reason != "" {
		// One entry per requested key, each naming both the key and the
		// reason, so the journal shows exactly what was dropped and why — not
		// just an undifferentiated "cgroup failed" line. These are DROPPED, not
		// unknown: the probe observed the limit could not be imposed, which is
		// a different fact from failing to observe whether it was.
		for _, pair := range requestedPairs(req) {
			*dropped = append(*dropped, fmt.Sprintf("%s=%s: cgroup: %s", pair.Key, pair.Value, probe.Reason))
		}
		return nil, "", none
	}

	unit := ScopeUnit(req.RunID, req.Token)
	// probe.Executable, not "systemd-run": the spawn must exec the very binary
	// the probe validated. See ScopeArgv.
	argvPrefix := ScopeArgv(unit, properties, nil, probe.Executable, req.SliceName)
	return argvPrefix, unit, requestedPairs(req)
}

// requestedPairs is the requested memory limits in the ONE canonical insertion
// order — memory.high, memory.max, memory.swap.max — with the empty ones
// dropped.
//
// Both call sites in applyCgroup go through this rather than repeating the
// literal triple, because that order is what Plan.Requested's iteration order
// becomes and therefore what the journal's line order becomes; two copies could
// drift and only the journal text would say so.
func requestedPairs(req cgroupRequest) []RequestedLimit {
	all := []RequestedLimit{
		{"memory.high", req.MemoryHigh},
		{"memory.max", req.MemoryMax},
		{"memory.swap.max", req.MemorySwapMax},
	}
	out := make([]RequestedLimit, 0, len(all))
	for _, pair := range all {
		if pair.Value != "" {
			out = append(out, pair)
		}
	}
	return out
}
