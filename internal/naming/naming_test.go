package naming

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

// strp is this file's own string-pointer helper — model's is unexported to
// its own package, and RunState.Questions and PullRequest need pointers.
func strp(s string) *string { return &s }

// newRun builds a run with fixed defaults (run_id=bead_id="tevel-a1",
// title="Add rate limiting"), with the caller free to override anything else
// via mutate.
func newRun(mutate func(*model.RunState)) model.RunState {
	r := model.NewRunState("tevel-a1")
	r.Title = "Add rate limiting"
	if mutate != nil {
		mutate(&r)
	}
	return r
}

// testNeedsInputMarker, testBlockedMarker, testExhaustedMarker,
// testStalledMarker and testMarkers are test-local marker literals and the
// marker set built from them — HARDCODED here, deliberately never referencing naming.go's own
// NeedsInputMarker/BlockedMarker/ExhaustedMarker/StalledMarker/DefaultMarkers.
//
// Every marker-mechanism test below (render/decorate/strip) renders and
// decorates through THESE values. A test that instead fed DefaultMarkers as input and built its
// "want" string from the very same source constants would compare a mutated
// constant against itself — that was this package's own uncaught-mutant
// class (see naming.go's four marker constants). The literal-pin tests next
// to TestStalledMarkerLiteralIsBracketedStalled are what actually pin each of
// those four constants against its expected value.
const (
	testNeedsInputMarker = "[NEEDS INPUT]"
	testBlockedMarker    = "[BLOCKED]"
	testExhaustedMarker  = "[EXHAUSTED]"
	testStalledMarker    = "[STALLED]"
)

var testMarkers = Markers{
	Exhausted:  testExhaustedMarker,
	Blocked:    testBlockedMarker,
	NeedsInput: testNeedsInputMarker,
	Stalled:    testStalledMarker,
}

// -- RenderPaneTitle / pr_segment ----------------------------------------

// The expected string is the LITERAL ("tevel-a1 · Add rate limiting") — not "tevel-a1" + Separator + "...",
// which would stay green even if Separator's own value regressed (e.g. to
// " - "), since it built its own expectation from the very constant under
// test. The middle dot is written as a \u escape rather than a pasted
// character, matching Separator's own doc comment on why this package does
// that.
func TestTitleCarriesBeadAndTask(t *testing.T) {
	got := RenderPaneTitle(newRun(nil), DefaultMarkers, 72)
	want := "tevel-a1 \u00b7 Add rate limiting"
	if got != want {
		t.Errorf("RenderPaneTitle = %q, want %q", got, want)
	}
}

func TestAnsweredQuestionClearsTheMarker(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.Questions = []model.Question{{ID: "q1", Text: "which env?", Answer: strp("dev")}}
	})
	title := RenderPaneTitle(run, testMarkers, 72)
	if strings.Contains(title, testNeedsInputMarker) {
		t.Errorf("title %q must not carry %q once answered", title, testNeedsInputMarker)
	}
}

// TestRenderPaneTitleSegmentOrderIsBeadTaskThenPR pins the exact rendered
// string at a maxLength where the task is truncated but not dropped, so the
// bead id, task, and PR segments are ALL present and in a known order. The
// two tests around this one only assert HasPrefix(bead id) and
// Contains("PR#531") — order-blind checks that stay green even if
// RenderPaneTitle's two `parts = append(...)` calls at the task/PR segments
// were swapped, which would put the PR segment before the task instead of
// after it.
func TestRenderPaneTitleSegmentOrderIsBeadTaskThenPR(t *testing.T) {
	pr := model.NewPullRequest(531)
	pr.CI = model.CiSuccess
	run := newRun(func(r *model.RunState) { r.PR = &pr })
	title := RenderPaneTitle(run, DefaultMarkers, 40)

	want := "tevel-a1 \u00b7 Add rate li\u2026 \u00b7 PR#531 \u21e6 ready"
	if title != want {
		t.Errorf("RenderPaneTitle = %q, want %q (bead, then task, then PR segment, in that order)", title, want)
	}
}

func TestTruncationNeverEatsTheBeadIDOrThePullRequest(t *testing.T) {
	pr := model.NewPullRequest(531)
	pr.CI = model.CiSuccess
	run := newRun(func(r *model.RunState) {
		r.Title = strings.Repeat("A", 200)
		r.PR = &pr
	})
	title := RenderPaneTitle(run, testMarkers, 60)

	if !strings.HasPrefix(title, "tevel-a1") {
		t.Errorf("title %q must start with the bead id", title)
	}
	if !strings.Contains(title, "PR#531") {
		t.Errorf("title %q must keep the PR segment", title)
	}
}

// -- tab decoration / tab names ---------------------------------------------

func TestTabDecorationIsIdempotent(t *testing.T) {
	active := testMarkers.Active(ActiveFlags{NeedsInput: true})
	once := DecorateTab("Agentic", active, testMarkers.Known())
	twice := DecorateTab(once, active, testMarkers.Known())
	want := "Agentic " + testNeedsInputMarker
	if once != want {
		t.Errorf("once = %q, want %q", once, want)
	}
	if twice != once {
		t.Errorf("twice = %q, want %q (idempotent)", twice, once)
	}
}

func TestTabDecorationClearsWhenInputIsNoLongerNeeded(t *testing.T) {
	decorated := DecorateTab("Agentic", testMarkers.Active(ActiveFlags{NeedsInput: true}), testMarkers.Known())
	cleared := DecorateTab(decorated, nil, testMarkers.Known())
	if cleared != "Agentic" {
		t.Errorf("cleared = %q, want %q", cleared, "Agentic")
	}
}

// TestTabDecorationSwapsOneMarkerForTheOther: a tab that was blocked and is
// now only asking must not keep both.
func TestTabDecorationSwapsOneMarkerForTheOther(t *testing.T) {
	blocked := DecorateTab("Agentic", testMarkers.Active(ActiveFlags{Blocked: true}), testMarkers.Known())
	swapped := DecorateTab(blocked, testMarkers.Active(ActiveFlags{NeedsInput: true}), testMarkers.Known())
	if want := "Agentic " + testNeedsInputMarker; swapped != want {
		t.Errorf("swapped = %q, want %q", swapped, want)
	}
}

func TestBothTabsCarryTheMarker(t *testing.T) {
	names := TabNamesFor("Agentic", "-slaves", testMarkers.Active(ActiveFlags{NeedsInput: true}), testMarkers)
	if want := "Agentic " + testNeedsInputMarker; names.Home != want {
		t.Errorf("Home = %q, want %q", names.Home, want)
	}
	if want := "Agentic-slaves " + testNeedsInputMarker; names.Slaves != want {
		t.Errorf("Slaves = %q, want %q", names.Slaves, want)
	}
}

func TestSlavesTabNameSurvivesADoublyDecoratedHomeTab(t *testing.T) {
	names := TabNamesFor("Agentic "+testBlockedMarker+" "+testNeedsInputMarker, "-slaves", nil, testMarkers)
	if names.Home != "Agentic" {
		t.Errorf("Home = %q, want %q", names.Home, "Agentic")
	}
	if names.Slaves != "Agentic-slaves" {
		t.Errorf("Slaves = %q, want %q", names.Slaves, "Agentic-slaves")
	}
}

// -- BeadIDFromTitle -------------------------------------------------

func TestBeadIDIsRecoverableFromADoublyMarkedTitle(t *testing.T) {
	pr := model.NewPullRequest(3)
	run := newRun(func(r *model.RunState) {
		r.Blocked = true
		r.Questions = []model.Question{{ID: "q1", Text: "?"}}
		r.PR = &pr
	})
	title := RenderPaneTitle(run, testMarkers, 72)
	pattern := `[A-Za-z][A-Za-z0-9_]*-[A-Za-z0-9]+(?:\.[A-Za-z0-9]+)*`
	id, err := BeadIDFromTitle(title, pattern)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned an error: %v", err)
	}
	if id != "tevel-a1" {
		t.Errorf("id = %q, want %q", id, "tevel-a1")
	}
}

func TestUnrelatedPaneTitleYieldsNoBeadID(t *testing.T) {
	id, err := BeadIDFromTitle("scheduler console", `tevel-[a-z0-9]+`)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned an error: %v", err)
	}
	if id != "" {
		t.Errorf("id = %q, want empty", id)
	}
}

// -- fleet_domain -----------------------------------------------------------

