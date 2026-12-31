package store

// The store's own behaviour: the board Store cases and the store-facing half
// of the journal tests.
//
// THE RULE: a fixture here is written by Record and read back through the store's
// own reader — LoadBoard, or LoadRun where the assertion is about one run —
// never by constructing a model.Board or model.RunState literal. What these tests
// are about is the ASSEMBLY: which journal a fact is read off, in what order the
// collections are built, and that the board is rebuilt from disk every time. A
// literal would prove model.Board's views instead, which
// internal/model/board_test.go already does.
//
// THREE CLASSES OF TEST DELIBERATELY DO NOT FOLLOW IT, and none is a slip:
//
//   - The fixture is bytes Record CANNOT write.
//     TestLoadRunIsTheForgivingReaderNotAReDerivedOne lays its journal down with
//     os.WriteFile because Unicode-space padding around a line and a torn final
//     line are precisely what the forgiving reader exists for, and Record emits
//     neither.
//   - The ABSENCE of a fixture IS the fixture, so there is nothing to record —
//     TestLoadRunOfARunWithNoJournalIsQueued,
//     TestLoadBoardOnAnEmptyStateDirIsEmptyAndUsable, and the two name-too-long
//     rows, whose failure happens before any journal is opened.
//   - No journal is in the picture at all.
//     TestJournalPathJoinsCleanlyNotByConcatenation is path arithmetic, and
//     TestAggregateHealthWalksInsertionOrderDirectly builds a slice by hand
//     ON PURPOSE: its whole point is that the property is provable with no
//     filesystem and no clock. Routing it
//     through Record would destroy the property it exists for.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
)

// tickingClock yields the current instant on each call and advances one second,
// replacing the SECOND field modulo 60 rather than adding a duration. That wrap
// repeats after 60 calls, so a fixture needing more than a handful of distinct stamps —
// or needing two stamps to be EQUAL — uses scriptedClock below instead.
type tickingClock struct {
	now time.Time
}

func newTickingClock() *tickingClock {
	return &tickingClock{now: time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *tickingClock) Now() time.Time {
	current := c.now
	c.now = time.Date(c.now.Year(), c.now.Month(), c.now.Day(),
		c.now.Hour(), c.now.Minute(), (c.now.Second()+1)%60, 0, time.UTC)
	return current
}

// newStore builds a Store over a fresh temporary state directory, laid out
// with state_dir as `.scheduler` beside the repo root, which is what
// config.DefaultConfig already resolves.
func newStore(t *testing.T) (*Store, *tickingClock) {
	t.Helper()
	clock := newTickingClock()
	return New(config.DefaultConfig(t.TempDir()), clock.Now), clock
}

// record is the test-side spelling of Store.Record with the scheduler actor,
// which Record requires, so this helper supplies it once instead of at forty call sites, and fails the test on
// an append error rather than letting a fixture silently write nothing.
func record(t *testing.T, s *Store, runID, event string, data map[string]any) events.Event {
	t.Helper()
	written, err := s.Record(runID, event, data, events.ActorScheduler)
	if err != nil {
		t.Fatalf("Record(%s, %s): %v", runID, event, err)
	}
	return written
}

// tickFailed journals one failing tick for a domain on the scheduler's own run.
func tickFailed(t *testing.T, s *Store, domain, message string) {
	t.Helper()
	record(t, s, config.SchedulerRunID, events.SchedulerTickFailed,
		map[string]any{"error": message, "domain": domain})
}

// hasRun reports whether the board holds this run id.
func hasRun(board model.Board, runID string) bool {
	_, ok := board.Runs[runID]
	return ok
}

// sortedKeys is a map's keys, ascending, as a non-nil slice.
func sortedKeys[V any](m map[string]V) []string {
	return append([]string{}, slices.Sorted(maps.Keys(m))...)
}

// healthErrors projects a board's per-domain episodes down to
// (domain, failing_since, error) triples in ASCENDING DOMAIN order.
func healthErrors(board model.Board) [][3]string {
	out := make([][3]string, 0, len(board.Healths))
	for _, domain := range sortedKeys(board.Healths) {
		episode := board.HealthFor(domain)
		out = append(out, [3]string{domain, episode.FailingSince, episode.Error})
	}
	return out
}

// TestLoadBoardBuildsHealthsPerDomainAndAggregatesTheOldestOpen has a shape
// that is what makes it DISCRIMINATING: "rust" fails, then "agentic" fails, then "rust" fails AGAIN
// with no recovery in between.
//
// Replay keeps a re-failing domain in its FIRST slot, so "rust"
// still holds the first position of the journalled slice while carrying the NEWER failing_since. An
// aggregate that took the first slot would answer "rust
// second" here, where the true min by failing_since is "agentic broke". A
// fixture with one failure per domain cannot tell those two apart, because
// insertion order and timestamp order coincide there; do not simplify it.
func TestLoadBoardBuildsHealthsPerDomainAndAggregatesTheOldestOpen(t *testing.T) {
	s, _ := newStore(t)
	tickFailed(t, s, "rust", "rust first")
	tickFailed(t, s, "agentic", "agentic broke")
	tickFailed(t, s, "rust", "rust second")

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	// healthErrors reports in ascending domain order, so the expectation
	// below is independent of journal order.
	want := [][3]string{
		{"agentic", "2026-07-28T12:00:01+00:00", "agentic broke"},
		{"rust", "2026-07-28T12:00:02+00:00", "rust second"},
	}
	if got := healthErrors(board); !reflect.DeepEqual(got, want) {
		t.Fatalf("Healths = %v, want %v — the per-domain fold or its order is "+
			"wrong, so nothing about the aggregate below can be concluded", got, want)
	}

	if !board.HealthFor("rust").Failing() {
		t.Error(`HealthFor("rust") is not failing`)
	}
	if got := board.HealthFor("rust").Error; got != "rust second" {
		t.Errorf(`HealthFor("rust").Error = %q, want "rust second"`, got)
	}
	if !board.HealthFor("agentic").Failing() {
		t.Error(`HealthFor("agentic") is not failing`)
	}
	if board.HealthFor("infra").Failing() {
		t.Error(`HealthFor("infra") is failing; a domain that never failed must read healthy`)
	}

	if got := board.SchedulerHealth.Error; got != "agentic broke" {
		t.Errorf(`SchedulerHealth.Error = %q, want "agentic broke" — the OLDER `+
			`still-open episode, despite "agentic" being journalled and inserted `+
			`SECOND. %q is what the first slot answers.`, got, "rust second")
	}
	if got := board.SchedulerHealth.FailingSince; got != "2026-07-28T12:00:01+00:00" {
		t.Errorf("SchedulerHealth.FailingSince = %q, want the older stamp %q",
			got, "2026-07-28T12:00:01+00:00")
	}
	if !board.SchedulerHealth.Failing() {
		t.Error("SchedulerHealth is not failing; it must be failing iff any domain is")
	}
}

// TestAggregateHealthIgnoresARecoveredDomain is the "no open episode" arm: with
// every episode closed the aggregate is the ZERO SchedulerHealth and not
// failing.
//
// It also pins the half that makes "open" mean something: a recovery REMOVES
// the domain's entry rather than zeroing it, so a recovered domain is absent
// from Healths entirely.
func TestAggregateHealthIgnoresARecoveredDomain(t *testing.T) {
	s, _ := newStore(t)
	tickFailed(t, s, "rust", "rust broke")
	record(t, s, config.SchedulerRunID, events.SchedulerTickRecovered,
		map[string]any{"domain": "rust"})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if len(board.Healths) != 0 {
		t.Errorf("Healths = %v, want empty — a recovery removes the entry",
			healthErrors(board))
	}
	if board.SchedulerHealth != (model.SchedulerHealth{}) {
		t.Errorf("SchedulerHealth = %+v, want the zero value", board.SchedulerHealth)
	}
	if board.SchedulerHealth.Failing() {
		t.Error("SchedulerHealth is failing with no episode open")
	}
}

// TestLoadBoardPicksTheTallyUpFromTheSchedulerJournalOnly is
// test_store_load_board_picks_the_tally_up_from_the_scheduler_journal_only: the
// tally lives on the shared `_scheduler` journal because that journal is never
// archived, so THE SAME EVENT written to a normal run's journal must not surface
// on the board.
func TestLoadBoardPicksTheTallyUpFromTheSchedulerJournalOnly(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
		"bead": "tevel-x", "reason": "dead worker", "exit_code": 1, "archive": "/a/1",
	})
	record(t, s, "tevel-a1", events.BeadAttemptFailed, map[string]any{
		"bead": "tevel-y", "reason": "dead worker", "exit_code": 1, "archive": "/a/2",
	})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if got := board.AttemptsFor("tevel-x"); got != 1 {
		t.Errorf(`AttemptsFor("tevel-x") = %d, want 1`, got)
	}
	if got := board.ArchivesFor("tevel-x"); !slices.Equal(got, []string{"/a/1"}) {
		t.Errorf(`ArchivesFor("tevel-x") = %v, want ["/a/1"]`, got)
	}
	if got := board.AttemptsFor("tevel-y"); got != 0 {
		t.Errorf(`AttemptsFor("tevel-y") = %d, want 0 — a tally on a normal run's `+
			`journal must not reach the board`, got)
	}
}

