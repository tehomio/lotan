// Tests for phase 0.5 (usage handoffs) and resume-first admission, over the
// headless world fixture (a context names the fleet, so the conductor-shaped
// path the throttle really takes is the one exercised).
package scheduler

import (
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/throttle"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestThrottleResumeFirstAdmitsOwedBeadAheadOfFresh(t *testing.T) {
	spawnWith := func(resume []string) (*world, *fakeHandoffs, TickReport) {
		w := newWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 1 }))
		led := &fakeHandoffs{}
		w.S.Handoffs = led
		w.ready([]beads.Record{infraBead("tevel-a"), infraBead("tevel-b")}...)
		r := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: resume}), nil)
		return w, led, r
	}
	spawned := func(r TickReport) []string {
		var out []string
		for _, a := range r.Actions {
			if a.Kind == SpawnedKind {
				out = append(out, a.RunID)
			}
		}
		return out
	}

	_, ledC, rc := spawnWith(nil)
	if got := spawned(rc); !reflect.DeepEqual(got, []string{"tevel-a"}) || len(ledC.resumed) != 0 {
		t.Fatalf("control (no ResumeFirst): spawned %v resumed %v, want a first and no Resumed", got, ledC.resumed)
	}
	_, led, r := spawnWith([]string{"tevel-b"})
	if got := spawned(r); !reflect.DeepEqual(got, []string{"tevel-b"}) {
		t.Fatalf("spawned %v, want [tevel-b]", got)
	}
	// bead|run: the run is the one the spawned action names (a run is named
	// after its bead, so the two coincide; the run half is read off the report).
	if !reflect.DeepEqual(led.resumed, []string{"tevel-b|" + spawned(r)[0]}) {
		t.Errorf("Resumed = %v, want bead|spawned run", led.resumed)
	}
	var detail string
	for _, a := range r.Actions {
		if a.Kind == SpawnedKind {
			detail = a.Detail
		}
	}
	if !strings.HasSuffix(detail, "(resumed after a usage-throttle handoff)") {
		t.Errorf("detail = %q", detail)
	}
}

// With room for both, only the resume-owed bead is marked resumed; the fresh
// one spawned alongside it must carry no suffix and no Resumed call.
func TestThrottleResumeMarksOnlyOwedBeads(t *testing.T) {
	w := newWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 2 }))
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	w.ready([]beads.Record{infraBead("tevel-a"), infraBead("tevel-b")}...)
	r := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: []string{"tevel-b"}}), nil)
	details := map[string]string{}
	for _, a := range r.Actions {
		if a.Kind == SpawnedKind {
			details[a.RunID] = a.Detail
		}
	}
	if len(details) != 2 {
		t.Fatalf("fixture: want both beads spawned, got %v", details)
	}
	if !reflect.DeepEqual(led.resumed, []string{"tevel-b|tevel-b"}) {
		t.Errorf("Resumed = %v, want only b", led.resumed)
	}
	if !strings.HasSuffix(details["tevel-b"], "(resumed after a usage-throttle handoff)") ||
		strings.Contains(details["tevel-a"], "resumed after") {
		t.Errorf("details = %v", details)
	}
}

func TestResumeFirstIsAStablePartition(t *testing.T) {
	c := func(ids ...string) []selection.Candidate {
		var out []selection.Candidate
		for _, id := range ids {
			out = append(out, selection.Candidate{BeadID: id})
		}
		return out
	}
	ids := func(cs []selection.Candidate) []string {
		var out []string
		for _, x := range cs {
			out = append(out, x.BeadID)
		}
		return out
	}
	got := ids(resumeFirst(c("a", "b", "c", "d"), []string{"d", "b", "zz"}))
	if !reflect.DeepEqual(got, []string{"d", "b", "a", "c"}) {
		t.Errorf("got %v", got)
	}
	if got := ids(resumeFirst(c("a", "b"), nil)); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("nil beads reordered: %v", got)
	}
}

