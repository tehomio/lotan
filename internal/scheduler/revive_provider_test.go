// The provider and cross_family route through a revive and a resume: both
// re-decide from the tick's current orders, so a run spawned while Antigravity
// Gemini was halted picks up cross_family=true on revive once headroom
// returns, and a resumed bead lands wherever there is provider headroom now.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// revivedEvent is beadID's last run.revived.
func (w *world) revivedEvent(beadID string) *events.Event {
	w.t.Helper()
	var found *events.Event
	for _, ev := range w.journal(beadID) {
		if ev.Event == events.RunRevived {
			found = &ev
		}
	}
	if found == nil {
		w.t.Fatalf("%s: no run.revived", beadID)
	}
	return found
}

func TestPaneProviderReviveRestoresCrossFamilyOnceAgyRecovers(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.Beads.Records["tevel-c1"] = seniorBead("tevel-c1")
	w.ready(seniorBead("tevel-c1"))

	halted := *paneProviderOrders(10, 70, false)
	report := w.tickAs(throttleCtx(halted), nil)
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	w.Beads.ReadyBeads = nil
	assertRoute(t, w.spawnedEvent("tevel-c1").Data, events.ProviderAnthropic, false)
	if w.run("tevel-c1").CrossFamily {
		t.Fatal("folded CrossFamily = true after halted spawn")
	}

	recovered := *paneProviderOrders(10, 70, false)
	recovered.AgyCrossFamily = true
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-c1").PaneID))
	report = w.tickAs(throttleCtx(recovered), nil)
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
	}

	assertRoute(t, w.revivedEvent("tevel-c1").Data, events.ProviderAnthropic, true)
	if !w.run("tevel-c1").CrossFamily {
		t.Error("folded CrossFamily = false, want the revive's true")
	}
	if len(w.Runner.CallsMatching("git")) != 0 {
		t.Errorf("revive git calls = %q, want none", w.Runner.CallsMatching("git"))
	}
}

func TestPaneProviderReviveKeepsFalseWhileAgyHalted(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.Beads.Records["tevel-c1"] = seniorBead("tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	halted := *paneProviderOrders(10, 70, false)
	w.tickAs(throttleCtx(halted), nil)
	w.Beads.ReadyBeads = nil

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-c1").PaneID))
	report := w.tickAs(throttleCtx(halted), nil)
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
	}
	assertRoute(t, w.revivedEvent("tevel-c1").Data, events.ProviderAnthropic, false)
}

// A resumed bead takes the fresh-spawn path, so its provider and cross_family
// are re-decided from this tick's orders.
func TestPaneProviderResumedBeadLandsOnTheOtherProvider(t *testing.T) {
	for _, tc := range []struct {
		name   string
		halted bool
		want   string
	}{
		{"codex healthy", false, paneProviderCodex},
		{"codex halted", true, events.ProviderAnthropic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := providerWorld(t, paneProviderSettings)
			led := &fakeHandoffs{}
			w.S.Handoffs = led
			seedWorktree(t, w, "tevel-c1")
			w.ready(seniorBead("tevel-c1"))
			orders := *paneProviderOrders(70, 10, tc.halted)
			orders.AgyCrossFamily = !tc.halted
			orders.ResumeFirst = []string{"tevel-c1"}
			report := w.tickAs(throttleCtx(orders), nil)

			var detail string
			for _, a := range report.Actions {
				if a.Kind == SpawnedKind && a.RunID == "tevel-c1" {
					detail = a.Detail
				}
			}
			if !strings.HasSuffix(detail, "(resumed after a usage-throttle handoff)") {
				t.Fatalf("spawned detail = %q (actions %v errors %q), want a resume", detail, report.Actions, report.Errors)
			}
			assertRoute(t, w.spawnedEvent("tevel-c1").Data, tc.want, !tc.halted)
		})
	}
}

func TestPaneProviderResearchReviveRestoresOnceAgyRecovers(t *testing.T) {
	w := researchProviderWorld(t)
	halted := *paneProviderOrders(10, 70, false)
	report := w.tickAs(throttleCtx(halted), nil)
	assertResearchDispatched(t, report)
	assertResearchRoute(t, w.spawnedEvent(researchBead).Data, false)

	recovered := *paneProviderOrders(10, 70, false)
	recovered.AgyCrossFamily = true
	w.Zellij.RemovePane(paneOrEmpty(w.run(researchBead).PaneID))
	report = w.tickAs(throttleCtx(recovered), nil)
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%q", report.Actions, report.Errors)
	}

	assertResearchRoute(t, w.revivedEvent(researchBead).Data, true)
	if !w.run(researchBead).CrossFamily {
		t.Error("folded CrossFamily = false, want the revive's true")
	}
	if len(w.Runner.CallsMatching("git")) != 0 {
		t.Errorf("revive git calls = %q, want none", w.Runner.CallsMatching("git"))
	}
}
