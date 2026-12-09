// Wrapper identity — whose exit is this, and whose pid — plus the pull-request
// builder.
package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// TestAnExitFromAWrapperTheRunNoLongerHasIsNotFoldedIn is the case clearing
// cannot reach. Nothing kills the process behind a pane dragged to another tab,
// so the old wrapper runs on and appends its worker.finished AFTER the revive
// that replaced it. By position that exit is the run's latest word; by identity
// it belongs to a wrapper this run no longer has, and folding it in re-arms
// WorkerExited on a pane whose agent is mid-run.
func TestAnExitFromAWrapperTheRunNoLongerHasIsNotFoldedIn(t *testing.T) {
	upToTheRevive := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
		evt(events.RunLost, d{"reason": "pane moved to tab 'Rust'"}),
		evt(events.RunRevived, d{"pane_id": "terminal_12", "spawn": "wrapper2"}),
	}
	after := func(record events.Event) RunState {
		return Replay("tevel-a1", append(append([]events.Event{}, upToTheRevive...), record))
	}

	stale := after(workerEvt(events.WorkerFinished, d{"exit_code": 0, "spawn": "wrapper1"}))
	if stale.WorkerExited() || stale.ExitCode != nil {
		t.Errorf("exit_code = %v, want the stale wrapper's exit held out", stale.ExitCode)
	}

	// A stale worker.failed is held out by the same clause: it sets the other
	// half of WorkerExited.
	staleFailure := after(workerEvt(events.WorkerFailed, d{"error": "boom", "spawn": "wrapper1"}))
	if staleFailure.WorkerExited() || staleFailure.Failure != "" {
		t.Errorf("failure = %q, want empty", staleFailure.Failure)
	}

	// The wrapper the pane is ACTUALLY running still reports normally — the gate
	// identifies a wrapper, it does not stop counting exits.
	current := after(workerEvt(events.WorkerFinished, d{"exit_code": 7, "spawn": "wrapper2"}))
	if !current.WorkerExited() || current.ExitCode == nil || *current.ExitCode != 7 {
		t.Errorf("exit_code = %v, want 7", current.ExitCode)
	}
	if current.Phase != "finished" {
		t.Errorf("phase = %q, want finished", current.Phase)
	}
}

// TestAdoptingAPaneBackTakesThatPanesOwnWrapperIdentity is the stranding the
// gate's first round introduced: a pane is dragged out, revive spawns a
// replacement, the operator closes the duplicate and drags the ORIGINAL back.
// Re-adopting it must not leave the run wearing the replacement's token — an
// identity it can never match suppresses that wrapper's exit forever, which is
// the culled-pane, still-claimed-bead state the dead-worker phase exists to end.
func TestAdoptingAPaneBackTakesThatPanesOwnWrapperIdentity(t *testing.T) {
	upToTheReAdoption := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
		evt(events.RunLost, d{"reason": "pane moved to tab 'Rust'"}),
		evt(events.RunRevived, d{"pane_id": "terminal_12", "tab_id": 5, "spawn": "wrapper2"}),
		evt(events.RunAdopted, d{"pane_id": "terminal_11", "source": "orphan pane"}),
	}
	after := func(record events.Event) RunState {
		return Replay("tevel-a1", append(append([]events.Event{}, upToTheReAdoption...), record))
	}

	reAdopted := Replay("tevel-a1", upToTheReAdoption)
	if reAdopted.PaneID == nil || *reAdopted.PaneID != "terminal_11" {
		t.Fatalf("pane_id = %v, want terminal_11", reAdopted.PaneID)
	}
	if reAdopted.SpawnToken != "wrapper1" {
		t.Errorf("spawn_token = %q, want wrapper1 LEARNED BACK from the pane the token was "+
			"minted into", reAdopted.SpawnToken)
	}

	// The run's ONLY live wrapper exits with the bead still open. Dropping this
	// is what strands the run.
	realExit := after(workerEvt(events.WorkerFinished, d{"exit_code": 1, "spawn": "wrapper1"}))
	if !realExit.WorkerExited() || realExit.ExitCode == nil || *realExit.ExitCode != 1 {
		t.Errorf("exit_code = %v, want 1", realExit.ExitCode)
	}

	// And the wrapper the run no longer has is still held out — re-learning an
	// identity is not the same as giving up on having one.
	staleExit := after(workerEvt(events.WorkerFinished, d{"exit_code": 0, "spawn": "wrapper2"}))
	if staleExit.WorkerExited() {
		t.Error("the replaced wrapper's exit was folded in")
	}
}