// TestAttemptsForCountsEventsNotThePayloadsAttemptNumber is
// test_attempts_for_counts_events_not_the_payloads_attempt_number: the payload's
// `attempt` key is there so a human reading the journal cold does not have to
// count, and it is not the source of truth. Three events whose `attempt` values
// disagree with the true count (1, 1, 7) must still tally to 3 — the dead-worker
// circuit breaker reads this number directly.
func TestAttemptsForCountsEventsNotThePayloadsAttemptNumber(t *testing.T) {
	s, _ := newStore(t)
	for _, attempt := range []int{1, 1, 7} {
		record(t, s, config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
			"bead": "tevel-x", "reason": "dead worker", "attempt": attempt,
		})
	}

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if got := board.AttemptsFor("tevel-x"); got != 3 {
		t.Errorf(`AttemptsFor("tevel-x") = %d, want 3`, got)
	}
}

// TestTheIgnoreListComesOffTheSchedulerRun is
// test_the_ignore_list_comes_off_the_scheduler_run, driven through the store
// rather than through a Board literal: it lives there because that journal is
// the one that is never archived.
func TestTheIgnoreListComesOffTheSchedulerRun(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-tdbe", "beads": []any{"tevel-mol-p4aw"},
	})
	// The same report on an ordinary run's journal, which must NOT contribute.
	record(t, s, "tevel-a1", events.MoleculePoured, map[string]any{
		"root": "tevel-mol-zzzz", "beads": []any{"tevel-mol-yyyy"},
	})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	want := []string{"tevel-mol-tdbe", "tevel-mol-p4aw"}
	if !slices.Equal(board.IgnoredBeads, want) {
		t.Errorf("IgnoredBeads = %v, want %v (root first, then its members, and "+
			"nothing off tevel-a1's journal)", board.IgnoredBeads, want)
	}
}

// TestOffWorkflowMoleculeDeclarationsComeOffTheSchedulerRun is at-5 of
// "Off-workflow detection reads the whole run": a board loaded from a state
// directory whose scheduler journal declares a molecule poured by run A answers
// MoleculeDeclaredBy(A) true and (B) false, and a board narrowed by ForDomain
// answers the same, because the declaration history is a scheduler-journal
// fact carried through unnarrowed.
//
// Run A has a journal of its own in a domain the narrowed board does NOT own,
// so the narrowed answer cannot come from A's run being on the board; and B
// pours a molecule onto its OWN journal, which must not count — declarations
// live in the scheduler's journal only. The molecule A declared is forgotten
// before the load: the ignore list releases it, the declaration stands.
func TestOffWorkflowMoleculeDeclarationsComeOffTheSchedulerRun(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, "tevel-a", events.RunClaimed, map[string]any{"bead": "tevel-a", "domain": "rust"})
	record(t, s, "tevel-b", events.RunClaimed, map[string]any{"bead": "tevel-b", "domain": "agentic"})
	record(t, s, config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-a", "beads": []any{"tevel-mol-a.1"}, "poured_by": "tevel-a",
	})
	record(t, s, config.SchedulerRunID, events.MoleculeForgotten, map[string]any{"root": "tevel-mol-a"})
	record(t, s, "tevel-b", events.MoleculePoured, map[string]any{
		"root": "tevel-mol-b", "beads": []any{"tevel-mol-b.1"}, "poured_by": "tevel-b",
	})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.IgnoredBeads) != 0 {
		t.Errorf("IgnoredBeads = %v, want none: the molecule was forgotten", board.IgnoredBeads)
	}
	narrowed := board.ForDomain("agentic")
	if _, ok := narrowed.Runs["tevel-a"]; ok {
		t.Fatal("the narrowed board holds tevel-a; the fixture must narrow it away")
	}
	for name, b := range map[string]model.Board{"full": board, "narrowed": narrowed} {
		if !b.MoleculeDeclaredBy("tevel-a") {
			t.Errorf("%s board: MoleculeDeclaredBy(tevel-a) = false, want true", name)
		}
		if b.MoleculeDeclaredBy("tevel-b") {
			t.Errorf("%s board: MoleculeDeclaredBy(tevel-b) = true, want false — "+
				"a pour on an ordinary run's journal is no declaration", name)
		}
	}
}

