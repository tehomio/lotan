// Package naming builds and parses pane and tab titles.
//
// A pane title is the scheduler's WHOLE UI, so it carries six things at once:
// which bead the pane is working, whether a pull request is open (and whether
// that PR is now waiting on a person), whether the agent inside is waiting on
// a question, whether the run is blocked by another bead, whether it gave up,
// and whether the scheduler thinks it has stopped moving.
//
// No marker is confined to the pane: NeedsInputMarker, BlockedMarker,
// ExhaustedMarker and StalledMarker are all stamped on the scheduler's home
// tab and on its "-slaves" tab, so a run that has stopped is visible from the
// tab bar no matter which tab is showing. A run can carry more than one
// marker at once, and then so do the tabs — they are different facts and none
// implies another.
//
// Titles are also PARSED — that is how a pane orphaned by a dead scheduler is
// matched back to its run — so rendering keeps the bead id in a fixed
// position and never lets truncation eat it.
//
// This package touches no process. What it does depend on is the import
// block below, which is the list — this sentence deliberately does not
// restate it.
//
// THREE TRANSCRIPTION TRAPS, all pinned at their decision site — below, or
// at the function named. Get any of them wrong and a title still LOOKS right
// while adoption silently stops matching:
//
//  1. Lengths are CODE POINTS, not bytes — see RenderPaneTitle and shorten.
//  2. Go's regexp \s is narrower than unicode.IsSpace — see StripLeadingMarker.
//  3. A step that only REMOVES or COPIES text must not re-encode it — see
//     shorten and term's package doc for the mechanism, FleetDomain for the
//     one exception.
//
// # Rendered names are a FIXED POINT of the boundary scrub
//
// RenderPaneTitle scrubs with term.ScrubName, and the zellij client scrubs
// again at the argv boundary. Either alone leaves one half open; this is the
// same argument term.ScrubTerminalText's own doc comment already makes for
// reports, applied one layer over.
//
// What the two ends owe each other is stronger than "both scrub", and it is
// the invariant this package holds:
//
//	term.ScrubName(RenderPaneTitle(x)) == RenderPaneTitle(x)
//	term.ScrubName(DecorateTab(...))   == DecorateTab(...)
//
// A rendered name must survive the boundary scrub UNCHANGED. The reason is
// convergence, not provenance. The consuming loop compares what it WANTS
// against what the session SHOWS, and the session only ever shows the
// boundary-scrubbed string (the retitle phase renames when
// desired != pane.title, and renames the home tab when names.home !=
// pane.tab_name). If the renderer emits anything the boundary would rewrite,
// the two are never equal, the comparison is permanently true, and the pane
// or tab is renamed on every tick, forever. So EVERY segment is scrubbed
// here — including the marker prefix, which is configured rather than
// tracker-derived: scrubbing it is not a claim that a configured value is
// untrusted, it is what makes this function's output a fixed point of the
// function applied after it. The invariant is not left to this comment:
// naming_test.go holds it as an assertion.
//
// term.ScrubName ITERATES to reach that fixed point, because one pass does
// not reach it — deleting a control character can bring two bytes together
// that decode as a control character the pass before never saw. The
// mechanism, the forks it was chosen over and its cost are recorded at
// term.ScrubName, in internal/term, which is the authority on all three.
//
// The tracker-vs-config distinction is UNTOUCHED where it is load-bearing,
// which is the choice between REFUSING and SCRUBBING: a configured value an
// operator can fix is refused at its own layer (fleets.RequireTabBase,
// internal/config) so far as that layer refuses at all — DecorateTab records
// the one exception — while tracker text, which no operator stands between,
// is only ever scrubbed. This section is about idempotence, not about that.
//
// The scrub happens BEFORE the budget arithmetic, not after, and the
// invariant that buys is now UNIVERSAL rather than conditional: every code
// point RenderPaneTitle's budget is spent on — prefix, bead id or run id,
// task, PR segment alike — is a code point the terminal will actually show.
//
// Scrub before Strip is FORCED, not preferred: scrubbing exposes whitespace
// that Strip must then remove, and doing it in the other order leaves a
// leading space that nothing takes off.
package naming

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// Separator is SPACE, MIDDLE DOT (U+00B7), SPACE — the joiner between a
	// rendered title's segments. THREE code points, FOUR bytes: the middle
	// dot alone is two bytes in UTF-8. Written as a \u escape rather than a
	// pasted character, per this package's own TRAP 1 — code-point counts
	// are what RenderPaneTitle and shorten budget against, and a byte count
	// here would silently disagree with them.
	Separator = " \u00b7 "
	// PRWaitingGlyph is U+21E6 LEFTWARDS WHITE ARROW: stamped in front of a
	// pull request's segment the moment nothing but a person is left to move
	// it. ONE code point, three bytes.
	PRWaitingGlyph = "\u21e6"
	// Ellipsis is U+2026 HORIZONTAL ELLIPSIS. ONE code point, three bytes —
	// see TRAP 1 on RenderPaneTitle: shorten's budget arithmetic treats this
	// as length 1, and a byte-counting implementation would get it wrong.
	Ellipsis = "\u2026"

	// NeedsInputMarker decorates a run — and both of its tabs — while a
	// question on it is still waiting for a person.
	NeedsInputMarker = "[NEEDS INPUT]"
	// BlockedMarker decorates a run waiting on another bead landing; no
	// answer moves it.
	BlockedMarker = "[BLOCKED]"
	// ExhaustedMarker decorates a run that gave up short of its goal — a
	// bounded loop ran out of rounds. Nothing clears it but a resume.
	ExhaustedMarker = "[EXHAUSTED]"
	// StalledMarker decorates a run the scheduler has itself INFERRED has
	// stopped moving. See Markers' doc comment for why that puts it last
	// among the four, not first.
	StalledMarker = "[STALLED]"
)

