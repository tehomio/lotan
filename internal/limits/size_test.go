package limits

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// --- ParseSize / DerivedCeiling (Layer 3 pure logic) -----------------------
//
// Added cases are pinned inline, either in
// TestParseSize_UnicodeDigitsAndDecimalFraction below or by hand-computed
// arithmetic (e.g. 5*1024*1024*1024).

func TestParseSize_UsesBinaryMultiplesMatchingSystemd(t *testing.T) {
	cases := []struct {
		value string
		want  int64
	}{
		{"1K", 1024},
		{"1M", 1024 * 1024},
		{"1G", 1024 * 1024 * 1024},
		{"1T", 1024 * 1024 * 1024 * 1024},
		{"8G", 8 * 1024 * 1024 * 1024},
		{"12G", 12 * 1024 * 1024 * 1024},
	}
	for _, tc := range cases {
		got, ok := ParseSize(tc.value)
		if !ok || got != tc.want {
			t.Errorf("ParseSize(%q) = (%d, %t), want (%d, true)", tc.value, got, ok, tc.want)
		}
	}
}

func TestParseSize_IsCaseInsensitiveOnTheSuffix(t *testing.T) {
	g8, g8ok := ParseSize("8g")
	G8, G8ok := ParseSize("8G")
	if !g8ok || !G8ok || g8 != G8 {
		t.Errorf(`ParseSize("8g") = (%d,%t), ParseSize("8G") = (%d,%t); want equal`, g8, g8ok, G8, G8ok)
	}
	m6, m6ok := ParseSize("6m")
	M6, M6ok := ParseSize("6M")
	if !m6ok || !M6ok || m6 != M6 {
		t.Errorf(`ParseSize("6m") = (%d,%t), ParseSize("6M") = (%d,%t); want equal`, m6, m6ok, M6, M6ok)
	}
}

func TestParseSize_UnlimitedValuesReturnNotOk(t *testing.T) {
	for _, value := range []string{"max", "MAX", "infinity", "Infinity", "INFINITY"} {
		if got, ok := ParseSize(value); ok {
			t.Errorf("ParseSize(%q) = (%d, true), want ok=false", value, got)
		}
	}
}

func TestParseSize_UnparseableValuesReturnNotOk(t *testing.T) {
	for _, value := range []string{"", "not-a-size", "8X", "G8", "--8G", "8 G"} {
		if got, ok := ParseSize(value); ok {
			t.Errorf("ParseSize(%q) = (%d, true), want ok=false", value, got)
		}
	}
}

func TestParseSize_StripsSurroundingWhitespace(t *testing.T) {
	got, ok := ParseSize(" 8G ")
	if !ok || got != 8*1024*1024*1024 {
		t.Errorf(`ParseSize(" 8G ") = (%d, %t), want (%d, true)`, got, ok, int64(8*1024*1024*1024))
	}
	got, ok = ParseSize("\t1024\n")
	if !ok || got != 1024 {
		t.Errorf(`ParseSize("\t1024\n") = (%d, %t), want (1024, true)`, got, ok)
	}
}

// TestParseSize_RejectsNegativeValues pins that a leading sign is refused.
// Distinct from `"--8G"` (already covered above): the grammar has no sign
// group at all, so a single leading `-` must be as unparseable as a double
// one — never silently accepted as a negative byte count.
func TestParseSize_RejectsNegativeValues(t *testing.T) {
	for _, value := range []string{"-8G", "-1", "-1.5G"} {
		if got, ok := ParseSize(value); ok {
			t.Errorf("ParseSize(%q) = (%d, true), want ok=false", value, got)
		}
	}
}

func TestDerivedCeiling_IsTheFloorOfSliceOverWorker(t *testing.T) {
	got, ok := DerivedCeiling("12G", "6G")
	if !ok || got != 2 {
		t.Errorf(`DerivedCeiling("12G", "6G") = (%d, %t), want (2, true)`, got, ok)
	}
	got, ok = DerivedCeiling("12G", "5G")
	if !ok || got != 2 {
		t.Errorf(`DerivedCeiling("12G", "5G") = (%d, %t), want (2, true) (floors 2.4)`, got, ok)
	}
}

// TestDerivedCeiling_ClampsToAtLeastOne: a slice ceiling merely tighter than
// one worker's own MemoryHigh must still admit one pane, not zero — a caller
// must never read DerivedCeiling as "no panes fleet-wide" when the ceiling is
// simply snug.
func TestDerivedCeiling_ClampsToAtLeastOne(t *testing.T) {
	got, ok := DerivedCeiling("1G", "6G")
	if !ok || got != 1 {
		t.Errorf(`DerivedCeiling("1G", "6G") = (%d, %t), want (1, true)`, got, ok)
	}
}

func TestDerivedCeiling_ReturnsNotOkWhenEitherSideIsUnusable(t *testing.T) {
	cases := []struct{ sliceHigh, workerHigh string }{
		{"max", "6G"},
		{"12G", "infinity"},
		{"not-a-size", "6G"},
		{"12G", "0"},
		{"0", "6G"},
	}
	for _, tc := range cases {
		if got, ok := DerivedCeiling(tc.sliceHigh, tc.workerHigh); ok {
			t.Errorf("DerivedCeiling(%q, %q) = (%d, true), want ok=false", tc.sliceHigh, tc.workerHigh, got)
		}
	}
}

// --- int64 overflow ---------------------------------------------------------