// TestPerDomainHealthComesOffTheSchedulerRun journals a scheduler.tick_failed
// against an ORDINARY run and asserts it reaches neither Board.Healths nor the
// aggregate Board.SchedulerHealth. TestTheIgnoreListComesOffTheSchedulerRun
// directly above is the same negative control for the ignore list.
//
// The tickFailed helper hard-codes config.SchedulerRunID, so a fixture that
// wants a failing tick on an ordinary run calls record directly, as this one
// does — which is why the case had no control until this test.
//
// THE ORDINARY RUN'S FAILURE IS JOURNALLED FIRST, AND THAT IS THE WHOLE POINT:
// aggregateHealth answers with the OLDEST open episode, so a leak would not
// merely add a stray key to Healths — it would take over Board.SchedulerHealth,
// which is the field `status` and the CLI's health lines actually read. Writing
// it second would leave the aggregate assertion passing under exactly the
// regression this test exists to catch.
//
// LoadBoard reads health off the same schedulerState it already loaded for the
// scheduler-level fields beside it, so this cannot fail today. That is what
// makes it a guard on a later refactor rather than a reproduction of a live bug.
func TestPerDomainHealthComesOffTheSchedulerRun(t *testing.T) {
	s, _ := newStore(t)
	// An ordinary run's journal, older, under a domain of its own.
	record(t, s, "tevel-a1", events.SchedulerTickFailed,
		map[string]any{"error": "not the scheduler's", "domain": "rust"})
	tickFailed(t, s, "agentic", "agentic broke")

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if got := sortedKeys(board.Healths); !slices.Equal(got, []string{"agentic"}) {
		t.Errorf("Healths keys = %v, want [agentic] — scheduler.tick_failed on "+
			"tevel-a1's journal must not reach the board (%v)", got, healthErrors(board))
	}
	if board.HealthFor("rust").Failing() {
		t.Errorf(`HealthFor("rust") = %+v, want the zero value`, board.HealthFor("rust"))
	}
	agentic := board.HealthFor("agentic")
	if agentic.Error != "agentic broke" {
		t.Errorf(`HealthFor("agentic") = %+v, want the scheduler journal's own episode`,
			agentic)
	}
	if board.SchedulerHealth != agentic {
		t.Errorf("SchedulerHealth = %+v, want agentic's own episode %+v — tevel-a1's "+
			"OLDER episode would win the aggregate if it were folded in",
			board.SchedulerHealth, agentic)
	}
}

// TestTheSchedulerRunSuppliesEverySchedulerLevelField pins the OTHER half of
// criterion 6's `_scheduler` rule — the exclusion has its own test below. All
// seven scheduler-level fields come off that one journal, and none of them
// comes off an ordinary run's.
//
// Written as one test rather than seven because what is being proven is the
// SOURCE, not each field's fold: a field wired to the wrong RunState is the
// single failure this catches, and it catches it for every field at once.
func TestTheSchedulerRunSuppliesEverySchedulerLevelField(t *testing.T) {
	s, _ := newStore(t)
	// One of each, on the scheduler's own run.
	record(t, s, config.SchedulerRunID, events.InputRequested, map[string]any{
		"question_id": "q1", "question": "which epic?",
	})
	record(t, s, config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-a", "beads": []any{"tevel-mol-b"},
	})
	tickFailed(t, s, "rust", "rust broke")
	record(t, s, config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
		"bead": "tevel-x", "reason": "dead worker",
	})
	record(t, s, config.SchedulerRunID, events.FocusSet, map[string]any{
		"epic": "tevel-4rr", "set_by": "aaron",
	})
	record(t, s, config.SchedulerRunID, events.WorktreesFetched,
		map[string]any{"domain": "agentic"})
	// THREE of them repeated on an ordinary run, whose contribution must be nil.
	// The fields not repeated here have negative controls of their own elsewhere
	// in this file — TestPerDomainHealthComesOffTheSchedulerRun is one.
	record(t, s, "tevel-a1", events.InputRequested, map[string]any{
		"question_id": "q2", "question": "not the scheduler's",
	})
	record(t, s, "tevel-a1", events.FocusSet, map[string]any{"epic": "tevel-wrong"})
	record(t, s, "tevel-a1", events.WorktreesFetched, map[string]any{"domain": "rust"})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if len(board.SchedulerQuestions) != 1 || board.SchedulerQuestions[0].ID != "q1" {
		t.Errorf("SchedulerQuestions = %+v, want exactly the scheduler's own q1",
			board.SchedulerQuestions)
	}
	if !slices.Equal(board.IgnoredBeads, []string{"tevel-mol-a", "tevel-mol-b"}) {
		t.Errorf("IgnoredBeads = %v, want [tevel-mol-a tevel-mol-b]", board.IgnoredBeads)
	}
	if !board.HealthFor("rust").Failing() || board.SchedulerHealth.Error != "rust broke" {
		t.Errorf("health fields = %v / %+v, want rust's episode aggregated",
			healthErrors(board), board.SchedulerHealth)
	}
	if got := board.AttemptsFor("tevel-x"); got != 1 {
		t.Errorf(`AttemptsFor("tevel-x") = %d, want 1`, got)
	}
	if len(board.Focuses) != 1 || board.Focuses[0].Epic != "tevel-4rr" {
		t.Errorf("Focuses = %+v, want the one scheduler drain tevel-4rr", board.Focuses)
	}
	if got := board.FetchedAtFor("agentic"); got == "" {
		t.Error(`FetchedAtFor("agentic") = "", want the scheduler journal's stamp`)
	}
	if got := board.FetchedAtFor("rust"); got != "" {
		t.Errorf(`FetchedAtFor("rust") = %q, want "" — worktrees.fetched on an `+
			`ordinary run's journal must not reach the board`, got)
	}
	// The keys (sorted) are the scheduler journal's own and nothing else.
	if got := sortedKeys(board.Fetches); !slices.Equal(got, []string{"agentic"}) {
		t.Errorf("Fetches keys = %v, want [agentic]", got)
	}
}

// TestSchedulerRunIsExcludedFromRuns is the exclusion half of criterion 6: with
// a `_scheduler` journal and two ordinary runs on disk, Runs holds exactly the
// two ids.
//
// The scheduler's run is not a bead anybody is working, so a Board view that
// listed it would hand the reconciler a phantom run to reap, revive or
// attribute.
func TestSchedulerRunIsExcludedFromRuns(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.SchedulerStarted, map[string]any{"pid": 1})
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	record(t, s, "tevel-b2", events.RunClaimed, map[string]any{"bead": "tevel-b2"})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if got := sortedKeys(board.Runs); !slices.Equal(got, []string{"tevel-a1", "tevel-b2"}) {
		t.Errorf("Runs keys = %v, want [tevel-a1 tevel-b2] — %q must never appear",
			got, config.SchedulerRunID)
	}
	if hasRun(board, config.SchedulerRunID) {
		t.Errorf("Runs holds %q", config.SchedulerRunID)
	}
	// And it is excluded from every list view that reads Runs, not merely from
	// the keys: `_scheduler`'s journal has no lifecycle events, so a leaked
	// entry would show up here as an unfinished, unattributed run.
	for _, run := range board.Unfinished() {
		if run.RunID == config.SchedulerRunID {
			t.Errorf("Unfinished() lists %q", config.SchedulerRunID)
		}
	}
}