func TestFleetDomainReadsTheFleetOffASlavesTab(t *testing.T) {
	if got := FleetDomain("Rust-slaves", "-slaves", nil); got != "rust" {
		t.Errorf("FleetDomain = %q, want %q", got, "rust")
	}
}

func TestFleetDomainIsEmptyForATabThatIsNotASlavesTab(t *testing.T) {
	if got := FleetDomain("Rust", "-slaves", nil); got != "" {
		t.Errorf("FleetDomain = %q, want empty", got)
	}
}

func TestFleetDomainStripsMarkersBeforeMatchingTheSuffix(t *testing.T) {
	got := FleetDomain("Rust-slaves "+testNeedsInputMarker, "-slaves", []string{testNeedsInputMarker})
	if got != "rust" {
		t.Errorf("FleetDomain = %q, want %q", got, "rust")
	}
}

// TestFleetDomainIsEmptyWhenTheSuffixItselfIsEmpty: an unconfigured suffix
// cannot mean "every tab is a slaves tab".
func TestFleetDomainIsEmptyWhenTheSuffixItselfIsEmpty(t *testing.T) {
	if got := FleetDomain("Rust-slaves", "", nil); got != "" {
		t.Errorf("FleetDomain = %q, want empty", got)
	}
}

// TestWorkerTabDomain: a worker tab is either the single "<base><suffix>" tab
// or a numbered "<base><suffix>-N" tab (N a positive integer, no leading zero);
// anything else is not a worker tab and yields "".
func TestWorkerTabDomain(t *testing.T) {
	rows := []struct {
		tab     string
		markers []string
		want    string
	}{
		{tab: "Agentic-slaves-3", markers: nil, want: "agentic"},
		{tab: "Agentic-slaves", markers: nil, want: "agentic"},
		{tab: "Agentic-slaves-0", markers: nil, want: ""},
		{tab: "Other", markers: nil, want: ""},
		{tab: "Agentic-slaves-12 " + testNeedsInputMarker, markers: []string{testNeedsInputMarker}, want: "agentic"},
	}
	for _, row := range rows {
		t.Run(row.tab, func(t *testing.T) {
			if got := WorkerTabDomain(row.tab, "-slaves", row.markers); got != row.want {
				t.Errorf("WorkerTabDomain(%q) = %q, want %q", row.tab, got, row.want)
			}
		})
	}
}

// -- stalled ----------------------------------------------------------------

func TestARunCarryingAllFourFactsShowsThemInLadderOrder(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.Exhausted = true
		r.Blocked = true
		r.Questions = []model.Question{{ID: "q1", Text: "which env?"}}
		r.Stalled = true
	})
	title := RenderPaneTitle(run, testMarkers, 72)
	want := testExhaustedMarker + " " + testBlockedMarker + " " + testNeedsInputMarker + " " + testStalledMarker + " "
	if !strings.HasPrefix(title, want) {
		t.Errorf("title %q must start with %q", title, want)
	}
}

// -- code points, not bytes -------------------------------

// TestRenderPaneTitleBudgetIsCodePointsNotBytes constructs a title out of a
// two-byte-per-code-point rune (é, U+00E9) so a byte-counting budget and a
// code-point-counting budget disagree about how much of it fits. The
// expected string is built independently (plain strings.Repeat/rune slicing,
// never calling shorten or RenderPaneTitle), so a byte-length mutant in
// shorten's budget arithmetic produces a different string and this
// comparison catches it.
func TestRenderPaneTitleBudgetIsCodePointsNotBytes(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.BeadID = "b"                    // 1 code point, 1 byte: keeps the fixed part trivial to hand-check
		r.Title = strings.Repeat("é", 20) // 20 code points, 40 bytes
	})

	// fixed = len(prefix=0) + len(parts[0]="b"=1) + 0 (no PR) = 1
	// budget = maxLength - fixed - len(Separator=3) = maxLength - 4
	const maxLength = 14 // budget = 10
	title := RenderPaneTitle(run, DefaultMarkers, maxLength)

	// shorten: 20 code points > budget(10); budget(10) > len(Ellipsis)(1); so
	// take the first budget-1=9 CODE POINTS (9 é's, 18 bytes — NOT the first
	// 9 BYTES, which would be 4 whole é's plus a stray lead byte) and append
	// the ellipsis.
	wantTask := strings.Repeat("é", 9) + Ellipsis
	want := "b" + Separator + wantTask
	if title != want {
		t.Errorf("RenderPaneTitle = %q, want %q (budget must be counted in code points, not bytes)", title, want)
	}
}

// -- shorten's budget-too-small-for-the-ellipsis branch --------

// TestShortenDropsTitleTooSmallForTheEllipsis exercises shorten's early
// "budget can't even hold the ellipsis" return directly. shorten is
// unexported, but this file is package naming (no framework obstacle), and
// RenderPaneTitle's own TestATitleThatCannotFitIsDroppedRatherThanMangled
// only pins that the bead id and PR segment survive a too-small maxLength —
// it never asserts the task text itself is gone, so a mutant that clamps
// instead of dropping can slip through it. This test calls shorten with
// budget=1: greater than 0 (so the "budget <= 0" guard above it does not
// fire) but not greater than len(Ellipsis)=1, landing exactly in the
// branch under test. A budget of 1 with text longer than 1 code point also
// fails the "already fits" check, so the branch under test really is the
// one that decides the outcome.
func TestShortenDropsTitleTooSmallForTheEllipsis(t *testing.T) {
	got := shorten("hello world", 1)
	if got != "" {
		t.Errorf("shorten(%q, 1) = %q, want \"\" (budget too small to hold even the ellipsis, so the title is dropped)", "hello world", got)
	}
}

// TestShortenTrimsTheKeptRunOfUnicodeWhitespaceBeforeTheEllipsis is the
// mutant killer for shorten's strings.TrimRightFunc(..., unicode.IsSpace)
// call: replacing it with strings.TrimRight(kept, " \t\n") or deleting the
// trim survives every other test, because no other case truncates right after
// a code point that unicode.IsSpace treats as whitespace but ASCII trimming
// does not. U+00A0 (NBSP) is such a code point. budget=5 keeps the first 4
// code points, "abc\u00a0", so the trim has something real to remove. The
// U+001C row pins that a C0 separator is NOT whitespace and stays in the
// kept run.
func TestShortenTrimsTheKeptRunOfUnicodeWhitespaceBeforeTheEllipsis(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "no_break_space_is_trimmed", in: "abc\u00a0def", want: "abc\u2026"},
		{name: "c0_separator_is_kept", in: "abc\x1cdef", want: "abc\x1c\u2026"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shorten(tc.in, 5)
			if got != tc.want {
				t.Errorf("shorten(%q, 5) = %q, want %q", tc.in, got, tc.want)
			}
			kept := strings.TrimSuffix(got, Ellipsis)
			if r, _ := utf8.DecodeLastRuneInString(kept); kept != "" && unicode.IsSpace(r) {
				t.Errorf("shorten(%q, 5) = %q keeps a trailing whitespace rune before the ellipsis", tc.in, got)
			}
		})
	}
}

// TestShortenCopiesInvalidUTF8ThroughByteForByteOnTheTruncationPath is the
// mutant killer for shorten's kept prefix being a byte-offset SLICE rather
// than string([]rune(text)[:n]). The []rune round trip rewrites every
// invalid UTF-8 byte as U+FFFD, which is the laundering TRAP 3 forbids.
// This test plants the invalid byte at offset 0; its sibling
// TestShortenCopiesInvalidUTF8ThroughFromAMidStringOffset plants one
// mid-string. Those two are the direct shorten cases for this property —
// they call shorten itself, so they pin the truncation path rather than a
// rendering built on top of it. Other tests here exercise the same property
// through RenderPaneTitle; this comment does not try to enumerate them,
// because such a list is wrong the moment anyone adds one.
//
// text is 0xff followed by 18 'x' = 19 code points (DecodeRuneInString and
// []rune both count an invalid byte as one), so budget=5 truncates:
// ellipsisLen=1, keep=4, the first four code points are 0xff,'x','x','x',
// the right-trim is a no-op on 'x', then the ellipsis. The laundering mutant returns
// the same string with 0xff replaced by the three bytes ef bf bd.
//
// Asserted as []byte, not %q: %q renders both spellings similarly enough
// that a failure would be unreadable.
func TestShortenCopiesInvalidUTF8ThroughByteForByteOnTheTruncationPath(t *testing.T) {
	text := "\xffxxxxxxxxxxxxxxxxxx"
	want := []byte{0xff, 'x', 'x', 'x', 0xe2, 0x80, 0xa6}
	got := shorten(text, 5)
	if string(want) != got {
		t.Errorf("shorten(%v, 5) = %v, want %v (invalid UTF-8 in the kept prefix must be copied through, never laundered to U+FFFD)", []byte(text), []byte(got), want)
	}
}

