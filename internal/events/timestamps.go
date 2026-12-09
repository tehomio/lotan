// The journal's clock vocabulary: the instant a line is stamped with, the
// exact text that instant is written as, and the parse back. Nothing here
// touches the Event type.
//
// The blank line below keeps this header out of package-doc position:
// vocabulary.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package events

import "time"

// Utcnow is the clock every journal writer stamps a line with, in UTC. Kept as
// a named function so every caller reads the same clock.
func Utcnow() time.Time {
	return time.Now().UTC()
}

// FormatTS renders t in shachar's journal timestamp format: UTC, truncated to
// microseconds, a numeric "+00:00" offset rather than "Z", and the fraction
// omitted ENTIRELY when it is zero. The format is frozen because existing
// journals, the throttle ledger and the fleet registry already carry it.
func FormatTS(t time.Time) string {
	// time.RFC3339Nano is unusable here: it trims trailing fractional
	// zeros and renders UTC as "Z", where this format emits exactly six
	// fraction digits (or none) and a numeric offset.
	u := t.UTC().Truncate(time.Microsecond)
	if u.Nanosecond() == 0 {
		return u.Format("2006-01-02T15:04:05-07:00")
	}
	// "-07:00" rather than "Z07:00" is what makes UTC render as "+00:00".
	return u.Format("2006-01-02T15:04:05.000000-07:00")
}

// ParseTS reads a journal timestamp as a UTC time, or ok=false if unreadable.
// It accepts every FormatTS output, a "Z" suffix, and any numeric offset
// (normalized to UTC); it rejects naive stamps, date-only, and lowercase
// "z"/"t" — shapes no Go writer produces. Callers treat ok=false as "no
// readable clock" and decline to act.
func ParseTS(ts string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}
