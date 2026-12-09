// The provider and cross_family route end to end through a fresh spawn:
// buildPaneModel -> spawnPane/workerArgv -> run.spawned, over the world fixture
// (fake multiplexer, fake bd, real store, recording runner) with a run worktree
// seeded on disk.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// providerWorld is the headless world with {model}/{effort} in [worker]
// command, a pinned wrapper, room for three panes, settings as the active
// binding, the refresh phase off, and a recording runner.
func providerWorld(t *testing.T, settings string) *world {
	t.Helper()
	w := newDrainsWorld(t, worldHeadless(), worldConfig(func(c *config.Config) {
		c.Worker.Command = paneEffortCommand
		c.Worker.Wrapper = []string{"wrap"}
		c.Zellij.MaxPanes = 3
		c.Refresh.Enabled = false
	}))
	writePaneModelSettings(t, w.S, settings)
	r := &process.RecordingRunner{}
	w.Runner = r
	w.S.Runner = r
	return w
}

// seedWorktree puts beadID's run worktree on disk where worktrees.Paths puts
// it, already a checkout (so Ensure adopts it without git).
func seedWorktree(t *testing.T, w *world, beadID string) string {
	t.Helper()
	path, _, err := worktrees.Paths(&w.S.Config, beadID)
	if err != nil {
		t.Fatalf("worktree paths: %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func seniorBead(id string) beads.Record {
	return drainBead(id, "Do a thing", beads.WithLabels([]any{"persona:senior-engineer"}))
}

// spawnedEvent is beadID's last run.spawned.
func (w *world) spawnedEvent(beadID string) *events.Event {
	w.t.Helper()
	var found *events.Event
	for _, ev := range w.journal(beadID) {
		if ev.Event == events.RunSpawned {
			found = &ev
		}
	}
	if found == nil {
		w.t.Fatalf("%s: no run.spawned", beadID)
	}
	return found
}

func assertRoute(t *testing.T, data map[string]any, provider string, cross bool) {
	t.Helper()
	if data[events.RunSpawnedProviderKey] != provider || data[events.RunSpawnedCrossFamilyKey] != cross {
		t.Errorf("route keys = %v / %v, want %s / %v", data[events.RunSpawnedProviderKey], data[events.RunSpawnedCrossFamilyKey], provider, cross)
	}
}

func TestPaneProviderSpawnOnCodexJournalsRouteWithoutGitSwap(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	orders := paneProviderOrders(70, 10, false)
	orders.AgyCrossFamily = true
	report := w.tickAs(throttleCtx(*orders), nil)
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}

	argv := w.lastSpawnArgv()
	if got := argvTail(argv, 5); got[1] != paneProviderCodexModel || got[3] != "xhigh" {
		t.Errorf("agent argv = %q, want the codex model and effort", got)
	}
	ev := w.spawnedEvent("tevel-c1")
	assertRoute(t, ev.Data, paneProviderCodex, true)
	if ev.Data["model"] != paneProviderCodexModel || ev.Data["effort"] != "xhigh" {
		t.Errorf("run.spawned model/effort = %v/%v", ev.Data["model"], ev.Data["effort"])
	}
	if ev.Data["persona"] != orchestratorTestPersona || ev.Data["persona_source"] != "orchestrator" {
		t.Errorf("run.spawned persona/source = %v/%v, want the orchestrator persona, not the label",
			ev.Data["persona"], ev.Data["persona_source"])
	}
	run := w.run("tevel-c1")
	if run.Provider != paneProviderCodex || !run.CrossFamily {
		t.Errorf("folded run provider/cross = %q/%v", run.Provider, run.CrossFamily)
	}
	if len(w.Runner.CallsMatching("git")) != 0 {
		t.Errorf("git calls = %q, want none (no settings swap)", w.Runner.CallsMatching("git"))
	}
}

func TestPaneProviderDispatchUsesRedistributedCap(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	w.S.Config.Zellij.MaxPanes = 6
	w.S.Config.Guardrails.MaxSpawnsPerTick = 4
	var ready []beads.Record
	for _, id := range []string{"tevel-c1", "tevel-c2", "tevel-c3", "tevel-c4", "tevel-c5", "tevel-c6"} {
		seedWorktree(t, w, id)
		ready = append(ready, seniorBead(id))
	}
	w.ready(ready...)
	ctx := throttleCtx(ThrottleOrders{Level: "80%", AgyCrossFamily: true, Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Discovered: true, Level: "80%", Pct: 83, Share: 2, Cap: 1},
		{Provider: paneProviderCodex, Discovered: true, Level: "none", Pct: 27, Share: 4, Cap: 5},
	}})
	if report := w.tickAs(ctx, nil); report.Active != 4 {
		t.Fatalf("first tick should fill Codex's four baseline slots: %+v", report)
	}
	for _, id := range []string{"tevel-c1", "tevel-c2", "tevel-c3", "tevel-c4"} {
		assertRoute(t, w.spawnedEvent(id).Data, paneProviderCodex, true)
	}
	w.ready(ready[4:]...)
	if report := w.tickAs(ctx, nil); report.Active != 6 || report.FreeSlots != 0 {
		t.Fatalf("second tick should fill the fleet: %+v", report)
	}
	assertRoute(t, w.spawnedEvent("tevel-c5").Data, paneProviderCodex, true)
	assertRoute(t, w.spawnedEvent("tevel-c6").Data, events.ProviderAnthropic, true)
}

