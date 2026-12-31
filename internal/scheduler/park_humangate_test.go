package scheduler

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

const gateBlocker = "tevel-z9"

// errBdTracker is errBd as the tracker adapter reports it (a scheduler error). Drain
// resolution reads the drained beads every tick and survives that class of error by
// selecting nothing for the drain, where a bare error would fail the tick.
var errBdTracker = errs.Beadsf("bd is down")

// gateWorld is a world whose run tevel-a1 is blocked (via bd) by blocker, which carries labels.
func gateWorld(t *testing.T, blocker string, labels ...any) *world {
	t.Helper()
	w := newDrainsWorld(t)
	parkRun(t, w)
	w.Beads.Records[blocker] = beads.Bead(blocker, "Blocker", beads.WithLabels(labels))
	w.drain(blocker, true)
	w.Beads.BlockersByBead["tevel-a1"] = []string{blocker}
	return w
}

// twoRunWorld spawns tevel-a1 and tevel-a2, both blocked by blocker (needs-spec).
func twoRunWorld(t *testing.T, blocker string) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4; c.Guardrails.MaxSpawnsPerTick = 4 }))
	w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-a2", "two"))
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Beads.Records[blocker] = beads.Bead(blocker, "Blocker", beads.WithLabels([]any{"needs-spec"}))
	w.drain(blocker, true)
	// Rename the beads so run ids and bead ids differ, and run order differs from bead order.
	rebead(t, w, "tevel-a1", "tevel-b2")
	rebead(t, w, "tevel-a2", "tevel-b1")
	w.Beads.BlockersByBead["tevel-b2"] = []string{blocker}
	w.Beads.BlockersByBead["tevel-b1"] = []string{blocker}
	return w
}

// rebead re-claims run runID for beadID, so the folded run's BeadID differs from its RunID.
func rebead(t *testing.T, w *world, runID, beadID string) {
	t.Helper()
	w.record(runID, events.RunClaimed, map[string]any{"bead": beadID, "domain": worldDomain}, events.ActorScheduler)
	if got := w.run(runID); got.BeadID != beadID || got.RunID != runID {
		t.Fatalf("rebead: run %s bead %s", got.RunID, got.BeadID)
	}
}

func lastParked(t *testing.T, w *world, runID string) (events.Event, bool) {
	t.Helper()
	var found events.Event
	ok := false
	for _, e := range w.journal(runID) {
		if e.Event == events.RunParked {
			found, ok = e, true
		}
	}
	return found, ok
}

func gateData(t *testing.T, e events.Event) map[string]any {
	t.Helper()
	g, _ := e.Data["human_gate"].(map[string]any)
	return g
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Human-gated park classification and wording
func TestHumanGatedParkNeedsSpecBlockerWording(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")

	report := w.tick()

	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 {
		t.Fatalf("comments = %v", c)
	}
	for _, want := range []string{ResearchAction, "tevel-z9 await a person:"} {
		if !strings.Contains(c[0], want) {
			t.Errorf("comment lacks %q:\n%s", want, c[0])
		}
	}
	a, _ := actionOf(report, "parked")
	if !strings.Contains(a.Detail, ResearchAction) || !strings.Contains(a.Detail, " — needs a person: ") {
		t.Errorf("detail = %q", a.Detail)
	}
	if strings.Contains(c[0], "unblocks by itself") || strings.Contains(a.Detail, "unblocks by itself") {
		t.Errorf("gated wording claims it unblocks by itself:\n%s", c[0])
	}
	ev, ok := lastParked(t, w, "tevel-a1")
	if !ok {
		t.Fatal("no run.parked")
	}
	g := gateData(t, ev)
	if g["kind"] != GateKindNeedsSpec || g["action"] != ResearchAction ||
		!reflect.DeepEqual(g["blockers"], []any{"tevel-z9"}) {
		t.Errorf("human_gate = %#v", g)
	}
}

func TestHumanGatedParkDrainableBlockerKeepsTheOldWording(t *testing.T) {
	w := gateWorld(t, gateBlocker) // a plain blocker inside a live drain: drainable

	report := w.tick()

	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 || !strings.Contains(c[0], "it unblocks by itself once tevel-z9 close in bd") {
		t.Fatalf("comments = %v", c)
	}
	ev, _ := lastParked(t, w, "tevel-a1")
	if _, has := ev.Data["human_gate"]; has {
		t.Errorf("run.parked carries human_gate: %#v", ev.Data)
	}
	if a, _ := actionOf(report, "parked"); strings.Contains(a.Detail, "needs a person") {
		t.Errorf("detail = %q", a.Detail)
	}
}

func TestHumanGatedParkExhaustedOnlyKeepsTodaysComment(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)

	w.tick()

	ev, _ := lastParked(t, w, "tevel-a1")
	g := gateData(t, ev)
	if g["kind"] != GateKindExhausted || !reflect.DeepEqual(g["blockers"], []any{}) {
		t.Errorf("human_gate = %#v", g)
	}
	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 || c[0] != parkComment(w.run("tevel-a1"), ParkLabel, nil) {
		t.Errorf("comment differs from the ungated one:\n%v", c)
	}
}

