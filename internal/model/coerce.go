// The coercion the fold applies to everything it reads out of an event's
// `data` map: the string, integer and enum readers, plus bare-string and
// boolean helpers for array elements and flags.
//
// EVERY FUNCTION HERE IS UNEXPORTED. They read shachar's own journal shapes
// with plain type switches, sharing events.ScalarText and events.IntValue
// with the event envelope.
//
// WHAT ARRIVES HERE. Values in Event.Data come from journal's decoder, which
// runs in UseNumber mode: string, bool, json.Number, nil, []any and
// map[string]any. A Go caller building a Data map by hand also produces
// Go-native int, int64 and float64, which is why those arms exist.
//
// Whitespace: stringField trims nothing; RunState.Attributed / OwnedBy trim via
// strings.TrimSpace. U+001C-U+001F are not white space to strings.TrimSpace,
// so every site keeps them.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import "github.com/tehomio/lotan/internal/events"

// renderScalar renders a string, bool, json.Number, int, int64 or float64 as
// text; ok is false for every other shape. It is events.ScalarText, so the
// fold and the event envelope spell scalars identically.
func renderScalar(value any) (string, bool) { return events.ScalarText(value) }

// stringField reads a string: ABSENT KEY -> keep the previous value;
// PRESENT-BUT-EMPTY -> clear it.
//
// The distinction matters: a CHANGES_REQUESTED review that is later dismissed
// comes back as an empty review_decision, and reading that as "no new
// information" would block the run's merge forever. So the absent test is a
// key lookup, never a comparison against "".
//
// A bool IS admitted here (rendered "true"/"false"), the opposite of integerField
// below, which takes the default for it.
//
// Scalars render via renderScalar (a JSON `true` is "true"). nil, a list and a
// table take the DEFAULT.
func stringField(data map[string]any, key, def string) string {
	value, ok := data[key]
	if !ok {
		return def
	}
	if text, ok := renderScalar(value); ok {
		return text
	}
	// nil, []any, map[string]any and anything else: not a scalar, so the
	// previous value stands.
	return def
}

// integerField reads an integer field via events.IntValue, so the fold and the
// event envelope's seq share one integer spelling. The default is a *int64
// because absent is not zero for every field that uses it (tab_id, exit_code,
// worker_pid).
//
// ONLY an int64 JSON integer literal (or a hand-built int/int64) is read. Every
// other shape takes the default: an absent key, null, a bool (the opposite of
// stringField above, which renders it "true"), a string ("7"), a fraction or exponent
// literal (7.0, 1e2 — never truncated), a float64, a literal past int64 (never
// wrapped) and a container. No Go writer emits any of those for tab_id, pid,
// number or exit_code. There is no keep-versus-clear distinction here, unlike
// stringField.
func integerField(data map[string]any, key string, def *int64) *int64 {
	if n, ok := events.IntValue(data[key]); ok {
		return &n
	}
	return def
}

// enumField reads an enum: ONLY A STRING IS CONSIDERED, an unknown value
// takes the default, and a non-string (bool included) takes the default without
// trying.
//
// The lookup table is passed in rather than derived from the type, because Go
// has no way to enumerate a type's members. See prStates / ciStates below.
func enumField[T ~string](value any, allowed map[string]T, def T) T {
	text, ok := value.(string)
	if !ok {
		return def
	}
	if member, ok := allowed[text]; ok {
		return member
	}
	return def
}

// enumTable keys each member by its OWN wire value, so the table cannot drift
// from the constants the way a hand-written map literal can — the key is
// derived, never typed twice.
func enumTable[T ~string](members ...T) map[string]T {
	table := make(map[string]T, len(members))
	for _, member := range members {
		table[string(member)] = member
	}
	return table
}

// prStates and ciStates are the lookup tables for an exact, case-SENSITIVE match
// against a member's value: the values are lower-case, so an upper-cased state
// from an external tool takes the default rather than matching.
var (
	prStates = enumTable(PrOpen, PrMerged, PrClosed)
	ciStates = enumTable(CiUnknown, CiPending, CiSuccess, CiFailure)
)

// elemString renders one element of `options`, `blocked_by` or a molecule's
// `beads`: strings as-is, a json.Number as its literal text, a bool as
// "true"/"false", and anything else (nil, list, table) as "".
func elemString(v any) string {
	text, _ := renderScalar(v)
	return text
}

// journalBool reads a boolean flag such as is_draft: only a real JSON bool can be
// true; every other shape is false.
func journalBool(v any) bool {
	b, _ := v.(bool)
	return b
}
