package limits

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// ptr is a tiny generic pointer literal helper, local to this file — no
// existing helper in this package builds a *int64 out of a plain value.
func ptr[T any](v T) *T { return &v }

// int64PtrEqual compares two *int64 by VALUE, not by address — MemoryState's
// High/SwapMax are always freshly allocated (ParseControlSize returns a new
// pointer every call), so a plain `==`/`!=` on the struct would compare
// pointer identity and never actually equal two independently-parsed states.
func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// memoryStateEqual is MemoryState equality by value across all five fields.
func memoryStateEqual(a, b MemoryState) bool {
	return a.Current == b.Current &&
		int64PtrEqual(a.High, b.High) &&
		int64PtrEqual(a.SwapMax, b.SwapMax) &&
		a.Anon == b.Anon &&
		a.Shmem == b.Shmem
}

// mb matches the run spec's fixture unit: "MB = 1024*1024" throughout.
const mb = int64(1024 * 1024)

// Fixtures below are the real figures from bead tevel-pv6gr (the live
// incident this file's header documents), scaled to whole megabytes as the
// package spec directs.
var (
	memWedged = MemoryState{
		Current: 8677 * mb,
		High:    ptr(8192 * mb),
		SwapMax: ptr(int64(0)),
		Anon:    557 * mb,
		Shmem:   7993 * mb,
	}
	memBusy = MemoryState{
		Current: 9000 * mb,
		High:    ptr(8192 * mb),
		SwapMax: ptr(int64(0)),
		Anon:    100 * mb,
		Shmem:   100 * mb,
	}
)

// A1: the row that excludes the cheapest wrong implementation of
// Unreclaimable — `shmem >= high`. shmem alone (7993 MB) is UNDER the 8192 MB
// ceiling; only shmem+anon (8550 MB) is over it. A reader who "simplifies"
// Unreclaimable down to Shmem would still pass every OTHER row in this file —
// this is the one that catches it.
func TestMemoryStateWedgedCatchesTheRealIncident(t *testing.T) {
	if got := memWedged.Shmem; got >= *memWedged.High {
		t.Fatalf("fixture is dishonest: shmem (%d) >= high (%d), so the naive `shmem >= high` predicate "+
			"would ALSO fire here and this row would prove nothing", got, *memWedged.High)
	}
	if got, want := memWedged.Unreclaimable(), 8550*mb; got != want {
		t.Fatalf("Unreclaimable() = %d, want %d (anon 557 + shmem 7993 MB)", got, want)
	}
	if !memWedged.Wedged() {
		t.Fatalf("Wedged() = false, want true: unreclaimable (8550 MB) >= high (8192 MB)")
	}
}

// A2: over the ceiling with reclaimable pages to shed is ordinary throttling,
// not a wedge — MemoryHigh's entire job.
func TestMemoryStateBusyIsOverTheCeilingButNotWedged(t *testing.T) {
	if memBusy.Current <= *memBusy.High {
		t.Fatalf("fixture is dishonest: BUSY.Current (%d) must exceed *BUSY.High (%d) for this row to test "+
			"anything — otherwise it is indistinguishable from an ordinary healthy pane", memBusy.Current, *memBusy.High)
	}
	if memBusy.Wedged() {
		t.Fatalf("Wedged() = true, want false: unreclaimable (200 MB) is comfortably under high (8192 MB) " +
			"even though current is over it")
	}
}

// A4: swap permitted at all — nil (kernel "max") and a non-zero value are
// two DIFFERENT inputs and both must zero Unreclaimable; collapsing either
// into "falsy means unlimited" is the exact inversion this type exists to
// prevent (a zero swap_max is the one value that CREATES the deadlock).
func TestMemoryStateSwapPermittedIsNeverStructurallyStuck(t *testing.T) {
	t.Run("swap_max nil (kernel max)", func(t *testing.T) {
		swappable := memWedged
		swappable.SwapMax = nil
		if got := swappable.Unreclaimable(); got != 0 {
			t.Fatalf("Unreclaimable() = %d, want 0 when SwapMax is nil", got)
		}
		if swappable.Wedged() {
			t.Fatal("Wedged() = true, want false when SwapMax is nil")
		}
	})
	t.Run("swap_max non-zero (bounded but permitted)", func(t *testing.T) {
		bounded := memWedged
		bounded.SwapMax = ptr(int64(4_294_967_296))
		if got := bounded.Unreclaimable(); got != 0 {
			t.Fatalf("Unreclaimable() = %d, want 0 when SwapMax is non-zero", got)
		}
		if bounded.Wedged() {
			t.Fatal("Wedged() = true, want false when SwapMax is non-zero")
		}
	})
}