func TestHumanGatedParkExhaustedAndBlockedByDrainable(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.drainBlocker("tevel-a")
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-a"}

	report := w.tick()

	ev, _ := lastParked(t, w, "tevel-a1")
	g := gateData(t, ev)
	if g["kind"] != GateKindExhausted || !reflect.DeepEqual(g["blockers"], []any{}) {
		t.Fatalf("human_gate = %#v", g)
	}
	c := w.Beads.Comments["tevel-a1"][0]
	remedy := "exhausted --run tevel-a1 --clear`"
	if !strings.Contains(c, remedy) || !strings.Contains(c, "tevel-a must also close in bd") {
		t.Errorf("comment:\n%s", c)
	}
	if strings.Contains(c, "unblocks by itself") || strings.Contains(c, "await a person") {
		t.Errorf("comment:\n%s", c)
	}
	if n := strings.Count(c, remedy); n != 1 {
		t.Errorf("exhausted remedy appears %d times", n)
	}
	a, _ := actionOf(report, "parked")
	if !strings.HasSuffix(a.Detail, " — needs a person: "+g["action"].(string)) {
		t.Errorf("detail = %q", a.Detail)
	}
}

func TestHumanGatedParkMixedBlockers(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.drainBlocker("tevel-a")
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z9", "tevel-a"}

	w.tick()

	c := w.Beads.Comments["tevel-a1"][0]
	for _, want := range []string{"tevel-z9 await a person: request Research", "; tevel-a must also close in bd"} {
		if !strings.Contains(c, want) {
			t.Errorf("comment lacks %q:\n%s", want, c)
		}
	}
	if strings.Contains(c, "unblocks by itself") {
		t.Errorf("comment:\n%s", c)
	}
	ev, _ := lastParked(t, w, "tevel-a1")
	if g := gateData(t, ev); !reflect.DeepEqual(g["blockers"], []any{"tevel-z9"}) {
		t.Errorf("human_gate = %#v", g)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#One comment on a human-gated blocker
func TestHumanGatedParkPostsOneBlockerCommentForTwoRuns(t *testing.T) {
	w := twoRunWorld(t, gateBlocker)

	w.tick()

	c := w.Beads.Comments[gateBlocker]
	if len(c) != 1 {
		t.Fatalf("blocker comments = %v, want exactly one", c)
	}
	for _, want := range []string{"2 parked run(s)", "- run tevel-a1 (bead tevel-b2): ", "- run tevel-a2 (bead tevel-b1): "} {
		if !strings.Contains(c[0], want) {
			t.Errorf("blocker comment lacks %q:\n%s", want, c[0])
		}
	}
	if strings.Index(c[0], "- run tevel-a1 ") > strings.Index(c[0], "- run tevel-a2 ") {
		t.Errorf("run lines are not in ascending run-id order:\n%s", c[0])
	}
	for _, id := range []string{"tevel-a1", "tevel-a2"} {
		parked, _ := lastParked(t, w, id)
		var got []events.Event
		for _, e := range w.journal(id) {
			if e.Event == events.RunBlockerCommented {
				got = append(got, e)
			}
		}
		if len(got) != 1 || got[0].Data["blocker_id"] != gateBlocker || got[0].Data["parked_at"] != parked.TS ||
			got[0].Data["run_id"] != id {
			t.Errorf("%s blocker_commented = %#v (parked TS %q)", id, got, parked.TS)
		}
	}
	w.tick()
	if got := w.Beads.Comments[gateBlocker]; len(got) != 1 {
		t.Errorf("next tick re-commented: %v", got)
	}
	if got := w.Beads.LabelsAdded[gateBlocker]; len(got) != 0 {
		t.Errorf("blocker labelled: %v", got)
	}
}

// manyRunWorld spawns n runs tevel-r00.. (spawned in descending id order), each re-claimed for bead tevel-b<NN>.
func manyRunWorld(t *testing.T, n int) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = n + 2; c.Guardrails.MaxSpawnsPerTick = n + 2 }))
	for i := n - 1; i >= 0; i-- {
		w.Beads.ReadyBeads = append(w.Beads.ReadyBeads, drainBead(fmt.Sprintf("tevel-r%02d", i), "r"))
	}
	w.tick()
	w.Beads.ReadyBeads = nil
	for i := 0; i < n; i++ {
		rebead(t, w, fmt.Sprintf("tevel-r%02d", i), fmt.Sprintf("tevel-b%02d", n-i))
		// Past the claim with no pane, so it is not handed back as stranded.
		w.record(fmt.Sprintf("tevel-r%02d", i), events.RunAdopted, map[string]any{"pane_id": ""}, events.ActorScheduler)
	}
	return w
}

