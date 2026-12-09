package events

import (
	"encoding/json"
	"testing"
)

// TestCoerceSeqAcceptsOnlyInt64Integers pins coerceSeq (and so IntValue): only a JSON integer
// literal that fits int64 (or a hand-built int/int64) is a seq.
func TestCoerceSeqAcceptsOnlyInt64Integers(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want int64
	}{
		{"zero", json.Number("0"), 0},
		{"one", json.Number("1"), 1},
		{"seven", json.Number("7"), 7},
		{"negative", json.Number("-3"), -3},
		{"int64 max", json.Number("9223372036854775807"), 9223372036854775807},
		{"int64 min", json.Number("-9223372036854775808"), -9223372036854775808},
		{"native int64", int64(5), 5},
		{"native int", 6, 6},
	} {
		t.Run("accept "+tc.name, func(t *testing.T) {
			got, ok := coerceSeq(tc.in)
			if !ok || got != tc.want {
				t.Fatalf("coerceSeq(%#v) = (%d, %v), want (%d, true)", tc.in, got, ok, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		in   any
	}{
		{"nil", nil},
		{"true", true},
		{"false", false},
		{"empty string", ""},
		{"numeric string", "7"},
		{"padded string", " 7"},
		{"arabic-indic digit string", "٧"},
		{"fraction literal", json.Number("7.0")},
		{"exponent literal", json.Number("1e2")},
		{"past int64", json.Number("9223372036854775808")},
		{"Infinity token", json.Number("Infinity")},
		{"native float64", float64(7)},
		{"empty array", []any{}},
		{"empty object", map[string]any{}},
	} {
		t.Run("reject "+tc.name, func(t *testing.T) {
			if got, ok := coerceSeq(tc.in); ok {
				t.Fatalf("coerceSeq(%#v) = (%d, true), want ok=false", tc.in, got)
			}
		})
	}
}
