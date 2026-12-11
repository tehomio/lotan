// The provider and cross_family route through a revive and a resume: both
// re-decide from the tick's current orders, so a run spawned while every
// other provider was halted picks up cross_family=true on revive once one
// recovers, and a resumed bead lands wherever there is provider headroom now.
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

func TestPaneProviderReviveRestoresCrossFamilyOnceOtherRecovers(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.Beads.Records["tevel-c1"] = seniorBead("tevel-c1")
	w.ready(seniorBead("tevel-c1"))

	halted := *paneProviderOrders(10, 70, true)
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

func TestPaneProviderReviveKeepsFalseWhileOthersHalted(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.Beads.Records["tevel-c1"] = seniorBead("tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	halted := *paneProviderOrders(10, 70, true)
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

// A Research revive re-chooses its provider by headroom too: spawned on
// anthropic while the others were halted (cross_family false), it is revived
// on google-ai-ultra once that recovers with more headroom, and run.revived
// journals the new provider and cross_family=true.
func TestPaneProviderResearchReviveFlipsProvider(t *testing.T) {
	w := researchWorldWith(t, researchUltraSettings, researchModelCommand)
	halted := threeProviderOrders(40, 10, 10, true)
	halted.Providers[2].Halted = true
	report := w.tickAs(throttleCtx(halted), nil)
	assertResearchDispatched(t, report)
	assertRoute(t, w.spawnedEvent(researchBead).Data, events.ProviderAnthropic, false)

	w.Zellij.RemovePane(paneOrEmpty(w.run(researchBead).PaneID))
	report = w.tickAs(throttleCtx(threeProviderOrders(40, 10, 10, true)), nil)
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%q", report.Actions, report.Errors)
	}

	assertRoute(t, w.revivedEvent(researchBead).Data, events.ProviderGoogleAIUltra, true)
	if got := argvTail(w.lastSpawnArgv(), 5); got[1] != researchUltraModel || got[3] != "xhigh" {
		t.Errorf("revived argv = %q, want the google-ai-ultra architect model and effort", got)
	}
	if run := w.run(researchBead); run.Provider != events.ProviderGoogleAIUltra || !run.CrossFamily {
		t.Errorf("folded run provider/cross = %q/%v, want the revive's", run.Provider, run.CrossFamily)
	}
}
