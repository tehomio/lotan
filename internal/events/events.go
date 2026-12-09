// The Event type itself: what one journal line is, and how a decoded line
// becomes one.
//
// Its two halves live beside it in this package rather than in it —
// timestamps.go carries the clock vocabulary (utcnow / FormatTS / ParseTS)
// and seq.go the strict coercion of the one field that can make a whole line
// unreadable.
//
// The blank line below keeps this header out of package-doc position:
// vocabulary.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package events

import (
	"encoding/json"
	"strconv"
)

// Event is one line of a journal.
//
// The fields are declared ALPHABETICALLY BY JSON TAG on purpose: Go emits
// struct fields in declaration order, and that order IS the frozen on-disk
// format pinned by internal/journal/testdata/go-written.jsonl. Do not reorder
// them; see TestEvent_FieldOrder in events_test.go.
type Event struct {
	Actor string         `json:"actor"`
	Data  map[string]any `json:"data"`
	Event string         `json:"event"`
	Run   string         `json:"run"`
	// Seq is an int64 JSON integer; see coerceSeq.
	Seq int64  `json:"seq"`
	TS  string `json:"ts"`
}

// NormalizedData returns e.Data, or an empty NON-NIL map when e.Data is
// nil. A nil Go map marshals to `null`, so `data` must never be null on the wire. It lives here because the
// invariant is a property of Event, not of the writer.
func (e Event) NormalizedData() map[string]any {
	if e.Data == nil {
		return map[string]any{}
	}
	return e.Data
}

// EventFromJSONMap builds an Event out of a decoded journal line. String
// fields are rendered via ScalarText (absent or non-scalar reads as ""); a
// non-map data becomes an empty non-nil map. It reports ok=false only when seq
// is not an int64 JSON integer (see coerceSeq).
func EventFromJSONMap(raw map[string]any) (Event, bool) {
	data, _ := raw["data"].(map[string]any)
	if data == nil {
		// Anything that isn't a map (including absent or nil) becomes an
		// empty map, never nil.
		data = map[string]any{}
	}

	seq, ok := coerceSeq(raw["seq"])
	if !ok {
		return Event{}, false
	}

	return Event{
		Actor: coerceStr(raw["actor"]),
		Data:  data,
		Event: coerceStr(raw["event"]),
		Run:   coerceStr(raw["run"]),
		Seq:   seq,
		TS:    coerceStr(raw["ts"]),
	}, true
}

// ScalarText renders a scalar decoded from a journal line (or put in a hand-built map) as text:
// a string as itself, a bool as "true"/"false", a json.Number as its LITERAL text ("1e3" stays
// "1e3"), an int/int64 in base 10, a float64 via strconv.FormatFloat(f, 'g', -1, 64). ok is false
// for nil, []any, map[string]any and anything else. It is the ONE number spelling shared by the
// event envelope (EventFromJSONMap) and internal/model's fold, so the two cannot disagree.
func ScalarText(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, true
	case bool:
		return strconv.FormatBool(t), true
	case json.Number:
		return t.String(), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64), true
	default:
		return "", false
	}
}

// coerceStr renders run/actor/event/ts via ScalarText; nil, a missing key and
// containers read as "".
func coerceStr(v any) string {
	text, _ := ScalarText(v)
	return text
}
