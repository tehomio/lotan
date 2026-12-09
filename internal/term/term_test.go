package term

import (
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// fusingTitle is the byte string tevel-m9zu6.75 was reported against, and
// fusingTitleFixedPoint is where ScrubName settles on it. Both are written as
// byte escapes rather than as text: the input holds a bare ESC and a lone
// 0xfe, and neither can be spelled as a rune literal.
//
//	in  e2 80 a0 c2 a0 e2 80 a0 c2 1b 80 fe 20 20
//	p1  e2 80 a0 c2 a0 e2 80 a0 c2 80 fe 20 20   ESC gone; c2 and 80 now adjacent
//	p2  e2 80 a0 c2 a0 e2 80 a0 fe 20 20         c2 80 is U+0080, a C1 control
//
// internal/naming's own test file declares the same two literals under the
// same names, plus a third (fusingTitleStripped) that only the tab path needs.
// A test const cannot cross a package boundary unexported, so the pair is
// written out twice deliberately; the trace above is the shared source of
// truth for both copies.
const (
	fusingTitle           = "\xe2\x80\xa0\xc2\xa0\xe2\x80\xa0\xc2\x1b\x80\xfe  "
	fusingTitleFixedPoint = "\xe2\x80\xa0\xc2\xa0\xe2\x80\xa0\xfe  "
)

// -- Go-specific: scrub_terminal_text ---------------------------------------

func TestScrubTerminalTextRemovesOSCAndCSIButKeepsNewlinesAndTabs(t *testing.T) {
	// \x1b]0;evil\x07 is an OSC title-setting sequence; \x1b[2J is a CSI
	// erase. Only the CONTROL bytes (ESC, BEL) are in scrub's character
	// class — stripping them denatures the escape sequence into inert
	// printable text without a second rewrite rule for "the rest of the
	// sequence".
	input := "before\x1b]0;evil\x07after\nline2\ttabbed\x1b[2Jend"
	want := "before]0;evilafter\nline2\ttabbed[2Jend"
	got := ScrubTerminalText(input)
	if got != want {
		t.Errorf("ScrubTerminalText(%q) = %q, want %q", input, got, want)
	}
}

// TestScrubTerminalTextRemovesTheExactRangeBoundaries pins the two upper
// boundaries terminalControl's own comment names explicitly:
// U+001F (the top of \x{0b}-\x{1f}) and U+009F (the top of \x{7f}-\x{9f}).
// ESC (U+001B) and BEL (U+0007) — the controls a scrub row reaches for by
// habit — sit well inside the ranges, so a row built out of either cannot see
// a mutant that narrows either range by one code point (\x{0b}-\x{1e} or
// \x{7f}-\x{9e}). This row plants the boundary code points THEMSELVES, which
// is the only way to see that mutant. That comment has been rewritten twice
// already for being wrong at exactly these boundaries.
func TestScrubTerminalTextRemovesTheExactRangeBoundaries(t *testing.T) {
	input := "a\x1fb\u009fc"
	want := "abc"
	got := ScrubTerminalText(input)
	if got != want {
		t.Errorf("ScrubTerminalText(%q) = %q, want %q (U+001F and U+009F are the ranges' own upper boundaries)", input, got, want)
	}
}

// -- Go-specific: scrub's two remaining range boundaries --------------------

// TestScrubTerminalTextRemovesTheRangesLowerBoundaries is the other half of
// TestScrubTerminalTextRemovesTheExactRangeBoundaries, which pins the two UPPER
// bounds (U+001F and U+009F). The two LOWER bounds were still open: narrowing
// the first range to \x{01}-\x{08}, or the third to \x{80}-\x{9f}, leaves the
// a row built out of ESC, BEL, U+001F or U+009F green, and none of those four
// is U+0000 or U+007F.
//
// Both survivors matter. NUL is the classic terminator-confusing byte and
// arrives in tracker text as easily as any other control character; DEL
// (U+007F) is the very code point terminalControl's own doc comment calls out
// by name ("the C0 block, DEL, and the C1 block"), so a comment naming it
// while no test covered it was a claim without a holder.
func TestScrubTerminalTextRemovesTheRangesLowerBoundaries(t *testing.T) {
	input := "a\x00b\x7fc"
	want := "abc"
	got := ScrubTerminalText(input)
	if got != want {
		t.Errorf("ScrubTerminalText(%q) = %q, want %q (U+0000 and U+007F are the first and third ranges' own lower boundaries)", input, got, want)
	}
}

// TestScrubNameRemovesEveryControlCodePointAcrossAllRanges is acceptance_test
// 2: both boundaries of every C0/C1/DEL range terminalControl already covers
// (U+0000, U+0008, U+000B, U+001F, U+007F, U+009F), PLUS the two code points
// ScrubTerminalText deliberately keeps for prose but a name may not carry
// (U+0009 TAB, U+000A LF), PLUS U+001B ESC and U+001C FS. Those last two are
// NOT the C0-separator block's own boundaries — that block is U+001C-U+001F,
// so U+001B sits outside it entirely, and U+001F (the block's real upper
// boundary) is already covered above as a range boundary. What U+001B and
// U+001C actually add: neither TestScrubTerminalTextRemovesTheExactRangeBoundaries
// (which pins U+001F and U+009F) nor TestScrubTerminalTextRemovesTheRangesLowerBoundaries
// (which pins U+0000 and U+007F) touches either code point — this row is
// what pins them, for the composed function.
func TestScrubNameRemovesEveryControlCodePointAcrossAllRanges(t *testing.T) {
	points := []rune{0x00, 0x08, 0x09, 0x0a, 0x0b, 0x1b, 0x1c, 0x1f, 0x7f, 0x80, 0x9f}
	for _, r := range points {
		in := string(r)
		if got := ScrubName(in); got != "" {
			t.Errorf("ScrubName(%U) = %q, want \"\" (every range boundary, plus TAB and LF, must scrub to nothing on their own)", r, got)
		}
	}
}

// TestScrubNameIsStrictlyStrongerThanScrubTerminalText is acceptance_test 3.
// ScrubTerminalText must stay UNCHANGED (its own contract, criterion 4 on
// tevel-mol-8q87x): a report is prose, and TAB/LF are its layout. ScrubName
// removes them anyway: a name has no line layout to preserve, and a
// newline or tab inside one corrupts the row zellij paints it into.
func TestScrubNameIsStrictlyStrongerThanScrubTerminalText(t *testing.T) {
	input := "a\nb\tc"
	if got := ScrubTerminalText(input); got != input {
		t.Errorf("ScrubTerminalText(%q) = %q, want it unchanged (TAB/LF are a report's own layout)", input, got)
	}
	want := "abc"
	if got := ScrubName(input); got != want {
		t.Errorf("ScrubName(%q) = %q, want %q (a name is not prose)", input, got, want)
	}
}

// TestScrubNameIsAFixedPointForTheReportedFusingTitle is THE regression row
// for tevel-m9zu6.75. Deleting a control character on BYTE OFFSETS can bring
// two previously non-adjacent bytes together, and here the new pair (c2 80)
// decodes as U+0080, a C1 control the first pass never saw — so a single-pass
// ScrubName is not idempotent and internal/naming's package doc comment,
// which states that a rendered name is a fixed point of this scrub, was
// false.
//
// Asserted on BYTES, never on utf8.ValidString: fleet memory
// go-tolower-sanitizes-invalid-utf8 records that a validity check placed
// after a laundering step can never fire.
//
// Verified to FAIL against the single-pass body: it returned
// e2 80 a0 c2 a0 e2 80 a0 c2 80 fe 20 20, one pass short of the fixed point.
func TestScrubNameIsAFixedPointForTheReportedFusingTitle(t *testing.T) {
	got := ScrubName(fusingTitle)
	if got != fusingTitleFixedPoint {
		t.Errorf("ScrubName(%x) = %x, want %x — the fused c2 80 (U+0080) must be deleted too", fusingTitle, got, fusingTitleFixedPoint)
	}
	if again := ScrubName(got); again != got {
		t.Errorf("ScrubName(ScrubName(%x)) = %x, want it UNCHANGED at %x — a name that is not a fixed point is renamed on every tick forever", fusingTitle, again, got)
	}
}

// TestScrubNameIsAFixedPointAcrossTheSeamBetweenTheTwoRegexps is the row that
// pins WHY the loop wraps the COMPOSITION and cannot be pushed down into
// ScrubTerminalText.
//
// THE TAB AND LF ROWS ARE LOAD-BEARING — do not delete them as duplicates of
// the ESC row. ESC lives in terminalControl, so an idempotent
// ScrubTerminalText would fix that row on its own. TAB and LF are
// deliberately EXCLUDED from terminalControl and deleted by nameControl
// instead, so their fusion is produced at the SEAM BETWEEN terminalControl and
// nameControl — a lower-layer fix never sees it. These two rows are the whole
// evidence for that, and every later pass is a c2 8x deletion, so the fixed
// point is "".
//
// THE TAB AND LF ROWS are verified to FAIL against a single-pass ScrubName:
// each comes back c2 80 rather than "". The ESC row PASSES against it now,
// which is the paragraph above coming true rather than an exception to it —
// tevel-m9zu6.86 made ScrubTerminalText a fixed point of itself, so it settles
// that row on its own, one layer down. That is precisely why the other two are
// the load-bearing ones. (All three failed before that landed.)
func TestScrubNameIsAFixedPointAcrossTheSeamBetweenTheTwoRegexps(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "ESC_in_terminalControl", in: "\xc2\x1b\x80"},
		{name: "TAB_in_nameControl", in: "\xc2\x09\x80"},
		{name: "LF_in_nameControl", in: "\xc2\x0a\x80"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != "" {
				t.Errorf("ScrubName(%x) = %x, want empty — deleting the separator fuses c2 with 80 into U+0080, which a fixed-point scrub deletes too", tc.in, got)
			}
			if again := ScrubName(got); again != got {
				t.Errorf("ScrubName(ScrubName(%x)) = %x, want it UNCHANGED at %x", tc.in, again, got)
			}
		})
	}
}

