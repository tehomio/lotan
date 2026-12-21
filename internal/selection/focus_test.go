package selection

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// Focus selection layer only: "which beads count as the epic, and what still
// refuses one?" Whether a fleet actually works only those, and whether the mode
// ends when the work does, is covered by the scheduler tests.
//
// The epic-expansion suite next door (epic_test.go) covers the ORDINARY path
// — an epic that passed every filter, promoting its children one level. Focus
// is the deliberate override of that path, so nothing here should hold if the
// focus is unset (TestWithoutAFocusNothingAboveApplies is that guard).

// scopeOpts collects scope()'s optional overrides — the same functional-option
// shape helpers_test.go's bead() uses, here
// for scope()'s optional epic and allowed list.
type scopeOpts struct {
	epic    string
	allowed []string
}

type scopeOpt func(*scopeOpts)

func withEpic(epic string) scopeOpt { return func(o *scopeOpts) { o.epic = epic } }

func withAllowed(ids ...string) scopeOpt { return func(o *scopeOpts) { o.allowed = ids } }

// scope builds a FocusScope: members
// always include the epic itself, because FocusScope's own contract puts it
// there (a container that is a member and still never a candidate).
//
// members is an explicit slice rather than a variadic, since Go allows only
// one variadic parameter and the options above need it.
func scope(members []string, opts ...scopeOpt) FocusScope {
	o := scopeOpts{epic: "tevel-e1"}
	for _, opt := range opts {
		opt(&o)
	}
	all := append([]string{o.epic}, members...)
	return FocusScope{Epic: o.epic, Members: set(all...), Allowed: set(o.allowed...)}
}

// focusOn wraps one scope as a one-drain set for Options.Focuses, whose
// emptiness is the whole dispatch between the two selections.
func focusOn(f FocusScope) []FocusScope { return []FocusScope{f} }

// fileSeparator (U+001C) and noBreakSpace (U+00A0) are written as explicit
// \u escapes rather than typed glyphs: both are invisible in an editor, so a
// literal in source could not be trusted to carry the intended codepoint —
// and these two are precisely the codepoints whose handling the tests below
// measure, so a silent substitution would turn a discriminator into a
// tautology. The same hazard selection_test.go's fold-adjacent constants
// guard against.
//
//   - fileSeparator: Go's unicode.IsSpace is False, so strings.TrimSpace
//     keeps it.
//   - noBreakSpace: whitespace to unicode.IsSpace, but NOT strconv.IsPrint,
//     so %q escapes it.
const (
	fileSeparator = "\u001c"
	noBreakSpace  = "\u00a0"
)

// candidateIDs is the Go twin of `[c.bead_id for c in selection.candidates]`.
func candidateIDs(cs []Candidate) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.BeadID
	}
	return out
}

// -- membership is the whole opt-in -----------------------------------------

// TestAnUnlabelledChildOfTheFocusedEpicIsTaken proves the point of the mode:
// an epic nobody prepared for the fleet still runs.
//
// No `auto`, no domain — the two gates that keep the ordinary backlog honest —
// and it is a candidate anyway, because a human named its epic.
func TestAnUnlabelledChildOfTheFocusedEpicIsTaken(t *testing.T) {
	sel := Select(
		[]beads.Record{bead("tevel-e1.1", withNullLabels())},
		config.DefaultSelection(),
		Options{Domain: "rust", Focuses: focusOn(scope([]string{"tevel-e1.1"}))},
	)

	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("candidates = %v, want [tevel-e1.1]", got)
	}
}

// TestAPerfectlyGoodBacklogBeadIsRefusedWhileFocused proves exclusivity:
// `auto` + the right domain is not enough during a drain.
func TestAPerfectlyGoodBacklogBeadIsRefusedWhileFocused(t *testing.T) {
	sel := Select(
		[]beads.Record{bead("tevel-other", withLabels("auto"), withDomain("rust"))},
		config.DefaultSelection(),
		Options{Domain: "rust", Focuses: focusOn(scope([]string{"tevel-e1.1"}))},
	)

	if len(sel.Candidates) != 0 {
		t.Fatalf("candidates = %v, want none", candidateIDs(sel.Candidates))
	}
	if sel.Rejections[0].Reason != "not in the focused epic tevel-e1" {
		t.Fatalf("rejection reason = %q, want the not-in-the-focused-epic wording", sel.Rejections[0].Reason)
	}
}

// TestAChildNamingAnotherDomainIsStillTaken proves focus waives the domain
// gate outright, unlike epic promotion.
//
// Promotion refuses a child that NAMES a different domain, because there the
// epic's admission is what the child inherits. Here the human named this epic
// from this tab, which is a statement about the epic, not about the tab's
// domain.
func TestAChildNamingAnotherDomainIsStillTaken(t *testing.T) {
	sel := Select(
		[]beads.Record{bead("tevel-e1.1", withNullLabels(), withDomain("infra"))},
		config.DefaultSelection(),
		Options{Domain: "rust", Focuses: focusOn(scope([]string{"tevel-e1.1"}))},
	)

	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("candidates = %v, want [tevel-e1.1]", got)
	}
}