func TestHumanGatedParkBlockerCommentListsRunsInRunIDOrder(t *testing.T) {
	const n = 16
	w := manyRunWorld(t, n)
	w.Beads.Records[gateBlocker] = beads.Bead(gateBlocker, "Blocker", beads.WithLabels([]any{"needs-spec"}))
	for i := 0; i < n; i++ {
		w.Beads.BlockersByBead[fmt.Sprintf("tevel-b%02d", n-i)] = []string{gateBlocker}
	}

	w.tick()

	c := w.Beads.Comments[gateBlocker]
	if len(c) != 1 {
		t.Fatalf("blocker comments = %v, want exactly one", c)
	}
	var got []string
	for _, line := range strings.Split(c[0], "\n")[1:] {
		got = append(got, strings.SplitN(strings.TrimPrefix(line, "- run "), " ", 2)[0])
	}
	var want []string
	for i := 0; i < n; i++ {
		want = append(want, fmt.Sprintf("tevel-r%02d", i))
	}
	if !slices.Equal(got, want) {
		t.Errorf("run lines = %v, want ascending run ids %v", got, want)
	}
}

// The board hands parkRuns its runs already ordered, so the per-blocker sort is pinned directly:
// waits queued in descending run-id order still produce ascending lines.
func TestCommentGatedBlockersSortsWaitsByRunID(t *testing.T) {
	const n = 16
	w := newDrainsWorld(t)
	pt := &parkTick{}
	for i := n - 1; i >= 0; i-- {
		run := model.RunState{RunID: fmt.Sprintf("tevel-r%02d", i), BeadID: fmt.Sprintf("tevel-b%02d", n-i)}
		pt.waits = append(pt.waits, blockerWait{run: run, parkedAt: "2026-01-02T03:04:05Z",
			gate: model.HumanGate{Kind: GateKindNeedsSpec, Action: ResearchAction, Blockers: []string{gateBlocker}}})
	}

	var report TickReport
	if err := w.S.commentGatedBlockers(pt, &report); err != nil {
		t.Fatal(err)
	}

	c := w.Beads.Comments[gateBlocker]
	if len(c) != 1 {
		t.Fatalf("comments = %v", c)
	}
	last := -1
	for i := 0; i < n; i++ {
		at := strings.Index(c[0], fmt.Sprintf("- run tevel-r%02d ", i))
		if at < 0 || at < last {
			t.Fatalf("run tevel-r%02d out of order (at %d, previous %d):\n%s", i, at, last, c[0])
		}
		last = at
	}
}

func TestHumanGatedParkCommentsSeveralBlockersInSortedOrder(t *testing.T) {
	const n = 16
	w := newDrainsWorld(t)
	parkRun(t, w)
	var named []string
	for i := n - 1; i >= 0; i-- { // descending, so BlockersByBead order is not sorted
		id := fmt.Sprintf("tevel-z%02d", i)
		named = append(named, id)
		w.Beads.Records[id] = beads.Bead(id, "Blocker", beads.WithLabels([]any{"needs-spec"}))
	}
	w.Beads.BlockersByBead["tevel-a1"] = named

	w.tick()

	var got []string
	for _, e := range w.journal("tevel-a1") {
		if e.Event == events.RunBlockerCommented {
			got = append(got, e.Data["blocker_id"].(string))
		}
	}
	want := slices.Sorted(slices.Values(named))
	if !slices.Equal(got, want) {
		t.Errorf("blocker_commented order = %v, want sorted %v", got, want)
	}
	for _, id := range named {
		if len(w.Beads.Comments[id]) != 1 {
			t.Errorf("%s comments = %v", id, w.Beads.Comments[id])
		}
	}
}

func blockerCommentedCount(w *world, id string) int {
	return countEvents(w.journal(id), events.RunBlockerCommented)
}