// TestTheExtremalFusingFamilyIsConsumedWhole is acceptance_test 3, and it
// FAILS on the pre-tevel-m9zu6.86 code: a single terminalControl pass over
// strings.Repeat("\xc2", k) + strings.Repeat("\x80", k) deletes exactly the
// one already-adjacent c2 80 pair in the middle and returns c2^(k-1) 80^(k-1).
// Both halves of the assertion below — ScrubTerminalText AND ScrubName — must
// be "".
//
// This row REPLACES TestScrubNameItselfIteratesPastAnyPlausibleCap, and the
// replacement is a demotion that has to be stated rather than glossed. That
// test claimed to enforce ScrubName's "a cap silently emits a non-fixed-point"
// sentence by feeding input that needed k+1 passes. It cannot claim that any
// more: this family now settles in TWO passes for every k, so a cap of 3 — or
// of any size at all above 2 — is behaviourally identical to the loop.
//
// WHAT STILL HOLDS THE ANTI-CAP SENTENCE, because a test that asserts
// something it cannot detect is worse than no test (fleet memory
// invariant-surviving-the-defect-cannot-detect-it):
//   - At ScrubName's level, a cap of 1 and nothing above it. A hard 1-cap is
//     caught by TestScrubNameIsAFixedPointAcrossTheSeamBetweenTheTwoRegexps,
//     whose TAB and LF rows come back holding c2 80. A hard 2-cap was run
//     against the whole suite these rows then sat in — internal/naming's, as
//     it stood on 2026-08-18 — and nothing went red, which is correct
//     rather than a gap: pass 3 is purely confirmatory, so a 2-cap returns
//     the same value as the loop on every input.
//   - At ScrubTerminalText's cascade, nothing at all. The cascade never
//     truncates more than once per appended byte, and that rests on the
//     cascade's own invariant rather than on today's ranges: deleting the
//     single match an appended byte can expose leaves a prefix of a buffer
//     that already held no match. Its inner `for` and an `if` compute the same
//     function, and it stays a `for` because that spelling states the
//     invariant without leaning on the lemma.
//
// So what this row actually proves is the ROUTE, not the bound: the whole
// family is consumed inside ONE ScrubTerminalText call, in a single
// left-to-right walk, where the old shape needed a pass per pair.
func TestTheExtremalFusingFamilyIsConsumedWhole(t *testing.T) {
	for _, k := range []int{8, 16, 1024} {
		in := strings.Repeat("\xc2", k) + strings.Repeat("\x80", k)
		if got := ScrubTerminalText(in); got != "" {
			t.Errorf("k=%d: ScrubTerminalText(...) = %x, want empty — every c2 80 pair fuses as the one inside it is deleted, and one call must consume all k", k, got)
		}
		got := ScrubName(in)
		if got != "" {
			t.Errorf("k=%d: ScrubName(...) = %x, want empty", k, got)
		}
		if again := ScrubName(got); again != got {
			t.Errorf("k=%d: ScrubName(ScrubName(...)) = %x, want it UNCHANGED at %x", k, again, got)
		}
	}
}