// TestAParkedChildIsTakenButANoAutoChildIsNot pins the one asymmetry in the
// waiver, and the reason it exists.
//
// `waiting` is a statement about the backlog — "not this, for now" — which
// naming the epic overrides. `no-auto` is a statement about THAT BEAD, made
// later than the `auto` opt-in it vetoes, so the broader instruction does not
// get to overturn it.
func TestAParkedChildIsTakenButANoAutoChildIsNot(t *testing.T) {
	sel := Select(
		[]beads.Record{
			bead("tevel-e1.1", withLabels("waiting")),
			bead("tevel-e1.2", withLabels("no-auto")),
		},
		config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.1", "tevel-e1.2"}))},
	)

	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("candidates = %v, want [tevel-e1.1]", got)
	}
	if got := candidateIDs(sel.NeedsConsent); !slices.Equal(got, []string{"tevel-e1.2"}) {
		t.Fatalf("needs consent = %v, want [tevel-e1.2]", got)
	}
	// Not a rejection: it is a question for a person, and the two are rendered
	// to different places for exactly that reason.
	if len(sel.Rejections) != 0 {
		t.Fatalf("rejections = %v, want none", sel.Rejections)
	}
}

// TestPriorityStackRanksTheDrainButNeverGatesIt: a p4 under the focused epic
// is worked, behind its p0 sibling.
func TestPriorityStackRanksTheDrainButNeverGatesIt(t *testing.T) {
	sel := Select(
		[]beads.Record{
			bead("tevel-e1.low", withNullLabels(), withPriority(4)),
			bead("tevel-e1.high", withNullLabels(), withPriority(0)),
		},
		defaultSelection(func(c *config.Selection) { c.MaxPriority = 1 }),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.low", "tevel-e1.high"}))},
	)

	want := []string{"tevel-e1.high", "tevel-e1.low"}
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

// -- what focus may never wave through --------------------------------------

// TestASubEpicInsideTheFocusIsAContainerToo: recursion reaches its CHILDREN,
// never the sub-epic itself.
func TestASubEpicInsideTheFocusIsAContainerToo(t *testing.T) {
	sel := Select(
		[]beads.Record{
			bead("tevel-e1.sub", withIssueType("epic"), withNullLabels()),
			bead("tevel-e1.sub.1", withNullLabels()),
		},
		config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.sub", "tevel-e1.sub.1"}))},
	)

	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.sub.1"}) {
		t.Fatalf("candidates = %v, want [tevel-e1.sub.1]", got)
	}
}

func TestFocusCannotDispatchWorkThatStillNeedsASpec(t *testing.T) {
	reason := FocusVeto(
		ParseBead(bead("tevel-e1.1", withLabels("auto", "needs-spec"))),
		scope([]string{"tevel-e1.1"}),
	)

	if want := "awaiting a published specification (`needs-spec`)"; reason != want {
		t.Fatalf("FocusVeto() = %q, want %q", reason, want)
	}
}

func TestAnIgnoredMoleculeBeadIsNotTakenUnderFocusEither(t *testing.T) {
	sel := Select(
		[]beads.Record{bead("tevel-e1.1", withNullLabels())},
		config.DefaultSelection(),
		Options{IgnoreIDs: []string{"tevel-e1.1"}, Focuses: focusOn(scope([]string{"tevel-e1.1"}))},
	)

	if len(sel.Candidates) != 0 {
		t.Fatalf("candidates = %v, want none", candidateIDs(sel.Candidates))
	}
	if !strings.Contains(sel.Rejections[0].Reason, "ignore list") {
		t.Fatalf("rejection reason = %q, want it to mention the ignore list", sel.Rejections[0].Reason)
	}
}

// -- FocusVeto's exact scope, rule by rule -----------------------------------

