// The fold, branch by branch.
package model

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// d is the payload shorthand these tests use, for event payloads.
type d = map[string]any

// foldTS is the timestamp the evt helper stamps on every record it builds.
const foldTS = "2026-07-28T12:00:00Z"

// evt builds a scheduler-actored event.
func evt(name string, data d) events.Event {
	return tsEvt(name, events.ActorScheduler, foldTS, data)
}

// workerEvt is the same with the worker actor, which is what makes a
// record read as a pane's own report.
func workerEvt(name string, data d) events.Event {
	return tsEvt(name, events.ActorWorker, foldTS, data)
}

func tsEvt(name, actor, ts string, data d) events.Event {
	if data == nil {
		data = d{}
	}
	return events.Event{Run: "tevel-a1", Actor: actor, Event: name, Data: data, TS: ts}
}

// --- 3a: the failure episode, and the two things that close one -------------

func TestALegacyTickFailureFoldsToBothTheScalarsAndTheEmptyDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"error": "missing pane_id"}),
	})

	if state.TickFailedAt != foldTS || state.TickFailure != "missing pane_id" {
		t.Fatalf("scalars: got (%q, %q), want (%q, %q) — a journal written by today's "+
			"code carries no domain key and must still populate these exactly as before",
			state.TickFailedAt, state.TickFailure, foldTS, "missing pane_id")
	}
	want := []Health{{Domain: "", FailingSince: foldTS, Error: "missing pane_id"}}
	if !reflect.DeepEqual(state.Healths, want) {
		t.Errorf("healths = %+v, want %+v (the per-domain read is purely additive, keyed \"\")",
			state.Healths, want)
	}
}

func TestADomainScopedRecoveryClearsOnlyThatDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "agentic", "error": "agentic broke"}),
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "rust broke"}),
		evt(events.SchedulerTickRecovered, d{"domain": "agentic", "failures": 1, "last_error": "x"}),
	})

	if len(state.Healths) != 1 || state.Healths[0].Domain != "rust" {
		t.Errorf("healths = %+v, want rust's episode only — the recovery named agentic",
			state.Healths)
	}
	// The scalars are unaffected by domain: they clear on ANY recovery, exactly
	// as they did before domains existed.
	if state.TickFailedAt != "" {
		t.Errorf("tick_failed_at = %q, want cleared", state.TickFailedAt)
	}
}

func TestARecoveryWithNoDomainClearsTheEmptyDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"error": "legacy broke"}),
		evt(events.SchedulerTickRecovered, d{"failures": 1, "last_error": "legacy broke"}),
	})

	if len(state.Healths) != 0 || state.TickFailedAt != "" || state.TickFailure != "" {
		t.Errorf("got healths=%+v scalars=(%q,%q), want everything cleared — a missing "+
			"domain means \"\", exactly as worktrees.fetched reads one",
			state.Healths, state.TickFailedAt, state.TickFailure)
	}
}

// TestSchedulerStartedClearsEveryDomainsEpisode pins that a fresh
// supervising process closes every open episode, and is the ONLY thing besides a
// recovery that can close any. The tick-health counter is per-process, so a
// recovery is only ever written by the process that was failing — a loop that
// died mid-episode (a fatal start, a Ctrl-C, a SIGKILL, a reboot) never writes
// one, and without this closer the board reports a healthy fleet as failing
// forever.
func TestSchedulerStartedClearsEveryDomainsEpisode(t *testing.T) {
	journal := []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "agentic", "error": "a"}),
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "r"}),
	}

	failing := Replay("_scheduler", journal)
	if len(failing.Healths) != 2 {
		t.Fatalf("precondition: healths = %+v, want two open episodes", failing.Healths)
	}

	// A recovery would close ONE of them; the fresh supervisor closes both.
	recovered := Replay("_scheduler", append(append([]events.Event{}, journal...),
		evt(events.SchedulerTickRecovered, d{"domain": "agentic"})))
	if len(recovered.Healths) != 1 {
		t.Errorf("a recovery closed %d episodes, want exactly the one it named", 2-len(recovered.Healths))
	}

	started := Replay("_scheduler", append(append([]events.Event{}, journal...),
		evt(events.SchedulerStarted, d{"pid": 4242})))
	if len(started.Healths) != 0 {
		t.Errorf("healths = %+v after scheduler.started, want every domain cleared — a "+
			"fresh supervisor supersedes every episode", started.Healths)
	}
	if started.TickFailedAt != "" || started.TickFailure != "" {
		t.Errorf("scalars = (%q, %q) after scheduler.started, want both cleared",
			started.TickFailedAt, started.TickFailure)
	}
}

// TestAnUnstampedFailureDoesNotRestampAnOpenEpisode pins what the
// record-timestamp-or-existing-since fallback really does, in BOTH directions, because the
// half of it that reads as intuitive is not the half that is true.
//
// The rule:
//
//	stamped second failure   -> FailingSince MOVES to the later stamp
//	unstamped second failure -> FailingSince KEEPS the first one
//
// So the fallback is for a missing timestamp, NOT a "first write wins" rule.
// In practice the writer emits tick_failed once per EPISODE, so the moving case
// is a hand-written or replayed line rather than the loop's own behaviour — but
// "the episode began then, so never restamp" would be wrong on exactly that
// line. Note the error text is separately
// governed by stringField: an unstamped record with no `error` key keeps the previous
// complaint.
func TestAnUnstampedFailureDoesNotRestampAnOpenEpisode(t *testing.T) {
	later := "2026-07-28T12:30:00Z"
	restamped := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "first"}),
		tsEvt(events.SchedulerTickFailed, events.ActorScheduler, later, d{"domain": "rust", "error": "second"}),
	})

	if len(restamped.Healths) != 1 {
		t.Fatalf("healths = %+v, want one episode", restamped.Healths)
	}
	if got := restamped.Healths[0].FailingSince; got != later {
		t.Errorf("failing_since = %q, want the later stamp %q — a record that carries a "+
			"timestamp moves it", got, later)
	}
	if got := restamped.Healths[0].Error; got != "second" {
		t.Errorf("error = %q, want the latest complaint %q", got, "second")
	}

	unstamped := Replay("_scheduler", []events.Event{
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "first"}),
		tsEvt(events.SchedulerTickFailed, events.ActorScheduler, "", d{"domain": "rust"}),
	})
	if got := unstamped.Healths[0].FailingSince; got != foldTS {
		t.Errorf("failing_since = %q after an UNSTAMPED failure, want %q kept", got, foldTS)
	}
	if got := unstamped.Healths[0].Error; got != "first" {
		t.Errorf("error = %q, want %q kept: an absent key keeps the previous value", got, "first")
	}
	if got := unstamped.TickFailedAt; got != foldTS {
		t.Errorf("tick_failed_at = %q, want %q — the scalar takes the same rule", got, foldTS)
	}
}

// --- 3b: the three marker/retraction pairs ---------------------------------

func TestABlockedRunKeepsItsPaneAndSaysSo(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "Deploy the MCP"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.RunBlocked, d{
			"reason": "needs the account first", "blocked_by": []any{"tevel-7brd"},
		}),
	})

	if !state.Blocked {
		t.Fatal("blocked = false, want true")
	}
	if !reflect.DeepEqual(state.BlockedBy, []string{"tevel-7brd"}) {
		t.Errorf("blocked_by = %#v, want [tevel-7brd]", state.BlockedBy)
	}
	if state.BlockedSource != events.ActorWorker {
		t.Errorf("blocked_source = %q, want the reporting actor %q", state.BlockedSource, events.ActorWorker)
	}
	if state.BlockedReason != "needs the account first" || state.BlockedAt != foldTS {
		t.Errorf("reason/at = (%q, %q), want (%q, %q)",
			state.BlockedReason, state.BlockedAt, "needs the account first", foldTS)
	}
	if state.Stage() != "blocked" {
		t.Errorf("stage = %q, want blocked", state.Stage())
	}
	// Blocked is orthogonal to lifecycle: the pane and the claim are still held.
	if !state.Active() || state.PaneID == nil || *state.PaneID != "terminal_11" {
		t.Errorf("active=%v pane=%v, want a live run still holding terminal_11",
			state.Active(), state.PaneID)
	}
}

func TestUnblockingClearsEveryTraceOfTheBlock(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		workerEvt(events.RunBlocked, d{
			"reason": "waiting on tevel-7brd", "blocked_by": []any{"tevel-7brd"},
		}),
		evt(events.RunUnblocked, d{"reason": "tevel-7brd closed"}),
	})

	if state.Blocked || len(state.BlockedBy) != 0 || state.BlockedReason != "" ||
		state.BlockedSource != "" || state.BlockedAt != "" {
		t.Errorf("got %+v, want every field of the marker cleared — a stale reason on a "+
			"run that is no longer blocked is a lie with a timestamp on it",
			[]any{state.Blocked, state.BlockedBy, state.BlockedReason, state.BlockedSource, state.BlockedAt})
	}
}

func TestAMalformedBlockedPayloadDoesNotShatterIntoCharacters(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunBlocked, d{"reason": "?", "blocked_by": "tevel-7brd"}),
	})

	if !state.Blocked {
		t.Error("blocked = false: a malformed blocker list must not lose the block itself")
	}
	if len(state.BlockedBy) != 0 {
		t.Errorf("blocked_by = %#v, want empty — a bare string must not iterate character "+
			"by character into a list of single-letter blockers", state.BlockedBy)
	}
}

// TestABlockedPayloadWithoutBlockedByResetsTheListButKeepsTheReason pins the
// ASYMMETRY: the reason survives a payload
// that does not carry one, the id list does not. The list is the reporter's own
// knowledge of the blockers at the moment it reported, so a later report naming
// none is not a claim the old ones still hold.
func TestABlockedPayloadWithoutBlockedByResetsTheListButKeepsTheReason(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunBlocked, d{"reason": "waiting on tevel-7brd", "blocked_by": []any{"tevel-7brd"}}),
		evt(events.RunBlocked, d{}),
	})

	if state.BlockedReason != "waiting on tevel-7brd" {
		t.Errorf("blocked_reason = %q, want the previous reason kept (absent key -> keep)",
			state.BlockedReason)
	}
	if len(state.BlockedBy) != 0 {
		t.Errorf("blocked_by = %#v, want reset — unlike the reason, an absent list clears it",
			state.BlockedBy)
	}
}

// TestAnActorlessSecondBlockKeepsTheEarlierSource pins the `or previous` on
// BlockedSource — the `if record.Actor != ""` guard — which nothing else does.
//
// A record with no `actor` at all is reachable: a missing journal key reads as "", so a hand-written journal line, or one written by a future
// writer that forgot the field, produces exactly this. The second, actorless block keeps `worker` as the source while its
// reason and its timestamp both move — an unstamped record is not a claim that
// NOBODY reported the block, and attributing a block to nobody loses the one
// thing that says whether the pane noticed it itself or `bd` did.
func TestAnActorlessSecondBlockKeepsTheEarlierSource(t *testing.T) {
	later := "2026-07-28T12:30:00Z"
	state := Replay("tevel-a1", []events.Event{
		workerEvt(events.RunBlocked, d{"reason": "needs the account first"}),
		tsEvt(events.RunBlocked, "", later, d{"reason": "still needs the account"}),
	})

	if state.BlockedSource != events.ActorWorker {
		t.Errorf("blocked_source = %q, want %q kept: an actorless record does not overwrite "+
			"the reporter with nobody", state.BlockedSource, events.ActorWorker)
	}
	if state.BlockedReason != "still needs the account" || state.BlockedAt != later {
		t.Errorf("reason/at = (%q, %q), want the second report's own (%q, %q) — only the "+
			"SOURCE keeps its previous value", state.BlockedReason, state.BlockedAt,
			"still needs the account", later)
	}

	// The other direction: with nothing previous to keep, an actorless block is
	// attributed to nobody rather than to a guess.
	firstActorless := Replay("tevel-a1", []events.Event{
		tsEvt(events.RunBlocked, "", foldTS, d{"reason": "needs the account first"}),
	})
	if firstActorless.BlockedSource != "" {
		t.Errorf("blocked_source = %q, want empty for a first, actorless block",
			firstActorless.BlockedSource)
	}
}