// Antigravity Gemini exhaustion sets cross_family=false while leaving Build
// provider selection driven by Pi provider headroom (codex here) with no swap.
func TestPaneProviderSpawnFalseCrossFamilyWhenAgyHalted(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	orders := paneProviderOrders(70, 10, false)
	orders.AgyCrossFamily = false
	report := w.tickAs(throttleCtx(*orders), nil)
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := argvTail(w.lastSpawnArgv(), 5)[1]; got != paneProviderCodexModel {
		t.Errorf("model = %q, want codex model", got)
	}
	assertRoute(t, w.spawnedEvent("tevel-c1").Data, paneProviderCodex, false)
	if w.run("tevel-c1").CrossFamily {
		t.Error("folded CrossFamily = true, want false")
	}
	if len(w.Runner.CallsMatching("git")) != 0 {
		t.Errorf("git calls = %q, want none", w.Runner.CallsMatching("git"))
	}
}

func researchProviderWorld(t *testing.T) *world {
	t.Helper()
	w := providerWorld(t, paneProviderSettings)
	w.S.Config.Worker.ResearchCommand = researchCommand
	w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing")
	w.requestResearch(researchBead, "Plan the thing", headlessDomain)
	seedWorktree(t, w, researchBead)
	return w
}

func assertResearchDispatched(t *testing.T, report TickReport) {
	t.Helper()
	if !hasAction(report, ResearchDispatchedKind) {
		t.Fatalf("no research dispatch: actions=%v errors=%q", report.Actions, report.Errors)
	}
}

func assertResearchRoute(t *testing.T, data map[string]any, want bool) {
	t.Helper()
	if got, has := data[events.RunSpawnedCrossFamilyKey]; !has || got != want {
		t.Errorf("research cross_family = %v (present %v), want %v", got, has, want)
	}
	if got, has := data[events.RunSpawnedProviderKey]; has {
		t.Errorf("research payload has provider = %v, want no provider key", got)
	}
}

func TestPaneProviderResearchSpawnCrossFamilyStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  *FleetContext
		want bool
	}{
		{"agy allows", throttleCtx(ThrottleOrders{AgyCrossFamily: true}), true},
		{"agy halted", throttleCtx(*paneProviderOrders(10, 70, false)), false},
		{"nil throttle fails closed", headlessContext(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := researchProviderWorld(t)
			report := w.tickAs(tc.ctx, nil)
			assertResearchDispatched(t, report)
			assertResearchRoute(t, w.spawnedEvent(researchBead).Data, tc.want)
			if len(w.Runner.CallsMatching("git")) != 0 {
				t.Errorf("git calls = %q, want none", w.Runner.CallsMatching("git"))
			}
		})
	}
}

