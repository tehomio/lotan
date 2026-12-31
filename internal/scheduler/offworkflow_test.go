package scheduler

// The scheduler half of "Off-workflow Build run is parked when its pull
// request is first seen", "Off-workflow detection reads the whole run" and
// "Off-workflow parked run is not accepted as done" (contract
// off-workflow-park): a Build run that shows a pull request with neither
// sign — no Build position reported, no molecule declared — is blocked and
// parked in the tick that first sees the pull request, and a run so parked is
// held out of reap and run.summary until a person clears the block.
//
// Every row drives whole ticks through newWorld's real Store, so the journal
// each assertion reads is the one the tick wrote.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
)

// owReason is the run.blocked reason the spec fixes for an off-workflow park.
func owReason(number int64) string {
	return fmt.Sprintf("off-workflow: pull request #%d shows no Build position reported and no molecule declared", number)
}

// owShowPR makes the fake GitHub answer a pull request of the given state for
// runID's branch, so the next tick's refreshPullRequests records it.
func owShowPR(t *testing.T, w *world, runID string, number int64, state model.PrState) {
	t.Helper()
	branch := w.run(runID).Branch
	if branch == "" {
		t.Fatalf("fixture: %s has no branch, so refreshPullRequests would never see a pull request", runID)
	}
	pr := model.NewPullRequest(number)
	pr.State = state
	w.Github.ByBranch[branch] = pr
}

// owEvents is runID's journal records of kind.
func owEvents(w *world, runID, kind string) []events.Event {
	var out []events.Event
	for _, rec := range w.journal(runID) {
		if rec.Event == kind {
			out = append(out, rec)
		}
	}
	return out
}

// owSeq is the Seq of the first record of kind in runID's journal, or -1.
func owSeq(w *world, runID, kind string) int64 {
	for _, rec := range w.journal(runID) {
		if rec.Event == kind {
			return rec.Seq
		}
	}
	return -1
}

// assertOffWorkflowParked checks that runID carries exactly one off-workflow
// run.blocked (scheduler-recorded, the spec's reason, after the pull request
// was recorded) and is parked needs-human with a person alerted.
func assertOffWorkflowParked(t *testing.T, w *world, report TickReport, runID string, number int64) {
	t.Helper()
	blocked := owEvents(w, runID, events.RunBlocked)
	if len(blocked) != 1 {
		t.Fatalf("%s: run.blocked records = %d, want exactly one (actions=%v errors=%v)",
			runID, len(blocked), report.Actions, report.Errors)
	}
	b := blocked[0]
	if b.Actor != events.ActorScheduler {
		t.Errorf("%s: run.blocked actor = %q, want %q", runID, b.Actor, events.ActorScheduler)
	}
	if b.Data[events.RunBlockedOffWorkflowKey] != true {
		t.Errorf("%s: run.blocked off_workflow = %v, want true", runID, b.Data[events.RunBlockedOffWorkflowKey])
	}
	if got, want := b.Data["reason"], owReason(number); got != want {
		t.Errorf("%s: run.blocked reason = %q, want %q", runID, got, want)
	}
	if pr, blk := owSeq(w, runID, events.RunPRState), b.Seq; pr < 0 || blk < pr {
		t.Errorf("%s: run.pr_state seq %d, run.blocked seq %d — the block must follow the pull request it reads", runID, pr, blk)
	}
	parked := owEvents(w, runID, events.RunParked)
	if len(parked) != 1 {
		t.Fatalf("%s: run.parked records = %d, want exactly one", runID, len(parked))
	}
	if reason, _ := parked[0].Data["reason"].(string); !strings.Contains(reason, "off-workflow") {
		t.Errorf("%s: run.parked reason = %q, want the off-workflow token", runID, reason)
	}
	if gate, _ := parked[0].Data["human_gate"].(map[string]any); gate == nil || gate["kind"] != GateKindUnnamedBlock {
		t.Errorf("%s: run.parked human_gate = %v, want kind %q (a person must clear it; not a strand)",
			runID, parked[0].Data["human_gate"], GateKindUnnamedBlock)
	}
	if got := w.Beads.LabelsAdded[runID]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("%s: labels added = %v, want [%s]", runID, got, ParkLabel)
	}
	if !strings.Contains(report.HumanGateNotice, runID) {
		t.Errorf("HumanGateNotice = %q, want it to alert a person about %s", report.HumanGateNotice, runID)
	}
	run := w.run(runID)
	if !run.Blocked || !run.OffWorkflowParked || !run.ParkFlagged {
		t.Errorf("%s: Blocked=%v OffWorkflowParked=%v ParkFlagged=%v, want all true",
			runID, run.Blocked, run.OffWorkflowParked, run.ParkFlagged)
	}
}