// scrubNamePassCount returns how many scrubNameOnce passes ScrubName needs to
// settle on in, INCLUDING the final confirming pass that changes nothing —
// the same count ScrubName's own loop performs.
//
// IT ALSO CALLS ScrubName AND CHECKS THEY AGREE, which is not decoration. The
// loop below is a RE-IMPLEMENTATION of ScrubName's, and a test that measures a
// copy of an algorithm cannot witness a mutation to the real one — the exact
// indirection that once let a 3-iteration cap ship green. Tying the two
// together here means every row that counts passes also exercises the shipped
// function, so a ScrubName that stops early is caught at the first row rather
// than nowhere.
func scrubNamePassCount(t *testing.T, in string) int {
	t.Helper()
	original := in
	for passes := 1; ; passes++ {
		out := scrubNameOnce(in)
		if out == in {
			if got := ScrubName(original); got != in {
				t.Fatalf("ScrubName(%x) = %x, but iterating scrubNameOnce settles at %x — the shipped loop and this count are measuring different functions", original, got, in)
			}
			return passes
		}
		in = out
	}
}

// TestScrubNameLeavesBytesThatCannotFuseAlone is criterion A4: the loop must
// not weaken TRAP 3. Every row asserts on BYTES and none may use
// utf8.ValidString — a validity check after a laundering step can never fire
// (fleet memory go-tolower-sanitizes-invalid-utf8).
//
// The truncated_U202E_prefix row is the same claim held against the bidi
// class: e2 80 is the first two bytes of U+202E with no third byte, so
// bidiControl cannot match it, and TRAP 3 says the bytes are copied through
// rather than re-encoded into U+FFFD. Since tevel-m9zu6.81 its 80 is an
// ORPHAN C1 byte — no valid encoding covers it once the b follows — so it
// is deleted; the e2, which is not in 0x80-0x9f, survives verbatim, and that
// surviving invalid byte is what the row now holds.
//
// The d9 9b row is the one that catches a NAIVE byte-level scrub: deleting
// every byte in 0x80-0x9f without a continuation test would eat the 9b out of
// a perfectly valid U+065B, whose second byte happens to sit in that range.
// (The fork REJECTED in naming.go excludes continuation bytes by definition,
// so it would leave this row alone.) Go's regexp advances rune by rune and
// never starts a match mid-rune, which is what keeps it intact.
func TestScrubNameLeavesBytesThatCannotFuseAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "lone_invalid_byte", in: "a\xffb", want: "a\xffb"},
		{name: "valid_U065B_whose_second_byte_is_0x9b", in: "\xd9\x9b", want: "\xd9\x9b"},
		{name: "truncated_U202E_prefix", in: "a\xe2\x80b", want: "a\xe2b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != tc.want {
				t.Errorf("ScrubName(%x) = %x, want %x byte for byte", tc.in, got, tc.want)
			}
			if len(got) != len(tc.want) {
				t.Errorf("ScrubName(%x) is %d bytes, want %d — nothing here is part of a fusible pair", tc.in, len(got), len(tc.want))
			}
		})
	}
}

// -- tevel-m9zu6.86: ScrubTerminalText is a fixed point of itself ------------

// scrubCorpusAlphabet is chosen byte by byte rather than sampled, and every
// entry earns its place:
//
//	0x00  a C0 control, and the byte that separates the two halves of the
//	      manufactured CSI this bead was filed for
//	0x09  TAB — the code point terminalControl deliberately KEEPS and
//	      nameControl deletes, i.e. the seam between the two regexps. LF is
//	      the seam's other code point and is deliberately NOT in this
//	      alphabet: adding it would change the corpus size quoted just below.
//	      The LF seam is covered by hand-written rows instead — see
//	      TestScrubNameIsAFixedPointAcrossTheSeamBetweenTheTwoRegexps.
//	0x1b  ESC, the control the scrub rows above reach for most often
//	0x41  'A', ordinary text with no role in any range
//	0x7f  DEL, a range boundary
//	0x80  an orphan continuation byte, and the second byte of U+0080 — the
//	      C1 block's second bytes run 80-9f, so this is one of them
//	0x9b  the raw 8-bit CSI byte, deleted as an orphan since tevel-m9zu6.81
//	0xc2  the lead byte of the entire C1 block, so the first half of every
//	      fusible pair
//	0xd9  the lead byte of a LEGITIMATE rune (U+065B) whose second byte lands
//	      inside 0x80-0x9f, which is what distinguishes a control-code-point
//	      scrub from a naive byte-range one
//	0xff  never valid UTF-8 in any position
var scrubCorpusAlphabet = []byte{0x00, 0x09, 0x1b, 0x41, 0x7f, 0x80, 0x9b, 0xc2, 0xd9, 0xff}