func TestHumanGatedParkBlockerCommentFailureIsBlockerOnly(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.Beads.CommentErrors = map[string]error{gateBlocker: errBd}

	report := w.tick()

	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || len(w.Beads.Comments["tevel-a1"]) != 1 ||
		!slices.Equal(w.Beads.LabelsAdded["tevel-a1"], []string{ParkLabel}) {
		t.Errorf("run not parked normally: comments=%v labels=%v", w.Beads.Comments, w.Beads.LabelsAdded)
	}
	if blockerCommentedCount(w, "tevel-a1") != 0 {
		t.Error("blocker_commented journaled despite the failed comment")
	}
	if !strings.Contains(strings.Join(report.Errors, "\n"), gateBlocker) {
		t.Errorf("errors = %q", report.Errors)
	}

	w.Beads.CommentErrors = nil
	w.tick()
	if got := w.Beads.Comments[gateBlocker]; len(got) != 1 {
		t.Errorf("blocker comments = %v, want one", got)
	}
	if blockerCommentedCount(w, "tevel-a1") != 1 {
		t.Error("blocker_commented not journaled after recovery")
	}
}

func TestHumanGatedParkBlockerReadFailureDefersTheFlag(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.Beads.ShowErrors = map[string]error{gateBlocker: errBdTracker}

	report := w.tick()

	if countEvents(w.journal("tevel-a1"), events.RunParked) != 0 || len(w.Beads.Comments["tevel-a1"]) != 0 {
		t.Errorf("flagged despite an unreadable blocker: comments=%v", w.Beads.Comments)
	}
	if !strings.Contains(strings.Join(report.Errors, "\n"), "cannot read blocker "+gateBlocker) {
		t.Errorf("errors = %q", report.Errors)
	}

	w.Beads.ShowErrors = nil
	w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
		t.Error("not flagged after the read recovered")
	}
}

func TestHumanGatedParkBlockerCommentReplaysWhenItsJournalLineIsLost(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.tick()
	if len(w.Beads.Comments[gateBlocker]) != 1 {
		t.Fatalf("fixture: blocker comments = %v", w.Beads.Comments[gateBlocker])
	}
	path := w.S.Store.JournalPath("tevel-a1")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if !strings.Contains(line, events.RunBlockerCommented) {
			kept = append(kept, line)
		}
	}
	if len(kept) == len(strings.Split(strings.TrimRight(string(raw), "\n"), "\n")) {
		t.Fatal("fixture: no run.blocker_commented line to delete")
	}
	if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	w.tick()
	if got := w.Beads.Comments[gateBlocker]; len(got) != 2 {
		t.Fatalf("after the lost line: blocker comments = %d, want 2", len(got))
	}
	w.tick()
	if got := w.Beads.Comments[gateBlocker]; len(got) != 2 {
		t.Errorf("replayed again: %d comments", len(got))
	}
}

const focusEpic = "tevel-e1"

// focusedGateWorld: a1 is running, then a focus on tevel-e1 (child tevel-e1.5) is set and ticked once.
func focusedGateWorld(t *testing.T) *world {
	t.Helper()
	w := newDrainsWorld(t)
	parkRun(t, w)
	ceilingEpic(w, focusEpic)
	w.Beads.ChildrenByParent[focusEpic] = []beads.Record{beads.Bead("tevel-e1.5", "Child", beads.WithLabels(nil))}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": focusEpic, "set_by": "aaron"}, events.ActorHuman)
	w.tick()
	return w
}

func TestHumanGatedParkFocusDrainMembership(t *testing.T) {
	t.Run("outside the epic", func(t *testing.T) {
		w := focusedGateWorld(t)
		w.Beads.Records["tevel-z"] = beads.Bead("tevel-z", "Z", beads.WithLabels(nil))
		w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z"}
		w.tick()
		ev, ok := lastParked(t, w, "tevel-a1")
		if !ok || gateData(t, ev)["kind"] != GateKindOutsideFocus {
			t.Errorf("run.parked = %#v", ev.Data)
		}
	})
	t.Run("inside the epic", func(t *testing.T) {
		w := focusedGateWorld(t)
		w.Beads.Records["tevel-e1.5"] = beads.Bead("tevel-e1.5", "Child", beads.WithLabels(nil))
		w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-e1.5"}
		w.tick()
		ev, ok := lastParked(t, w, "tevel-a1")
		if !ok {
			t.Fatal("not parked")
		}
		if _, has := ev.Data["human_gate"]; has {
			t.Errorf("run.parked = %#v", ev.Data)
		}
	})
}