// TestAdoptingAPaneThisJournalNeverLaunchedLeavesTheWrapperUnnamed is the other
// adoption: a pane no spawn in this journal put an agent into. Its wrapper's
// identity is genuinely UNKNOWN, and unknown must mean neither "the wrapper we
// just replaced" (which suppresses the real exit forever) nor "anything at all"
// (which lets a superseded wrapper cull a live agent).
func TestAdoptingAPaneThisJournalNeverLaunchedLeavesTheWrapperUnnamed(t *testing.T) {
	upToTheAdoption := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		evt(events.RunLost, d{"reason": "pane no longer exists"}),
		evt(events.RunAdopted, d{"pane_id": "terminal_99", "source": "orphan pane"}),
	}
	after := func(record events.Event) RunState {
		return Replay("tevel-a1", append(append([]events.Event{}, upToTheAdoption...), record))
	}

	if token := Replay("tevel-a1", upToTheAdoption).SpawnToken; token != "" {
		t.Errorf("spawn_token = %q, want unnamed rather than %q", token, "wrapper1")
	}

	foreign := after(workerEvt(events.WorkerFinished, d{"exit_code": 1, "spawn": "wrapper9"}))
	if !foreign.WorkerExited() || foreign.ExitCode == nil || *foreign.ExitCode != 1 {
		t.Errorf("exit_code = %v, want 1: refusing an unnamed run's exits outright would "+
			"strand it — pane culled by nobody, bead claimed forever", foreign.ExitCode)
	}

	superseded := after(workerEvt(events.WorkerFinished, d{"exit_code": 0, "spawn": "wrapper1"}))
	if superseded.WorkerExited() {
		t.Error("a token THIS journal minted and has since replaced was accepted: empty is " +
			"not a wildcard")
	}
}

// TestSpawnAndReviveClearADeadWrapperExitButAdoptDoesNot is the SIGHUP shape: a
// pane killed with exit 129, marked lost and revived, must not still read as
// dead because of the wrapper before it.
func TestSpawnAndReviveClearADeadWrapperExitButAdoptDoesNot(t *testing.T) {
	died := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.WorkerFinished, d{"exit_code": 129}),
	}
	after := func(records ...events.Event) RunState {
		return Replay("tevel-a1", append(append([]events.Event{}, died...), records...))
	}

	dead := Replay("tevel-a1", died)
	if !dead.WorkerExited() || dead.ExitCode == nil || *dead.ExitCode != 129 {
		t.Fatalf("precondition: exit_code = %v, want 129", dead.ExitCode)
	}

	respawned := after(evt(events.RunSpawned, d{"pane_id": "terminal_12"}))
	if respawned.WorkerExited() || respawned.ExitCode != nil || respawned.Failure != "" {
		t.Errorf("respawned: exit_code=%v failure=%q, want both cleared",
			respawned.ExitCode, respawned.Failure)
	}

	revived := after(evt(events.RunLost, d{"reason": "gone"}), evt(events.RunRevived, d{"pane_id": "terminal_13"}))
	if revived.WorkerExited() || revived.ExitCode != nil {
		t.Errorf("revived: exit_code = %v, want cleared", revived.ExitCode)
	}

	adopted := after(evt(events.RunAdopted, d{"pane_id": "terminal_14"}))
	if !adopted.WorkerExited() || adopted.ExitCode == nil || *adopted.ExitCode != 129 {
		t.Errorf("adopted: exit_code = %v, want 129 INHERITED — an adoption takes on a "+
			"wrapper that may already have exited", adopted.ExitCode)
	}

	// The other half: `died` above never sets Failure (worker.finished carries no
	// error text), so nothing up to here can tell a cleared failure from a
	// never-set one. Build a fixture whose failure is actually non-empty.
	diedFromFailure := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5}),
		workerEvt(events.WorkerFailed, d{"error": "boom"}),
	}
	afterFailure := func(records ...events.Event) RunState {
		return Replay("tevel-a1", append(append([]events.Event{}, diedFromFailure...), records...))
	}
	if got := Replay("tevel-a1", diedFromFailure).Failure; got != "boom" {
		t.Fatalf("precondition: failure = %q, want boom", got)
	}
	revivedFromFailure := afterFailure(
		evt(events.RunLost, d{"reason": "gone"}), evt(events.RunRevived, d{"pane_id": "terminal_13"}))
	if revivedFromFailure.Failure != "" {
		t.Errorf("revived: failure = %q, want cleared", revivedFromFailure.Failure)
	}
	adoptedFromFailure := afterFailure(evt(events.RunAdopted, d{"pane_id": "terminal_14"}))
	if adoptedFromFailure.Failure != "boom" {
		t.Errorf("adopted: failure = %q, want boom kept", adoptedFromFailure.Failure)
	}
}