// scrubCorpus is every byte string of length 1 through 4 over
// scrubCorpusAlphabet — 11110 strings, enumerated deterministically with no
// math/rand, so a failing row is reproducible from the bytes the failure
// prints.
//
// MULTI-CHARACTER BY CONSTRUCTION, and that is the point rather than a detail:
// fusion is a property of what sits NEXT TO what, so a sweep over single code
// points proves a strictly weaker property than it looks like it proves (fleet
// memory go-tolower-sanitizes-invalid-utf8). Length 4 is enough to hold a
// fusible pair with a deleted byte between it and a witness on either side.
func scrubCorpus() []string {
	n := len(scrubCorpusAlphabet)
	corpus := make([]string, 0, n+n*n+n*n*n+n*n*n*n)
	words := []string{""}
	for length := 1; length <= 4; length++ {
		next := make([]string, 0, len(words)*len(scrubCorpusAlphabet))
		for _, w := range words {
			for _, b := range scrubCorpusAlphabet {
				next = append(next, w+string([]byte{b}))
			}
		}
		corpus = append(corpus, next...)
		words = next
	}
	return corpus
}

// TestScrubTerminalTextDoesNotManufactureACSI is THE regression row for
// tevel-m9zu6.86, and it FAILS on df52f610.
//
// The input is the one the bead was measured on. Deleting the 00 on BYTE
// OFFSETS brings c2 and 9b together, and c2 9b is U+009B — the 8-bit CSI. The
// 58 right after it is a valid CSI FINAL byte (ECH), so the single-pass
// implementation emitted a syntactically complete control function that was
// never in its input: 61 c2 9b 58 6d 20 62.
//
// Asserted on BYTES (%x) and never through utf8.ValidString: a validity check
// placed after a laundering step can never fire (fleet memory
// go-tolower-sanitizes-invalid-utf8).
func TestScrubTerminalTextDoesNotManufactureACSI(t *testing.T) {
	const in = "\x61\xc2\x00\x9b\x58\x6d\x20\x62"
	const want = "\x61\x58\x6d\x20\x62"
	got := ScrubTerminalText(in)
	if got != want {
		t.Errorf("ScrubTerminalText(%x) = %x, want %x — the c2 9b this function used to manufacture is an 8-bit CSI", in, got, want)
	}
	if again := ScrubTerminalText(got); again != got {
		t.Errorf("ScrubTerminalText(ScrubTerminalText(%x)) = %x, want it UNCHANGED at %x", in, again, got)
	}
}

// TestScrubTerminalTextLeavesNoControlAndIsAFixedPoint is acceptance criteria
// 1 and 2 in their strongest form, over the whole corpus, and it FAILS on
// df52f610 on every fusing row.
//
// The two conjuncts are not the same claim. "No control survives" is the
// stronger one: a control in the OUTPUT could only have been manufactured,
// since a control in the input is deleted by definition. Self-idempotence
// follows from it — a second call has nothing to match — and is asserted
// separately anyway, because that is the property ScrubTerminalText's own doc
// comment states ("A FIXED POINT OF ITSELF, for EVERY input").
func TestScrubTerminalTextLeavesNoControlAndIsAFixedPoint(t *testing.T) {
	for _, in := range scrubCorpus() {
		out := ScrubTerminalText(in)
		if terminalControl.MatchString(out) {
			t.Fatalf("ScrubTerminalText(%x) = %x, which still matches terminalControl — a control in the output was MANUFACTURED", in, out)
		}
		if i := orphanC1Index(out); i >= 0 {
			t.Fatalf("ScrubTerminalText(%x) = %x, whose byte %d is an orphan C1 byte — the 8-bit form of a control", in, out, i)
		}
		if again := ScrubTerminalText(out); again != out {
			t.Fatalf("ScrubTerminalText(ScrubTerminalText(%x)) = %x, want it UNCHANGED at %x", in, again, out)
		}
	}
}

// TestScrubTerminalTextAgreesWithTheIterateReference is acceptance_test 4, and
// it FAILS on df52f610 — today's function is one pass and the reference
// iterates.
//
// The reference is the obvious-but-quadratic spelling of the same function:
// run the deletion until it stops changing anything. Agreeing with it on every
// corpus string is what says the one-pass scanner computes the SAME function,
// so ScrubName, which is layered on top of it, still computes what it did
// before.
//
// Since tevel-m9zu6.81 the reference's round also deletes orphan C1 bytes,
// AFTER the control deletion, as ScrubTerminalText's own round does. It
// finds them with orphanC1Index, which decides "orphan" by looking BACKWARD
// for a valid encoding that covers the byte — a different spelling from
// deleteOrphanC1's forward decode, so the two cannot share a mistake.
func TestScrubTerminalTextAgreesWithTheIterateReference(t *testing.T) {
	reference := func(in string) string {
		for {
			out := terminalControl.ReplaceAllString(in, "")
			if out == in {
				out = withoutOrphanC1(out)
				if out == in {
					return in
				}
			}
			in = out
		}
	}
	for _, in := range scrubCorpus() {
		if got, want := ScrubTerminalText(in), reference(in); got != want {
			t.Fatalf("ScrubTerminalText(%x) = %x, want %x — the scanner must compute what iterating the deletion computes", in, got, want)
		}
	}
}

// TestScrubTerminalTextOutputIsAByteSubsequenceOfItsInput is acceptance_test 6
// and TRAP 3 in its strongest form: it says outright that nothing was
// INVENTED. Every byte of the output appears in the input, in order, with no
// byte rewritten — which is what a re-encoding implementation (strings.Map, a
// []rune round trip, or MatchString(string(r)) inside the cascade) could not
// satisfy, since each writes U+FFFD back over an invalid byte.
//
// It must never be phrased as a utf8.ValidString check: validity after a
// laundering step can never fire (fleet memory
// go-tolower-sanitizes-invalid-utf8). This is a GUARD — it passes on
// df52f610 too — and it subsumes the existing invalid-UTF-8 row rather than
// replacing it.
func TestScrubTerminalTextOutputIsAByteSubsequenceOfItsInput(t *testing.T) {
	for _, in := range scrubCorpus() {
		out := ScrubTerminalText(in)
		if len(out) > len(in) {
			t.Fatalf("ScrubTerminalText(%x) = %x, which is LONGER than its input — this function only deletes", in, out)
		}
		i := 0
		for j := 0; j < len(out); j++ {
			for i < len(in) && in[i] != out[j] {
				i++
			}
			if i == len(in) {
				t.Fatalf("ScrubTerminalText(%x) = %x, whose byte %d is not a surviving input byte in order — something was invented or re-encoded", in, out, j)
			}
			i++
		}
	}
}