func TestAnExhaustedRunKeepsItsPaneAndSaysWhy(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "Register PBS storage"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.RunExhausted, d{
			"reason": "verifier refuted 3 of 3 rounds", "node": "pkg-pbs-storage-docs.verify",
		}),
	})

	if !state.Exhausted || state.ExhaustedReason != "verifier refuted 3 of 3 rounds" ||
		state.ExhaustedNode != "pkg-pbs-storage-docs.verify" ||
		state.ExhaustedSource != events.ActorWorker || state.ExhaustedAt != foldTS {
		t.Errorf("got %+v", []any{state.Exhausted, state.ExhaustedReason, state.ExhaustedNode,
			state.ExhaustedSource, state.ExhaustedAt})
	}
	if state.Stage() != "exhausted" {
		t.Errorf("stage = %q, want exhausted", state.Stage())
	}
	if !state.Active() || state.PaneID == nil {
		t.Error("an exhausted run keeps its pane and its claim: the evidence is in the worktree")
	}
}

func TestResumingClearsEveryTraceOfTheExhaustion(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		workerEvt(events.RunExhausted, d{"reason": "CI red 5 times", "node": "ci"}),
		evt(events.RunResumed, d{"reason": "flake, retried by hand"}),
	})

	if state.Exhausted || state.ExhaustedReason != "" || state.ExhaustedNode != "" ||
		state.ExhaustedSource != "" || state.ExhaustedAt != "" {
		t.Errorf("got %+v, want every field of the marker cleared",
			[]any{state.Exhausted, state.ExhaustedReason, state.ExhaustedNode,
				state.ExhaustedSource, state.ExhaustedAt})
	}
}

// TestAnUnstampedSecondStallKeepsTheEarlierClock pins the `if record.TS != ""`
// on StalledAt, the twin of the BlockedSource guard above and of the
// tick-failure episode's own `or existing`.
//
// StalledAt is when the pane was first judged frozen, and it is read as an
// elapsed time. An unstamped second observation writing record.TS through
// unconditionally would blank it, and a blank clock reads as the epoch — a stall
// that appears to have been going on since 1970. The earlier stamp is kept, while the reason (governed by stringField, not by
// this guard) follows its own absent-key rule.
func TestAnUnstampedSecondStallKeepsTheEarlierClock(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunStalled, d{"reason": "screen unchanged for 900s"}),
		tsEvt(events.RunStalled, events.ActorScheduler, "", d{}),
	})

	if !state.Stalled || state.StalledAt != foldTS {
		t.Errorf("stalled=%v stalled_at=%q, want true/%q kept: only a record that carries a "+
			"timestamp may move the clock the stall's age is read off",
			state.Stalled, state.StalledAt, foldTS)
	}
	if state.StalledReason != "screen unchanged for 900s" {
		t.Errorf("stalled_reason = %q, want the previous reason kept (absent key -> keep)",
			state.StalledReason)
	}

	// The other direction: a FIRST stall with no timestamp has no clock to keep,
	// and records none rather than inventing one.
	unstamped := Replay("tevel-a1", []events.Event{
		tsEvt(events.RunStalled, events.ActorScheduler, "", d{"reason": "frozen"}),
	})
	if !unstamped.Stalled || unstamped.StalledAt != "" {
		t.Errorf("stalled=%v stalled_at=%q, want true/empty", unstamped.Stalled, unstamped.StalledAt)
	}
}

func TestUnstallingClearsEveryTraceOfTheStall(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunStalled, d{"reason": "screen unchanged for 900s"}),
		evt(events.RunUnstalled, d{}),
	})

	if state.Stalled || state.StalledReason != "" || state.StalledAt != "" {
		t.Errorf("got (%v, %q, %q), want every field cleared",
			state.Stalled, state.StalledReason, state.StalledAt)
	}
}

// TestTheThreeMarkerPairsAreIndependent covers all six retractions
// (unblocking does not clear an exhaustion, and so on):
// different facts with different cures, and the scheduler clears blocks on its
// own, so a retraction that took a sibling marker down with it would silently
// discard something a person still has to look at.
func TestTheThreeMarkerPairsAreIndependent(t *testing.T) {
	allThree := []events.Event{
		workerEvt(events.RunExhausted, d{"reason": "ran out of verifier rounds"}),
		workerEvt(events.RunBlocked, d{"blocked_by": []any{"tevel-7brd"}}),
		evt(events.RunStalled, d{"reason": "frozen"}),
	}

	for _, tc := range []struct {
		retraction              string
		blocked, exhausted, ill bool
	}{
		{events.RunUnblocked, false, true, true},
		{events.RunResumed, true, false, true},
		{events.RunUnstalled, true, true, false},
	} {
		t.Run(tc.retraction, func(t *testing.T) {
			state := Replay("tevel-a1", append(append([]events.Event{}, allThree...),
				evt(tc.retraction, d{"reason": "dealt with"})))
			if state.Blocked != tc.blocked || state.Exhausted != tc.exhausted || state.Stalled != tc.ill {
				t.Errorf("(blocked, exhausted, stalled) = (%v, %v, %v), want (%v, %v, %v)",
					state.Blocked, state.Exhausted, state.Stalled, tc.blocked, tc.exhausted, tc.ill)
			}
		})
	}
}

// --- 3c: the marker that is deliberately UNPAIRED --------------------------

// rebaseGuardPrefix is the state the 3c guard below replays each candidate
// retraction over, and it is a PREPARED state rather than a bare conflicted flag
// for one reason: six branches (bead.attempt_failed, molecule.poured,
// focus.bead_allowed, input.requested, input.answered and worker.pr) return early
// unless the fold already holds something for their payload to act on, and a
// branch that returns before its body has not been tested at all — it no-ops for
// the wrong reason and the guard passes vacuously.
//
// So every collection the fold keeps is populated with the very keys widePayload
// names (question q1, molecule root mol-z, bead tally tevel-z, an open episode
// for domain agentic, a PR, a focus), every retractable marker is set so the
// retraction branches have something to clear, and the conflicted flag is set
// LAST so the assertion is about what follows it.
func rebaseGuardPrefix() []events.Event {
	return []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "t", "domain": "rust"}),
		evt(events.RunWorktreeReady, d{"path": "/wt/a1", "branch": "sched/a1"}),
		evt(events.RunSpawned, d{
			"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1",
			"source_fingerprint": "src-1", "prompt_fingerprint": "prompt-1",
		}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1", "phase": "implementing"}),
		evt(events.RunPRState, d{"number": 531, "state": "open", "ci": "pending"}),
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "which env?"}),
		// Poured with an arm widePayload does NOT name, so a second report for the
		// same root has a bead to accumulate rather than being indistinguishable
		// from this one.
		evt(events.MoleculePoured, d{"root": "mol-z", "beads": []any{"mol-z.arm"}}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-z", "reason": "dead worker", "archive": "/a/1"}),
		evt(events.FocusSet, d{"epic": "tevel-e1", "set_by": "aaron"}),
		evt(events.SchedulerTickFailed, d{"domain": "agentic", "error": "boom"}),
		evt(events.SchedulerCompacted, d{"domain": "agentic", "nonce": "n1"}),
		evt(events.SchedulerPromptsSeen, d{"domain": "agentic", "supervisor": "sup-1"}),
		evt(events.WorktreesFetched, d{"domain": "agentic"}),
		workerEvt(events.RunBlocked, d{"reason": "blocked", "blocked_by": []any{"tevel-7brd"}}),
		workerEvt(events.RunExhausted, d{"reason": "out of rounds", "node": "verify"}),
		evt(events.RunStalled, d{"reason": "frozen"}),
		// Set for the same reason RunStalled above is: so RunMemoryRecovered
		// has a latch to clear and reaches its body instead of no-opping.
		evt(events.RunMemoryWedged, d{"detail": "unreclaimable 8550 MB >= MemoryHigh 8192 MB"}),
		// Set for the same reason: so RunHandoffUnstuck reaches its body.
		evt(events.RunHandoffStuck, d{"kind": "home-pane", "reason": "kept"}),
		evt(events.RunRebaseConflicted, d{"base": "origin/main", "reason": "CONFLICT"}),
	}
}

// replayOverTheRebaseGuardsPrefix folds one candidate event, carrying the shared
// widePayload, onto rebaseGuardPrefix. ActorWorker because it is the most
// permissive actor: nothing is hidden by the record being ignorable, and the
// worker-exit identity gate accepts it (widePayload's `spawn` is the prefix's
// current token).
func replayOverTheRebaseGuardsPrefix(name string) RunState {
	return Replay("tevel-a1", append(rebaseGuardPrefix(),
		tsEvt(name, events.ActorWorker, "2026-07-28T13:00:00Z", widePayload)))
}

// TestNoVocabularyEventRetractsAConflictedRebase guards that the
// asymmetry is DELIBERATE, so nothing may quietly "complete the pattern" by
// teaching some other event to clear the flag. The escape hatch is that the run
// itself is transient — a human who wants the branch moved rebases it in the
// worktree by hand — not a run.rebase_resolved nobody would write.
//
// It enumerates events.KnownEvents() rather than a literal list, so an event
// added later is covered the moment it joins the vocabulary — and it replays each
// one over a PREPARED state with the full widePayload, because a guard whose
// candidate events return early before their bodies proves nothing about them.
// TestTheRebaseGuardsPayloadReachesEveryFoldedBranch below is what keeps that
// property from rotting.
// @spec-ref: openspec/specs/lotan/journal/spec.md#Targeted worker sync journals `run.synced`
func TestNoVocabularyEventRetractsAConflictedRebase(t *testing.T) {
	for _, name := range events.KnownEvents() {
		if !replayOverTheRebaseGuardsPrefix(name).RebaseConflicted {
			t.Errorf("%s cleared rebase_conflicted: the fact is deliberately unpaired, and "+
				"the only escape hatch is the run itself ending", name)
		}
	}
}

// --- 3d: focus allowances are scoped to the focus they were granted under ---

func TestFocusSetRecordsTheEpicWhoAndWhen(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		tsEvt(events.FocusSet, events.ActorHuman, foldTS, d{
			"epic": "tevel-e1", "set_by": "aaron", "note": "ship the feature",
		}),
	})

	want := Focus{Epic: "tevel-e1", SetAt: foldTS, SetBy: "aaron", Note: "ship the feature"}
	if firstDrain(state) == nil || !reflect.DeepEqual(*firstDrain(state), want) {
		t.Errorf("focus = %+v, want %+v", firstDrain(state), want)
	}
}

// TestFocusSetWithNoEpicChangesNothing: there is no such thing as being focused
// on nothing, and the event that ENDS a focus is focus.cleared.
func TestFocusSetWithNoEpicChangesNothing(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "tevel-e1"}),
		evt(events.FocusSet, d{"note": "oops"}),
	})

	if firstDrain(state) == nil || firstDrain(state).Epic != "tevel-e1" {
		t.Errorf("focus = %+v, want the existing focus untouched", firstDrain(state))
	}
}