// TestWorkerFailedDefaultsToTheGenericMessage: a failure with no error text
// still has to make WorkerExited true, so the default is a sentence rather than
// "".
func TestWorkerFailedDefaultsToTheGenericMessage(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunSpawned, d{"pane_id": "terminal_11"}),
		workerEvt(events.WorkerFailed, d{}),
	})
	if state.Failure != "worker failed" || !state.WorkerExited() {
		t.Errorf("failure = %q, want the default sentence", state.Failure)
	}
}

// TestAWorkerExitFromAScheduleOrHumanActorIsNotAPanesDeath is the ACTOR half of
// the gate: over [WORKER_FINISHED, WORKER_FAILED] x [ACTOR_SCHEDULER,
// ACTOR_HUMAN], WorkerExited stays false. It also covers the EMPTY-ACTOR case:
// strict equality, so an UNSTAMPED record is not read as a worker's either.
//
// The actor test is not a claim the journal is unforgeable — anything that can
// append can stamp `worker` — it closes the ACTOR CONFUSION: a hand-written or
// replayed worker.finished no longer reads as a pane's death.
func TestAWorkerExitFromAScheduleOrHumanActorIsNotAPanesDeath(t *testing.T) {
	spawned := []events.Event{evt(events.RunSpawned, d{"pane_id": "terminal_11"})}

	for _, actor := range []string{events.ActorScheduler, events.ActorHuman, ""} {
		state := Replay("tevel-a1", append(append([]events.Event{}, spawned...),
			tsEvt(events.WorkerFinished, actor, foldTS, d{"exit_code": 3})))
		if state.WorkerExited() {
			t.Errorf("actor %q: exit_code = %v was folded in", actor, state.ExitCode)
		}
		// But the event is still a worker-event NAME, so it still proves the
		// wrapper spoke: the two facts are gated separately on purpose.
		if !state.WorkerStarted {
			t.Errorf("actor %q: worker_started = false, want true — the name is in the "+
				"worker vocabulary whatever the actor claims", actor)
		}
	}
}

// --- the pid, gated exactly as an exit is ---------------------------------

func TestWorkerPIDIsSetFromTheCurrentWrappersOwnReport(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
	})
	if state.WorkerPID == nil || *state.WorkerPID != 42 {
		t.Errorf("worker_pid = %v, want 42", state.WorkerPID)
	}
}

func TestWorkerPIDFromAWrapperTheRunNoLongerHasIsNotFoldedIn(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1"}),
		evt(events.RunLost, d{"reason": "pane moved to tab 'Rust'"}),
		evt(events.RunRevived, d{"pane_id": "terminal_12", "spawn": "wrapper2"}),
		// Arrives late, from the wrapper the revive replaced.
		workerEvt(events.WorkerStarted, d{"pid": 999, "spawn": "wrapper1"}),
	})
	if state.WorkerPID != nil {
		t.Errorf("worker_pid = %d, want nil: a pid from a wrapper this run was revived away "+
			"from must not be handed to a terminate call", *state.WorkerPID)
	}
	// Everything else on that record is ungated: it only means "something really
	// did write", which is honest.
	if state.Phase != "starting" {
		t.Errorf("phase = %q, want the stale report's phase to fold anyway", state.Phase)
	}
}

// TestWorkerPIDSurvivesTheExitThatReportsIt is the leak this deliberate
// non-clearing prevents: the wrapper journals worker.finished the instant its
// child exits and only THEN lingers, so this is exactly the moment the recorded
// pid is a live wrapper waiting for the SIGTERM that reaps its pane.
func TestWorkerPIDSurvivesTheExitThatReportsIt(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "spawn": "wrapper1"}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1"}),
		workerEvt(events.WorkerFinished, d{"exit_code": 0, "spawn": "wrapper1"}),
	})

	if state.WorkerPID == nil || *state.WorkerPID != 42 {
		t.Errorf("worker_pid = %v, want 42 kept: clearing it leaves every "+
			"finished-but-lingering pane with no pid to signal, and a headless fleet "+
			"leaks one pane per run, forever", state.WorkerPID)
	}
}

// --- the pull request -----------------------------------------------------