// -- StripLeadingMarker's hand-written scanner --------------

func TestStripLeadingMarkerGoWhitespaceHandling(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "no_leading_bracket_returned_completely_unchanged",
			in:   "   hello world",
			want: "   hello world", // no bracketed group at the start: the "+" group
			// never matches once, so nothing is replaced at all — not
			// even the leading whitespace.
		},
		{
			name: "strips_a_run_of_several_markers",
			in:   "[A][B] task",
			want: "task",
		},
		{
			name: "keeps_text_after_a_c0_separator_between_markers",
			// U+001C (FILE SEPARATOR) between two markers is not whitespace to
			// unicode.IsSpace either, so the scan stops after [A] and leaves
			// "\x1c[B] task" behind. Written as an escaped literal, never
			// pasted raw.
			in:   "[A]\x1c[B] task",
			want: "\x1c[B] task", // U+001C is not whitespace: the scan stops after [A]
		},
		{
			name: "strips_a_no_break_space_between_markers",
			in:   "[A]\u00a0[B] task",
			want: "task",
		},
		{
			name: "c0_separator_before_the_first_marker_is_not_whitespace",
			in:   "\x1c[A] task",
			want: "\x1c[A] task",
		},
		{
			name: "no_break_space_before_the_first_marker",
			in:   "\u00a0[A] task",
			want: "task",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLeadingMarker(tc.in)
			if got != tc.want {
				t.Errorf("StripLeadingMarker(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// -- BeadIDFromTitle's error path and first-match rule -----

func TestBeadIDFromTitleRejectsAnUncompilablePattern(t *testing.T) {
	_, err := BeadIDFromTitle("some title", "[unterminated(")
	if err == nil {
		t.Fatal("expected an error for an uncompilable pattern, got nil")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("error %v does not match errs.ErrScheduler", err)
	}
}

func TestBeadIDFromTitleReturnsTheFirstIDShapedToken(t *testing.T) {
	title := "tevel-a1 mentions tevel-b2 in its task text"
	id, err := BeadIDFromTitle(title, `tevel-[a-z0-9]+`)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned an error: %v", err)
	}
	if id != "tevel-a1" {
		t.Errorf("id = %q, want %q (the FIRST id-shaped token)", id, "tevel-a1")
	}
}

// TestBeadIDFromTitleStripsALowercaseLeadingMarkerBeforeMatching is the
// mutant killer for BeadIDFromTitle's `stripped := StripLeadingMarker(title)`
// call: DefaultMarkers is entirely UPPERCASE-with-a-space
// ("[NEEDS INPUT]", "[BLOCKED]", ...), so none of it can ever be mistaken for
// a lowercase `[a-z]+-[a-z0-9]+`-shaped bead id, and the rest of this file
// never exercises a marker that could be. A caller is free to configure a
// lowercase marker (this scheduler's own blocked marker started life as
// "[pane-blocked]" before the uppercase convention was adopted), so use one
// here: with the marker left in, "[pane-blocked] tevel-a1 · Add rate
// limiting" would let the regex match "pane-blocked" INSIDE the brackets
// before it ever reaches the real bead id — silently reattaching an adopted
// pane to the wrong bead, or to one that doesn't exist. Replacing the
// StripLeadingMarker call with a no-op leaves every other test in this file
// green.
func TestBeadIDFromTitleStripsALowercaseLeadingMarkerBeforeMatching(t *testing.T) {
	markers := Markers{
		Exhausted:  "[EXHAUSTED]",
		Blocked:    "[pane-blocked]",
		NeedsInput: "[NEEDS INPUT]",
		Stalled:    "[STALLED]",
	}
	run := newRun(func(r *model.RunState) { r.Blocked = true })
	title := RenderPaneTitle(run, markers, 72)

	id, err := BeadIDFromTitle(title, `[a-z]+-[a-z0-9]+`)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned an error: %v", err)
	}
	if id != "tevel-a1" {
		t.Errorf("id = %q, want %q (a lowercase leading marker must be stripped before matching, never mistaken for the bead id)", id, "tevel-a1")
	}
}

// -- F5 cluster — strings/unicode call sites with no dedicated coverage --

// TestActiveOmitsAnEmptyMarkerEvenWhenItsFlagIsOn is the mutant killer for
// Active's `w.marker != "" && w.on` filter: dropping the
// `w.marker != ""` half survives every existing test because DefaultMarkers
// never leaves a marker empty. A caller configuring only SOME of the four
// markers (leaving the rest "" to mean "never stamp this fact") must not get
// a bare "" appended to the active slice — that would show up as a stray
// separator when RenderPaneTitle/DecorateTab joins the result.
func TestActiveOmitsAnEmptyMarkerEvenWhenItsFlagIsOn(t *testing.T) {
	m := Markers{Exhausted: "[EXHAUSTED]", Blocked: "", NeedsInput: "[NEEDS INPUT]", Stalled: ""}
	got := m.Active(ActiveFlags{Exhausted: true, Blocked: true, Stalled: true})
	want := []string{"[EXHAUSTED]"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("Active(ActiveFlags{Exhausted: true, Blocked: true, Stalled: true}) = %#v, want %#v (an empty marker must be omitted even when its flag is on)", got, want)
	}
}

// TestRenderPaneTitleTrimsUnicodeWhitespaceInRunTitle is the mutant killer
// for RenderPaneTitle's strings.TrimSpace(run.Title) call: dropping it survives
// every existing test because no run's Title carries
// leading or trailing whitespace of any kind. maxLength is large enough here
// that the stripped title fits with room to spare, so shorten returns it
// unchanged — the only thing standing between the raw Title and the rendered
// title is that Strip call.
func TestRenderPaneTitleTrimsUnicodeWhitespaceInRunTitle(t *testing.T) {
	run := newRun(func(r *model.RunState) { r.Title = "\u00a0Add rate limiting\u00a0" })
	title := RenderPaneTitle(run, DefaultMarkers, 100)
	want := "tevel-a1 \u00b7 Add rate limiting"
	if title != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q (run.Title must be trimmed before it is rendered)", title, want)
	}
}

// TestRenderPaneTitleFallsBackToRunIDWhenBeadIDIsEmpty is the mutant killer
// for RenderPaneTitle's `if beadOrRun == "" { beadOrRun = run.RunID }`
// fallback: every other test's run carries the SAME
// value for both RunID and BeadID (newRun's default sets both to
// "tevel-a1"), so dropping the fallback and always using BeadID directly is
// indistinguishable from the shipped behavior everywhere else. A run that
// has not yet been matched to a bead has an empty BeadID and only a RunID —
// exactly the case the fallback exists for.
//
// The assertion is EQUALITY, not HasPrefix — tevel-m9zu6.24's G4. A prefix
// check passes for any title that merely STARTS with the RunID, so a mutant
// suffixing the fallback (`beadOrRun = term.ScrubName(run.RunID) + "x"`) satisfied
// THIS test, which is what G4 recorded.
//
// BE PRECISE ABOUT WHAT THE TIGHTENING BUYS, because it is less than it looks:
// that mutant was never actually live. MEASURED against the pre-change tree,
// it is already RED — killed by the sibling
// TestRenderPaneTitleFallsBackToRunIDWhenBeadIDScrubsToNothing, which asserts
// on the whole title and which reaches the very same `beadOrRun =
// term.ScrubName(run.RunID)` line, since both an empty bead id and one that scrubs
// to nothing take the same branch. So this is NOT a closed suite-level
// mutant; it is a test made to hold its own claim instead of leaning on a
// neighbour's. That is still worth doing — the two tests exist to pin two
// DIFFERENT reasons for reaching that line, and a test whose assertion cannot
// tell them apart stops being the guard its name promises the moment the
// sibling is edited or deleted — but do not read a coverage win into it.
func TestRenderPaneTitleFallsBackToRunIDWhenBeadIDIsEmpty(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.RunID = "tevel-fallback-9"
		r.BeadID = ""
	})
	got := RenderPaneTitle(run, DefaultMarkers, 72)
	want := "tevel-fallback-9 \u00b7 Add rate limiting"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q (an empty BeadID falls back to the RunID)", got, want)
	}
}

