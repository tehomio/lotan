// Package pressure is the L3 memory admission brake: how close the machine
// is to exhaustion.
//
// Parsing and I/O are kept separate on purpose: the parsers take plain text
// so tests can prove every edge case with fixture strings, never the real
// /proc, and the suite stays green on any machine regardless of its actual
// memory state.
//
// A measurement that is absent comes back as nil, never 0. A kernel built
// without PSI has no /proc/pressure/memory at all, and reporting that as 0%
// pressure would read as a perfectly idle machine -- the opposite of
// "unknown". For the same reason, a machine this package cannot read at all
// (non-Linux, sandboxed, whatever) is treated as UNMEASURABLE, not UNDER
// PRESSURE: refusing to spawn because a file could not be read would stop
// the fleet everywhere /proc is absent, which is worse than having no
// memory guardrail at all. And losing PSI specifically must not lose the
// whole snapshot -- a kernel without PSI still has a perfectly usable
// MemAvailable, so a missing /proc/pressure/memory degrades only the
// pressure figures, not the memory-available one.
//
// This feature is Linux-only by accepted decision.
package pressure

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// KBPerMB is the divisor /proc/meminfo's kB figures need to become MiB.
const KBPerMB = 1024.0

// Snapshot is a memory reading. Every field is optional: nil is the field's
// ABSENT state, never 0
// -- see the package doc for why that distinction is load-bearing.
type Snapshot struct {
	AvailableMB *float64
	TotalMB     *float64
	SomeAvg10   *float64
	FullAvg10   *float64
}

// ParseMeminfo extracts MemAvailable/MemTotal (in MiB) from /proc/meminfo
// text. A later line for the same key overwrites an earlier one, as a
// plain top-to-bottom assignment.
func ParseMeminfo(text string) (availableMB, totalMB *float64) {
	// Lines end only at "\n"; a "\r\n" terminator is absorbed by the
	// TrimSpace/Fields calls below. U+001C-U+001F are ordinary non-space
	// characters: they neither split a line nor a field nor get trimmed.
	for line := range strings.Lines(text) {
		key, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		// TrimSpace removes surrounding Unicode white space from the key.
		key = strings.TrimSpace(key)
		if key != "MemAvailable" && key != "MemTotal" {
			continue
		}
		// Fields splits the value on white space; it also drops the line
		// terminator that strings.Lines leaves in rest.
		tokens := strings.Fields(rest)
		if len(tokens) == 0 {
			continue
		}
		valueKB, err := parseToken(tokens[0])
		if err != nil {
			continue
		}
		valueMB := valueKB / KBPerMB
		if key == "MemAvailable" {
			availableMB = &valueMB
		} else {
			totalMB = &valueMB
		}
	}
	return availableMB, totalMB
}

// ParsePressure extracts some/full avg10 (percent) from
// /proc/pressure/memory text.
func ParsePressure(text string) (someAvg10, fullAvg10 *float64) {
	// Lines end only at "\n"; see ParseMeminfo for the separator rule.
	for line := range strings.Lines(text) {
		// Fields splits on white space and drops the line terminator.
		tokens := strings.Fields(line)
		if len(tokens) == 0 {
			continue
		}
		scope, fields := tokens[0], tokens[1:]
		if scope != "some" && scope != "full" {
			continue
		}
		for _, field := range fields {
			if !strings.HasPrefix(field, "avg10=") {
				continue
			}
			_, after, _ := strings.Cut(field, "=")
			value, err := parseToken(after)
			if err != nil {
				// A parse failure BREAKS the field loop rather than continuing
				// to look for a later avg10= field on the same line.
				break
			}
			if scope == "some" {
				someAvg10 = &value
			} else {
				fullAvg10 = &value
			}
			break
		}
	}
	return someAvg10, fullAvg10
}

