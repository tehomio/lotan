// A tick that is TOLD which fleet it is, instead of deriving it from a pane.
//
// Everything in the spine suite ticks the way a scheduler launched in a tab
// does: $ZELLIJ_PANE_ID names the home pane, the home pane names the tab,
// the tab names the domain. A conductor process serving several domains
// cannot have that — it is one process, and at most one of its domains
// could be the tab it was started in — so it passes a FleetContext and
// states the three facts the chain used to derive.
//
// The hard part is what the anchor was quietly providing. A home pane is
// where focus is restored to after a close and which tab gets retitled, and
// a session with no client attached has neither; worse, `zellij action
// close-pane` acts on the REQUESTING CLIENT's focused pane, so with zero
// clients it exits 0 and does nothing at all. That is why a headless reap
// terminates the pane's wrapper instead, and why every assertion below
// about a culled pane is an assertion about the pane's ABSENCE from the
// world the tick left behind, never about a return value.
package scheduler

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	headlessDomain    = "infra"
	headlessTabBase   = "Infra"
	headlessSlavesTab = headlessTabBase + "-slaves"
	headlessBead      = "tevel-i1"
)

// headlessContext is the context every row here ticks with — a fleet with
// no home pane at all.
func headlessContext() *FleetContext {
	return &FleetContext{Domain: headlessDomain, TabBase: headlessTabBase, HomePaneID: nil}
}

// infraBead is one `bd ready` record belonging to the fleet the context
// names, opted in by the `auto` label. LEGACY: kept for the suites outside this
// file still on the legacy backlog; the rows here use drainBead.
func infraBead(id string) beads.Record { return domainBead(id, "Do a thing", headlessDomain) }

// newHeadlessWorld is the world fixture with the session nobody is attached
// to — see worldHeadless. LEGACY (selection by label): see newHeadlessDrainsWorld.
func newHeadlessWorld(t *testing.T) *world {
	t.Helper()
	return newWorld(t, worldHeadless())
}

// headlessSpawn is one tick's worth of setup: claim the bead and put a live
// wrapper in a pane, with a pid the FakeKill will honour.
func headlessSpawn(t *testing.T, w *world, beadID string) string {
	t.Helper()
	w.ready(infraBead(beadID))
	return headlessSpawnReady(t, w, beadID)
}

// headlessSpawnReady ticks the world with beadID already offered and returns
// its pane, once its wrapper is registered.
func headlessSpawnReady(t *testing.T, w *world, beadID string) string {
	t.Helper()
	w.tickAs(headlessContext(), nil)
	w.Beads.ReadyBeads = nil

	paneID := ""
	for _, pane := range w.workerPanes(headlessSlavesTab) {
		if strings.Contains(pane.Title, beadID) {
			paneID = pane.PaneID
		}
	}
	if paneID == "" {
		t.Fatalf("%s never got a pane", beadID)
	}
	w.record(beadID, events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run(beadID).SpawnToken}, events.ActorWorker)
	w.registerWrapper(4242, paneID)
	return paneID
}

// newHeadlessDrainsWorld is newHeadlessWorld in drains mode: every bead a row
// offers is admitted by a drain entry (w.ready).
func newHeadlessDrainsWorld(t *testing.T) *world {
	t.Helper()
	return newDrainsWorld(t, worldHeadless())
}

// headlessDrainSpawn is headlessSpawn for a drains-mode world: the bead is
// admitted by a one-bead drain.
func headlessDrainSpawn(t *testing.T, w *world, beadID string) string {
	t.Helper()
	w.ready(drainBead(beadID, "Do a thing"))
	return headlessSpawnReady(t, w, beadID)
}

// -- the fleet a context names ---------------------------------------------