func TestTheHappyPathPullRequestFoldsFieldByField(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{
			"number": 531, "url": "https://example/531", "state": "open", "ci": "pending",
			"head_sha": "abc123", "review_decision": "CHANGES_REQUESTED", "is_draft": true,
		}),
	})

	want := PullRequest{
		Number: 531, URL: "https://example/531", State: PrOpen, CI: CiPending,
		HeadSHA: "abc123", ReviewDecision: "CHANGES_REQUESTED", IsDraft: true,
	}
	if state.PR == nil || !reflect.DeepEqual(*state.PR, want) {
		t.Errorf("pr = %+v, want %+v", state.PR, want)
	}
}

// TestAPRRefreshKeepsWhatItDoesNotCarry: a refresh that only learned the CI
// result must not blank the url and the head sha.
func TestAPRRefreshKeepsWhatItDoesNotCarry(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{
			"number": 531, "url": "https://example/531", "head_sha": "abc123", "ci": "pending",
		}),
		evt(events.RunPRState, d{"ci": "success"}),
	})

	if state.PR == nil {
		t.Fatal("pr = nil")
	}
	if state.PR.Number != 531 || state.PR.URL != "https://example/531" || state.PR.HeadSHA != "abc123" {
		t.Errorf("pr = %+v, want the untouched fields kept", *state.PR)
	}
	if state.PR.CI != CiSuccess {
		t.Errorf("ci = %q, want success", state.PR.CI)
	}
}

// TestThePullRequestQualityKeysFoldBack: first_head_sha, first_push_ci,
// foreign_commits, changes_requested and merge_sha read back off run.pr_state.
// A later refresh that carries none of them (a hand-written line, say) keeps
// them rather than blanking a proof the poll already made, and a count the
// poll journals again replaces the old one, down to zero.
func TestThePullRequestQualityKeysFoldBack(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{
			"number": 531, "state": "merged", "ci": "success", "head_sha": "h2",
			"first_head_sha": "h1", "first_push_ci": "failure",
			"foreign_commits": 2, "changes_requested": 3, "merge_sha": "m1",
		}),
	})
	want := PullRequest{
		Number: 531, State: PrMerged, CI: CiSuccess, HeadSHA: "h2",
		FirstHeadSHA: "h1", FirstPushCI: CiFailure, ForeignCommits: 2, ChangesRequested: 3, MergeSHA: "m1",
	}
	if state.PR == nil || !reflect.DeepEqual(*state.PR, want) {
		t.Fatalf("pr = %+v, want %+v", state.PR, want)
	}

	state = Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{
			"number": 531, "first_head_sha": "h1", "first_push_ci": "failure",
			"foreign_commits": 2, "changes_requested": 3, "merge_sha": "m1",
		}),
		evt(events.RunPRState, d{"ci": "success"}),
		evt(events.RunPRState, d{"changes_requested": 0}),
	})
	if state.PR == nil || state.PR.FirstHeadSHA != "h1" || state.PR.FirstPushCI != CiFailure ||
		state.PR.ForeignCommits != 2 || state.PR.MergeSHA != "m1" {
		t.Errorf("pr = %+v, want the proofs and counts the later lines did not mention kept", state.PR)
	}
	if state.PR.ChangesRequested != 0 {
		t.Errorf("changes_requested = %d, want 0 once a line journals 0", state.PR.ChangesRequested)
	}
}

// TestALegacyPullRequestJournalFoldsWithZeroQualityFields: a run.pr_state line
// from before the quality keys existed, carrying only review_decision, folds to
// exactly the board it always did.
func TestALegacyPullRequestJournalFoldsWithZeroQualityFields(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{
			"number": 531, "url": "https://example/531", "state": "open", "ci": "pending",
			"head_sha": "abc123", "review_decision": "CHANGES_REQUESTED", "is_draft": false,
		}),
	})
	want := PullRequest{
		Number: 531, URL: "https://example/531", State: PrOpen, CI: CiPending,
		HeadSHA: "abc123", ReviewDecision: "CHANGES_REQUESTED",
	}
	if state.PR == nil || !reflect.DeepEqual(*state.PR, want) {
		t.Errorf("pr = %+v, want %+v", state.PR, want)
	}
}