// TestASecondFocusReplacesTheFirstAndDropsItsAllowances pins that a second focus
// replaces the first and drops its allowances.
//
// An allowance is a human clearing ONE `no-auto` bead by name — the one thing
// focus does not waive, because it is somebody having looked at that bead and
// said "not without me". It is given for a drain, not for a bead forever.
func TestASecondFocusReplacesTheFirstAndDropsItsAllowances(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "tevel-e1"}),
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.1"}),
		evt(events.FocusSet, d{"epic": "tevel-e2"}),
	})

	if firstDrain(state) == nil {
		t.Fatal("focus = nil, want the new focus")
	}
	if firstDrain(state).Epic != "tevel-e2" {
		t.Errorf("epic = %q, want tevel-e2 — a second focus replaces rather than stacks",
			firstDrain(state).Epic)
	}
	if len(firstDrain(state).Allowed) != 0 {
		t.Errorf("allowed = %#v, want empty: an allowance given for one drain must not "+
			"carry into the next one months later", firstDrain(state).Allowed)
	}
}

func TestAnAllowanceWithNoFocusIsDropped(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.1"}),
	})

	if firstDrain(state) != nil {
		t.Errorf("focus = %+v, want nil: an allowance for a bead nobody is focused on has "+
			"nothing to attach to, and inventing a focus to hold it would be worse", firstDrain(state))
	}
}

// TestAnAllowanceIsRecordedOnceAndAnEmptyBeadIsIgnored pins the two remaining guards on the branch.
func TestAnAllowanceIsRecordedOnceAndAnEmptyBeadIsIgnored(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "tevel-e1"}),
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.1"}),
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.1"}),
		evt(events.FocusBeadAllowed, d{"bead": ""}),
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.2"}),
	})

	if firstDrain(state) == nil {
		t.Fatal("focus = nil")
	}
	if want := []string{"tevel-e1.1", "tevel-e1.2"}; !reflect.DeepEqual(firstDrain(state).Allowed, want) {
		t.Errorf("allowed = %#v, want %#v (no duplicate, no empty entry, in order)",
			firstDrain(state).Allowed, want)
	}
}

func TestAStaleClearNamingThePreviousEpicLeavesTheNewFocusAlone(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "tevel-e1"}),
		evt(events.FocusSet, d{"epic": "tevel-e2"}),
		evt(events.FocusCleared, d{"epic": "tevel-e1", "reason": "drained"}),
	})

	if firstDrain(state) == nil || firstDrain(state).Epic != "tevel-e2" {
		t.Errorf("focus = %+v, want tevel-e2 still focused: an auto-clear noticing the OLD "+
			"epic closed, arriving a tick after somebody re-focused, must not silently "+
			"cancel the new focus", firstDrain(state))
	}
}

// TestAClearNamingNoEpicEndsWhateverIsCurrent is the by-hand case: `focus
// clear` with no epic ends the focus that is running.
func TestAClearNamingNoEpicEndsWhateverIsCurrent(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "tevel-e2"}),
		evt(events.FocusCleared, d{"reason": "by hand"}),
	})

	if firstDrain(state) != nil {
		t.Errorf("focus = %+v, want nil", firstDrain(state))
	}
}

// TestClearingTheFocusFoldsNothingButTheFocus pins the SUCCESSFUL-CLEAR PATH of
// foldFocusCleared, which every other test of that branch leaves unguarded: they
// assert what happened to Focus and nothing about what did not happen to the
// other fifty-odd fields.
//
// That gap was observed, not supposed. Both fixtures that replay focus.cleared
// over a rich prepared state — widePayload, whose `epic` is tevel-e9, and the
// replay journal's seq 25, which names tevel-e0 — deliberately name an epic OTHER
// than the current focus, so in both the branch returns at its guard. Inserting
// `state.RebaseConflicted = false`, `state.Blocked = true`,
// `state.BeadClosed = true`, a lifecycle overwrite or `state.PaneID = nil` after
// that guard therefore survived the whole suite: the only
// code path that reaches those statements was exercised by no test that looked at
// anything but Focus.
//
// So this clears the epic the run is ACTUALLY focused on and differences the two
// states. It does so over TWO prepared states, because a difference can only be
// seen against a field that was not already at the mutated value: the 3c guard's
// own prefix has every marker SET, which hides an inserted `state.Blocked = true`
// as surely as a guard-return would, so the second baseline is the same prefix
// with all three markers retracted. The conflicted flag stays on in both — it has
// no retraction, which is the whole point of the branch this protects.
//
// Every clock is stamped foldTS, and focus.cleared is neither a worker event nor
// worker-actored, so the preamble moves nothing: Focus is the only field allowed
// to differ.
func TestClearingTheFocusFoldsNothingButTheFocus(t *testing.T) {
	retracted := append(rebaseGuardPrefix(),
		evt(events.RunUnblocked, nil), evt(events.RunResumed, nil), evt(events.RunUnstalled, nil))

	for _, tc := range []struct {
		name   string
		prefix []events.Event
	}{
		{"markers set", rebaseGuardPrefix()},
		{"markers retracted", retracted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := Replay("tevel-a1", tc.prefix)
			if firstDrain(before) == nil || firstDrain(before).Epic != "tevel-e1" {
				t.Fatalf("fixture focus = %+v, want tevel-e1 focused: this test clears the epic "+
					"the prefix is focused on, so a prefix that focuses something else would "+
					"take the branch's guard and prove nothing", firstDrain(before))
			}

			after := Replay("tevel-a1", append(append([]events.Event{}, tc.prefix...),
				tsEvt(events.FocusCleared, events.ActorHuman, foldTS,
					d{"epic": "tevel-e1", "reason": "drained"})))

			if firstDrain(after) != nil {
				t.Errorf("focus = %+v, want nil: a clear naming the current epic ends it", firstDrain(after))
			}
			if diverged := runStateDiff(before, after); !reflect.DeepEqual(diverged, []string{"Focuses"}) {
				t.Errorf("focus.cleared folded %v, want only [Focuses]: ending a focus says nothing "+
					"about the pane, the markers or the lifecycle, and a conflicted rebase in "+
					"particular is deliberately unpaired — nothing but the run ending retracts it",
					diverged)
			}
		})
	}
}

// --- 3e: bad numbers inside `data` are absorbed HERE ------------------------

// TestTheFoldReadsOnlyIntegerLiterals proves the fold's integer fields read
// ONLY an int64 JSON integer literal, end to end from journal-line bytes: a
// string, a fraction or exponent literal, a bool and a literal past int64 all
// take the default; none is parsed or truncated into a number.
//
// tab_id's default is nil (no earlier value); exit_code's is the tally's
// previous value, 3, so "took the default" and "read as 0" stay apart.
func TestTheFoldReadsOnlyIntegerLiterals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
		want  *int64 // tab_id; exit_code wants the same, or 3 when nil
	}{
		{"integer literal", `7`, int64p(7)},
		{"negative integer literal", `-7`, int64p(-7)},
		{"zero", `0`, int64p(0)},
		{"numeric string", `"7"`, nil},
		{"padded string", `" 42 "`, nil},
		{"fraction literal 7.0", `7.0`, nil},
		{"fraction literal 7.9", `7.9`, nil},
		{"exponent literal", `1e2`, nil},
		{"underscored string", `"4_2"`, nil},
		{"unicode digit string", `"٤٢"`, nil},
		{"bool", `true`, nil},
		{"past int64", `9223372036854775808`, nil},
		{"null", `null`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spawned := decodeJournalLine(t, `{"actor":"scheduler","data":{"pane_id":"p","tab_id":`+tc.token+`},`+
				`"event":"run.spawned","run":"tevel-a1","seq":1,"ts":"2026-07-28T12:00:00Z"}`)
			state := Replay("tevel-a1", []events.Event{spawned})
			switch {
			case tc.want == nil && state.TabID != nil:
				t.Errorf("tab_id %s = %d, want nil (the default)", tc.token, *state.TabID)
			case tc.want != nil && (state.TabID == nil || *state.TabID != *tc.want):
				t.Errorf("tab_id %s = %v, want %d", tc.token, state.TabID, *tc.want)
			}

			first := decodeJournalLine(t, `{"actor":"scheduler","data":{"bead":"tevel-b","exit_code":3},`+
				`"event":"bead.attempt_failed","run":"_scheduler","seq":1,"ts":"2026-07-28T12:00:00Z"}`)
			again := decodeJournalLine(t, `{"actor":"scheduler","data":{"bead":"tevel-b","exit_code":`+tc.token+`},`+
				`"event":"bead.attempt_failed","run":"_scheduler","seq":2,"ts":"2026-07-28T12:00:01Z"}`)
			scheduler := Replay(config.SchedulerRunID, []events.Event{first, again})
			want := int64(3)
			if tc.want != nil {
				want = *tc.want
			}
			if len(scheduler.BeadAttempts) != 1 {
				t.Fatalf("bead_attempts = %+v, want one tally", scheduler.BeadAttempts)
			}
			got := scheduler.BeadAttempts[0].LastExitCode
			if got == nil || *got != want {
				t.Errorf("last_exit_code after exit_code %s = %v, want %d", tc.token, got, want)
			}
		})
	}
}

// --- questions --------------------------------------------------------------

func TestAQuestionMakesTheRunNeedInputUntilItIsAnswered(t *testing.T) {
	asked := []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11"}),
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "which env?"}),
	}

	pending := Replay("tevel-a1", asked)
	if !pending.NeedsInput() || pending.Stage() != "needs-input" {
		t.Fatalf("needs_input=%v stage=%q, want true/needs-input", pending.NeedsInput(), pending.Stage())
	}

	answered := Replay("tevel-a1", append(append([]events.Event{}, asked...),
		tsEvt(events.InputAnswered, events.ActorHuman, foldTS, d{"question_id": "q1", "answer": "dev"})))
	if answered.NeedsInput() {
		t.Error("needs_input = true after the answer")
	}
	if len(answered.Questions) != 1 || answered.Questions[0].Answer == nil ||
		*answered.Questions[0].Answer != "dev" {
		t.Errorf("questions = %+v, want one answered \"dev\"", answered.Questions)
	}
}

func TestAnAnswerForAnUnknownQuestionIsIgnored(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.InputAnswered, d{"question_id": "ghost", "answer": "x"}),
	})

	if len(state.Questions) != 0 {
		t.Errorf("questions = %+v, want none: inventing a question out of an answer would "+
			"put text on the board no questioner wrote", state.Questions)
	}
}

// TestAnEmptyAnswerStillAnswersTheQuestion is what the Answer POINTER exists
// for: `pending` is a nil Answer, and the fold stores the answer as read
// (default ""), so answering with nothing still answers. Testing emptiness
// instead would leave the question waiting forever.
func TestAnEmptyAnswerStillAnswersTheQuestion(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "which env?"}),
		tsEvt(events.InputAnswered, events.ActorHuman, foldTS, d{"question_id": "q1", "answer": ""}),
	})

	if len(state.Questions) != 1 {
		t.Fatalf("questions = %+v", state.Questions)
	}
	question := state.Questions[0]
	if question.Answer == nil {
		t.Fatal("answer = nil, want a pointer to the empty string")
	}
	if *question.Answer != "" || question.Pending() {
		t.Errorf("answer=%q pending=%v, want \"\"/false", *question.Answer, question.Pending())
	}
}

