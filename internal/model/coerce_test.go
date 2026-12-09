package model

import (
	"encoding/json"
	"math"
	"testing"
)

// int64p is the one-liner every `_int`-shaped expectation needs, because the
// the default is a *int64 and the difference between nil and a pointer
// to 0 is the whole point of several rows below.
func int64p(n int64) *int64 { return &n }

// strp does the same for Question.Answer, where nil and a pointer to "" are
// likewise different facts.
func strp(s string) *string { return &s }

// TestPyStr covers stringField: scalars render by strconv, non-scalars take the default.
func TestPyStr(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
		def  string
		want string
		why  string
	}{
		{
			name: "absent key keeps the previous value",
			data: map[string]any{"other": "x"}, def: "previous", want: "previous",
			why: "`if key not in data: return default` — the keep half of the contract",
		},
		{
			name: "present and empty CLEARS",
			data: map[string]any{"k": ""}, def: "previous", want: "",
			why: "a dismissed CHANGES_REQUESTED review arrives as an empty string, and " +
				"reading that as 'no new information' would block the merge forever",
		},
		{name: "plain string", data: map[string]any{"k": "value"}, def: "previous", want: "value"},

		{
			name: "json true is \"true\"", data: map[string]any{"k": true}, def: "previous", want: "true",
			why: "a bool is admitted and rendered by strconv.FormatBool. integerField answers the OPPOSITE for the same value.",
		},
		{name: "json false is \"false\"", data: map[string]any{"k": false}, def: "previous", want: "false"},

		{
			name: "number literal keeps its literal text", data: map[string]any{"k": json.Number("1e3")}, def: "previous", want: "1e3",
			why: "json.Number renders as its own text, not re-rendered as a float",
		},
		{name: "overflowing literal keeps its text", data: map[string]any{"k": json.Number("1e999")}, def: "previous", want: "1e999"},
		{name: "integer literal keeps its digits", data: map[string]any{"k": json.Number("12345678901234567890")}, def: "p", want: "12345678901234567890"},
		// 255 and -42 rather than 7 and -7: a single digit renders the same in
		// every base, so a base-16 Itoa/FormatInt would survive the row.
		{name: "go-native int", data: map[string]any{"k": 255}, def: "p", want: "255"},
		{name: "go-native int64", data: map[string]any{"k": int64(-42)}, def: "p", want: "-42"},
		{
			name: "go-native float64", data: map[string]any{"k": 1000.0}, def: "p", want: "1000",
			why: "strconv.FormatFloat(f, 'g', -1, 64): no trailing \".0\"",
		},
		{name: "go-native float64 fraction", data: map[string]any{"k": 0.5}, def: "p", want: "0.5"},
		{name: "go-native float64 exponent form", data: map[string]any{"k": 1e15}, def: "p", want: "1e+15"},

		{
			name: "null takes the DEFAULT", data: map[string]any{"k": nil}, def: "previous", want: "previous",
			why: "not a scalar, so the previous value stands",
		},
		{name: "list takes the default", data: map[string]any{"k": []any{1, "a"}}, def: "previous", want: "previous"},
		{name: "table takes the default", data: map[string]any{"k": map[string]any{"a": 1}}, def: "previous", want: "previous"},

		{
			name: "NOTHING IS TRIMMED", data: map[string]any{"k": "\x1c x "}, def: "p", want: "\x1c x ",
			why: "stringField never strips: it renders the scalar as is. This is " +
				"the second of the three whitespace answers in this package — Attributed " +
				"trims via strings.TrimSpace, integerField trims by int()'s own set, and this trims " +
				"nothing at all.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stringField(tc.data, "k", tc.def); got != tc.want {
				t.Fatalf("stringField(%#v, \"k\", %q) = %q, want %q%s", tc.data, tc.def, got, tc.want, modelWhy(tc.why))
			}
		})
	}
}

