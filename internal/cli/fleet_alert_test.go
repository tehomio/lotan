package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
)

// fleetAlertFixture is the CLI seam's world for the home-pane alert: a temp
// state dir and store, a fake multiplexer whose own home pane is NOT the
// fleet's, and a fleet registration whose home pane is a second fake pane.
type fleetAlertFixture struct {
	t       *testing.T
	cfg     config.Config
	st      *store.Store
	mux     *multiplexer.Fake
	regPane string
	now     time.Time
	stderr  *bytes.Buffer
}

func newFleetAlertFixture(t *testing.T, enabled bool) *fleetAlertFixture {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Compact.Enabled = enabled
	cfg.Compact.SettlePollSeconds = 0.01
	cfg.Compact.SettleTimeoutSeconds = 1
	f := &fleetAlertFixture{t: t, cfg: cfg, mux: multiplexer.NewFake(), now: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)}
	f.st = store.New(cfg, func() time.Time { f.now = f.now.Add(time.Second); return f.now })

	pane := f.mux.AddPane("g1:t1", "rust home")
	ts := events.FormatTS(f.now)
	if _, err := fleets.Register(cfg.StateDir, fleets.Registration{
		Domain: "rust", TabBase: fleets.DefaultTabBase("rust"), HomePaneID: &pane,
		Source: fleets.SourceServe, RegisteredAt: ts, UpdatedAt: ts,
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	reg, err := fleets.ReadRegistration(cfg.StateDir, "rust")
	if err != nil || reg == nil || reg.HomePaneID == nil {
		t.Fatalf("ReadRegistration = %+v, %v", reg, err)
	}
	f.regPane = *reg.HomePaneID
	if f.regPane == f.mux.HomePane {
		t.Fatalf("fixture: registry pane %q must differ from the multiplexer's own home pane", f.regPane)
	}

	oldOut, oldErr := emitOut, emitErr
	t.Cleanup(func() { emitOut, emitErr = oldOut, oldErr })
	f.stderr = &bytes.Buffer{}
	emitErr = f.stderr
	return f
}

func (f *fleetAlertFixture) record(run, event string, data map[string]any) {
	f.t.Helper()
	if _, err := f.st.Record(run, event, data, events.ActorScheduler); err != nil {
		f.t.Fatalf("record %s/%s: %v", run, event, err)
	}
}

// park seeds an active, flagged, human-gated park for run.
func (f *fleetAlertFixture) park(run, kind string) {
	f.t.Helper()
	f.record(run, events.RunClaimed, map[string]any{"bead": run, "title": run, "domain": "rust"})
	f.record(run, events.RunParked, map[string]any{
		"label": "needs-human", "human_gate": map[string]any{"kind": kind, "action": "a person acts", "blockers": []any{}},
	})
}

// report rebuilds the tick report's human_gated list from the folded journal,
// exactly as the scheduler's report does.
func (f *fleetAlertFixture) report() *scheduler.TickReport {
	f.t.Helper()
	board, err := f.st.LoadBoard()
	if err != nil {
		f.t.Fatalf("LoadBoard: %v", err)
	}
	return &scheduler.TickReport{HumanGated: scheduler.HumanGatedParks(board)}
}

func (f *fleetAlertFixture) compactor() *compact.Compactor {
	f.t.Helper()
	built, err := buildCompactor(f.cfg, f.mux, f.st, f.regPane, "rust", map[string]string{})
	if err != nil {
		f.t.Fatalf("buildCompactor: %v", err)
	}
	return built
}

func (f *fleetAlertFixture) alerts(run string) int {
	f.t.Helper()
	recs, err := journal.Read(f.st.JournalPath(run))
	if err != nil {
		f.t.Fatalf("journal.Read(%s): %v", run, err)
	}
	n := 0
	for _, e := range recs {
		if e.Event == events.RunHumanAlerted {
			n++
		}
	}
	return n
}

// TestFleetHumanAlertTypesOneLineIntoTheRegisteredPaneOncePerEpisode drives
// the production compactor the CLI seam builds: two pending parks type exactly
// one line into the REGISTRY's home pane naming both runs, journal one
// run.human_alerted each, and a report rebuilt from the folded journal then
// carries nothing, so a second call types nothing.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists human-gated parks
func TestFleetHumanAlertTypesOneLineIntoTheRegisteredPaneOncePerEpisode(t *testing.T) {
	f := newFleetAlertFixture(t, true)
	f.park("tevel-a1", "needs-spec")
	f.park("tevel-b2", "strand")
	c := f.compactor()

	report := f.report()
	if len(report.HumanGated) != 2 {
		t.Fatalf("seeded report HumanGated = %+v, want two parks", report.HumanGated)
	}
	got := c.AlertHumanGated(report)
	if got == nil || !got.Sent {
		t.Fatalf("AlertHumanGated = %+v, want sent", got)
	}
	if len(f.mux.Written) != 1 {
		t.Fatalf("Written = %q, want exactly one line", f.mux.Written)
	}
	pane, line := f.mux.Written[0][0], f.mux.Written[0][1]
	if pane != f.regPane {
		t.Fatalf("typed into %q, want the registry's home pane %q (never the multiplexer's own %q)", pane, f.regPane, f.mux.HomePane)
	}
	for _, run := range []string{"tevel-a1", "tevel-b2"} {
		if !strings.Contains(line, run) {
			t.Fatalf("typed line %q does not name %s", line, run)
		}
		if n := f.alerts(run); n != 1 {
			t.Fatalf("%s: %d run.human_alerted records, want 1", run, n)
		}
	}

	again := f.report()
	if len(again.HumanGated) != 0 {
		t.Fatalf("report after the fold HumanGated = %+v, want none pending", again.HumanGated)
	}
	if second := c.AlertHumanGated(again); second != nil {
		t.Fatalf("second AlertHumanGated = %+v, want nil", second)
	}
	if len(f.mux.Written) != 1 {
		t.Fatalf("Written after the second call = %q, want still one line", f.mux.Written)
	}
	for _, run := range []string{"tevel-a1", "tevel-b2"} {
		if n := f.alerts(run); n != 1 {
			t.Fatalf("%s: %d run.human_alerted records after the second call, want 1", run, n)
		}
	}
}

// TestFleetHumanAlertDisabledNeverTouchesThePane pins the enabled-only rule
// through the CLI seam: [compact].enabled=false reads and types nothing and
// journals nothing, even with parks pending.
func TestFleetHumanAlertDisabledNeverTouchesThePane(t *testing.T) {
	f := newFleetAlertFixture(t, false)
	f.park("tevel-a1", "needs-spec")
	f.park("tevel-b2", "exhausted")

	if got := f.compactor().AlertHumanGated(f.report()); got != nil {
		t.Fatalf("disabled AlertHumanGated = %+v, want nil", got)
	}
	if len(f.mux.Dumped) != 0 || len(f.mux.Written) != 0 {
		t.Fatalf("disabled compactor Dumped=%v Written=%q, want neither", f.mux.Dumped, f.mux.Written)
	}
	for _, run := range []string{"tevel-a1", "tevel-b2"} {
		if n := f.alerts(run); n != 0 {
			t.Fatalf("%s: %d run.human_alerted records, want 0", run, n)
		}
	}
}

// TestFleetHumanAlertDescribeGoesOnlyThroughSeamsNotify pins that the alert
// adds no notify path of its own: a successful alert writes nothing to stderr
// by itself, and its Describe line reaches the operator only through the
// conductor's Seams.Notify, which buildSeams binds to notifyAlsoLogged.
func TestFleetHumanAlertDescribeGoesOnlyThroughSeamsNotify(t *testing.T) {
	f := newFleetAlertFixture(t, true)
	f.park("tevel-a1", "needs-spec")

	got := f.compactor().AlertHumanGated(f.report())
	if got == nil || !got.Sent {
		t.Fatalf("AlertHumanGated = %+v, want sent", got)
	}
	if f.stderr.Len() != 0 {
		t.Fatalf("the compactor wrote %q on its own, want nothing outside Seams.Notify", f.stderr.String())
	}
	seams := buildSeams(f.cfg, f.st, options{}, "", false, nil)
	seams.Notify(got.Describe())
	if want := got.Describe() + "\n"; f.stderr.String() != want {
		t.Fatalf("Seams.Notify wrote %q, want %q", f.stderr.String(), want)
	}
}
