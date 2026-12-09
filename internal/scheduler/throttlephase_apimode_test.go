// Pins, at the scheduler layer, that the wiring API billing mode produces — no
// throttle orders on the FleetContext and no handoff ledger on the Scheduler,
// which is what applyUsageWiring leaves in API mode — leaves recorded usage
// state alone: no pane is closed, no run is retired, nothing is written to the
// run journal or the usage ledger. A positive control over the same world with
// orders and a ledger shows those negatives are not vacuous. Helpers carry the
// apiMode prefix (shared package scheduler).
package scheduler

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/throttle"
)

// apiModeGrace is the grace the pending handoff's orders carry, and
// apiModeElapsed how far the world clock moves past the ask: ten times the
// grace, yet short of the 3600s spawn budget after which an unrelated phase
// (stall/respawn) would end the pane for its own reasons.
const (
	apiModeGrace   = 120
	apiModeElapsed = 20 * time.Minute
)

// apiModeHandoffKinds is every action kind the handoff phase reports.
var apiModeHandoffKinds = []string{
	HandoffRequestedKind, HandoffForcedKind, HandoffDroppedKind, HandoffSkippedKind,
}

// apiModeWorld is a headless world with one live run whose usage ledger on disk
// already holds a pending handoff for it, asked apiModeElapsed ago (ten times
// the grace). No handoff ledger is wired on the Scheduler. It returns the world,
// the live run's pane and the orders naming the pending handoff.
func apiModeWorld(t *testing.T) (*world, string, ThrottleOrders) {
	t.Helper()
	w := newWorld(t, worldHeadless())
	pane := headlessSpawn(t, w, headlessBead)
	asked := w.clock.now
	ledger := throttle.NewLedger(w.S.Config.UsageJournalPath(), func() time.Time { return asked })
	if err := ledger.Requested(throttle.HandoffRequest{RunID: headlessBead, BeadID: headlessBead,
		Domain: headlessDomain, At: asked, Pct: 91, Level: "90%"}); err != nil {
		t.Fatal(err)
	}
	w.advance(apiModeElapsed)
	orders := ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: apiModeGrace,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead,
			Domain: headlessDomain, RequestedAt: asked}}}
	return w, pane, orders
}

func apiModeReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// apiModeAssertRunUntouched fails when the tick retired, briefed or latched the
// run, closed its pane, or journaled any handoff lifecycle event against it.
func apiModeAssertRunUntouched(t *testing.T, w *world, pane string, r TickReport) {
	t.Helper()
	if _, ok := w.Zellij.Pane(pane); !ok || len(w.Zellij.Closed) != 0 {
		t.Errorf("pane %s closed (present=%v, closed=%v)", pane, ok, w.Zellij.Closed)
	}
	if len(w.Zellij.Written) != 0 || len(w.terminated()) != 0 {
		t.Errorf("typed into or signalled a pane: written=%v terminated=%v", w.Zellij.Written, w.terminated())
	}
	if !w.run(headlessBead).Active() || len(w.Beads.Released) != 0 {
		t.Errorf("run retired: active=%v released=%v", w.run(headlessBead).Active(), w.Beads.Released)
	}
	for _, rec := range w.journal(headlessBead) {
		switch {
		case rec.Event == events.RunReleased, rec.Event == events.RunArchived,
			rec.Event == events.RunBriefed, rec.Event == events.RunHandoffStuck,
			rec.Event == events.RunHandoffUnstuck, strings.HasPrefix(rec.Event, "handoff."):
			t.Errorf("run journal holds %s: %+v", rec.Event, rec.Data)
		}
	}
	for _, kind := range apiModeHandoffKinds {
		if n := countKind(r, kind); n != 0 {
			t.Errorf("%d %s action(s) reported: %v", n, kind, r.Actions)
		}
	}
	if len(r.StuckHandoffs) != 0 {
		t.Errorf("handoff-stuck reported: %v", r.StuckHandoffs)
	}
	if len(r.Errors) != 0 {
		t.Errorf("errors reported: %v", r.Errors)
	}
}

