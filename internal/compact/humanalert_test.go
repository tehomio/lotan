package compact

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
)

const (
	parkedA = "2026-01-01T00:00:00Z"
	parkedB = "2026-01-02T00:00:00Z"
	pinned  = "shachar: 2 parked run(s) need a person - tevel-a1 (bead tevel-a1): needs Research; " +
		"tevel-b2 (bead tevel-b2): worker died repeatedly - see shachar status"
)

func twoParks() *scheduler.TickReport {
	return &scheduler.TickReport{HumanGated: []scheduler.HumanGatedPark{
		{RunID: "tevel-a1", BeadID: "tevel-a1", Kind: "needs-spec",
			Action: "run Research `bd x` $(rm -rf ~)", Blockers: []string{"tevel-z9"}, ParkedAt: parkedA},
		{RunID: "tevel-b2", BeadID: "tevel-b2", Kind: "strand", Action: "retry\nnow", ParkedAt: parkedB},
	}}
}

func alertEvents(t *testing.T, s *store.Store, runID string) []events.Event {
	t.Helper()
	recs, err := journal.Read(s.JournalPath(runID))
	if err != nil {
		t.Fatalf("journal.Read(%s): %v", runID, err)
	}
	var out []events.Event
	for _, e := range recs {
		if e.Event == events.RunHumanAlerted {
			out = append(out, e)
		}
	}
	return out
}

func alertFixture(t *testing.T, mutate func(*config.Compact), opts Options) (*Compactor, *multiplexer.Fake, *store.Store) {
	t.Helper()
	base, s := newFixture(t)
	f := multiplexer.NewFake()
	opts.HomePaneID = f.HomePane
	return mustNewCompactor(t, compactConfig(base, mutate), f, s, opts), f, s
}

func assertQuiet(t *testing.T, f *multiplexer.Fake) {
	t.Helper()
	if len(f.Dumped) != 0 || len(f.Written) != 0 {
		t.Fatalf("Dumped=%v Written=%v, want neither", f.Dumped, f.Written)
	}
}

func TestAlertHumanGatedDisabledIsANoOp(t *testing.T) {
	c, f, _ := alertFixture(t, func(c *config.Compact) { c.Enabled = false }, Options{})
	if got := c.AlertHumanGated(twoParks()); got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
	assertQuiet(t, f)
}

func TestAlertHumanGatedWithoutAHomePaneIsANoOp(t *testing.T) {
	base, s := newFixture(t)
	f := multiplexer.NewFake()
	c, err := New(compactConfig(base, nil), f, s, Options{Env: map[string]string{}, Sleep: func(float64) {}})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.AlertHumanGated(twoParks()); got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
	assertQuiet(t, f)
}

func TestAlertHumanGatedNilOrEmptyReportIsANoOp(t *testing.T) {
	c, f, _ := alertFixture(t, nil, Options{})
	if got := c.AlertHumanGated(nil); got != nil {
		t.Fatalf("nil report: got %+v", got)
	}
	if got := c.AlertHumanGated(&scheduler.TickReport{}); got != nil {
		t.Fatalf("empty report: got %+v", got)
	}
	assertQuiet(t, f)
}

func TestAlertHumanGatedDefersWhileThePaneMoves(t *testing.T) {
	c, f, s := alertFixture(t, nil, Options{})
	f.Screens[f.HomePane] = []string{"a", "b"}
	got := c.AlertHumanGated(twoParks())
	if got == nil || got.Sent {
		t.Fatalf("got %+v, want non-nil, not sent", got)
	}
	if !strings.Contains(strings.Join(got.Errors, "; "), "deferring the alert to a later tick") {
		t.Fatalf("Errors = %v", got.Errors)
	}
	if len(f.Written) != 0 {
		t.Fatalf("Written = %v", f.Written)
	}
	for _, id := range []string{"tevel-a1", "tevel-b2"} {
		if n := len(alertEvents(t, s, id)); n != 0 {
			t.Fatalf("%s has %d alerts", id, n)
		}
	}
}