// assertNotOffWorkflowParked checks the rule left runID alone.
func assertNotOffWorkflowParked(t *testing.T, w *world, runID string) {
	t.Helper()
	for _, rec := range owEvents(w, runID, events.RunBlocked) {
		if rec.Actor == events.ActorScheduler {
			t.Errorf("%s: the scheduler journaled run.blocked %v, want none", runID, rec.Data)
		}
	}
	if n := len(owEvents(w, runID, events.RunParked)); n != 0 {
		t.Errorf("%s: run.parked records = %d, want none", runID, n)
	}
	if got := w.Beads.LabelsAdded[runID]; len(got) != 0 {
		t.Errorf("%s: labels added = %v, want none", runID, got)
	}
}

// owDestructive is every runner call that would touch a branch, a worktree
// or a pull request.
func owDestructive(calls [][]string) [][]string {
	var out [][]string
	for _, argv := range calls {
		joined := strings.Join(argv, " ")
		for _, verb := range []string{"worktree remove", "branch -D", "branch -d", "push", "gh pr", "reset --hard"} {
			if strings.Contains(joined, verb) {
				out = append(out, argv)
				break
			}
		}
	}
	return out
}

// TestOffWorkflowParksABuildRunInTheTickThatFirstSeesItsPR is at-1: a Build
// run whose pull request appears with neither sign is blocked with the
// off-workflow reason, parked needs-human and its pane closed in that same
// tick, and nothing touches its pull request, branch or worktree.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Off-workflow Build run is parked when its pull request is first seen
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Off-workflow park acts in the tick that first sees the pull request
func TestOffWorkflowParksABuildRunInTheTickThatFirstSeesItsPR(t *testing.T) {
	w := newWorld(t)
	paneID := parkRun(t, w)
	// A phase that is no Build position: the run is working, just not on a
	// Build molecule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "implementing"}, events.ActorWorker)
	before := w.run("tevel-a1")
	if before.BuildPositionReported || before.PR != nil {
		t.Fatalf("fixture: BuildPositionReported=%v PR=%v, want neither", before.BuildPositionReported, before.PR)
	}
	owShowPR(t, w, "tevel-a1", 77, model.PrOpen)
	calls := len(w.Runner.Calls)

	report := w.tick()

	assertOffWorkflowParked(t, w, report, "tevel-a1", 77)
	if !slices.Equal(w.terminated(), []int{4242}) {
		t.Errorf("signalled = %v, want the wrapper 4242 in the tick that saw the pull request", w.terminated())
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the off-workflow run's pane is still open after the tick that saw its pull request")
	}
	if got := owDestructive(w.Runner.Calls[calls:]); len(got) != 0 {
		t.Errorf("branch/worktree/pull request commands run: %v", got)
	}
	after := w.run("tevel-a1")
	if after.Branch != before.Branch || after.Worktree != before.Worktree || after.PR == nil || after.PR.Number != 77 {
		t.Errorf("branch %q→%q worktree %q→%q PR %v — all must be kept",
			before.Branch, after.Branch, before.Worktree, after.Worktree, after.PR)
	}
	for name, list := range map[string][]string{
		"released": w.Beads.Released, "blocked in bd": w.Beads.Blocked, "closed": w.Beads.Closed,
	} {
		if slices.Contains(list, "tevel-a1") {
			t.Errorf("the bead was %s", name)
		}
	}
	for _, kind := range []string{"worktree-removed", "archived"} {
		if hasAction(report, kind) {
			t.Errorf("parking did %s: %v", kind, report.Actions)
		}
	}
}