func TestHumanGatedParkFocusListingFailureDefersTheFlag(t *testing.T) {
	w := focusedGateWorld(t)
	w.Beads.Records["tevel-z"] = beads.Bead("tevel-z", "Z", beads.WithLabels(nil))
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z"}
	w.Beads.UnfinishedErr = errs.Beadsf("list failed")

	report, err := w.tickErr(nil, nil)

	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	joined := strings.Join(report.Errors, "\n")
	if !strings.Contains(joined, "park: cannot list the focused drains' members from bd") {
		t.Errorf("errors = %q", report.Errors)
	}
	if strings.Contains(joined, "cannot read blocker") {
		t.Errorf("errors = %q", report.Errors)
	}
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 0 || len(w.Beads.Comments["tevel-a1"]) != 0 {
		t.Error("flagged despite the failed listing")
	}

	w.Beads.UnfinishedErr = nil
	w.tick()
	ev, ok := lastParked(t, w, "tevel-a1")
	if !ok || gateData(t, ev)["kind"] != GateKindOutsideFocus {
		t.Errorf("run.parked = %#v", ev.Data)
	}
}

// A listing outage defers only the runs that need drain membership (a named blocker); an
// exhausted-only run, with nothing to classify against the drains, is still flagged.
func TestHumanGatedParkFocusListingFailureStillFlagsRunsWithoutNamedBlockers(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4; c.Guardrails.MaxSpawnsPerTick = 4 }))
	w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-a2", "two"))
	w.tick()
	w.Beads.ReadyBeads = nil
	ceilingEpic(w, focusEpic)
	w.Beads.ChildrenByParent[focusEpic] = []beads.Record{beads.Bead("tevel-e1.5", "Child", beads.WithLabels(nil))}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": focusEpic, "set_by": "aaron"}, events.ActorHuman)
	w.tick()
	w.Beads.Records["tevel-z"] = beads.Bead("tevel-z", "Z", beads.WithLabels(nil))
	w.Beads.BlockersByBead["tevel-a2"] = []string{"tevel-z"} // forces the listing
	w.record("tevel-a1", events.RunExhausted,
		map[string]any{"reason": "verifier REFUTED 3 rounds", "node": "pkg-x.verify"}, events.ActorWorker)
	w.Beads.UnfinishedErr = errs.Beadsf("list failed")

	report := w.tick()

	if !strings.Contains(strings.Join(report.Errors, "\n"), "park: cannot list the focused drains' members from bd") {
		t.Fatalf("listing was not attempted: %q", report.Errors)
	}
	ev, ok := lastParked(t, w, "tevel-a1")
	if !ok || gateData(t, ev)["kind"] != GateKindExhausted || len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("exhausted-only run: run.parked = %#v, comments = %v", ev.Data, w.Beads.Comments["tevel-a1"])
	}
	if countEvents(w.journal("tevel-a2"), events.RunParked) != 0 || len(w.Beads.Comments["tevel-a2"]) != 0 {
		t.Error("the named-blocker run was flagged despite the failed listing")
	}
}

func TestHumanGatedParkCeilingDrainMembership(t *testing.T) {
	build := func(t *testing.T) *world {
		w := newDrainsWorld(t)
		parkRun(t, w)
		ceilingEpic(w, "tevel-e1")
		w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{ceilingBead("tevel-e1.1", 2, "tevel-x.1")}
		w.Beads.ChildrenByParent["tevel-x"] = []beads.Record{ceilingBead("tevel-x.1", 4)}
		w.Beads.ChildrenByParent["tevel-y"] = []beads.Record{ceilingBead("tevel-y.1", 4)}
		ceilingSet(w, "tevel-e1", ptr(2))
		return w
	}
	t.Run("pulled-in blocker is a member", func(t *testing.T) {
		w := build(t)
		w.Beads.Records["tevel-x.1"] = ceilingBead("tevel-x.1", 4)
		w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-x.1"}
		w.tick()
		ev, ok := lastParked(t, w, "tevel-a1")
		if !ok {
			t.Fatal("not parked")
		}
		if _, has := ev.Data["human_gate"]; has {
			t.Errorf("run.parked = %#v", ev.Data)
		}
	})
	t.Run("control: under no drain", func(t *testing.T) {
		w := build(t)
		w.Beads.Records["tevel-y.1"] = ceilingBead("tevel-y.1", 4)
		w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-y.1"}
		w.tick()
		ev, ok := lastParked(t, w, "tevel-a1")
		if !ok || gateData(t, ev)["kind"] != GateKindOutsideFocus {
			t.Errorf("run.parked = %#v", ev.Data)
		}
	})
}