func TestApiModeNoThrottleNoLedgerLeavesALiveRunAlone(t *testing.T) {
	w, pane, _ := apiModeWorld(t)
	if w.S.Handoffs != nil {
		t.Fatal("fixture: Handoffs must be nil, as applyUsageWiring leaves it in API mode")
	}
	ctx := headlessContext()
	if ctx.Throttle != nil {
		t.Fatal("fixture: Throttle must be nil, as applyUsageWiring leaves it in API mode")
	}

	r := w.tickAs(ctx, nil)

	apiModeAssertRunUntouched(t, w, pane, r)
}

func TestApiModePendingHandoffInLedgerIsByteIdentical(t *testing.T) {
	w, pane, _ := apiModeWorld(t)
	path := w.S.Config.UsageJournalPath()
	before := apiModeReadFile(t, path)
	if !bytes.Contains(before, []byte(throttle.EvHandoffRequested)) || !bytes.Contains(before, []byte(headlessBead)) {
		t.Fatalf("fixture: ledger holds no pending handoff for %s: %q", headlessBead, before)
	}
	st, err := throttle.NewLedger(path, nil).Load()
	if err != nil || len(st.Pending) != 1 || st.Pending[0].RunID != headlessBead {
		t.Fatalf("fixture: ledger pending = %+v (err %v)", st.Pending, err)
	}
	dirBefore, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	r := w.tickAs(headlessContext(), nil)

	if after := apiModeReadFile(t, path); !bytes.Equal(after, before) {
		t.Errorf("usage ledger changed:\nbefore %q\nafter  %q", before, after)
	}
	dirAfter, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(dirAfter) != len(dirBefore) {
		t.Errorf("usage dir entries changed: %v -> %v (err %v)", dirBefore, dirAfter, err)
	}
	apiModeAssertRunUntouched(t, w, pane, r)
}

// With no throttle orders there is no resume-first set, so candidates keep the
// order selection gave them; the same tick with orders naming the later one
// admits it first.
func TestApiModeDoesNotReorderCandidatesThroughResumeFirst(t *testing.T) {
	spawned := func(ctx *FleetContext) []string {
		w := newWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 1 }))
		w.ready([]beads.Record{infraBead("tevel-a1"), infraBead("tevel-a2")}...)
		r := w.tickAs(ctx, nil)
		var out []string
		for _, a := range r.Actions {
			if a.Kind == SpawnedKind {
				out = append(out, a.RunID)
			}
		}
		return out
	}
	natural := spawned(headlessContext())
	if len(natural) != 1 {
		t.Fatalf("fixture: want exactly one spawn, got %v", natural)
	}
	later := "tevel-a2"
	if natural[0] == later {
		later = "tevel-a1"
	}
	// Control: a resume-first set naming the other bead does reorder, so the
	// nil-orders result above is not an accident of the fixture.
	orders := throttleCtx(ThrottleOrders{ResumeFirst: []string{later}})
	if got := spawned(orders); !reflect.DeepEqual(got, []string{later}) {
		t.Fatalf("control: resume-first spawned %v, want [%s]", got, later)
	}
	if again := spawned(headlessContext()); !reflect.DeepEqual(again, natural) {
		t.Errorf("candidates reordered without orders: %v vs %v", again, natural)
	}
}

func TestApiModePositiveControlOrdersAndLedgerForceTheHandoff(t *testing.T) {
	w, pane, orders := apiModeWorld(t)
	led := &fakeHandoffs{}
	w.S.Handoffs = led

	r := w.tickAs(throttleCtx(orders), nil)

	if _, ok := w.Zellij.Pane(pane); ok {
		t.Error("control: pane still present, the handoff was not forced")
	}
	if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|true"}) {
		t.Errorf("control: Forced = %v", led.forced)
	}
	if countKind(r, HandoffForcedKind) != 1 || !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) {
		t.Errorf("control: actions = %v released = %v", r.Actions, w.Beads.Released)
	}
	arch := archivedJournal(t, w, headlessBead)
	if !hasEvent(arch, events.RunReleased) || !hasEvent(arch, events.RunArchived) {
		t.Errorf("control: archived journal lacks released/archived")
	}
}