// TestFocusVeto_EachRefusalAndEachWaiver walks FocusVeto's whole contract in
// one table: the three refusals with their exact wording, the ORDER they are
// tried in, and the parking decisions focus is supposed to waive. Exact
// strings on both sides, so a row fails whether the rule were DROPPED (a
// refusal becoming "") or OVER-APPLIED (a waiver acquiring a reason).
//
// The order is part of the contract, and a bead matching only ONE refusal
// cannot pin it — every single-refusal row passes under any permutation. The
// three DOUBLE-refusal rows at the end of the table are what constrain it:
// each names two rules and asserts which of the two wins.
func TestFocusVeto_EachRefusalAndEachWaiver(t *testing.T) {
	focus := scope([]string{
		"tevel-e1.1", "tevel-mol-abc.step", "tevel-e1.blocked", "tevel-e1.closed",
		"tevel-e1.needshuman", "tevel-e1.waiting", "tevel-e1.foreign", "tevel-e1.p4",
		"tevel-e1.bare", "tevel-e1.closedepic",
	})

	tests := []struct {
		name string
		raw  beads.Record
		want string
	}{
		// -- the three refusals --
		{
			name: "outside the subtree",
			raw:  bead("tevel-other", withLabels("auto"), withDomain("rust")),
			want: "not in the focused epic tevel-e1",
		},
		{
			name: "a molecule step inside the subtree",
			raw:  bead("tevel-mol-abc.step", withNullLabels()),
			want: moleculeStructuralReason,
		},
		{
			name: "the focused epic itself",
			raw:  bead("tevel-e1", withIssueType("epic"), withNullLabels()),
			want: epicStructuralReason + "; the focus is the unfinished work beneath it",
		},
		{
			name: "blocked inside the subtree",
			raw:  bead("tevel-e1.blocked", withNullLabels(), withStatus("blocked")),
			want: `status "blocked" — ` + UnfocusableStatuses["blocked"],
		},
		{
			name: "closed inside the subtree",
			raw:  bead("tevel-e1.closed", withNullLabels(), withStatus("closed")),
			want: `status "closed" — already finished`,
		},
		// -- the waivers: every one of these is TAKEN --
		{
			name: "parked with needs-human",
			raw:  bead("tevel-e1.needshuman", withLabels("auto", "needs-human")),
			want: "",
		},
		{
			name: "naming a foreign domain",
			raw:  bead("tevel-e1.foreign", withNullLabels(), withDomain("infra")),
			want: "",
		},
		{
			name: "a priority under any cutoff",
			raw:  bead("tevel-e1.p4", withNullLabels(), withPriority(4)),
			want: "",
		},
		{
			name: "carrying no auto label at all",
			raw:  bead("tevel-e1.bare", withNullLabels()),
			want: "",
		},
		// -- the order: three beads that match TWO refusals at once --
		{
			// structural BEFORE status: the reason is "is an epic", not
			// "status 'closed'".
			name: "a closed epic inside the subtree keeps the STRUCTURAL reason",
			raw:  bead("tevel-e1.closedepic", withIssueType("epic"), withNullLabels(), withStatus("closed")),
			want: epicStructuralReason + "; the focus is the unfinished work beneath it",
		},
		{
			// membership BEFORE structural: a molecule step nobody focused is
			// not this fleet's business to describe as a molecule step.
			name: "a molecule step OUTSIDE the subtree keeps the MEMBERSHIP reason",
			raw:  bead("tevel-mol-zzz.step", withNullLabels()),
			want: "not in the focused epic tevel-e1",
		},
		{
			// membership BEFORE status, stated DIRECTLY. The two rows above
			// already imply it — first-match-wins composes, so structural
			// before status plus membership before structural gives this by
			// transitivity — and MEASURED: no reordering of the three is
			// caught by this row alone. It earns its place by making the
			// failure name the rule that broke instead of a neighbouring one.
			name: "a closed bead OUTSIDE the subtree keeps the MEMBERSHIP reason",
			raw:  bead("tevel-closedoutsider", withNullLabels(), withStatus("closed")),
			want: "not in the focused epic tevel-e1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FocusVeto(ParseBead(tc.raw), focus); got != tc.want {
				t.Fatalf("FocusVeto() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFocusVeto_StatusIsTrimmedAndLowerCased covers the lookup key's shape:
// strings.ToLower(strings.TrimSpace(candidate.Status)). U+00A0 is whitespace to
// unicode.IsSpace, so a no-break-space-padded "closed" is still vetoed;
// U+001C is not, so a file-separator-prefixed one misses the map and is waived
// like any other unknown status. The reported reason keeps the RAW status,
// %q-quoted.
func TestFocusVeto_StatusIsTrimmedAndLowerCased(t *testing.T) {
	focus := scope([]string{"tevel-e1.1"})

	tests := []struct {
		name   string
		status string
		want   string
	}{
		{"plain", "closed", `status "closed" — already finished`},
		{"upper cased", "CLOSED", `status "CLOSED" — already finished`},
		{"padded with ordinary spaces", "  closed  ", `status "  closed  " — already finished`},
		// U+00A0 NO-BREAK SPACE: whitespace to unicode.IsSpace, but %q escapes
		// it (it is not strconv.IsPrint), so the reason shows the escape
		// rather than an invisible byte.
		{
			name:   "padded with no-break spaces",
			status: noBreakSpace + "closed" + noBreakSpace,
			want:   `status "\u00a0closed\u00a0" — already finished`,
		},
		// U+001C FILE SEPARATOR is not unicode.IsSpace: it is not trimmed, the
		// key misses the map, and the status is waived like any other.
		{
			name:   "prefixed with a file separator",
			status: fileSeparator + "closed",
			want:   "",
		},
		{"blocked, padded", " Blocked\n", `status " Blocked\n" — ` + UnfocusableStatuses["blocked"]},
		// Not unfocusable at all: focus waives every other status.
		{"in_progress is waived", "in_progress", ""},
		{"a status that merely contains closed", "not-closed", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := ParseBead(bead("tevel-e1.1", withNullLabels(), withStatus(tc.status)))
			if got := FocusVeto(c, focus); got != tc.want {
				t.Fatalf("FocusVeto(status=%q) = %q, want %q", tc.status, got, tc.want)
			}
		})
	}
}

// -- consent: a question, not a refusal --------------------------------------

// TestConsentIsAQuestionNotARefusal walks the consent gate's four states in
// one place: withheld, cleared by name, the state-label spelling, and — the
// ordering that matters — a bead that is BOTH parked
// behind consent and structurally refused, which must land in Rejections
// rather than being raised as a question nobody could usefully answer.
func TestConsentIsAQuestionNotARefusal(t *testing.T) {
	t.Run("a no-auto bead is withheld, not rejected", func(t *testing.T) {
		sel := Select(
			[]beads.Record{bead("tevel-e1.2", withLabels("auto", "no-auto"))},
			config.DefaultSelection(),
			Options{Focuses: focusOn(scope([]string{"tevel-e1.2"}))},
		)
		if got := candidateIDs(sel.NeedsConsent); !slices.Equal(got, []string{"tevel-e1.2"}) {
			t.Fatalf("needs consent = %v, want [tevel-e1.2]", got)
		}
		if len(sel.Rejections) != 0 || len(sel.Candidates) != 0 {
			t.Fatalf("rejections = %v, candidates = %v, want both empty",
				sel.Rejections, candidateIDs(sel.Candidates))
		}
	})

	t.Run("the same bead cleared by name is a candidate", func(t *testing.T) {
		sel := Select(
			[]beads.Record{bead("tevel-e1.2", withLabels("auto", "no-auto"))},
			config.DefaultSelection(),
			Options{Focuses: focusOn(scope([]string{"tevel-e1.2"}, withAllowed("tevel-e1.2")))},
		)
		if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.2"}) {
			t.Fatalf("candidates = %v, want [tevel-e1.2]", got)
		}
		if len(sel.NeedsConsent) != 0 {
			t.Fatalf("needs consent = %v, want none", candidateIDs(sel.NeedsConsent))
		}
	})

	t.Run("the state-label spelling behaves identically", func(t *testing.T) {
		for _, label := range []string{"no-auto", "policy:no-auto", "auto:no-auto", "NO-AUTO"} {
			c := ParseBead(bead("tevel-e1.2", withLabels(label)))
			if !scope([]string{"tevel-e1.2"}).NeedsConsent(c) {
				t.Errorf("NeedsConsent(labels=[%q]) = false, want true", label)
			}
		}
	})

	t.Run("a bead the veto already refused is never raised as a question", func(t *testing.T) {
		// A molecule step carrying `no-auto`: the veto runs FIRST, so this is
		// a rejection. Asking somebody to clear a step another pane owns would
		// be asking them to authorise something that still would not happen.
		sel := Select(
			[]beads.Record{bead("tevel-mol-abc.step", withLabels("no-auto"))},
			config.DefaultSelection(),
			Options{Focuses: focusOn(scope([]string{"tevel-mol-abc.step"}))},
		)
		if len(sel.NeedsConsent) != 0 {
			t.Fatalf("needs consent = %v, want none", candidateIDs(sel.NeedsConsent))
		}
		if len(sel.Rejections) != 1 || sel.Rejections[0].Reason != moleculeStructuralReason {
			t.Fatalf("rejections = %v, want the single molecule structural reason", sel.Rejections)
		}
	})

	t.Run("taken beats consent too", func(t *testing.T) {
		sel := Select(
			[]beads.Record{bead("tevel-e1.2", withLabels("no-auto"))},
			config.DefaultSelection(),
			Options{ExcludeIDs: []string{"tevel-e1.2"}, Focuses: focusOn(scope([]string{"tevel-e1.2"}))},
		)
		if len(sel.NeedsConsent) != 0 {
			t.Fatalf("needs consent = %v, want none", candidateIDs(sel.NeedsConsent))
		}
		if len(sel.Rejections) != 1 || sel.Rejections[0].Reason != "already has a run" {
			t.Fatalf("rejections = %v, want a single already-has-a-run", sel.Rejections)
		}
	})
}

// -- ordering: the plain rank, no band ---------------------------------------

// TestFocusedOrderingIsThePlainRankWithNoBand pins that BOTH output lists come
// out in the priority/age/id order, and that no candidate is ever Promoted
// under focus.
//
// The two assertions cover different things, and the ORDER assertion is NOT
// what pins "no band" — do not read it as though it were. Every bead below is
// a child of tevel-e1, an epic the unfocused pass would have admitted, so a
// focused pass that reused the promotion machinery would promote all of them
// UNIFORMLY. MEASURED on this exact batch: the unfocused pass returns every
// child with Promoted true, in the identical order
// [p0 p1old p1tie p1new p4] — a band shared by every non-p0 member leaves
// priority still doing the ordering, so the order never moves. The Promoted
// sweep at the end is therefore the only assertion here that fails if focus
// ever promotes; deleting it would leave that rule untested.
//
// What the order assertion covers is the rank itself, on both output lists:
// priority (p0 before p1 before p4), then age (p1old before p1new), then id
// (p1old before p1tie).
func TestFocusedOrderingIsThePlainRankWithNoBand(t *testing.T) {
	members := []string{
		"tevel-e1.p4", "tevel-e1.p0", "tevel-e1.p1old", "tevel-e1.p1new", "tevel-e1.p1tie",
		"tevel-e1.w4", "tevel-e1.w0", "tevel-e1.w2",
	}
	child := func(id string, priority int, createdAt string, labels ...beadOpt) beads.Record {
		opts := append([]beadOpt{
			withPriority(priority), withCreatedAt(createdAt), withParent("tevel-e1"),
		}, labels...)
		return bead(id, opts...)
	}

	sel := Select(
		[]beads.Record{
			// The epic itself, fully admissible under the ordinary rules.
			bead("tevel-e1", withIssueType("epic"), withLabels("auto")),
			child("tevel-e1.p4", 4, "2026-01-01", withNullLabels()),
			// Same priority, different ages — age breaks the tie.
			child("tevel-e1.p1new", 1, "2026-02-01", withNullLabels()),
			child("tevel-e1.p1old", 1, "2026-01-01", withNullLabels()),
			// Same priority AND same age as p1old — the id breaks that tie.
			child("tevel-e1.p1tie", 1, "2026-01-01", withNullLabels()),
			child("tevel-e1.p0", 0, "2026-03-01", withNullLabels()),
			// The withheld half, deliberately in a scrambled order.
			child("tevel-e1.w4", 4, "2026-01-01", withLabels("no-auto")),
			child("tevel-e1.w0", 0, "2026-01-01", withLabels("no-auto")),
			child("tevel-e1.w2", 2, "2026-01-01", withLabels("no-auto")),
		},
		config.DefaultSelection(),
		Options{Focuses: focusOn(scope(members))},
	)

	wantCandidates := []string{
		"tevel-e1.p0", "tevel-e1.p1old", "tevel-e1.p1tie", "tevel-e1.p1new", "tevel-e1.p4",
	}
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, wantCandidates) {
		t.Fatalf("candidates = %v, want %v", got, wantCandidates)
	}
	wantWithheld := []string{"tevel-e1.w0", "tevel-e1.w2", "tevel-e1.w4"}
	if got := candidateIDs(sel.NeedsConsent); !slices.Equal(got, wantWithheld) {
		t.Fatalf("needs consent = %v, want %v", got, wantWithheld)
	}
	for _, c := range append(append([]Candidate{}, sel.Candidates...), sel.NeedsConsent...) {
		if c.Promoted {
			t.Errorf("%s came back Promoted; focus has no promotion band", c.BeadID)
		}
	}
}

// -- Select under focus, pinned per corpus row -------------------------------

// -- a deploy bead under focus -----------------------------------------------

func TestFocusVetoDoesNotRefuseADeployBead(t *testing.T) {
	sc := scope([]string{"tevel-e1.1"})
	if got := FocusVeto(ParseBead(bead("tevel-e1.1", withLabels("deploy"))), sc); got != "" {
		t.Fatalf("FocusVeto() = %q, want none", got)
	}
}

func TestAFocusedDeployBeadIsACandidate(t *testing.T) {
	sel := Select([]beads.Record{bead("tevel-e1.1", withLabels("deploy"))}, config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.1"}))})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("candidates=%v rejections=%+v, want tevel-e1.1", got, sel.Rejections)
	}
}

func TestAFocusedNoAutoDeployBeadNeedsConsent(t *testing.T) {
	d := bead("tevel-e1.1", withLabels("deploy", "no-auto"))
	sel := Select([]beads.Record{d}, config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.1"}))})
	if len(sel.Candidates) != 0 || !slices.Equal(candidateIDs(sel.NeedsConsent), []string{"tevel-e1.1"}) {
		t.Fatalf("candidates=%v consent=%v, want consent only", candidateIDs(sel.Candidates), candidateIDs(sel.NeedsConsent))
	}
	sel = Select([]beads.Record{d}, config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.1"}, withAllowed("tevel-e1.1")))})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) || len(sel.NeedsConsent) != 0 {
		t.Fatalf("allowed: candidates=%v consent=%v, want candidate", got, candidateIDs(sel.NeedsConsent))
	}
}

func TestFocusSkipsAnOwnedDeployBead(t *testing.T) {
	d := ownedBy(bead("tevel-e1.1", withLabels("deploy", "no-auto")), "tevel-run1")
	focus := focusOn(scope([]string{"tevel-e1.1"}, withAllowed("tevel-e1.1")))
	sel := Select([]beads.Record{d}, config.DefaultSelection(),
		Options{Focuses: focus, ExcludeIDs: []string{"tevel-run1"}})
	if len(sel.Candidates) != 0 || len(sel.NeedsConsent) != 0 {
		t.Fatalf("candidates=%v consent=%v, want none", candidateIDs(sel.Candidates), candidateIDs(sel.NeedsConsent))
	}
	if len(sel.Rejections) != 1 || sel.Rejections[0].Reason != "deploy bead owned by active run tevel-run1" {
		t.Fatalf("rejections = %+v, want one owned rejection", sel.Rejections)
	}
	// fixture honesty: the owner absent, the same bead is a candidate.
	sel = Select([]beads.Record{d}, config.DefaultSelection(), Options{Focuses: focus})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("twin candidates = %v, want tevel-e1.1", got)
	}
}

func TestFocusOwnedSkipRunsAheadOfConsent(t *testing.T) {
	d := ownedBy(bead("tevel-e1.1", withLabels("deploy", "no-auto")), "tevel-run1")
	focus := focusOn(scope([]string{"tevel-e1.1"})) // no withAllowed: consent unsatisfied
	sel := Select([]beads.Record{d}, config.DefaultSelection(),
		Options{Focuses: focus, ExcludeIDs: []string{"tevel-run1"}})
	if len(sel.Candidates) != 0 || len(sel.NeedsConsent) != 0 {
		t.Fatalf("candidates=%v consent=%v, want none", candidateIDs(sel.Candidates), candidateIDs(sel.NeedsConsent))
	}
	if len(sel.Rejections) != 1 || sel.Rejections[0].Reason != "deploy bead owned by active run tevel-run1" {
		t.Fatalf("rejections = %+v, want one owned rejection", sel.Rejections)
	}
	// twin: owner absent, the same bead is held for consent.
	sel = Select([]beads.Record{d}, config.DefaultSelection(), Options{Focuses: focus})
	if len(sel.Candidates) != 0 || !slices.Equal(candidateIDs(sel.NeedsConsent), []string{"tevel-e1.1"}) {
		t.Fatalf("twin: candidates=%v consent=%v, want consent only", candidateIDs(sel.Candidates), candidateIDs(sel.NeedsConsent))
	}
}

func TestFocusOwnershipOnlyAppliesToDeployBeads(t *testing.T) {
	d := ownedBy(bead("tevel-e1.1", withLabels()), "tevel-run1")
	sel := Select([]beads.Record{d}, config.DefaultSelection(),
		Options{Focuses: focusOn(scope([]string{"tevel-e1.1"})), ExcludeIDs: []string{"tevel-run1"}})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.1"}) {
		t.Fatalf("candidates = %v, want tevel-e1.1", got)
	}
}