func TestParkDrainOfClaimsEarliestDrain(t *testing.T) {
	build := func() []beads.Record {
		f := beads.NewFake()
		f.ChildrenByParent["tevel-ea"] = []beads.Record{beads.Bead("tevel-eb", "B", beads.WithLabels(nil))}
		f.ChildrenByParent["tevel-eb"] = []beads.Record{beads.Bead("tevel-eb.1", "B1", beads.WithLabels(nil))}
		unfinished, err := f.Unfinished()
		if err != nil {
			t.Fatal(err)
		}
		return unfinished
	}
	ea, eb := model.Focus{Epic: "tevel-ea"}, model.Focus{Epic: "tevel-eb"}
	if got := parkDrainOf([]model.Focus{ea, eb}, build())["tevel-eb.1"]; got != "tevel-ea" {
		t.Errorf("ea first: owner = %q, want tevel-ea", got)
	}
	if got := parkDrainOf([]model.Focus{eb, ea}, build())["tevel-eb.1"]; got != "tevel-eb" {
		t.Errorf("eb first: owner = %q, want tevel-eb", got)
	}
}

func TestHumanGatedParkOverlappingDrainsUseTheEarliest(t *testing.T) {
	for _, tc := range []struct {
		allowEpic string
		gated     bool
	}{{"tevel-ea", false}, {"tevel-eb", true}} {
		w, _ := overlapWorld(t, tc.allowEpic)
		w.Beads.Records["tevel-eb.1"] = beads.Bead("tevel-eb.1", "Shared", beads.WithLabels([]any{"no-auto"}))
		w.Beads.BlockersByBead["tevel-ea.1"] = []string{"tevel-eb.1"}

		w.tick()

		ev, ok := lastParked(t, w, "tevel-ea.1")
		if !ok {
			t.Fatalf("allow %s: not parked", tc.allowEpic)
		}
		g := gateData(t, ev)
		if tc.gated && (g == nil || g["kind"] != GateKindExcludedLabel) || !tc.gated && g != nil {
			t.Errorf("allow %s: human_gate = %#v", tc.allowEpic, g)
		}
	}
}

func TestHumanGatedParkClassifiesOnce(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.tick()
	w.Beads.Records[gateBlocker] = beads.Bead(gateBlocker, "Blocker", beads.WithLabels([]any{}))

	w.tick()
	report := w.tick()

	if n := countEvents(w.journal("tevel-a1"), events.RunParked); n != 1 {
		t.Errorf("run.parked count = %d, want 1", n)
	}
	if len(report.HumanGated) != 1 || report.HumanGated[0].Kind != GateKindNeedsSpec {
		t.Errorf("HumanGated = %+v", report.HumanGated)
	}
}

func TestHumanGatedReportFollowsTheEpisode(t *testing.T) {
	w := gateWorld(t, gateBlocker, "needs-spec")
	rebead(t, w, "tevel-a1", "tevel-b1")
	w.Beads.BlockersByBead["tevel-b1"] = []string{gateBlocker}

	first := w.tick()

	if len(first.HumanGated) != 1 {
		t.Fatalf("HumanGated = %+v", first.HumanGated)
	}
	run := w.run("tevel-a1")
	want := HumanGatedPark{RunID: "tevel-a1", BeadID: "tevel-b1", Blockers: []string{gateBlocker},
		Kind: GateKindNeedsSpec, Action: ResearchAction, ParkedAt: run.ParkedAt}
	if !reflect.DeepEqual(first.HumanGated[0], want) {
		t.Errorf("HumanGated[0] = %+v, want %+v", first.HumanGated[0], want)
	}
	n := first.HumanGateNotice
	if n == "" || strings.Contains(n, "\n") || !strings.Contains(n, "tevel-a1 on tevel-b1: "+ResearchAction) {
		t.Errorf("notice = %q", n)
	}

	later := w.tick()
	if len(later.HumanGated) != 1 || later.HumanGateNotice != "" {
		t.Errorf("later tick: HumanGated=%+v notice=%q", later.HumanGated, later.HumanGateNotice)
	}

	w.record("tevel-a1", events.RunHumanAlerted,
		map[string]any{"run_id": "tevel-a1", "parked_at": run.ParkedAt, "channel": "home_pane"}, events.ActorScheduler)
	if got := w.tick().HumanGated; len(got) != 0 {
		t.Errorf("alerted run still listed: %+v", got)
	}

	w.record("tevel-a1", events.RunUnparked, map[string]any{"label": ""}, events.ActorScheduler)
	w.advanceBoth(1_000_000_000)
	again := w.tick()
	if len(again.HumanGated) != 1 || again.HumanGated[0].ParkedAt == run.ParkedAt {
		t.Errorf("re-park: HumanGated = %+v (old parked_at %s)", again.HumanGated, run.ParkedAt)
	}
}