// TestPRSegmentIsEmptyForAZeroNumberedPullRequest is the mutant killer for
// PRSegment's `pr.Number == 0` guard: every other test either
// leaves run.PR nil, or sets a non-zero Number, so dropping this half of the
// guard (leaving only `pr == nil`) is indistinguishable elsewhere. A non-nil
// *PullRequest whose Number is still its zero value is what a run looks like
// before its PR is known — PRSegment must treat that the same as "no PR",
// not fall through to the switch and print "PR#0".
func TestPRSegmentIsEmptyForAZeroNumberedPullRequest(t *testing.T) {
	run := newRun(func(r *model.RunState) { r.PR = &model.PullRequest{} })
	got := PRSegment(run)
	if got != "" {
		t.Errorf("PRSegment(...) = %q, want \"\" (a non-nil PullRequest with Number == 0 must not be rendered)", got)
	}
}

// -- Known's empty filter and its documented display order -----

// TestKnownOmitsEmptyMarkersAndKeepsDisplayOrder covers both of Known's
// unpinned properties.
//
// The empty filter: dropping `if marker != ""` leaves the whole suite green
// today, because DefaultMarkers and testMarkers never leave a field blank. It
// is not a cosmetic filter — an "" in the returned slice reaches StripMarkers,
// where strings.HasSuffix(x, "") is always true and the fixpoint loop never
// terminates (see
// TestStripMarkersDropsAnEmptyMarkerInsteadOfLoopingForever). A caller blanking
// a field to mean "never stamp this fact" is the supported way to configure a
// subset, exactly as Active already allows.
//
// The order: Known's doc comment promises "in display order", and reversing the
// slice literal survived every test — its only consumer, StripMarkers, is
// order-insensitive, so the guarantee was documentary rather than behavioral.
// Four DISTINCT values are used here so the assertion actually discriminates
// order, and the guarantee is now held by a test rather than by a comment.
func TestKnownOmitsEmptyMarkersAndKeepsDisplayOrder(t *testing.T) {
	t.Run("keeps_display_order_exhausted_blocked_needs_input_stalled", func(t *testing.T) {
		m := Markers{Exhausted: "[E]", Blocked: "[B]", NeedsInput: "[N]", Stalled: "[S]"}
		want := []string{"[E]", "[B]", "[N]", "[S]"}
		got := m.Known()
		if len(got) != len(want) {
			t.Fatalf("Known() = %#v, want %#v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Known() = %#v, want %#v (display order is exhausted, blocked, needs-input, stalled)", got, want)
			}
		}
	})

	t.Run("omits_a_blank_field_rather_than_returning_an_empty_marker", func(t *testing.T) {
		m := Markers{Exhausted: "[E]", Blocked: "", NeedsInput: "[N]", Stalled: ""}
		want := []string{"[E]", "[N]"}
		got := m.Known()
		if len(got) != len(want) {
			t.Fatalf("Known() = %#v, want %#v (a blank field must not appear as an empty marker)", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Known() = %#v, want %#v", got, want)
			}
		}
	})
}

// TestStripMarkersDropsAnEmptyMarkerInsteadOfLoopingForever is the mutant
// killer for StripMarkers's own `if marker != ""` filter. It is
// the same guard as Known's, but a SEPARATE one — StripMarkers takes a
// []string, so a caller can hand it an empty marker without going through
// Markers at all, and no existing test ever does.
//
// Losing this guard does not produce a wrong answer, it produces a HANG:
// strings.HasSuffix(anything, "") is true, so the peel is a no-op that still
// sets changed = true and the fixpoint loop never terminates. In production
// that wedges the scheduler's tick inside title rendering, which is why this is
// worth a guard rather than a note.
//
// STRUCTURED SO A LOST GUARD FAILS RATHER THAN WEDGING CI: the call runs on its
// own goroutine and the test selects against a deadline, so a regression is
// reported as a normal test failure in about a second instead of sitting until
// `go test`'s global -timeout fires and takes every other package's result down
// with it. The goroutine is deliberately not "cleaned up" — a wedged
// StripMarkers cannot be interrupted from outside, and leaking it for the
// remainder of an already-failing run is the right trade against not reporting
// the failure at all.
func TestStripMarkersDropsAnEmptyMarkerInsteadOfLoopingForever(t *testing.T) {
	done := make(chan string, 1)
	go func() {
		done <- StripMarkers("Agentic "+testBlockedMarker, []string{"", testBlockedMarker})
	}()

	select {
	case got := <-done:
		if got != "Agentic" {
			t.Errorf("StripMarkers = %q, want %q", got, "Agentic")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StripMarkers did not return within 5s: an empty marker must be dropped, or strings.HasSuffix(x, \"\") makes the fixpoint loop run forever")
	}
}

// -- shorten's fits-check, in code points and at its boundary --

// TestShortenMeasuresTheFitsCheckInCodePointsNotBytes is the mutant killer for
// shorten's `utf8.RuneCountInString(text) <= budget`. Replacing
// that with len(text) leaves the entire suite green while counting bytes
// where code points are meant: the neighbouring
// budget-arithmetic call sites are pinned by
// TestRenderPaneTitleBudgetIsCodePointsNotBytes, but this is a different site
// and no existing case reaches it with multibyte text that fits.
//
// The failure is not subtle. Under the byte mutant "éé" at budget 3 measures
// 4 bytes, misses the fits-check, and gets truncated to "éé…" — LONGER than the
// input it was meant to shrink. "日本語" at budget 5 is worse: 9 bytes, so it
// falls through to runes[:budget-1] = runes[:4] on a 3-rune string, which
// panics rather than merely disagreeing. Reachability is high — run.Title is a
// bead title interpolated verbatim out of the tracker, so a multibyte title is
// ordinary input.
func TestShortenMeasuresTheFitsCheckInCodePointsNotBytes(t *testing.T) {
	cases := []struct {
		name   string
		text   string
		budget int
		want   string
	}{
		// 2 code points, 4 bytes: fits a budget of 3 by code points, not by bytes.
		{name: "two_byte_runes_fit_by_code_point_count", text: "éé", budget: 3, want: "éé"},
		// 3 code points, 9 bytes: fits a budget of 5 by code points, not by bytes.
		{name: "three_byte_runes_fit_by_code_point_count", text: "日本語", budget: 5, want: "日本語"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shorten(tc.text, tc.budget)
			if got != tc.want {
				t.Errorf("shorten(%q, %d) = %q, want %q (the fits-check counts code points, never bytes)", tc.text, tc.budget, got, tc.want)
			}
		})
	}
}

// TestShortenKeepsTextThatLandsExactlyOnItsBudget pins the `<=` in that same
// comparison. Mutating it to `<` survives everything else in this file because
// no test lands a title on exactly its budget — every case either fits with
// room to spare or overflows by several code points. At the boundary the two
// disagree: "abcd" at budget 4 is returned whole, whereas the `<` mutant truncates it to "abc…",
// spending an ellipsis to save nothing. The budget+1 row is here so the pair
// brackets the boundary from both sides rather than asserting one point on it.
func TestShortenKeepsTextThatLandsExactlyOnItsBudget(t *testing.T) {
	if got := shorten("abcd", 4); got != "abcd" {
		t.Errorf("shorten(%q, 4) = %q, want %q (text landing exactly on its budget fits, and must not be truncated)", "abcd", got, "abcd")
	}
	if got := shorten("abcde", 4); got != "abc\u2026" {
		t.Errorf("shorten(%q, 4) = %q, want %q (one code point over the budget is the first case that truncates)", "abcde", got, "abc\u2026")
	}
}

// -- StripLeadingMarker's leading run of whitespace ----------