// TestOptionsAreGuardedLikeBlockedBy covers the `options` read, which goes
// through elemStringList — the same call the fold makes for `blocked_by`, so both
// reads apply the same list guard (history: tevel-m9zu6.11 added the matching
// guard). Only a list yields options; every other payload yields none.
func TestOptionsAreGuardedLikeBlockedBy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload d
		want    []string
	}{
		{"a list", d{"options": []any{"dev", "prod"}}, []string{"dev", "prod"}},
		{"a list with a null in it", d{"options": []any{nil, 1}}, []string{"", "1"}},
		{"a string is dropped by the guard, not shattered", d{"options": "abc"}, nil},
		{"a map is dropped by the guard, keys and all",
			d{"options": map[string]any{"z": 1, "a": 2}}, nil},
		{"absent", d{}, nil},
		{"null", d{"options": nil}, nil},
		{"empty list", d{"options": []any{}}, nil},
		{"empty string", d{"options": ""}, nil},
		{"zero", d{"options": 0}, nil},
		{"a number yields nothing", d{"options": 5}, nil},
		{"a bool, likewise dropped", d{"options": true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := d{"question_id": "q1", "question": "?"}
			for key, value := range tc.payload {
				payload[key] = value
			}
			state := Replay("tevel-a1", []events.Event{workerEvt(events.InputRequested, payload)})
			if len(state.Questions) != 1 {
				t.Fatalf("questions = %+v", state.Questions)
			}
			if got := state.Questions[0].Options; !equalStrings(got, tc.want) {
				t.Errorf("options = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestASecondRequestForOneQuestionIDReplacesIt: the newer question wins — and because a fresh Question's answer is
// nil, re-asking makes it pending again.
func TestASecondRequestForOneQuestionIDReplacesIt(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "first"}),
		tsEvt(events.InputAnswered, events.ActorHuman, foldTS, d{"question_id": "q1", "answer": "dev"}),
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "second"}),
	})

	if len(state.Questions) != 1 {
		t.Fatalf("questions = %+v, want one entry per id", state.Questions)
	}
	if state.Questions[0].Text != "second" || !state.Questions[0].Pending() {
		t.Errorf("question = %+v, want the newer text and pending again", state.Questions[0])
	}
}

// TestAQuestionWithNoIDIsDropped: there would be no way to answer it.
func TestAQuestionWithNoIDIsDropped(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{workerEvt(events.InputRequested, d{"question": "?"})})
	if len(state.Questions) != 0 {
		t.Errorf("questions = %+v, want none", state.Questions)
	}
}

// --- molecules --------------------------------------------------------------

// TestReportingTheSameRootAgainAccumulatesLateBondedArms is the test the spec
// names as the one that catches a Map-of-VALUES holding the member set: arms are
// bonded after the pour, so the architect reports more than once, and a
// SetDefault that handed back a copy would drop everything the second report
// named.
func TestReportingTheSameRootAgainAccumulatesLateBondedArms(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "tevel-mol-tdbe", "beads": []any{"tevel-mol-p4aw"}}),
		evt(events.MoleculePoured, d{
			"root": "tevel-mol-tdbe", "beads": []any{"tevel-mol-p4aw.pkg-a.merge"},
		}),
	})

	want := []string{"tevel-mol-tdbe", "tevel-mol-p4aw", "tevel-mol-p4aw.pkg-a.merge"}
	if !reflect.DeepEqual(state.IgnoredBeads, want) {
		t.Errorf("ignored_beads = %#v, want %#v", state.IgnoredBeads, want)
	}
}

func TestForgettingAMoleculeReleasesEveryBeadItNamed(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "tevel-mol-tdbe", "beads": []any{"tevel-mol-p4aw"}}),
		evt(events.MoleculePoured, d{"root": "tevel-mol-w620", "beads": []any{"tevel-mol-yaie"}}),
		evt(events.MoleculeForgotten, d{"root": "tevel-mol-tdbe"}),
	})

	want := []string{"tevel-mol-w620", "tevel-mol-yaie"}
	if !reflect.DeepEqual(state.IgnoredBeads, want) {
		t.Errorf("ignored_beads = %#v, want %#v", state.IgnoredBeads, want)
	}
}

// TestForgettingAMoleculeKeepsLaterRootsAccumulatingInPlace pins the root
// index across a forget (tevel-m9zu6.173): dropping an EARLIER molecule shifts
// every later one down a place, so an index left pointing at the old positions
// would land the next report for a later root on the wrong molecule, or past
// the end of the slice. A forgotten root poured again appends at the end, as a
// new entry with only the beads named after the forget.
func TestForgettingAMoleculeKeepsLaterRootsAccumulatingInPlace(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"a1"}}),
		evt(events.MoleculePoured, d{"root": "mol-b", "beads": []any{"b1"}}),
		evt(events.MoleculePoured, d{"root": "mol-c", "beads": []any{"c1"}}),
		evt(events.MoleculeForgotten, d{"root": "mol-a"}),
		evt(events.MoleculeForgotten, d{"root": "mol-never-poured"}),
		evt(events.MoleculePoured, d{"root": "mol-c", "beads": []any{"c2", "c1"}}),
		evt(events.MoleculePoured, d{"root": "mol-b", "beads": []any{"b2"}}),
		evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"a2"}}),
	})

	want := []string{"mol-b", "b1", "b2", "mol-c", "c1", "c2", "mol-a", "a2"}
	if !reflect.DeepEqual(state.IgnoredBeads, want) {
		t.Errorf("ignored_beads = %#v, want %#v", state.IgnoredBeads, want)
	}
}

// TestAZeroFoldStateBuildsItsMoleculeIndexOnFirstUse covers the apply-level
// callers that pass a bare &foldState{}: the index is nil until a pour needs
// it, and a forget before any pour must not write to it.
func TestAZeroFoldStateBuildsItsMoleculeIndexOnFirstUse(t *testing.T) {
	fold := &foldState{}
	state := NewRunState("_scheduler")
	state = apply(state, evt(events.MoleculeForgotten, d{"root": "mol-a"}), fold)
	state = apply(state, evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"a1", "a1"}}), fold)
	_ = apply(state, evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"a2"}}), fold)

	if len(fold.molecules) != 1 {
		t.Fatalf("molecules = %+v, want one entry for mol-a", fold.molecules)
	}
	if want := []string{"mol-a", "a1", "a2"}; !reflect.DeepEqual(fold.molecules[0].beads, want) {
		t.Errorf("beads = %#v, want %#v", fold.molecules[0].beads, want)
	}
}

// BenchmarkReplayManyMolecules is the shape of the scheduler journal that made
// the root lookup worth indexing: one pour per Build run, few forgets, so the
// distinct roots grow with the journal. A linear root lookup makes this
// quadratic in the number of pours.
func BenchmarkReplayManyMolecules(b *testing.B) {
	const pours = 20000
	records := make([]events.Event, 0, pours)
	for i := range pours {
		root := fmt.Sprintf("tevel-wisp-%d", i)
		beads := []any{}
		for arm := range 8 {
			beads = append(beads, fmt.Sprintf("%s.%d", root, arm))
		}
		records = append(records, evt(events.MoleculePoured, d{"root": root, "beads": beads}))
	}
	b.ResetTimer()
	for range b.N {
		Replay("_scheduler", records)
	}
}

func TestAMoleculeReportWithNoRootIsIgnoredRatherThanCrashing(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"beads": []any{"tevel-a1"}}),
	})
	if len(state.IgnoredBeads) != 0 {
		t.Errorf("ignored_beads = %#v, want none", state.IgnoredBeads)
	}
}

func TestAMalformedBeadsPayloadDoesNotShatterIntoCharacters(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "tevel-mol-tdbe", "beads": "abc"}),
	})

	want := []string{"tevel-mol-tdbe"}
	if !reflect.DeepEqual(state.IgnoredBeads, want) {
		t.Errorf("ignored_beads = %#v, want %#v — a bare string must not iterate character "+
			"by character", state.IgnoredBeads, want)
	}
}

// --- per-bead attempt tallies ---------------------------------------------

func TestTwoFailuresOfTheSameBeadAccumulateInOrder(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.BeadAttemptFailed, d{
			"bead": "tevel-x", "reason": "dead worker", "exit_code": 1, "archive": "/a/1",
		}),
		evt(events.BeadAttemptFailed, d{
			"bead": "tevel-x", "reason": "dead worker", "exit_code": 129, "archive": "/a/2",
		}),
	})

	if len(state.BeadAttempts) != 1 {
		t.Fatalf("bead_attempts = %+v, want one entry per bead", state.BeadAttempts)
	}
	entry := state.BeadAttempts[0]
	if entry.Bead != "tevel-x" || entry.Count != 2 {
		t.Errorf("entry = %+v, want tevel-x counted twice", entry)
	}
	if entry.LastExitCode == nil || *entry.LastExitCode != 129 {
		t.Errorf("last_exit_code = %v, want 129", entry.LastExitCode)
	}
	if want := []string{"/a/1", "/a/2"}; !reflect.DeepEqual(entry.Archives, want) {
		t.Errorf("archives = %#v, want %#v (oldest first)", entry.Archives, want)
	}
}

func TestANormalCompletionClearsTheTallySoTheNextFailureStartsFresh(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x", "reason": "dead worker", "archive": "/a/1"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x", "reason": "dead worker", "archive": "/a/2"}),
		evt(events.BeadAttemptsCleared, d{"bead": "tevel-x"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x", "reason": "dead worker", "archive": "/a/3"}),
	})

	if len(state.BeadAttempts) != 1 {
		t.Fatalf("bead_attempts = %+v", state.BeadAttempts)
	}
	entry := state.BeadAttempts[0]
	if entry.Count != 1 || !reflect.DeepEqual(entry.Archives, []string{"/a/3"}) {
		t.Errorf("entry = %+v, want a tally that starts from zero after the clear", entry)
	}
}

func TestABeadAttemptFailedWithNoBeadIsIgnoredRatherThanCrashing(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.BeadAttemptFailed, d{"reason": "dead worker"}),
	})
	if len(state.BeadAttempts) != 0 {
		t.Errorf("bead_attempts = %+v, want none", state.BeadAttempts)
	}
}

// --- worker.limits: a sign of life and nothing else ------------------------

func workerLimitsEvent(ts string) events.Event {
	// A real payload, shaped like the wrapper's own journal_fields().
	return tsEvt(events.WorkerLimits, events.ActorWorker, ts, d{
		"applied": []any{"cpu.affinity=4-31 (28 of 32)", "cpu.nice=5"},
		"dropped": []any{"memory.high: no memory.high in the scope's cgroup"},
		"unknown": []any{},
		"unit":    "tevel-worker-a1-ab12",
	})
}

func TestWorkerLimitsAloneProvesTheWrapperGotAsFarAsRunning(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerLimitsEvent("2026-07-28T12:06:00Z"),
	})

	if !state.WorkerStarted {
		t.Error("worker_started = false: the wrapper writes worker.limits BEFORE the agent " +
			"runs, so on a pane whose agent dies instantly it is the only proof the " +
			"wrapper ran at all")
	}
	if state.LastWorkerEventTS != "2026-07-28T12:06:00Z" {
		t.Errorf("worker clock = %q", state.LastWorkerEventTS)
	}
}

// --- the two clocks the preamble moves ------------------------------------

func TestLastWorkerEventTSTracksOnlyThePaneNotTheScheduler(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		tsEvt(events.WorkerPhase, events.ActorWorker, "2026-07-28T12:05:00Z", d{"phase": "implementing"}),
		// Scheduler-authored: must NOT move the worker clock, or a stalled pane
		// hides behind its own pull request's state changing.
		tsEvt(events.RunPRState, events.ActorScheduler, "2026-07-28T12:10:00Z",
			d{"number": 1, "state": "open"}),
		// Worker-authored but NOT a worker-event NAME: the clock must fold from
		// the actor, not from the vocabulary's worker set. run.pr_state is in
		// neither, yet this one is a sign the pane is alive.
		tsEvt(events.RunPRState, events.ActorWorker, "2026-07-28T12:15:00Z",
			d{"number": 1, "state": "open"}),
	})

	if state.LastWorkerEventTS != "2026-07-28T12:15:00Z" {
		t.Errorf("last_worker_event_ts = %q, want the worker-actored run.pr_state's own "+
			"timestamp", state.LastWorkerEventTS)
	}
	if state.LastEventTS != "2026-07-28T12:15:00Z" {
		t.Errorf("last_event_ts = %q", state.LastEventTS)
	}
}