// -- a set of drains ---------------------------------------------------------

func TestSelectFocusedInterleavesDrains(t *testing.T) {
	batch := []beads.Record{
		bead("b3", withPriority(3)), bead("a2", withPriority(2)), bead("b1", withPriority(1)),
		bead("a3", withPriority(3)), bead("stray", withPriority(1)), bead("a1", withPriority(1)),
		bead("b2", withPriority(2)),
	}
	a := scope([]string{"a1", "a2", "a3"}, withEpic("tevel-ea"))
	b := scope([]string{"b1", "b2", "b3"}, withEpic("tevel-eb"))

	got := selectFocused(parseBeads(batch), []FocusScope{a, b}, set(), set())
	if want := []string{"a1", "b1", "a2", "b2", "a3", "b3"}; !slices.Equal(candidateIDs(got.Candidates), want) {
		t.Fatalf("candidates = %v, want %v", candidateIDs(got.Candidates), want)
	}
	for _, c := range got.Candidates {
		want := "tevel-ea"
		if strings.HasPrefix(c.BeadID, "b") {
			want = "tevel-eb"
		}
		if c.FocusEpic != want {
			t.Errorf("%s FocusEpic = %q, want %q", c.BeadID, c.FocusEpic, want)
		}
	}
	wantReject := Rejection{"stray", "not in any focused epic (tevel-ea, tevel-eb)"}
	if !slices.Contains(got.Rejections, wantReject) {
		t.Fatalf("rejections = %+v, want %+v", got.Rejections, wantReject)
	}

	single := selectFocused(parseBeads(batch), []FocusScope{a}, set(), set())
	wantSingle := Rejection{"stray", "not in the focused epic tevel-ea"}
	if !slices.Contains(single.Rejections, wantSingle) {
		t.Fatalf("single-scope rejections = %+v, want %+v", single.Rejections, wantSingle)
	}

	uneven := selectFocused(
		parseBeads([]beads.Record{bead("b1", withPriority(1)), bead("a3", withPriority(3)),
			bead("a1", withPriority(1)), bead("a2", withPriority(2))}),
		[]FocusScope{a, scope([]string{"b1"}, withEpic("tevel-eb"))}, set(), set())
	if want := []string{"a1", "b1", "a2", "a3"}; !slices.Equal(candidateIDs(uneven.Candidates), want) {
		t.Fatalf("uneven candidates = %v, want %v", candidateIDs(uneven.Candidates), want)
	}
}