// A5: no ceiling means nothing is unsatisfiable, however large Unreclaimable
// is.
func TestMemoryStateNoCeilingIsNeverWedged(t *testing.T) {
	noCeiling := memWedged
	noCeiling.High = nil
	if got := noCeiling.Unreclaimable(); got != 8550*mb {
		t.Fatalf("fixture is dishonest: Unreclaimable() = %d, want the full 8550 MB so this row actually "+
			"exercises the High-is-nil guard rather than a coincidentally-small residue", got)
	}
	if noCeiling.Wedged() {
		t.Fatal("Wedged() = true, want false when High is nil")
	}
}

// A6: pins that `High != nil` is the guard, not `*High > 0` — a zero ceiling
// with zero residue is still, arithmetically, "unsatisfiable" (0 >= 0). A
// mutant reading `m.High != nil && *m.High > 0 && ...` would answer false
// here where the correct `>=` reading answers true.
func TestMemoryStateZeroCeilingWithZeroResidueIsWedged(t *testing.T) {
	zero := MemoryState{High: ptr(int64(0)), SwapMax: ptr(int64(0))}
	if !zero.Wedged() {
		t.Fatal("Wedged() = false, want true: 0 >= 0 is an unsatisfiable ceiling, not merely a healthy one")
	}
}

// A8: the kernel's own "no limit" spelling, with and without surrounding
// whitespace the kernel appends (a trailing newline is what a control file
// actually reads back as).
func TestParseControlSizeReadsTheKernelsUnlimitedSpelling(t *testing.T) {
	if got := ParseControlSize("max\n"); got != nil {
		t.Fatalf("ParseControlSize(%q) = %v, want nil", "max\n", got)
	}
	if got := ParseControlSize(" max "); got != nil {
		t.Fatalf("ParseControlSize(%q) = %v, want nil", " max ", got)
	}
}

// A9: the ordinary case — a bare byte count.
func TestParseControlSizeReadsAByteCount(t *testing.T) {
	if got := ParseControlSize("8589934592\n"); got == nil || *got != 8589934592 {
		t.Fatalf("ParseControlSize(%q) = %v, want 8589934592", "8589934592\n", got)
	}
}

// A10: unparseable input, including the systemd grammar's own decimal
// fraction ("8.5") — a control file never contains one, and int() rejects it.
func TestParseControlSizeRejectsGarbage(t *testing.T) {
	for _, text := range []string{"", "garbage", "8.5"} {
		if got := ParseControlSize(text); got != nil {
			t.Errorf("ParseControlSize(%q) = %v, want nil", text, got)
		}
	}
}

// A11: THE TRIM ROWS. ParseControlSize is strings.TrimSpace then
// strconv.ParseInt: these rows pin the trim (Unicode white space, including
// NO-BREAK SPACE and NEXT LINE) and the sign path. What the trim keeps
// (U+001C-U+001F) and what strconv refuses (PEP 515 underscores, non-ASCII
// digits) are pinned by TestParseControlSizeKeepsC0Separators and
// TestParseControlSizeRefusesNonASCIIInts.
func TestParseControlSizeTrimsBeforeStrconv(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int64
	}{
		// U+00A0 NO-BREAK SPACE and U+0085 NEXT LINE are Unicode white space:
		// TrimSpace removes them before strconv sees the digits.
		{"NO-BREAK SPACE prefix, trimmed before strconv", "\u00a05", 5},
		{"NEXT LINE suffix, trimmed before strconv", "5\u0085", 5},
		// Surrounding ordinary whitespace is trimmed before parsing.
		{"leading spaces and trailing newline", "  42\n", 42},
		{"leading space and trailing newline, 4096", " 4096\n", 4096},
		// A leading "+" and surrounding ordinary spaces: strconv.ParseInt
		// accepts an explicit sign.
		{"leading plus with surrounding spaces", "  +5  ", 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseControlSize(tc.text)
			if got == nil || *got != tc.want {
				t.Fatalf("ParseControlSize(%q) = %v, want %d", tc.text, got, tc.want)
			}
		})
	}
}

