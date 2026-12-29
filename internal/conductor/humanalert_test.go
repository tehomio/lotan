// The conductor's half of the human-gate alert (tevel-5eheos.6,
// hpa-conductor-wiring): after a fleet's tick, the home-pane alert is asked for
// only on a live attached fleet whose reset did nothing this tick, and the
// tick's HumanGateNotice goes out through Seams.Notify for every fleet,
// attached or not.
//
// These rows extend the harness by composition: the alerting compactor below
// is bound onto the conductor's own Seams (the pattern
// TestServeActsOnACompactorsOutcomeThroughStderr uses), so every other row
// keeps the harness's fakeCompactor. The one harness edit is the one the
// extended interface forces: fakeCompactor gained AlertHumanGated, with an
// alerts counter beside its ticks counter so the rotation row below can read
// it.
package conductor

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
)

// alertingCompactor answers AfterTick and AlertHumanGated with fixed outcomes
// and records, in one shared order, which of the two was called and with what.
type alertingCompactor struct {
	domain, pane string
	reset        *compact.Outcome
	alert        *compact.AlertOutcome
	afterTicks   []*scheduler.TickReport
	alerts       []*scheduler.TickReport
	calls        []string
}

func (a *alertingCompactor) AfterTick(report *scheduler.TickReport) *compact.Outcome {
	a.afterTicks = append(a.afterTicks, report)
	a.calls = append(a.calls, "AfterTick")
	return a.reset
}

func (a *alertingCompactor) AlertHumanGated(report *scheduler.TickReport) *compact.AlertOutcome {
	a.alerts = append(a.alerts, report)
	a.calls = append(a.calls, "AlertHumanGated")
	return a.alert
}

// bindAlerting makes every MakeCompactor call on f's conductor return one
// alertingCompactor per domain (built once, then held by the conductor), and
// returns the map so a row can configure and inspect them.
func bindAlerting(f *serveFixture) map[string]*alertingCompactor {
	built := map[string]*alertingCompactor{}
	f.c.Seams.MakeCompactor = func(_ config.Config, _ *store.Store, homePaneID, domain string) (Compactor, error) {
		existing, ok := built[domain]
		if !ok {
			existing = &alertingCompactor{domain: domain}
			built[domain] = existing
		}
		existing.pane = homePaneID
		return existing, nil
	}
	return built
}

// forbidCompactor fails the row if any compactor is built.
func forbidCompactor(t *testing.T, f *serveFixture) {
	t.Helper()
	f.c.Seams.MakeCompactor = func(_ config.Config, _ *store.Store, _, domain string) (Compactor, error) {
		t.Fatalf("a compactor was built for %q, which has no live home pane", domain)
		return nil, nil
	}
}

var alertPark = scheduler.HumanGatedPark{
	RunID: "tevel-r1", BeadID: "tevel-r1", Blockers: []string{"tevel-b1"},
	Kind: scheduler.GateKindNeedsSpec, Action: "request Research", ParkedAt: "2026-07-28T12:00:00Z",
}

// TestHumanAlertFollowsAQuietReset: an attached fleet whose AfterTick did
// nothing gets AlertHumanGated with this tick's own report, after AfterTick,
// and a sent alert is described on the notify seam in its own words.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Home-pane alert for a human-gated park
func TestHumanAlertFollowsAQuietReset(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 3, HumanGated: []scheduler.HumanGatedPark{alertPark}})
	built := bindAlerting(f)
	pane := "terminal_1"

	// First tick: the alert answers nil (nothing it could do) — silence.
	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}
	comp := built[scheduler.OwningDomain(f.config, testFleet)]
	if comp == nil {
		t.Fatalf("no compactor built for the fleet; built = %#v", built)
	}
	if !reflect.DeepEqual(comp.calls, []string{"AfterTick", "AlertHumanGated"}) {
		t.Fatalf("calls = %#v, want AfterTick then AlertHumanGated", comp.calls)
	}
	if comp.alerts[0] != comp.afterTicks[0] {
		t.Fatal("AlertHumanGated was handed a different report from AfterTick's")
	}
	got := comp.alerts[0]
	if got.FreeSlots != 3 || !reflect.DeepEqual(got.HumanGated, []scheduler.HumanGatedPark{alertPark}) {
		t.Fatalf("alert saw %+v, want this tick's report", got)
	}
	if len(f.rec.notes) != 0 {
		t.Fatalf("notes = %#v, want silence for a nil alert", f.rec.notes)
	}
	if comp.pane != pane {
		t.Fatalf("compactor pane = %q, want the fleet's own %q", comp.pane, pane)
	}

	// Second tick: the alert is sent, and says so on the notify seam.
	comp.alert = &compact.AlertOutcome{Sent: true, Runs: []string{"tevel-r1"}}
	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !reflect.DeepEqual(f.rec.notes, []string{comp.alert.Describe()}) {
		t.Fatalf("notes = %#v, want the alert's own description %q", f.rec.notes, comp.alert.Describe())
	}
}