// TestOffWorkflowLeavesARunThatFollowedItsWorkflow is at-2: a run that
// reported any build.* or build-direct.* position, or whose molecule
// declaration names it — including a terra-style run that declared a
// molecule but reports no position, and runs whose sign predates a respawn —
// is never parked by the rule.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Off-workflow detection reads the whole run
func TestOffWorkflowLeavesARunThatFollowedItsWorkflow(t *testing.T) {
	position := func(phase string) func(*world) {
		return func(w *world) {
			w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": phase}, events.ActorWorker)
		}
	}
	declare := func(w *world) {
		w.record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
			"root": "tevel-mol-x1", "beads": []any{"tevel-mol-x1.1"}, "poured_by": "tevel-a1",
		}, events.ActorWorker)
		// terra-style: it says what it is doing, but never as a Build position.
		w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "terra: drafting"}, events.ActorWorker)
	}
	for _, tc := range []struct {
		name     string
		sign     func(*world)
		respawn  bool
		position bool
		declared bool
	}{
		{name: "build position", sign: position("build.implement"), position: true},
		{name: "build-direct position", sign: position("build-direct.hygiene"), position: true},
		{name: "terra-style declared molecule, no position", sign: declare, declared: true},
		{name: "build position before a respawn", sign: position("build.implement"), respawn: true, position: true},
		{name: "molecule declared before a respawn", sign: declare, respawn: true, declared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			paneID := parkRun(t, w)
			tc.sign(w)
			if tc.respawn {
				w.Zellij.RemovePane(paneID)
				w.tick()
				if n := len(owEvents(w, "tevel-a1", events.RunRevived)); n != 1 {
					t.Fatalf("fixture: run.revived = %d, want the run respawned once", n)
				}
				w.record("tevel-a1", events.WorkerStarted,
					map[string]any{"pid": 5151, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
				w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "reviewing"}, events.ActorWorker)
			}
			run := w.run("tevel-a1")
			board, err := w.Store.LoadBoard()
			if err != nil {
				t.Fatalf("LoadBoard: %v", err)
			}
			if run.BuildPositionReported != tc.position || board.MoleculeDeclaredBy("tevel-a1") != tc.declared {
				t.Fatalf("fixture: BuildPositionReported=%v MoleculeDeclaredBy=%v, want %v %v",
					run.BuildPositionReported, board.MoleculeDeclaredBy("tevel-a1"), tc.position, tc.declared)
			}
			if tc.respawn && run.Phase != "reviewing" {
				t.Fatalf("fixture: Phase = %q, want the respawned pane's own reviewing", run.Phase)
			}
			owShowPR(t, w, "tevel-a1", 78, model.PrOpen)

			report := w.tick()
			report = mergeReports(report, w.tick())

			if w.run("tevel-a1").PR == nil {
				t.Fatal("fixture: the pull request was never recorded, so the rule had nothing to read")
			}
			assertNotOffWorkflowParked(t, w, "tevel-a1")
			if hasAction(report, "parked") || hasAction(report, "pane-released") {
				t.Errorf("a run on its workflow was parked: %v", report.Actions)
			}
		})
	}
}

// mergeReports concatenates two ticks' actions and errors.
func mergeReports(a, b TickReport) TickReport {
	a.Actions = append(a.Actions, b.Actions...)
	a.Errors = append(a.Errors, b.Errors...)
	return a
}

