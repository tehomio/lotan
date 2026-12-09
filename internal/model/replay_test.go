// Replay as a whole: the journals a run really produces, the tolerance the fold
// owes an unreadable line, and the ORDER of everything it emits — the
// insertion-order contract the fold keeps.
package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func TestEmptyJournalYieldsNonNilEmptyCollections(t *testing.T) {
	s := Replay("tevel-a1", nil)
	for name, isNil := range map[string]bool{
		"Questions": s.Questions == nil, "IgnoredBeads": s.IgnoredBeads == nil,
		"BeadAttempts": s.BeadAttempts == nil, "Fetches": s.Fetches == nil,
		"Healths": s.Healths == nil, "Compactions": s.Compactions == nil,
		"PromptsSeen": s.PromptsSeen == nil,
	} {
		if isNil {
			t.Errorf("%s is nil, want non-nil empty", name)
		}
	}
	if len(s.Questions)+len(s.IgnoredBeads)+len(s.BeadAttempts)+len(s.Fetches)+
		len(s.Healths)+len(s.Compactions)+len(s.PromptsSeen) != 0 {
		t.Error("collections of an empty journal are not empty")
	}
}

func TestTheHappyPathEndsArchived(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "Add rate limiting"}),
		evt(events.RunWorktreeReady, d{"path": "/wt/a1", "branch": "sched/a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.WorkerStarted, d{"pid": 42}),
		evt(events.RunPRState, d{"number": 531, "state": "open", "ci": "success"}),
		evt(events.RunPRState, d{"number": 531, "state": "merged", "ci": "success"}),
		evt(events.RunBeadClosed, d{}),
		evt(events.RunReaped, d{"reason": "bead closed by its pane"}),
		evt(events.RunArchived, d{"path": "/archive/a1"}),
	})

	if state.Lifecycle != LifecycleArchived || state.Stage() != "archived" {
		t.Errorf("lifecycle=%q stage=%q, want archived/archived", state.Lifecycle, state.Stage())
	}
	if state.Title != "Add rate limiting" || state.Branch != "sched/a1" || state.Worktree != "/wt/a1" {
		t.Errorf("got title=%q branch=%q worktree=%q", state.Title, state.Branch, state.Worktree)
	}
	if !state.Merged() {
		t.Error("merged = false")
	}
	if state.ArchivePath != "/archive/a1" {
		t.Errorf("archive_path = %q", state.ArchivePath)
	}
	if state.Active() || state.PaneID != nil {
		t.Errorf("active=%v pane=%v, want an over run holding nothing", state.Active(), state.PaneID)
	}
}

func TestAPaneReportingCompletionIsNotYetProof(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11"}),
		workerEvt(events.WorkerCompleted, d{"bead_status": "closed", "number": 531}),
	})

	if !state.Completed || state.Phase != "done" {
		t.Errorf("completed=%v phase=%q, want true/done", state.Completed, state.Phase)
	}
	if state.BeadClosed || state.Reapable() {
		t.Error("`bd` is the authority; the pane's own word only saves a polling round")
	}
}

func TestLostClearsThePaneAndReviveRestoresIt(t *testing.T) {
	lost := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunLost, d{"reason": "pane no longer exists"}),
	})

	if !lost.Lost || lost.PaneID != nil || !lost.Active() {
		t.Errorf("lost=%v pane=%v active=%v: the run is still live, its pane is not",
			lost.Lost, lost.PaneID, lost.Active())
	}
	if lost.LostReason != "pane no longer exists" || lost.Stage() != "lost" {
		t.Errorf("reason=%q stage=%q", lost.LostReason, lost.Stage())
	}

	revived := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunLost, d{"reason": "gone"}),
		evt(events.RunRevived, d{"pane_id": "terminal_21", "tab_id": 5}),
	})
	if revived.Lost || revived.PaneID == nil || *revived.PaneID != "terminal_21" {
		t.Errorf("lost=%v pane=%v, want a live run on terminal_21", revived.Lost, revived.PaneID)
	}
	if revived.LostReason != "" {
		t.Errorf("lost_reason = %q, want cleared with the loss", revived.LostReason)
	}
}

// --- tolerance -------------------------------------------------------------

func TestUnknownEventsAndJunkPayloadsDoNotBreakReplay(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt("something.new", d{"whatever": 1}),
		evt(events.RunPRState, d{"number": "not-a-number", "state": "bogus", "ci": "bogus"}),
	})

	if state.PR == nil {
		t.Fatal("pr = nil: the event still folds, its unreadable fields just take defaults")
	}
	if state.PR.State != PrOpen || state.PR.CI != CiUnknown {
		t.Errorf("state/ci = (%q, %q), want the defaults", state.PR.State, state.PR.CI)
	}
}