// TestRunsAreInDiscoverRunIDsOrder pins that Runs holds exactly the run ids
// journal.DiscoverRunIDs finds (checked via sorted keys, since Runs is a map)
// and that every list view on Board comes back in ascending order.
//
// The run directories are created OUT of alphabetical order on purpose: an
// implementation that dropped or mis-keyed runs, or a list view that
// followed creation order, would pass an already-sorted fixture.
func TestRunsAreInDiscoverRunIDsOrder(t *testing.T) {
	s, _ := newStore(t)
	for _, runID := range []string{"tevel-c3", "tevel-a1", "tevel-b2"} {
		record(t, s, runID, events.RunClaimed, map[string]any{"bead": runID})
	}

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	want := []string{"tevel-a1", "tevel-b2", "tevel-c3"}
	if got := sortedKeys(board.Runs); !slices.Equal(got, want) {
		t.Errorf("Runs keys = %v, want %v", got, want)
	}
	// Read through a list view too, since that is what callers iterate.
	ids := make([]string, 0, 3)
	for _, run := range board.Unfinished() {
		ids = append(ids, run.RunID)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("Unfinished() ids = %v, want %v", ids, want)
	}
}

// TestAStrayDirectoryWithoutAJournalIsNotARun is one of the two rows that
// exclude the cheapest wrong LoadBoard — an os.ReadDir over runs/ taking every
// directory name, which needs no journal package at all. A worktree, a scratch
// directory or a half-created run has no journal.jsonl and is not a run.
func TestAStrayDirectoryWithoutAJournalIsNotARun(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	if err := os.MkdirAll(filepath.Join(s.cfg.RunsDir(), "tevel-zz"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if got := sortedKeys(board.Runs); !slices.Equal(got, []string{"tevel-a1"}) {
		t.Errorf("Runs keys = %v, want [tevel-a1] — a directory with no journal "+
			"is not a run", got)
	}
}

// TestLoadRunOfARunWithNoJournalIsQueued pins that a missing journal is not an
// error: it replays to a QUEUED RunState whose RunID and BeadID are both the id,
// which lets the
// scheduler ask about a run it is only about to claim.
func TestLoadRunOfARunWithNoJournalIsQueued(t *testing.T) {
	s, _ := newStore(t)

	state, err := s.LoadRun("tevel-never-existed")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}

	if state.RunID != "tevel-never-existed" || state.BeadID != "tevel-never-existed" {
		t.Errorf("RunID/BeadID = %q/%q, want both %q",
			state.RunID, state.BeadID, "tevel-never-existed")
	}
	if state.Lifecycle != model.LifecycleQueued {
		t.Errorf("Lifecycle = %q, want %q", state.Lifecycle, model.LifecycleQueued)
	}
	if _, err := os.Stat(s.JournalPath("tevel-never-existed")); !os.IsNotExist(err) {
		t.Errorf("LoadRun created or found a journal (stat err = %v); reading must "+
			"not write", err)
	}
}

// TestRecordStampsSeqAndTSFromTheInjectedClock pins the three things Record
// itself is responsible for: the event comes back with Seq and TS filled in, a
// second Record advances Seq, and THE INJECTED CLOCK is what stamps TS.
func TestRecordStampsSeqAndTSFromTheInjectedClock(t *testing.T) {
	s, _ := newStore(t)

	first := record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	second := record(t, s, "tevel-a1", events.RunSpawned, map[string]any{"pane_id": "terminal_9"})

	if first.Seq != 1 || second.Seq != 2 {
		t.Errorf("seqs = %d, %d; want 1, 2", first.Seq, second.Seq)
	}
	if first.TS != "2026-07-28T12:00:00+00:00" || second.TS != "2026-07-28T12:00:01+00:00" {
		t.Errorf("timestamps = %q, %q; want the injected clock's %q, %q",
			first.TS, second.TS, "2026-07-28T12:00:00+00:00", "2026-07-28T12:00:01+00:00")
	}
	if first.Run != "tevel-a1" || first.Actor != events.ActorScheduler {
		t.Errorf("run/actor = %q/%q, want tevel-a1/%s",
			first.Run, first.Actor, events.ActorScheduler)
	}
	// And it is on disk, in order, where LoadRun will find it.
	state, err := s.LoadRun("tevel-a1")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if state.Lifecycle != model.LifecycleRunning {
		t.Errorf("Lifecycle after claim+spawn = %q, want %q",
			state.Lifecycle, model.LifecycleRunning)
	}
}

// TestRecordPreservesTheActorItWasGiven is why Record requires the actor rather
// than defaulting it: an unstamped or worker-stamped actor is a different fact
// from a scheduler-stamped one, and model reads it. Silently substituting
// ActorScheduler for "" would erase the distinction on the wire.
func TestRecordPreservesTheActorItWasGiven(t *testing.T) {
	s, _ := newStore(t)

	worker, err := s.Record("tevel-a1", events.WorkerPhase,
		map[string]any{"phase": "implementing"}, events.ActorWorker)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	unstamped, err := s.Record("tevel-a1", events.WorkerPhase,
		map[string]any{"phase": "reviewing"}, "")
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	if worker.Actor != events.ActorWorker {
		t.Errorf("Actor = %q, want %q", worker.Actor, events.ActorWorker)
	}
	if unstamped.Actor != "" {
		t.Errorf(`Actor = %q, want "" — an empty actor must not be promoted to `+
			`%q`, unstamped.Actor, events.ActorScheduler)
	}

	records, err := journal.Read(s.JournalPath("tevel-a1"))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if len(records) != 2 || records[0].Actor != events.ActorWorker || records[1].Actor != "" {
		t.Errorf("journalled actors = %+v, want [worker, \"\"]", records)
	}
}

// TestRecordAdvancesSeqPastAPoisonedLine is one of the two rows that exclude the
// cheapest wrong Record — an os.OpenFile append that counts lines or reads the
// last one for a seq, needing no journal package.
//
// The poisoned line is test_a_poisoned_seq_that_overflows_int_does_not_break_append's:
// a seq of 1e999, which every naive reading of the file either counts as a line
// (giving seq 2 for the wrong reason — so the fixture puts the good line at seq
// 1 and a THIRD real event's expected seq at 2, which line-counting gets wrong)
// or coerces to something unusable.
func TestRecordAdvancesSeqPastAPoisonedLine(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	appendRawLine(t, s.JournalPath("tevel-a1"),
		`{"run":"tevel-a1","event":"poison","seq":1e999}`)

	written := record(t, s, "tevel-a1", events.RunSpawned, map[string]any{"pane_id": "p"})

	if written.Seq != 2 {
		t.Errorf("Seq = %d, want 2 — the poisoned line is skipped by both readers, "+
			"so it neither raises nor occupies a seq (a line-counting append would "+
			"say 3)", written.Seq)
	}
	records, err := journal.Read(s.JournalPath("tevel-a1"))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	seqs := make([]int64, 0, len(records))
	for _, r := range records {
		seqs = append(seqs, r.Seq)
	}
	if !slices.Equal(seqs, []int64{1, 2}) {
		t.Errorf("seqs on disk = %v, want [1 2]", seqs)
	}
}

// TestAPoisonedLineDoesNotStopTheBoardLoading is
// test_a_poisoned_line_does_not_stop_the_scheduler_journal_loading, at the store
// level rather than the journal level.
//
// The end this was reported at: one line took the whole fleet down. LoadBoard
// replays `_scheduler` on every phase of every tick, and its raise escaped the
// loop's keep-alive handler — so a ~100-byte line, which anything running as the
// same user can append, killed the supervisor.
func TestAPoisonedLineDoesNotStopTheBoardLoading(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.SchedulerStarted, map[string]any{"pid": 1})
	appendRawLine(t, s.JournalPath(config.SchedulerRunID),
		`{"run":"_scheduler","event":"poison","seq":[1]}`)
	tickFailed(t, s, "rust", "rust broke")
	// And a poisoned line in an ORDINARY run's journal too, since LoadBoard
	// folds those as well and one raise anywhere is the same outage.
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	appendRawLine(t, s.JournalPath("tevel-a1"), `{"run":"tevel-a1","seq":`)

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v — a poisoned line must be skipped, not fatal", err)
	}

	if board.SchedulerHealth.Error != "rust broke" {
		t.Errorf("SchedulerHealth.Error = %q, want %q — the good events after the "+
			"poisoned line must still fold", board.SchedulerHealth.Error, "rust broke")
	}
	if got := sortedKeys(board.Runs); !slices.Equal(got, []string{"tevel-a1"}) {
		t.Errorf("Runs keys = %v, want [tevel-a1]", got)
	}
	if run, ok := board.Runs["tevel-a1"]; !ok || run.Lifecycle != model.LifecycleClaimed {
		t.Errorf("tevel-a1 = %+v, want a claimed run", run)
	}
}

