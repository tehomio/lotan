// THE SPINE: Scheduler.Tick end to end, against the world fixture.
//
// Covers the tab/console,
// spawn, completion+reap, revive, spawn-token, silent-pane, duplicate-title
// and worktree blocks, plus the rows that pin the phase ORDER the tick
// assembles. The briefing, blockers, stalls, adoption/attribution,
// guardrails/selection/molecule, metrics and review-dismissal blocks belong
// to the later suite arms and are deliberately not here.
package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/zellij"
)

// -- helpers used only by the spine ----------------------------------------

// hasAction reports whether the report carries an action of this kind.
func hasAction(report TickReport, kind string) bool {
	for _, action := range report.Actions {
		if action.Kind == kind {
			return true
		}
	}
	return false
}

// countActions is how many actions of this kind the report carries.
func countActions(report TickReport, kind string) int {
	n := 0
	for _, action := range report.Actions {
		if action.Kind == kind {
			n++
		}
	}
	return n
}

// hasError reports whether any report error contains substr.
func hasError(report TickReport, substr string) bool {
	for _, e := range report.Errors {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

// countEvents is how many journal entries of this kind a run carries.
func countEvents(records []events.Event, kind string) int {
	n := 0
	for _, record := range records {
		if record.Event == kind {
			n++
		}
	}
	return n
}

// agenticBead is the spine's bead builder: every bead in this file belongs
// to the `agentic` fleet the world fixture pins.
func agenticBead(id, title string, opts ...beads.BeadOption) beads.Record {
	return domainBead(id, title, worldDomain, opts...)
}

// -- spawning: the tab, the console, and the first pane --------------------

func TestTickFirstTickCreatesTheSlavesTabNextToTheHomeTab(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Do a thing"))

	report := w.tick()

	if report.HomeTab != worldHomeTabName {
		t.Errorf("home tab = %q, want %q", report.HomeTab, worldHomeTabName)
	}
	if report.SlavesTab != worldSlavesTab {
		t.Errorf("slaves tab = %q, want %q", report.SlavesTab, worldSlavesTab)
	}
	if _, ok := w.Zellij.TabNamed(worldSlavesTab); !ok {
		t.Errorf("no tab named %q in the session", worldSlavesTab)
	}
}

func TestTickSpawningClaimsTheBeadAndNamesThePaneAfterIt(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Add rate limiting"))

	w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want [tevel-a1]", got)
	}
	panes := w.workerPanes(worldSlavesTab)
	if len(panes) != 1 {
		t.Fatalf("worker panes = %d, want 1", len(panes))
	}
	if panes[0].Title != "tevel-a1 · Add rate limiting" {
		t.Errorf("pane title = %q, want %q", panes[0].Title, "tevel-a1 · Add rate limiting")
	}
	run := w.run("tevel-a1")
	if !run.Active() {
		t.Errorf("run is not active")
	}
	if run.Branch != "sched/a1" {
		t.Errorf("branch = %q, want sched/a1", run.Branch)
	}
}

func TestTickThePaneRunsTheWrapperAroundTheConfiguredAgent(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Do a thing"))

	w.tick()

	if len(w.Zellij.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Zellij.Spawns))
	}
	spawn := w.Zellij.Spawns[0]
	argv := spawn.Argv
	if !argvContainsWord(argv, "worker") {
		t.Errorf("argv %v does not run the worker subcommand", argv)
	}
	if len(argv) < 2 || argv[len(argv)-2] != "pi" || argv[len(argv)-1] != "/build tevel-a1" {
		t.Errorf("argv tail = %v, want [pi /build tevel-a1]", argv[max(0, len(argv)-2):])
	}
	if !strings.HasSuffix(spawn.Cwd, "lotan-a1") {
		t.Errorf("cwd = %q, want it to end in lotan-a1", spawn.Cwd)
	}
}

func TestTickThePaneCapIsRespected(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(
		drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"), drainBead("tevel-c3", "three"),
	)

	report := w.tick()

	if got := len(w.workerPanes(worldSlavesTab)); got != 2 {
		t.Errorf("worker panes = %d, want 2 (the fixture's max_panes)", got)
	}
	if report.FreeSlots != 0 {
		t.Errorf("free slots = %d, want 0", report.FreeSlots)
	}
	if len(w.Beads.Claimed) != 2 {
		t.Errorf("claimed = %v, want two beads", w.Beads.Claimed)
	}
}

func TestTickASecondTickDoesNotRespawnWorkThatIsAlreadyRunning(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil // bd no longer offers a claimed bead

	w.tick()

	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1", got)
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want [tevel-a1]", got)
	}
}

// -- pull requests, completion, reap ---------------------------------------

func TestTickAGreenPullRequestAloneDoesNotCullThePane(t *testing.T) {
	// The pane merges and closes its own bead; until then it keeps its slot.
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()

	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	pr := model.NewPullRequest(531)
	pr.CI = model.CiSuccess
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	report := w.tick()

	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1 — a merged PR alone must not cull", got)
	}
	if hasAction(report, "archived") {
		t.Errorf("the run was archived on a merged PR alone")
	}
}