// TestParseSize_ByteCountOverflowingInt64ReportsNotOk pins bound 1 of
// ParseSize's doc comment: a size string whose byte count does not fit an
// int64 is refused.
func TestParseSize_ByteCountOverflowingInt64ReportsNotOk(t *testing.T) {
	// int64 max, no suffix: fits exactly.
	if got, ok := ParseSize("9223372036854775807"); !ok || got != 9223372036854775807 {
		t.Errorf(`ParseSize("9223372036854775807") = (%d, %t), want (9223372036854775807, true)`, got, ok)
	}
	// int64 max + 1, no suffix: int64 cannot hold it.
	if got, ok := ParseSize("9223372036854775808"); ok {
		t.Errorf(`ParseSize("9223372036854775808") = (%d, true), want ok=false (int64 overflow)`, got)
	}
	// A suffix multiplies the magnitude further out of range too.
	if got, ok := ParseSize("9223372036854775807T"); ok {
		t.Errorf(`ParseSize("9223372036854775807T") = (%d, true), want ok=false (int64 overflow)`, got)
	}
}

// --- exact arithmetic: no intermediate rounding -----------------------------
//
// Bound 2 of ParseSize's doc comment. Every number it states is pinned below,
// so a reader can check each of them by running this package's tests rather
// than by trusting a measurement.

// nines is a magnitude of n significant digits, all 9, written by repetition
// so a digit count cannot be miscounted in review.
func nines(n int) string { return "0." + strings.Repeat("9", n) }

// --- non-ASCII Nd scripts and decimal fractions, pinned inline --------------

// TestParseSize_UnicodeDigitsAndDecimalFraction pins ParseSize's answer for
// non-ASCII Nd scripts (refused: Arabic-Indic, fullwidth, Devanagari, Bengali,
// Thai), the decimal-fraction-exactness row, and plain-ASCII cases.
func TestParseSize_UnicodeDigitsAndDecimalFraction(t *testing.T) {
	for _, tc := range []struct {
		value  string
		want   int64
		wantOK bool
	}{
		{"٥G", 0, false},          // Arabic-Indic 5G
		{"１２M", 0, false},         // fullwidth 12M
		{"५G", 0, false},          // Devanagari 5G
		{"৫G", 0, false},          // Bengali 5G
		{"๕G", 0, false},          // Thai 5G
		{"0.1G", 107374182, true}, // floor(0.1 * 2**30), exactly
		{"92443.74614005814611G", 99260716597818, true},
		{"1.5G", 1610612736, true},
		{"8G", 8589934592, true},
		{"1024", 1024, true},
		{"0", 0, true},
		{"max", 0, false},
		{"not-a-size", 0, false},
	} {
		got, ok := ParseSize(tc.value)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("ParseSize(%q) = (%d, %t), want (%d, %t)", tc.value, got, ok, tc.want, tc.wantOK)
		}
	}
}

// --- the digit budget ---------------------------------------------------------
//
// Bound 3 of ParseSize's doc comment, and the only one of the three that is
// about COST rather than value. maxMagnitudeDigits is
// enforced in parseDecimalMagnitude; what the rows below hold is that the
// bound is where the constant says it is, that it is counted in runes rather
// than bytes, and that it sits far enough above every literal this package
// documents that bounding took no meaning away.

// digitBudgetEdgeValue carries exactly maxMagnitudeDigits digit runes — the
// longest magnitude ParseSize still accepts. digitBudgetOverValue is that
// same family one rune longer, the shortest it now refuses. Both are built
// from maxMagnitudeDigits rather than spelled out, so raising or lowering the
// bound moves the test with it instead of leaving it asserting a stale number.
var (
	digitBudgetEdgeValue = nines(maxMagnitudeDigits-1) + "G"
	digitBudgetOverValue = nines(maxMagnitudeDigits) + "G"
)

// TestParseSize_RefusesAMagnitudeOverTheDigitBudget is the bound itself: at
// maxMagnitudeDigits a magnitude still parses to the same exact byte count it
// always did, one rune past it ParseSize refuses — as the ordinary (0,
// false), which is what makes the bound invisible to every caller rather than
// a new failure mode they have to handle.
//
// The refusal is the point of the fix, not a side effect of it: without the
// bound the cost of parsing is set by the length of the literal in the config
// file rather than by anything about the value, and a refusal is reached only
// after the whole magnitude has been built.
func TestParseSize_RefusesAMagnitudeOverTheDigitBudget(t *testing.T) {
	if got, ok := ParseSize(digitBudgetEdgeValue); !ok || got != 1073741823 {
		t.Errorf("ParseSize(%q) = (%d, %t), want (1073741823, true) — %d digit runes is at "+
			"the budget, not over it", digitBudgetEdgeValue, got, ok, maxMagnitudeDigits)
	}
	// The last row is the one that shows this is a LENGTH bound and not a
	// magnitude one: leading zeros then a 1 is the value 1, which parsed
	// perfectly well before the budget and is refused now purely for being
	// long. The row above it would have overflowed int64 anyway.
	for _, value := range []string{
		digitBudgetOverValue,
		nines(maxMagnitudeDigits+10) + "G",
		strings.Repeat("9", maxMagnitudeDigits+1),
		strings.Repeat("0", maxMagnitudeDigits) + "1",
	} {
		if got, ok := ParseSize(value); ok {
			t.Errorf("ParseSize(<%d digit runes>) = (%d, true), want ok=false",
				utf8.RuneCountInString(value), got)
		}
	}
}