// parseToken parses a token that came out of strings.Fields, so it carries
// no surrounding whitespace.
//
// strconv.ParseFloat semantics apply, none of which real /proc output (neither
// /proc/meminfo nor /proc/pressure/memory) ever exercises:
//
//   - Go hex-float syntax ("0x1p0" -> 1) is accepted.
//   - Only ASCII digits are accepted; other Unicode decimal digits are refused.
//   - Underscore grouping ("1_000.5") is accepted under Go's float-literal
//     syntax.
//   - Magnitude past float64's range ("1e400", "-1e400") returns
//     (±Inf, strconv.ErrRange), so the caller DROPS the value
//     (ParseMeminfo's `continue`, ParsePressure's `break`). Magnitude too
//     small to represent ("1e-400") underflows to (0, nil) and is kept.
//   - Bare "inf", "+inf", "-inf" and "nan" are accepted;
//     "-nan" and "+nan" are refused.
//
// See the note on HoldReason's non-finite formatting below.
func parseToken(token string) (float64, error) {
	return strconv.ParseFloat(token, 64)
}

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

// HoldReason returns why a spawn should be held, or "" if it may proceed.
//
// snapshot==nil (unmeasurable) never holds. Otherwise the memory floor is
// checked BEFORE the pressure ceiling, and each check is skipped entirely when
// its own threshold is <=0 or its own measurement is nil. Both comparisons
// are STRICT (< floor, > ceiling), so a measurement sitting EXACTLY at the
// floor or ceiling does not hold.
func HoldReason(s *Snapshot, minAvailableMB, maxPressure float64) string {
	if s == nil {
		return ""
	}

	if minAvailableMB > 0 && s.AvailableMB != nil && *s.AvailableMB < minAvailableMB {
		// %.0f here, and %.2f below, render a non-finite float as
		// +Inf/-Inf/NaN. Either operand of this Sprintf could be non-finite in
		// principle, since "inf" spellings parse (see parseToken), but neither
		// is reachable in practice:
		//   - AvailableMB: nothing /proc/meminfo emits ever parses to a
		//     non-finite value.
		//   - minAvailableMB never comes from /proc at all -- it is
		//     guardrails.min_memory_available_mb from the operator's TOML, which
		//     has inf/nan literals, and nothing in THIS package excludes them.
		//     It is unreachable only because internal/config/load.go's
		//     validateGuardrails refuses a non-finite
		//     guardrails.min_memory_available_mb / max_memory_pressure before
		//     HoldReason is ever called with it. That guard lives in another
		//     package: relaxing it would make the threshold side live, with no
		//     signal from here. (Only min=+Inf could reach this branch's
		//     Sprintf, never -Inf or NaN -- both fail the `minAvailableMB > 0`
		//     guard above.)
		return fmt.Sprintf(
			"memory: MemAvailable %.0f MiB is below the %.0f MiB floor (guardrails.min_memory_available_mb)",
			*s.AvailableMB, minAvailableMB)
	}

	if maxPressure > 0 && s.SomeAvg10 != nil && *s.SomeAvg10 > maxPressure {
		// Same +Inf/-Inf/NaN spelling as the memory branch above.
		//
		// This branch's threshold operand (maxPressure) is DIFFERENT from
		// the floor branch's, though: it never reaches this Sprintf as a
		// non-finite value at all, and that is not the cross-package
		// config guard talking -- it is this branch's own comparison
		// logic. Verified directly (go run): maxPressure=-Inf and
		// maxPressure=NaN both fail the `maxPressure > 0` guard above, and
		// maxPressure=+Inf passes that guard but then no finite SomeAvg10
		// can be `> +Inf`, so the branch never fires. So unlike the floor
		// branch, this branch needs no cross-package unreachability
		// argument for its threshold operand -- it is structurally
		// unreachable right here. Only the snapshot operand (SomeAvg10) can
		// reach it, the same way AvailableMB does above.
		return fmt.Sprintf(
			"memory: pressure some avg10 %.2f%% is above the %.2f%% ceiling (guardrails.max_memory_pressure)",
			*s.SomeAvg10, maxPressure)
	}

	return ""
}