// TestTheJournalClockOnlyMovesOnARecordThatCarriesOne is `if record.ts:` in
// replay's own loop — an empty timestamp must not clear the clock back to empty.
func TestTheJournalClockOnlyMovesOnARecordThatCarriesOne(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		tsEvt(events.RunBeadClosed, events.ActorScheduler, "", d{}),
	})

	if state.LastEventTS != foldTS {
		t.Errorf("last_event_ts = %q, want %q kept", state.LastEventTS, foldTS)
	}
	if !state.BeadClosed {
		t.Error("the unstamped record still has to fold")
	}
}

// --- the fetch clock, per fleet -------------------------------------------

func TestASecondFetchReplacesThatFleetsClockRatherThanStacking(t *testing.T) {
	later := "2026-07-28T12:05:00Z"
	state := Replay("_scheduler", []events.Event{
		evt(events.WorktreesFetched, d{"domain": "agentic"}),
		tsEvt(events.WorktreesFetched, events.ActorScheduler, later, d{"domain": "agentic"}),
	})

	want := []Fetch{{Domain: "agentic", At: later}}
	if !reflect.DeepEqual(state.Fetches, want) {
		t.Errorf("fetches = %+v, want %+v", state.Fetches, want)
	}
}

func TestAFetchThatFailedStillMovesTheClock(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.WorktreesFetched, d{"domain": "agentic", "error": "could not resolve host"}),
	})

	if len(state.Fetches) != 1 || state.Fetches[0].At != foldTS {
		t.Errorf("fetches = %+v: the clock records that we WENT, not that we came back with "+
			"anything — a remote that is down must cost one fetch per interval, not one "+
			"per tick", state.Fetches)
	}
}

// TestAnUnstampedFetchIsNotRecordedAtAll: the clock IS the timestamp, so a record
// without one has nothing to say.
func TestAnUnstampedFetchIsNotRecordedAtAll(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		tsEvt(events.WorktreesFetched, events.ActorScheduler, "", d{"domain": "agentic"}),
	})
	if len(state.Fetches) != 0 {
		t.Errorf("fetches = %+v, want none", state.Fetches)
	}
}

// --- the per-domain reset and prompt clocks -------------------------------

func TestALegacyCompactionFoldsToBothTheScalarsAndTheEmptyDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.SchedulerCompacted, d{"nonce": "abc123"}),
	})

	if state.CompactedAt != foldTS || state.CompactNonce != "abc123" {
		t.Errorf("scalars = (%q, %q), want (%q, abc123)", state.CompactedAt, state.CompactNonce, foldTS)
	}
	want := []Compaction{{Domain: "", At: foldTS, Nonce: "abc123"}}
	if !reflect.DeepEqual(state.Compactions, want) {
		t.Errorf("compactions = %+v, want %+v", state.Compactions, want)
	}
	if got := state.CompactedFor(""); !reflect.DeepEqual(got, want[0]) {
		t.Errorf("compacted_for(\"\") = %+v, want %+v", got, want[0])
	}
}

func TestALegacyPromptsSeenFoldsToBothTheScalarAndTheEmptyDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.SchedulerPromptsSeen, d{"supervisor": "hash1"}),
	})

	if state.PromptsSupervisor != "hash1" {
		t.Errorf("prompts_supervisor = %q, want hash1", state.PromptsSupervisor)
	}
	want := []PromptsSeen{{Domain: "", Supervisor: "hash1"}}
	if !reflect.DeepEqual(state.PromptsSeen, want) {
		t.Errorf("prompts_seen = %+v, want %+v", state.PromptsSeen, want)
	}
}

// --- ORDER, which is the whole reason the fold keeps slices ---------------