// BenchmarkScrubTerminalText records the three numbers in
// ScrubTerminalText's doc comment. It is a MEASUREMENT, not an assertion:
// this benchmark deliberately asserts nothing about elapsed time, because
// timing assertions in this repo go red under parallel load.
//
// The extremal case is the one the design exists for. Under a shape that
// re-runs the whole deletion pass per fusion, 64 KiB of it costs 32769 passes
// and roughly 25 s; here it is one left-to-right walk.
func BenchmarkScrubTerminalText(b *testing.B) {
	const size = 64 * 1024
	// The middle dot is two bytes, so this unit is 31 bytes and not 30. Divide
	// by its real length: with size/30 the two prose cases were 66.1 KiB while
	// the extremal one was exactly 64 KiB, and the three numbers exist to be
	// compared against each other.
	const unit = "tevel-a1 · Add rate limiting. "
	clean := strings.Repeat(unit, size/len(unit))
	cases := []struct {
		name string
		in   string
	}{
		{name: "control_free", in: clean},
		{name: "one_ESC", in: clean[:len(clean)/2] + "\x1b" + clean[len(clean)/2:]},
		{name: "extremal_fusing_family", in: strings.Repeat("\xc2", size/2) + strings.Repeat("\x80", size/2)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.in)))
			for i := 0; i < b.N; i++ {
				_ = ScrubTerminalText(tc.in)
			}
		})
	}
}

// TestBidiControlRangeIsExactlyUnicodeBidiControl holds bidiControl's literal
// class against the stdlib table it copies, across the whole code-point
// space. The literal exists because RE2 has no \p{Bidi_Control} — Go's regexp
// resolves \p{...} against unicode.Categories and unicode.Scripts only, and
// Bidi_Control lives in unicode.Properties — so the copy is checked rather
// than derived; see bidiControl for why it is written out.
//
// A failure here means a Unicode revision moved the table, not that this test
// is wrong: the remedy is to widen the literal in naming.go, never to relax
// the sweep. Without it a newly-added bidi control would go unscrubbed
// silently, which is the whole reason criterion A2 asks for a derived set.
func TestBidiControlRangeIsExactlyUnicodeBidiControl(t *testing.T) {
	mismatches := 0
	for r := rune(0); r <= 0x10FFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue // surrogates cannot appear in a Go string
		}
		got := bidiControl.MatchString(string(r))
		want := unicode.Is(unicode.Bidi_Control, r)
		if got != want {
			mismatches++
			if mismatches <= 8 {
				t.Errorf("U+%04X: bidiControl.MatchString = %t, unicode.Is(unicode.Bidi_Control) = %t", r, got, want)
			}
		}
	}
	if mismatches > 8 {
		t.Errorf("%d code points mismatch in total; only the first 8 are listed", mismatches)
	}

	// The surrogate skip above can only hide a mismatch if the stdlib table
	// itself reaches into that block, so hold that separately rather than
	// assuming it.
	for r := rune(0xD800); r <= 0xDFFF; r++ {
		if unicode.Is(unicode.Bidi_Control, r) {
			t.Errorf("unicode.Bidi_Control contains U+%04X, inside the surrogate range this sweep skips", r)
		}
	}
}

// TestBidiFusingChainsSettleInTwoPasses is tevel-ig97i. A bidi control is a
// multi-byte encoding, so deleting one is a FUSION SITE: the bytes either side
// become adjacent and can spell a fresh bidi control the deleting pass never
// saw. Under a plain ReplaceAllString each level of such a chain cost one more
// pass of ScrubName's loop — measured k+1 on #674 as shipped, the same
// quadratic tevel-m9zu6.86 removed from terminalControl.
//
// Orphan C1 deletion (tevel-m9zu6.81) later cut those chains short by
// COINCIDENCE: every bidi encoding happens to carry a 0x80-0x9f byte (the 80
// or 81 of U+20xx, the 9c of U+061C), and an outer level's such byte is an
// orphan once the inner level is gone, so the ReplaceAllString shape settled
// every family here in THREE passes (measured 2026-11-03, and no worse over an
// exhaustive length-7 search and a hill-climb to length 60). That is an
// exhaustiveness argument over the ranges — the kind this package refuses to
// rest a cost on. Run through cascadeDelete instead, every chain is
// consumed inside the pass that starts it whatever the ranges hold: one
// changing pass and one confirming pass, for every k.
//
// The count is the assertion, not the output — the output is "" either way;
// every k >= 2 row measures 3 on the ReplaceAllString shape and so goes red
// on it. The k=1 rows are a single literal control with nothing fused, 2
// passes on either shape; they hold the base case.
func TestBidiFusingChainsSettleInTwoPasses(t *testing.T) {
	for _, k := range []int{1, 2, 8, 64} {
		for _, tc := range []struct {
			name string
			in   string
		}{
			// k leads, then k tails: each level is a bidi control once the
			// level inside it is deleted. U+202A is e2 80 aa, U+2066 e2 81 a6,
			// U+061C d8 9c (the two-byte member of the class).
			{name: "U202A", in: strings.Repeat("\xe2", k) + strings.Repeat("\x80\xaa", k)},
			{name: "U2066", in: strings.Repeat("\xe2", k) + strings.Repeat("\x81\xa6", k)},
			{name: "U061C", in: strings.Repeat("\xd8", k) + strings.Repeat("\x9c", k)},
		} {
			t.Run(fmt.Sprintf("%s_k%d", tc.name, k), func(t *testing.T) {
				if got := ScrubName(tc.in); got != "" {
					t.Errorf("ScrubName(%x) = %x, want empty — every level of the chain is a bidi control once the one inside it is deleted", tc.in, got)
				}
				if passes := scrubNamePassCount(t, tc.in); passes != 2 {
					t.Errorf("k=%d: ScrubName settled in %d passes, want 2 — a bidi fusion chain must be consumed in the pass that starts it, not a pass per level", k, passes)
				}
			})
		}
	}
}

