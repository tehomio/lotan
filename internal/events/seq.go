// Integer coercion: the one integer spelling shared by the event envelope's seq and internal/model's fold.
//
// The blank line below keeps this header out of package-doc position:
// vocabulary.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package events

import (
	"encoding/json"
	"strconv"
)

// IntValue reads an integer decoded from a journal line (or put in a hand-built map): a JSON
// integer literal that fits int64 (strconv.ParseInt over its text), or a hand-built int/int64.
// Every other shape — nil, bool, string, float64, a fraction or exponent literal ("7.0", "1e2"),
// a literal past int64, an array or object — returns ok=false. No Go writer emits any of those
// shapes for an integer field (journal.Append encodes Go ints as integer literals), so this is
// strict on purpose: a wrong number is worse than a missing one. It is the ONE integer spelling
// shared by the event envelope (seq) and internal/model's fold, so the two cannot disagree.
func IntValue(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := strconv.ParseInt(t.String(), 10, 64)
		return n, err == nil
	case int64:
		// Hand-built maps (tests).
		return t, true
	case int:
		// Hand-built maps (tests).
		return int64(t), true
	default:
		return 0, false
	}
}

// coerceSeq reads a journal line's seq via IntValue; ok=false makes the journal readers skip the
// line.
func coerceSeq(v any) (int64, bool) { return IntValue(v) }