// TestHumanAlertIsNeverTypedOnAResetTick: a tick whose AfterTick returned an
// outcome (a reset was attempted, sent or refused) never alerts — the park
// stays pending and reappears in the next tick's report.
func TestHumanAlertIsNeverTypedOnAResetTick(t *testing.T) {
	for _, row := range []struct {
		name  string
		reset *compact.Outcome
	}{
		{"sent", &compact.Outcome{Reason: "prompts changed", Sent: true}},
		{"refused", &compact.Outcome{Reason: "prompts changed", Errors: []string{"pane repainting"}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newServeFixture(t)
			f.dictateReport(scheduler.TickReport{HumanGated: []scheduler.HumanGatedPark{alertPark}})
			built := bindAlerting(f)
			owns := scheduler.OwningDomain(f.config, testFleet)
			built[owns] = &alertingCompactor{
				reset: row.reset,
				alert: &compact.AlertOutcome{Sent: true, Runs: []string{"tevel-r1"}},
			}
			pane := "terminal_1"

			if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
				t.Fatalf("serve: %v", err)
			}
			comp := built[owns]
			if len(comp.alerts) != 0 {
				t.Fatalf("AlertHumanGated called %d time(s) on a reset tick", len(comp.alerts))
			}
			if !reflect.DeepEqual(f.rec.notes, []string{row.reset.Describe()}) {
				t.Fatalf("notes = %#v, want only the reset's description", f.rec.notes)
			}

			// The next tick does nothing to reset, so the still-pending park is alerted.
			comp.reset = nil
			if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
				t.Fatalf("serve: %v", err)
			}
			if len(comp.alerts) != 1 {
				t.Fatalf("AlertHumanGated called %d time(s) after a quiet reset, want 1", len(comp.alerts))
			}
		})
	}
}

// TestHumanAlertNeverReachesAPanelessFleet: a fleet served without a home
// pane (headless, or its pane dropped by the rotation) builds no compactor
// and so is never alerted.
func TestHumanAlertNeverReachesAPanelessFleet(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{HumanGated: []scheduler.HumanGatedPark{alertPark}})
	forbidCompactor(t, f)
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(f.rec.notes) != 0 {
		t.Fatalf("notes = %#v, want none", f.rec.notes)
	}
}

// TestHumanAlertStopsWhenTheRegisteredPaneVanishes drives the real rotation:
// the attached fleet's compactor is asked to alert while its pane is live,
// and once the pane goes the fleet runs headless and is never alerted again.
func TestHumanAlertStopsWhenTheRegisteredPaneVanishes(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	pane := cycleHomePane
	registerTestFleet(t, cfg, &pane, fleets.SourceAttach)

	c := cycleConductor(t, w)
	cycleRotate(t, c)
	w.zellij.RemovePane(pane)
	cycleRotate(t, c)
	cycleRotate(t, c)

	built := w.compactors[testFleet]
	if len(built) != 1 {
		t.Fatalf("compactors built = %d, want 1", len(built))
	}
	if built[0].alerts != 1 {
		t.Fatalf("alerts = %d, want exactly the one from the attached rotation", built[0].alerts)
	}
}