func TestTickThePaneClosingItsBeadIsWhatCullsAndArchivesIt(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	paneID := w.workerPanes(worldSlavesTab)[0].PaneID

	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	// The pane lands its PR, closes its bead, and says so — in that order.
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")
	w.Beads.ReadyBeads = nil
	report := w.tick()

	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s is still in the session", paneID)
	}
	if got := w.workerPanes(worldSlavesTab); len(got) != 0 {
		t.Errorf("worker panes = %d, want none", len(got))
	}
	if _, err := os.Stat(w.S.Config.RunDir("tevel-a1")); !os.IsNotExist(err) {
		t.Errorf("the run directory survived the archive")
	}
	archived := archivedDirs(t, w, "tevel-a1")
	if len(archived) != 1 {
		t.Fatalf("archived dirs = %v, want exactly one", archived)
	}
	if _, err := os.Stat(filepath.Join(archived[0], "journal.jsonl")); err != nil {
		t.Errorf("archived journal: %v", err)
	}
	if !hasAction(report, "bead-closed") {
		t.Errorf("no bead-closed action: %v", report.Actions)
	}
	if !hasAction(report, "archived") {
		t.Errorf("no archived action: %v", report.Actions)
	}
}

func TestTickTheSchedulerNeverClosesABeadItself(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()

	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.tick()

	if len(w.Beads.Closed) != 0 {
		t.Errorf("closed = %v, want nothing — the pane closes its own bead", w.Beads.Closed)
	}
	status, err := w.Beads.StatusOf("tevel-a1")
	if err != nil {
		t.Fatalf("StatusOf: %v", err)
	}
	if status != "in_progress" {
		t.Errorf("bead status = %q, want in_progress", status)
	}
}

// -- loss and revival ------------------------------------------------------

func TestTickAPaneThatDisappearsIsNoticedAndRespawned(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	lost := w.workerPanes(worldSlavesTab)[0].PaneID

	w.Zellij.RemovePane(lost) // a human closed it, or zellij restarted
	report := w.tick()

	if !hasAction(report, "lost") {
		t.Errorf("no lost action: %v", report.Actions)
	}
	if !hasAction(report, "revived") {
		t.Errorf("no revived action: %v", report.Actions)
	}
	panes := w.workerPanes(worldSlavesTab)
	if len(panes) != 1 {
		t.Fatalf("worker panes = %d, want 1", len(panes))
	}
	if panes[0].PaneID == lost {
		t.Errorf("the replacement pane reused the lost pane's id")
	}
	if got := paneOrEmpty(w.run("tevel-a1").PaneID); got != panes[0].PaneID {
		t.Errorf("run pane = %q, want the fresh pane %q", got, panes[0].PaneID)
	}
}

func TestTickRevivalReusesTheExistingWorktreeRatherThanReclaiming(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	branch := w.run("tevel-a1").Branch

	w.Zellij.RemovePane(w.workerPanes(worldSlavesTab)[0].PaneID)
	w.tick()

	if got := w.run("tevel-a1").Branch; got != branch {
		t.Errorf("branch = %q, want the original %q", got, branch)
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want the one original claim", got)
	}
}

func TestTickRevivalCanBeSwitchedOff(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.S.ReviveEnabled = false
	w.Zellij.RemovePane(w.workerPanes(worldSlavesTab)[0].PaneID)
	w.Beads.ReadyBeads = nil

	report := w.tick()

	if !hasAction(report, "lost") {
		t.Errorf("no lost action: %v", report.Actions)
	}
	if hasAction(report, "revived") {
		t.Errorf("the run was revived with revive switched off")
	}
}

// -- the spawn token: the wrapper's own identity ---------------------------

func TestTickAReviveGivesTheReplacementPaneAnIdentityOfItsOwn(t *testing.T) {
	// The wrapper in the pane this run just lost has not been killed —
	// nothing kills it — so the replacement must not answer to the same
	// name.
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	first := w.run("tevel-a1").SpawnToken

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	w.tick()

	second := w.run("tevel-a1").SpawnToken
	if second == "" || second == first {
		t.Fatalf("spawn token = %q, want a fresh one (was %q)", second, first)
	}
	argv := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
	if got := argvValueAfter(argv, "--spawn"); got != second {
		t.Errorf("argv --spawn = %q, want the new token %q", got, second)
	}
}

// -- silent panes ----------------------------------------------------------

func TestTickAPaneWhoseCommandNeverRanIsCalledOut(t *testing.T) {
	// zellij keeps a pane open after its command dies; only silence gives
	// it away.
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()

	w.advance(10 * time.Minute)
	report := w.tick()

	found := false
	for _, e := range report.Errors {
		if strings.Contains(e, "tevel-a1") && strings.Contains(e, "reporting started") {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %v, want one naming tevel-a1 and 'reporting started'", report.Errors)
	}
}

func TestTickAPaneThatReportedStartedIsLeftAlone(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.record("tevel-a1", events.WorkerStarted, map[string]any{"phase": "starting"}, events.ActorWorker)

	w.advance(10 * time.Minute)
	report := w.tick()

	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

func TestTickAnAdoptedPaneIsNeverCalledOutForSilence(t *testing.T) {
	// Its wrapper predates us; there is no start we could be waiting on.
	w := newDrainsWorld(t)
	w.tick() // creates the slaves tab
	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no slaves tab")
	}
	w.Zellij.AddPane(tab.TabID, "tevel-a1 · Adopted work")
	w.tick()

	run := w.run("tevel-a1")
	if !run.Active() || run.PaneID == nil {
		t.Fatalf("tevel-a1 was not adopted: active=%v pane=%v", run.Active(), run.PaneID)
	}

	w.advance(10 * time.Minute)
	report := w.tick()

	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

func TestTickTheSilenceCheckCanBeTurnedOff(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Guardrails.SilentPaneSeconds = 0 }))
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()

	w.advance(10 * time.Minute)

	if report := w.tick(); len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none with the check off", report.Errors)
	}
}

// -- regressions -----------------------------------------------------------