// TestScrubNameStripsALiteralBidiControlFromTrackerText is criterion A1's
// LARGER half. Fusion is the smaller one: every row below passed straight
// through ScrubName unchanged before this change, with no fusion involved at
// all — a bead title carrying U+202E reached a pane or tab title intact. A
// fusion-only fix would leave all of it open.
func TestScrubNameStripsALiteralBidiControlFromTrackerText(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "U061C_arabic_letter_mark", in: "a\u061cb"},
		{name: "U200E_left_to_right_mark", in: "a\u200eb"},
		{name: "U200F_right_to_left_mark", in: "a\u200fb"},
		{name: "U202A_left_to_right_embedding", in: "a\u202ab"},
		{name: "U202E_right_to_left_override", in: "a\u202eb"},
		{name: "U2066_left_to_right_isolate", in: "a\u2066b"},
		{name: "U2069_pop_directional_isolate", in: "a\u2069b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != "ab" {
				t.Errorf("ScrubName(%x) = %x, want %x", tc.in, got, "ab")
			}
			if again := ScrubName(got); again != got {
				t.Errorf("ScrubName is not a fixed point at %x: a second pass gives %x", got, again)
			}
		})
	}
}

// TestScrubNameStripsABidiControlThatFusionInvented is criterion A1's other
// half: a bidi control the input never contained, assembled by byte-offset
// deletion bringing two previously non-adjacent bytes together. It reaches the
// new class only through ScrubName's fixed-point loop, so it also proves the
// class participates in that loop.
//
// Every row here fuses on an ESC, which is terminalControl's own byte, so the
// fusion happens inside ScrubTerminalText's scan. The counts say the fused
// control costs no pass beyond the one that invented it.
//
// CORRECTION, measured 2026-08-19: this comment used to claim those counts
// pinned bidiControl running LAST inside scrubNameOnce. They do not. With the
// fusing byte inside terminalControl, the fused control is already standing
// when scrubNameOnce's other two steps run, so bidiControl deletes it in that
// same pass from either side of nameControl — swapping those two leaves every
// row here green, and swapping terminalControl and nameControl does too.
// TestScrubNameStripsABidiControlThatANameControlDeletionFused below is what
// pins the bidiControl-last seam; the seam rows in
// TestScrubNamePassCountMatchesTheDocumentedBound are what go red on the
// terminalControl-first one.
//
// The counts were re-measured against this implementation; a count that
// differs is a signal about the implementation, not a number to edit.
func TestScrubNameStripsABidiControlThatFusionInvented(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     string
		passes int
	}{
		{name: "U202E_fused_from_e2_80_ae", in: "\xe2\x1b\x80\x1b\xae", passes: 2},
		{name: "U202E_fused_through_a_C1_pair", in: "\xe2\xc2\x1b\x80\x80\x1b\xae", passes: 2},
		{name: "U2066_fused_from_e2_81_a6", in: "\xe2\x1b\x81\x1b\xa6", passes: 2},
		{name: "U061C_fused_from_d8_9c", in: "\xd8\x1b\x9c", passes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != "" {
				t.Errorf("ScrubName(%x) = %x, want it empty — the fused bidi control must not survive", tc.in, got)
			}
			if again := ScrubName(got); again != got {
				t.Errorf("ScrubName is not a fixed point at %x: a second pass gives %x", got, again)
			}
			if passes := scrubNamePassCount(t, tc.in); passes != tc.passes {
				t.Errorf("ScrubName(%x) settled in %d passes, want %d — a fusion-invented bidi control costs no pass beyond the one that invented it", tc.in, passes, tc.passes)
			}
		})
	}
}

// TestScrubNameStripsABidiControlThatANameControlDeletionFused is the same
// claim at the OTHER seam of scrubNameOnce, the one an ESC can never reach.
// Here the byte whose deletion fuses the bidi control is a TAB or an LF —
// nameControl's own, deliberately excluded from terminalControl — so the
// fusion happens AFTER ScrubTerminalText's scan has finished, and only
// bidiControl running after nameControl can still delete it in the pass that
// invented it.
//
// The asserted count is what pins that: run bidiControl BEFORE nameControl and
// each row's fused control survives the pass it was fused in and needs a THIRD
// pass, so the 2 below goes red. Measured 2026-08-19 by making exactly that
// swap. The surviving bytes are the same either way — only the count moves,
// which is why these rows assert a count and not just the output.
func TestScrubNameStripsABidiControlThatANameControlDeletionFused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     string
		passes int
	}{
		{name: "U061C_fused_from_d8_TAB_9c", in: "a\xd8\x09\x9cb", passes: 2},
		{name: "U061C_fused_from_d8_LF_9c", in: "a\xd8\x0a\x9cb", passes: 2},
		{name: "U200E_fused_from_e2_TAB_80_8e", in: "a\xe2\x09\x80\x8eb", passes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != "ab" {
				t.Errorf("ScrubName(%x) = %x, want %x — the fused bidi control must not survive", tc.in, got, "ab")
			}
			if again := ScrubName(got); again != got {
				t.Errorf("ScrubName is not a fixed point at %x: a second pass gives %x", got, again)
			}
			if passes := scrubNamePassCount(t, tc.in); passes != tc.passes {
				t.Errorf("ScrubName(%x) settled in %d passes, want %d — that count is what pins nameControl running before bidiControl", tc.in, passes, tc.passes)
			}
		})
	}
}

// TestScrubNameKeepsTheJoinControlsLegitimateTextNeeds is criterion A3, and it
// exists to fail loudly if anyone widens the scrub to the zero-width class by
// reflex. unicode.Join_Control (U+200C ZWNJ, U+200D ZWJ) is disjoint from
// unicode.Bidi_Control, and both strings below are ordinary tracker text this
// package says outright it can never refuse.
//
// Asserted on BYTES and on len(), never with utf8.ValidString — a validity
// check after a laundering step can never fire (fleet memory
// go-tolower-sanitizes-invalid-utf8).
func TestScrubNameKeepsTheJoinControlsLegitimateTextNeeds(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "emoji_ZWJ_sequence", in: "\U0001F468\u200d\U0001F469"},
		{name: "arabic_ZWNJ_pair", in: "\u0645\u200c\u0646"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubName(tc.in)
			if got != tc.in {
				t.Errorf("ScrubName(%x) = %x, want it unchanged byte for byte", tc.in, got)
			}
			if len(got) != len(tc.in) {
				t.Errorf("ScrubName(%x) is %d bytes, want %d", tc.in, len(got), len(tc.in))
			}
		})
	}
}