// TestStripLeadingMarkerSkipsWhitespaceBeforeTheFirstMarker pins
// StripLeadingMarker's opening `i := skipSpace(title, 0)`.
// Replacing it with `i := 0` survives every existing case,
// because the only test with leading whitespace
// ("   hello world") has no bracketed group at all and asserts the string is
// returned unchanged — which the mutant also does, for the wrong reason.
//
// The pattern is `^\s*(?:\[[^\]]*\]\s*)+`: the leading `\s*` means
// whitespace BEFORE the first marker is part of the match and goes away with
// it. Under the mutant the scanner sees a space where it wants '[', matches
// zero markers, and returns the title untouched — marker included. That title
// then reaches BeadIDFromTitle with its brackets intact, which is precisely the
// misattribution TestBeadIDFromTitleStripsALowercaseLeadingMarkerBeforeMatching
// exists to prevent, reachable again through a single leading space.
//
// The NBSP row (U+00A0) is on purpose: it is whitespace to unicode.IsSpace but
// not to Go's regexp `\s`, so it also pins that this opening skip goes
// through unicode.IsSpace; the U+001C row pins that a C0 separator is not
// whitespace. That is TRAP 2's requirement at the one call site the
// between-markers cases do not reach.
//
// The three MULTI-BYTE rows close tevel-m9zu6.24's G3, and pin a different
// property of the same line: that skipSpace advances by
// utf8.DecodeRuneInString's `size` and tests the decoded RUNE, rather than
// walking one byte at a time. Every single-byte row above survives a
// byte-scanning rewrite, so nothing held the rune scan. Under that mutant the
// scanner meets a lead byte (0xC2 for U+00A0, 0xE2 for U+2000, 0xE3 for
// U+3000) which is not whitespace as a bare byte, breaks out at index 0, finds
// no '[' where it wants one, and returns the title with its marker still
// attached — the same misattribution the plain-space row exists to prevent,
// reachable again through any non-ASCII space a copy-pasted tab name carries.
// Shipped behaviour is correct at all of them; this is what would catch it
// ceasing to be.
func TestStripLeadingMarkerSkipsWhitespaceBeforeTheFirstMarker(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain_spaces_before_the_first_marker", in: "  [A] task", want: "task"},
		{name: "c0_separator_before_the_first_marker_is_kept", in: "\x1c[A] task", want: "\x1c[A] task"},
		{name: "no_break_space_before_the_first_marker", in: "\u00a0[A] task", want: "task"},
		{name: "en_quad_before_the_first_marker", in: "\u2000[A] task", want: "task"},
		{name: "ideographic_space_before_the_first_marker", in: "\u3000[A] task", want: "task"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLeadingMarker(tc.in)
			if got != tc.want {
				t.Errorf("StripLeadingMarker(%q) = %q, want %q (leading whitespace is part of the match and goes away with the marker)", tc.in, got, tc.want)
			}
		})
	}
}

// -- StripLeadingMarker's unmatched-bracket scan exit ---------

// TestStripLeadingMarkerLeavesAnUnclosedBracketAlone pins StripLeadingMarker's
// `if closeRel == -1 { break }`, the scan's exit on a leading
// '[' that never closes. Deleting that guard outright leaves every other test
// in this file green: no case anywhere reaches the scanner with an unmatched
// bracket, so the not-found sentinel from strings.IndexByte is never produced.
//
// The mutant does not merely mis-scan, it EATS the bracket. With closeRel at
// -1 the advance `i = i + size + closeRel + 1` collapses to `i + size`, one
// past the '[' itself, and the iteration still counts (n++) with end moved
// there — so "[unclosed text" comes back as "unclosed text". The pattern
// `\[[^\]]*\]` cannot match without a closing ']', so the group matches zero
// times and nothing is replaced.
//
// This is a different mutant class from the constants, struct defaults,
// boundary comparisons and filter guards the rest of this file pins: it is a
// LOOP-EXIT GUARD ON A NOT-FOUND SENTINEL, and it survives precisely because
// the sentinel needs a malformed input to exist at all. A title is not a
// controlled string — bead titles are interpolated verbatim from the tracker —
// so a bare '[' is ordinary input, and silently eating it hands a corrupted
// string to BeadIDFromTitle, which parses the pane's identity out of it.
//
// The three rows cover the three positions the sentinel can arise in: the
// bracket first, the bracket after a whitespace run the scanner already
// skipped (which must ALSO leave that whitespace in place, since a zero-match
// substitution replaces nothing at all), and the bracket after a marker that
// did match — where the mutant would otherwise resume its scan mid-string.
func TestStripLeadingMarkerLeavesAnUnclosedBracketAlone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "bare_unclosed_bracket_is_returned_unchanged",
			in:   "[unclosed text",
			want: "[unclosed text",
		},
		{
			name: "unclosed_bracket_keeps_even_the_whitespace_before_it",
			in:   "  [unclosed text",
			want: "  [unclosed text",
		},
		{
			name: "unclosed_bracket_after_a_real_marker_stops_the_scan_there",
			in:   "[A] [unclosed text",
			want: "[unclosed text",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLeadingMarker(tc.in)
			if got != tc.want {
				t.Errorf("StripLeadingMarker(%q) = %q, want %q (a '[' with no matching ']' is not a marker, and the group matches zero times)", tc.in, got, tc.want)
			}
		})
	}
}

// -- RenderPaneTitle's dropped-task filter --------------------

// TestADroppedTaskLeavesNoDanglingSeparator pins RenderPaneTitle's
// `if task != "" { parts = append(parts, task) }`. Appending
// unconditionally leaves the whole suite green, because every render assertion
// that could see the difference checks HasPrefix/Contains rather than the whole
// string — including TestATitleThatCannotFitIsDroppedRatherThanMangled, which
// names this exact behaviour but only asserts the bead id and the PR segment
// are present, both of which the mutant also satisfies.
//
// The mutant renders "tevel-a1 ·  · PR#531 ⇦ ready": an empty segment between
// two separators. That is precisely the mangling shorten's contract promises
// against — it returns "" so the task is DROPPED, and dropping it means the
// separator goes with it. The task part is only appended when non-empty, so
// the mutant is a behaviour change, not a cosmetic difference.
//
// Same mutant class as StripLeadingMarker's unmatched-bracket exit: a guard on
// an empty/not-found sentinel that only a specific input produces. Both rows
// assert the FULL rendered string, since a substring assertion is what let this
// one survive in the first place. maxLength 29 is the largest budget at which
// the task is genuinely dropped rather than shortened to "A…" — measured, not
// assumed: at 30 the same run renders "tevel-a1 · A… · PR#531 ⇦ ready".
//
// The middle dot and the PR glyph are written as \u escapes built into the want
// literal rather than assembled from Separator and PRWaitingGlyph — assembling
// the expectation from the constants under test is this file's documented
// anti-pattern (see TestTitleCarriesBeadAndTask).
func TestADroppedTaskLeavesNoDanglingSeparator(t *testing.T) {
	t.Run("dropped_because_the_budget_cannot_hold_it", func(t *testing.T) {
		pr := model.NewPullRequest(531)
		pr.CI = model.CiSuccess
		run := newRun(func(r *model.RunState) {
			r.Title = strings.Repeat("A", 200)
			r.PR = &pr
		})
		want := "tevel-a1 \u00b7 PR#531 \u21e6 ready"
		got := RenderPaneTitle(run, testMarkers, 29)
		if got != want {
			t.Errorf("RenderPaneTitle(...) = %q, want %q (a dropped task takes its separator with it)", got, want)
		}
	})

	t.Run("empty_because_the_run_has_no_title_yet", func(t *testing.T) {
		run := newRun(func(r *model.RunState) { r.Title = "" })
		want := "tevel-a1"
		got := RenderPaneTitle(run, testMarkers, 72)
		if got != want {
			t.Errorf("RenderPaneTitle(...) = %q, want %q (a run with no title renders the bead id alone, with no trailing separator)", got, want)
		}
	})
}

// -- the RENDER-SIDE scrub (M3, tevel-m9zu6.27) -----------------
//
// These prove the naming-scrub work: acceptance criteria 2, 3, 4 and 5 on
// tevel-mol-8q87x, and acceptance_tests 1-8 of the naming-scrub work package
// on tevel-mol-nmjux. The rows that value term.ScrubName and
// term.ScrubTerminalText as bare functions moved to internal/term with them
// (tevel-m9zu6.52); what stays here is what the RENDERERS and PARSERS owe
// that scrub.

// TestRenderPaneTitleScrubsESCFromTheTaskSegment is acceptance_test 1 and
// tevel-mol-8q87x criterion 3, BY NAME: strings.Fields (the collapse
// WriteChars relies on downstream) never treated ESC (U+001B) as
// whitespace, so a regression test covering only newline or tab would stay
// green with this exact hole still open. This is the one row in the whole
// package that must fail loudly if RenderPaneTitle's scrub is ever dropped
// or narrowed to exclude ESC.
func TestRenderPaneTitleScrubsESCFromTheTaskSegment(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.Title = "before\x1bafter"
	})
	got := RenderPaneTitle(run, DefaultMarkers, 72)
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("RenderPaneTitle(...) = %q, contains ESC (U+001B)", got)
	}
	want := "tevel-a1 \u00b7 beforeafter"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q", got, want)
	}
}