func TestHumanGatedReportNoticeIsEmptyForAnUngatedPark(t *testing.T) {
	w := gateWorld(t, gateBlocker)
	report := w.tick()
	if report.HumanGateNotice != "" || len(report.HumanGated) != 0 {
		t.Errorf("notice=%q HumanGated=%+v", report.HumanGateNotice, report.HumanGated)
	}
}

func TestHumanGatedKindsRoundTripThroughTheJournal(t *testing.T) {
	for _, kind := range []string{GateKindNeedsSpec, GateKindExcludedLabel, GateKindOutsideFocus,
		GateKindExhausted, GateKindUnnamedBlock, GateKindStrand} {
		w := newDrainsWorld(t)
		parkRun(t, w)
		w.record("tevel-a1", events.RunParked, map[string]any{
			"label": "", "label_pending": false,
			"human_gate": map[string]any{"kind": kind, "action": "do it", "blockers": []string{}},
		}, events.ActorScheduler)
		if got := w.run("tevel-a1").HumanGate; got == nil || got.Kind != kind {
			t.Errorf("kind %s folded to %+v", kind, got)
		}
	}
}

func TestHumanGateNoticeHostileFieldsStayOneLine(t *testing.T) {
	fresh := []HumanGatedPark{
		{RunID: "tevel-a1", BeadID: "tevel-b1", Action: "write the spec"},
		{RunID: "tevel-a2", BeadID: "tevel-b\n2\t x", Action: "do  this\u2028thing\nnow\tplease  ok"},
	}

	got := humanGateNotice(fresh)

	// ScrubName DELETES tab/newline (they do not become spaces); U+2028 survives it but strings.Fields
	// splits on it, so it becomes a single space; runs of spaces collapse.
	want := "shachar: 2 parked run(s) need a person: tevel-a1 on tevel-b1: write the spec; " +
		"tevel-a2 on tevel-b2 x: do this thingnowplease ok"
	if want = strings.Replace(want, "shachar", config.Program, 1); got != want {
		t.Errorf("notice =\n%q\nwant\n%q", got, want)
	}
	for _, r := range got {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '\u2028' || r == '\u2029' {
			t.Errorf("raw control %U in %q", r, got)
		}
	}
	if strings.Contains(got, "  ") || len(strings.Split(got, "\n")) != 1 || strings.Count(got, "; ") != 1 {
		t.Errorf("notice not single-line/single-spaced/joined by \"; \": %q", got)
	}
}

func commentedEvents(w *world, id string) []events.Event {
	var out []events.Event
	for _, e := range w.journal(id) {
		if e.Event == events.RunBlockerCommented {
			out = append(out, e)
		}
	}
	return out
}