// TestHumanGateNoticeIsSentOncePerTickForEveryFleet: a non-empty
// HumanGateNotice reaches Seams.Notify exactly once per tick whatever the
// fleet's attachment — headless, pane-less after a failed compactor build,
// [compact] disabled, or attached alongside the home-pane alert — and an
// empty one sends nothing.
func TestHumanGateNoticeIsSentOncePerTickForEveryFleet(t *testing.T) {
	const notice = "shachar: 1 parked run(s) need a person: tevel-r1 on tevel-r1: request Research"
	sent := &compact.AlertOutcome{Sent: true, Runs: []string{"tevel-r1"}}

	t.Run("headless", func(t *testing.T) {
		f := newServeFixture(t)
		f.dictateReport(scheduler.TickReport{HumanGateNotice: notice, HumanGated: []scheduler.HumanGatedPark{alertPark}})
		forbidCompactor(t, f)
		for tick := range 2 {
			if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
		if !reflect.DeepEqual(f.rec.notes, []string{notice, notice}) {
			t.Fatalf("notes = %#v, want the notice once per tick", f.rec.notes)
		}
	})

	t.Run("compactor build failed", func(t *testing.T) {
		f := newServeFixture(t, worldCompactorFails(testFleet, errors.New("the pane went between the snapshot and the build")))
		f.dictateReport(scheduler.TickReport{HumanGateNotice: notice})
		pane := "terminal_1"
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
		if len(f.rec.notes) != 2 || f.rec.notes[0] != notice {
			t.Fatalf("notes = %#v, want the notice first, then the build refusal", f.rec.notes)
		}
	})

	t.Run("compact disabled", func(t *testing.T) {
		cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
		cfg.Compact.Enabled = false
		f := newServeFixtureWith(t, cfg)
		f.dictateReport(scheduler.TickReport{HumanGateNotice: notice, HumanGated: []scheduler.HumanGatedPark{alertPark}})
		// The conductor itself never reads [compact].enabled — the real
		// compactor does, answering nil to both calls (pinned in
		// compact/humanalert_test.go) — so this row's fake answers nil too, and
		// what it pins is that the notice goes out regardless.
		bindAlerting(f)
		pane := "terminal_1"
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
		if !reflect.DeepEqual(f.rec.notes, []string{notice}) {
			t.Fatalf("notes = %#v, want exactly the notice", f.rec.notes)
		}
	})

	t.Run("attached", func(t *testing.T) {
		f := newServeFixture(t)
		f.dictateReport(scheduler.TickReport{HumanGateNotice: notice, HumanGated: []scheduler.HumanGatedPark{alertPark}})
		built := bindAlerting(f)
		owns := scheduler.OwningDomain(f.config, testFleet)
		built[owns] = &alertingCompactor{alert: sent}
		pane := "terminal_1"
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
		if len(built[owns].alerts) != 1 {
			t.Fatalf("alerts = %d, want 1", len(built[owns].alerts))
		}
		if !reflect.DeepEqual(f.rec.notes, []string{notice, sent.Describe()}) {
			t.Fatalf("notes = %#v, want the notice and then the alert's description", f.rec.notes)
		}
	})

	t.Run("empty notice", func(t *testing.T) {
		for _, attached := range []bool{false, true} {
			f := newServeFixture(t)
			f.dictateReport(scheduler.TickReport{FreeSlots: 1})
			var pane *string
			if attached {
				bindAlerting(f)
				p := "terminal_1"
				pane = &p
			} else {
				forbidCompactor(t, f)
			}
			if err := f.c.serve(serveReg(testFleet, testTab), pane, nil); err != nil {
				t.Fatalf("serve (attached=%v): %v", attached, err)
			}
			if len(f.rec.notes) != 0 {
				t.Fatalf("attached=%v: notes = %#v, want none for an empty notice", attached, f.rec.notes)
			}
		}
	})
}

// TestCloseoutNoticeIsSentIndependentlyOfTheHumanGateNotice: a tick's
// CloseoutNotice reaches Seams.Notify on its own for a headless fleet (no
// HumanGateNotice), after the HumanGateNotice when both are set, and the
// attached fleet's compactor is handed the same report so it can alert the
// closeouts into the home pane.
func TestCloseoutNoticeIsSentIndependentlyOfTheHumanGateNotice(t *testing.T) {
	const (
		gate     = "shachar: 1 parked run(s) need a person: tevel-r1 on tevel-r1: request Research"
		closeout = "shachar: 1 epic closeout(s) need a person: tevel-e1: epic release failed"
	)
	alert := scheduler.EpicCloseoutAlert{Epic: "tevel-e1", Stage: "release-failed", Phrase: "epic release failed"}

	t.Run("headless closeout only", func(t *testing.T) {
		f := newServeFixture(t)
		f.dictateReport(scheduler.TickReport{CloseoutNotice: closeout, CloseoutAlerts: []scheduler.EpicCloseoutAlert{alert}})
		forbidCompactor(t, f)
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
		if !reflect.DeepEqual(f.rec.notes, []string{closeout}) {
			t.Fatalf("notes = %#v, want exactly the closeout notice", f.rec.notes)
		}
	})

	t.Run("attached with both notices", func(t *testing.T) {
		f := newServeFixture(t)
		f.dictateReport(scheduler.TickReport{
			HumanGateNotice: gate, CloseoutNotice: closeout,
			HumanGated: []scheduler.HumanGatedPark{alertPark}, CloseoutAlerts: []scheduler.EpicCloseoutAlert{alert},
		})
		built := bindAlerting(f)
		owns := scheduler.OwningDomain(f.config, testFleet)
		sent := &compact.AlertOutcome{Sent: true, Epics: []string{"tevel-e1"}}
		built[owns] = &alertingCompactor{alert: sent}
		pane := "terminal_1"
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
		if got := built[owns].alerts; len(got) != 1 || !reflect.DeepEqual(got[0].CloseoutAlerts, []scheduler.EpicCloseoutAlert{alert}) {
			t.Fatalf("alerts = %+v, want one report carrying the closeout alert", got)
		}
		if !reflect.DeepEqual(f.rec.notes, []string{gate, closeout, sent.Describe()}) {
			t.Fatalf("notes = %#v, want gate, closeout, then the alert's description", f.rec.notes)
		}
	})
}