func TestTickADuplicatePaneTitleIsReportedRatherThanFlipFlopped(t *testing.T) {
	// Adopting a duplicate would orphan the original and oscillate forever.
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Add rate limiting"))
	w.tick()
	original := w.workerPanes(worldSlavesTab)[0]
	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no slaves tab")
	}
	duplicate := w.Zellij.AddPane(tab.TabID, original.Title)

	report := w.tick()

	if got := paneOrEmpty(w.run("tevel-a1").PaneID); got != original.PaneID {
		t.Errorf("run pane = %q, want the original %q", got, original.PaneID)
	}
	if !hasError(report, duplicate) {
		t.Errorf("errors = %v, want one naming the duplicate pane %s", report.Errors, duplicate)
	}
	if hasAction(report, "adopted") {
		t.Errorf("the duplicate was adopted")
	}
}

func TestTickRevivingARunWithNoWorktreeMakesOneInsteadOfUsingTheRepo(t *testing.T) {
	// An adopted pane has no recorded worktree; the repo root is not a
	// fallback.
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick() // creates the slaves tab
	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no slaves tab")
	}
	w.Zellij.AddPane(tab.TabID, "tevel-zz9 · Started by hand")
	w.tick() // adopts it

	var adopted string
	for _, pane := range w.workerPanes(worldSlavesTab) {
		if strings.Contains(pane.Title, "zz9") {
			adopted = pane.PaneID
		}
	}
	if adopted == "" {
		t.Fatalf("tevel-zz9 was never adopted")
	}
	if got := w.run("tevel-zz9").Worktree; got != "" {
		t.Fatalf("adopted run already has worktree %q", got)
	}

	w.Zellij.RemovePane(adopted)
	w.tick() // notices the loss and revives

	revived := w.run("tevel-zz9")
	if !strings.HasSuffix(revived.Worktree, "lotan-zz9") {
		t.Errorf("worktree = %q, want it to end in lotan-zz9", revived.Worktree)
	}
	spawn := w.Zellij.Spawns[len(w.Zellij.Spawns)-1]
	if spawn.Cwd != revived.Worktree {
		t.Errorf("spawn cwd = %q, want the worktree %q", spawn.Cwd, revived.Worktree)
	}
	if spawn.Cwd == w.S.Config.RepoRoot {
		t.Errorf("the revive fell back to the repo root")
	}
}

func TestTickWorktreesCanBeSwitchedOffButOnlyByLoweringTheGuardrail(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = false
		c.Guardrails.RequireWorktree = false
	}))
	w.ready(drainBead("tevel-a1", "one"))

	w.tick()

	if len(w.Zellij.Spawns) == 0 {
		t.Fatalf("nothing was spawned")
	}
	if got := w.Zellij.Spawns[0].Cwd; got != w.S.Config.RepoRoot {
		t.Errorf("cwd = %q, want the repo root %q", got, w.S.Config.RepoRoot)
	}
	if got := w.run("tevel-a1").Branch; got != "" {
		t.Errorf("branch = %q, want empty with worktrees off", got)
	}
}

// -- phase ORDER: the boundaries that are load-bearing. Each row asserts an outcome that is only reachable if the
// two phases ran in the stated order within ONE tick.

// TestTickOrderBlockersRunBeforeRevive: a lost run whose bead gained a blocker must NOT be
// respawned. Only phase 2 running before phase 3 produces that — with the
// order swapped, revive reads a board on which the block has not yet been
// journalled and puts a fresh agent onto a bead with nothing to do.
func TestTickOrderBlockersRunBeforeRevive(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-7brd"}

	w.Zellij.RemovePane(w.workerPanes(worldSlavesTab)[0].PaneID)
	report := w.tick()

	if !hasAction(report, "lost") {
		t.Errorf("no lost action: %v", report.Actions)
	}
	if hasAction(report, "revived") {
		t.Errorf("a blocked run was revived — blockers did not run before revive")
	}
	if !hasAction(report, "revive-skipped") {
		t.Errorf("no revive-skipped action: %v", report.Actions)
	}
	if !w.run("tevel-a1").Lost {
		t.Errorf("run is not lost")
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("released = %v, want none — the claim and worktree are kept", w.Beads.Released)
	}
}

