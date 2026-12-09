package conductor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/throttle"
)

// throttleWorld is a conductor world whose fleets record the context and
// budget they were ticked with instead of reconciling, over a real throttle
// controller on a temp ledger.
type throttleWorld struct {
	*world
	obs      throttle.Observation
	ledger   *throttle.Ledger
	contexts []scheduler.FleetContext
	budgets  []*int
	seed     *store.Store
	seedAt   time.Time
	freeze   bool // every seeded run gets the same StartedAt
}

func newThrottleWorld(t *testing.T, maxPanes int) *throttleWorld {
	t.Helper()
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	cfg.Zellij.MaxPanes = maxPanes
	tw := &throttleWorld{seedAt: harnessNow.Add(-time.Hour)}
	tw.world = buildWorld(t, cfg, worldFleetSetup(func(stub *fleetStub) {
		stub.canned = func(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
			tw.contexts = append(tw.contexts, *ctx)
			tw.budgets = append(tw.budgets, budget)
			return scheduler.TickReport{Domain: ctx.Domain}, nil
		}
	}))
	// A second store over the same directory seeds the board with a clock this
	// test steps, so every run gets a distinct StartedAt.
	tw.seed = store.New(cfg, func() time.Time {
		if !tw.freeze {
			tw.seedAt = tw.seedAt.Add(time.Minute)
		}
		return tw.seedAt
	})
	tw.ledger = throttle.NewLedger(cfg.UsageJournalPath(), func() time.Time { return harnessNow })
	tw.obs = throttle.Observation{Known: true, Detected: true, Pct: 10, At: harnessNow}
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	return tw
}

// useThrottle binds a real controller over the ledger, with the given bead
// priorities.
func (tw *throttleWorld) useThrottle(prio map[string]int) {
	tw.seams.Throttle = throttle.NewController(tw.ledger, func() throttle.Observation { return tw.obs },
		func() time.Time { return harnessNow }, tw.rec.notify)
	tw.seams.HandoffGraceSeconds = 120
	tw.seams.BeadPriority = func(bead string) (int, bool) { p, ok := prio[bead]; return p, ok }
}

// run seeds one active run: run id "run-<n>", bead "bead-<n>".
func (tw *throttleWorld) run(n int, domain string) {
	tw.t.Helper()
	id := fmt.Sprintf("run-%d", n)
	if _, err := tw.seed.Record(id, events.RunClaimed,
		map[string]any{"bead": fmt.Sprintf("bead-%d", n), "domain": domain}, events.ActorScheduler); err != nil {
		tw.t.Fatal(err)
	}
	if _, err := tw.seed.Record(id, events.RunSpawned,
		map[string]any{"pane_id": fmt.Sprintf("terminal_%d", n)}, events.ActorScheduler); err != nil {
		tw.t.Fatal(err)
	}
}

func (tw *throttleWorld) runs(count int, domain string) {
	for n := 1; n <= count; n++ {
		tw.run(n, domain)
	}
	board, err := tw.seed.LoadBoard()
	if err != nil {
		tw.t.Fatal(err)
	}
	// Fixture honesty: the seeded runs really are active on the board.
	if got := len(board.Active()); got != count {
		tw.t.Fatalf("seeded %d runs, board has %d active", count, got)
	}
}

func (tw *throttleWorld) rotate() {
	tw.t.Helper()
	tw.contexts, tw.budgets = nil, nil
	if _, err := RotateOnce(tw.config, tw.store, tw.seams, false, false); err != nil {
		tw.t.Fatalf("rotate: %v", err)
	}
	if len(tw.contexts) == 0 {
		tw.t.Fatal("no fleet was ticked")
	}
}

func (tw *throttleWorld) ledgerEvents() []string {
	tw.t.Helper()
	recs, err := journal.Read(tw.config.UsageJournalPath())
	if err != nil {
		tw.t.Fatal(err)
	}
	var names []string
	for _, r := range recs {
		names = append(names, r.Event)
	}
	return names
}

func countOf(names []string, want string) int {
	n := 0
	for _, name := range names {
		if name == want {
			n++
		}
	}
	return n
}

func targetRuns(o *scheduler.ThrottleOrders) []string {
	var ids []string
	for _, t := range o.RequestHandoff {
		ids = append(ids, t.RunID)
	}
	sort.Strings(ids)
	return ids
}

func level80() throttle.Observation {
	return throttle.Observation{Known: true, Detected: true, Pct: 82, At: harnessNow}
}

func TestThrottleNilSeamIsInert(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.runs(6, testFleet)
	tw.rotate() // Seams.Throttle is nil
	if tw.contexts[0].Throttle != nil {
		t.Fatalf("throttle off, but the tick got orders: %+v", tw.contexts[0].Throttle)
	}
	if tw.budgets[0] != nil {
		t.Fatalf("one fleet at its full ceiling has no conductor budget, got %d", *tw.budgets[0])
	}
	if len(tw.ledgerEventsOrNone()) != 0 {
		t.Fatal("a nil throttle must not write a ledger")
	}
}

func (tw *throttleWorld) ledgerEventsOrNone() []string {
	if _, err := os.Stat(tw.config.UsageJournalPath()); err != nil {
		return nil
	}
	return tw.ledgerEvents()
}

func TestThrottleBelowThresholdChangesNothing(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(6, testFleet)
	tw.rotate()
	o := tw.contexts[0].Throttle
	if o == nil || o.Level != "none" {
		t.Fatalf("want orders at level none, got %+v", o)
	}
	if tw.budgets[0] != nil || len(o.RequestHandoff) != 0 {
		t.Fatalf("unthrottled rotation must neither budget nor retire: budget=%v targets=%v", tw.budgets[0], o.RequestHandoff)
	}
}