// TestOffWorkflowParkCommentIsNotAStrand is the tick-level half of at-3: the
// bd comment of an off-workflow park names the off-workflow reason and is
// resumed by clearing the block, never by the strand's release.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Off-workflow park keeps the pull request, the branch and the worktree
func TestOffWorkflowParkCommentIsNotAStrand(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 79, model.PrOpen)

	report := w.tick()

	comments := w.Beads.Comments["tevel-a1"]
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want exactly one", comments)
	}
	if !strings.Contains(comments[0], "reason: blocked: "+owReason(79)) {
		t.Errorf("comment lacks the off-workflow reason:\n%s", comments[0])
	}
	if !strings.Contains(comments[0], config.Program+" blocked --run tevel-a1 --clear") {
		t.Errorf("comment does not say to clear the block:\n%s", comments[0])
	}
	if strings.Contains(comments[0], " release --run ") {
		t.Errorf("comment calls the off-workflow park a dead-worker strand:\n%s", comments[0])
	}
	if a, ok := actionOf(report, "parked"); !ok || !strings.Contains(a.Detail, "off-workflow") {
		t.Errorf("parked action = %+v, want the off-workflow token", a)
	}
}

// TestOffWorkflowLeavesAResearchRun is the first half of at-4: a research
// run with a pull request is never the rule's business.
func TestOffWorkflowLeavesAResearchRun(t *testing.T) {
	w := researchWorld(t)
	w.tick()
	run := w.run(researchBead)
	if !run.IsResearch() || !run.Active() {
		t.Fatalf("fixture: research run workflow=%q active=%v", run.Workflow, run.Active())
	}
	w.record(researchBead, events.RunPRState, prPayload(model.NewPullRequest(80)), events.ActorScheduler)
	if w.run(researchBead).PR == nil {
		t.Fatal("fixture: the research run carries no pull request")
	}

	w.tick()

	assertNotOffWorkflowParked(t, w, researchBead)
}

// TestOffWorkflowLeavesARunAlreadyParkedOffWorkflow is the second half of
// at-4: a run already OffWorkflowParked — here one a person has since
// unblocked — is never blocked by the rule again.
func TestOffWorkflowLeavesARunAlreadyParkedOffWorkflow(t *testing.T) {
	w := newWorld(t)
	paneID := parkRun(t, w)
	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "earlier", events.RunBlockedOffWorkflowKey: true}, events.ActorScheduler)
	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorHuman)
	if run := w.run("tevel-a1"); !run.OffWorkflowParked || run.Blocked {
		t.Fatalf("fixture: OffWorkflowParked=%v Blocked=%v, want true false", run.OffWorkflowParked, run.Blocked)
	}
	owShowPR(t, w, "tevel-a1", 81, model.PrOpen)

	w.tick()
	w.tick()

	if n := len(owEvents(w, "tevel-a1", events.RunBlocked)); n != 1 {
		t.Errorf("run.blocked records = %d, want only the earlier one", n)
	}
	if n := len(owEvents(w, "tevel-a1", events.RunParked)); n != 0 {
		t.Errorf("run.parked records = %d, want none", n)
	}
	if _, still := w.Zellij.Pane(paneID); !still {
		t.Error("the pane of a run already parked once was closed again")
	}
}

// TestOffWorkflowDoesNotFireAgainAfterTheHumanUnblocks is the third half of
// at-4: after a person clears the off-workflow block, the run is revived and
// the rule never fires on it again, its pull request still showing.
func TestOffWorkflowDoesNotFireAgainAfterTheHumanUnblocks(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 82, model.PrOpen)
	assertOffWorkflowParked(t, w, w.tick(), "tevel-a1", 82)
	w.tick() // the culled pane is noticed lost

	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorHuman)
	report := w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("fixture: the unblocked run was not revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	w.tick()
	w.tick()

	if n := len(owEvents(w, "tevel-a1", events.RunBlocked)); n != 1 {
		t.Errorf("run.blocked records = %d, want the one off-workflow block only", n)
	}
	if n := len(owEvents(w, "tevel-a1", events.RunParked)); n != 1 {
		t.Errorf("run.parked records = %d, want the one park only", n)
	}
	if run := w.run("tevel-a1"); run.Blocked || run.PR == nil {
		t.Errorf("run Blocked=%v PR=%v, want unblocked with its pull request kept", run.Blocked, run.PR)
	}
}