// TestTickOrderADeadWorkersFreedSlotIsRefilledInTheSameTick pins phase 9's
// position BEFORE spawn — the half of its placement that is observable.
//
// A run whose worker died holds a slot until phase 9 hands its bead back.
// The fleet is at its two-pane ceiling and a third bead is ready, so the
// third pane can only start if the release happened EARLIER IN THIS TICK
// than spawn. Move dead-workers behind spawn and the queue waits a whole
// poll interval for a slot that was already free.
func TestTickOrderADeadWorkersFreedSlotIsRefilledInTheSameTick(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"))
	w.tick()
	if got := len(w.workerPanes(worldSlavesTab)); got != 2 {
		t.Fatalf("worker panes = %d, want the fleet at its ceiling", got)
	}

	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	if !w.run("tevel-a1").WorkerExited() {
		t.Fatalf("fixture is not set up: the run does not read as having exited")
	}
	w.advance(10 * time.Minute) // past the dead-worker grace
	w.ready(drainBead("tevel-c3", "three"))

	report := w.tick()

	if !hasAction(report, "released-dead-worker") {
		t.Fatalf("phase 9 never released the dead worker: %v", report.Actions)
	}
	titles := w.paneTitles(worldSlavesTab)
	if !strings.Contains(titles, "tevel-c3") {
		t.Errorf("pane titles = %q, want the freed slot refilled with tevel-c3 in the same tick", titles)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 2 {
		t.Errorf("worker panes = %d, want the fleet back at its ceiling", got)
	}
}

// TestTickADeadWorkerClosureIsReapedInTheSameTick pins the ORDER half of
// cross-arm rule 11 — phase 9 THEN phase 10, in that order.
//
// The two phases are not merely both-run-per-tick: phase 9 FEEDS phase 10.
// When the `bd` re-read at the top of the dead-worker phase comes back
// closed, checkDeadWorkers does not release the run — it calls
// markBeadClosed (deadworkers.go, "confirmed closed before release; reap
// will cull it") and moves on. That journal write is exactly what makes the
// run Reapable() on the board reap re-reads a few lines later, so with the
// phases in their real order the closure is acted on and the pane freed in
// ONE tick. Swap the two calls in tick.go and the run waits a whole poll
// interval before reap ever sees the closed status — which is what this
// test fails on.
//
// The fixture reaches markBeadClosed's branch specifically — rather than
// having phase 6 mark the bead closed, which would make reap's work
// order-insensitive — by giving `bd` a status of "CLOSED" in caps.
// refreshCompletion compares the status RAW, so it does not match; the
// dead-worker phase normalises with strings.ToLower/TrimSpace, so it does. That
// asymmetry is deliberate, not a bug being exploited.
func TestTickADeadWorkerClosureIsReapedInTheSameTick(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil

	w.Beads.Statuses["tevel-a1"] = strings.ToUpper(beads.StatusClosed)
	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.advance(10 * time.Minute) // well past the dead-worker grace

	report := w.tick()

	if hasAction(report, "released-dead-worker") {
		t.Fatalf("fixture is wrong: the run was released rather than marked closed: %v", report.Actions)
	}
	if !hasAction(report, "bead-closed") {
		t.Fatalf("phase 9 did not mark the bead closed: %v", report.Actions)
	}
	if !hasAction(report, "archived") {
		t.Errorf("phase 10 did not reap phase 9's closure in the same tick — the phases are "+
			"out of order, so the run waits a whole poll interval: %v", report.Actions)
	}
}

// TestTickFocusIsResolvedOnATickWithNoFreeSlot pins the placement of the
// focus resolution: OUTSIDE the free-slot check, not inside it.
//
// The fixture is the one that tells the two placements apart — a fleet at
// its pane ceiling, so nothing spawns this tick, WITH a focus set. Both of
// focusScopes's jobs still have to happen there. Retiring a finished epic is
// the load-bearing one: focus is durable journal state, so a fleet whose
// epic closed while every pane was busy would stay pointed at it, refusing
// the whole backlog, until a slot happened to free. Reporting the FOCUS
// line matters for the same tick and the same reason — a fleet with every
// pane busy is exactly when a reader wants to know what it is draining.
// Move the focusScopes call inside `if free > 0` and this test is what
// fails.
func TestTickFocusIsResolvedOnATickWithNoFreeSlot(t *testing.T) {
	fillToCeiling := func(w *world) {
		t.Helper()
		// Both panes are filled from beneath the epic drain the subtests then
		// end or report, so it is the only entry the report lists.
		w.Beads.ChildrenByParent["tevel-e9"] = []beads.Record{drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two")}
		w.Beads.ReadyBeads = w.Beads.ChildrenByParent["tevel-e9"]
		w.drain("tevel-e9", false)
		w.tick()
		w.Beads.ReadyBeads = nil
		if got := len(w.workerPanes(worldSlavesTab)); got != w.S.Config.Zellij.MaxPanes {
			t.Fatalf("fixture is not at the ceiling: worker panes = %d, want %d",
				got, w.S.Config.Zellij.MaxPanes)
		}
	}

	t.Run("a finished epic is retired", func(t *testing.T) {
		w := newDrainsWorld(t)
		fillToCeiling(w)
		w.Beads.Statuses["tevel-e9"] = beads.StatusClosed

		report := w.tick()

		if !hasAction(report, "focus-cleared") {
			t.Errorf("the closed epic was not retired on a tick that spawns nothing: %v", report.Actions)
		}
	})

	t.Run("a live epic is still reported", func(t *testing.T) {
		w := newDrainsWorld(t)
		fillToCeiling(w)
		w.Beads.ChildrenByParent["tevel-e9"] = append(w.Beads.ChildrenByParent["tevel-e9"], drainBead("tevel-c3", "three"))

		report := w.tick()

		if hasAction(report, "focus-cleared") {
			t.Fatalf("fixture is wrong: the live epic was retired: %v", report.Actions)
		}
		if len(report.Focuses) != 1 || report.Focuses[0]["epic"] != "tevel-e9" {
			t.Errorf("report.Focuses = %v, want the drain payload on a tick that spawns nothing", report.Focuses)
		}
	})
}

// TestTickAReapableRunIsExemptFromTheDeadWorkerRelease pins the invariant
// that makes phases 9 and 10 able to share one snapshot: no run reap will
// look at can have had its pane removed by phase 9, because phase 9 does
// not touch a run whose bead is closed.
//
// The fixture is the one place the two phases could otherwise collide: a
// run that is REAPABLE (its journal carries the bead's close) and that
// ALSO looks exactly like a dead worker to phase 9 — its wrapper exited
// non-zero, and it has been quiet far longer than the grace. `bd` is asked
// again at phase 9 and answers with a WORKABLE status, which is what sends
// a candidate down the release path; the exemption is therefore the only
// thing standing between this run and a cull-plus-handback. Remove it
// and the run is released (its pane killed, its bead handed back) instead
// of reaped, and the snapshot the next phase holds is stale about the very
// pane it is about to act on.
func TestTickAReapableRunIsExemptFromTheDeadWorkerRelease(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil

	// The pane closed the bead and the journal remembers it — but `bd`
	// itself is left where the claim put it, `in_progress`, which is a
	// WORKABLE status. So nothing but the exemption keeps phase 9 off this
	// run.
	w.record("tevel-a1", events.RunBeadClosed,
		map[string]any{"reason": "the pane closed its bead"}, events.ActorScheduler)
	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	run := w.run("tevel-a1")
	if !run.Reapable() || !run.WorkerExited() {
		t.Fatalf("fixture is not set up: reapable=%v exited=%v", run.Reapable(), run.WorkerExited())
	}
	status, err := w.Beads.StatusOf("tevel-a1")
	if err != nil {
		t.Fatalf("StatusOf: %v", err)
	}
	if _, workable := beads.WorkableStatuses[status]; !workable {
		t.Fatalf("fixture is not set up: bd says %q, want a workable status — only those "+
			"reach the release path", status)
	}
	w.advance(10 * time.Minute) // well past the dead-worker grace

	report := w.tick()

	if hasAction(report, "released-dead-worker") {
		t.Errorf("a run whose bead is closed was released as a dead worker: %v", report.Actions)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("released = %v, want none — a closed bead is never handed back", w.Beads.Released)
	}
	if !hasAction(report, "archived") {
		t.Errorf("the reapable run was not reaped: %v", report.Actions)
	}
}

// TestTickOrderSpawnFillsTheSlotsDeadWorkersAndReapJustFreed is the "freed
// slot is refilled in the same tick" row: bead closed -> cull -> archive -> pick up the next bead, with no round
// trip. Only spawn running AFTER reap, on a board re-read after it, does
// that.
func TestTickOrderSpawnFillsTheSlotsDeadWorkersAndReapJustFreed(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(
		drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"),
		drainBead("tevel-c3", "three", beads.WithPriority(2)),
	)
	w.tick()
	if got := len(w.workerPanes(worldSlavesTab)); got != 2 {
		t.Fatalf("worker panes = %d, want 2", got)
	}

	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")
	w.ready(drainBead("tevel-c3", "three", beads.WithPriority(2)))
	w.tick()

	titles := w.paneTitles(worldSlavesTab)
	if !strings.Contains(titles, "tevel-c3") {
		t.Errorf("pane titles = %q, want the freed slot refilled with tevel-c3", titles)
	}
	if strings.Contains(titles, "tevel-a1") {
		t.Errorf("pane titles = %q, want tevel-a1 gone", titles)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 2 {
		t.Errorf("worker panes = %d, want 2", got)
	}
}

// TestTickOrderRetitleRunsAfterEverythingElse pins phase 12's placement:
// the titles describe the world AFTER the phases, not before them.
//
// The marker is produced BY A PHASE IN THIS TICK — the blockers phase asks
// `bd`, learns the bead gained a dependency, and journals the block — which
// is what makes this an ordering row rather than a rendering one. A retitle
// run any earlier reads a board on which nothing is blocked yet and leaves
// the pane and both tabs unmarked until the NEXT tick.
func TestTickOrderRetitleRunsAfterEverythingElse(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Deploy the MCP"))
	w.tick()
	if got := w.workerPanes(worldSlavesTab)[0].Title; strings.HasPrefix(got, w.S.Config.Zellij.BlockedMarker) {
		t.Fatalf("fixture is not set up: the pane is already marked (%q)", got)
	}

	// The dependency appears while the bead is claimed and running: `bd
	// ready` filtered it once, at spawn, and nothing re-asks except the
	// blockers phase.
	w.Beads.ReadyBeads = nil
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-7brd"}
	report := w.tick()

	marker := w.S.Config.Zellij.BlockedMarker
	// DELIBERATE (tevel-m9zu6.222): a blocked run is parked in the tick that
	// finds the block, so its pane is culled and carries no title; the tab
	// markers below are what still prove retitle ran after the block.
	if panes := w.workerPanes(worldSlavesTab); len(panes) != 0 {
		t.Fatalf("worker panes = %d, want 0 — the blocked run's pane is parked", len(panes))
	}
	if _, ok := w.Zellij.TabNamed(worldHomeTabName + " " + marker); !ok {
		t.Errorf("home tab was not marked; tabs = %v", tabNames(w))
	}
	if _, ok := w.Zellij.TabNamed(worldSlavesTab + " " + marker); !ok {
		t.Errorf("slaves tab was not marked; tabs = %v", tabNames(w))
	}
	if len(report.Blocked) == 0 || report.Blocked[0]["run"] != "tevel-a1" {
		t.Errorf("blocked = %v, want tevel-a1", report.Blocked)
	}
}

// TestTickRetitleSeesTheSlavesTabSpawnCreatedInTheSameTick pins the FRESH
// snapshot phase 12 takes, as against reusing phase 9's.
//
// The slaves tab does not exist when the tick starts; ensureSlavesTab
// creates it inside the spawn block, which is AFTER every earlier snapshot
// this tick took. So a tab that has to carry an attention marker can only
// be found — and therefore only be renamed — by a snapshot read after
// spawn. Hand retitle any earlier one and matchTab finds nothing and the
// marker waits a whole poll interval.
//
// The marker source is a pending question on the SHARED journal, which is
// the one attention condition that needs no run: it is true at the top of
// the very first tick, before anything has been spawned.
func TestTickRetitleSeesTheSlavesTabSpawnCreatedInTheSameTick(t *testing.T) {
	w := newDrainsWorld(t)
	// Revive would otherwise create the slaves tab in phase 3, ahead of
	// phase 9's snapshot, and the row would prove nothing.
	w.S.ReviveEnabled = false
	w.record(config.SchedulerRunID, events.InputRequested, map[string]any{
		"question_id": "q1",
		"question":    "which of these two should the fleet do first?",
	}, events.ActorScheduler)
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	marker := w.S.Config.Zellij.NeedsInputMarker
	want := worldSlavesTab + " " + marker
	if _, ok := w.Zellij.TabNamed(want); !ok {
		t.Errorf("no tab named %q — the tab created this tick was never marked; tabs = %v",
			want, tabNames(w))
	}
	if !hasAction(report, "retitled-tab") {
		t.Errorf("no retitled-tab action: %v", report.Actions)
	}
}

// TestTickRetitleMarksEveryAttentionSourceOnTheTabs walks the four
// conditions retitle reads off the board. Each is a separate field on
// ActiveFlags and a separate marker, and dropping any one of them is
// invisible unless something drives that condition alone.
//
// Blocked has its own row above (it is the one an ordering row needs);
// this covers the other three and re-covers blocked so the four are read
// side by side.
func TestTickRetitleMarksEveryAttentionSourceOnTheTabs(t *testing.T) {
	markers := MarkersOf(newDrainsWorld(t).S.Config)
	for _, row := range []struct {
		name   string
		marker string
		// parked: the condition parks the run, culling its pane, so only the
		// tabs (not a pane title) can carry the marker (tevel-m9zu6.222).
		parked bool
		// arm puts the board into exactly one attention condition,
		// between the tick that spawned the run and the tick that reads it.
		arm func(w *world)
	}{
		{"exhausted", markers.Exhausted, true, func(w *world) {
			w.record("tevel-a1", events.RunExhausted,
				map[string]any{"reason": "it ran out of ideas"}, events.ActorWorker)
		}},
		{"blocked", markers.Blocked, true, func(w *world) {
			w.record("tevel-a1", events.RunBlocked,
				map[string]any{"reason": "waiting on tevel-7brd"}, events.ActorScheduler)
		}},
		{"needs-input", markers.NeedsInput, false, func(w *world) {
			w.record("tevel-a1", events.InputRequested,
				map[string]any{"question_id": "q1", "question": "which way?"}, events.ActorWorker)
		}},
		// The only one of the four that cannot be journalled straight in:
		// phase 7 RETRACTS a stall whose run has journalled anything
		// recently, so the condition has to be produced the way the
		// scheduler produces it — a run silent past the grace whose screen
		// does not change across the settle gap.
		{"stalled", markers.Stalled, false, func(w *world) {
			// The check demands proof an agent is in there at all before
			// it will judge the screen (StallSupersededBy).
			w.record("tevel-a1", events.WorkerStarted, map[string]any{}, events.ActorWorker)
			w.advance(20 * time.Minute) // past stall.grace_seconds (900)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			w := newDrainsWorld(t)
			w.ready(drainBead("tevel-a1", "one"))
			w.tick()
			w.Beads.ReadyBeads = nil

			row.arm(w)
			w.tick()

			for _, want := range []string{
				worldHomeTabName + " " + row.marker,
				worldSlavesTab + " " + row.marker,
			} {
				if _, ok := w.Zellij.TabNamed(want); !ok {
					t.Errorf("no tab named %q; tabs = %v", want, tabNames(w))
				}
			}
			// The PANE carries it too, which is what proves the condition
			// reached the board rather than only the tab-name ladder.
			if row.parked {
				return // its pane was culled; nothing carries a title
			}
			if got := w.paneTitles(worldSlavesTab); !strings.HasPrefix(got, row.marker) {
				t.Errorf("pane titles = %q, want them to start with %q", got, row.marker)
			}
		})
	}
}

// TestTickRetitleRenamesOnlyWhatDrifted covers the diff-then-rename guard
// from both sides: a title that already describes the board costs no
// zellij round trip and produces no action, and one that has drifted
// produces exactly one of each.
//
// Both halves matter. Without the first, `if desired != pane.Title` can be
// `if true` and every tick renames every pane forever. Without the second,
// the report.Add can be deleted outright and the rename becomes silent.
func TestTickRetitleRenamesOnlyWhatDrifted(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Deploy the MCP"))
	w.tick()
	w.Beads.ReadyBeads = nil

	// Nothing about the run has changed, so its title still describes it.
	steady := w.tick()
	if n := countActions(steady, "retitled"); n != 0 {
		t.Errorf("retitled actions on a steady tick = %d, want 0: %v", n, steady.Actions)
	}
	if n := countActions(steady, "retitled-tab"); n != 0 {
		t.Errorf("retitled-tab actions on a steady tick = %d, want 0: %v", n, steady.Actions)
	}

	// Now the title genuinely drifts: the run asks a question, so the pane
	// wants the needs-input marker it does not have. (Not a block: since
	// tevel-m9zu6.222 a blocked run's pane is culled, not retitled.)
	w.record("tevel-a1", events.InputRequested,
		map[string]any{"question_id": "q1", "question": "which way?"}, events.ActorWorker)
	drifted := w.tick()

	if n := countActions(drifted, "retitled"); n != 1 {
		t.Errorf("retitled actions = %d, want exactly 1: %v", n, drifted.Actions)
	}
	marker := w.S.Config.Zellij.NeedsInputMarker
	for _, action := range drifted.Actions {
		if action.Kind != "retitled" {
			continue
		}
		if action.RunID != "tevel-a1" || !strings.HasPrefix(action.Detail, marker) {
			t.Errorf("retitled action = %+v, want tevel-a1 and the new title", action)
		}
	}
}

// TestTickRetitleSkipsAHomePaneThatIsNoLongerInTheSession: the home tab is
// renamed only when the home pane can still be FOUND. A conductor holds
// the id it was given, and the pane behind it may have been closed since —
// that is the same case as a fleet that never had one, and neither is a
// fault.
//
// The distinction this pins is that the LOOKUP decides, not the presence of
// an id: the context below carries a perfectly good-looking pane id that
// names nothing, over a session whose home tab is right there and would be
// renamed if the miss were not honoured.
func TestTickRetitleSkipsAHomePaneThatIsNoLongerInTheSession(t *testing.T) {
	w := newDrainsWorld(t)
	stale := "terminal_9999"
	context := &FleetContext{Domain: worldDomain, TabBase: worldHomeTabName, HomePaneID: &stale}
	w.ready(drainBead("tevel-a1", "one"))
	w.tickAs(context, nil)
	w.Beads.ReadyBeads = nil

	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "waiting on a human"}, events.ActorScheduler)
	report := w.tickAs(context, nil)

	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none — a home pane that is gone is not a fault", report.Errors)
	}
	marker := w.S.Config.Zellij.BlockedMarker
	// The slaves tab IS marked, which is what makes the home tab's silence
	// about the missing pane rather than about a board with nothing on it.
	if _, ok := w.Zellij.TabNamed(worldSlavesTab + " " + marker); !ok {
		t.Fatalf("the slaves tab was not marked; tabs = %v", tabNames(w))
	}
	if _, ok := w.Zellij.TabNamed(worldHomeTabName); !ok {
		t.Errorf("the home tab is no longer named %q; tabs = %v", worldHomeTabName, tabNames(w))
	}
	if _, ok := w.Zellij.TabNamed(worldHomeTabName + " " + marker); ok {
		t.Errorf("the home tab was renamed from a pane id that names nothing; tabs = %v",
			tabNames(w))
	}
}