// TestADismissedReviewClearsTheReviewDecision is why `_str` distinguishes an
// ABSENT key from a PRESENT-but-empty one: a CHANGES_REQUESTED review that is
// later dismissed comes back as an empty review_decision, and reading that as
// "no new information" would block the run's merge forever.
func TestADismissedReviewClearsTheReviewDecision(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{"number": 1, "review_decision": "CHANGES_REQUESTED", "ci": "success"}),
		evt(events.RunPRState, d{"number": 1, "review_decision": ""}),
	})

	if state.PR == nil || state.PR.ReviewDecision != "" {
		t.Fatalf("review_decision = %+v, want cleared", state.PR)
	}
	if !state.PR.AwaitingHuman() {
		t.Error("awaiting_human = false: with the review dismissed and CI green the PR is " +
			"waiting on a person again")
	}
}

// TestAPRNumberOfZeroKeepsThePreviousNumber pins that a zero number
// falls back on the base, and its opposite on worker.pr, where 0 IS accepted.
// run.pr_state with number=0 on a fresh run yields number 0 (the base is
// 0 too), while over an existing PR it keeps the existing number.
func TestAPRNumberOfZeroKeepsThePreviousNumber(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{"number": 531, "state": "open"}),
		evt(events.RunPRState, d{"number": 0, "state": "open"}),
	})
	if state.PR == nil || state.PR.Number != 531 {
		t.Errorf("pr = %+v, want number 531 kept: a refresh rendered with no number to hand "+
			"must not renumber the PR", state.PR)
	}

	// worker.pr is the pane naming its own PR, and there a bare _int with no `or`
	// means 0 really does land.
	reported := Replay("tevel-a1", []events.Event{
		workerEvt(events.WorkerPR, d{"number": 0}),
	})
	if reported.PR == nil || reported.PR.Number != 0 {
		t.Errorf("pr = %+v, want a PR numbered 0 — the opposite rule, deliberately", reported.PR)
	}
}

// TestAnUnreadableNumberDropsAWorkerPRAltogether: the number is the whole of
// what that event says, so there is nothing to fold without it.
func TestAnUnreadableNumberDropsAWorkerPRAltogether(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		workerEvt(events.WorkerPR, d{"url": "https://example/77"}),
		workerEvt(events.WorkerPR, d{"number": "not-a-number", "url": "https://example/78"}),
	})
	if state.PR != nil {
		t.Errorf("pr = %+v, want nil", state.PR)
	}
}

func TestWorkerAnnouncedPullRequestIsKeptUntilGitHubConfirms(t *testing.T) {
	state := Replay("tevel-a1", []events.Event{
		workerEvt(events.WorkerPR, d{"number": 77, "url": "https://example/77"}),
	})

	if state.PR == nil {
		t.Fatal("pr = nil")
	}
	if state.PR.Number != 77 || state.PR.URL != "https://example/77" {
		t.Errorf("pr = %+v, want 77 / https://example/77", *state.PR)
	}
	// The pane knows nothing about CI, so the defaults stand.
	if state.PR.CI != CiUnknown || state.PR.State != PrOpen {
		t.Errorf("state/ci = (%q, %q), want (open, unknown) — a bare PullRequest{} zero value "+
			"would be neither", state.PR.State, state.PR.CI)
	}
}

// TestIsDraftIsTrueOnlyForJSONTrue: is_draft is true only for a real
// JSON bool true; any other present shape (a string, a number, null) is false.
// An ABSENT key keeps the base.
func TestIsDraftIsTrueOnlyForJSONTrue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload d
		want    bool
	}{
		{"true", d{"number": 1, "is_draft": true}, true},
		{"false", d{"number": 1, "is_draft": false}, false},
		{"the STRING \"false\" is not a bool, so false", d{"number": 1, "is_draft": "false"}, false},
		{"the STRING \"true\" is not a bool, so false", d{"number": 1, "is_draft": "true"}, false},
		{"the empty string is not a bool, so false", d{"number": 1, "is_draft": ""}, false},
		{"null is not a bool, so false", d{"number": 1, "is_draft": nil}, false},
		{"a number is not a bool, so false", d{"number": 1, "is_draft": 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := Replay("tevel-a1", []events.Event{evt(events.RunPRState, tc.payload)})
			if state.PR == nil || state.PR.IsDraft != tc.want {
				t.Errorf("is_draft = %+v, want %v", state.PR, tc.want)
			}
		})
	}

	// An ABSENT key keeps whatever the run already had, which is the branch a
	// present-key-only reading gets wrong.
	kept := Replay("tevel-a1", []events.Event{
		evt(events.RunPRState, d{"number": 1, "is_draft": true}),
		evt(events.RunPRState, d{"number": 1, "ci": "success"}),
	})
	if kept.PR == nil || !kept.PR.IsDraft {
		t.Errorf("is_draft = %+v, want true kept across a refresh that never mentioned it", kept.PR)
	}
}