// TestOffWorkflowParksAPullRequestFirstSeenMergedWithItsBeadClosed is at-5:
// the pull request appears already merged and the pane has already closed
// the bead. In that one tick the run is blocked off-workflow and parked;
// run.bead_closed is still recorded, but neither run.summary nor run.reaped
// is, and the run is not archived. The park comment does not claim the bead
// is kept in_progress.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Off-workflow parked run is not accepted as done
func TestOffWorkflowParksAPullRequestFirstSeenMergedWithItsBeadClosed(t *testing.T) {
	w := newWorld(t)
	paneID := parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 83, model.PrMerged)
	w.Beads.WorkerCloses("tevel-a1")

	report := w.tick()

	assertOffWorkflowParked(t, w, report, "tevel-a1", 83)
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the pane is still open")
	}
	if n := len(owEvents(w, "tevel-a1", events.RunBeadClosed)); n != 1 {
		t.Errorf("run.bead_closed records = %d, want one — the close is recorded, not undone", n)
	}
	for _, kind := range []string{events.RunSummary, events.RunReaped} {
		if n := len(owEvents(w, "tevel-a1", kind)); n != 0 {
			t.Errorf("%s records = %d, want none while the off-workflow block stands", kind, n)
		}
	}
	if _, err := os.Stat(w.S.Config.RunDir("tevel-a1")); err != nil {
		t.Errorf("the run directory is gone (archived?): %v", err)
	}
	if hasAction(report, "archived") {
		t.Errorf("the run was archived: %v", report.Actions)
	}
	if !hasAction(report, "reap-held") {
		t.Errorf("no reap-held report line: %v", report.Actions)
	}
	if comments := w.Beads.Comments["tevel-a1"]; len(comments) != 1 || strings.Contains(comments[0], "in_progress") {
		t.Errorf("park comment = %q, want one that does not claim the bead is kept in_progress", comments)
	}
	if a, _ := actionOf(report, "parked"); strings.Contains(a.Detail, "in_progress") {
		t.Errorf("parked detail = %q, claims the bead is kept in_progress", a.Detail)
	}
	if !slices.Equal(w.Beads.Closed, []string{"tevel-a1"}) || len(w.Beads.Released) != 0 {
		t.Errorf("bead closed=%v released=%v, want it left closed as the pane left it", w.Beads.Closed, w.Beads.Released)
	}
}

// TestOffWorkflowHoldsAMergedRunAndRetriesItsParkLabel is at-5 across ticks:
// a run whose pull request is first seen merged (bead still open) is parked,
// and parkRuns no longer skips it, so a park label bd refused is retried on a
// later tick; nothing reaps or summarises it meanwhile.
func TestOffWorkflowHoldsAMergedRunAndRetriesItsParkLabel(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 84, model.PrMerged)
	w.Beads.LabelError = errBd

	first := w.tick()
	if n := len(owEvents(w, "tevel-a1", events.RunParked)); n != 1 {
		t.Fatalf("run.parked records = %d, want one in the tick that saw the merged pull request (actions=%v errors=%v)",
			n, first.Actions, first.Errors)
	}
	if run := w.run("tevel-a1"); !run.ParkLabelPending || !run.Merged() {
		t.Fatalf("fixture: ParkLabelPending=%v Merged=%v, want both true", run.ParkLabelPending, run.Merged())
	}
	w.Beads.LabelError = nil

	w.tick()
	w.tick()

	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("labels added = %v, want the pending %s label retried once bd accepts it", got, ParkLabel)
	}
	if n := len(owEvents(w, "tevel-a1", events.RunParkLabeled)); n != 1 {
		t.Errorf("run.park_labeled records = %d, want one", n)
	}
	for _, kind := range []string{events.RunSummary, events.RunReaped} {
		if n := len(owEvents(w, "tevel-a1", kind)); n != 0 {
			t.Errorf("%s records = %d, want none", kind, n)
		}
	}
	if run := w.run("tevel-a1"); !run.Blocked || !run.Active() {
		t.Errorf("Blocked=%v Active=%v, want the merged run still held", run.Blocked, run.Active())
	}
}

