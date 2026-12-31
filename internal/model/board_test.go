package model

// Board's derived views (the Store cases belong to internal/store).
//
// EVERY RunState HERE IS A STRUCT LITERAL, never a Replay of events. That
// makes these tests fail for one reason — a Board view — rather than for a fold
// bug.

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// boardRuns builds Board.Runs by keying each run under its own RunID; every
// list view below must come back in ascending map-key order (the keys are
// run ids in production).
func boardRuns(runs ...RunState) map[string]RunState {
	byID := map[string]RunState{}
	for _, run := range runs {
		byID[run.RunID] = run
	}
	return byID
}

// sortedRunKeys is the keys of a Board's Runs, ascending, as a non-nil slice.
func sortedRunKeys(b Board) []string {
	return append([]string{}, slices.Sorted(maps.Keys(b.Runs))...)
}

// boardRunIDs projects a view's result down to the run ids it reported, in order.
func boardRunIDs(runs []RunState) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.RunID)
	}
	return ids
}

// -- disjoint views -----------------------------------------------------------

// TestActiveReapableAndLostAreDisjointViews pins that the active, reapable and
// lost views are disjoint.
//
// The last two runs are what makes each view's GATE visible rather than only
// its flag:
//
//   - a QUEUED run, so Active is separated from Unfinished. Every other run in
//     this file's Active assertions is claimed or running, i.e. active AND
//     unfinished — so `Active() == Unfinished()` satisfies them all, and only a
//     run that is unfinished WITHOUT being active can tell the two apart.
//   - an ARCHIVED run carrying Lost, so Lost's `active &&` gate is measured. A
//     live lost run alone would leave a gate-less `r.Lost` passing.
//
// Both are pinned here directly as well as by the views golden below.
func TestActiveReapableAndLostAreDisjointViews(t *testing.T) {
	pane := "terminal_11"
	running := RunState{RunID: "tevel-a1", Lifecycle: LifecycleRunning, PaneID: &pane}
	lost := RunState{RunID: "tevel-b2", Lifecycle: LifecycleRunning, PaneID: &pane, Lost: true}
	finished := RunState{
		RunID:      "tevel-c3",
		Lifecycle:  LifecycleRunning,
		PaneID:     &pane,
		PR:         &PullRequest{Number: 1, State: PrMerged, CI: CiUnknown},
		BeadClosed: true,
	}
	queued := RunState{RunID: "tevel-d4", Lifecycle: LifecycleQueued}
	archivedAndLost := RunState{
		RunID:       "tevel-e5",
		Lifecycle:   LifecycleArchived,
		ArchivePath: "/archive/e5",
		BeadClosed:  true,
		Lost:        true,
	}
	current := Board{Runs: boardRuns(running, lost, finished, queued, archivedAndLost)}

	if got, want := boardRunIDs(current.Active()), []string{"tevel-a1", "tevel-b2", "tevel-c3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Active() = %v, want %v", got, want)
	}
	if got, want := boardRunIDs(current.Unfinished()), []string{"tevel-a1", "tevel-b2", "tevel-c3", "tevel-d4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Unfinished() = %v, want %v — it must be WIDER than Active(), by exactly the queued run", got, want)
	}
	if got, want := boardRunIDs(current.Lost()), []string{"tevel-b2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Lost() = %v, want %v", got, want)
	}
	if got, want := boardRunIDs(current.Reapable()), []string{"tevel-c3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Reapable() = %v, want %v", got, want)
	}
}

// -- for_domain ---------------------------------------------------------------

// TestForDomainKeepsOnlyThatDomainsRuns: ForDomain keeps only that domain's
// runs, an empty domain returns the whole board, and an unmatched domain returns
// no runs.
func TestForDomainKeepsOnlyThatDomainsRuns(t *testing.T) {
	current := Board{Runs: boardRuns(
		RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Domain: "rust"},
		RunState{RunID: "tevel-b2", Lifecycle: LifecycleClaimed, Domain: "infra"},
		RunState{RunID: "tevel-c3", Lifecycle: LifecycleClaimed},
	)}

	for _, tc := range []struct {
		domain string
		want   []string
	}{
		{"rust", []string{"tevel-a1"}},
		// An un-scoped scheduler owns everything, so "" narrows nothing.
		{"", []string{"tevel-a1", "tevel-b2", "tevel-c3"}},
		{"nobody", []string{}},
	} {
		if got := sortedRunKeys(current.ForDomain(tc.domain)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ForDomain(%q).Runs (sorted keys) = %v, want %v", tc.domain, got, tc.want)
		}
	}
}