func TestLastWorkerEventTSIgnoresAHumanActor(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		tsEvt(events.WorkerPhase, events.ActorWorker, "2026-07-28T12:05:00Z", d{"phase": "implementing"}),
		tsEvt(events.InputAnswered, events.ActorHuman, "2026-07-28T12:20:00Z",
			d{"question_id": "q1", "answer": "dev"}),
	})

	if state.LastWorkerEventTS != "2026-07-28T12:05:00Z" {
		t.Errorf("last_worker_event_ts = %q: a person answering a question is not the pane "+
			"doing anything, and a frozen pane must not get a fresh stall grace period "+
			"merely because someone replied to it", state.LastWorkerEventTS)
	}
}

func TestLastWorkerEventTSIgnoresAWorkerRecordWithNoTimestamp(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		tsEvt(events.WorkerPhase, events.ActorWorker, "2026-07-28T12:05:00Z", d{"phase": "implementing"}),
		tsEvt(events.WorkerPhase, events.ActorWorker, "", d{"phase": "verifying"}),
	})

	if state.LastWorkerEventTS != "2026-07-28T12:05:00Z" {
		t.Errorf("last_worker_event_ts = %q, want the earlier stamp kept: only a record that "+
			"actually carries a timestamp may move the clock", state.LastWorkerEventTS)
	}
	if state.LastEventTS != "2026-07-28T12:05:00Z" {
		t.Errorf("last_event_ts = %q, want the same rule on the journal clock", state.LastEventTS)
	}
	if state.Phase != "verifying" {
		t.Errorf("phase = %q: the record still folds, it just does not move a clock", state.Phase)
	}
}

// --- stall interactions with the pane ------------------------------------

func TestSpawnReviveAndAdoptEachClearAPreviouslySetStall(t *testing.T) {
	stalledThen := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunStalled, d{"reason": "frozen"}),
	}

	for _, tc := range []struct {
		name    string
		journal []events.Event
	}{
		{events.RunSpawned, []events.Event{evt(events.RunSpawned, d{"pane_id": "terminal_12"})}},
		{events.RunRevived, []events.Event{
			evt(events.RunLost, d{"reason": "gone"}),
			evt(events.RunRevived, d{"pane_id": "t13"}),
		}},
		{events.RunAdopted, []events.Event{evt(events.RunAdopted, d{"pane_id": "terminal_14"})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := Replay("tevel-a1", append(append([]events.Event{}, stalledThen...), tc.journal...))
			if state.Stalled || state.StalledReason != "" || state.StalledAt != "" {
				t.Errorf("got (%v, %q, %q), want the stall cleared: a new pane cannot inherit "+
					"the old pane's stall", state.Stalled, state.StalledReason, state.StalledAt)
			}
		})
	}
}

// TestAttachingToAPaneRestartsTheWatchClockEvenOnAnAdoption: clearing the
// stalled FLAG is not enough — the clock has to move too. StartedAt and
// WorkerStarted stay put on an adoption on purpose, because they describe a
// wrapper process that really did start before this scheduler looked at it. But
// PaneAttachedAt answers "how long have I been watching this pane", and for an
// adoption the answer is "since now".
func TestAttachingToAPaneRestartsTheWatchClockEvenOnAnAdoption(t *testing.T) {
	attached := "2026-07-28T13:00:00Z"
	history := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		tsEvt(events.WorkerStarted, events.ActorWorker, "2026-07-28T12:00:10Z", d{}),
	}

	for _, name := range []string{events.RunSpawned, events.RunAdopted, events.RunRevived} {
		state := Replay("tevel-a1", append(append([]events.Event{}, history...),
			tsEvt(name, events.ActorScheduler, attached, d{"pane_id": "terminal_14"})))
		if state.PaneAttachedAt != attached {
			t.Errorf("%s: pane_attached_at = %q, want %q", name, state.PaneAttachedAt, attached)
		}
	}

	inherited := Replay("tevel-a1", history)
	if inherited.PaneAttachedAt != foldTS {
		t.Errorf("pane_attached_at = %q, want the spawn's own %q", inherited.PaneAttachedAt, foldTS)
	}
	if inherited.LastWorkerEventTS != "2026-07-28T12:00:10Z" {
		t.Errorf("last_worker_event_ts = %q", inherited.LastWorkerEventTS)
	}
}

// --- the freshProcess gate: what a spawn or a revive resets, and what an
// --- adoption inherits ------------------------------------------------------

// gateHistory is a pane that has already been through a whole wrapper's life:
// launched with both fingerprints and a spawn token, a pid reported, then an
// exit AND a failure. Every field foldRunAttached's `if freshProcess` governs
// therefore holds a non-zero value before the second attach lands on top of it,
// which is what makes the difference between the two halves observable at all.
func gateHistory() []events.Event {
	return []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{
			"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1",
			"source_fingerprint": "src-1", "prompt_fingerprint": "prompt-1",
		}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
		workerEvt(events.WorkerFinished, d{"exit_code": 129, "spawn": "wrapper1"}),
		workerEvt(events.WorkerFailed, d{"error": "agent died", "spawn": "wrapper1"}),
	}
}

// gateAttachedAt is when the second attach happens — after everything in
// gateHistory, so a field that moved to it moved BECAUSE of the attach.
const gateAttachedAt = "2026-07-28T13:00:00Z"

// attachOver replays gateHistory and then one attaching event of the given name,
// carrying a full payload: its own pair of fingerprints and its own spawn token,
// onto the pane the history already launched into.
func attachOver(name string) RunState {
	return Replay("tevel-a1", append(gateHistory(),
		tsEvt(name, events.ActorScheduler, gateAttachedAt, d{
			"pane_id": "terminal_11", "spawn": "wrapper2",
			"source_fingerprint": "src-9", "prompt_fingerprint": "prompt-9",
		})))
}

// TestAdoptionInheritsEveryFieldASpawnOrAReviveResets pins foldRunAttached's
// gate FIELD BY FIELD, which is the thing that was missing: the adoption tests
// above set several gated fields at once and assert two of them, and StartedAt,
// SpawnFingerprint and SpawnPromptFingerprint were asserted by no unit test in
// this package at all. Every row below is therefore a mutation that used to
// leave the suite green — moving StartedAt or WorkerPID out of the gate, reading
// the two fingerprints from the payload ungated, or deleting the WorkerStarted
// reset.
//
// The expected result on exactly this journal
// (adopt | spawn-or-revive; run.spawned and run.revived agree on every row):
//
//	started_at                12:00:00   | 13:00:00
//	worker_started            true       | false
//	worker_pid                42         | nil
//	exit_code                 129        | nil
//	failure                   agent died | ""
//	spawn_fingerprint         src-1      | src-9    <- the adoption's OWN payload is ignored
//	spawn_prompt_fingerprint  prompt-1   | prompt-9
//	spawn_token               wrapper1   | wrapper2 <- adopt learns the pane's token back
//
// The reasoning is one sentence per half: a spawn or a revive starts a NEW
// wrapper process, which owes us a worker.started, a pid and an exit of its own;
// an adoption inherits a wrapper that has been running since before this
// scheduler looked at the pane and may already have said everything it was ever
// going to say.
func TestAdoptionInheritsEveryFieldASpawnOrAReviveResets(t *testing.T) {
	adopted, spawned, revived := attachOver(events.RunAdopted),
		attachOver(events.RunSpawned), attachOver(events.RunRevived)

	for _, tc := range []struct {
		field        string
		read         func(RunState) any
		inherited    any // what the ADOPTION keeps
		reset        any // what a spawn or a revive puts there instead
		whyInherited string
	}{
		{"StartedAt", func(s RunState) any { return s.StartedAt }, foldTS, gateAttachedAt,
			"the adopted wrapper started before this scheduler looked at the pane, so " +
				"starting the clock now would time a process that has been running for hours"},
		{"WorkerStarted", func(s RunState) any { return s.WorkerStarted }, true, false,
			"a fresh wrapper has not spoken yet; an adopted one may already have"},
		{"WorkerPID", func(s RunState) any { return int64OrNil(s.WorkerPID) }, int64(42), nil,
			"a fresh process has reported no pid; an adoption of the same wrapper keeps " +
				"the pid it last reported, which is the pid a terminate call needs (a different " +
				"wrapper's adoption drops it)"},
		{"ExitCode", func(s RunState) any { return int64OrNil(s.ExitCode) }, int64(129), nil,
			"an adoption genuinely inherits a wrapper that may already have exited"},
		{"Failure", func(s RunState) any { return s.Failure }, "agent died", "",
			"same rule as ExitCode: it is the other half of WorkerExited"},
		{"SpawnFingerprint", func(s RunState) any { return s.SpawnFingerprint }, "src-1", "src-9",
			"the pane was started by a scheduler whose source this one cannot know, so the " +
				"adoption's own payload is NOT evidence of what is running in there"},
		{"SpawnPromptFingerprint", func(s RunState) any { return s.SpawnPromptFingerprint },
			"prompt-1", "prompt-9",
			"same rule, for the instructions the pane was handed"},
		{"SpawnToken", func(s RunState) any { return s.SpawnToken }, "wrapper1", "wrapper2",
			"an adoption reads the token back out of the wrapper table rather than minting " +
				"one, so the adopted wrapper's real exit is not suppressed forever"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			if got := tc.read(adopted); !reflect.DeepEqual(got, tc.inherited) {
				t.Errorf("run.adopted: %s = %v, want %v inherited — %s",
					tc.field, got, tc.inherited, tc.whyInherited)
			}
			for name, fresh := range map[string]RunState{
				events.RunSpawned: spawned, events.RunRevived: revived,
			} {
				if got := tc.read(fresh); !reflect.DeepEqual(got, tc.reset) {
					t.Errorf("%s: %s = %v, want %v — a fresh wrapper process owes us its own",
						name, tc.field, got, tc.reset)
				}
			}
		})
	}
}

// TestAnAdoptedPaneInheritsNoVersionAndReadsAsStale is here
// for the CONSEQUENCE of the fingerprint rows above rather than for the fields:
// reading either fingerprint out of an adoption's own payload silently defeats
// NeedsBriefing, and an adopted pane — whose agent is working from instructions
// nobody here issued — would read as freshly briefed and never be told anything.
//
// Both halves are asserted, because the harmless-looking one is the load-bearing
// one: an adoption is stale even when its payload names the CURRENT fingerprint,
// while a revive by the running code is current.
func TestAnAdoptedPaneInheritsNoVersionAndReadsAsStale(t *testing.T) {
	adopted := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunAdopted, d{
			"pane_id": "terminal_11", "tab_id": 5,
			"source_fingerprint": "current-hash", "prompt_fingerprint": "current-prompt",
		}),
		workerEvt(events.WorkerStarted, d{"pid": 42}),
	})

	if adopted.SpawnFingerprint != "" || adopted.SpawnPromptFingerprint != "" {
		t.Errorf("adopted fingerprints = (%q, %q), want both empty: its spawner's source is "+
			"unknowable, and the adoption event's own payload is not evidence about a pane "+
			"this scheduler did not launch",
			adopted.SpawnFingerprint, adopted.SpawnPromptFingerprint)
	}
	if !adopted.Briefable() {
		t.Fatal("briefable = false: the wrapper spoke, so the notice checks below are the " +
			"behaviour under test rather than the pane veto")
	}
	if !adopted.NeedsBriefing("current-hash") || !adopted.NeedsPromptBriefing("current-prompt") {
		t.Errorf("needs_briefing=%v needs_prompt_briefing=%v, want both true — an unknown "+
			"stamp is treated as STALE, and a pane that reads as freshly briefed is a pane "+
			"nobody ever tells its supervisor changed",
			adopted.NeedsBriefing("current-hash"), adopted.NeedsPromptBriefing("current-prompt"))
	}

	revived := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "source_fingerprint": "old-hash"}),
		evt(events.RunLost, d{"reason": "pane no longer exists"}),
		evt(events.RunRevived, d{
			"pane_id":            "terminal_12",
			"source_fingerprint": "current-hash", "prompt_fingerprint": "current-prompt",
		}),
		workerEvt(events.WorkerStarted, d{"pid": 43}),
	})
	if revived.NeedsBriefing("current-hash") || revived.NeedsPromptBriefing("current-prompt") {
		t.Error("a revived pane needs no notice: it was started by the code now running, " +
			"already carrying whatever the briefing would say")
	}
}