// TestOffWorkflowReapsOnceAfterTheHumanUnblocks is at-6: once a person
// clears the block of a run held with its bead closed, the next tick
// journals run.summary once and then run.reaped, and archives it.
func TestOffWorkflowReapsOnceAfterTheHumanUnblocks(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 85, model.PrMerged)
	w.Beads.WorkerCloses("tevel-a1")
	w.tick()
	if n := len(owEvents(w, "tevel-a1", events.RunReaped)); n != 0 {
		t.Fatalf("fixture: run.reaped = %d before the unblock, want none", n)
	}

	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorHuman)
	report := w.tick()

	if !hasAction(report, "archived") {
		t.Fatalf("not archived after the unblock: actions=%v errors=%v", report.Actions, report.Errors)
	}
	archived := archivedDirs(t, w, "tevel-a1")
	if len(archived) != 1 {
		t.Fatalf("archived dirs = %v, want one", archived)
	}
	records, err := journal.Read(filepath.Join(archived[0], "journal.jsonl"))
	if err != nil {
		t.Fatalf("read archived journal: %v", err)
	}
	summary, reaped := -1, -1
	var summaries, reaps int
	for i, rec := range records {
		switch rec.Event {
		case events.RunSummary:
			summaries++
			summary = i
		case events.RunReaped:
			reaps++
			reaped = i
		}
	}
	if summaries != 1 || reaps != 1 || summary > reaped {
		t.Errorf("run.summary ×%d at %d, run.reaped ×%d at %d — want one summary, then one reap",
			summaries, summary, reaps, reaped)
	}
}

// TestOffWorkflowTickFromJournalsParksTheUndeclaredRunOnly is at-7: one tick
// through the real Store over a temporary state directory, with both runs'
// journals and the scheduler run's journal on disk, parks the run that shows
// a pull request and has no declaration, and leaves alone the run a
// molecule.poured in the scheduler journal names.
func TestOffWorkflowTickFromJournalsParksTheUndeclaredRunOnly(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-b2", "two")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	if n := len(w.workerPanes(worldSlavesTab)); n != 2 {
		t.Fatalf("fixture: worker panes = %d, want both runs live", n)
	}
	w.record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-b2", "beads": []any{"tevel-mol-b2.1"}, "poured_by": "tevel-b2",
	}, events.ActorWorker)
	for _, id := range []string{"tevel-a1", config.SchedulerRunID, "tevel-b2"} {
		if _, err := os.Stat(w.Store.JournalPath(id)); err != nil {
			t.Fatalf("fixture: journal of %s not on disk: %v", id, err)
		}
	}
	owShowPR(t, w, "tevel-a1", 86, model.PrOpen)
	owShowPR(t, w, "tevel-b2", 87, model.PrOpen)

	report := w.tick()

	assertOffWorkflowParked(t, w, report, "tevel-a1", 86)
	assertNotOffWorkflowParked(t, w, "tevel-b2")
	if w.run("tevel-b2").PR == nil {
		t.Error("fixture: tevel-b2's pull request was never recorded")
	}
	if titles := w.paneTitles(worldSlavesTab); strings.Contains(titles, "tevel-a1") || !strings.Contains(titles, "tevel-b2") {
		t.Errorf("pane titles = %q, want tevel-a1 culled and tevel-b2 kept", titles)
	}
}