// TestForDomainKeysTheNarrowedBoardByTheSourcesKeyNotTheRunID pins the other
// half of the key/id split TestPendingQuestionsReportsTheRunsOwnIDNotItsKey
// pins — and it is the OPPOSITE answer, which is why one test cannot cover
// both. The narrowed map keeps the SOURCE'S KEY, while PendingQuestions reports
// the run's own RunID. Every other Board here keys each run under its own id, so a
// ForDomain that re-keyed by RunID would agree with all of them.
func TestForDomainKeysTheNarrowedBoardByTheSourcesKeyNotTheRunID(t *testing.T) {
	runs := map[string]RunState{}
	runs["KEY-z"] = RunState{RunID: "tevel-z9", Lifecycle: LifecycleClaimed, Domain: "rust"}
	current := Board{Runs: runs}

	if got, want := sortedRunKeys(current.ForDomain("rust")), []string{"KEY-z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ForDomain(\"rust\").Runs (sorted keys) = %v, want %v", got, want)
	}
}

// TestForDomainDoesNotDisturbTheBoardItNarrowed is the guard for the hazard
// of a shared map: a Board copy shares its Runs map with the receiver, so
// a ForDomain that filtered in place — or that wrote into the copy's Runs
// instead of assigning a fresh map over it — would silently shorten the
// original.
//
// Go's compiler will not catch that, so it is asserted rather than assumed.
func TestForDomainDoesNotDisturbTheBoardItNarrowed(t *testing.T) {
	current := Board{Runs: boardRuns(
		RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Domain: "rust"},
		RunState{RunID: "tevel-b2", Lifecycle: LifecycleClaimed, Domain: "infra"},
	)}

	narrowed := current.ForDomain("rust")
	if got, want := sortedRunKeys(narrowed), []string{"tevel-a1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ForDomain(\"rust\").Runs (sorted keys) = %v, want %v", got, want)
	}
	if got, want := sortedRunKeys(current), []string{"tevel-a1", "tevel-b2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the narrowed board disturbed its source: Runs.Keys() = %v, want %v", got, want)
	}

	// And the reverse direction: writing into the narrowed board must not add a
	// run to the board it came from.
	narrowed.Runs["tevel-z9"] = RunState{RunID: "tevel-z9"}
	if func() bool { _, ok := current.Runs["tevel-z9"]; return ok }() {
		t.Error("a Set on the narrowed board's Runs reached the source board's Runs")
	}
}