// A12: ParseMemoryStat over a realistic multi-line memory.stat fixture,
// exercising every skip condition in one pass (including a duplicate key whose
// later value is unparseable, so the earlier value stands), plus the
// empty-input case on its own. Last-wins for two VALID duplicates is pinned
// separately below.
//
// The 3-field line is "a 3 c" — its second field IS an integer — so this row
// is what actually excludes `len(parts) < 2` in place of the real
// `len(parts) != 2` guard. A "a b c" fixture (non-numeric second field) would
// still get skipped under that mutant for the OTHER reason ("b" fails
// int()), so the mutant would survive: "a 3 c\n" must yield an empty map (3 fields
// is never 2, whatever they contain); the `< 2` mutant would accept it and
// add "a": 3. Confirmed by mutation: changing memory.go's
// `len(parts) != 2` to `len(parts) < 2` turns this row red (len(got) becomes
// 4, not 3, and got["a"] == 3).
func TestParseMemoryStatSkipsWhatItCannotRead(t *testing.T) {
	text := "anon 584155136\n" +
		"shmem 8380219392\n" +
		"file 8380219392\n" +
		"broken\n" + // 1 field: skipped
		"slab notanumber\n" + // 2 fields, non-int value: skipped
		"a 3 c\n" + // 3 fields, 2nd field IS an int: still skipped on field count alone
		"anon 1_0\n" // PEP 515 underscore: strconv rejects it, so the line is skipped and the earlier value stands

	got := ParseMemoryStat(text)
	want := map[string]int64{"anon": 584155136, "shmem": 8380219392, "file": 8380219392}
	if len(got) != len(want) {
		t.Fatalf("ParseMemoryStat(...) = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("ParseMemoryStat(...)[%q] = %d, want %d", k, got[k], v)
		}
	}
	if _, present := got["a"]; present {
		t.Errorf("ParseMemoryStat(...)[\"a\"] is present (%d), want the 3-field line dropped entirely", got["a"])
	}
}

func TestParseMemoryStatEmptyInputIsNonNilEmptyMap(t *testing.T) {
	got := ParseMemoryStat("")
	if got == nil {
		t.Fatal("ParseMemoryStat(\"\") = nil, want a non-nil empty map")
	}
	if len(got) != 0 {
		t.Fatalf("ParseMemoryStat(\"\") = %v, want empty", got)
	}
}

// TestParseMemoryStatEndsLinesOnlyAtNewline pins ParseMemoryStat's
// line-splitting rule: only "\n" (and "\r\n", whose "\r" Fields drops) ends a
// line. Every other separator-like code point stays inside one line, where it
// either splits a field (when strings.Fields treats it as white space) or stays
// part of a token; either way the three-or-more-field line is dropped.
func TestParseMemoryStatEndsLinesOnlyAtNewline(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want map[string]int64
	}{
		{"LINE FEED", "anon 5\nanon 6", map[string]int64{"anon": 6}},
		{"CARRIAGE RETURN LINE FEED", "anon 5\r\nanon 6", map[string]int64{"anon": 6}},
		{"CRLF terminated", "anon 5\r\nfile 7\r\n", map[string]int64{"anon": 5, "file": 7}},
		{"LF terminated", "anon 5\nfile 7\n", map[string]int64{"anon": 5, "file": 7}},
		{"LINE TABULATION is not a boundary", "anon 5\vanon 6", map[string]int64{}},
		{"FORM FEED is not a boundary", "anon 5\fanon 6", map[string]int64{}},
		{"lone CARRIAGE RETURN is not a boundary", "anon 5\ranon 6", map[string]int64{}},
		{"FILE SEPARATOR is not a boundary", "anon 5\u001canon 6", map[string]int64{}},
		{"GROUP SEPARATOR is not a boundary", "anon 5\u001danon 6", map[string]int64{}},
		{"RECORD SEPARATOR is not a boundary", "anon 5\u001eanon 6", map[string]int64{}},
		{"NEXT LINE is not a boundary", "anon 5\u0085anon 6", map[string]int64{}},
		{"LINE SEPARATOR is not a boundary", "anon 5\u2028anon 6", map[string]int64{}},
		{"PARAGRAPH SEPARATOR is not a boundary", "anon 5\u2029anon 6", map[string]int64{}},
		{"NO-BREAK SPACE is not a boundary", "anon 5\u00a0anon 6", map[string]int64{}},
		{"START OF HEADING is not a boundary", "anon 5\u0001anon 6", map[string]int64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseMemoryStat(tc.text)
			if len(got) != len(tc.want) {
				t.Fatalf("ParseMemoryStat(%q) = %v, want %v", tc.text, got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("ParseMemoryStat(%q) = %v, want %v", tc.text, got, tc.want)
				}
			}
		})
	}
}