// int64OrNil renders a nullable int as the `any` the table above compares, so a
// nil pointer and a pointer to 42 are distinguishable without the table having
// to hold pointers whose addresses differ per row.
func int64OrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// --- the lifecycle words each branch contributes ---------------------------
//
// Lifecycle is written by six branches — foldRunClaimed, foldRunAttached,
// foldRunReaped, foldRunArchived, foldRunReleased and foldWorkerStarted, the
// census being `grep 'state.Lifecycle =' fold.go` rather than this sentence — and
// a statement-deletion sweep found two of those writes unproven: every test that
// observed `claimed` or the `running` foldWorkerStarted sets was reading a state
// some LATER event had already moved to the same word. Both rows below are
// therefore deliberately SHORT journals — the shortest that reaches the
// statement — because a longer one is what hid them.

// TestAClaimAloneAdvancesTheLifecycle: the claim is what turns a run that exists
// only as a name into one the board shows as claimed, and a journal of ONE
// run.claimed is the only shape that proves the branch writes it: on every longer
// journal a spawn, a revive or a worker.started follows and sets `running`
// regardless.
func TestAClaimAloneAdvancesTheLifecycle(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "t", "domain": "rust"}),
	})

	if state.Lifecycle != LifecycleClaimed {
		t.Errorf("lifecycle = %q, want %q: a claimed run must not still read as queued — the "+
			"queue is where a bead sits before anybody took it", state.Lifecycle, LifecycleClaimed)
	}
}

// TestTheWrappersOwnStartAdvancesTheLifecycleWithNoSpawnLine: worker.started sets
// `running` in its own right, and the case that needs it is a run whose spawn
// line this journal does not have — an adoption of a pane that was already
// working, or a journal read from the point the wrapper began writing. Without
// this write such a run reports as claimed while its agent is visibly working.
//
// The spawn is deliberately absent: with one, foldRunAttached has already written
// `running` and this branch's own write is invisible.
func TestTheWrappersOwnStartAdvancesTheLifecycleWithNoSpawnLine(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "phase": "implementing"}),
	})

	if state.Lifecycle != LifecycleRunning {
		t.Errorf("lifecycle = %q, want %q: the wrapper reporting for duty is proof the run is "+
			"running, whether or not this journal holds the spawn that launched it",
			state.Lifecycle, LifecycleRunning)
	}
}

// TestAClaimNamingADifferentBeadRebindsTheRun pins the fold's FIRST rebinding,
// which no test and no corpus row exercised: RunState starts with BeadID == RunID,
// so every fixture that claims `tevel-a1` on run `tevel-a1` agrees with the
// default and proves nothing. A bead id that differs from the run id is the
// NORMAL production case — the run id is minted per attempt, the bead outlives it
// — so deleting the rebinding would leave every board row pointing `bd` at a run
// id that is not an issue.
func TestAClaimNamingADifferentBeadRebindsTheRun(t *testing.T) {
	fresh := Replay("tevel-a1", nil)
	if fresh.BeadID != "tevel-a1" {
		t.Fatalf("a fresh state's bead_id = %q, want the run id: this test's whole point is "+
			"that the default masks the rebinding, so read it rather than assume it", fresh.BeadID)
	}

	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-OTHER", "title": "t"}),
	})

	if state.BeadID != "tevel-OTHER" {
		t.Errorf("bead_id = %q, want tevel-OTHER: the claim names the bead the run is working, "+
			"and it is not the run's own id", state.BeadID)
	}
}

// TestAReattachWithAnEmptyPaneIDHandsThePaneBack pins foldRunAttached's
// `state.PaneID = nil`: an attachment whose pane resolves EMPTY holds no pane at
// all, rather than a pane named "".
//
// The discriminating shape is an explicit `"pane_id": ""` — stringField's
// present-but-empty case, which CLEARS rather than keeping the previous value.
// With the key merely absent the previous pane is kept and the statement is
// invisible, which is why every other attach fixture in this file misses it.
func TestAReattachWithAnEmptyPaneIDHandsThePaneBack(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		evt(events.RunRevived, d{"pane_id": "", "spawn": "wrapper2"}),
	})

	if state.PaneID != nil {
		t.Errorf("pane_id = %q, want nil: an attachment that resolves to no pane holds no pane, "+
			"not a pane named the empty string", *state.PaneID)
	}
}

// --- the lifecycle end: reaped, released and archived ----------------------
//
// These two branches are the layer-3 hole a sweep of all 41 dispatch entries
// found: deleting either from foldHandlers and declaring it a deliberate no-op
// instead — the one shape both coverage tests accept, because the fold then
// really does fold nothing — left the whole suite green. run.reaped was covered
// only inside TestTheHappyPathEndsArchived, where the run.archived that follows
// it sets the same two fields, and run.released was covered nowhere.
//
// run.archived — the third branch that hands the pane back — is here for the
// mirror-image reason: it was the one of the three whose `PaneID = nil` no test
// separated, because the journals that reach it have already been reaped.

// TestReapingARunEndsItAndHandsBackThePane: the pane is culled, so the run stops
// holding one — and stops being reapable, which is what keeps the reaper from
// culling the same pane every interval for the rest of the process's life.
func TestReapingARunEndsItAndHandsBackThePane(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunBeadClosed, d{}),
		tsEvt(events.RunReaped, events.ActorScheduler, gateAttachedAt,
			d{"reason": "bead closed by its pane"}),
	})

	if state.Lifecycle != LifecycleReaped || state.Stage() != "reaped" {
		t.Errorf("lifecycle=%q stage=%q, want reaped/reaped", state.Lifecycle, state.Stage())
	}
	if state.PaneID != nil {
		t.Errorf("pane_id = %v, want nil: the pane it named has been culled", *state.PaneID)
	}
	if state.Active() || !state.Finished() {
		t.Errorf("active=%v finished=%v, want false/true", state.Active(), state.Finished())
	}
	if state.Reapable() {
		t.Error("reapable = true after the reap: the bead is still closed, so only the " +
			"lifecycle move stops the reaper culling this pane again next interval")
	}
	if !state.BeadClosed || state.TabID == nil || *state.TabID != 5 {
		t.Errorf("bead_closed=%v tab_id=%v, want the facts the reap does not touch left alone",
			state.BeadClosed, state.TabID)
	}
}

// TestReleasingARunEndsItAndHandsBackThePane: a release is the run given up on
// rather than finished — the dead-worker phase handing the bead back — and it
// ends the run and drops the pane exactly as a reap does. The marker that
// explains WHY is deliberately left standing: it is what a person reads off the
// board afterwards.
func TestReleasingARunEndsItAndHandsBackThePane(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.RunBlocked, d{"reason": "needs the account first"}),
		tsEvt(events.RunReleased, events.ActorScheduler, gateAttachedAt,
			d{"reason": "blocked, handed back"}),
	})

	if state.Lifecycle != LifecycleReleased || state.Stage() != "released" {
		t.Errorf("lifecycle=%q stage=%q, want released/released — the lifecycle outranks the "+
			"block as the stage word", state.Lifecycle, state.Stage())
	}
	if state.PaneID != nil {
		t.Errorf("pane_id = %v, want nil: a released run holds nothing", *state.PaneID)
	}
	if state.Active() || !state.Finished() {
		t.Errorf("active=%v finished=%v, want false/true", state.Active(), state.Finished())
	}
	if !state.Blocked || state.BlockedReason != "needs the account first" {
		t.Errorf("blocked=%v reason=%q, want the marker left standing: it is why the run was "+
			"released, and a person still has to read it", state.Blocked, state.BlockedReason)
	}
}

// TestArchivingARunEndsItAndHandsBackThePane completes the trio: an archive is
// the run's journal moved aside, and it drops the pane for the same reason a reap
// and a release do — whatever pane the run last named is not the archived run's to
// hold. It is asserted DIRECTLY FROM A LIVE RUN, without the run.reaped that
// precedes it in practice, because a reap has already cleared PaneID and this
// branch's own clear is then unobservable.
func TestArchivingARunEndsItAndHandsBackThePane(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		tsEvt(events.RunArchived, events.ActorScheduler, gateAttachedAt, d{"path": "/archive/a1"}),
	})

	if state.Lifecycle != LifecycleArchived {
		t.Errorf("lifecycle = %q, want %q", state.Lifecycle, LifecycleArchived)
	}
	if state.PaneID != nil {
		t.Errorf("pane_id = %q, want nil: an archived run holds nothing", *state.PaneID)
	}
	if state.ArchivePath != "/archive/a1" {
		t.Errorf("archive_path = %q, want /archive/a1", state.ArchivePath)
	}
}

func TestALostRunClearsItsStallToo(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunStalled, d{"reason": "frozen"}),
		evt(events.RunLost, d{"reason": "pane no longer exists"}),
	})

	if state.Stalled || state.StalledReason != "" || state.StalledAt != "" {
		t.Errorf("got (%v, %q, %q), want the stall gone with the pane it described",
			state.Stalled, state.StalledReason, state.StalledAt)
	}
	if !state.Lost {
		t.Error("lost = false")
	}
}

// --- three documented defaults that are NOT `or previous` -------------------
//
// stringField's default argument is the whole of the difference, and each of these
// three branches passes "" where its neighbours pass the field's previous value.
// Each is a deliberate asymmetry, pinned in both directions.

// TestASecondLossWithNoReasonDoesNotInheritTheFirstOne: foldRunLost defaults
// LostReason to "" rather than to the previous value, unlike BlockedReason,
// ExhaustedReason and StalledReason.
//
// The reason is that a loss is an OBSERVATION of a pane's absence rather than a
// report about the run: the second observation may have been made by a code path
// that knows nothing about why the first one fired, and "pane no longer exists"
// carried over onto a loss that happened for some other reason is a sentence
// nobody wrote. The second, reasonless loss
// leaves LostReason empty.
func TestASecondLossWithNoReasonDoesNotInheritTheFirstOne(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunLost, d{"reason": "pane no longer exists"}),
		tsEvt(events.RunLost, events.ActorScheduler, "2026-07-28T12:30:00Z", d{}),
	})

	if !state.Lost || state.Stage() != "lost" {
		t.Fatalf("lost=%v stage=%q, want a still-lost run", state.Lost, state.Stage())
	}
	if state.LostReason != "" {
		t.Errorf("lost_reason = %q, want empty: unlike the marker reasons, a loss with no "+
			"reason does not inherit the previous one's", state.LostReason)
	}
}