// TestForDomainNarrowsRunsAndCarriesEveryOtherFieldWhateverItIs is a
// REFLECTION TEST, which is the whole point of it.
//
// It walks the struct's fields rather than a hand-written list so that it covers a field NOBODY HAS WRITTEN YET — which is the actual
// risk, because narrowing used to be a full reconstruction and a shared fact
// left off that call would default away with no error at all. For BeadAttempts
// that failure is silent as well: a dropped tally reads as zero, every death is
// attempt 1 forever, and the circuit breaker never fires. It uses
// reflect.VisibleFields; a hand-written field list here would be a second copy
// that can drift.
func TestForDomainNarrowsRunsAndCarriesEveryOtherFieldWhateverItIs(t *testing.T) {
	healths := map[string]SchedulerHealth{}
	healths["rust"] = SchedulerHealth{FailingSince: "2026-07-28T12:00:00Z", Error: "bd is down"}
	attempts := map[string]BeadAttempts{}
	attempts["tevel-x"] = BeadAttempts{Bead: "tevel-x", Count: 2}
	fetches := map[string]string{}
	fetches["agentic"] = "2026-07-28T11:55:00Z"
	populated := Board{
		DeployAuth:         &DeployAuth{GrantID: "g1", NoExpiry: true},
		RetiredMolecules:   []RetiredMolecule{{Root: "mol-old", Bead: "b"}},
		Runs:               boardRuns(RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Domain: "rust"}),
		SchedulerQuestions: []Question{{ID: "s1", Text: "keep going?", Actor: events.ActorScheduler}},
		IgnoredBeads:       []string{"tevel-mol-tdbe"},
		SchedulerHealth:    SchedulerHealth{FailingSince: "2026-07-28T12:00:00Z", Error: "bd is down"},
		Healths:            healths,
		BeadAttempts:       attempts,
		Focuses:            []Focus{{Epic: "tevel-4rr", SetBy: "aaron"}},
		EpicCloseouts:      map[string]EpicCloseout{"tevel-4rr": {Epic: "tevel-4rr", Stage: CloseoutPROpen}},
		Pauses:             []Pause{{Domain: "infra", SetBy: "aaron"}},
		ResearchRequests:   []ResearchRequest{{Bead: "tevel-r1", Domain: "infra", RequestedBy: "aaron"}},
		Fetches:            fetches,
		MainSync:           &MainSyncState{Active: true, PaneID: "terminal_9"},
	}

	shared := make([]string, 0, reflect.TypeOf(Board{}).NumField())
	for _, field := range reflect.VisibleFields(reflect.TypeOf(Board{})) {
		if field.IsExported() && field.Name != "Runs" {
			shared = append(shared, field.Name)
		}
	}
	if len(shared) == 0 {
		t.Fatal("if Board ever loses every shared field, this test is vacuous")
	}

	zero, filled := reflect.ValueOf(Board{}), reflect.ValueOf(populated)
	for _, name := range shared {
		if reflect.DeepEqual(filled.FieldByName(name).Interface(), zero.FieldByName(name).Interface()) {
			t.Errorf("%s must be set to a non-default here or the carry-through proves nothing", name)
		}
	}

	narrowed := populated.ForDomain("rust")

	if got, want := sortedRunKeys(narrowed), []string{"tevel-a1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("narrowed.Runs (sorted keys) = %v, want %v", got, want)
	}
	narrowedValue := reflect.ValueOf(narrowed)
	for _, name := range shared {
		got := narrowedValue.FieldByName(name).Interface()
		want := filled.FieldByName(name).Interface()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ForDomain dropped or altered %s: got %+v, want %+v", name, got, want)
		}
	}
	if n := len(populated.ForDomain("infra").Runs); n != 0 {
		t.Errorf("ForDomain(\"infra\").Runs length = %d, want 0", n)
	}
}

// -- the by-key reads ---------------------------------------------------------

// TestAttemptsForAndArchivesForDefaultToEmptyWhenTheBeadHasNoEntry also covers
// the entry-with-no-archives case: a Go BeadAttempts leaves Archives nil.
func TestAttemptsForAndArchivesForDefaultToEmptyWhenTheBeadHasNoEntry(t *testing.T) {
	attempts := map[string]BeadAttempts{}
	attempts["tevel-y"] = BeadAttempts{Bead: "tevel-y", Count: 4}
	current := Board{BeadAttempts: attempts}

	if got := current.AttemptsFor("tevel-nope"); got != 0 {
		t.Errorf("AttemptsFor(\"tevel-nope\") = %d, want 0", got)
	}
	for _, bead := range []string{"tevel-nope", "tevel-y"} {
		got := current.ArchivesFor(bead)
		if got == nil {
			t.Errorf("ArchivesFor(%q) returned nil; every slice view must be non-nil", bead)
		}
		if len(got) != 0 {
			t.Errorf("ArchivesFor(%q) = %v, want empty", bead, got)
		}
	}
	if got := current.AttemptsFor("tevel-y"); got != 4 {
		t.Errorf("AttemptsFor(\"tevel-y\") = %d, want 4", got)
	}
}

// -- the folding seam ---------------------------------------------------------