// writeMemoryScope lays out one scope's four control files under dir, in the
// shape the kernel actually writes them (a trailing newline, "max" for a nil
// limit) — the on-disk fixture for ReadMemoryState.
func writeMemoryScope(t *testing.T, dir string, state MemoryState) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), formatControlValue(&state.Current))
	writeControlFile(t, filepath.Join(dir, "memory.high"), formatControlValue(state.High))
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), formatControlValue(state.SwapMax))
	writeControlFile(t, filepath.Join(dir, "memory.stat"),
		"anon "+strconv.FormatInt(state.Anon, 10)+"\nshmem "+strconv.FormatInt(state.Shmem, 10)+"\n")
	return dir
}

// formatControlValue renders a control file's content the way the kernel
// actually writes it back: a bare decimal byte count, or "max" for no limit.
// strconv.FormatInt is fine here — this is test fixture plumbing rendering a
// number for a file, not parsing.
func formatControlValue(v *int64) string {
	if v == nil {
		return "max\n"
	}
	return strconv.FormatInt(*v, 10) + "\n"
}

func writeControlFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

// A13: the full assembly, all five fields compared, via the DEFAULT reader
// (nil ReadText) — this row also carries A22 (nil does not panic and reads
// the real files).
func TestReadMemoryStateAssemblesAScopeFromItsControlFiles(t *testing.T) {
	scope := writeMemoryScope(t, filepath.Join(t.TempDir(), "pane.scope"), memWedged)

	got := ReadMemoryState(scope, nil)
	if got == nil {
		t.Fatal("ReadMemoryState(...) = nil, want the assembled WEDGED state")
	}
	if !memoryStateEqual(*got, memWedged) {
		t.Fatalf("ReadMemoryState(...) = %+v, want %+v", *got, memWedged)
	}
}

// A14: memory.stat absent -> nil.
func TestReadMemoryStateNilWhenStatAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-stat.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), "123\n")
	writeControlFile(t, filepath.Join(dir, "memory.high"), "max\n")
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), "max\n")
	// memory.stat intentionally not written.
	if got := ReadMemoryState(dir, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil (memory.stat is unreadable)", *got)
	}
}

// A15: memory.high absent is NOT "no ceiling" — it is "cannot observe this
// scope", which must return nil just like any other read failure among the
// three control files. A well-meaning implementation that treats a missing
// optional file as `max` (nil High, "healthy") would answer a non-nil state
// here where the correct read answers nil outright.
func TestReadMemoryStateNilWhenHighAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-high.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), "123\n")
	// memory.high intentionally not written.
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), "0\n")
	writeControlFile(t, filepath.Join(dir, "memory.stat"), "anon 1\nshmem 1\n")
	if got := ReadMemoryState(dir, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil — a missing memory.high must not read as "+
			"\"no ceiling\"", *got)
	}
}

// A15b: memory.swap.max absent is NOT "swap permitted" — it is "cannot
// observe this scope", which must return nil just like any other read
// failure among the three control files. A well-meaning implementation that
// treats a missing optional file as a default (nil SwapMax, "swap
// permitted") would answer a non-nil state here where the correct read
// answers nil outright — and unlike memory.high, defaulting this file wrong
// would silently disable the forbidden-swap precondition Wedged() depends
// on.
func TestReadMemoryStateNilWhenSwapMaxAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-swap-max.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), "123\n")
	writeControlFile(t, filepath.Join(dir, "memory.high"), "max\n")
	writeControlFile(t, filepath.Join(dir, "memory.stat"), "anon 1\nshmem 1\n")
	// memory.swap.max intentionally not written.
	if got := ReadMemoryState(dir, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil — a missing memory.swap.max must not read as "+
			"\"swap permitted\"", *got)
	}
}