// TestASecondArchiveWithNoPathClearsTheRecordedPath: foldRunArchived takes the
// same rule as foldRunLost for the same reason — the path is where THIS archive
// went, and keeping the previous one would point a person at a directory this
// archive did not write.
func TestASecondArchiveWithNoPathClearsTheRecordedPath(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunArchived, d{"path": "/archive/a1"}),
		tsEvt(events.RunArchived, events.ActorScheduler, "2026-07-28T12:30:00Z", d{}),
	})

	if state.Lifecycle != LifecycleArchived {
		t.Fatalf("lifecycle = %q, want archived", state.Lifecycle)
	}
	if state.ArchivePath != "" {
		t.Errorf("archive_path = %q, want empty: a second archive that names no path did not "+
			"write the first one's directory", state.ArchivePath)
	}
}

// TestAnActorlessRequestIsAttributedToTheWorker: foldInputRequested falls back to
// ActorWorker for a record with no actor, the overwhelming majority of questions come from panes, and a
// question attributed to nobody has no one for an answer to go back to.
//
// Asserted in both directions, because a fallback that fired unconditionally
// would look identical on the common row: a human-actored request keeps `human`.
func TestAnActorlessRequestIsAttributedToTheWorker(t *testing.T) {
	actorless := Replay("tevel-a1", []events.Event{
		tsEvt(events.InputRequested, "", foldTS, d{"question_id": "q1", "question": "which env?"}),
	})
	if len(actorless.Questions) != 1 {
		t.Fatalf("questions = %+v, want one", actorless.Questions)
	}
	if got := actorless.Questions[0].Actor; got != events.ActorWorker {
		t.Errorf("actor = %q, want %q for an unstamped record — the intended default, and a "+
			"question nobody asked has nobody to answer to", got, events.ActorWorker)
	}

	human := Replay("tevel-a1", []events.Event{
		tsEvt(events.InputRequested, events.ActorHuman, foldTS, d{"question_id": "q1", "question": "?"}),
	})
	if got := human.Questions[0].Actor; got != events.ActorHuman {
		t.Errorf("actor = %q, want %q kept: the fallback is for an ABSENT actor only", got, events.ActorHuman)
	}
}

// --- the keep-previous family, both directions -----------------------------

// TestEveryKeepPreviousGuardIsSeparatedInBothDirections is one table over the
// whole `or previous` family, and it exists because the family had been pinned
// PIECEMEAL: BlockedSource's actor guard and StalledAt's timestamp guard each got
// a test of their own, while their symmetric siblings — the identical guard on the
// exhaustion, the block's own clock, both attach clocks, the reset clocks and the
// tally's — had none. A statement-level sweep found each of them mutable to an
// UNCONDITIONAL assign (or to an empty default) with the suite green.
//
// A table rather than a dozen tests because the rows are one rule twelve times
// over — "a record that does not carry the trigger leaves the field where it was"
// — and a reader who wants to know which fields obey it wants the list, not
// twelve function names to grep for.
//
// EACH ROW IS SEPARATED IN BOTH DIRECTIONS, which is the half a keep-previous test
// usually skips: `kept` proves the guard holds the old value when the trigger is
// absent (so the guard cannot be deleted), and `moved` proves the field still
// takes the new value when it is there (so the guard cannot be turned into an
// unconditional keep, which would freeze the field forever). One direction alone
// is satisfied by a field nothing ever writes.
//
// The trigger differs by row and is named in each: a record's `ts`, its `actor`,
// or the presence of the payload key.
func TestEveryKeepPreviousGuardIsSeparatedInBothDirections(t *testing.T) {
	const t2 = "2026-07-28T14:00:00Z"

	// A live run with a pane, a wrapper, a PR, a tally and every marker set, all
	// stamped foldTS — so every field below already holds a value the second
	// record could overwrite.
	prior := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{
			"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1",
			"source_fingerprint": "src-1", "prompt_fingerprint": "prompt-1",
		}),
		workerEvt(events.RunBlocked, d{"reason": "needs the account"}),
		workerEvt(events.RunExhausted, d{"reason": "out of rounds", "node": "verify"}),
		evt(events.SchedulerCompacted, d{"domain": "rust", "nonce": "n1"}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x", "reason": "dead worker"}),
		evt(events.RunPRState, d{
			"number": 531, "url": "https://example/531", "state": "merged",
			"ci": "success", "head_sha": "beef", "review_decision": "CHANGES_REQUESTED",
		}),
	}

	firstAttempt := func(s RunState) string {
		if len(s.BeadAttempts) == 0 {
			return "<no tally>"
		}
		return s.BeadAttempts[0].LastAt
	}
	firstCompaction := func(s RunState) string {
		if len(s.Compactions) == 0 {
			return "<no compaction>"
		}
		return s.Compactions[0].At
	}
	pr := func(read func(PullRequest) string) func(RunState) string {
		return func(s RunState) string {
			if s.PR == nil {
				return "<no pr>"
			}
			return read(*s.PR)
		}
	}

	for _, tc := range []struct {
		field   string
		trigger string
		// without carries no trigger; with carries it. Everything else about the
		// two records is identical, so the only thing the two runs can disagree
		// about is the guard.
		without, with events.Event
		read          func(RunState) string
		kept, moved   string
	}{
		{
			field: "BlockedAt", trigger: "record.ts",
			without: tsEvt(events.RunBlocked, events.ActorWorker, "", d{}),
			with:    tsEvt(events.RunBlocked, events.ActorWorker, t2, d{}),
			read:    func(s RunState) string { return s.BlockedAt },
			kept:    foldTS, moved: t2,
		},
		{
			field: "ExhaustedAt", trigger: "record.ts",
			without: tsEvt(events.RunExhausted, events.ActorWorker, "", d{}),
			with:    tsEvt(events.RunExhausted, events.ActorWorker, t2, d{}),
			read:    func(s RunState) string { return s.ExhaustedAt },
			kept:    foldTS, moved: t2,
		},
		{
			field: "ExhaustedSource", trigger: "record.actor",
			without: tsEvt(events.RunExhausted, "", t2, d{}),
			with:    tsEvt(events.RunExhausted, events.ActorHuman, t2, d{}),
			read:    func(s RunState) string { return s.ExhaustedSource },
			kept:    events.ActorWorker, moved: events.ActorHuman,
		},
		{
			field: "ExhaustedReason", trigger: "the `reason` key",
			without: tsEvt(events.RunExhausted, events.ActorWorker, t2, d{}),
			with:    tsEvt(events.RunExhausted, events.ActorWorker, t2, d{"reason": "out again"}),
			read:    func(s RunState) string { return s.ExhaustedReason },
			kept:    "out of rounds", moved: "out again",
		},
		{
			field: "ExhaustedNode", trigger: "the `node` key",
			without: tsEvt(events.RunExhausted, events.ActorWorker, t2, d{}),
			with:    tsEvt(events.RunExhausted, events.ActorWorker, t2, d{"node": "review"}),
			read:    func(s RunState) string { return s.ExhaustedNode },
			kept:    "verify", moved: "review",
		},
		{
			field: "StartedAt (the freshProcess half)", trigger: "record.ts",
			without: tsEvt(events.RunRevived, events.ActorScheduler, "",
				d{"pane_id": "terminal_12", "spawn": "wrapper2"}),
			with: tsEvt(events.RunRevived, events.ActorScheduler, t2,
				d{"pane_id": "terminal_12", "spawn": "wrapper2"}),
			read: func(s RunState) string { return s.StartedAt },
			kept: foldTS, moved: t2,
		},
		{
			field: "PaneAttachedAt", trigger: "record.ts",
			without: tsEvt(events.RunAdopted, events.ActorScheduler, "",
				d{"pane_id": "terminal_12"}),
			with: tsEvt(events.RunAdopted, events.ActorScheduler, t2,
				d{"pane_id": "terminal_12"}),
			read: func(s RunState) string { return s.PaneAttachedAt },
			kept: foldTS, moved: t2,
		},
		{
			field: "CompactedAt", trigger: "record.ts",
			without: tsEvt(events.SchedulerCompacted, events.ActorScheduler, "", d{"domain": "rust"}),
			with:    tsEvt(events.SchedulerCompacted, events.ActorScheduler, t2, d{"domain": "rust"}),
			read:    func(s RunState) string { return s.CompactedAt },
			kept:    foldTS, moved: t2,
		},
		{
			field: "Compactions[0].At (the per-domain half)", trigger: "record.ts",
			without: tsEvt(events.SchedulerCompacted, events.ActorScheduler, "", d{"domain": "rust"}),
			with:    tsEvt(events.SchedulerCompacted, events.ActorScheduler, t2, d{"domain": "rust"}),
			read:    firstCompaction,
			kept:    foldTS, moved: t2,
		},
		{
			field: "BeadAttempts[0].LastAt", trigger: "record.ts",
			without: tsEvt(events.BeadAttemptFailed, events.ActorScheduler, "", d{"bead": "tevel-x"}),
			with:    tsEvt(events.BeadAttemptFailed, events.ActorScheduler, t2, d{"bead": "tevel-x"}),
			read:    firstAttempt,
			kept:    foldTS, moved: t2,
		},
		{
			field: "PR.ReviewDecision", trigger: "the `review_decision` key",
			without: tsEvt(events.RunPRState, events.ActorScheduler, t2, d{"ci": "failure"}),
			with: tsEvt(events.RunPRState, events.ActorScheduler, t2,
				d{"ci": "failure", "review_decision": "APPROVED"}),
			read: pr(func(p PullRequest) string { return p.ReviewDecision }),
			kept: "CHANGES_REQUESTED", moved: "APPROVED",
		},
		{
			field: "PR.State", trigger: "the `state` key",
			without: tsEvt(events.RunPRState, events.ActorScheduler, t2, d{"ci": "failure"}),
			with: tsEvt(events.RunPRState, events.ActorScheduler, t2,
				d{"ci": "failure", "state": "closed"}),
			read: pr(func(p PullRequest) string { return string(p.State) }),
			kept: string(PrMerged), moved: string(PrClosed),
		},
	} {
		t.Run(tc.field, func(t *testing.T) {
			replay := func(last events.Event) RunState {
				return Replay("tevel-a1", append(append([]events.Event{}, prior...), last))
			}

			if got := tc.read(replay(tc.without)); got != tc.kept {
				t.Errorf("a second record carrying no %s left %s = %q, want the previous %q: "+
					"absent is not a claim that the field should change",
					tc.trigger, tc.field, got, tc.kept)
			}
			if got := tc.read(replay(tc.with)); got != tc.moved {
				t.Errorf("a second record carrying %s left %s = %q, want %q: the guard keeps a "+
					"MISSING trigger from clobbering, not a present one from landing",
					tc.trigger, tc.field, got, tc.moved)
			}
		})
	}
}

// --- ownership ------------------------------------------------------------

func TestAClaimWithADomainAttributesTheRun(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "domain": "infra"}),
	})
	if state.Domain != "infra" || !state.Attributed() {
		t.Errorf("domain=%q attributed=%v, want infra/true", state.Domain, state.Attributed())
	}
}

func TestALegacyRunIsStampableByALaterAttribution(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		evt(events.RunAttributed, d{"domain": "rust"}),
	})
	if state.Domain != "rust" {
		t.Errorf("domain = %q, want rust", state.Domain)
	}
}

func TestAttributingWithAnEmptyDomainHandsOwnershipBack(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "domain": "infra"}),
		evt(events.RunAttributed, d{"domain": ""}),
	})
	if state.Domain != "" || state.Attributed() {
		t.Errorf("domain=%q attributed=%v: a PRESENT-but-empty value clears, which is what "+
			"hands a run back", state.Domain, state.Attributed())
	}
}

// --- briefing fingerprints ------------------------------------------------