// TestOnlyForDomainFoldsItsDomainArgument is the three-site fold check
// stated as literal expectations; the views golden below pins the same seam as
// current output, and this table is what says which answer is the intended one.
//
// The three sites and their DIFFERENT answers, which is the whole hazard:
//
//   - ForDomain folds, via RunState.OwnedBy — trim and lower-case on BOTH
//     sides (strings.TrimSpace + strings.ToLower, see OwnedBy).
//   - HealthFor and FetchedAtFor fold NOTHING: the key is compared byte for
//     byte. A fold added to either
//     would make a domain answer with a neighbour's episode or a neighbour's
//     clock — silently, and only for the domains whose spelling differs.
//
// Every map here is therefore keyed under a spelling a fold would CHANGE, and
// every row is probed with a spelling that separates a folded lookup from a byte-for-byte
// one, in both directions:
//
//	" RUST "   the stored spelling — the by-key reads HIT, a folded lookup misses
//	"rust"     the folded spelling — the by-key reads MISS, a folded lookup hits
//	"\u00a0\u00a0" TrimSpace removes NBSP, so this row is a wanted domain of ""
//	           at ForDomain — an UN-SCOPED scheduler, which owns the whole
//	           board — while the by-key reads still hit (no fold). A ForDomain
//	           that did not trim would hunt for a domain spelled with two NBSPs
//	           and narrow to nothing.
//	"\x1c\x1c" U+001C is not whitespace to TrimSpace, so it stays a real
//	           (unowned) domain: ForDomain narrows to nothing and the by-key
//	           reads miss.
//	""         the un-scoped row, and NOT the redundant one it looks like: it is
//	           the row that catches a by-key read folding BOTH SIDES (the stored
//	           key as well as the query), which the first row cannot, since such
//	           a read still hits under the stored spelling. Under a both-sides
//	           fold "\u00a0\u00a0" folds to "" and this row answers with that
//	           entry's clock instead of the default.
//
// The run spelled "\u00a0rust\u00a0" is the second half of that: ForDomain must
// return it for "rust" and " RUST " alike, which a fold that did not trim cannot do.
// Board itself imports neither strings nor unicode — it cannot re-derive a
// fold, only delegate one — and this table is what notices if that changes.
func TestOnlyForDomainFoldsItsDomainArgument(t *testing.T) {
	casedEpisode := SchedulerHealth{FailingSince: "2026-07-28T12:00:00Z", Error: `filed under " RUST "`}
	separatorEpisode := SchedulerHealth{FailingSince: "2026-07-28T11:00:00Z", Error: `filed under "\u00a0\u00a0"`}
	healths := map[string]SchedulerHealth{}
	healths[" RUST "] = casedEpisode
	healths["\u00a0\u00a0"] = separatorEpisode
	fetches := map[string]string{}
	fetches[" RUST "] = "2026-07-28T11:55:00Z"
	fetches["\u00a0\u00a0"] = "2026-07-28T11:59:00Z"
	current := Board{
		Runs: boardRuns(
			RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Domain: "rust"},
			RunState{RunID: "tevel-b2", Lifecycle: LifecycleClaimed, Domain: "\u00a0rust\u00a0"},
			RunState{RunID: "tevel-c3", Lifecycle: LifecycleClaimed, Domain: "infra"},
		),
		Healths: healths,
		Fetches: fetches,
	}

	for _, tc := range []struct {
		name      string
		domain    string
		fetchedAt string
		health    SchedulerHealth
		ownedByIt []string
	}{
		{
			name: "the stored spelling", domain: " RUST ",
			fetchedAt: "2026-07-28T11:55:00Z", health: casedEpisode,
			ownedByIt: []string{"tevel-a1", "tevel-b2"},
		},
		{
			name: "the folded spelling", domain: "rust",
			fetchedAt: "", health: SchedulerHealth{},
			ownedByIt: []string{"tevel-a1", "tevel-b2"},
		},
		{
			name: "whitespace only", domain: "\u00a0\u00a0",
			fetchedAt: "2026-07-28T11:59:00Z", health: separatorEpisode,
			ownedByIt: []string{"tevel-a1", "tevel-b2", "tevel-c3"},
		},
		{
			name: "C0 separators are not whitespace", domain: "\x1c\x1c",
			fetchedAt: "", health: SchedulerHealth{},
			ownedByIt: []string{},
		},
		{
			name: "un-scoped", domain: "",
			fetchedAt: "", health: SchedulerHealth{},
			ownedByIt: []string{"tevel-a1", "tevel-b2", "tevel-c3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := current.FetchedAtFor(tc.domain); got != tc.fetchedAt {
				t.Errorf("FetchedAtFor(%q) = %q, want %q — this read folds NOTHING", tc.domain, got, tc.fetchedAt)
			}
			if got := current.HealthFor(tc.domain); got != tc.health {
				t.Errorf("HealthFor(%q) = %+v, want %+v — this read folds NOTHING", tc.domain, got, tc.health)
			}
			if got := sortedRunKeys(current.ForDomain(tc.domain)); !reflect.DeepEqual(got, tc.ownedByIt) {
				t.Errorf("ForDomain(%q).Runs (sorted keys) = %v, want %v — this one folds, through strings.TrimSpace and strings.ToLower", tc.domain, got, tc.ownedByIt)
			}
		})
	}
}