// TestRenderPaneTitleScrubsBeforeStrippingSoNoLeadingSpaceSurvives is
// acceptance_test 5 and tevel-mol-8q87x criterion 5's ORDER half. Scrub
// before the trim is FORCED, not preferred: whitespace scanning stops at
// the first non-whitespace code point, and U+0001 is not whitespace, so
// strip-then-scrub would stop there and leave the space between U+0001 and
// "hello" in the result. This is exactly the case the package doc comment's
// "Tracker text is scrubbed at both ends" section states as an invariant
// rather than derives — this row is the derivation backing it.
func TestRenderPaneTitleScrubsBeforeStrippingSoNoLeadingSpaceSurvives(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.Title = " \x01 hello "
	})
	got := RenderPaneTitle(run, DefaultMarkers, 72)
	want := "tevel-a1 \u00b7 hello"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q (scrub-then-strip must remove the space that strip-then-scrub would strand)", got, want)
	}
}

// TestRenderPaneTitleScrubsBeforeSpendingTheBudgetOnInvisibleCharacters is
// acceptance_test 6 and tevel-mol-8q87x criterion 5's BUDGET half.
//
// run.Title is 10 ESC + "hello" = 15 code points. beadOrRun is the default
// "tevel-a1" (8 code points, no control characters, so term.ScrubName is a
// no-op on it); with no PR and no active markers, fixed = 0 + 8 = 8 and
// budget = maxLength(20) - fixed(8) - len(Separator)(3) = 9.
//
// Scrub-first (shipped): term.ScrubName(run.Title) = "hello" (5 code points),
// which fits budget 9 whole, so shorten returns it unchanged.
//
// Shorten-then-scrub (the rejected order) would instead run
// shorten(strings.TrimSpace(run.Title), 9) first: Strip leaves the 10 leading ESC
// in place (ESC is not whitespace), the text (15 code points)
// exceeds the budget, so shorten keeps runes[:9-1] — the first 8 code
// points, all ESC — the right-trim removes nothing (ESC is not
// whitespace either) and appends the ellipsis. Scrubbing THAT result afterward
// would delete the 8 ESC and leave only the ellipsis: ONE visible
// character, spent entirely on input nobody sees. Scrub-first renders five
// times as much of what the operator can actually read.
func TestRenderPaneTitleScrubsBeforeSpendingTheBudgetOnInvisibleCharacters(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.Title = strings.Repeat("\x1b", 10) + "hello"
	})
	got := RenderPaneTitle(run, DefaultMarkers, 20)
	want := "tevel-a1 \u00b7 hello"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q (the budget must be spent on code points the terminal will show, not on characters the scrub was going to delete anyway)", got, want)
	}
}

// TestBeadIDFromTitleRoundTripsAScrubbedBeadID is acceptance_test 7. The
// pattern is config.DefaultSelection().BeadIDPattern
// (internal/config/types.go) hardcoded here rather than
// imported, matching this file's existing style of hardcoding a bead id
// pattern per row (see TestBeadIDFromTitleReturnsTheFirstIDShapedToken and
// friends above) rather than reaching into another package for one.
//
// The "what would the pre-change answer have been" half is not asserted
// from memory — it is computed by running the SAME pattern against the
// SAME title rendered without the scrub, right here, so a future edit that
// invalidates the comparison fails this test instead of leaving a stale
// comment. It is "vel-1", not "te": [A-Za-z0-9_]* cannot cross the ESC
// between "te" and "vel-1" to reach a following '-', so the match starting
// at "t" (and the one starting at "e") each fail outright, and the first
// position where the whole pattern succeeds is "v".
func TestBeadIDFromTitleRoundTripsAScrubbedBeadID(t *testing.T) {
	const defaultBeadIDPattern = `[A-Za-z][A-Za-z0-9_]*-[A-Za-z0-9]+(?:\.[A-Za-z0-9]+)*`

	run := newRun(func(r *model.RunState) {
		r.BeadID = "te\x1bvel-1"
		r.RunID = "te\x1bvel-1"
	})
	rendered := RenderPaneTitle(run, DefaultMarkers, 72)
	got, err := BeadIDFromTitle(rendered, defaultBeadIDPattern)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned an error: %v", err)
	}
	want := "tevel-1"
	if got != want {
		t.Errorf("BeadIDFromTitle(%q, ...) = %q, want %q", rendered, got, want)
	}

	unscrubbedRendered := "te\x1bvel-1" + Separator + "Add rate limiting"
	preChange := regexp.MustCompile(defaultBeadIDPattern).FindString(unscrubbedRendered)
	wantPreChange := "vel-1"
	if preChange != wantPreChange {
		t.Fatalf("pre-change comparison drifted: regexp.FindString(%q) = %q, want %q — fix the comment above, not this guard", unscrubbedRendered, preChange, wantPreChange)
	}
	if got == preChange {
		t.Fatalf("the scrubbed and pre-change answers must differ (got %q for both), or this row proves nothing about the round-trip improving", got)
	}

	// Criterion A5, held here rather than in a row of its own: term.ScrubName now
	// LOOPS, and a loop that substituted anything for a deleted control —
	// rather than deleting it — would break exactly this round trip on the
	// second pass as readily as on the first.
	//
	// The input is the FUSING spelling, te + c2 1b 80 + vel-1, NOT te+ESC+vel-1.
	// That distinction is the whole value of the row: te+ESC+vel-1 has exactly
	// one changing pass, so it never reaches a second pass and the assertion
	// passes against a single-pass body — it would be asserting the sentence
	// above without exercising it. This spelling needs two changing passes
	// (pass 1 deletes the ESC and fuses c2 80; pass 2 deletes that C1), so a
	// substitution on EITHER pass strands a character between "te" and "vel-1"
	// and the bead id no longer parses whole.
	const fusingBeadID = "te\xc2\x1b\x80vel-1"
	if bare := term.ScrubName(fusingBeadID); bare != want {
		t.Errorf("term.ScrubName(%x) = %x, want %q — deletion, never substitution, on EVERY pass of the loop is what this round trip needs", fusingBeadID, bare, want)
	}
}

// TestRenderPaneTitleFallsBackToRunIDWhenBeadIDScrubsToNothing is
// acceptance_test 8 — distinct from
// TestRenderPaneTitleFallsBackToRunIDWhenBeadIDIsEmpty above, which covers
// an empty BeadID; this covers a NON-empty BeadID that scrubs to empty. A
// bead id that is entirely control characters is not a bead id, so it takes
// the same RunID fallback naming.go's comment now documents for both cases.
func TestRenderPaneTitleFallsBackToRunIDWhenBeadIDScrubsToNothing(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.BeadID = "\x1b\x1b\x1b"
		r.RunID = "tevel-fallback"
	})
	got := RenderPaneTitle(run, DefaultMarkers, 72)
	want := "tevel-fallback \u00b7 Add rate limiting"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q (a bead id that scrubs to nothing must fall back to RunID, same as an empty one)", got, want)
	}
}

// TestRenderPaneTitleIsAFixedPointOfScrubName and
// TestTabNamesAreAFixedPointOfScrubName are the pane and tab halves of the
// invariant naming.go's package doc states in its "Rendered names are a FIXED
// POINT of the boundary scrub" section. That section names no row: it says
// this file holds the invariant, because an enumeration there went stale the
// first time a row was added and would again. They replace an earlier row
// (TestRenderPaneTitleDeliberatelyLeavesTheMarkerPrefixUnscrubbed) that
// pinned the OPPOSITE behaviour — that the marker prefix reached argv
// unscrubbed, on the grounds that markers are configured rather than
// tracker-derived and the zellij boundary scrub covers them.
//
// That reasoning was about PROVENANCE, and it answered the wrong question.
// The renderer's output is not only sent, it is COMPARED: the retitle phase
// renames a pane when the name it wants differs from the name the session
// shows, and the session only ever shows the boundary-scrubbed string. A
// renderer that emits anything the boundary rewrites can never equal what
// the session shows, so the comparison stays true and the pane is renamed
// on every tick, forever. Leaving the prefix raw was therefore not a
// defensible scope boundary; it was a convergence bug waiting for
// tevel-m9zu6.4/.6 to wire the callers.
//
// What survives from the old row is its guard duty, in both directions: a
// future edit that stops scrubbing a segment here fails these rows, and one
// that stops scrubbing at the zellij end fails that package's own suite.
//
// The ESC is planted in EVERY free-text segment at once — marker, bead id
// and title — so a scrub that regressed on any single one fails here. The
// PR segment is excluded on purpose and needs no row: PRSegment composes
// only %d, this package's own literals and PRWaitingGlyph, so it carries no
// free text a control character could occupy and is already a fixed point
// without a scrub.
func TestRenderPaneTitleIsAFixedPointOfScrubName(t *testing.T) {
	markers := Markers{Exhausted: "[EXHAUS\x1bTED]", Blocked: "[B]", NeedsInput: "[N]", Stalled: "[S]"}
	run := newRun(func(r *model.RunState) {
		r.Exhausted = true
		r.BeadID = "tevel\x1b-a1"
		r.Title = "Add rate\x1b limiting"
	})
	got := RenderPaneTitle(run, markers, 72)
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("RenderPaneTitle(...) = %q, want no ESC (U+001B) in any segment", got)
	}
	if scrubbed := term.ScrubName(got); scrubbed != got {
		t.Fatalf("term.ScrubName(RenderPaneTitle(...)) = %q, want it UNCHANGED at %q — a rendered title the boundary rewrites never equals what the session shows, so the retitle phase would rename the pane on every tick forever", scrubbed, got)
	}
	want := "[EXHAUSTED] tevel-a1 \u00b7 Add rate limiting"
	if got != want {
		t.Errorf("RenderPaneTitle(...) = %q, want %q", got, want)
	}
}