// TestHeadlessAContextNamesTheFleetAMissingHomePaneCannot: the tab base,
// all come from the caller — and the fleet works, in a session where the anchor does not exist.
func TestHeadlessAContextNamesTheFleetAMissingHomePaneCannot(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(drainBead(headlessBead, "Do a thing"))

	report := w.tickAs(headlessContext(), nil)

	if report.HomeTab != headlessTabBase {
		t.Errorf("home tab = %q, want %q", report.HomeTab, headlessTabBase)
	}
	if report.SlavesTab != headlessSlavesTab {
		t.Errorf("slaves tab = %q, want %q", report.SlavesTab, headlessSlavesTab)
	}
	if _, ok := w.Zellij.TabNamed(headlessSlavesTab); !ok {
		t.Errorf("no %q tab; tabs = %v", headlessSlavesTab, tabNames(w))
	}
	if len(w.workerPanes(headlessSlavesTab)) == 0 {
		t.Errorf("no worker panes were started")
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != headlessBead {
		t.Errorf("claimed = %v, want [%s]", got, headlessBead)
	}
}

// refusingZellij fails RequireInside and HomePaneID outright: a context
// tick must consult neither.
type refusingZellij struct {
	*zellij.Fake
	reached []string
}

func (z *refusingZellij) RequireInside() error {
	z.reached = append(z.reached, "RequireInside")
	return errs.Zellijf("a context tick must not consult the environment")
}

func (z *refusingZellij) HomePaneID() (string, error) {
	z.reached = append(z.reached, "HomePaneID")
	return "", errs.Zellijf("a context tick must not consult the environment")
}

// TestHeadlessAContextFleetNeverReachesForTheEnvironment: RequireInside and
// $ZELLIJ_PANE_ID are both skipped — whether the session exists is the
// caller's problem, and it is the one holding the answer. A tick that still
// asked would fail in the exact deployment this exists for: a detached
// session, driven from outside it.
func TestHeadlessAContextFleetNeverReachesForTheEnvironment(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	refusing := &refusingZellij{Fake: w.Zellij}
	w.S.Mux = adaptFake(refusing)
	w.ready(drainBead(headlessBead, "Do a thing"))

	report := w.tickAs(headlessContext(), nil)

	if len(refusing.reached) != 0 {
		t.Errorf("the tick consulted the environment: %v", refusing.reached)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
	if got := len(w.workerPanes(headlessSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1", got)
	}
}

// TestHeadlessTheHomeTabIsSimplyNotRetitledWhenThereIsNoHomePane: retitle's
// other half still runs — the slaves tab is named, and the tab that does
// not exist is skipped rather than raising or being invented.
func TestHeadlessTheHomeTabIsSimplyNotRetitledWhenThereIsNoHomePane(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(drainBead(headlessBead, "Do a thing"))
	w.tickAs(headlessContext(), nil)

	w.record(headlessBead, events.RunBlocked,
		map[string]any{"reason": "waiting on a human"}, events.ActorScheduler)
	w.Beads.ReadyBeads = nil
	report := w.tickAs(headlessContext(), nil)

	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
	if _, ok := w.Zellij.TabNamed(headlessTabBase); ok {
		t.Errorf("a home tab was invented; tabs = %v", tabNames(w))
	}
	var marked []string
	for _, tab := range w.Zellij.Tabs {
		if strings.HasPrefix(tab.Name, headlessSlavesTab) {
			marked = append(marked, tab.Name)
		}
	}
	want := headlessSlavesTab + " " + w.S.Config.Zellij.BlockedMarker
	if len(marked) != 1 || marked[0] != want {
		t.Errorf("slaves tabs = %v, want [%q]", marked, want)
	}
}

// -- the reap, with nobody attached ----------------------------------------

// TestHeadlessAReapWithNoHomePaneTerminatesTheWrapperAndThePaneGoes: the
// assertion is the pane's ABSENCE from the snapshot the next phase reads,
// not an exit code — close-pane returns 0 while doing nothing when no
// client is attached, which is the whole reason this path exists.
func TestHeadlessAReapWithNoHomePaneTerminatesTheWrapperAndThePaneGoes(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	paneID := headlessDrainSpawn(t, w, headlessBead)

	w.Beads.WorkerCloses(headlessBead)
	report := w.tickAs(headlessContext(), nil)

	if got := w.terminated(); len(got) != 1 || got[0] != 4242 {
		t.Errorf("terminated = %v, want [4242]", got)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s survived the reap", paneID)
	}
	if got := w.workerPanes(headlessSlavesTab); len(got) != 0 {
		t.Errorf("worker panes = %d, want none", len(got))
	}
	// Never the focus dance: there is no client to focus anything, and no
	// home pane to restore focus to afterwards.
	if len(w.Zellij.Closed) != 0 {
		t.Errorf("closed = %v, want none", w.Zellij.Closed)
	}
	if len(w.Zellij.FocusCalls) != 0 {
		t.Errorf("focus calls = %v, want none", w.Zellij.FocusCalls)
	}
	if !hasAction(report, "pane-released") {
		t.Errorf("no pane-released action: %v", report.Actions)
	}
}

// TestHeadlessAPaneWithNoWrapperPidStillFallsBackWithoutAHomePane: the
// legacy pane — spawned before a wrapper reported its pid — has nothing to
// signal, so it is closed the old way, with no focus to restore.
func TestHeadlessAPaneWithNoWrapperPidStillFallsBackWithoutAHomePane(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(drainBead(headlessBead, "Do a thing"))
	w.tickAs(headlessContext(), nil)
	w.Beads.ReadyBeads = nil
	paneID := w.workerPanes(headlessSlavesTab)[0].PaneID

	w.Beads.WorkerCloses(headlessBead)
	w.tickAs(headlessContext(), nil)

	if got := w.terminated(); len(got) != 0 {
		t.Errorf("terminated = %v, want none — there is no wrapper pid on record", got)
	}
	if got := w.Zellij.Closed; len(got) != 1 || got[0] != paneID {
		t.Errorf("closed = %v, want [%s]", got, paneID)
	}
	// Focused to close it; nothing restored.
	if got := w.Zellij.FocusCalls; len(got) != 1 || got[0] != paneID {
		t.Errorf("focus calls = %v, want [%s]", got, paneID)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s survived the reap", paneID)
	}
}

// -- what a conductor asks for on top --------------------------------------

func TestHeadlessASpawnBudgetOfZeroReconcilesWithoutStartingAnything(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(drainBead(headlessBead, "Do a thing"))

	budget := 0
	report := w.tickAs(headlessContext(), &budget)

	if got := w.workerPanes(headlessSlavesTab); len(got) != 0 {
		t.Errorf("worker panes = %d, want none", len(got))
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want nothing", w.Beads.Claimed)
	}
	// The tab still exists: reconciliation happened, only spawning was
	// withheld.
	if report.SlavesTab != headlessSlavesTab {
		t.Errorf("slaves tab = %q, want %q", report.SlavesTab, headlessSlavesTab)
	}
	// Nothing was selected, so nothing was counted — free_slots is what
	// says the fleet had room, and the conductor reads the two together.
	if report.ReadyCandidates != 0 {
		t.Errorf("ready_candidates = %d, want 0", report.ReadyCandidates)
	}
	if report.FreeSlots != 2 {
		t.Errorf("free_slots = %d, want 2", report.FreeSlots)
	}
}

// TestHeadlessABudgetAboveTheFleetsOwnCeilingGrantsNothingExtra: the cap is
// a ceiling, never a grant — max_panes still wins.
func TestHeadlessABudgetAboveTheFleetsOwnCeilingGrantsNothingExtra(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(
		drainBead("tevel-i1", "Do a thing"), drainBead("tevel-i2", "Do a thing"), drainBead("tevel-i3", "Do a thing"),
		drainBead("tevel-i4", "Do a thing"), drainBead("tevel-i5", "Do a thing"),
	)

	budget := 99
	w.tickAs(headlessContext(), &budget)

	if got := len(w.workerPanes(headlessSlavesTab)); got != 2 {
		t.Errorf("worker panes = %d, want 2 (the fixture's max_panes)", got)
	}
}

// TestHeadlessReserveExtraReachesTheWrapperOnlyWhenItWasAskedFor: headroom
// a conductor sharing one machine between fleets has to leave; and, when it
// asks for none, an argv identical to the one a tab-anchored scheduler
// produces.
func TestHeadlessReserveExtraReachesTheWrapperOnlyWhenItWasAskedFor(t *testing.T) {
	w := newHeadlessDrainsWorld(t)
	w.ready(drainBead(headlessBead, "Do a thing"))

	greedyContext := headlessContext()
	greedyContext.ReserveExtra = 3
	w.tickAs(greedyContext, nil)
	greedy := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv

	if got := argvValueAfter(greedy, "--reserve-extra"); got != "3" {
		t.Fatalf("argv --reserve-extra = %q, want \"3\"; argv = %v", got, greedy)
	}
	// In front of the "--" that ends this wrapper's own options:
	// everything after it is the agent's line.
	if i, j := argvIndex(greedy, "--reserve-extra"), argvIndex(greedy, "--"); i < 0 || j < 0 || i > j {
		t.Errorf("--reserve-extra at %d is not before -- at %d in %v", i, j, greedy)
	}

	w.ready(drainBead("tevel-i2", "Do a thing"))
	w.tickAs(headlessContext(), nil)
	plain := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv

	if argvIndex(plain, "--reserve-extra") >= 0 {
		t.Errorf("--reserve-extra survived into a context that asked for none: %v", plain)
	}
}

// -- and the anchored tick, unchanged --------------------------------------

// outsideZellij refuses RequireInside and NOTHING ELSE, delegating the
// whole rest of the client — including a perfectly good HomePaneID and a
// session the anchor is happy with — to a real Fake.
//
// That narrowness is the point. The row above proves an anchored tick
// refuses outside zellij, but it cannot say WHICH check refused: a real
// CLI over an empty environment fails RequireInside and would fail
// HomePaneID a line later, both in the zellij family. This double makes
// the anchor succeed, so the refusal can only come from the gate.
type outsideZellij struct{ *zellij.Fake }

func (z *outsideZellij) InsideZellij() bool { return false }

func (z *outsideZellij) RequireInside() error {
	return errs.Zellijf("this process is not running inside zellij")
}

// TestHeadlessTheAnchoredRefusalComesFromTheGateNotTheAnchor: the
// RequireInside call is load-bearing on its own, not merely a nicer error
// in front of a failure the anchor would produce anyway.
//
// The two are NOT redundant in production either, which is what makes this
// worth a check rather than a deletion: $ZELLIJ_PANE_ID is an ordinary
// exported variable, so a shell that once ran inside zellij still carries
// it. HomePaneID answers happily there, and without the gate the tick
// would go on to reconcile a session this process is not in.
func TestHeadlessTheAnchoredRefusalComesFromTheGateNotTheAnchor(t *testing.T) {
	w := newDrainsWorld(t)
	w.S.Mux = adaptFake(&outsideZellij{Fake: w.Zellij})
	w.ready(drainBead("tevel-a1", "one"))

	_, err := w.tickErr(nil, nil)

	if err == nil {
		t.Fatalf("tick succeeded with the gate refusing, want a refusal")
	}
	if !errors.Is(err, errs.ErrZellij) {
		t.Errorf("error = %v, want a zellij-family refusal", err)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want none — the tick ran past the gate", w.Beads.Claimed)
	}
	// The same fixture WITH the gate satisfied ticks normally, which is
	// what makes the refusal above about RequireInside rather than about
	// anything else the double changed.
	other := newDrainsWorld(t)
	other.ready(drainBead("tevel-a1", "one"))
	other.tick()
	if got := len(other.Beads.Claimed); got != 1 {
		t.Fatalf("control world claimed %d beads, want 1 — the gate row proves nothing", got)
	}
}
