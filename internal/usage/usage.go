// Package usage models subscription usage and the snapshot that carries it
// between Shachar processes.
//
// A rotation is a family's effective stock membership, in stock order,
// resolved without any credential (ResolveRotations). The writer that holds
// the user-wide usage lease samples the members of both families through a
// Sampler, with read-only access to the harness auth store, and publishes a
// Snapshot of the two rotations; every other process only resolves rotations
// and reads the snapshot (ReadSnapshot), compares it against its own
// independently resolved rotations (Snapshot.Match) and ages it (Snapshot.At).
// The snapshot has no active account: a reader compares its live provider
// selection with each member's PiProvider.
//
// Transition-only: the failover-state and auth-key discovery exports
// (ReadFailoverState, DiscoverAccounts, DiscoverProvider and their helpers)
// remain until the scheduler loop switches to the snapshot, and are removed
// then; nothing falls back to them.
package usage

import (
	"math"
	"time"
)

const (
	// DefaultAuthFile is the harness auth store.
	DefaultAuthFile = "~/.pi/agent/auth.json"
	// DefaultAuthKey is the provider entry inside the auth store.
	DefaultAuthKey = "anthropic"
	// FiveHour is the nominal length of the session window.
	FiveHour = 5 * time.Hour
	// SevenDay is the nominal length of the weekly window.
	SevenDay = 7 * 24 * time.Hour
)

// Window is one usage window. Utilization is a percentage clamped to 0..100.
type Window struct {
	Utilization float64
	ResetsAt    time.Time
	Present     bool
	// NominalReset is true when the provider's resets_at was missing or
	// unparsable and ResetsAt is the nominal fallback (observation time plus
	// the window's nominal length). A nominal reset drifts later with every
	// sample, so it bounds a hold but must not be read as the reset moving.
	NominalReset bool
}

// Sample is one observation of both windows.
type Sample struct {
	FiveHour, SevenDay Window
	ObservedAt         time.Time
}

// Effective is the maximum utilization over the PRESENT windows and the
// binding window's reset instant (tie: the later ResetsAt). ok is false when
// neither window is present.
func (s Sample) Effective() (pct float64, resetAt time.Time, ok bool) {
	w, ok := s.effectiveWindow()
	return w.Utilization, w.ResetsAt, ok
}

func (s Sample) effectiveWindow() (eff Window, ok bool) {
	for _, w := range []Window{s.FiveHour, s.SevenDay} {
		if !w.Present {
			continue
		}
		if !ok || w.Utilization > eff.Utilization || (w.Utilization == eff.Utilization && w.ResetsAt.After(eff.ResetsAt)) {
			eff, ok = w, true
		}
	}
	return eff, ok
}

// BindingWindow is the window whose reset ends a halt at threshold: of the
// present windows at or above threshold, the one with the LATEST ResetsAt,
// since the halt holds until every window that binds it has reset (5h at 97%
// resetting at T1 and 7d at 95% resetting at T2 > T1 bind until T2). When no
// window reaches threshold it falls back to Effective's window. The caller
// reads the reset and whether it is nominal (Window.NominalReset) from it. ok
// is false when neither window is present.
func (s Sample) BindingWindow(threshold float64) (Window, bool) {
	var bound Window
	binding := false
	for _, w := range []Window{s.FiveHour, s.SevenDay} {
		if w.Present && w.Utilization >= threshold && (!binding || w.ResetsAt.After(bound.ResetsAt)) {
			bound, binding = w, true
		}
	}
	if binding {
		return bound, true
	}
	return s.effectiveWindow()
}

// CarriedAt returns a copy of s for a credential-failed account, whose last
// good sample is carried forward with no age bound. Every present window whose
// ResetsAt is non-zero and not after now has been released by the provider, so
// its Utilization is 0 in the copy. Other fields are unchanged. It performs no
// I/O and does not mutate s.
func (s Sample) CarriedAt(now time.Time) Sample {
	for _, w := range []*Window{&s.FiveHour, &s.SevenDay} {
		if w.Present && !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			w.Utilization = 0
		}
	}
	return s
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Max(0, math.Min(100, v))
}