// TestTabNamesAreAFixedPointOfScrubName is the tab-name half. It goes
// through TabNamesFor rather than DecorateTab directly, so it covers the
// composition too: the home name, and the slaves name built by appending
// the suffix to the same stripped base.
func TestTabNamesAreAFixedPointOfScrubName(t *testing.T) {
	markers := Markers{Exhausted: "[E]", Blocked: "[BLOC\x1bKED]", NeedsInput: "[N]", Stalled: "[S]"}
	got := TabNamesFor("Agen\x1btic", "-slaves", []string{markers.Blocked}, markers)

	for _, row := range []struct {
		label string
		name  string
		want  string
	}{
		{"Home", got.Home, "Agentic [BLOCKED]"},
		{"Slaves", got.Slaves, "Agentic-slaves [BLOCKED]"},
	} {
		if strings.ContainsRune(row.name, '\x1b') {
			t.Errorf("TabNamesFor(...).%s = %q, want no ESC (U+001B)", row.label, row.name)
		}
		if scrubbed := term.ScrubName(row.name); scrubbed != row.name {
			t.Errorf("term.ScrubName(TabNamesFor(...).%s) = %q, want it UNCHANGED at %q — the retitle phase would rename the tab on every tick forever", row.label, scrubbed, row.name)
		}
		if row.name != row.want {
			t.Errorf("TabNamesFor(...).%s = %q, want %q", row.label, row.name, row.want)
		}
	}
}

// TestRenderedNamesAreAFixedPointForTabAndLineFeedToo closes the gap the two
// rows above leave open. Both of them plant ESC, and ESC is in
// term.ScrubTerminalText's ranges — so a regression that kept the C0/C1/DEL half
// of the render-side scrub but dropped the TAB/LF half would pass them.
//
// TAB and LF are the difference this row is about: nameControl is exactly
// those two code points, and term.ScrubTerminalText deliberately keeps both. That
// difference is proven for the bare function in internal/term's own test file
// (TestScrubNameIsStrictlyStrongerThanScrubTerminalText); this row proves
// the renderers actually reach for the stronger of the two, which is what a
// call site could silently stop doing.
//
// Why it matters at all for a name: a TAB in a pane title makes the rendered
// width disagree with the code-point budget, and an LF in a tab name is a
// second line the terminal cannot show — and neither is a fixed point of the
// boundary scrub, so either one renames forever.
func TestRenderedNamesAreAFixedPointForTabAndLineFeedToo(t *testing.T) {
	for _, ctrl := range []struct {
		name string
		r    string
	}{
		{"TAB", "\t"},
		{"LF", "\n"},
	} {
		t.Run(ctrl.name, func(t *testing.T) {
			markers := Markers{Exhausted: "[EXHAUS" + ctrl.r + "TED]", Blocked: "[B]", NeedsInput: "[N]", Stalled: "[S]"}
			run := newRun(func(r *model.RunState) {
				r.Exhausted = true
				r.BeadID = "tevel" + ctrl.r + "-a1"
				r.Title = "Add rate" + ctrl.r + " limiting"
			})
			title := RenderPaneTitle(run, markers, 72)
			if scrubbed := term.ScrubName(title); scrubbed != title {
				t.Errorf("term.ScrubName(RenderPaneTitle(...)) = %q, want it UNCHANGED at %q — the render-side scrub must be term.ScrubName, not term.ScrubTerminalText", scrubbed, title)
			}
			if strings.ContainsAny(title, "\t\n") {
				t.Errorf("RenderPaneTitle(...) = %q, want no TAB or LF", title)
			}

			tabs := TabNamesFor("Agen"+ctrl.r+"tic", "-slaves", []string{markers.Exhausted}, markers)
			for label, name := range map[string]string{"Home": tabs.Home, "Slaves": tabs.Slaves} {
				if scrubbed := term.ScrubName(name); scrubbed != name {
					t.Errorf("term.ScrubName(TabNamesFor(...).%s) = %q, want it UNCHANGED at %q", label, scrubbed, name)
				}
				if strings.ContainsAny(name, "\t\n") {
					t.Errorf("TabNamesFor(...).%s = %q, want no TAB or LF", label, name)
				}
			}
		})
	}
}

// TestFleetDomainRecognisesATabItStampedWithAControlBearingSuffix is a
// REGRESSION row for a break this package's own scrub introduced.
//
// FleetDomain is the inverse of SlavesTabName, and DecorateTab now scrubs
// the whole composed string — TabNamesFor builds the slaves name INSIDE that
// scrub — so the suffix reaches the session in its scrubbed spelling and
// nowhere else. While FleetDomain still matched the RAW configured suffix, a
// slaves_tab_suffix carrying a control character produced a tab this package
// stamped and could no longer recognise: FleetDomain answered "" and pane
// attribution for that fleet silently stopped. slaves_tab_suffix is
// operator-configurable and is validated nowhere, so nothing upstream
// prevents it.
//
// The row goes through TabNamesFor rather than a hand-built string on
// purpose: the claim is that the FORWARD and INVERSE functions agree, so the
// forward one has to be the thing that produces the input.
func TestFleetDomainRecognisesATabItStampedWithAControlBearingSuffix(t *testing.T) {
	const suffix = "-sla\x1bves"
	markers := Markers{Exhausted: "[E]", Blocked: "[B]", NeedsInput: "[N]", Stalled: "[S]"}

	tabs := TabNamesFor("Agentic", suffix, []string{markers.Blocked}, markers)
	got := FleetDomain(tabs.Slaves, suffix, markers.Known())

	if got != "agentic" {
		t.Errorf("FleetDomain(%q, %q, ...) = %q, want %q — the inverse must match the suffix in the same scrubbed spelling DecorateTab stamped it in", tabs.Slaves, suffix, got, "agentic")
	}
}

// TestFleetDomainTreatsASuffixThatScrubsToNothingAsUnconfigured pins the
// degenerate end of the row above: a suffix made entirely of control
// characters is no suffix at all, and must take the same "" answer an empty
// one takes rather than matching every tab in the session.
func TestFleetDomainTreatsASuffixThatScrubsToNothingAsUnconfigured(t *testing.T) {
	if got := FleetDomain("Agentic-slaves", "\x1b\x1b", nil); got != "" {
		t.Errorf("FleetDomain(..., %q, nil) = %q, want %q — a suffix that scrubs to nothing cannot mean every tab is a slaves tab", "\x1b\x1b", got, "")
	}
}

// TestDecorateTabDropsAMarkerThatScrubsToNothing pins the other half of
// DecorateTab's scrub: a marker made entirely of control characters is
// DROPPED, not stamped. Stamping it would join a "" part and leave the tab
// name with a dangling trailing space — which is itself not a fixed point
// of StripMarkers' strings.TrimSpace, so the name would still never converge.
func TestDecorateTabDropsAMarkerThatScrubsToNothing(t *testing.T) {
	got := DecorateTab("Agentic", []string{"\x1b\x1b"}, []string{"[B]"})
	want := "Agentic"
	if got != want {
		t.Errorf("DecorateTab(...) = %q, want %q (a marker that scrubs to nothing must be dropped, not stamped as an empty part)", got, want)
	}
}

