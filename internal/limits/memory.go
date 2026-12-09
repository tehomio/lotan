package limits

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// -- unreclaimable-memory detection ---------------------------------------
//
// `MemoryHigh` is safe to cross because the kernel reclaims the excess and
// lets the pane keep working. That guarantee has a precondition: the excess
// has to be RECLAIMABLE. Under `MemorySwapMax=0` it need not be, and when it
// is not the ceiling stops being a throttle and becomes a deadlock — the task
// parks in `__mem_cgroup_handle_over_high` and every allocation on the host
// queues behind it in direct reclaim. Nothing resolves it: `memory.high` does
// not kill, so with `memory.max` empty the pane never dies and `memory.events`
// reads a climbing `high` against `oom_kill 0`.
//
// This is measured, not inferred (bead tevel-pv6gr): a real pane wedged 14h in
// exactly this state, holding shmem 7993 MB against a high of 8192 MB — under
// the ceiling on shmem alone — with anon 557 MB on top, which is what actually
// pinned it: 7993 + 557 = 8550 MB, over. It is the one pane failure the
// scheduler can PROVE rather than guess at, which is why it does not go
// through the stall heuristic's grace-and-settle dance.

// ParseMemoryStat is `memory.stat`'s `key value` lines as ints, unparseable
// lines skipped.
//
// Pure — no I/O, no clock — so the edge cases are provable from fixture strings
// without a cgroup hierarchy to read. A line with other than exactly two fields,
// or a second field that strconv.ParseInt cannot parse (base-10 int64: optional
// sign, ASCII digits; anything else fails), is skipped rather than failing the
// whole parse; a duplicated key takes its LAST occurrence, matching a plain map
// assignment in a loop. The empty map for empty input is non-nil.
//
// Values are parsed with strconv.ParseInt (base 10): the kernel's own
// `memory.stat` only ever contains plain ASCII integers, so underscores and
// non-ASCII digits are rejected (the line is skipped).
//
// A value exceeding int64 is skipped (ParseInt reports an error) — the same
// int64 bound documented on ParseControlSize below. Unreached against real
// kernel output: no memory.stat counter comes anywhere near 2^63 bytes.
func ParseMemoryStat(text string) map[string]int64 {
	stats := map[string]int64{}
	for line := range strings.Lines(text) {
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
			stats[parts[0]] = n
		}
	}
	return stats
}

// kernelUnlimited is the literal a cgroup v2 size control file reads back
// when no limit is set.
//
// Unlike ParseSize's unlimitedValues, this is a single,
// case-sensitive literal — a control file the kernel writes is never spelled
// "MAX" or "infinity"; only a human-authored systemd unit config can be. A
// spelling this parser does not recognize simply fails the strconv.ParseInt
// (base-10 int64: optional sign, ASCII digits; anything else fails) below
// and returns nil, the same answer as any other garbage — this constant does
// not need to defend against a case variant nothing ever produces.
const kernelUnlimited = "max"

// ParseControlSize is a cgroup v2 size control file as bytes, or nil for "no
// limit".
//
// Distinct from ParseSize, which reads the SYSTEMD grammar a human writes in
// config ("8G"). This reads what the KERNEL writes back: a bare byte count,
// or the literal "max". Keeping them apart matters — ParseSize accepts
// "infinity", which no control file ever contains, and a control file's bare
// digits would silently parse as bytes under either, hiding which side of the
// boundary a caller was on.
//
// strings.TrimSpace trims first — Unicode white space only, so U+001C-U+001F
// are kept and make the parse fail. The parse itself is strconv.ParseInt
// (base 10), so "1_000" and non-ASCII digits like "\u0665" are refused (nil);
// memory_test.go pins both.
//
// A byte count exceeding int64 reports nil — the same bound ParseSize already
// takes for the same reason.
func ParseControlSize(text string) *int64 {
	stripped := strings.TrimSpace(text)
	if stripped == kernelUnlimited {
		return nil
	}
	if n, err := strconv.ParseInt(stripped, 10, 64); err == nil {
		return &n
	}
	return nil
}

// MemoryState is one scope's memory accounting, and whether it can ever get
// back under.
//
// Byte counts throughout, straight from the control files. High and SwapMax
// are nil when the kernel reports "max", NEVER a pointer to 0 — a zero
// SwapMax is a real and load-bearing value (it is precisely the setting that
// creates the deadlock), so conflating it with "unlimited" would invert the
// very condition this type exists to detect.
type MemoryState struct {
	Current int64
	High    *int64
	SwapMax *int64
	Anon    int64
	Shmem   int64
}

// Unreclaimable is the bytes that cannot be freed by any amount of reclaim.
//
// ANONYMOUS MEMORY COUNTS, NOT JUST SHARED. This is the part that is easy to
// get wrong and was got wrong first: anonymous pages have no backing store
// other than swap, exactly as tmpfs pages do not, so MemorySwapMax=0 pins
// both. Only file-backed page cache stays droppable.
//
// The distinction decided the real case (bead tevel-pv6gr): the pane that
// wedged held shmem 7993 MB against a high of 8192 MB, so a `shmem >= high`
// test — the obvious reading of "unreclaimable shared memory" — would have
// stayed quiet through the entire 14-hour incident. Adding its 557 MB of anon
// gives 8550 MB, which is over, and which is why it could never come back
// down.
//
// Zero when swap is permitted at all — nil SwapMax (kernel "max") or any
// non-zero value: with somewhere to page out to, neither anon nor shmem is
// structurally stuck, and whether the host then thrashes is a question about
// swap sizing rather than about a ceiling that cannot be satisfied.
//
// Anon+Shmem can in principle overflow int64; unreached against real kernel
// output, since both fields are read from an actual host's memory.stat and
// neither approaches 2^63 bytes.
func (m MemoryState) Unreclaimable() int64 {
	if m.SwapMax == nil || *m.SwapMax != 0 {
		return 0
	}
	return m.Anon + m.Shmem
}

