package limits

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// TestScopeUnitIsSanitizedAndBounded: the input has to be non-ASCII for the
// assertion to bind. An ASCII-only input like "tevel-mol/nu 12u" has "/" and
// space replaced identically by the strict sanitizer and by a
// UNICODE-permissive [^\w.-] (since \w matches Unicode word characters), so a
// swapped-in permissive class would still pass. With that swap,
// ScopeUnit("tevel-mol/nü 12µ", "ab") would yield
// "lotan-worker-tevel-mol-nü-12µ-ab", which systemd rejects.
func TestScopeUnitIsSanitizedAndBounded(t *testing.T) {
	unit := ScopeUnit("tevel-mol/nü 12µ", "ab")

	if !regexp.MustCompile(`^[A-Za-z0-9_.-]+$`).MatchString(unit) {
		t.Fatalf("unit %q escaped the strict character class", unit)
	}
	if len(unit) > 200 {
		t.Fatalf("unit is %d chars, want <= 200", len(unit))
	}
}

// TestScopeUnitTruncatesLongIDsToTheSystemdLimit: the only input the sibling
// test used was 32 chars, so the 200-char truncation never actually bound
// anything. Force it with a 300-char id.
func TestScopeUnitTruncatesLongIDsToTheSystemdLimit(t *testing.T) {
	unit := ScopeUnit(strings.Repeat("x", 300), "token")

	if len(unit) != 200 {
		t.Fatalf("unit is %d chars, want exactly 200", len(unit))
	}
}

// TestScopeUnitSanitizesBothPiecesIndependently pins that the run id and the
// token are each run through the sanitizer, not just concatenated and cleaned
// once — the two are joined by a "-" the sanitizer would happily produce
// itself, so a single-pass implementation looks identical on any input where
// only one side is dirty.
func TestScopeUnitSanitizesBothPiecesIndependently(t *testing.T) {
	if got, want := ScopeUnit("a b", "c/d"), "lotan-worker-a-b-c-d"; got != want {
		t.Fatalf("ScopeUnit = %q, want %q", got, want)
	}
}

// TestToPropertyValueTranslatesOnlyTheUnlimitedSpellings pins the wire
// vocabulary at the one function that owns it.
//
// "max" is the CONTROL FILE spelling; only "infinity" is valid as a systemd unit
// property — measured on a real host, `-p MemoryHigh=max` exits 1 ("Failed to
// parse MemoryHigh= value 'max': Invalid argument"). Case folding is
// strings.ToLower.
func TestToPropertyValueTranslatesOnlyTheUnlimitedSpellings(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"max", "infinity"},
		{"MAX", "infinity"},
		{"Max", "infinity"},
		{"infinity", "infinity"},
		{"Infinity", "infinity"},
		{"INFINITY", "infinity"},
		{"8G", "8G"},
		{"0", "0"},
		// Not a spelling of either word: "maximum" must survive untouched, or
		// a prefix/substring test would have crept in where equality belongs.
		{"maximum", "maximum"},
		{"", ""},
	} {
		if got := toPropertyValue(tc.in); got != tc.want {
			t.Errorf("toPropertyValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestPlanJournalFieldsReturnsNonNilLists asserts the returned *shape*, not
// just that some shape survives json.Marshal: a nil []string marshals to
// `null`, not `[]`, so a journal line for a plan that dropped nothing would carry
// "unknown": null. The empty Unknown below is exactly that case.
func TestPlanJournalFieldsReturnsNonNilLists(t *testing.T) {
	plan := Plan{
		Applied: []string{"cpu.affinity=4-31 (28 of 32)"},
		Dropped: []string{"memory.high: nope"},
		Unknown: nil,
		Unit:    "lotan-worker-a1-ab12",
	}

	fields := plan.JournalFields()

	want := map[string]any{
		"applied": []string{"cpu.affinity=4-31 (28 of 32)"},
		"dropped": []string{"memory.high: nope"},
		"unknown": []string{},
		"unit":    "lotan-worker-a1-ab12",
	}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("JournalFields() = %#v, want %#v", fields, want)
	}
	for _, key := range []string{"applied", "dropped", "unknown"} {
		if _, ok := fields[key].([]string); !ok {
			t.Errorf("fields[%q] is %T, want []string", key, fields[key])
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	// The literal `"unknown":[]` is the assertion, not `json.Marshal` merely
	// succeeding: a nil slice marshals happily, as `null`.
	if !strings.Contains(string(encoded), `"unknown":[]`) {
		t.Fatalf("journal JSON %s does not render an empty unknown as []", encoded)
	}
}

// TestJournalFieldsDoesNotAliasThePlan pins that the slices handed to a journal
// sink cannot be written back into the Plan — a caller that sorts or truncates
// the field it was given must not mutate the record it was rendered from.
func TestJournalFieldsDoesNotAliasThePlan(t *testing.T) {
	plan := Plan{Applied: []string{"first"}}

	fields := plan.JournalFields()
	fields["applied"].([]string)[0] = "clobbered"

	if plan.Applied[0] != "first" {
		t.Fatalf("Plan.Applied[0] = %q, want %q — JournalFields aliased the plan", plan.Applied[0], "first")
	}
}