func TestSelectFocusedConsentIsPerDrain(t *testing.T) {
	batch := []beads.Record{
		bead("a-na", withLabels("no-auto")), bead("b-na", withLabels("no-auto")), bead("b1"),
	}
	a := scope([]string{"a-na"}, withEpic("tevel-ea"))
	b := scope([]string{"b-na", "b1"}, withEpic("tevel-eb"), withAllowed("b-na"))

	got := selectFocused(parseBeads(batch), []FocusScope{a, b}, set(), set())
	if len(got.NeedsConsent) != 1 || got.NeedsConsent[0].BeadID != "a-na" ||
		got.NeedsConsent[0].FocusEpic != "tevel-ea" {
		t.Fatalf("NeedsConsent = %+v, want a-na under tevel-ea", got.NeedsConsent)
	}
	if want := []string{"b-na", "b1"}; !slices.Equal(candidateIDs(got.Candidates), want) {
		t.Fatalf("candidates = %v, want %v", candidateIDs(got.Candidates), want)
	}
	for _, c := range got.Candidates {
		if c.FocusEpic != "tevel-eb" {
			t.Errorf("%s FocusEpic = %q, want tevel-eb", c.BeadID, c.FocusEpic)
		}
	}

	b2 := scope([]string{"b-na", "b1"}, withEpic("tevel-eb"), withAllowed("b-na", "a-na"))
	got = selectFocused(parseBeads(batch), []FocusScope{a, b2}, set(), set())
	if len(got.NeedsConsent) != 1 || got.NeedsConsent[0].BeadID != "a-na" ||
		got.NeedsConsent[0].FocusEpic != "tevel-ea" {
		t.Fatalf("second case NeedsConsent = %+v, want a-na under tevel-ea", got.NeedsConsent)
	}
}