// TestIntegerField covers integerField: ONLY an int64 JSON integer literal (or a hand-built
// int/int64) is read; every other shape — a numeric string, a fraction or
// exponent literal, a float64 — takes the default rather than being parsed
// or truncated.
func TestIntegerField(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
		def  *int64
		want *int64
		why  string
	}{
		// Accepted shapes read exactly.
		{name: "integer literal", data: map[string]any{"k": json.Number("7")}, def: int64p(9), want: int64p(7)},
		{name: "negative integer literal", data: map[string]any{"k": json.Number("-3")}, def: int64p(9), want: int64p(-3)},
		{
			name: "zero is a real value, not an absence", data: map[string]any{"k": json.Number("0")}, def: nil, want: int64p(0),
			why: "exit code 0 is a clean exit and must be a POINTER to 0",
		},
		{
			name: "2^53+1 keeps its exact value", data: map[string]any{"k": json.Number("9007199254740993")}, def: nil, want: int64p(9007199254740993),
			why: "parsed as an integer, never via float64 (which would give 9007199254740992)",
		},
		{name: "int64 max", data: map[string]any{"k": json.Number("9223372036854775807")}, def: nil, want: int64p(9223372036854775807)},
		{name: "int64 min", data: map[string]any{"k": json.Number("-9223372036854775808")}, def: nil, want: int64p(math.MinInt64)},
		{name: "go-native int", data: map[string]any{"k": 7}, def: int64p(9), want: int64p(7)},
		{name: "go-native int64", data: map[string]any{"k": int64(-7)}, def: int64p(9), want: int64p(-7)},

		// Not integer literals: the default.
		{name: "numeric string", data: map[string]any{"k": "7"}, def: int64p(9), want: int64p(9)},
		{name: "padded numeric string", data: map[string]any{"k": " 7 "}, def: int64p(9), want: int64p(9)},
		{name: "fraction literal 7.0", data: map[string]any{"k": json.Number("7.0")}, def: int64p(9), want: int64p(9)},
		{name: "fraction literal 7.9", data: map[string]any{"k": json.Number("7.9")}, def: int64p(9), want: int64p(9)},
		{name: "negative fraction literal", data: map[string]any{"k": json.Number("-3.7")}, def: int64p(9), want: int64p(9)},
		{name: "exponent literal", data: map[string]any{"k": json.Number("1e2")}, def: int64p(9), want: int64p(9)},
		{name: "underflowing literal", data: map[string]any{"k": json.Number("1e-999")}, def: int64p(9), want: int64p(9)},
		{name: "go-native float64", data: map[string]any{"k": 7.0}, def: int64p(9), want: int64p(9)},
		{name: "go-native fractional float64", data: map[string]any{"k": -3.7}, def: int64p(9), want: int64p(9)},

		// Rejected under both readers.
		{name: "json true", data: map[string]any{"k": true}, def: int64p(9), want: int64p(9), why: "a bool is not read as 1"},
		{name: "json false", data: map[string]any{"k": false}, def: int64p(9), want: int64p(9)},
		{name: "non-numeric string", data: map[string]any{"k": "abc"}, def: int64p(9), want: int64p(9)},
		{name: "underscore string", data: map[string]any{"k": "1_000"}, def: int64p(9), want: int64p(9)},
		{name: "Unicode digit string", data: map[string]any{"k": "١٢"}, def: int64p(9), want: int64p(9)},
		{name: "integer literal past int64", data: map[string]any{"k": json.Number("9223372036854775808")}, def: int64p(9), want: int64p(9), why: "never wrapped"},
		{name: "10^30 literal", data: map[string]any{"k": json.Number("1000000000000000000000000000000")}, def: int64p(9), want: int64p(9)},
		{name: "overflowing exponent literal", data: map[string]any{"k": json.Number("1e999")}, def: int64p(9), want: int64p(9)},
		{name: "Infinity token", data: map[string]any{"k": json.Number("Infinity")}, def: int64p(9), want: int64p(9)},
		{name: "NaN", data: map[string]any{"k": math.NaN()}, def: int64p(9), want: int64p(9)},
		{name: "+Inf", data: map[string]any{"k": math.Inf(1)}, def: int64p(9), want: int64p(9)},
		{name: "go-native float64 beyond int64", data: map[string]any{"k": 1e30}, def: int64p(9), want: int64p(9)},
		{
			name: "absent key takes the default", data: map[string]any{"other": 1}, def: int64p(9), want: int64p(9),
			why: "there is no keep-versus-clear distinction here, unlike stringField",
		},
		{name: "null", data: map[string]any{"k": nil}, def: int64p(9), want: int64p(9)},
		{name: "list", data: map[string]any{"k": []any{1}}, def: int64p(9), want: int64p(9)},
		{name: "object", data: map[string]any{"k": map[string]any{"n": 1}}, def: int64p(9), want: int64p(9)},
		{
			name: "a nil default round-trips as nil", data: map[string]any{"k": "7"}, def: nil, want: nil,
			why: "tab_id / exit_code / worker_pid all pass nil — absent must stay absent rather than becoming 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := integerField(tc.data, "k", tc.def)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("integerField(%#v) = %d, want nil%s", tc.data, *got, modelWhy(tc.why))
			case tc.want != nil && got == nil:
				t.Fatalf("integerField(%#v) = nil, want %d%s", tc.data, *tc.want, modelWhy(tc.why))
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("integerField(%#v) = %d, want %d%s", tc.data, *got, *tc.want, modelWhy(tc.why))
			}
		})
	}
}