// renameFailingZellij fails every RenamePane, delegating everything else
// to a real Fake — zellij.Fake's own RenamePane never errors, so this is
// the only way to make a LATE phase raise after the report has already
// accumulated something worth discarding.
type renameFailingZellij struct{ *zellij.Fake }

func (z *renameFailingZellij) RenamePane(string, string) error {
	return errs.Zellijf("rename-pane exited 1")
}

// TestTickAFailedTickHandsBackNoPartialReport: a tick that failed
// mid-phase has no partial report, and nothing tries to backfill one. The
// accumulated report is discarded, not returned alongside the error.
//
// The failure is planted in phase 12, the second-to-last, so by the time
// it fires the report is carrying its tab names, its domain, its max-panes
// and a blocked run. Return `report` instead of `TickReport{}` on any of
// those error paths and this reads every one of them back.
func TestTickAFailedTickHandsBackNoPartialReport(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Deploy the MCP"))
	w.tick()
	w.Beads.ReadyBeads = nil

	// A drifted title, so retitle actually reaches for a rename, and a
	// pending question so the report has something on it to leak. (Not a
	// block: a blocked run's pane is culled since tevel-m9zu6.222, leaving
	// nothing to rename.)
	w.record("tevel-a1", events.InputRequested,
		map[string]any{"question_id": "q1", "question": "which way?"}, events.ActorWorker)
	w.S.Mux = adaptFake(&renameFailingZellij{Fake: w.Zellij})

	report, err := w.tickErr(nil, nil)

	if err == nil {
		t.Fatalf("tick succeeded, want the rename failure to propagate")
	}
	if !errors.Is(err, errs.ErrZellij) {
		t.Errorf("error = %v, want a zellij-family error", err)
	}
	if !reflect.DeepEqual(report, TickReport{}) {
		t.Errorf("report = %+v, want the zero value — a failed tick reports nothing", report)
	}
}