// TestLoadRunIsTheForgivingReaderNotAReDerivedOne is the row that excludes a
// re-derived journal reader inside this package. The cheapest one — read the
// file, split on "\n", json.Unmarshal each piece — is wrong in two ways that
// this fixture catches at once, and neither is visible on a well-formed journal:
//
//   - a line PADDED WITH NON-ASCII UNICODE SPACE (U+00A0 before the object,
//     U+3000 after it) is still an event: the journal trims every
//     unicode.IsSpace rune, while json.Unmarshal only accepts JSON's four
//     whitespace bytes and rejects the line outright. Both real events carry
//     such padding, so a naive reader that SKIPS bad lines folds nothing (the
//     run reads Queued with no pane), and
//   - a TORN FINAL LINE with no newline must still be attempted and then
//     skipped, so a naive reader that FAILS on a bad line errors out instead.
//
// Every line also ends in CRLF, which the journal reads by trimming the "\r".
// That alone does not discriminate — "\r" is JSON whitespace, so json.Unmarshal
// accepts it too — it is here so the padding sits where a CRLF-written journal
// would put it, not as evidence.
//
// journal.IterEvents already gets all of this right, which is exactly why
// LoadRun delegates to it. A grep proving the call site proves wiring; this
// proves fidelity.
func TestLoadRunIsTheForgivingReaderNotAReDerivedOne(t *testing.T) {
	s, _ := newStore(t)
	path := s.JournalPath("tevel-a1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	claimed := mustEncode(t, map[string]any{
		"actor": events.ActorScheduler, "data": map[string]any{"bead": "tevel-a1"},
		"event": events.RunClaimed, "run": "tevel-a1", "seq": 1,
		"ts": "2026-07-28T12:00:00+00:00",
	})
	spawned := mustEncode(t, map[string]any{
		"actor": events.ActorScheduler, "data": map[string]any{"pane_id": "terminal_9"},
		"event": events.RunSpawned, "run": "tevel-a1", "seq": 2,
		"ts": "2026-07-28T12:00:01+00:00",
	})
	// Two CRLF-terminated events, each padded with Unicode space that
	// json.Unmarshal rejects, then a torn tail with no terminator at all.
	body := "\u00a0" + claimed + "\r\n" + spawned + "\u3000\r\n" + `{"run":"tevel-a1","ev`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	state, err := s.LoadRun("tevel-a1")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}

	if state.Lifecycle != model.LifecycleRunning {
		t.Errorf("Lifecycle = %q, want %q — both space-padded events must fold, "+
			"and the torn tail must cost one event rather than the run",
			state.Lifecycle, model.LifecycleRunning)
	}
	if state.PaneID == nil || *state.PaneID != "terminal_9" {
		t.Errorf("PaneID = %v, want terminal_9", state.PaneID)
	}
}

// TestLoadBoardOnAnEmptyStateDirIsEmptyAndUsable pins that a first run — no
// state directory at all — yields a Board every view answers on, with no error.
// This is the shape the very first tick of a fresh session sees.
func TestLoadBoardOnAnEmptyStateDirIsEmptyAndUsable(t *testing.T) {
	s, _ := newStore(t)

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	if len(board.Runs) != 0 || len(board.Healths) != 0 ||
		len(board.BeadAttempts) != 0 || len(board.Fetches) != 0 {
		t.Errorf("board is not empty: %d runs, %d healths, %d attempts, %d fetches",
			len(board.Runs), len(board.Healths), len(board.BeadAttempts),
			len(board.Fetches))
	}
	if len(board.Focuses) != 0 {
		t.Errorf("Focuses = %+v, want none", board.Focuses)
	}
	// Every view answers rather than panicking, and the slice-returning ones are
	// non-nil so a caller may range them directly.
	for name, got := range map[string][]model.RunState{
		"Active": board.Active(), "Reapable": board.Reapable(), "Lost": board.Lost(),
		"Unattributed": board.Unattributed(), "Unfinished": board.Unfinished(),
		"BlockedRuns": board.BlockedRuns(), "ExhaustedRuns": board.ExhaustedRuns(),
		"StalledRuns": board.StalledRuns(),
	} {
		if got == nil {
			t.Errorf("%s() = nil, want an empty non-nil slice", name)
		}
		if len(got) != 0 {
			t.Errorf("%s() = %+v, want empty", name, got)
		}
	}
	if board.PendingQuestions() == nil || board.NeedsInput() || board.Blocked() ||
		board.Exhausted() || board.Stalled() {
		t.Error("a bare board reports a pending question, a block, an exhaustion or a stall")
	}
	if board.AttemptsFor("tevel-x") != 0 || len(board.ArchivesFor("tevel-x")) != 0 ||
		board.HealthFor("rust").Failing() || board.FetchedAtFor("rust") != "" {
		t.Error("a bare board answers a keyed view with something other than the default")
	}
	if got := board.ForDomain("rust"); len(got.Runs) != 0 {
		t.Errorf("ForDomain on a bare board = %d runs, want 0", len(got.Runs))
	}
}

// writeDiscoveredRunJournal lays down the regular on-disk shape that discovery
// accepts without routing the unsafe name through Store.Record.
func writeDiscoveredRunJournal(t *testing.T, s *Store, runID string) {
	t.Helper()
	if err := os.MkdirAll(s.cfg.RunDir(runID), 0o755); err != nil {
		t.Fatalf("MkdirAll run %q: %v", runID, err)
	}
	if err := os.WriteFile(s.JournalPath(runID), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("WriteFile journal for run %q: %v", runID, err)
	}
}