func dropBlockerCommentedLine(t *testing.T, w *world, id string) {
	t.Helper()
	path := w.S.Store.JournalPath(id)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	var kept []string
	for _, l := range lines {
		if !strings.Contains(l, events.RunBlockerCommented) {
			kept = append(kept, l)
		}
	}
	if len(kept) == len(lines) {
		t.Fatalf("fixture: %s has no blocker_commented line", id)
	}
	if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHumanGatedParkLostJournalLineReplaysOnlyThatRun(t *testing.T) {
	w := twoRunWorld(t, gateBlocker)
	w.tick()
	if len(w.Beads.Comments[gateBlocker]) != 1 {
		t.Fatalf("fixture: comments = %v", w.Beads.Comments[gateBlocker])
	}
	dropBlockerCommentedLine(t, w, "tevel-a1")

	w.tick()

	c := w.Beads.Comments[gateBlocker]
	if len(c) != 2 {
		t.Fatalf("comments = %d, want 2", len(c))
	}
	if !strings.Contains(c[1], "1 parked run(s)") || !strings.Contains(c[1], "- run tevel-a1 ") ||
		strings.Contains(c[1], "tevel-a2") {
		t.Errorf("replay comment names the wrong runs:\n%s", c[1])
	}
	if n := len(commentedEvents(w, "tevel-a1")); n != 1 {
		t.Errorf("a1 blocker_commented = %d, want 1 re-journaled", n)
	}
	if n := len(commentedEvents(w, "tevel-a2")); n != 1 {
		t.Errorf("a2 blocker_commented = %d, want still 1", n)
	}
	w.tick()
	if got := len(w.Beads.Comments[gateBlocker]); got != 2 {
		t.Errorf("replayed again: %d", got)
	}
}

func TestHumanGatedParkReparkEpisodeRecomments(t *testing.T) {
	w := twoRunWorld(t, gateBlocker)
	w.tick()
	old := w.run("tevel-a1").ParkedAt

	w.record("tevel-a1", events.RunUnparked, map[string]any{"label": ""}, events.ActorScheduler)
	w.advanceBoth(1_000_000_000)
	w.tick()

	c := w.Beads.Comments[gateBlocker]
	if len(c) != 2 || !strings.Contains(c[1], "1 parked run(s)") || strings.Contains(c[1], "tevel-a2") {
		t.Fatalf("re-park comments = %v", c)
	}
	got := commentedEvents(w, "tevel-a1")
	if len(got) != 2 || got[1].Data["parked_at"] == old || got[1].Data["parked_at"] != w.run("tevel-a1").ParkedAt {
		t.Errorf("a1 blocker_commented = %#v (old parked_at %s)", got, old)
	}
	if n := len(commentedEvents(w, "tevel-a2")); n != 1 {
		t.Errorf("a2 blocker_commented = %d, want 1", n)
	}
}

func TestHumanGatedParkCommentFailureOnFirstBlockerOnly(t *testing.T) {
	const second = "tevel-z8"
	w := gateWorld(t, gateBlocker, "needs-spec")
	w.Beads.Records[second] = beads.Bead(second, "Blocker 2", beads.WithLabels([]any{"needs-spec"}))
	w.Beads.BlockersByBead["tevel-a1"] = []string{second, gateBlocker}
	// sorted order: tevel-z8 < tevel-z9, so z8 is the first blocker commented
	w.Beads.CommentErrors = map[string]error{second: errBd}

	report := w.tick()

	if len(w.Beads.Comments[second]) != 0 || len(w.Beads.Comments[gateBlocker]) != 1 {
		t.Fatalf("comments: first=%v second=%v", w.Beads.Comments[second], w.Beads.Comments[gateBlocker])
	}
	ev := commentedEvents(w, "tevel-a1")
	if len(ev) != 1 || ev[0].Data["blocker_id"] != gateBlocker {
		t.Errorf("blocker_commented = %#v", ev)
	}
	if !strings.Contains(strings.Join(report.Errors, "\n"), second) {
		t.Errorf("errors = %q", report.Errors)
	}

	w.Beads.CommentErrors = nil
	w.tick()
	if len(w.Beads.Comments[second]) != 1 || len(w.Beads.Comments[gateBlocker]) != 1 {
		t.Errorf("retry: first=%v second=%v", w.Beads.Comments[second], w.Beads.Comments[gateBlocker])
	}
	if n := len(commentedEvents(w, "tevel-a1")); n != 2 {
		t.Errorf("blocker_commented = %d, want 2", n)
	}
}

func TestHumanGatedParkShowFailureDefersOnlyThatRun(t *testing.T) {
	const other = "tevel-z8"
	w := twoRunWorld(t, gateBlocker)
	w.Beads.Records[other] = beads.Bead(other, "Blocker 2", beads.WithLabels([]any{"needs-spec"}))
	w.Beads.BlockersByBead["tevel-b1"] = []string{other} // run tevel-a2
	w.Beads.ShowErrors = map[string]error{gateBlocker: errBdTracker}

	report := w.tick()

	if countEvents(w.journal("tevel-a1"), events.RunParked) != 0 {
		t.Error("tevel-a1 flagged despite an unreadable blocker")
	}
	if countEvents(w.journal("tevel-a2"), events.RunParked) != 1 || len(w.Beads.Comments[other]) != 1 {
		t.Errorf("tevel-a2 not flagged: comments=%v", w.Beads.Comments)
	}
	if !strings.Contains(strings.Join(report.Errors, "\n"), "cannot read blocker "+gateBlocker) {
		t.Errorf("errors = %q", report.Errors)
	}
}

// drainBlocker makes id a plain blocker the live drains contain: a record
// with no labels, admitted through a one-bead drain. In drains mode a blocker
// is drainable (it closes by itself) only inside a live drain; outside every
// drain it gates as outside-focus.
func (w *world) drainBlocker(id string) {
	w.t.Helper()
	if _, ok := w.Beads.Records[id]; !ok {
		w.Beads.Records[id] = beads.Bead(id, "Blocker", beads.WithLabels([]any{}))
	}
	w.drain(id, true)
}