// TestReassigningAFleetsClockDoesNotMoveItInTheOutputOrder is the test that
// fails if somebody swaps the ordered slices for a plain Go map plus a sort at
// the boundary.
//
// REASSIGNMENT KEEPS THE FIRST SLOT while holding the NEWER value. Sorting is a DIFFERENT order (it would move "agentic" ahead of "rust"
// below), and store's health aggregation resolves ties by iteration order, so a
// sorted fold would silently attribute the oldest open episode to the wrong
// domain while looking perfectly deterministic.
func TestReassigningAFleetsClockDoesNotMoveItInTheOutputOrder(t *testing.T) {
	later := "2026-07-28T12:05:00Z"

	fetches := Replay("_scheduler", []events.Event{
		evt(events.WorktreesFetched, d{"domain": "rust"}),
		evt(events.WorktreesFetched, d{"domain": "agentic"}),
		tsEvt(events.WorktreesFetched, events.ActorScheduler, later, d{"domain": "rust"}),
	}).Fetches
	wantFetches := []Fetch{{Domain: "rust", At: later}, {Domain: "agentic", At: foldTS}}
	if !reflect.DeepEqual(fetches, wantFetches) {
		t.Errorf("fetches = %+v, want %+v (rust keeps the first slot with the newer clock)",
			fetches, wantFetches)
	}

	healths := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "r1"}),
		evt(events.SchedulerTickFailed, d{"domain": "agentic", "error": "a1"}),
		tsEvt(events.SchedulerTickFailed, events.ActorScheduler, later, d{"domain": "rust", "error": "r2"}),
	}).Healths
	wantHealths := []Health{
		{Domain: "rust", FailingSince: later, Error: "r2"},
		{Domain: "agentic", FailingSince: foldTS, Error: "a1"},
	}
	if !reflect.DeepEqual(healths, wantHealths) {
		t.Errorf("healths = %+v, want %+v", healths, wantHealths)
	}

	compactions := Replay("_scheduler", []events.Event{
		evt(events.SchedulerCompacted, d{"domain": "rust", "nonce": "r1"}),
		evt(events.SchedulerCompacted, d{"domain": "agentic", "nonce": "a1"}),
		tsEvt(events.SchedulerCompacted, events.ActorScheduler, later, d{"domain": "rust", "nonce": "r2"}),
	}).Compactions
	wantCompactions := []Compaction{
		{Domain: "rust", At: later, Nonce: "r2"},
		{Domain: "agentic", At: foldTS, Nonce: "a1"},
	}
	if !reflect.DeepEqual(compactions, wantCompactions) {
		t.Errorf("compactions = %+v, want %+v", compactions, wantCompactions)
	}

	prompts := Replay("_scheduler", []events.Event{
		evt(events.SchedulerPromptsSeen, d{"domain": "rust", "supervisor": "r1"}),
		evt(events.SchedulerPromptsSeen, d{"domain": "agentic", "supervisor": "a1"}),
		evt(events.SchedulerPromptsSeen, d{"domain": "rust", "supervisor": "r2"}),
	}).PromptsSeen
	wantPrompts := []PromptsSeen{{Domain: "rust", Supervisor: "r2"}, {Domain: "agentic", Supervisor: "a1"}}
	if !reflect.DeepEqual(prompts, wantPrompts) {
		t.Errorf("prompts_seen = %+v, want %+v", prompts, wantPrompts)
	}
}

// TestAPoppedEpisodeComesBackAtTheEnd pins that
// pop-then-reinsert APPENDS, because the pop releases the slot. It matters here
// because a recovery pops one domain, and a later failure for that domain must
// then sort behind the domains still failing.
func TestAPoppedEpisodeComesBackAtTheEnd(t *testing.T) {
	later := "2026-07-28T12:05:00Z"
	healths := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "r1"}),
		evt(events.SchedulerTickFailed, d{"domain": "agentic", "error": "a1"}),
		evt(events.SchedulerTickRecovered, d{"domain": "rust"}),
		tsEvt(events.SchedulerTickFailed, events.ActorScheduler, later, d{"domain": "rust", "error": "r2"}),
	}).Healths

	want := []Health{
		{Domain: "agentic", FailingSince: foldTS, Error: "a1"},
		{Domain: "rust", FailingSince: later, Error: "r2"},
	}
	if !reflect.DeepEqual(healths, want) {
		t.Errorf("healths = %+v, want %+v: the recovery released rust's slot, so its next "+
			"episode joins at the end", healths, want)
	}
}

// TestQuestionsAndTalliesEmitInInsertionOrder covers the two output slices built
// from the questions and tallies collections, including the reassignment
// case for each: re-asking a question and re-failing a bead must not reorder
// them.
func TestQuestionsAndTalliesEmitInInsertionOrder(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		workerEvt(events.InputRequested, d{"question_id": "q2", "question": "second asked"}),
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "first asked"}),
		workerEvt(events.InputRequested, d{"question_id": "q2", "question": "q2 again"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-y"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-y"}),
	})

	gotQuestions := []string{}
	for _, question := range state.Questions {
		gotQuestions = append(gotQuestions, question.ID+"="+question.Text)
	}
	wantQuestions := []string{"q2=q2 again", "q1=first asked"}
	if !reflect.DeepEqual(gotQuestions, wantQuestions) {
		t.Errorf("questions = %v, want %v", gotQuestions, wantQuestions)
	}

	gotBeads := []string{}
	for _, entry := range state.BeadAttempts {
		gotBeads = append(gotBeads, entry.Bead)
	}
	if want := []string{"tevel-y", "tevel-x"}; !reflect.DeepEqual(gotBeads, want) {
		t.Errorf("bead_attempts = %v, want %v", gotBeads, want)
	}
}

// TestMoleculeFlatteningPreservesFirstSeenOrderAcrossMolecules: the ignored-bead
// list is a flattening dedupe over the molecules, which keeps the FIRST sighting's position. Two molecules sharing a
// bead must therefore leave it where the first one put it.
func TestMoleculeFlatteningPreservesFirstSeenOrderAcrossMolecules(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "mol-b", "beads": []any{"shared", "b1"}}),
		evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"shared", "a1"}}),
	})

	want := []string{"mol-b", "shared", "b1", "mol-a", "a1"}
	if !reflect.DeepEqual(state.IgnoredBeads, want) {
		t.Errorf("ignored_beads = %#v, want %#v", state.IgnoredBeads, want)
	}
}

// --- the fold, pinned to a golden ------------------------------------------
