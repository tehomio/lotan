// Package throttle sizes the pane fleet against the subscription usage rate.
//
// Effective usage is the maximum of the provider's windows, in percent. The
// fleet ceiling (max) is lowered by this normative curve; the thresholds are
// deliberately not configurable:
//
//	usage         cap                      max=6  max=4
//	below 75%     max                        6      4
//	75% .. <80%   ceil(2/3 * max)            4      3
//	80% .. <90%   ceil(1/2 * max)            3      2
//	90% .. <95%   ceil(1/4 * max), floor 1   2      1
//	95% and up    0 (halted)                 0      0
//
// Crossing a point SOFT-lowers the cap: panes above it drain by themselves.
// Crossing the NEXT point additionally HARDENS: panes still above the cap of
// the PREVIOUS point are force-retired (see ForceCapFor). A jump over several
// points applies ONE force cap, that of the level reached (the cap of the
// point just below it), which is the strictest — the smallest — of the force
// caps of every point crossed. Reaching 95% forces
// every pane out and halts admission until the binding window resets.
//
// The package is the pure policy (Advance), its journal fold (Fold), the
// on-disk Ledger and the Controller that glues them once per rotation. It
// performs no polling and imports no scheduler code. Native agy limits reuse
// the soft-cap curve without the ledger or any handoffs.
package throttle

// Level is the throttle level reached by the effective usage.
type Level int

// The levels, in increasing severity.
const (
	LevelFull Level = iota
	Level75
	Level80
	Level90
	LevelHalted
)

// String is the spelling journaled in the ledger.
func (l Level) String() string {
	switch l {
	case LevelFull:
		return "none"
	case Level75:
		return "75%"
	case Level80:
		return "80%"
	case Level90:
		return "90%"
	case LevelHalted:
		return "halted"
	}
	return "unknown"
}

// HaltPct is the usage percentage at and above which admission halts.
const HaltPct = 95.0

// ThrottlePct is the usage percentage at and above which the fleet is
// throttled.
const ThrottlePct = 75.0

// LevelOf maps an effective usage percentage to its level.
func LevelOf(pct float64) Level {
	switch {
	case pct >= HaltPct:
		return LevelHalted
	case pct >= 90:
		return Level90
	case pct >= 80:
		return Level80
	case pct >= ThrottlePct:
		return Level75
	}
	return LevelFull
}

// BindingThreshold is the usage percentage a window must reach to bind the
// hold of the level pct falls in. A held level releases to full width, so
// every window at or above ThrottlePct must have reset; a halt binds only the
// windows at or above HaltPct.
func BindingThreshold(pct float64) float64 {
	if LevelOf(pct) == LevelHalted {
		return HaltPct
	}
	return ThrottlePct
}

// Cap is the fleet-wide pane ceiling at level for a configured maximum.
func Cap(level Level, max int) int {
	if max <= 0 || level >= LevelHalted {
		return 0
	}
	var v int
	switch level {
	case Level75:
		v = (2*max + 2) / 3
	case Level80:
		v = (max + 1) / 2
	case Level90:
		v = (max + 3) / 4
	default:
		return max
	}
	if v < 1 {
		v = 1
	}
	return v
}

// ForceCapFor is the number of live panes a newly reached level hardens to:
// the cap of the level below it. Level 75 only soft-lowers (false).
func ForceCapFor(level Level, max int) (int, bool) {
	switch level {
	case LevelHalted:
		return 0, true
	case Level80, Level90:
		return Cap(level-1, max), true
	}
	return 0, false
}