// TestLoadBoardRejectsMutatingDiscoveredRunIDs ensures discovery cannot turn a
// control-bearing directory into a different run or silently omit it.
func TestLoadBoardRejectsMutatingDiscoveredRunIDs(t *testing.T) {
	cases := []struct {
		name  string
		runID string
	}{
		{name: "ESC ANSI C0", runID: "a\x1b[31m"},
		{name: "line feed", runID: "a\nb"},
		{name: "tab", runID: "a\tb"},
		{name: "C1 CSI", runID: "a\u009bb"},
		{name: "right-to-left override", runID: "a\u202eb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newStore(t)
			// This valid run sorts before every unsafe a-prefixed fixture and
			// produces a nonzero RunState. A partial result would contain it.
			record(t, s, "a", events.RunClaimed, map[string]any{"bead": "tevel-a"})
			writeDiscoveredRunJournal(t, s, tc.runID)

			board, err := s.LoadBoard()
			if err == nil {
				t.Fatalf("LoadBoard returned runs %v and no error", sortedKeys(board.Runs))
			}
			if !reflect.DeepEqual(board, model.Board{}) {
				t.Errorf("LoadBoard returned %+v after unsafe discovery, want zero Board", board)
			}
			if !strings.HasPrefix(err.Error(), "store: load board: unsafe discovered run id") {
				t.Errorf("LoadBoard error = %q, want stable unsafe-id prefix", err)
			}
			escaped := fmt.Sprintf("%q", tc.runID)
			if !strings.Contains(err.Error(), escaped) {
				t.Errorf("LoadBoard error = %q, want escaped raw run ID %s", err, escaped)
			}
			if strings.Contains(err.Error(), tc.runID) {
				t.Errorf("LoadBoard error = %q contains a literal active control", err)
			}
		})
	}
}

func TestLoadBoardLoadsPrintableUnicodeIDByteForByte(t *testing.T) {
	s, _ := newStore(t)
	const runID = "tevel-雪"
	writeDiscoveredRunJournal(t, s, runID)

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	state, ok := board.Runs[runID]
	if !ok {
		t.Fatalf("LoadBoard runs = %q, want %q", sortedKeys(board.Runs), runID)
	}
	if state.RunID != runID {
		t.Errorf("RunState.RunID = %q, want byte-for-byte %q", state.RunID, runID)
	}
}

// TestTheBoardIsRecomputedNeverCached is criterion 6's first half, asserted three
// ways because "there is no snapshot" is a claim about what the code does NOT
// have and a single positive assertion cannot carry it.
//
//  1. A second LoadBoard on the SAME Store sees events recorded after the first
//     one. A memoised board fails here.
//  2. A FRESH Store over the same state directory — the kill-and-restart story —
//     agrees with the first, field for field. Nothing the live Store learned was
//     unavailable to the dead one.
//  3. MUTATING a returned Board does not survive into the next load. This is the
//     aliasing question settled by construction: every collection on a Board is
//     built inside LoadBoard out of a RunState that Replay allocated for that
//     call, so a caller writing through a slice header or a map it was
//     handed corrupts only its own copy, and the next load re-reads the
//     journals. The Store itself holds no board to poison.
func TestTheBoardIsRecomputedNeverCached(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
		"bead": "tevel-x", "reason": "dead worker", "archive": "/a/1",
	})
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	// A pending question so that boardFingerprint's questions entry is a fact
	// and not an empty slice compared against an empty slice — arm (2) is only
	// "field for field" if every field it compares is populated.
	record(t, s, config.SchedulerRunID, events.InputRequested, map[string]any{
		"question_id": "q1", "question": "which epic?",
	})

	first, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if first.AttemptsFor("tevel-x") != 1 || len(first.Runs) != 1 ||
		len(first.SchedulerQuestions) != 1 {
		t.Fatalf("first board = %d attempts / %d runs / %d questions, want 1 / 1 / 1",
			first.AttemptsFor("tevel-x"), len(first.Runs),
			len(first.SchedulerQuestions))
	}

	// (1) new events, same Store.
	record(t, s, config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
		"bead": "tevel-x", "reason": "dead worker", "archive": "/a/2",
	})
	record(t, s, "tevel-b2", events.RunClaimed, map[string]any{"bead": "tevel-b2"})
	second, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if got := second.AttemptsFor("tevel-x"); got != 2 {
		t.Errorf(`AttemptsFor("tevel-x") = %d on the second load, want 2 — a cached `+
			`board would still answer 1`, got)
	}
	if got := sortedKeys(second.Runs); !slices.Equal(got, []string{"tevel-a1", "tevel-b2"}) {
		t.Errorf("Runs keys = %v on the second load, want both runs", got)
	}

	// (2) a fresh Store, i.e. a fresh process.
	restarted := New(s.cfg, newTickingClock().Now)
	revived, err := restarted.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard on a fresh Store: %v", err)
	}
	if !reflect.DeepEqual(boardFingerprint(revived), boardFingerprint(second)) {
		t.Errorf("a fresh Store read %v, the live one %v — the two must agree, "+
			"because neither knows anything the journals do not",
			boardFingerprint(revived), boardFingerprint(second))
	}

	// (3) writing through what a caller was handed does not persist.
	archives := second.ArchivesFor("tevel-x")
	if len(archives) != 2 {
		t.Fatalf("ArchivesFor = %v, want two entries to scribble on", archives)
	}
	archives[0] = "/scribbled"
	delete(second.Runs, "tevel-a1")
	second.IgnoredBeads = append(second.IgnoredBeads, "tevel-invented")
	third, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if got := third.ArchivesFor("tevel-x"); !slices.Equal(got, []string{"/a/1", "/a/2"}) {
		t.Errorf("ArchivesFor = %v after a caller scribbled on an earlier board, "+
			"want the journals' own [/a/1 /a/2]", got)
	}
	if got := sortedKeys(third.Runs); !slices.Equal(got, []string{"tevel-a1", "tevel-b2"}) {
		t.Errorf("Runs keys = %v after a caller popped one, want both back", got)
	}
	if len(third.IgnoredBeads) != 0 {
		t.Errorf("IgnoredBeads = %v, want empty", third.IgnoredBeads)
	}
}

// boardFingerprint projects a Board down to the assembled facts LoadBoard is
// responsible for, in order, so two boards can be compared without depending on
// RunState's field list.
//
// ALL EIGHT Board fields are here, which is what lets arm (2) above say "field
// for field" — SchedulerQuestions is carried whole rather than projected,
// because reflect.DeepEqual already compares a Question by value (Answer's
// pointer included, by pointee).
func boardFingerprint(board model.Board) map[string]any {
	runs := make([][2]string, 0, len(board.Runs))
	for _, runID := range sortedKeys(board.Runs) {
		run := board.Runs[runID]
		runs = append(runs, [2]string{runID, string(run.Lifecycle)})
	}
	attempts := make([][2]any, 0, len(board.BeadAttempts))
	for _, bead := range sortedKeys(board.BeadAttempts) {
		attempts = append(attempts, [2]any{bead, board.AttemptsFor(bead)})
	}
	return map[string]any{
		"runs":      runs,
		"healths":   healthErrors(board),
		"attempts":  attempts,
		"health":    board.SchedulerHealth,
		"ignored":   board.IgnoredBeads,
		"fetches":   sortedKeys(board.Fetches),
		"focuses":   board.Focuses,
		"questions": board.SchedulerQuestions,
	}
}