// -- tevel-m9zu6.81: orphan C1 bytes ----------------------------------------

// isOrphanC1 reports whether text[i] is an ORPHAN C1 BYTE: in 0x80-0x9f and
// covered by no valid UTF-8 encoding. It decides that by looking BACKWARD —
// for each of the three positions a lead byte covering i could sit at, does a
// valid encoding start there and reach past i? — which is a deliberately
// different spelling from deleteOrphanC1's forward decode, so a test holding
// one against the other is not measuring a copy. It is exact for the same
// reason the forward decode is: a valid encoding starts on a non-continuation
// byte, so two valid encodings never overlap and one covering i is the one
// any decoder would find.
func isOrphanC1(text string, i int) bool {
	if b := text[i]; b < 0x80 || b > 0x9f {
		return false
	}
	for back := 1; back <= utf8.UTFMax-1 && back <= i; back++ {
		if _, size := utf8.DecodeRuneInString(text[i-back:]); size > back {
			return false
		}
	}
	return true
}

// orphanC1Index returns the index of the first orphan C1 byte in text, or -1.
func orphanC1Index(text string) int {
	for i := 0; i < len(text); i++ {
		if isOrphanC1(text, i) {
			return i
		}
	}
	return -1
}

// withoutOrphanC1 deletes every orphan C1 byte of text AT ONCE, each judged
// against the same unmodified text. Deleting them one at a time and
// re-judging is a different function: in f0 80 90 80 80 every byte after the
// f0 is an orphan, but delete only the first and f0 90 80 80 is U+10000.
// deleteOrphanC1 deletes simultaneously, so the reference does too.
func withoutOrphanC1(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if !isOrphanC1(text, i) {
			b.WriteByte(text[i])
		}
	}
	return b.String()
}

// orphanCorpusAlphabet widens scrubCorpusAlphabet with the bytes the orphan
// deletion is sensitive to and the original alphabet lacks: e0, f0 and f4
// are the only lead bytes that REJECT some 0x80-0x9f second byte, so they are
// the only ones an orphan deletion can fuse with; 0x90 sits on f0's and f4's
// boundaries; 0xa0 is a continuation byte OUTSIDE 0x80-0x9f, which an orphan
// deletion keeps and so can splice onto a lead. Lengths 1-4 again, so this
// sweep is 14^4 + 14^3 + 14^2 + 14 = 41370 strings.
var orphanCorpusAlphabet = []byte{0x00, 0x09, 0x1b, 0x41, 0x80, 0x90, 0x9b, 0xa0, 0xc2, 0xd9, 0xe0, 0xf0, 0xf4, 0xff}

func orphanCorpus() []string {
	var corpus []string
	words := []string{""}
	for length := 1; length <= 4; length++ {
		var next []string
		for _, w := range words {
			for _, b := range orphanCorpusAlphabet {
				next = append(next, w+string([]byte{b}))
			}
		}
		corpus = append(corpus, next...)
		words = next
	}
	return corpus
}

// TestScrubTerminalTextDeletesAnOrphanC1Byte is THE regression row for
// tevel-m9zu6.81, and it FAILS on the code-point-shaped scrub it replaces:
// ScrubTerminalText("a\x9bb") was 61 9b 62, a live 8-bit CSI handed to any
// terminal in 8-bit C1 mode. The sgr row is the shape the tevel-m9zu6.84
// security review measured reaching an argv word: two 8-bit CSIs, each
// followed by a complete SGR parameter list.
//
// The KEEP rows are what separate this from a naive byte-range delete, and
// each fails one specific wrong implementation: d9 9b and e2 80 9b are VALID
// runes (U+065B, U+201B) whose continuation byte lies in 0x80-0x9f, so a
// delete-every-byte-in-range scrub eats them; ff is invalid but outside the
// range, so a delete-every-invalid-byte scrub eats it. Asserted on BYTES and
// never through utf8.ValidString (fleet memory go-tolower-sanitizes-invalid-utf8).
func TestScrubTerminalTextDeletesAnOrphanC1Byte(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "lone_8bit_CSI", in: "a\x9bb", want: "ab"},
		{name: "8bit_CSI_with_SGR", in: "x\x9b31m red \x9b0m", want: "x31m red 0m"},
		{name: "range_bottom", in: "\x80", want: ""},
		{name: "range_top", in: "\x9f", want: ""},
		{name: "truncated_U202E_prefix_keeps_its_lead", in: "a\xe2\x80b", want: "a\xe2b"},
		{name: "after_an_invalid_lead", in: "\xff\x9b", want: "\xff"},
		{name: "keeps_U065B", in: "\xd9\x9b", want: "\xd9\x9b"},
		{name: "keeps_U201B", in: "\xe2\x80\x9b", want: "\xe2\x80\x9b"},
		{name: "keeps_an_invalid_byte_outside_the_range", in: "a\xffb", want: "a\xffb"},
		{name: "keeps_an_orphan_continuation_outside_the_range", in: "a\xa0b", want: "a\xa0b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ScrubTerminalText(tc.in); got != tc.want {
				t.Errorf("ScrubTerminalText(%x) = %x, want %x", tc.in, got, tc.want)
			}
			if got := ScrubName(tc.in); got != tc.want {
				t.Errorf("ScrubName(%x) = %x, want %x", tc.in, got, tc.want)
			}
		})
	}
}