func TestAlertHumanGatedTypesOneBatchedLineAndJournalsEachPark(t *testing.T) {
	c, f, s := alertFixture(t, nil, Options{})
	got := c.AlertHumanGated(twoParks())
	if got == nil || !got.Sent {
		t.Fatalf("got %+v, want sent", got)
	}
	if !slices.Equal(got.Runs, []string{"tevel-a1", "tevel-b2"}) {
		t.Fatalf("Runs = %v", got.Runs)
	}
	if len(f.Written) != 1 || f.Written[0][0] != f.HomePane || f.Written[0][1] != pinned {
		t.Fatalf("Written = %q, want one %q", f.Written, pinned)
	}
	for _, bad := range []string{"Research `", "$(", "\n", "tevel-z9"} {
		if strings.Contains(f.Written[0][1], bad) {
			t.Fatalf("typed line contains %q", bad)
		}
	}
	for id, parked := range map[string]string{"tevel-a1": parkedA, "tevel-b2": parkedB} {
		evs := alertEvents(t, s, id)
		if len(evs) != 1 {
			t.Fatalf("%s: %d alerts", id, len(evs))
		}
		e := evs[0]
		if e.Data["run_id"] != id || e.Data["parked_at"] != parked || e.Data["channel"] != "home_pane" ||
			e.Actor != events.ActorScheduler {
			t.Fatalf("%s: event = %+v", id, e)
		}
	}
}

func TestAlertHumanGatedProceedsOnAnUnreadablePane(t *testing.T) {
	c, f, _ := alertFixture(t, nil, Options{})
	f.DumpErrors[f.HomePane] = struct{}{}
	got := c.AlertHumanGated(twoParks())
	if got == nil || !got.Sent || len(f.Written) != 1 {
		t.Fatalf("got %+v, Written %v", got, f.Written)
	}
	if !strings.Contains(strings.Join(got.Errors, "; "), "could not read g1:p1 before the human alert") {
		t.Fatalf("Errors = %v", got.Errors)
	}
}

func TestAlertHumanGatedProceedsWhenSettlingIsDisabled(t *testing.T) {
	c, f, _ := alertFixture(t, func(c *config.Compact) { c.SettlePollSeconds = 0 }, Options{})
	got := c.AlertHumanGated(twoParks())
	if got == nil || !got.Sent || len(f.Written) != 1 || len(f.Dumped) != 0 {
		t.Fatalf("got %+v, Written %v, Dumped %v", got, f.Written, f.Dumped)
	}
}

func TestAlertHumanGatedWriteFailureJournalsNothingAndRetries(t *testing.T) {
	c, f, s := alertFixture(t, nil, Options{})
	f.WriteErrors[f.HomePane] = errors.New("boom")
	got := c.AlertHumanGated(twoParks())
	if got == nil || got.Sent {
		t.Fatalf("got %+v, want not sent", got)
	}
	if !strings.Contains(strings.Join(got.Errors, "; "), "could not type the human alert into g1:p1") {
		t.Fatalf("Errors = %v", got.Errors)
	}
	for _, id := range []string{"tevel-a1", "tevel-b2"} {
		if n := len(alertEvents(t, s, id)); n != 0 {
			t.Fatalf("%s has %d alerts after a failed write", id, n)
		}
	}
	delete(f.WriteErrors, f.HomePane)
	got = c.AlertHumanGated(twoParks())
	if got == nil || !got.Sent || len(f.Written) != 1 {
		t.Fatalf("retry: got %+v, Written %v", got, f.Written)
	}
	for id, parked := range map[string]string{"tevel-a1": parkedA, "tevel-b2": parkedB} {
		evs := alertEvents(t, s, id)
		if len(evs) != 1 || evs[0].Data["parked_at"] != parked {
			t.Fatalf("%s: events = %+v", id, evs)
		}
	}
}