// -- pending questions --------------------------------------------------------

// TestAQuestionOnARunThatNeverSpawnedIsStillSurfaced guards the regression
// where pending questions were read off Active rather than Unfinished. A QUEUED
// run is neither active nor finished.
func TestAQuestionOnARunThatNeverSpawnedIsStillSurfaced(t *testing.T) {
	question := Question{ID: "q1", Text: "which?", Actor: events.ActorWorker}
	queued := RunState{RunID: "tevel-a1", Lifecycle: LifecycleQueued, Questions: []Question{question}}
	if queued.Active() {
		t.Fatal("a queued run must not be active, or this test proves nothing")
	}
	current := Board{Runs: boardRuns(queued)}

	want := []PendingQuestion{{RunID: "tevel-a1", Question: question}}
	if got := current.PendingQuestions(); !reflect.DeepEqual(got, want) {
		t.Errorf("PendingQuestions() = %+v, want %+v", got, want)
	}
	if !current.NeedsInput() {
		t.Error("NeedsInput() = false, want true")
	}
}

// TestAFinishedRunNoLongerAsksForInput: an archived run asks for nothing.
func TestAFinishedRunNoLongerAsksForInput(t *testing.T) {
	stale := RunState{
		RunID:       "tevel-a1",
		Lifecycle:   LifecycleArchived,
		ArchivePath: "/archive/a1",
		Questions:   []Question{{ID: "q1", Text: "which?", Actor: events.ActorWorker}},
	}
	current := Board{Runs: boardRuns(stale)}

	if got := current.PendingQuestions(); len(got) != 0 {
		t.Errorf("PendingQuestions() = %+v, want empty", got)
	}
	if current.NeedsInput() {
		t.Error("NeedsInput() = true, want false")
	}
}

// TestSchedulerQuestionsAreReportedUnderTheSchedulerRun pins the ORDER: run
// questions first, the scheduler's own last. An answered scheduler question is not
// reported at all.
func TestSchedulerQuestionsAreReportedUnderTheSchedulerRun(t *testing.T) {
	answer := ""
	runQuestion := Question{ID: "q1", Text: "which?", Actor: events.ActorWorker}
	schedulerQuestion := Question{ID: "s1", Text: "keep going?", Actor: events.ActorScheduler}
	answered := Question{ID: "s2", Text: "answered", Actor: events.ActorScheduler, Answer: &answer}
	current := Board{
		Runs:               boardRuns(RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Questions: []Question{runQuestion}}),
		SchedulerQuestions: []Question{answered, schedulerQuestion},
	}

	want := []PendingQuestion{
		{RunID: "tevel-a1", Question: runQuestion},
		{RunID: config.SchedulerRunID, Question: schedulerQuestion},
	}
	if got := current.PendingQuestions(); !reflect.DeepEqual(got, want) {
		t.Errorf("PendingQuestions() = %+v, want %+v", got, want)
	}
}

// TestPendingQuestionsReportsTheRunsOwnIDNotItsKey pins the half
// that is invisible while every key equals its run's id: the pair's first
// element is the RunState's RunID, not the map key it was filed under. A Board
// keyed "KEY-z" holding a run whose RunID is "tevel-z9" reports "tevel-z9".
func TestPendingQuestionsReportsTheRunsOwnIDNotItsKey(t *testing.T) {
	question := Question{ID: "q1", Text: "which?", Actor: events.ActorWorker}
	runs := map[string]RunState{}
	runs["KEY-z"] = RunState{RunID: "tevel-z9", Lifecycle: LifecycleQueued, Questions: []Question{question}}
	current := Board{Runs: runs}

	want := []PendingQuestion{{RunID: "tevel-z9", Question: question}}
	if got := current.PendingQuestions(); !reflect.DeepEqual(got, want) {
		t.Errorf("PendingQuestions() = %+v, want %+v", got, want)
	}
}

// -- unattributed -------------------------------------------------------------