// TestAHandPushedBriefDoesNotSatisfyTheAutomaticNotice: `brief` records no
// fingerprint on purpose — telling a pane one specific thing is not telling it
// its supervisor changed underneath it.
func TestAHandPushedBriefDoesNotSatisfyTheAutomaticNotice(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "source_fingerprint": "old-hash"}),
		workerEvt(events.WorkerStarted, d{}),
		evt(events.RunBriefed, d{"text": "stop and report"}),
	})

	if state.BriefedFingerprint != "" {
		t.Errorf("briefed_fingerprint = %q, want empty", state.BriefedFingerprint)
	}
	if !state.NeedsBriefing("new-hash") {
		t.Error("needs_briefing = false: a hand-pushed brief must not silence the notice")
	}
}

// TestTheTwoBriefingStampsFoldIndependently: a workflow document edited in
// another terminal moves the prompt stamp and not the source; a scheduler bug
// fix moves the source and not the prompt. Sharing one would let either notice
// silence the other.
func TestTheTwoBriefingStampsFoldIndependently(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunBriefed, d{"fingerprint": "src-1"}),
		evt(events.RunBriefed, d{"prompt_fingerprint": "prompt-1"}),
	})

	if state.BriefedFingerprint != "src-1" {
		t.Errorf("briefed_fingerprint = %q, want src-1 kept by the second, prompt-only brief",
			state.BriefedFingerprint)
	}
	if state.BriefedPromptFingerprint != "prompt-1" {
		t.Errorf("briefed_prompt_fingerprint = %q, want prompt-1", state.BriefedPromptFingerprint)
	}
}

// equalStrings compares two string slices treating nil and empty as equal,
// because no consumer of these fields distinguishes them.
func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// --- the drain set -----------------------------------------------------------

var addMode = events.FocusSetModeKey

// drainEpics returns the epics of the drain set in order.
func drainEpics(t *testing.T, state RunState) []string {
	t.Helper()
	var epics []string
	for _, f := range state.Focuses {
		epics = append(epics, f.Epic)
	}
	return epics
}

// firstDrain is the first drain of the set, or nil when there is none.
func firstDrain(state RunState) *Focus {
	if len(state.Focuses) == 0 {
		return nil
	}
	return &state.Focuses[0]
}

func allowedOf(state RunState, epic string) []string {
	for _, f := range state.Focuses {
		if f.Epic == epic {
			return f.Allowed
		}
	}
	return nil
}

func addDrain(epic string) events.Event {
	return evt(events.FocusSet, d{"epic": epic, addMode: events.FocusSetModeAdd})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Focus is a set of drains
func TestFoldFocusSetAddsADrain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		tsEvt(events.FocusSet, events.ActorHuman, foldTS, d{
			"epic": "A", "set_by": "aaron", "note": "first", addMode: events.FocusSetModeAdd}),
		evt(events.FocusBeadAllowed, d{"bead": "A.1", events.FocusAllowedEpicKey: "A"}),
		tsEvt(events.FocusSet, events.ActorHuman, foldTS, d{"epic": "B", addMode: events.FocusSetModeAdd}),
		addDrain("A"),
	})
	if got := drainEpics(t, state); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("epics = %v, want [A B]", got)
	}
	if got := allowedOf(state, "A"); !reflect.DeepEqual(got, []string{"A.1"}) {
		t.Errorf("A.Allowed = %v, want the allowance kept across a repeated add", got)
	}
	if want := (Focus{Epic: "A", SetAt: foldTS, SetBy: "aaron", Note: "first", Allowed: []string{"A.1"}}); !reflect.DeepEqual(state.Focuses[0], want) {
		t.Errorf("Focuses[0] = %+v, want %+v", state.Focuses[0], want)
	}
	if state.Focuses[1].SetBy != events.ActorHuman {
		t.Errorf("B.SetBy = %q, want the record actor", state.Focuses[1].SetBy)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Clearing ends one drain or every drain
func TestFoldFocusClearedNamedEndsOneDrain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		addDrain("A"), addDrain("B"),
		evt(events.FocusBeadAllowed, d{"bead": "x", events.FocusAllowedEpicKey: "B"}),
		evt(events.FocusCleared, d{"epic": "A"}),
	})
	if got := drainEpics(t, state); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("epics = %v, want [B]", got)
	}
	if got := allowedOf(state, "B"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("B.Allowed = %v, want [x]", got)
	}
	again := Replay("_scheduler", []events.Event{
		addDrain("A"), addDrain("B"), evt(events.FocusCleared, d{"epic": "Z"}),
	})
	if got := drainEpics(t, again); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Errorf("epics after an unknown named clear = %v, want [A B]", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Clearing ends one drain or every drain
func TestFoldFocusClearedBareEndsEveryDrain(t *testing.T) {
	for name, data := range map[string]d{"no epic key": {}, "empty epic": {"epic": ""}} {
		t.Run(name, func(t *testing.T) {
			state := Replay("_scheduler", []events.Event{
				addDrain("A"), addDrain("B"), evt(events.FocusCleared, data),
			})
			if state.Focuses != nil {
				t.Errorf("Focuses = %+v, want nil", state.Focuses)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Allowances belong to one drain
func TestFoldFocusBeadAllowedAttachesToItsEpic(t *testing.T) {
	allow := func(bead, epic string) events.Event {
		return evt(events.FocusBeadAllowed, d{"bead": bead, events.FocusAllowedEpicKey: epic})
	}
	prefix := []events.Event{addDrain("A"), addDrain("B"), allow("x", "A")}
	earlier := Replay("_scheduler", prefix)
	state := Replay("_scheduler", append(slices.Clone(prefix),
		allow("y", "B"), allow("z", "C"), allow("x", "A")))

	if got := drainEpics(t, state); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("epics = %v, want [A B]", got)
	}
	if got := allowedOf(state, "A"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("A.Allowed = %v, want [x]", got)
	}
	if got := allowedOf(state, "B"); !reflect.DeepEqual(got, []string{"y"}) {
		t.Errorf("B.Allowed = %v, want [y]", got)
	}
	if got := allowedOf(earlier, "B"); got != nil {
		t.Errorf("earlier state's B.Allowed = %v, want nil: folds are copy-on-write", got)
	}
	if got := allowedOf(earlier, "A"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("earlier state's A.Allowed = %v, want [x]", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Focus is a set of drains
func TestFoldFocusSetWithoutModeReplaces(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "A"}),
		evt(events.FocusBeadAllowed, d{"bead": "x"}),
		evt(events.FocusSet, d{"epic": "B"}),
		evt(events.FocusCleared, d{"epic": "B"}),
	})
	if len(state.Focuses) != 0 {
		t.Errorf("Focuses = %+v, want no drain", state.Focuses)
	}

	replaced := Replay("_scheduler", []events.Event{
		addDrain("A"), addDrain("B"),
		evt(events.FocusBeadAllowed, d{"bead": "x", events.FocusAllowedEpicKey: "A"}),
		evt(events.FocusSet, d{"epic": "C"}),
	})
	if got := drainEpics(t, replaced); !reflect.DeepEqual(got, []string{"C"}) {
		t.Fatalf("epics = %v, want [C]", got)
	}
	if replaced.Focuses[0].Allowed != nil {
		t.Errorf("C.Allowed = %v, want nil", replaced.Focuses[0].Allowed)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Allowances belong to one drain
func TestFoldFocusBeadAllowedWithoutEpicNeedsExactlyOneDrain(t *testing.T) {
	one := Replay("_scheduler", []events.Event{
		evt(events.FocusSet, d{"epic": "A"}),
		evt(events.FocusBeadAllowed, d{"bead": "x"}),
	})
	if got := allowedOf(one, "A"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("A.Allowed = %v, want [x]", got)
	}
	two := Replay("_scheduler", []events.Event{
		addDrain("A"), addDrain("B"),
		evt(events.FocusBeadAllowed, d{"bead": "y"}),
	})
	if allowedOf(two, "A") != nil || allowedOf(two, "B") != nil {
		t.Errorf("Focuses = %+v, want no allowance with two drains and no epic", two.Focuses)
	}
}

// TestFoldFocusBeadAllowedForAnInactiveEpicIsDroppedWithOneDrain pins that a
// named epic is never rerouted: with exactly one drain active, an allowance
// naming a different epic must not fall back to the lone drain the way an
// unnamed one does.
func TestFoldFocusBeadAllowedForAnInactiveEpicIsDroppedWithOneDrain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		addDrain("A"),
		evt(events.FocusBeadAllowed, d{"bead": "x", events.FocusAllowedEpicKey: "C"}),
	})
	if got := drainEpics(t, state); !reflect.DeepEqual(got, []string{"A"}) {
		t.Fatalf("epics = %v, want [A]", got)
	}
	if got := allowedOf(state, "A"); got != nil {
		t.Errorf("A.Allowed = %v, want nil: an allowance for epic C is not A's", got)
	}
}

// TestFoldFocusSingleDrainJournalMatchesTheLegacySlot is the positive control:
// a legacy single-drain journal yields, as its one drain, the Focus value the
// single-slot fold did.
func TestFoldFocusSingleDrainJournalMatchesTheLegacySlot(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		tsEvt(events.FocusSet, events.ActorHuman, foldTS, d{"epic": "A", "set_by": "aaron", "note": "n"}),
		evt(events.FocusBeadAllowed, d{"bead": "x"}),
	})
	want := Focus{Epic: "A", SetAt: foldTS, SetBy: "aaron", Note: "n", Allowed: []string{"x"}}
	if len(state.Focuses) != 1 || !reflect.DeepEqual(state.Focuses[0], want) {
		t.Errorf("Focuses = %+v, want [%+v]", state.Focuses, want)
	}
}

func TestWorktreeReadyFoldsBaseRefAndTargetBranch(t *testing.T) {
	epic := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunWorktreeReady, d{
			"path": "/wt/a1", "branch": "sched/a1",
			events.RunWorktreeReadyBaseRefKey: "origin/epic/e1", events.RunWorktreeReadyTargetBranchKey: "epic/e1",
		}),
	})
	if epic.BaseRef != "origin/epic/e1" || epic.TargetBranch != "epic/e1" {
		t.Errorf("BaseRef, TargetBranch = %q, %q", epic.BaseRef, epic.TargetBranch)
	}

	// A journal written before the keys existed folds to empty (the defaults).
	old := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunWorktreeReady, d{"path": "/wt/a1", "branch": "sched/a1"}),
	})
	if old.Worktree != "/wt/a1" || old.BaseRef != "" || old.TargetBranch != "" {
		t.Errorf("old event folded to %+v", old)
	}
}

// A lost run's pid belongs to the wrapper it had: adopting a pane that wears a
// different token (or none this journal launched into) must not inherit it, or
// a liveness probe of the dead predecessor reads the live adopted pane as crashed.
func TestAdoptingADifferentWrapperDropsTheLostPredecessorsPID(t *testing.T) {
	for name, adopt := range map[string]d{
		"a pane this journal never launched into": {"pane_id": "terminal_99"},
		"a pane wearing another launched token":   {"pane_id": "terminal_12"},
	} {
		t.Run(name, func(t *testing.T) {
			state := Replay("tevel-a1", []events.Event{
				evt(events.RunClaimed, d{"bead": "tevel-a1"}),
				evt(events.RunSpawned, d{"pane_id": "terminal_12", "spawn": "wrapper0"}),
				evt(events.RunLost, d{"reason": "pane gone"}),
				evt(events.RunRevived, d{"pane_id": "terminal_11", "spawn": "wrapper1"}),
				workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
				evt(events.RunLost, d{"reason": "pane gone"}),
				evt(events.RunAdopted, adopt),
			})
			if state.WorkerPID != nil {
				t.Errorf("worker_pid = %d, want it dropped: it was wrapper1's, not the adopted pane's", *state.WorkerPID)
			}
		})
	}
}