// Markers is the attention markers this scheduler stamps, and their order.
// Value semantics.
//
// Ordered by how little will resolve them without a person. A run waiting on
// an answer is waiting on whoever reads the marker; a blocked one is waiting
// on another BEAD, and no answer will move it; an exhausted one is waiting on
// nothing at all — it ran out of rounds, and only somebody deciding what to
// do next gets it moving again. So exhausted leads, then blocked, then input.
//
// Stalled goes LAST of all — not because it is the easiest of the four to fix
// (the condition it names usually ends only when a person unsticks the pane,
// even though the marker retracts itself the moment the screen moves again),
// but because it is the only one NOBODY REPORTED. Every marker ahead of it
// carries a reason a party gave for its own state; a stall is the scheduler's
// own inference, with no reason to offer, so it yields the front of the line
// to any marker that has one.
type Markers struct {
	Exhausted  string
	Blocked    string
	NeedsInput string
	Stalled    string
}

// Known returns every non-empty marker, in display order — what StripMarkers
// removes.
func (m Markers) Known() []string {
	known := make([]string, 0, 4)
	for _, marker := range []string{m.Exhausted, m.Blocked, m.NeedsInput, m.Stalled} {
		if marker != "" {
			known = append(known, marker)
		}
	}
	return known
}

// ActiveFlags is the four attention conditions a run may be in, one field
// per marker Markers carries. Go has no default (or keyword) arguments, so
// without this a caller of Active would have to pass four positional bools
// in a fixed, easy-to-transpose order; naming each field lets a call site
// like Active(ActiveFlags{Exhausted: true}) self-document which condition it
// means instead of relying on position alone.
type ActiveFlags struct {
	Exhausted  bool
	Blocked    bool
	NeedsInput bool
	Stalled    bool
}

// Active returns the markers a run in this state should carry, in display
// order — the same ladder Known walks (exhausted, blocked, needsInput,
// stalled).
func (m Markers) Active(flags ActiveFlags) []string {
	wanted := [4]struct {
		marker string
		on     bool
	}{
		{m.Exhausted, flags.Exhausted},
		{m.Blocked, flags.Blocked},
		{m.NeedsInput, flags.NeedsInput},
		{m.Stalled, flags.Stalled},
	}
	active := make([]string, 0, 4)
	for _, w := range wanted {
		if w.marker != "" && w.on {
			active = append(active, w.marker)
		}
	}
	return active
}

// DefaultMarkers is the marker set for callers that never reconfigured them.
var DefaultMarkers = Markers{
	Exhausted:  ExhaustedMarker,
	Blocked:    BlockedMarker,
	NeedsInput: NeedsInputMarker,
	Stalled:    StalledMarker,
}

// TabNames is the two tab names the scheduler owns, already decorated.
type TabNames struct {
	Home   string
	Slaves string
}

// SlavesTabName is "Agentic" + "-slaves" -> "Agentic-slaves".
func SlavesTabName(homeTabBase, suffix string) string {
	return homeTabBase + suffix
}