func TestSelectFocusedRoundRobinIsNotAGlobalSort(t *testing.T) {
	batch := []beads.Record{
		bead("b3", withPriority(6)), bead("a2", withPriority(2)), bead("b1", withPriority(4)),
		bead("a3", withPriority(3)), bead("a1", withPriority(1)), bead("b2", withPriority(5)),
	}
	a := scope([]string{"a1", "a2", "a3"}, withEpic("tevel-ea"))
	b := scope([]string{"b1", "b2", "b3"}, withEpic("tevel-eb"))

	got := selectFocused(parseBeads(batch), []FocusScope{a, b}, set(), set())
	if want := []string{"a1", "b1", "a2", "b2", "a3", "b3"}; !slices.Equal(candidateIDs(got.Candidates), want) {
		t.Fatalf("candidates = %v, want %v", candidateIDs(got.Candidates), want)
	}
}

func TestSelectFocusedABeadBelongsToTheFirstScopeContainingIt(t *testing.T) {
	a := scope([]string{"shared"}, withEpic("tevel-ea"))
	b := scope([]string{"shared"}, withEpic("tevel-eb"))

	got := selectFocused(parseBeads([]beads.Record{bead("shared")}), []FocusScope{a, b}, set(), set())
	if len(got.Candidates) != 1 || got.Candidates[0].FocusEpic != "tevel-ea" {
		t.Fatalf("candidates = %+v, want shared under tevel-ea", got.Candidates)
	}

	// Consent is judged against the owning drain's Allowed only.
	b = scope([]string{"shared"}, withEpic("tevel-eb"), withAllowed("shared"))
	got = selectFocused(
		parseBeads([]beads.Record{bead("shared", withLabels("no-auto"))}), []FocusScope{a, b}, set(), set())
	if len(got.Candidates) != 0 || len(got.NeedsConsent) != 1 ||
		got.NeedsConsent[0].BeadID != "shared" || got.NeedsConsent[0].FocusEpic != "tevel-ea" {
		t.Fatalf("got candidates %+v, needs consent %+v; want shared withheld under tevel-ea",
			got.Candidates, got.NeedsConsent)
	}
}