// -- the three seam threads Tick is the wiring point for -------------------

// TestTickSeamSpawnBudgetReachesTheSpawnLoop proves spawnBudget is CONSUMED
// downstream rather than merely accepted. Three beads are ready and the
// fleet has two free slots, so every upstream default (max_panes = 2,
// max_spawns_per_tick = 10) would allow TWO spawns; a budget of 1 is the
// only thing in the tick that can produce exactly one. Drop the parameter
// at any hop — never read, or passed as the free-slot count instead of
// min()'d with it — and this reads 2.
func TestTickSeamSpawnBudgetReachesTheSpawnLoop(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(
		drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"), drainBead("tevel-c3", "three"),
	)

	budget := 1
	report := w.tickAs(nil, &budget)

	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want exactly 1 — the budget is what stops the second", got)
	}
	if got := len(w.Beads.Claimed); got != 1 {
		t.Errorf("claimed = %v, want exactly one bead", w.Beads.Claimed)
	}
	// The same fixture WITHOUT the budget takes two, which is what makes
	// the assertion above about the budget rather than about the fixture.
	if report.MaxPanes != 2 {
		t.Errorf("max_panes = %d, want 2 — there was room for a second pane", report.MaxPanes)
	}
	other := newDrainsWorld(t)
	other.ready(w.Beads.ReadyBeads...)
	other.tick()
	if got := len(other.workerPanes(worldSlavesTab)); got != 2 {
		t.Fatalf("control world spawned %d panes, want 2 — the budget row proves nothing", got)
	}
}