func TestThrottleHaltedRetiresEveryPaneAndZeroBudgetSpawnsNothing(t *testing.T) {
	w := newWorld(t, worldHeadless())
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	w.ready([]beads.Record{infraBead("tevel-a"), infraBead("tevel-b")}...)
	w.tickAs(headlessContext(), nil)
	w.Beads.ReadyBeads = nil
	var targets []HandoffTarget
	for _, id := range []string{"tevel-a", "tevel-b"} {
		run := w.run(id)
		if run.PaneID == nil {
			t.Fatalf("fixture: %s has no pane", id)
		}
		targets = append(targets, HandoffTarget{RunID: id, BeadID: id})
	}
	t0 := w.clock.now
	zero := 0
	w.Zellij.Written = nil
	w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30, RequestHandoff: targets}), &zero)
	if len(w.Zellij.Written) != 2 || len(led.requested) != 2 {
		t.Fatalf("asked %d panes, ledger %d, want 2/2", len(w.Zellij.Written), len(led.requested))
	}
	w.ready([]beads.Record{infraBead("tevel-c")}...)
	spawnsBefore := len(w.Zellij.Spawns)
	w.advance(31 * time.Second)
	pending := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30, Pending: []throttle.PendingHandoff{
		{RunID: "tevel-a", BeadID: "tevel-a", RequestedAt: t0},
		{RunID: "tevel-b", BeadID: "tevel-b", RequestedAt: t0}}})
	// These panes have no wrapper on record, so the force falls back to
	// ClosePane, which proves nothing: the handoffs stay pending until the
	// next tick's snapshot shows the panes gone.
	w.tickAs(pending, &zero)
	if len(led.forced) != 0 {
		t.Fatalf("forced on an unconfirmed close: %v", led.forced)
	}
	w.advance(time.Second)
	w.tickAs(pending, &zero)
	if len(led.forced) != 2 {
		t.Fatalf("forced = %v", led.forced)
	}
	for _, id := range []string{"tevel-a", "tevel-b"} {
		if !hasEvent(archivedJournal(t, w, id), events.RunArchived) {
			t.Errorf("%s not archived", id)
		}
	}
	if len(w.Zellij.Spawns) != spawnsBefore || len(w.Beads.Claimed) != 2 {
		t.Errorf("a spawn happened under a zero budget: claimed=%v", w.Beads.Claimed)
	}
	// Control: the same world with the budget lifted DOES spawn tevel-c, so the
	// zero budget — not a dead fixture — is what held it back above.
	w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30}), nil)
	if len(w.Zellij.Spawns) == spawnsBefore {
		t.Errorf("control: tevel-c did not spawn with a nil budget; the zero-budget assertion is vacuous")
	}
}

// A resume-first bead nothing will ever resume is journaled away: one that
// closed, or one in_progress that no active run on the board holds (claimed
// by a person or another machine). A bead this fleet is running, one still
// waiting on a dependency, a blocked one, and one whose status cannot be told
// apart from "owed" stay owed.
func TestThrottleResumeFirstPrunesClosedAndClaimedElsewhere(t *testing.T) {
	w := newWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4 }))
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	// Fixture: tevel-own is running under this fleet.
	w.ready([]beads.Record{infraBead("tevel-own")}...)
	w.tickAs(throttleCtx(ThrottleOrders{Level: "none"}), nil)
	if run := w.run("tevel-own"); !run.Active() {
		t.Fatalf("fixture: tevel-own not running: %+v", run)
	}
	w.ready([]beads.Record{infraBead("tevel-ready")}...)
	w.Beads.Statuses["tevel-closed"] = beads.StatusClosed
	w.Beads.Statuses["tevel-elsewhere"] = beads.StatusInProgress
	w.Beads.Statuses["tevel-own"] = beads.StatusInProgress
	w.Beads.Statuses["tevel-blocked"] = beads.StatusBlocked
	// tevel-waiting has no status: the fake reports it open (not ready).
	resume := []string{"tevel-closed", "tevel-elsewhere", "tevel-own", "tevel-blocked", "tevel-waiting", "tevel-ready"}

	r := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: resume}), nil)

	want := []string{"tevel-closed|" + resumeDroppedClosed, "tevel-elsewhere|" + resumeDroppedClaimed}
	if !reflect.DeepEqual(led.resumeDrop, want) {
		t.Errorf("ResumeDropped = %v, want %v", led.resumeDrop, want)
	}
	if got := countKind(r, HandoffDroppedKind); got != 2 {
		t.Errorf("%s actions = %d, want 2: %v", HandoffDroppedKind, got, r.Actions)
	}
	// The owed ready bead still resumes, so pruning did not eat the list.
	if !reflect.DeepEqual(led.resumed, []string{"tevel-ready|tevel-ready"}) {
		t.Errorf("Resumed = %v, want only tevel-ready", led.resumed)
	}
}

// With the throttle off there is no ledger to journal to, and nothing is
// read: a nil Handoffs prunes nothing.
func TestThrottleResumeFirstPruneIsOffWithoutALedger(t *testing.T) {
	w := newWorld(t, worldHeadless())
	w.Beads.Statuses["tevel-closed"] = beads.StatusClosed
	r := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: []string{"tevel-closed"}}), nil)
	if got := countKind(r, HandoffDroppedKind); got != 0 {
		t.Errorf("%s actions = %d with the throttle off", HandoffDroppedKind, got)
	}
}