// FleetDomain is the domain of the fleet whose "-slaves" tab this is; ""
// if it is not one.
//
// The inverse of SlavesTabName, and the same evidence the scheduler's
// attribution phase already acts on — a pane sitting in "Rust-slaves"
// belongs to the fleet serving "rust". It exists so a hand-run command can
// say that outright instead of waiting a tick for a phase to infer it.
//
// Markers are stripped first, so a tab wearing "[NEEDS INPUT]" still names
// its fleet. An empty suffix, or a base that does not end with it, returns
// "" rather than guessing: an unconfigured suffix cannot mean "every tab is
// a slaves tab", and a pane somewhere else implies no fleet.
//
// The suffix is matched in its SCRUBBED spelling, for the same reason
// StripMarkers matches a marker in its scrubbed one: that is the only
// spelling a tab name ever carries. DecorateTab scrubs the whole composed
// string and TabNamesFor composes the slaves name INSIDE that scrub, so a
// suffix reaches the session already scrubbed. Matching the raw spelling
// instead would make this function fail to recognise a tab THIS PACKAGE
// STAMPED — FleetDomain would answer "" and a caller's attribution of the
// panes in its own slaves tab would stop. A suffix that scrubs away to
// nothing is treated exactly as an unconfigured one.
//
// Unreachable today: FleetDomain has no non-test caller in the module yet.
//
// THE AGREEMENT THIS BUYS IS THE SCRUB SPELLING, AND ONLY THAT. Two
// forward/inverse gaps remain open on purpose, because both PRE-DATE the
// scrub (they fail identically on a tree without it) and both follow from the
// forward side stripping whitespace and markers:
//
//   - a suffix ending in whitespace — the forward side's strings.TrimSpace (via
//     StripMarkers) eats it, so "-slaves " stamps "…-slaves" and no raw or
//     scrubbed match on "-slaves " can find it;
//   - a suffix that contains a KNOWN MARKER — StripMarkers eats that too.
//
// The naming tests pin both as
// known, so neither is mistaken for a regression later. Closing them would
// touch a function no Go caller reaches yet; bead tevel-vehyy owns the real remedy, which is refusing a
// control-bearing or whitespace-padded suffix at config load.
//
// TRAP 3, AND THE DELIBERATE EXCEPTION TO IT — recorded here because the
// package header pins every trap at its decision site, and an exception
// stated only in the index is an exception nothing protects. The rule binds
// each STEP that only removes or copies text, not each function. FleetDomain
// is a composite: StripMarkers and ScrubName remove, TrimSuffix and TrimSpace
// slice, and the last step, strings.ToLower, re-encodes every code point it
// sees, so an invalid UTF-8 byte does NOT survive: a tabName of "Ab" + 0xff +
// "C-slaves" with a "-slaves" suffix returns the six bytes 61 62 ef bf bd 63.
// That is ACCEPTED here, not overlooked. It is sound only because the fold is
// TOTAL (it rewrites every invalid byte in what it is given) and TERMINAL (it
// is the last step, nothing after it copies), so the earlier steps'
// byte-preservation is unobservable. A step that folds only part of the text
// and copies the rest is NOT covered by this. Do not "fix" this by swapping
// the fold for a byte-preserving one. The fold is Go's simple case mapping:
// U+0130 folds to "i" and a capital sigma always to U+03C3.
func FleetDomain(tabName, slavesTabSuffix string, markers []string) string {
	base := StripMarkers(tabName, markers)
	suffix := term.ScrubName(slavesTabSuffix)
	if suffix == "" || !strings.HasSuffix(base, suffix) {
		return ""
	}
	trimmed := strings.TrimSuffix(base, suffix)
	// The result is a fleet DOMAIN, the value internal/fleets normalizes
	// into a registry FILENAME; strings.ToLower is the one fold both sides
	// use, so the two always agree.
	return strings.ToLower(strings.TrimSpace(trimmed))
}

// WorkerTabDomain is FleetDomain for a worker tab of either layout: the
// single "<base><suffix>" tab zellij uses, or one of herdr's numbered
// "<base><suffix>-N" tabs, N a positive integer with no leading zero.
// Markers are stripped first; a "-N" tail is removed only when N is
// [1-9][0-9]*; what remains is judged by FleetDomain, so a tab that is
// not a worker tab is "".
func WorkerTabDomain(tabName, slavesTabSuffix string, markers []string) string {
	base := StripMarkers(tabName, markers)
	if i := strings.LastIndex(base, "-"); i >= 0 && isWorkerTabNumber(base[i+1:]) {
		base = base[:i]
	}
	return FleetDomain(base, slavesTabSuffix, markers)
}