// Wedged reports whether this scope's ceiling is arithmetically
// unsatisfiable.
//
// True only when a ceiling exists, swap is forbidden, and the unreclaimable
// residue alone meets or exceeds it — at which point no reclaim can bring
// memory.current under memory.high and the throttle is permanent.
//
// Deliberately NOT "is currently over the ceiling": being over `high` with
// reclaimable pages to shed is ordinary, healthy throttling and is exactly
// what the knob is for. Flagging that would fire on every busy pane and teach
// whoever reads the journal to ignore it.
func (m MemoryState) Wedged() bool {
	return m.High != nil && m.Unreclaimable() >= *m.High
}

// Describe is one line naming the arithmetic, for the journal and the tick
// report.
//
// Go's `/` truncates toward zero, which differs from floor division only for
// a negative operand. Every byte count here is a value the kernel wrote to a
// control file, never negative, so truncation is exact for every input this
// type can actually hold.
func (m MemoryState) Describe() string {
	const mb = 1024 * 1024
	var high int64
	if m.High != nil {
		high = *m.High
	}
	return fmt.Sprintf(
		"unreclaimable %d MB (anon %d + shmem %d) >= MemoryHigh %d MB, with swap forbidden; current %d MB",
		m.Unreclaimable()/mb, m.Anon/mb, m.Shmem/mb, high/mb, m.Current/mb,
	)
}

// ReadText is the injectable seam ReadMemoryState and ScopeMemory read
// their control files through.
//
// A nil ReadText means the package default, defaultReadText below.
type ReadText func(path string) (string, error)

// defaultReadText is ReadText's package default: a UTF-8 file read.
//
// The utf8.Valid check is deliberate: os.ReadFile is happy to hand back bytes
// that are not valid UTF-8 unchanged. Without the explicit check here, an
// undecodable control file would be read "successfully" and go on to fail
// ParseControlSize with no distinction from ordinary garbage — readCgroup
// applies the identical rule for the same reason.
func defaultReadText(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("%s: not valid UTF-8", path)
	}
	return string(raw), nil
}

// memoryFiles are the control files a MemoryState is assembled from, in the
// order they are read. memory.stat is read separately because it is the only
// multi-valued one.
var memoryFiles = []string{"memory.current", "memory.high", "memory.swap.max"}

// ReadMemoryState assembles a MemoryState from a scope's cgroup directory.
//
// nil when the directory cannot be read as a v2 memory cgroup AT ALL — a
// collected scope, a host with no delegation, a non-Linux machine. That is
// UNKNOWN, and per this module's standing contract it must never be reported
// as a finding: a scope nobody can read is not a wedged one. That contract
// covers every read along the way, including one that fails ONLY on
// memory.high or memory.swap.max — an absent or unreadable optional control
// file is not "no ceiling", it is "cannot observe this scope at all".
//
// readText is injectable for the same reason readCgroup's root is, so a test
// can drive this off fixture files without a real cgroup hierarchy. A nil
// readText resolves to defaultReadText.
//
// stats["anon"] / stats["shmem"] read through a plain Go map index, which
// zero-values on a missing key, which is the intended fallback.
func ReadMemoryState(scopeDir string, readText ReadText) *MemoryState {
	reader := readText
	if reader == nil {
		reader = defaultReadText
	}

	values := map[string]string{}
	for _, name := range memoryFiles {
		v, err := reader(filepath.Join(scopeDir, name))
		if err != nil {
			return nil
		}
		values[name] = v
	}

	statText, err := reader(filepath.Join(scopeDir, "memory.stat"))
	if err != nil {
		return nil
	}
	stats := ParseMemoryStat(statText)

	current := ParseControlSize(values["memory.current"])
	if current == nil {
		return nil
	}

	return &MemoryState{
		Current: *current,
		High:    ParseControlSize(values["memory.high"]),
		SwapMax: ParseControlSize(values["memory.swap.max"]),
		Anon:    stats["anon"],
		Shmem:   stats["shmem"],
	}
}

// ScopeMemory is one pane's MemoryState, found from the run it belongs to.
//
// The scope a pane runs in is named deterministically from its run id and
// spawn token (ScopeUnit) and nested directly under the fleet slice, so the
// scheduler can read a pane's accounting without holding its pid — which
// matters, because the pid belongs to a process the scheduler did not fork
// and may not be able to see.
//
// nil for every unreadable case, including the ordinary one: a run whose
// token is empty was never spawned into a scope by this code, and a scope
// directory can vanish between a tick deciding to look and the read landing.
//
// The scope directory is built with filepath.Join, which cleans the result.
func ScopeMemory(runID, token, sliceDir string, readText ReadText) *MemoryState {
	if runID == "" || token == "" {
		return nil
	}
	return ReadMemoryState(
		filepath.Join(sliceDir, ScopeUnit(runID, token)+".scope"),
		readText,
	)
}