// TestTickSeamReserveExtraThreadsFromTheContextToTheWorkerArgv proves the
// FleetContext's ReserveExtra reaches WorkerArgv, and that a tick given no
// context CLEARS it. The default is zero and WorkerArgv omits the flag
// entirely at zero, so the presence of "--reserve-extra 3" in the argv can
// only come from the context — and its absence on the second tick can only
// come from the reset.
func TestTickSeamReserveExtraThreadsFromTheContextToTheWorkerArgv(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))

	w.tickAs(&FleetContext{Domain: worldDomain, TabBase: worldHomeTabName, ReserveExtra: 3}, nil)

	greedy := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
	if got := argvValueAfter(greedy, "--reserve-extra"); got != "3" {
		t.Fatalf("argv --reserve-extra = %q, want \"3\"; argv = %v", got, greedy)
	}
	// In front of the "--" that ends the wrapper's own options: everything
	// after it is the agent's line.
	if i, j := argvIndex(greedy, "--reserve-extra"), argvIndex(greedy, "--"); i < 0 || j < 0 || i > j {
		t.Errorf("--reserve-extra at %d is not before -- at %d in %v", i, j, greedy)
	}

	// A tick with NO context has nothing to set it from, so it must CLEAR
	// it rather than inherit the last fleet's headroom.
	w.ready(drainBead("tevel-a2", "two"))
	w.tick()

	plain := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
	if argvIndex(plain, "--reserve-extra") >= 0 {
		t.Errorf("--reserve-extra leaked into an anchored tick: %v", plain)
	}
	if w.S.ReserveExtra != 0 {
		t.Errorf("ReserveExtra = %d after an anchored tick, want 0", w.S.ReserveExtra)
	}
}