func TestThrottleLevel80RetiresTheLowestPriorityRuns(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	// P4, P4, P2, P1, P0, P0 for runs 1..6, started in that order.
	tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 4, "bead-3": 2, "bead-4": 1, "bead-5": 0, "bead-6": 0})
	tw.runs(6, testFleet)
	tw.obs = level80()

	tw.rotate()
	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("cap 3 under 6 live runs must budget 0, got %v", tw.budgets[0])
	}
	o := tw.contexts[0].Throttle
	if o.Level != "80%" {
		t.Fatalf("level = %q", o.Level)
	}
	if got := targetRuns(o); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("targets = %v, want the two P4 runs", got)
	}
	if o.GraceSeconds != 120 {
		t.Fatalf("GraceSeconds = %v, want the seam's 120", o.GraceSeconds)
	}

	// Second rotation: those two are now pending (requested, still live).
	for _, n := range []int{1, 2} {
		if err := tw.ledger.Requested(throttle.HandoffRequest{RunID: fmt.Sprintf("run-%d", n),
			BeadID: fmt.Sprintf("bead-%d", n), Domain: testFleet, At: harnessNow, Pct: 82, Level: "80%"}); err != nil {
			t.Fatal(err)
		}
	}
	before := tw.ledgerEvents()
	tw.rotate()
	o = tw.contexts[0].Throttle
	if len(o.RequestHandoff) != 0 {
		t.Fatalf("already-pending runs must not be asked again, got %v", o.RequestHandoff)
	}
	if len(o.Pending) != 2 {
		t.Fatalf("pending = %v, want 2", o.Pending)
	}
	if got := tw.ledgerEvents(); countOf(got, throttle.EvHardened) != countOf(before, throttle.EvHardened) {
		t.Fatalf("hardened must not be journaled while handoffs are pending: %v", got)
	}
}

func TestThrottleTieBreakIsMostRecentlyStartedFirst(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	prio := map[string]int{}
	for n := 1; n <= 6; n++ {
		prio[fmt.Sprintf("bead-%d", n)] = 2 // all equal
	}
	tw.useThrottle(prio)
	tw.runs(6, testFleet)
	tw.obs = level80()
	tw.rotate()
	if got := targetRuns(tw.contexts[0].Throttle); !reflect.DeepEqual(got, []string{"run-5", "run-6"}) {
		t.Fatalf("targets = %v, want the two most recently started", got)
	}
}

func TestThrottleHaltedClosesAdmissionAndRetiresEveryRun(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(6, testFleet)
	tw.obs = throttle.Observation{Known: true, Detected: true, Pct: 97, ResetAt: harnessNow.Add(2 * time.Hour), At: harnessNow}
	tw.rotate()
	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("halted must budget 0, got %v", tw.budgets[0])
	}
	o := tw.contexts[0].Throttle
	if !o.Halted || len(o.RequestHandoff) != 6 {
		t.Fatalf("halted=%v targets=%d, want every run asked", o.Halted, len(o.RequestHandoff))
	}
}

func TestThrottleOrdersCarryResumeFirst(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(2, testFleet)
	if err := tw.ledger.Forced("run-9", "bead-9", harnessNow, true, "grace elapsed"); err != nil {
		t.Fatal(err)
	}
	tw.rotate()
	if got := tw.contexts[0].Throttle.ResumeFirst; !reflect.DeepEqual(got, []string{"bead-9"}) {
		t.Fatalf("ResumeFirst = %v, want [bead-9]", got)
	}
}

func TestThrottleUnknownPriorityIsNotRetiredBeforeHigherOnes(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	// run-3 unknown (=2) must outrank the P1/P0 runs: it is retired with the P3 run-4.
	tw.useThrottle(map[string]int{"bead-1": 1, "bead-2": 1, "bead-4": 3, "bead-5": 0, "bead-6": 0})
	tw.runs(6, testFleet)
	tw.obs = level80()
	tw.rotate()
	if got := targetRuns(tw.contexts[0].Throttle); !reflect.DeepEqual(got, []string{"run-3", "run-4"}) {
		t.Fatalf("targets = %v, want run-3 (unknown = 2) and the P3 run-4", got)
	}
}

func TestThrottleEqualPriorityAndStartIsBrokenByRunID(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.freeze = true
	tw.useThrottle(nil) // all unknown -> equal priority
	tw.runs(6, testFleet)
	board, err := tw.seed.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	// Fixture honesty: the StartedAt really is identical for every run.
	for _, r := range board.Active() {
		if r.StartedAt == "" || r.StartedAt != board.Active()[0].StartedAt {
			t.Fatalf("StartedAt not identical/non-empty: %q", r.StartedAt)
		}
	}
	tw.obs = level80()
	tw.rotate()
	if got := targetRuns(tw.contexts[0].Throttle); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("targets = %v, want the lowest run ids", got)
	}
}

func TestSortRetireCandidatesEmptyStartedAtSortsLast(t *testing.T) {
	c := []retireCandidate{
		{"a", "ba", "", 2},
		{"b", "bb", "2026-01-01T00:00:01Z", 2},
		{"c", "bc", "2026-01-01T00:00:02Z", 2},
		{"d", "bd", "", 2},
	}
	sortRetireCandidates(c)
	var got []string
	for _, x := range c {
		got = append(got, x.runID)
	}
	if !reflect.DeepEqual(got, []string{"c", "b", "a", "d"}) {
		t.Fatalf("order = %v, want [c b a d]", got)
	}
	c = []retireCandidate{{"a", "", "", 2}, {"b", "", "2026-01-01T00:00:01Z", 2}}
	sortRetireCandidates(c)
	if c[0].runID != "b" {
		t.Fatalf("a dated run must precede an undated one: %v", c)
	}
}