// isWorkerTabNumber reports whether s is [1-9][0-9]*.
func isWorkerTabNumber(s string) bool {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DecorateTab stamps (or clears) the attention markers on a tab name,
// idempotently.
//
// Every KNOWN marker is stripped first, so a tab that was blocked and is now
// only waiting on input loses the stale marker instead of accumulating both.
//
// The base and every active marker are scrubbed with term.ScrubName, so the
// result is a FIXED POINT of the zellij client's argv-boundary scrub — see
// the package doc comment's "Rendered names are a FIXED POINT of the
// boundary scrub" section for why a tab name that is not one would be
// renamed on every tick forever. A marker that scrubs away to nothing is
// dropped rather than stamped, so it cannot leave a dangling space behind.
// The scrub is a no-op on a tab base fleets.RequireTabBase accepted: that
// function refuses every code point term.ScrubName strips, the bidi
// controls included (tevel-m9zu6.164).
func DecorateTab(base string, active []string, known []string) string {
	stripped := StripMarkers(term.ScrubName(base), known)
	if len(active) == 0 {
		return stripped
	}
	parts := make([]string, 0, len(active)+1)
	parts = append(parts, stripped)
	for _, marker := range active {
		if scrubbed := term.ScrubName(marker); scrubbed != "" {
			parts = append(parts, scrubbed)
		}
	}
	return strings.Join(parts, " ")
}

// StripMarkers removes trailing markers so decoration never compounds across
// ticks. Handles a name carrying the same marker twice, and two different
// markers in either order, by looping until nothing changes.
//
// Each marker is matched in its SCRUBBED spelling, because that is the only
// spelling a decorated name ever carries: DecorateTab and RenderPaneTitle
// stamp term.ScrubName(marker), and the zellij boundary scrubs again on the
// way to argv. Matching the raw spelling instead would fail to recognise a
// marker this package itself stamped, and the tab would accumulate one more
// copy every tick. A marker that scrubs away to nothing is dropped, exactly
// as an empty one is — matching "" would never terminate the loop below.
func StripMarkers(name string, markers []string) string {
	known := make([]string, 0, len(markers))
	for _, marker := range markers {
		if scrubbed := term.ScrubName(marker); scrubbed != "" {
			known = append(known, scrubbed)
		}
	}
	stripped := strings.TrimSpace(name)
	if len(known) == 0 {
		return stripped
	}
	changed := true
	for changed {
		changed = false
		for _, marker := range known {
			if strings.HasSuffix(stripped, marker) {
				stripped = strings.TrimSpace(stripped[:len(stripped)-len(marker)])
				changed = true
			}
		}
	}
	return stripped
}

// TabNamesFor derives both of the scheduler's own tab names from one home-tab
// base.
//
// Named TabNamesFor rather than TabNames: Go does not allow a package-level
// function to share an identifier with a type in the same package, so a
// function named TabNames would collide with the type of that name.
//
// Strips the base with markers.Known() first, then decorates the base and the
// slaves name from that SAME stripped base — so a home tab that is already
// decorated (even doubly) yields a slaves name with no stale marker attached.
func TabNamesFor(homeTabBase, suffix string, active []string, markers Markers) TabNames {
	base := StripMarkers(homeTabBase, markers.Known())
	return TabNames{
		Home:   DecorateTab(base, active, markers.Known()),
		Slaves: DecorateTab(SlavesTabName(base, suffix), active, markers.Known()),
	}
}

// PRSegment is "PR#531 ⇦ ready" — empty when the run has no pull request yet.
//
// Use model.PullRequest.AwaitingHuman() rather than re-deriving whether a PR
// is waiting on a human — the CHANGES_REQUESTED-outranks-CI RULE lives there
// exactly once. The "CHANGES_REQUESTED" literal itself is re-tested below,
// but only to pick a display word ("changes-requested" vs "ready") once
// AwaitingHuman has already said yes, never to redecide the rule; model
// exports no constant for it, so this comparison and AwaitingHuman's own
// are two spellings that must agree.
func PRSegment(run model.RunState) string {
	pr := run.PR
	if pr == nil || pr.Number == 0 {
		return ""
	}
	switch {
	case pr.State == model.PrMerged:
		return fmt.Sprintf("PR#%d merged", pr.Number)
	case pr.State == model.PrClosed:
		return fmt.Sprintf("PR#%d closed", pr.Number)
	case pr.IsDraft:
		return fmt.Sprintf("PR#%d draft", pr.Number)
	case pr.AwaitingHuman():
		reason := "ready"
		if pr.ReviewDecision == "CHANGES_REQUESTED" {
			reason = "changes-requested"
		}
		return fmt.Sprintf("PR#%d %s %s", pr.Number, PRWaitingGlyph, reason)
	case pr.CI == model.CiFailure:
		return fmt.Sprintf("PR#%d ci-failed", pr.Number)
	case pr.CI == model.CiPending:
		return fmt.Sprintf("PR#%d ci-running", pr.Number)
	default:
		return fmt.Sprintf("PR#%d", pr.Number)
	}
}

// RenderPaneTitle is the pane's name: markers, bead id, task, and PR state.
// Go has no default arguments, so callers pass the markers and the maximum
// length (72 by convention) explicitly.
//
// The bead id and the PR segment are load-bearing and NEVER truncated; the
// human-readable task text absorbs the whole budget shortfall.
//
// TRAP 1 — EVERY length below is a CODE POINT count
// (utf8.RuneCountInString), never a byte count. Separator is three code
// points but four bytes; Ellipsis is one code point but three bytes. A
// byte-counting budget truncates at a different place than a code point
// count, and can split a multi-byte rune mid-title — which then fails to
// round-trip through BeadIDFromTitle.
//
// EVERY segment is scrubbed with term.ScrubName before this function's budget
// arithmetic runs — see "Rendered names are a FIXED POINT of the boundary
// scrub" on the package doc comment for why and in what order.
//
//   - beadOrRun and task carry tracker text (run.BeadID/run.RunID and
//     run.Title), which is what makes the scrub necessary at all;
//   - prefix is built from markers, which are CONFIGURED, not tracker-
//     derived. It is scrubbed anyway, and for a different reason: the
//     zellij boundary scrubs the whole argv string, so a prefix left raw
//     here would make this function's output differ from what the session
//     shows and the retitle loop would never converge. That is the fixed-
//     point argument, not a claim that a configured marker is untrusted
//     input;
//   - pr comes from PRSegment, which composes only %d, this package's own
//     literals and PRWaitingGlyph, so it has no free text a control
//     character could ever occupy — scrubbing it is unnecessary and it is
//     therefore already a fixed point without one.
//
// A marker that scrubs away to nothing is dropped rather than stamped: it
// would otherwise spend a code point of the budget on a space standing in
// for a marker nobody can see.
func RenderPaneTitle(run model.RunState, markers Markers, maxLength int) string {
	active := markers.Active(ActiveFlags{
		Exhausted:  run.Exhausted,
		Blocked:    run.Blocked,
		NeedsInput: run.NeedsInput(),
		Stalled:    run.Stalled,
	})
	var prefixBuilder strings.Builder
	for _, marker := range active {
		if scrubbed := term.ScrubName(marker); scrubbed != "" {
			prefixBuilder.WriteString(scrubbed)
			prefixBuilder.WriteString(" ")
		}
	}
	prefix := prefixBuilder.String()

	beadOrRun := term.ScrubName(run.BeadID)
	if beadOrRun == "" {
		// The fallback matters for two reasons now, not one: a run may not
		// have a bead id yet, AND a bead id that scrubs to nothing (it was
		// entirely control characters) is not a bead id either — both take
		// the same fallback to RunID.
		beadOrRun = term.ScrubName(run.RunID)
	}
	parts := []string{beadOrRun}
	pr := PRSegment(run)

	fixed := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(parts[0])
	if pr != "" {
		fixed += utf8.RuneCountInString(Separator) + utf8.RuneCountInString(pr)
	}
	budget := maxLength - fixed - utf8.RuneCountInString(Separator)
	task := shorten(strings.TrimSpace(term.ScrubName(run.Title)), budget)
	if task != "" {
		parts = append(parts, task)
	}
	if pr != "" {
		parts = append(parts, pr)
	}
	return prefix + strings.Join(parts, Separator)
}

// shorten truncates text to a budget. Empty text or a non-positive budget
// yields "". Text that already fits is returned unchanged. A budget too
// small to hold even the ellipsis yields "" — the title is DROPPED rather
// than mangled. Otherwise the first (budget - ellipsisLen) CODE POINTS are
// kept, where ellipsisLen is utf8.RuneCountInString(Ellipsis) = 1 and NOT
// len(Ellipsis) = 3 (TRAP 1) — trimmed on the right of every
// unicode.IsSpace rune (never strings.TrimRight with a fixed cutset), and the ellipsis is appended.
//
// TRAP 3 — the kept prefix comes from term.Head, whose result is a
// byte-exact prefix of the ORIGINAL text and never string([]rune(text)[:n]).
// term.Head's doc comment carries the argument for that rule; only the rule
// is restated here, never the argument. What IS local to this file is why
// shorten had to obey the trap rather than be exempted from it: narrowing
// the trap to the Scrub functions it was first written against would leave
// RenderPaneTitle rendering one input two ways depending only on which side
// of its own budget boundary the title fell, and no wording change fixes
// that.
//
// The budget ARITHMETIC did not move when the walk did: term.Head counts an
// invalid byte as one code point, exactly as []rune counted it, so the
// truncation point is the same code point for every input and TRAP 1 still
// holds.
func shorten(text string, budget int) string {
	if text == "" || budget <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= budget {
		return text
	}
	ellipsisLen := utf8.RuneCountInString(Ellipsis)
	if budget <= ellipsisLen {
		return ""
	}
	keep := budget - ellipsisLen
	return strings.TrimRightFunc(term.Head(text, keep), unicode.IsSpace) + Ellipsis
}

// StripLeadingMarker drops every leading "[MARKER]" — a pane can carry more
// than one. A title with NO bracketed group at the start does not match at
// all, and is returned COMPLETELY UNCHANGED — including its leading
// whitespace. The equivalent regex is `^\s*(?:\[[^\]]*\]\s*)+`: the trailing
// quantifier is one-or-more, so zero successful iterations means zero
// replacement.
//
// TRAP 2 — this is a HAND-WRITTEN SCANNER, not a transcription of that regex
// into Go's regexp. Go's regexp \s is the Perl class [\t\n\f\r ] (five code
// points); unicode.IsSpace (the set strings.TrimSpace uses everywhere
// else in this package) additionally covers \v, U+0085, U+00A0, U+1680,
// U+2000-U+200A, U+2028, U+2029, U+202F, U+205F and U+3000. The scanner keeps
// marker stripping on the same whitespace set as the trims around it; the
// title is later parsed back by BeadIDFromTitle to recover a bead id. So
// whitespace here is always unicode.IsSpace, scanned rune by rune (utf8.DecodeRuneInString), never a byte
// scan and never regexp \s.
func StripLeadingMarker(title string) string {
	i := skipSpace(title, 0)
	end := i
	n := 0
	for {
		r, size := utf8.DecodeRuneInString(title[i:])
		if size == 0 || r != '[' {
			break
		}
		closeRel := strings.IndexByte(title[i+size:], ']')
		if closeRel == -1 {
			break
		}
		i = i + size + closeRel + 1 // past the matched ']'
		i = skipSpace(title, i)
		end = i
		n++
	}
	if n == 0 {
		return title
	}
	return title[end:]
}

// skipSpace returns the byte offset of the first rune at or after i
// for which unicode.IsSpace is false (or len(s), if the rest of the string is
// all whitespace).
func skipSpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if size == 0 || !unicode.IsSpace(r) {
			break
		}
		i += size
	}
	return i
}

// BeadIDFromTitle recovers the bead id from a pane title, for adoption.
// Matches the FIRST id-shaped token, so a bead mentioned later in the task
// text cannot hijack the pane's identity. Searches against
// StripLeadingMarker(title), never the raw title. Returns ("", nil) when the
// pattern compiles but finds no match.
//
// An uncompilable pattern returns an error matching errs.ErrScheduler under
// errors.Is instead of panicking or silently returning no match — a silently
// swallowed bad configured pattern would silently stop every adoption.
//
// Patterns are RE2 syntax: Go's regexp package rejects backreferences and
// lookaround, so a pattern relying on either fails to compile.
func BeadIDFromTitle(title, pattern string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", errs.Schedulerf("bead id pattern %q is invalid: %v", pattern, err)
	}
	stripped := StripLeadingMarker(title)
	loc := re.FindStringIndex(stripped)
	if loc == nil {
		return "", nil
	}
	return stripped[loc[0]:loc[1]], nil
}
