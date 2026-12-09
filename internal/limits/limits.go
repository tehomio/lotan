// Package limits is the CPU-affinity and cgroup-scope platform surface, fully
// injectable.
//
// Limits live in their own package rather than as another string glued onto
// worker argv because imposing a limit needs *two* independent probes that a
// plain argv prefix has no room for: a preflight check of whether wrapping the
// command is even survivable, and a post-spawn read-back of whether it actually
// took effect. Neither is a shell concern; both are platform concerns, and they
// belong next to each other so the caller gets one Plan it can journal instead
// of stitching results from two call sites together.
//
// Layer 1 (CPU) is sched_setaffinity plus nice on this process — inherited by
// every child, so nproc and cargo's default -j see the restricted count for
// free. Layer 2 (memory) wraps the spawn in `systemd-run --user --scope` with
// `-p MemoryHigh=…` / `-p MemoryMax=…` / `-p MemorySwapMax=…`. MemoryHigh is the
// working knob — it throttles/reclaims without killing, so a pane that briefly
// spikes keeps working — and MemoryMax is only a backstop against a genuinely
// runaway process; MemoryHigh is what you tune, MemoryMax is what you set once
// and forget. --scope (not --service) is load-bearing: a scope runs the command
// as a *child* of the caller, inheriting cwd and environment, which is required
// because the pane is created inside the run's worktree and that is exactly
// where the agent must run — a --service unit would start detached, in the wrong
// directory, with a stripped environment.
//
// The probe and the read-back answer different questions and neither
// substitutes for the other. ProbeScope asks "will wrapping this command even
// kill the pane?" — on a host with no systemd user session, `systemd-run --user
// --scope` exits non-zero immediately, and without the probe the agent would
// never run at all. The read-back asks "did the limit actually apply?" — the
// measured failure this whole package exists for is systemd-run exiting 0,
// printing "Running as unit: …", and creating a scope with *no* memory.max file
// in it whatsoever, because the memory controller was never delegated to this
// user session. A host can pass the probe and fail the read-back at the same
// time; only the read-back catches that case, and only the probe catches a host
// with no user session to begin with. Delegation is a one-time root action per
// host, documented elsewhere and never automated by this package.
//
// Apply never returns an error. Every failure, from an unavailable syscall to
// an undelegated controller, becomes a Dropped string in the returned Plan. A
// limit that cannot be imposed must never stop a pane from working, and a
// freshly rebuilt or unprivileged host must never stop the fleet from running —
// it just runs unconfined and says so in the journal. That contract covers the
// Platform seams too: a downstream caller can inject its own OnlineCPUs /
// SetAffinity / SetNice / Which, and every one of those is handled by an
// `if err != nil` drop rather than by propagating, because an injected seam
// failing in an unanticipated way must drop the same way a stdlib one would.
//
// Linux-only by accepted decision: CPU affinity, nice, and cgroup v2 are all
// Linux concepts, and the cpu *controller* specifically is not delegated even on
// a correctly configured host (CPUAccounting is deprecated as of systemd 261 and
// silently ignored), so CPU is capped by affinity + nice alone — this package
// never emits CPUQuota/CPUWeight. On a non-Linux host every syscall seam guards
// itself and reports a drop instead of crashing; that guard is the //go:build
// split between seams_linux.go and seams_other.go. There are no portability
// shims beyond that.
//
// A third layer, EnsureSlice, sits above both and is fleet-wide rather than
// per-pane: a parent <name>.slice cgroup carrying the FLEET's memory ceiling,
// while each pane's own --scope MemoryHigh (Layer 2 above) stays the per-run
// guard. Neither number is a hard cap the kernel refuses to exceed — MemoryHigh
// is a soft reclaim threshold, the slice carries no MemoryMax either, and the
// ONLY hard cap on pane count is zellij.max_panes — so "how many panes across
// how many domains" is an admission policy the caller keeps, never one the
// kernel keeps for it: derived_ceiling turns the slice ceiling and the
// per-worker MemoryHigh into the one pane-count number that stays consistent
// with what the kernel is actually reclaiming against, instead of two
// hand-maintained numbers that can drift apart. ensure_slice needs its own
// read-back for exactly the reason the per-pane read-back does: `systemctl
// --user set-property` can exit 0 against a slice that ends up with no
// memory.high file in it at all, because the memory controller was never
// delegated — indistinguishable from a limit that took by exit code alone.
// Unlike the per-pane read-back, there is no spawned process to poll into
// existence, so ensure_slice instead resolves the slice's cgroup directory once
// via `systemctl --user show -p ControlGroup` — never constructed by hand,
// because systemd's dash-nesting can place <name>.slice under an implicit
// parent slice that the name alone does not reveal.
package limits