// TestStripMarkersMatchesTheScrubbedSpellingOfAMarker is the reason
// StripMarkers scrubs its marker list. DecorateTab stamps term.ScrubName(marker),
// so the scrubbed spelling is the ONLY one a decorated name ever carries. If
// StripMarkers matched the raw spelling it would fail to recognise a marker
// this very package stamped, and the tab would accumulate one more copy per
// tick — the compounding DecorateTab's strip-first exists to prevent.
func TestStripMarkersMatchesTheScrubbedSpellingOfAMarker(t *testing.T) {
	rawMarker := "[BLOC\x1bKED]"
	decorated := DecorateTab("Agentic", []string{rawMarker}, []string{rawMarker})
	if got := DecorateTab(decorated, []string{rawMarker}, []string{rawMarker}); got != decorated {
		t.Errorf("DecorateTab(DecorateTab(...)) = %q, want it idempotent at %q — the marker was stamped scrubbed and must be recognised in that spelling", got, decorated)
	}
	if got := StripMarkers(decorated, []string{rawMarker}); got != "Agentic" {
		t.Errorf("StripMarkers(%q, ...) = %q, want %q", decorated, got, "Agentic")
	}
}

// TestABidiOverrideNeverReachesAPaneOrTabTitle is the end-to-end half of
// criterion A1, at the two surfaces an operator actually reads. The remedy is
// DELETION, never substitution: the scrubbed bead id must still round-trip
// back out of the rendered title, which is the constraint this bead may not
// break.
func TestABidiOverrideNeverReachesAPaneOrTabTitle(t *testing.T) {
	run := newRun(func(r *model.RunState) {
		r.BeadID = "tevel-\u202em9zu6.85"
		r.Title = "add \u202ething"
	})

	title := RenderPaneTitle(run, DefaultMarkers, 72)
	if want := "tevel-m9zu6.85 \u00b7 add thing"; title != want {
		t.Errorf("RenderPaneTitle = %q, want %q", title, want)
	}
	if strings.ContainsRune(title, '\u202e') {
		t.Errorf("RenderPaneTitle = %q, want no U+202E RIGHT-TO-LEFT OVERRIDE", title)
	}
	if scrubbed := term.ScrubName(title); scrubbed != title {
		t.Errorf("term.ScrubName(RenderPaneTitle) = %q, want it UNCHANGED at %q — the retitle phase would rename the pane on every tick forever", scrubbed, title)
	}
	beadID, err := BeadIDFromTitle(title, `tevel-[a-z0-9.]+`)
	if err != nil {
		t.Fatalf("BeadIDFromTitle returned %v, want nil", err)
	}
	if want := "tevel-m9zu6.85"; beadID != want {
		t.Errorf("BeadIDFromTitle(%q) = %q, want %q — the scrub deletes, it never substitutes", title, beadID, want)
	}

	tabs := TabNamesFor("Agentic\u202e", "-slaves", nil, DefaultMarkers)
	for _, row := range []struct {
		label string
		name  string
		want  string
	}{
		{"Home", tabs.Home, "Agentic"},
		{"Slaves", tabs.Slaves, "Agentic-slaves"},
	} {
		if row.name != row.want {
			t.Errorf("TabNamesFor(...).%s = %q, want %q", row.label, row.name, row.want)
		}
		if scrubbed := term.ScrubName(row.name); scrubbed != row.name {
			t.Errorf("term.ScrubName(TabNamesFor(...).%s) = %q, want it UNCHANGED at %q", row.label, scrubbed, row.name)
		}
	}
}

// -- tevel-m9zu6.24: PRSegment's every arm, pinned exactly ------------------

// TestPRSegmentRendersEachArmExactly pins all seven of PRSegment's arms to
// their exact spelling, in one table. It exists for two gaps at once,
// both recorded on tevel-m9zu6.24 — neither of which is a defect in shipped
// behaviour, which was proven correct across the full 72-row PrState x CiState x IsDraft x
// ReviewDecision matrix. Both are gaps in what the SUITE would catch.
//
// G1 — the PrClosed arm (naming.go's `case pr.State == model.PrClosed`) and
// the CiFailure arm (`case pr.CI == model.CiFailure`) are reached by NO other
// test in this file: replacing either whole arm with `return ""` leaves the
// suite green. The closed arm has no test of any kind, and CiFailure is set
// only by TestChangesRequestedWaitsForAHumanEvenWhenCIIsRed, which pairs it
// with CHANGES_REQUESTED and so stops at AwaitingHuman two arms earlier — on
// purpose, since proving red CI does not override a human is that test's whole
// point. This is the
// nearest sibling of the `default:` arm
// TestPRSegmentOfAnOpenPullRequestWithNoCIVerdictYetIsTheBareNumber closed.
//
// G2 — "ci-running", "draft" and "changes-requested" are pinned above only by
// strings.Contains against a rendered pane title, so a mutant that drops the
// PR NUMBER from any of those three (renders "draft" for "PR#7 draft")
// survives. Those three tests are deliberately left as
// containment checks, and the gap is closed HERE.
//
// Asserting equality on PRSegment directly, rather than Contains on a title,
// is what makes the table do both jobs: an arm's whole output is pinned, so
// neither its literal nor its number can move unnoticed.
func TestPRSegmentRendersEachArmExactly(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mutate configures a PR already built by model.NewPullRequest(7),
		// i.e. PrOpen + CiUnknown + not a draft + no review decision.
		mutate func(*model.PullRequest)
		want   string
	}{
		{
			name:   "merged",
			mutate: func(pr *model.PullRequest) { pr.State = model.PrMerged },
			want:   "PR#7 merged",
		},
		{
			name:   "closed",
			mutate: func(pr *model.PullRequest) { pr.State = model.PrClosed },
			want:   "PR#7 closed",
		},
		{
			// State outranks IsDraft: a draft that was closed reads
			// "closed", never "draft". The arms are ordered, and a table
			// that only ever set one field at a time could not see that.
			name: "closed_outranks_draft",
			mutate: func(pr *model.PullRequest) {
				pr.State = model.PrClosed
				pr.IsDraft = true
			},
			want: "PR#7 closed",
		},
		{
			name:   "draft",
			mutate: func(pr *model.PullRequest) { pr.IsDraft = true },
			want:   "PR#7 draft",
		},
		{
			name:   "awaiting_human_on_green_ci",
			mutate: func(pr *model.PullRequest) { pr.CI = model.CiSuccess },
			want:   "PR#7 \u21e6 ready",
		},
		{
			name:   "awaiting_human_on_changes_requested",
			mutate: func(pr *model.PullRequest) { pr.ReviewDecision = "CHANGES_REQUESTED" },
			want:   "PR#7 \u21e6 changes-requested",
		},
		{
			// CHANGES_REQUESTED reaches AwaitingHuman even under red CI,
			// so this row never sees the ci-failed arm below it. That is
			// exactly why the plain-CiFailure row is a separate one.
			name: "changes_requested_outranks_red_ci",
			mutate: func(pr *model.PullRequest) {
				pr.CI = model.CiFailure
				pr.ReviewDecision = "CHANGES_REQUESTED"
			},
			want: "PR#7 \u21e6 changes-requested",
		},
		{
			name:   "ci_failed",
			mutate: func(pr *model.PullRequest) { pr.CI = model.CiFailure },
			want:   "PR#7 ci-failed",
		},
		{
			name:   "ci_running",
			mutate: func(pr *model.PullRequest) { pr.CI = model.CiPending },
			want:   "PR#7 ci-running",
		},
		{
			// The BASELINE the nine rows above are each expressed as a
			// mutation of, kept for that reason and not because it closes
			// anything: it duplicates
			// TestPRSegmentOfAnOpenPullRequestWithNoCIVerdictYetIsTheBareNumber
			// outright, differing only in the PR number, so no mutant is
			// killed by one and survived by the other. A table whose rows
			// all set a field would leave the reader guessing what the
			// unset fixture renders as.
			name:   "open_with_no_verdict_yet",
			mutate: func(_ *model.PullRequest) {},
			want:   "PR#7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := model.NewPullRequest(7)
			tc.mutate(&pr)
			run := newRun(func(r *model.RunState) { r.PR = &pr })

			// The glyph is written as a \u escape rather than a pasted
			// character, and never as PRWaitingGlyph itself: building the
			// expectation from the constant under test would compare a
			// mutated constant against itself.
			if got := PRSegment(run); got != tc.want {
				t.Errorf("PRSegment(...) = %q, want %q", got, tc.want)
			}
		})
	}
}