// TestAggregateHealthWalksInsertionOrderDirectly exercises aggregateHealth on a
// hand-built slice, without going through a journal.
//
// The property it protects is that a tie on FailingSince resolves to the FIRST
// minimum in slice order, so it must also be provable with no filesystem and no
// clock.
func TestAggregateHealthWalksInsertionOrderDirectly(t *testing.T) {
	h := func(since, err string) model.SchedulerHealth {
		return model.SchedulerHealth{FailingSince: since, Error: err}
	}
	cases := []struct {
		name   string
		values []model.SchedulerHealth
		want   model.SchedulerHealth
	}{
		{name: "empty", values: nil, want: model.SchedulerHealth{}},
		{
			name:   "every episode closed",
			values: []model.SchedulerHealth{h("", ""), h("", "stale error, no stamp")},
			want:   model.SchedulerHealth{},
		},
		{
			name:   "one open episode among closed ones",
			values: []model.SchedulerHealth{h("", ""), h("t2", "agentic"), h("", "")},
			want:   h("t2", "agentic"),
		},
		{
			name:   "the oldest wins even when it was inserted last",
			values: []model.SchedulerHealth{h("t3", "rust"), h("t2", "agentic"), h("t1", "infra")},
			want:   h("t1", "infra"),
		},
		{
			name:   "a tie resolves to the first-inserted, not the last",
			values: []model.SchedulerHealth{h("t1", "rust"), h("t1", "agentic"), h("t9", "infra")},
			want:   h("t1", "rust"),
		},
		{
			name:   "the same tie inserted the other way round flips the answer",
			values: []model.SchedulerHealth{h("t1", "agentic"), h("t1", "rust"), h("t9", "infra")},
			// A sort by domain answers "agentic" for this case AND the one above.
			want: h("t1", "agentic"),
		},
		{
			name: "a re-failed domain keeps its slot but carries the newer stamp",
			// The shape Replay hands LoadBoard: rust failed, agentic failed, rust
			// failed again — rust still first in the slice with the NEWER stamp.
			values: []model.SchedulerHealth{h("t3", "rust second"), h("t2", "agentic")},
			// the first slot answers "rust second"; the true min is "agentic".
			want: h("t2", "agentic"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aggregateHealth(tc.values); got != tc.want {
				t.Errorf("aggregateHealth = %+v, want %+v (values %v)", got, tc.want, tc.values)
			}
		})
	}
}

// nameTooLong is a single path COMPONENT longer than NAME_MAX (255 on every
// filesystem shachar runs on). The kernel refuses to look it up regardless of
// privilege, which is the whole point: it provokes a non-ignored stat errno
// without a chmod, and therefore without a uid-0 escape hatch.
var nameTooLong = strings.Repeat("x", 300)