// Direct ticks (context == nil) consult Scheduler.AgyCrossFamily, whereas
// non-nil FleetContext with nil Throttle still fails closed.
func TestPaneProviderDirectTickUsesAgySeam(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Command = paneEffortCommand
		c.Worker.ResearchCommand = researchCommand
		c.Worker.Wrapper = []string{"wrap"}
		c.Refresh.Enabled = false
	}))
	writePaneModelSettings(t, w.S, paneProviderSettings)
	w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing")
	w.requestResearch(researchBead, "Plan the thing", "rust")
	seedWorktree(t, w, researchBead)
	w.S.AgyCrossFamily = func() bool { return true }
	report := w.tick()
	assertResearchDispatched(t, report)
	assertResearchRoute(t, w.spawnedEvent(researchBead).Data, true)

	w2 := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w2, "tevel-c1")
	w2.ready(seniorBead("tevel-c1"))
	w2.S.AgyCrossFamily = func() bool { return true }
	if r2 := w2.tickAs(headlessContext(), nil); !hasAction(r2, SpawnedKind) {
		t.Fatalf("no spawn: %+v", r2)
	}
	assertRoute(t, w2.spawnedEvent("tevel-c1").Data, events.ProviderAnthropic, false)
}

// The live count comes from the board, so within one tick the third codex
// pane is stopped by codex's Cap of 2 and goes to anthropic.
func TestPaneProviderLiveCountStopsAThirdCodexPane(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	ids := []string{"tevel-c1", "tevel-c2", "tevel-c3"}
	for _, id := range ids {
		seedWorktree(t, w, id)
	}
	w.ready(seniorBead(ids[0]), seniorBead(ids[1]), seniorBead(ids[2]))
	orders := paneProviderOrders(50, 10, false)
	orders.Providers[0].Cap = 5
	report := w.tickAs(throttleCtx(*orders), nil)

	got := map[string]int{}
	for _, id := range ids {
		if p, _ := w.spawnedEvent(id).Data[events.RunSpawnedProviderKey].(string); p != "" {
			got[p]++
		}
	}
	if got[paneProviderCodex] != 2 || got[events.ProviderAnthropic] != 1 {
		t.Errorf("providers = %v, want 2 codex and 1 anthropic (actions %v errors %q)", got, report.Actions, report.Errors)
	}
}

// An antigravity-gemini pane runs its Pi orchestrator on the anthropic
// binding (no antigravity-gemini table exists) while journalling its own
// provider, and its reviewers come from anthropic while anthropic is healthy.
func TestPaneProviderSpawnOnAntigravityGeminiLaunchesAnthropicOrchestrator(t *testing.T) {
	w := providerWorld(t, paneProviderNoCodex)
	seedWorktree(t, w, "tevel-g1")
	w.ready(seniorBead("tevel-g1"))
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Level: "none", Pct: 70, Discovered: true, Share: 1, Cap: 1},
		{Provider: events.ProviderAntigravityGemini, Level: "none", Pct: 10, Discovered: true, Share: 1, Cap: 1},
	}}), nil)
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := argvTail(w.lastSpawnArgv(), 5); got[1] != orchestratorTestModel || got[3] != "high" {
		t.Errorf("agent argv = %q, want the anthropic orchestrator model and effort", got)
	}
	ev := w.spawnedEvent("tevel-g1")
	assertRoute(t, ev.Data, events.ProviderAntigravityGemini, true)
	if ev.Data["model"] != orchestratorTestModel {
		t.Errorf("run.spawned model = %v, want %s", ev.Data["model"], orchestratorTestModel)
	}
}
