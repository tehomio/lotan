package strictjson

import (
	"encoding/json"
	"errors"
	"testing"
)

// T1 — THE bug this package exists for. Each rejected case parses a COMPLETE
// first JSON value and then has more input after it. Garbage-from-byte-zero
// (see TestLoads_MalformedFirstValueErrors) proves nothing about this bug: it
// fails the FIRST Decode and would pass against an implementation with no
// trailing check at all. The accept/reject outcome and the error text are
// pinned as literals.
func TestLoads_TrailingContentIsRejected(t *testing.T) {
	const trailing = "trailing content after the JSON value"
	for _, tc := range []struct {
		in      string
		wantErr string // "" means accepted
	}{
		{`{"id":"a"} {"id":"b"}`, trailing},
		{`"hello" trailing`, trailing},
		{`{"id":"a"}\n \t`, trailing},
		{`[1,2,3]`, ""},
	} {
		_, err := Decode(tc.in)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("Decode(%q) error = %v, want accepted", tc.in, err)
		case tc.wantErr != "" && err == nil:
			t.Errorf("Decode(%q) accepted, want error %q", tc.in, tc.wantErr)
		case tc.wantErr != "" && err.Error() != tc.wantErr:
			t.Errorf("Decode(%q) error = %q, want %q", tc.in, err.Error(), tc.wantErr)
		}
	}
}

// T2 — well-formed input is accepted, and trailing WHITESPACE is not
// trailing content. Beyond err == nil, each case asserts the returned
// VALUE's concrete Go type (and where cheap, its contents): B3 requires
// Decode to return the raw decoded shape unnarrowed, and a version that
// silently wrapped every non-map result into a map (so internal/github's
// `api` path and internal/zellij, which depend on getting a top-level
// array or string back unwrapped, would silently break) would still pass
// an err-only check. Covers a map, a non-map container and a scalar
// top-level shape.
func TestLoads_WellFormedInputIsAccepted(t *testing.T) {
	t.Run("object", func(t *testing.T) {
		got, err := Decode(`{"a":1}`)
		if err != nil {
			t.Fatalf(`Decode: unexpected error: %v`, err)
		}
		m, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("Decode: want map[string]any, got %T", got)
		}
		if n, ok := m["a"].(json.Number); !ok || n.String() != "1" {
			t.Errorf(`Decode: want m["a"] == json.Number("1"), got %#v`, m["a"])
		}
	})

	t.Run("array of objects", func(t *testing.T) {
		got, err := Decode(`[{"a":1},{"b":2}]`)
		if err != nil {
			t.Fatalf(`Decode: unexpected error: %v`, err)
		}
		arr, ok := got.([]any)
		if !ok {
			t.Fatalf("Decode: want []any, got %T", got)
		}
		if len(arr) != 2 {
			t.Fatalf("Decode: want len(arr) == 2, got %d", len(arr))
		}
		if _, ok := arr[0].(map[string]any); !ok {
			t.Errorf("Decode: want arr[0] to be map[string]any, got %T", arr[0])
		}
	})

	t.Run("string", func(t *testing.T) {
		got, err := Decode(`"hello"`)
		if err != nil {
			t.Fatalf(`Decode: unexpected error: %v`, err)
		}
		s, ok := got.(string)
		if !ok || s != "hello" {
			t.Errorf(`Decode: want string("hello"), got %#v`, got)
		}
	})

	// The regression that would reach the callers who hand Decode a raw
	// stdout: every real bd/gh/zellij stdout ends with a trailing newline,
	// and it must not be mistaken for trailing content. Only two callers
	// are exposed to it today - internal/github's api endpoint and
	// internal/zellij, the two that deliberately do not pre-strip - so this
	// case is also what lets any OTHER caller drop its strings.TrimSpace without
	// that becoming a trailing-content refusal.
	t.Run("trailing newline is not trailing content", func(t *testing.T) {
		got, err := Decode("{\"a\":1}\n  \t\n")
		if err != nil {
			t.Fatalf(`Decode: unexpected error: %v`, err)
		}
		if _, ok := got.(map[string]any); !ok {
			t.Errorf("Decode: want map[string]any, got %T", got)
		}
	})
}

// T3 — UseNumber is on: a number past 2^53 keeps its exact text via
// json.Number rather than rounding through float64. Assert the TYPE, not
// just the value.
func TestLoads_UsesJSONNumber(t *testing.T) {
	got, err := Decode(`{"n": 9007199254740993}`)
	if err != nil {
		t.Fatalf("Decode: unexpected error: %v", err)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("Decode: want map[string]any, got %T", got)
	}
	n, ok := m["n"].(json.Number)
	if !ok {
		t.Fatalf(`Decode: want m["n"] to be json.Number, got %T`, m["n"])
	}
	if n.String() != "9007199254740993" {
		t.Errorf(`Decode: want n.String() == "9007199254740993", got %q`, n.String())
	}
}

// T4 — a malformed first value still errors, and the empty string in
// particular must NOT be errTrailingContent: it is the decoder's own
// io.EOF from the FIRST Decode, not a trailing-content rejection.
func TestLoads_MalformedFirstValueErrors(t *testing.T) {
	cases := []string{
		`not json`,
		`{`,
		``,
	}
	for _, in := range cases {
		_, err := Decode(in)
		if err == nil {
			t.Errorf("Decode(%q): want error, got nil", in)
			continue
		}
		if errors.Is(err, errTrailingContent) {
			t.Errorf("Decode(%q): want a decode error, got errTrailingContent", in)
		}
	}
}

// T5 — no stripping: Decode adds no strip of its own. This is what B3
// requires: callers keep their own pre-strip decision.
func TestLoads_DoesNotStrip(t *testing.T) {
	// An ordinary ASCII space is legal JSON whitespace on its own — this
	// only shows Decode ACCEPTS it, not that nothing stripped it first, so
	// it does not by itself discriminate a stripping Decode from a
	// non-stripping one.
	if _, err := Decode("  {\"a\":1}  "); err != nil {
		t.Errorf(`Decode("  {\"a\":1}  "): want err == nil, got %v`, err)
	}

	// Vertical tab (U+000B) IS whitespace under unicode.IsSpace, and so is
	// stripped by strings.TrimSpace, but it is NOT one of the four bytes
	// (space, tab, LF, CR) the JSON grammar itself treats as whitespace. If
	// Decode stripped its input before decoding, this would wrongly succeed;
	// because it must not strip, encoding/json sees a bare '\v' where it
	// expects the start of a value and rejects it. This is the case that
	// actually discriminates a stripping Decode from a non-stripping one.
	if _, err := Decode("\v{\"a\":1}"); err == nil {
		t.Error(`Decode("\v{\"a\":1}"): want a decode error (vertical tab is not legal JSON whitespace), got nil`)
	}
}