// TestUnattributedListsOnlyActiveRunsWithNoDomain: only active runs with no
// domain are unattributed.
func TestUnattributedListsOnlyActiveRunsWithNoDomain(t *testing.T) {
	current := Board{Runs: boardRuns(
		RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed},
		RunState{RunID: "tevel-b2", Lifecycle: LifecycleArchived, ArchivePath: "/archive/b2", BeadClosed: true},
		RunState{RunID: "tevel-c3", Lifecycle: LifecycleClaimed, Domain: "rust"},
		// A domain of nothing but whitespace is UNATTRIBUTED (see
		// RunState.Attributed); C0 separators are not whitespace, so a domain of
		// them (tevel-e5) is a real, if odd, owner.
		RunState{RunID: "tevel-d4", Lifecycle: LifecycleClaimed, Domain: "\u00a0\u0085"},
		RunState{RunID: "tevel-e5", Lifecycle: LifecycleClaimed, Domain: "\x1c\x1c"},
	)}

	if got, want := boardRunIDs(current.Unattributed()), []string{"tevel-a1", "tevel-d4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Unattributed() = %v, want %v", got, want)
	}
}

// -- blocked / exhausted / stalled -------------------------------------------

// TestBlockedExhaustedAndStalledRunsExcludeReapedAndInactiveRuns: all three views are `active && <flag>`, so a reaped run carrying the
// flag must not appear in any of them.
//
// It proves the ACTIVE GATE and nothing else. Every run here carries all three
// flags, which is what makes the three views answer alike — so ANY PERMUTATION
// of the three predicates satisfies this table, and the bools are never seen to
// be false on a non-empty board. Both of those are the next test's job; do not
// read this one as covering them.
func TestBlockedExhaustedAndStalledRunsExcludeReapedAndInactiveRuns(t *testing.T) {
	live := RunState{
		RunID:     "tevel-a1",
		Lifecycle: LifecycleClaimed,
		Blocked:   true, BlockedReason: "waiting on tevel-b2",
		Exhausted: true, ExhaustedReason: "out of rounds",
		Stalled: true, StalledReason: "frozen",
	}
	reapedRun := RunState{
		RunID:     "tevel-a2",
		Lifecycle: LifecycleReaped,
		Blocked:   true, Exhausted: true, Stalled: true,
	}
	queued := RunState{
		RunID:     "tevel-a3",
		Lifecycle: LifecycleQueued,
		Blocked:   true, Exhausted: true, Stalled: true,
	}
	current := Board{Runs: boardRuns(live, reapedRun, queued)}

	for _, tc := range []struct {
		name string
		runs []RunState
		flag bool
	}{
		{"BlockedRuns", current.BlockedRuns(), current.Blocked()},
		{"ExhaustedRuns", current.ExhaustedRuns(), current.Exhausted()},
		{"StalledRuns", current.StalledRuns(), current.Stalled()},
	} {
		if got, want := boardRunIDs(tc.runs), []string{"tevel-a1"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s() = %v, want %v", tc.name, got, want)
		}
		if !tc.flag {
			t.Errorf("the bool beside %s() = false, want true", tc.name)
		}
	}
}