func TestAlertHumanGatedJournalFailureNotifiesAndContinues(t *testing.T) {
	var notes []string
	base, s := newFixture(t)
	f := multiplexer.NewFake()
	cfg := compactConfig(base, nil)
	c := mustNewCompactor(t, cfg, f, s, Options{HomePaneID: f.HomePane, Notify: func(m string) { notes = append(notes, m) }})
	if err := os.MkdirAll(cfg.RunsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.RunDir("tevel-a1"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := c.AlertHumanGated(twoParks())
	if got == nil || !got.Sent || !slices.Equal(got.Runs, []string{"tevel-a1", "tevel-b2"}) {
		t.Fatalf("got %+v", got)
	}
	if len(f.Written) != 1 {
		t.Fatalf("Written = %v", f.Written)
	}
	const prefix = `alerted "g1:p1" but could not journal "run.human_alerted" for "tevel-a1": "`
	if len(notes) != 1 || !strings.HasPrefix(notes[0], prefix) || !strings.HasSuffix(notes[0], `: not a directory"`) {
		t.Fatalf("notes = %q, want one with quoted journal error", notes)
	}
	for _, e := range got.Errors {
		if strings.Contains(e, "journal") {
			t.Fatalf("journal failure leaked into Errors: %v", got.Errors)
		}
	}
	evs := alertEvents(t, s, "tevel-b2")
	if len(evs) != 1 || evs[0].Data["parked_at"] != parkedB {
		t.Fatalf("tevel-b2 events = %+v", evs)
	}
}

func TestAlertHumanGatedLeavesTheResetPathUntouched(t *testing.T) {
	c, f, _ := alertFixture(t, nil, Options{})
	// A reset first, so the cooldown clock, nonce and prompts reading are
	// loaded and set, and a closed bead is pending in the accumulator.
	if out := c.AfterTick(tickReport("tevel-c3")); out == nil || !out.Sent {
		t.Fatalf("first AfterTick = %+v, want sent", out)
	}
	c.closed = append(c.closed, "tevel-pending")
	type snap struct {
		loaded, hasLastAt        bool
		lastAt                   time.Time
		nonce, promptsSupervisor string
		closed                   []string
	}
	take := func() snap {
		return snap{c.loaded, c.hasLastAt, c.lastAt, c.nonce, c.promptsSupervisor, slices.Clone(c.closed)}
	}
	before := take()
	if !before.loaded || !before.hasLastAt || before.nonce == "" {
		t.Fatalf("precondition: reset state not populated: %+v", before)
	}
	if got := c.AlertHumanGated(twoParks()); got == nil || !got.Sent {
		t.Fatalf("alert: %+v", got)
	}
	if after := take(); !reflect.DeepEqual(before, after) {
		t.Fatalf("AlertHumanGated changed reset state:\nbefore %+v\nafter  %+v", before, after)
	}
	// Still inside the cooldown exactly as without the alert: no reset.
	written := len(f.Written)
	if out := c.AfterTick(tickReport("tevel-d4")); out != nil && out.Sent {
		t.Fatalf("AfterTick after alert = %+v, want still in cooldown", out)
	}
	if len(f.Written) != written {
		t.Fatalf("cooldown tick wrote %d lines, want 0", len(f.Written)-written)
	}
}

func TestComposeHumanAlert(t *testing.T) {
	if got := ComposeHumanAlert(nil); got != "" {
		t.Fatalf("empty = %q", got)
	}
	const evil = "x $(rm) y"
	one := func(p scheduler.HumanGatedPark) string {
		return ComposeHumanAlert([]scheduler.HumanGatedPark{p})
	}
	if got := one(scheduler.HumanGatedPark{RunID: evil, BeadID: "b1", Kind: "strand"}); !strings.Contains(got, "- see shachar status (bead b1): worker died repeatedly") {
		t.Fatalf("evil RunID: %q", got)
	}
	if got := one(scheduler.HumanGatedPark{RunID: "r1", BeadID: evil, Kind: "strand"}); !strings.Contains(got, "r1 (bead see shachar status): ") {
		t.Fatalf("evil BeadID: %q", got)
	}
	if got := one(scheduler.HumanGatedPark{RunID: "", BeadID: "b", Kind: "strand"}); !strings.Contains(got, "need a person - see shachar status (bead b)") {
		t.Fatalf("empty RunID: %q", got)
	}
	phrases := map[string]string{
		scheduler.GateKindNeedsSpec:     "needs Research",
		scheduler.GateKindExcludedLabel: "blocker is parked by a label",
		scheduler.GateKindOutsideFocus:  "blocker is outside the focus",
		scheduler.GateKindExhausted:     "exhausted",
		scheduler.GateKindUnnamedBlock:  "blocked, no blocker named",
		scheduler.GateKindStrand:        "worker died repeatedly",
		"":                              "needs a person",
		"bogus":                         "needs a person",
	}
	for kind, phrase := range phrases {
		p := scheduler.HumanGatedPark{RunID: "r1", BeadID: "b1", Kind: kind, Action: "ACTIONPROSE\nx", Blockers: []string{"blk-9"}}
		got := ComposeHumanAlert([]scheduler.HumanGatedPark{p, p})
		want := "shachar: 2 parked run(s) need a person - r1 (bead b1): " + phrase + "; r1 (bead b1): " + phrase + " - see shachar status"
		if got != want {
			t.Fatalf("kind %q: %q, want %q", kind, got, want)
		}
		if strings.Contains(got, "\n") || strings.Contains(got, "ACTIONPROSE") || strings.Contains(got, "blk-9") {
			t.Fatalf("kind %q leaked: %q", kind, got)
		}
	}
	if got := ComposeHumanAlert(twoParks().HumanGated); got != pinned {
		t.Fatalf("pinned = %q", got)
	}
}

func TestAlertOutcomeDescribe(t *testing.T) {
	if got, want := (AlertOutcome{Errors: []string{"e1", "e2"}}).Describe(), `home pane NOT alerted: "e1; e2"`; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	got := AlertOutcome{Sent: true, Runs: []string{"tevel-a1", "tevel-b2"}}.Describe()
	if want := `home pane alerted — 2 parked run(s) need a person: "tevel-a1, tevel-b2"`; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