// TestOrphanDeletionCanFuseAndTheLoopSettlesIt is the row that keeps
// ScrubTerminalText's loop from looking like decoration. Deleting an orphan
// works on byte offsets, so it can splice two bytes together exactly as a
// control deletion can: e0 accepts only a0-bf as its second byte, so in
// e0 80 a0 a0 the 80 is an orphan, and deleting it leaves e0 a0 a0 = U+0800,
// which was never in the input. That fusion makes no control today, for an
// exhaustiveness reason over the current ranges that ScrubTerminalText's doc
// comment states and declines to rest the fixed point on.
func TestOrphanDeletionCanFuseAndTheLoopSettlesIt(t *testing.T) {
	const in = "\xe0\x80\xa0\xa0"
	const want = "\xe0\xa0\xa0"
	got := ScrubTerminalText(in)
	if got != want {
		t.Errorf("ScrubTerminalText(%x) = %x, want %x", in, got, want)
	}
	if again := ScrubTerminalText(got); again != got {
		t.Errorf("ScrubTerminalText(ScrubTerminalText(%x)) = %x, want it UNCHANGED at %x", in, again, got)
	}
}

// scrubTerminalTextRounds counts the rounds ScrubTerminalText's loop runs on
// in, the confirming one included, and — like scrubNamePassCount — checks the
// shipped function agrees with this re-implementation of its loop, so the
// count cannot drift off the real thing.
func scrubTerminalTextRounds(t *testing.T, in string) int {
	t.Helper()
	original := in
	for rounds := 1; ; rounds++ {
		out := deleteOrphanC1(scrubControls(in))
		if out == in {
			if got := ScrubTerminalText(original); got != in {
				t.Fatalf("ScrubTerminalText(%x) = %x, but iterating its round settles at %x", original, got, in)
			}
			return rounds
		}
		in = out
	}
}

// TestScrubTerminalTextSettlesInOneChangingRound holds the COST claim in
// ScrubTerminalText's doc comment — at most two rounds, one changing and one
// confirming — over a corpus built around the bytes an orphan deletion can
// fuse. It is the claim that rests on the exhaustiveness argument over
// today's ranges, so it is measured here rather than trusted: widen
// terminalControl past U+07FF and this is the test that goes red. If it does,
// the fixed point still holds, because the loop does not depend on it; what
// has to change is the cost paragraph.
//
// It also holds the stronger property over the same corpus: no control and
// no orphan C1 byte in the output, judged by orphanC1Index's independent
// spelling, and the output a fixed point.
func TestScrubTerminalTextSettlesInOneChangingRound(t *testing.T) {
	worst := 0
	for _, in := range orphanCorpus() {
		rounds := scrubTerminalTextRounds(t, in)
		worst = max(worst, rounds)
		if rounds > 2 {
			t.Fatalf("ScrubTerminalText(%x) ran %d rounds, want at most 2 — an orphan deletion fused something the cascade then had to delete", in, rounds)
		}
		out := ScrubTerminalText(in)
		if terminalControl.MatchString(out) {
			t.Fatalf("ScrubTerminalText(%x) = %x, which still matches terminalControl", in, out)
		}
		if i := orphanC1Index(out); i >= 0 {
			t.Fatalf("ScrubTerminalText(%x) = %x, whose byte %d is an orphan C1 byte", in, out, i)
		}
		if again := ScrubTerminalText(out); again != out {
			t.Fatalf("ScrubTerminalText(ScrubTerminalText(%x)) = %x, want it UNCHANGED at %x", in, again, out)
		}
	}
	if worst != 2 {
		t.Errorf("the worst input ran %d rounds; the corpus is meant to reach 2, or it is not exercising the orphan deletion at all", worst)
	}
}

// TestScrubNameLeavesNoOrphanC1ByteAndOutranksScrubTerminalText is ScrubName's
// half of the corpus sweep: its fixed point carries no control, no TAB or LF,
// no bidi control and no orphan C1 byte, so ScrubTerminalText has nothing
// left to delete from it. That last clause is "strictly stronger" stated as
// a property rather than as a row, and it is what the orphan-last placement
// inside scrubNameOnce must not break.
func TestScrubNameLeavesNoOrphanC1ByteAndOutranksScrubTerminalText(t *testing.T) {
	for _, in := range orphanCorpus() {
		out := ScrubName(in)
		if i := orphanC1Index(out); i >= 0 {
			t.Fatalf("ScrubName(%x) = %x, whose byte %d is an orphan C1 byte", in, out, i)
		}
		if terminalControl.MatchString(out) || nameControl.MatchString(out) || bidiControl.MatchString(out) {
			t.Fatalf("ScrubName(%x) = %x, which still carries a character ScrubName strips", in, out)
		}
		if st := ScrubTerminalText(out); st != out {
			t.Fatalf("ScrubTerminalText(ScrubName(%x)) = %x, want it UNCHANGED at %x", in, st, out)
		}
	}
}

// TestOrphanDeletionRunsLastInScrubNameOnce pins the placement ScrubName's doc
// comment argues for. With the orphan deletion LAST, the TAB in c2 09 80 is
// gone before the 80 is judged, so c2 80 fuses and the next pass deletes it
// whole: "" in 3 passes. Composing ScrubTerminalText first instead would judge
// the 80 an orphan while the TAB still separates it, delete it, and leave c2.
// The bidi row used to be a second seam orphan deletion cannot close: U+2066
// is e2 81 a6, fused by deleting a U+200E between e2 81 and a6, and its a6 is
// outside 0x80-0x9f, so it took 3 passes. Since tevel-ig97i bidiControl runs
// through the same cascade as terminalControl, which deletes the fused U+2066
// in the pass that fused it. The row now pins that ONE pass suffices; the
// TAB/LF seam is what still keeps the loop.
func TestOrphanDeletionRunsLastInScrubNameOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     string
		once   string
		passes int
	}{
		{name: "TAB_seam_still_fuses", in: "\xc2\x09\x80", once: "\xc2\x80", passes: 3},
		{name: "bidi_fused_by_a_bidi_deletion", in: "\xe2\x81\u200e\xa6", once: "", passes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scrubNameOnce(tc.in); got != tc.once {
				t.Errorf("scrubNameOnce(%x) = %x, want %x", tc.in, got, tc.once)
			}
			if got := ScrubName(tc.in); got != "" {
				t.Errorf("ScrubName(%x) = %x, want empty", tc.in, got)
			}
			if passes := scrubNamePassCount(t, tc.in); passes != tc.passes {
				t.Errorf("ScrubName(%x) settled in %d passes, want %d", tc.in, passes, tc.passes)
			}
		})
	}
}