// TestEachFlagPairReportsOnlyItsOwnFlag is what stops the three pairs being
// interchangeable, and it is deliberately the one case in this file that sets
// the flags APART rather than together.
//
// Two halves, each closing a hole nothing else in the package covers:
//
//   - A board holding exactly ONE flagged active run separates the three list
//     views from each other. The active-gate table above sets all three flags on
//     the same runs, so any permutation of the three predicates satisfies it. The
//     views golden's corpus does separate them — deliberately, see there — but a
//     golden records output without saying which answer is right.
//   - Asserting each bool is `len(want) > 0` — FALSE on the two views that are
//     empty, on a board that is NOT — ties each bool to its own list. Nothing
//     else in the package ever sees these bools false on a non-empty board: the
//     empty-board test below gets there with no runs at all, so
//     `return len(b.Runs) > 0` satisfies it, and the corpus has all three true.
//     These rows are the only thing that kills that.
//
// The second active run is unflagged for exactly that reason: without it the
// board would be empty whenever a flag is false, and the distinction would
// vanish again.
//
// The expected result for all three boards (blocked, exhausted and stalled runs,
// then the three bools):
//
//	blocked    ['tevel-a1'] []           []           True  False False
//	exhausted  []           ['tevel-a1'] []           False True  False
//	stalled    []           []           ['tevel-a1'] False False True
func TestEachFlagPairReportsOnlyItsOwnFlag(t *testing.T) {
	// Active, and carrying nothing — so "the board has runs" is never the same
	// question as "some run is blocked".
	clean := RunState{RunID: "tevel-z9", Lifecycle: LifecycleClaimed}

	for _, tc := range []struct {
		flag      string
		run       RunState
		blocked   []string
		exhausted []string
		stalled   []string
	}{
		{
			flag:    "Blocked",
			run:     RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Blocked: true},
			blocked: []string{"tevel-a1"}, exhausted: []string{}, stalled: []string{},
		},
		{
			flag:    "Exhausted",
			run:     RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Exhausted: true},
			blocked: []string{}, exhausted: []string{"tevel-a1"}, stalled: []string{},
		},
		{
			flag:    "Stalled",
			run:     RunState{RunID: "tevel-a1", Lifecycle: LifecycleClaimed, Stalled: true},
			blocked: []string{}, exhausted: []string{}, stalled: []string{"tevel-a1"},
		},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			current := Board{Runs: boardRuns(tc.run, clean)}
			if got, want := boardRunIDs(current.Active()), []string{"tevel-a1", "tevel-z9"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("Active() = %v, want %v — both runs must be active or the rows below prove nothing", got, want)
			}

			for _, view := range []struct {
				name     string
				runs     []RunState
				reported bool
				want     []string
			}{
				{"Blocked", current.BlockedRuns(), current.Blocked(), tc.blocked},
				{"Exhausted", current.ExhaustedRuns(), current.Exhausted(), tc.exhausted},
				{"Stalled", current.StalledRuns(), current.Stalled(), tc.stalled},
			} {
				if got := boardRunIDs(view.runs); !reflect.DeepEqual(got, view.want) {
					t.Errorf("%sRuns() = %v, want %v", view.name, got, view.want)
				}
				if want := len(view.want) > 0; view.reported != want {
					t.Errorf("%s() = %t, want %t (it must follow %sRuns(), not whether the board has runs)",
						view.name, view.reported, want, view.name)
				}
			}
		})
	}
}

// -- order --------------------------------------------------------------------

// TestBoardViewsIterateRunsInAscendingRunIDOrder pins the order every list view
// reports in. Sixteen ids go in SCRAMBLED (neither sorted nor reverse-sorted;
// fleet memory go-map-order-mutants-need-sixteen-keys), so a plain map range
// fails it, and an insertion-ordered one does too.
func TestBoardViewsIterateRunsInAscendingRunIDOrder(t *testing.T) {
	scrambled := []string{
		"tevel-m4", "tevel-c9", "tevel-x1", "tevel-a7", "tevel-q2", "tevel-f5", "tevel-z3", "tevel-b8",
		"tevel-n6", "tevel-h1", "tevel-u9", "tevel-d2", "tevel-k7", "tevel-s4", "tevel-e3", "tevel-w5",
	}
	runs := make([]RunState, 0, len(scrambled))
	for _, id := range scrambled {
		runs = append(runs, RunState{RunID: id, Lifecycle: LifecycleClaimed, Domain: "rust"})
	}
	current := Board{Runs: boardRuns(runs...)}
	want := slices.Sorted(slices.Values(scrambled))

	if got := boardRunIDs(current.AllRuns()); !reflect.DeepEqual(got, want) {
		t.Errorf("AllRuns() = %v, want ascending %v", got, want)
	}
	if got := boardRunIDs(current.Active()); !reflect.DeepEqual(got, want) {
		t.Errorf("Active() = %v, want ascending %v", got, want)
	}
	if got := boardRunIDs(current.Unfinished()); !reflect.DeepEqual(got, want) {
		t.Errorf("Unfinished() = %v, want ascending %v", got, want)
	}
	if got := sortedRunKeys(current.ForDomain("rust")); !reflect.DeepEqual(got, want) {
		t.Errorf("ForDomain(\"rust\").Runs (sorted keys) = %v, want ascending %v", got, want)
	}
	if got := boardRunIDs(current.ForDomain("rust").Active()); !reflect.DeepEqual(got, want) {
		t.Errorf("ForDomain(\"rust\").Active() = %v, want ascending %v", got, want)
	}
}