// TestEnumField covers enumField for both enums it is used with.
func TestEnumField(t *testing.T) {
	t.Run("PrState", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			value any
			want  PrState
			why   string
		}{
			{name: "known value", value: "merged", want: PrMerged},
			{
				name: "upper case takes the default", value: "MERGED", want: PrClosed,
				why: `the member values are lower-case`,
			},
			{name: "unknown value takes the default", value: "nope", want: PrClosed},
			{
				name: "a bool takes the default without trying", value: true, want: PrClosed,
				why: "enumField only considers a string",
			},
			{name: "null takes the default", value: nil, want: PrClosed},
			{name: "a number takes the default", value: json.Number("1"), want: PrClosed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// PrClosed is the default throughout so that a row answering
				// PrOpen by accident (the constructor default) still fails.
				if got := enumField(tc.value, prStates, PrClosed); got != tc.want {
					t.Fatalf("enumField(%#v, prStates, PrClosed) = %q, want %q%s", tc.value, got, tc.want, modelWhy(tc.why))
				}
			})
		}
	})

	t.Run("CiState", func(t *testing.T) {
		for _, tc := range []struct {
			value any
			want  CiState
		}{
			{value: "unknown", want: CiUnknown},
			{value: "pending", want: CiPending},
			{value: "success", want: CiSuccess},
			{value: "failure", want: CiFailure},
			{value: "green", want: CiPending},
		} {
			if got := enumField(tc.value, ciStates, CiPending); got != tc.want {
				t.Fatalf("enumField(%#v, ciStates, CiPending) = %q, want %q", tc.value, got, tc.want)
			}
		}
	})
}

// TestPyElemStr covers elemString, applied to
// every element of options / blocked_by / a molecule's beads.
func TestPyElemStr(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want string
		why  string
	}{
		{
			name: "null is empty", in: nil, want: "",
			why: "only scalars render; nil is not a scalar",
		},
		{name: "true", in: true, want: "true"},
		{name: "false", in: false, want: "false"},
		{name: "number literal", in: json.Number("1e3"), want: "1e3"},
		{name: "integer literal", in: json.Number("7"), want: "7"},
		{name: "string passes through", in: "x", want: "x"},
		// Base-sensitive for the reason TestPyStr's own pair carries.
		{name: "go-native int", in: 255, want: "255"},
		{name: "go-native int64", in: int64(-42), want: "-42"},
		{name: "go-native float64", in: 1e-7, want: "1e-07"},
		{name: "go-native float64 plain", in: 2.5, want: "2.5"},
		{
			name: "a list is empty", in: []any{json.Number("1"), "a"}, want: "",
			why: "a container is not a scalar and renders as the empty string",
		},
		{
			name: "a table is empty", in: map[string]any{"a": json.Number("1")}, want: "",
			why: "a container is not a scalar and renders as the empty string",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := elemString(tc.in); got != tc.want {
				t.Fatalf("elemString(%#v) = %q, want %q%s", tc.in, got, tc.want, modelWhy(tc.why))
			}
		})
	}
}

// TestJournalBool covers journalBool: only a JSON bool can be true.
func TestJournalBool(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want bool
	}{
		{name: "true", in: true, want: true},
		{name: "false", in: false, want: false},
		{name: "null", in: nil, want: false},
		{name: "non-empty string", in: "x", want: false},
		{name: "the string \"true\"", in: "true", want: false},
		{name: "nonzero number literal", in: json.Number("1"), want: false},
		{name: "go-native nonzero float", in: 0.1, want: false},
		{name: "one-element list", in: []any{nil}, want: false},
		{name: "one-key table", in: map[string]any{"a": nil}, want: false},
		{name: "NaN", in: math.NaN(), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := journalBool(tc.in); got != tc.want {
				t.Fatalf("journalBool(%#v) = %t, want %t", tc.in, got, tc.want)
			}
		})
	}
}

// modelWhy renders a row's reason on a failure and nothing at all when the row
// carries none, so the reason travels with the expectation instead of sitting in
// a comment the failure output cannot show.
func modelWhy(why string) string {
	if why == "" {
		return ""
	}
	return "\n  why: " + why
}