// A15c: memory.current absent is NOT "current unknown, default to zero" — it
// is "cannot observe this scope", which must return nil just like any other
// read failure among the three control files. This is a DIFFERENT harm from
// the memory.high and memory.swap.max rows above: neither High nor SwapMax
// being defaulted wrong flips the arithmetic Current feeds — a defaulted
// memory.current of "0" would still compute the same Unreclaimable() and the
// same Wedged() verdict from Anon and Shmem alone, so this mutant does not
// corrupt the wedge DECISION. What it corrupts is the reported FIGURE:
// Describe()'s "current %d MB" is the number wiring_test.go's D1 rows use to
// prove the measurement is real, and a benignly-defaulted zero there would
// silently misreport a live incident's actual memory.current as 0 MB while
// still (coincidentally) getting Wedged() right.
func TestReadMemoryStateNilWhenCurrentAbsent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-current.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.high"), "max\n")
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), "0\n")
	writeControlFile(t, filepath.Join(dir, "memory.stat"), "anon 1\nshmem 1\n")
	// memory.current intentionally not written.
	if got := ReadMemoryState(dir, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil — a missing memory.current must not read as "+
			"\"current 0\"", *got)
	}
}

// A16: an unparseable memory.current is a total read failure, not a
// zero-current state.
func TestReadMemoryStateNilWhenCurrentIsGarbage(t *testing.T) {
	scope := writeMemoryScope(t, filepath.Join(t.TempDir(), "garbage-current.scope"), memWedged)
	writeControlFile(t, filepath.Join(scope, "memory.current"), "garbage\n")
	if got := ReadMemoryState(scope, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil when memory.current is unparseable", *got)
	}
}

// A17 (guard-specific). The row above proves invalid UTF-8 SOMEWHERE makes
// the read fail, but not that defaultReadText's own utf8.Valid check is what
// does it: that fixture puts the bad bytes in memory.current, and
// ParseControlSize rejects those bytes as unparseable garbage regardless of
// whether text-decoding ran first — deleting the utf8.Valid guard entirely
// leaves that row GREEN (confirmed by mutation: it observes "ends up nil",
// not "rejected because of invalid UTF-8" — the exact "asserting absence of
// an error rather than presence of the right cause" shape).
//
// This fixture instead puts the invalid bytes in memory.stat, on a line
// AFTER valid anon/shmem lines. ParseMemoryStat tolerates one bad line (the
// same way it tolerates "broken" or "slab notanumber" in A12), so absent the
// guard the bad line is silently skipped, anon/shmem still parse, and the
// whole read SUCCEEDS with a populated MemoryState instead of failing. Only
// the guard turns that outcome into nil — so this row's expected value
// actually flips between "guard present" and "guard absent", which is what
// makes it load-bearing rather than coincidental. Confirmed by mutation:
// deleting the utf8.Valid check from defaultReadText, and ONLY that check,
// turns this row red while leaving every other test in this file green.
func TestReadMemoryStateNilWhenStatContainsInvalidUTF8AfterValidLines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bad-utf8-in-stat.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), "123\n")
	writeControlFile(t, filepath.Join(dir, "memory.high"), "max\n")
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), "max\n")
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"),
		[]byte("anon 1\nshmem 2\n\xff\xfe garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := ReadMemoryState(dir, nil); got != nil {
		t.Fatalf("ReadMemoryState(...) = %+v, want nil — memory.stat contains invalid UTF-8; without the "+
			"utf8.Valid guard this would instead succeed with a populated state (anon=1, shmem=2), since "+
			"ParseMemoryStat tolerates and skips the one bad line", *got)
	}
}