import (
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// ConfirmAttempts is how many times the read-back polls for a freshly spawned
// child to appear in its scope. systemd-run creates the unit and moves the
// child into it asynchronously, so an immediate read can still see the parent's
// (unrestricted) cgroup.
const ConfirmAttempts = 40

// ConfirmInterval is the pause between those attempts — 2 seconds total.
const ConfirmInterval = 50 * time.Millisecond

// SystemdTimeout is how long any one systemd-run/systemctl call in this package
// may take.
//
// These are local, bus-mediated calls that normally return in milliseconds; the
// bound exists so a wedged or unresponsive systemd costs a pane its limits
// rather than hanging the spawn — or, for ensure_slice, hanging the conductor's
// whole conduct-start.
const SystemdTimeout = 10 * time.Second

// unitSafe matches the characters systemd does NOT allow in a unit name (as
// narrowed by ScopeUnit). Anything it matches gets replaced.
var unitSafe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// unitMaxLen bounds a generated unit name. systemd's own unit-name limit is
// 256; this leaves headroom for the ".scope" suffix systemd appends and for the
// sanitized token/run id.
const unitMaxLen = 200

// unlimitedValues are the requested memory values that mean "no limit" and can
// therefore never be reported as dropped, no matter what the kernel's own
// cgroup file says.
var unlimitedValues = map[string]bool{"max": true, "infinity": true}

// deletedSuffix is what the kernel appends to a /proc/<pid>/cgroup line whose
// directory has already been removed — routine here, because --collect reaps
// the scope the moment a short-lived agent exits.
const deletedSuffix = " (deleted)"

// RequestedLimit is one requested cgroup control file and the value asked for it.
type RequestedLimit struct {
	Key   string // control file, e.g. "memory.high"
	Value string // as the caller spelled it ("max"/"infinity" kept verbatim)
}

// Plan is what was asked for and what happened to it.
//
// Applied / Dropped / Unknown are human-readable strings, not machine-matched
// codes — they are written straight into a journal line for a person to read.
// Requested is the machine-readable map the read-back needs to classify
// against; ArgvPrefix is what the caller prepends to the agent's own argv
// (empty when cgroup wrapping was skipped or failed).
//
// Dropped and Unknown are never folded together anywhere in this package:
// Dropped means "observed missing", Unknown means "could not observe". Two
// different operator actions hang off that distinction.
type Plan struct {
	ArgvPrefix []string
	Applied    []string
	Dropped    []string
	Unknown    []string
	// Requested is an ordered slice, NOT a Go map. The read-back's classifier
	// ranges it in slice order, and that order is the order of the
	// applied/dropped/unknown strings that land in the journal. The canonical
	// order is memory.high, memory.max, memory.swap.max.
	Requested []RequestedLimit
	Unit      string
}

// JournalFields renders the plan for a journal line.
//
// The three entries are SLICES, never nil: a nil Go slice marshals to JSON
// null instead of [].
func (p Plan) JournalFields() map[string]any {
	return map[string]any{
		"applied": toList(p.Applied),
		"dropped": toList(p.Dropped),
		"unknown": toList(p.Unknown),
		"unit":    p.Unit,
	}
}

// toList copies a possibly-nil slice into a guaranteed-non-nil one.
func toList(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// Platform is every side-effecting seam this package touches, injectable for
// tests.
//
// Production code gets DefaultPlatform (real syscalls, a real process.Runner,
// a real PATH lookup); tests build a Platform from fakes so no test needs root,
// a systemd user session, cgroup delegation, or a particular core count.
type Platform struct {
	// SetAffinity pins this process to the given CPUs.
	SetAffinity func(cpus []int) error
	// SetNice applies a niceness INCREMENT and returns the resulting ABSOLUTE
	// niceness — what os.nice itself returns, not an echo of the increment.
	// See setNice for why the return value is the only honest thing to
	// journal.
	SetNice func(increment int) (int, error)
	// OnlineCPUs is the set of CPUs this process may actually use right now.
	OnlineCPUs func() ([]int, error)
	// Run is the subprocess seam.
	Run process.Runner
	// Which resolves a program name on PATH. It returns ("", nil) for "not on
	// PATH" and a non-nil error for "the seam itself failed". Those two
	// produce DIFFERENT dropped reasons ("systemd-run is not on PATH"
	// versus "systemd-run failed: <err>").
	Which func(name string) (string, error)
	// ReadCgroup takes the pid AND the scope unit to read against: the control
	// files that describe a limit live on the <unit>.scope directory, which is
	// not always the pid's own leaf cgroup — see scopeDir.
	ReadCgroup func(pid int, unit string) map[string]string
	// Sleep is the read-back's pause between polls.
	Sleep func(d time.Duration)
}

// DefaultPlatform is the production Platform: real syscalls, a real
// process.Runner, a real PATH lookup, a real /proc and /sys read, and a real
// sleep.
//
// It is a function rather than a package-level var so a caller cannot mutate
// the production seams out from under another caller.
func DefaultPlatform() Platform {
	return Platform{
		SetAffinity: setAffinity,
		SetNice:     setNice,
		OnlineCPUs:  onlineCPUs,
		Run:         process.Default,
		Which:       lookPath,
		ReadCgroup: func(pid int, unit string) map[string]string {
			return readCgroup(pid, unit, "/")
		},
		Sleep: time.Sleep,
	}
}

// ScopeUnit builds a `systemd-run --unit=` name unique to one spawn.
//
// Unit names are held to [A-Za-z0-9_.-] here — stricter than systemd's own
// grammar, which also allows ':', and deliberately so: nothing this package
// builds a name from needs a colon, and the narrower class is one fewer
// character to reason about in a name that reaches a shell-adjacent argv. A
// bead id or run id can carry anything a tracker allows (slashes, spaces, …),
// so both pieces are sanitized independently before joining.
func ScopeUnit(runID, token string) string {
	unit := "tevel-worker-" + unitSafe.ReplaceAllString(runID, "-") + "-" + unitSafe.ReplaceAllString(token, "-")
	// The sanitizer above leaves only ASCII behind; truncating on runes says
	// that without depending on it.
	runes := []rune(unit)
	if len(runes) > unitMaxLen {
		return string(runes[:unitMaxLen])
	}
	return unit
}

// toPropertyValue translates what an unlimited request must spell on the wire
// to systemd, versus what it may be spelled as by a caller or by the kernel's
// own control file.
//
// "max" and "infinity" are NOT interchangeable to systemd itself, even though
// parse_size (and this codebase's config) accept both as meaning "no limit".
// "max" is the spelling the cgroup *control file* reports — `cat memory.high`
// genuinely prints max — but it is invalid as a *unit property* value: measured
// on a real host, both `systemctl --user set-property … MemoryHigh=max` and
// `systemd-run --user --scope -p MemoryHigh=max -- true` exit 1 ("Failed to
// parse MemoryHigh= value 'max': Invalid argument"), while the identical
// commands with MemoryHigh=infinity exit 0. So every value about to be rendered
// into a -p or set-property argument is translated here to the property
// vocabulary; the read-back side must keep comparing against the control file's
// own "max" — translating on read-back too would be comparing the wrong
// vocabulary to itself.
func toPropertyValue(value string) string {
	if unlimitedValues[strings.ToLower(value)] {
		return "infinity"
	}
	return value
}