func TestSelectFocusedNeedsConsentIsGroupedByScopeThenRanked(t *testing.T) {
	batch := []beads.Record{
		bead("b-hi", withPriority(1), withLabels("no-auto")),
		bead("a-lo", withPriority(4), withLabels("no-auto")),
		bead("a-hi", withPriority(2), withLabels("no-auto")),
		bead("b-lo", withPriority(3), withLabels("no-auto")),
	}
	a := scope([]string{"a-lo", "a-hi"}, withEpic("tevel-ea"))
	b := scope([]string{"b-hi", "b-lo"}, withEpic("tevel-eb"))

	got := selectFocused(parseBeads(batch), []FocusScope{a, b}, set(), set())
	if want := []string{"a-hi", "a-lo", "b-hi", "b-lo"}; !slices.Equal(candidateIDs(got.NeedsConsent), want) {
		t.Fatalf("NeedsConsent = %v, want %v", candidateIDs(got.NeedsConsent), want)
	}
}

func TestSelectFocusedTakenAndIgnoredApplyAcrossScopes(t *testing.T) {
	batch := []beads.Record{bead("a1"), bead("b1"), bead("b2")}
	a := scope([]string{"a1"}, withEpic("tevel-ea"))
	b := scope([]string{"b1", "b2"}, withEpic("tevel-eb"))

	got := selectFocused(parseBeads(batch), []FocusScope{a, b}, set("a1"), set("b1"))
	if want := []string{"b2"}; !slices.Equal(candidateIDs(got.Candidates), want) {
		t.Fatalf("candidates = %v, want %v", candidateIDs(got.Candidates), want)
	}
	wantTaken := Rejection{"a1", "already has a run"}
	if !slices.Contains(got.Rejections, wantTaken) {
		t.Fatalf("rejections = %+v, want %+v", got.Rejections, wantTaken)
	}
	if len(got.Rejections) != 2 {
		t.Fatalf("rejections = %+v, want taken and ignored", got.Rejections)
	}
}