// A18: `high == "max"` and `swap_max == "0"` must NOT collapse to the same
// answer — nil (unlimited) versus a real, load-bearing zero.
func TestReadMemoryStateDistinguishesMaxFromZero(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "max-vs-zero.scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeControlFile(t, filepath.Join(dir, "memory.current"), "123\n")
	writeControlFile(t, filepath.Join(dir, "memory.high"), "max\n")
	writeControlFile(t, filepath.Join(dir, "memory.swap.max"), "0\n")
	writeControlFile(t, filepath.Join(dir, "memory.stat"), "anon 1\nshmem 1\n")

	got := ReadMemoryState(dir, nil)
	if got == nil {
		t.Fatal("ReadMemoryState(...) = nil, want an assembled state")
	}
	if got.High != nil {
		t.Fatalf("High = %v, want nil (kernel reported \"max\")", *got.High)
	}
	if got.SwapMax == nil || *got.SwapMax != 0 {
		t.Fatalf("SwapMax = %v, want a pointer to 0 — NOT nil — the load-bearing distinction", got.SwapMax)
	}
}

// A19: both empty-string guards, as two independent rows. Each fixture
// creates a REAL, readable scope directory at exactly the path the
// guard-deleted code would go on to read — an empty t.TempDir() with no
// scope in it would make nil the outcome either way, guard present or
// absent, which is why the original version of this test passed against a
// deleted guard (verifier-refuted). With a real WEDGED scope waiting at
// ScopeUnit(runID, token)+".scope", nil is only reachable BECAUSE the guard
// fired.
//
// Confirmed by mutation: deleting the whole
// `if runID == "" || token == "" { return nil }` guard turns BOTH subtests
// red. Deleting only the `runID == ""` clause (leaving `token == ""` in
// place) turns ONLY the empty-runID subtest red; deleting only the
// `token == ""` clause turns ONLY the empty-token subtest red — the two
// clauses do not mask each other.
func TestScopeMemoryEmptyIdentityIsNeverReadable(t *testing.T) {
	t.Run("empty runID", func(t *testing.T) {
		sliceDir := t.TempDir()
		writeMemoryScope(t, filepath.Join(sliceDir, ScopeUnit("", "tok9")+".scope"), memWedged)
		if got := ScopeMemory("", "tok9", sliceDir, nil); got != nil {
			t.Fatalf("ScopeMemory(\"\", \"tok9\", ...) = %+v, want nil even though a real, readable scope "+
				"exists at the path the guard-deleted code would read", *got)
		}
	})
	t.Run("empty token", func(t *testing.T) {
		sliceDir := t.TempDir()
		writeMemoryScope(t, filepath.Join(sliceDir, ScopeUnit("tevel-a1", "")+".scope"), memWedged)
		if got := ScopeMemory("tevel-a1", "", sliceDir, nil); got != nil {
			t.Fatalf("ScopeMemory(\"tevel-a1\", \"\", ...) = %+v, want nil even though a real, readable "+
				"scope exists at the path the guard-deleted code would read", *got)
		}
	})
}

// A20: the directory MUST be built from ScopeUnit — one row that resolves
// through it, one row proving a DIFFERENT directory name is never found even
// though it holds byte-identical control files.
func TestScopeMemoryFindsExactlyTheScopeUnitDirectory(t *testing.T) {
	sliceDir := t.TempDir()
	unit := ScopeUnit("tevel-a1", "tok9")

	writeMemoryScope(t, filepath.Join(sliceDir, unit+".scope"), memWedged)

	got := ScopeMemory("tevel-a1", "tok9", sliceDir, nil)
	if got == nil {
		t.Fatal("ScopeMemory(...) = nil, want the assembled WEDGED state")
	}
	if !memoryStateEqual(*got, memWedged) {
		t.Fatalf("ScopeMemory(...) = %+v, want %+v", *got, memWedged)
	}

	t.Run("a different directory name is never matched", func(t *testing.T) {
		otherSlice := t.TempDir()
		writeMemoryScope(t, filepath.Join(otherSlice, "some-other-name.scope"), memWedged)
		if got := ScopeMemory("tevel-a1", "tok9", otherSlice, nil); got != nil {
			t.Fatalf("ScopeMemory(...) = %+v, want nil — this test would pass an implementation that "+
				"ignores ScopeUnit and reads any *.scope directory it finds", *got)
		}
	})
}