// TestTickSeamPromptsResolveReachesSpawnAndBrief proves the prompts
// fingerprints resolved at the TOP of the tick reach the two phases that
// read them: spawn stamps the WORKER fingerprint on the pane it creates,
// and the report carries the SUPERVISOR one. Both are content hashes of
// files that exist only in this test's own repo root, so neither value can
// come from a default: an empty prompts document set hashes to the empty
// string, which is exactly what a dropped resolve would leave behind.
func TestTickSeamPromptsResolveReachesSpawnAndBrief(t *testing.T) {
	w := newDrainsWorld(t)
	// Give the two prompt audiences real documents, so their fingerprints
	// are non-empty and distinguishable from the unresolved zero value.
	writePrompt(t, w, "worker.md", "the worker's instructions")
	writePrompt(t, w, "supervisor.md", "the supervisor's instructions")
	w.S.Config.Prompts.Worker = []string{"worker.md"}
	w.S.Config.Prompts.Supervisor = []string{"supervisor.md"}

	w.ready(drainBead("tevel-a1", "one"))
	report := w.tick()

	if report.PromptsSupervisor == "" {
		t.Errorf("report.PromptsSupervisor is empty — resolve never reached the report")
	}
	if w.S.Prompts.Worker == "" {
		t.Fatalf("the tick resolved no worker fingerprint")
	}
	// The stamp spawn wrote onto the run is the fingerprint the tick
	// resolved — not a value the run could have carried from anywhere else.
	if got := w.run("tevel-a1").SpawnPromptFingerprint; got != w.S.Prompts.Worker {
		t.Errorf("run prompt fingerprint = %q, want the resolved %q", got, w.S.Prompts.Worker)
	}
	if report.PromptsSupervisor == w.S.Prompts.Worker {
		t.Errorf("the two audiences hashed identically (%q) — the fixture proves nothing",
			report.PromptsSupervisor)
	}
}

// TestTickReportCarriesTheSupervisorSkillFingerprint proves the tick fills
// report.PromptsSupervisorSkill from the supervisor skill files it resolves at
// the top: a skill file that exists only in this test's repo root yields a
// non-empty fingerprint equal to what prompts.Resolve computes for the config.
func TestTickReportCarriesTheSupervisorSkillFingerprint(t *testing.T) {
	w := newDrainsWorld(t)
	skill := filepath.Join(prompts.CoreRoot(w.S.Config), ".lotan", "skills", "lotan-supervisor.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	if err := os.WriteFile(skill, []byte("the supervisor skill"), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	w.ready(drainBead("tevel-a1", "one"))
	report := w.tick()

	want := prompts.Resolve(w.S.Config).SupervisorSkill
	if want == "" {
		t.Fatalf("prompts.Resolve found no supervisor skill — the fixture proves nothing")
	}
	if report.PromptsSupervisorSkill != want {
		t.Errorf("report.PromptsSupervisorSkill = %q, want %q", report.PromptsSupervisorSkill, want)
	}
}

// -- small argv/session helpers -------------------------------------------

func argvIndex(argv []string, want string) int {
	for i, arg := range argv {
		if arg == want {
			return i
		}
	}
	return -1
}

func argvContainsWord(argv []string, want string) bool { return argvIndex(argv, want) >= 0 }

// argvValueAfter is the element following the first occurrence of flag, or
// "" when the flag is absent or last.
func argvValueAfter(argv []string, flag string) string {
	i := argvIndex(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		return ""
	}
	return argv[i+1]
}

func tabNames(w *world) []string {
	names := make([]string, 0, 4)
	for _, tab := range w.Zellij.Tabs {
		names = append(names, tab.Name)
	}
	return names
}

// archivedDirs are the archive directories whose name starts with the run
// id.
func archivedDirs(t *testing.T, w *world, runID string) []string {
	t.Helper()
	entries, err := os.ReadDir(w.S.Config.ArchiveDir())
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), runID+"-") {
			out = append(out, filepath.Join(w.S.Config.ArchiveDir(), entry.Name()))
		}
	}
	return out
}

// writePrompt drops one prompt document into the fixture's repo root.
func writePrompt(t *testing.T, w *world, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.S.Config.RepoRoot, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write prompt %s: %v", name, err)
	}
}