// TestLoadBoardReportsADiscoveryErrorAndDoesNotShortenTheRunList pins that
// journal.DiscoverRunIDs' error is PROPAGATED rather than turned into a run list
// that is merely SHORT — the direction that matters, because a reconciler handed
// a short list treats the runs that went missing as unowned panes, and those are
// exactly the ones still alive.
//
// THE FIXTURE IS BUILT SO THAT SWALLOWING THE ERROR IS OBSERVABLE, which is
// harder than it looks and is the reason for the symlink: discovery has to fail
// while the `_scheduler` journal stays perfectly readable. Making the whole
// runs/ directory unreachable does not do it — LoadRun(_scheduler) then fails
// too, so `LoadBoard returned an error` is satisfied by the wrong step and a
// swallowed discovery error passes. MEASURED with a mutant that replaced the
// propagation with `ids = []string{}`: every runs/-level fixture still passed,
// and only this entry-level one caught it.
//
// So: runs/ holds a readable `_scheduler` journal plus one entry that is a
// SYMLINK through an over-long component. DiscoverRunIDs stats
// runs/<entry>/journal.jsonl per candidate, that stat returns ENAMETOOLONG
// (errno 36, not one of the four errnos journal.DiscoverRunIDs reads as "no
// such file"), while `_scheduler`'s journal reads fine.
//
// It needs no chmod and therefore no uid-0 escape hatch, which is the other half
// of why it is shaped this way — see
// TestLoadBoardReportsAnUnreadableRunDirectory below, which cannot hold as root.
func TestLoadBoardReportsADiscoveryErrorAndDoesNotShortenTheRunList(t *testing.T) {
	s, _ := newStore(t)
	// A readable scheduler journal, so nothing but discovery can fail.
	record(t, s, config.SchedulerRunID, events.SchedulerStarted, map[string]any{"pid": 1})
	record(t, s, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"})
	if err := os.Symlink(filepath.Join(nameTooLong, "sub"),
		filepath.Join(s.cfg.RunsDir(), "tevel-b2")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	board, err := s.LoadBoard()
	if err == nil {
		t.Fatalf("LoadBoard returned runs %v and no error, want an error — an "+
			"unstattable candidate must be reported, not silently dropped from "+
			"the run list", sortedKeys(board.Runs))
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("LoadBoard error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
	if !strings.HasPrefix(err.Error(), "store: ") {
		t.Errorf("LoadBoard error = %q, want it prefixed \"store: \"", err)
	}
}

// TestLoadBoardReportsANameTooLongRunsDir covers DiscoverRunIDs' OUTER stat — a
// different branch from the per-candidate one above, and the one an unreadable
// state directory hits.
//
// It cannot distinguish a swallowed discovery error on its own (with runs/
// unreachable, the scheduler journal is unreachable too, so SOME error comes
// back either way — measured with the same mutant), so it asserts that the error
// NAMES THE DISCOVERY STEP. journal.DiscoverRunIDs prefixes its errors
// "journal runs <dir>: "; LoadRun's arrive as "store: load run <id>: journal
// <path>: ". Coupling to a sibling package's message text is deliberate here:
// the claim being tested is which step failed, and nothing else in either
// error's structure distinguishes them.
func TestLoadBoardReportsANameTooLongRunsDir(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	// THE STATE DIRECTORY ABOVE THE OVER-LONG COMPONENT HAS TO EXIST, and this
	// is the sharp edge of the fixture: the kernel checks NAME_MAX at LOOKUP
	// time, component by component, so if `.scheduler` is missing the walk stops
	// there with ENOENT — which journal.DiscoverRunIDs
	// reads as "no runs", passing the test for the exact reason it
	// exists to rule out. Measured: without this MkdirAll, LoadBoard returns an
	// empty board and no error.
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	cfg.StateDir = filepath.Join(cfg.StateDir, nameTooLong)
	s := New(cfg, newTickingClock().Now)

	board, err := s.LoadBoard()
	if err == nil {
		t.Fatalf("LoadBoard returned %d runs and no error, want an error — an "+
			"ENAMETOOLONG stat must be reported, not read as an empty fleet",
			len(board.Runs))
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("LoadBoard error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
	if !strings.HasPrefix(err.Error(), "store: ") {
		t.Errorf("LoadBoard error = %q, want it prefixed \"store: \"", err)
	}
	if !strings.Contains(err.Error(), "journal runs ") {
		t.Errorf("LoadBoard error = %q, want it to name the DISCOVERY step "+
			"(journal.DiscoverRunIDs' own \"journal runs <dir>: \" prefix). An "+
			"error from the scheduler journal's own open satisfies err != nil "+
			"while discovery was silently read as \"no runs\".", err)
	}
}

// TestLoadRunReportsANameTooLongJournalPath is the same root-proof shape for
// LoadRun, whose error return exists for exactly one reason: journal.Read
// distinguishes "no journal" (not an error, replays to QUEUED) from "cannot read
// the journal", and swallowing the second would replay a live run as QUEUED and
// let the scheduler claim its bead a second time.
func TestLoadRunReportsANameTooLongJournalPath(t *testing.T) {
	s, _ := newStore(t)
	// The over-long component is a DIRECTORY above the journal, so the failure
	// is the open rather than anything about the run id's own shape.
	if err := os.MkdirAll(s.cfg.RunsDir(), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	state, err := s.LoadRun(nameTooLong)
	if err == nil {
		t.Fatalf("LoadRun returned %+v and no error, want an error", state)
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("LoadRun error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
}

// appendRawLine appends text plus one newline to path, creating it if needed —
// used
// to plant a line the store would never write.
func appendRawLine(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	if _, err := f.WriteString(text + "\n"); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// mustEncode renders one journal line's JSON, without the trailing newline, so a
// fixture can choose its own separator.
func mustEncode(t *testing.T, line map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(line)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(encoded)
}

// TestLoadBoardCarriesEveryFocusDrain: the board carries the whole drain set in
// journal order.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Focus is a set of drains
func TestLoadBoardCarriesEveryFocusDrain(t *testing.T) {
	s, _ := newStore(t)
	for _, epic := range []string{"tevel-a", "tevel-b"} {
		record(t, s, config.SchedulerRunID, events.FocusSet, map[string]any{
			"epic": epic, events.FocusSetModeKey: events.FocusSetModeAdd,
		})
	}

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	var got []string
	for _, f := range board.Focuses {
		got = append(got, f.Epic)
	}
	if !slices.Equal(got, []string{"tevel-a", "tevel-b"}) {
		t.Errorf("Focuses epics = %v, want [tevel-a tevel-b]", got)
	}
}

// TestLoadBoardProjectsEpicCloseouts: the board carries the folded closeouts
// by epic, and a cleared one is gone.
func TestLoadBoardProjectsEpicCloseouts(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.EpicCloseoutUpdated, map[string]any{
		"epic": "tevel-a", "stage": "pr-open", "pr_number": 7,
	})
	record(t, s, config.SchedulerRunID, events.EpicCloseoutUpdated, map[string]any{
		"epic": "tevel-b", "stage": "awaiting-release",
	})
	record(t, s, config.SchedulerRunID, events.EpicCloseoutCleared, map[string]any{
		"epic": "tevel-b", "reason": "closed",
	})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	got, ok := board.ForDomain("anything").EpicCloseouts["tevel-a"]
	if !ok || got.Stage != model.CloseoutPROpen || got.PRNumber != 7 || len(board.EpicCloseouts) != 1 {
		t.Errorf("EpicCloseouts = %+v, want only tevel-a in pr-open on #7", board.EpicCloseouts)
	}
}

// TestLoadBoardCarriesPauses: the board carries every pause folded from the
// scheduler journal, in journal order.
func TestLoadBoardCarriesPauses(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.PauseSet, map[string]any{"set_by": "aaron"})
	record(t, s, config.SchedulerRunID, events.PauseSet, map[string]any{
		events.PauseDomainKey: "infra", "set_by": "aaron", "note": "upgrade",
	})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	var got []string
	for _, p := range board.Pauses {
		got = append(got, p.Domain+"|"+p.SetBy+"|"+p.Note)
	}
	if want := []string{"|aaron|", "infra|aaron|upgrade"}; !slices.Equal(got, want) {
		t.Errorf("Pauses = %v, want %v", got, want)
	}
}

func TestLoadBoardRetirement(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.MoleculePoured, map[string]any{"root": "old", "poured_by": "run", "beads": []string{"child"}})
	record(t, s, config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "old", "bead": "b", "generation": 2})
	record(t, s, "run", events.RunWorktreeReady, map[string]any{"generation": 2})
	record(t, s, "run", events.RunSpawned, map[string]any{"generation": 2})
	record(t, s, "run", events.RunRetired, map[string]any{"root": "old", "generation": 2})
	board, err := s.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if !board.IsMoleculeRetired("old") || len(board.RetiredMoleculesOf("b")) != 1 || board.MoleculeDeclaredBy("run") || len(board.MoleculeRootsDeclaredBy("run")) != 0 || !board.Runs["run"].Retired || len(board.IgnoredBeads) != 2 {
		t.Fatalf("board: %+v", board)
	}
}

func TestLoadBoardGenerationFromActivePour(t *testing.T) {
	s, _ := newStore(t)
	for _, run := range []string{"pour", "retired-root", "explicit", "legacy", "invalid", "fraction", "zero", "negative", "replacement", "retired-run"} {
		record(t, s, run, events.RunSpawned, nil)
	}
	record(t, s, "explicit", events.RunWorktreeReady, map[string]any{"generation": 7})
	record(t, s, "retired-run", events.RunRetired, nil)
	for _, tc := range []struct {
		root, run  string
		generation any
	}{
		{"fresh", "pour", 2}, {"old", "retired-root", 3}, {"explicit-root", "explicit", 2},
		{"invalid-root", "invalid", "2"}, {"fraction-root", "fraction", 2.5},
		{"zero-root", "zero", 0}, {"negative-root", "negative", -1},
		{"replacement-old", "replacement", 8}, {"replacement-new", "replacement", 2},
		{"run-root", "retired-run", 4},
	} {
		record(t, s, config.SchedulerRunID, events.MoleculePoured, map[string]any{"root": tc.root, "poured_by": tc.run, "generation": tc.generation})
	}
	record(t, s, config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "old"})
	record(t, s, config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "replacement-old"})
	board, err := s.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	for run, want := range map[string]int{"pour": 2, "retired-root": 0, "explicit": 7, "legacy": 0, "invalid": 0, "fraction": 0, "zero": 0, "negative": 0, "replacement": 2, "retired-run": 0} {
		if got := board.Runs[run].Generation; got != want {
			t.Errorf("%s generation = %d, want %d", run, got, want)
		}
	}
}

func TestLoadBoardCarriesDeployAuth(t *testing.T) {
	s, _ := newStore(t)
	record(t, s, config.SchedulerRunID, events.DeployAuthGranted, map[string]any{
		events.DeployAuthGrantIDKey:   "grant-store-1",
		events.DeployAuthGrantedByKey: "alice",
		events.DeployAuthNoExpiryKey:  true,
		events.DeployAuthNoteKey:      "rollout",
	})
	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.DeployAuth == nil || board.DeployAuth.GrantID != "grant-store-1" || !board.DeployAuth.NoExpiry {
		t.Fatalf("board.DeployAuth = %+v, want grant-store-1 with NoExpiry=true", board.DeployAuth)
	}
}