func TestFocusPostMergeWithheldUntilIntegratedAndTargetsDefaultBranch(t *testing.T) {
	batch := []beads.Record{
		bead("tevel-e1.pre", withNullLabels()),
		bead("tevel-e1.pm", withLabels("post-merge")),
		bead("tevel-e1.pm-noauto", withLabels("post-merge", "no-auto")),
	}
	sc := scope([]string{"tevel-e1.pre", "tevel-e1.pm", "tevel-e1.pm-noauto"})
	sc.PostMerge = set("tevel-e1.pm", "tevel-e1.pm-noauto")

	// Before integration: pre-merge is admitted (TargetDefaultBranch=false),
	// post-merge beads (including no-auto) are withheld by FocusVeto rather
	// than admitted or prematurely raised as consent questions.
	before := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(sc)})
	if got := candidateIDs(before.Candidates); !slices.Equal(got, []string{"tevel-e1.pre"}) {
		t.Fatalf("before integration candidates = %v, want [tevel-e1.pre]", got)
	}
	if before.Candidates[0].TargetDefaultBranch {
		t.Fatalf("before integration TargetDefaultBranch = true, want false")
	}
	if len(before.NeedsConsent) != 0 {
		t.Fatalf("before integration NeedsConsent = %v, want none", candidateIDs(before.NeedsConsent))
	}
	wantReason := "waiting for epic integration merge before post-merge work"
	if !slices.Contains(before.Rejections, Rejection{"tevel-e1.pm", wantReason}) ||
		!slices.Contains(before.Rejections, Rejection{"tevel-e1.pm-noauto", wantReason}) {
		t.Fatalf("before integration rejections = %+v, want post-merge withhold reason", before.Rejections)
	}

	// After integration: post-merge unlocks and every candidate in the scope
	// carries TargetDefaultBranch = true.
	sc.Integrated = true
	after := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(sc)})
	if got := candidateIDs(after.Candidates); !slices.Equal(got, []string{"tevel-e1.pm", "tevel-e1.pre"}) {
		t.Fatalf("after integration candidates = %v, want [tevel-e1.pm tevel-e1.pre]", got)
	}
	for _, c := range after.Candidates {
		if !c.TargetDefaultBranch {
			t.Errorf("after integration %s TargetDefaultBranch = false, want true", c.BeadID)
		}
	}
	if got := candidateIDs(after.NeedsConsent); !slices.Equal(got, []string{"tevel-e1.pm-noauto"}) {
		t.Fatalf("after integration NeedsConsent = %v, want [tevel-e1.pm-noauto]", got)
	}
	if !after.NeedsConsent[0].TargetDefaultBranch {
		t.Errorf("after integration NeedsConsent[0].TargetDefaultBranch = false, want true")
	}
}

func TestCeilingPullsInPreMergeBlockerOfPostMergeBead(t *testing.T) {
	// Under a P1 ceiling, post-merge P1 bead is blocked by pre-merge P3 bead:
	// blocker pull-in admits the pre-merge blocker while the post-merge bead
	// stays withheld until Integrated is true.
	unfinished := []beads.Record{
		epicBead("tevel-e1", ""),
		taskBead("tevel-e1.pre", "tevel-e1", withPriority(3), withNullLabels()),
		withListDeps(taskBead("tevel-e1.pm", "tevel-e1", withPriority(1), withLabels("post-merge")), "tevel-e1.pre"),
	}
	subtree := beads.SubtreeOf(unfinished, "tevel-e1")
	edges := beads.BlockingEdges(unfinished)
	plan := PlanCeiling("tevel-e1", 1, subtree, unfinished, edges, nil)
	sc := CeilingScope("tevel-e1", 1, plan, subtree, nil)
	sc.PostMerge = PostMergeSet("tevel-e1", unfinished)

	sel := Select(unfinished[1:], config.DefaultSelection(), Options{Focuses: focusOn(sc)})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-e1.pre"}) {
		t.Fatalf("candidates = %v, want [tevel-e1.pre]", got)
	}
	if sel.Candidates[0].Priority != 1 {
		t.Errorf("pulled-in blocker Priority = %d, want 1", sel.Candidates[0].Priority)
	}
}