// TestAllRunsSortsOnTheMapKeyAndIsNonNilOnTheZeroBoard: the sort is on the map
// KEY (not on RunState.RunID), and the zero Board yields an empty NON-NIL slice.
func TestAllRunsSortsOnTheMapKeyAndIsNonNilOnTheZeroBoard(t *testing.T) {
	current := Board{Runs: map[string]RunState{
		"b": {RunID: "first"},
		"a": {RunID: "second"},
	}}
	if got, want := boardRunIDs(current.AllRuns()), []string{"second", "first"}; !reflect.DeepEqual(got, want) {
		t.Errorf("AllRuns() = %v, want %v (ordered by map key)", got, want)
	}
	if got := (Board{}).AllRuns(); got == nil || len(got) != 0 {
		t.Errorf("Board{}.AllRuns() = %#v, want an empty non-nil slice", got)
	}
}

// -- the zero board -----------------------------------------------------------

// TestTheZeroBoardAnswersEveryRead pins that `Board{}` is a usable
// board. Every read is exercised, because Board{} has nil maps, and each read
// must be shown to work on them rather than assumed.
func TestTheZeroBoardAnswersEveryRead(t *testing.T) {
	empty := Board{}

	if got := empty.FetchedAtFor("rust"); got != "" {
		t.Errorf("FetchedAtFor = %q, want \"\"", got)
	}
	if got := empty.HealthFor("rust"); got != (SchedulerHealth{}) {
		t.Errorf("HealthFor = %+v, want the zero value", got)
	}
	if got := empty.AttemptsFor("tevel-x"); got != 0 {
		t.Errorf("AttemptsFor = %d, want 0", got)
	}
	for name, got := range map[string][]RunState{
		"Active":           empty.Active(),
		"SlotHolders":      empty.SlotHolders(),
		"Reapable":         empty.Reapable(),
		"Lost":             empty.Lost(),
		"Unattributed":     empty.Unattributed(),
		"Unfinished":       empty.Unfinished(),
		"BlockedRuns":      empty.BlockedRuns(),
		"ExhaustedRuns":    empty.ExhaustedRuns(),
		"StalledRuns":      empty.StalledRuns(),
		"HandoffStuckRuns": empty.HandoffStuckRuns(),
	} {
		if got == nil {
			t.Errorf("Board{}.%s() returned nil; every slice view must be non-nil", name)
		}
		if len(got) != 0 {
			t.Errorf("Board{}.%s() = %v, want empty", name, got)
		}
	}
	if got := empty.ArchivesFor("tevel-x"); got == nil || len(got) != 0 {
		t.Errorf("Board{}.ArchivesFor = %v, want a non-nil empty slice", got)
	}
	if got := empty.PendingQuestions(); got == nil || len(got) != 0 {
		t.Errorf("Board{}.PendingQuestions() = %v, want a non-nil empty slice", got)
	}
	if empty.NeedsInput() {
		t.Error("Board{}.NeedsInput() = true, want false")
	}
	if got := empty.ForDomain("rust"); len(got.Runs) != 0 {
		t.Errorf("Board{}.ForDomain(\"rust\").Runs length = %d, want 0", len(got.Runs))
	}
}

// -- the views, pinned to a golden --------------------------------------------

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestBoardPausesForMatchesGlobalAndOwnDomain(t *testing.T) {
	global := Pause{Domain: "", SetBy: "aaron", Note: "everything"}
	infra := Pause{Domain: "infra", SetBy: "aaron", Note: "infra only"}
	rust := Pause{Domain: "rust", SetBy: "aaron", Note: "rust only"}
	board := Board{Pauses: []Pause{global, infra, rust}}

	if got, want := board.PausesFor("Infra"), []Pause{global, infra}; !reflect.DeepEqual(got, want) {
		t.Errorf("PausesFor(%q) = %+v, want %+v", "Infra", got, want)
	}
	if got, want := board.PausesFor(""), []Pause{global}; !reflect.DeepEqual(got, want) {
		t.Errorf("PausesFor(%q) = %+v, want %+v", "", got, want)
	}
	if got := (Board{}).PausesFor("infra"); got != nil {
		t.Errorf("empty board PausesFor = %+v, want nil", got)
	}
}
