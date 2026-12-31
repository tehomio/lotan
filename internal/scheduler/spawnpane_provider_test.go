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
	"slices"
	"strings"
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
	report := w.tickAs(throttleCtx(*paneProviderOrders(70, 10, false)), nil)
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
	ctx := throttleCtx(ThrottleOrders{Level: "80%", Providers: []ProviderOrders{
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

// With every other provider halted cross_family is false, while provider
// selection still follows headroom (codex here) with no settings swap.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Same-family fallback is applied per pane worktree
func TestPaneProviderSpawnFalseCrossFamilyWhenOthersHalted(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	orders := paneProviderOrders(70, 10, false)
	orders.Providers[0].Halted = true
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
	return researchWorldWith(t, paneProviderSettings, researchCommand)
}

// researchWorldWith is the provider world with settings as the binding, one
// requested Research bead and command as [worker] research_command.
func researchWorldWith(t *testing.T, settings string, command []string) *world {
	t.Helper()
	w := providerWorld(t, settings)
	w.S.Config.Worker.ResearchCommand = command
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

func TestPaneProviderResearchSpawnCrossFamilyStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  *FleetContext
		want bool
	}{
		{"another provider up", throttleCtx(*paneProviderOrders(10, 70, false)), true},
		{"every other provider halted", throttleCtx(*paneProviderOrders(10, 70, true)), false},
		{"nil throttle fails closed", headlessContext(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := researchProviderWorld(t)
			report := w.tickAs(tc.ctx, nil)
			assertResearchDispatched(t, report)
			assertRoute(t, w.spawnedEvent(researchBead).Data, events.ProviderAnthropic, tc.want)
			if len(w.Runner.CallsMatching("git")) != 0 {
				t.Errorf("git calls = %q, want none", w.Runner.CallsMatching("git"))
			}
		})
	}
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

const (
	researchUltraModel = events.ProviderGoogleAIUltra + "/gemini-4-neon"
	// researchUltraSettings binds the research persona (architect) on
	// anthropic, openai-codex and google-ai-ultra; no mechanical persona has a
	// google-ai-ultra route, so the orchestrator floor could not pass there.
	// reviewerBindings route a reviewer on all three, for cross_family.
	researchUltraSettings = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "high"},
      "architect": {"model": "anthropic/architect-model", "thinking": "high"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "openai-codex": {"architect": {"model": "openai-codex/architect-codex", "thinking": "medium"}},
      "google-ai-ultra": {"architect": {"model": "` + researchUltraModel + `", "thinking": "xhigh"}}
    },
    "reviewerBindings": {
      "review-sdet": {
        "anthropic": {"model": "anthropic/review-model"},
        "openai-codex": {"model": "openai-codex/review-codex"},
        "google-ai-ultra": {"model": "google-ai-ultra/review-ultra"}
      }
    }
  }
}`
)

var researchModelCommand = []string{"pi", "--model", "{model}", "--thinking", "{effort}", "/research {bead}"}

// threeProviderOrders is anthropic, openai-codex and google-ai-ultra at the
// given used percentages, all discovered with Cap 2; codex is halted when
// codexHalted.
func threeProviderOrders(anthropicPct, codexPct, ultraPct float64, codexHalted bool) ThrottleOrders {
	return ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Level: "none", Pct: anthropicPct, Discovered: true, Share: 1, Cap: 2},
		{Provider: paneProviderCodex, Level: "none", Pct: codexPct, Discovered: true, Halted: codexHalted, Share: 1, Cap: 2},
		{Provider: events.ProviderGoogleAIUltra, Level: "none", Pct: ultraPct, Discovered: true, Share: 1, Cap: 2},
	}}
}

// A scheduler-dispatched Research pane whose research_command uses {model}
// and {effort} flips by headroom like a Build pane: it starts on the
// provider with the lowest usage, expands both placeholders from the research
// persona's binding there (no orchestrator floor), and journals provider,
// cross_family and persona on run.spawned.
func TestPaneProviderResearchSpawnFlipsToUltra(t *testing.T) {
	w := researchWorldWith(t, researchUltraSettings, researchModelCommand)
	report := w.tickAs(throttleCtx(threeProviderOrders(70, 5, 10, true)), nil)
	assertResearchDispatched(t, report)

	if got := argvTail(w.lastSpawnArgv(), 5); got[1] != researchUltraModel || got[3] != "xhigh" {
		t.Errorf("agent argv = %q, want the google-ai-ultra architect model and effort", got)
	}
	ev := w.spawnedEvent(researchBead)
	assertRoute(t, ev.Data, events.ProviderGoogleAIUltra, true)
	if ev.Data["persona"] != "architect" || ev.Data["persona_source"] != personaSourceResearch ||
		ev.Data["model"] != researchUltraModel || ev.Data["effort"] != "xhigh" {
		t.Errorf("run.spawned persona/source/model/effort = %v/%v/%v/%v",
			ev.Data["persona"], ev.Data["persona_source"], ev.Data["model"], ev.Data["effort"])
	}
	if run := w.run(researchBead); run.Provider != events.ProviderGoogleAIUltra || !run.CrossFamily {
		t.Errorf("folded run provider/cross = %q/%v", run.Provider, run.CrossFamily)
	}
}

// driftNotes is the provider drift diagnostics on the scheduler's own run.
func (w *world) driftNotes() []string {
	w.t.Helper()
	var notes []string
	for _, ev := range w.journal(config.SchedulerRunID) {
		if msg, _ := ev.Data["message"].(string); ev.Event == events.Note && strings.HasPrefix(msg, "provider drift:") {
			notes = append(notes, msg)
		}
	}
	return notes
}

// A stale binding (no google-ai-ultra route) while google-ai-ultra is
// discovered with spare cap: the first pane still starts on anthropic below
// its cap, with cross_family false and a drift diagnostic naming
// google-ai-ultra, the settings path and the remediation; the second pane
// does not push anthropic past its cap of 1 but is deferred, its claim
// released and the bead left unparked.
func TestPaneProviderUnroutableSiblingDiagnosticAndDeferral(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	ids := []string{"tevel-c1", "tevel-c2"}
	for _, id := range ids {
		seedWorktree(t, w, id)
	}
	w.ready(seniorBead(ids[0]), seniorBead(ids[1]))
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Level: "none", Pct: 60, Discovered: true, Share: 1, Cap: 1},
		{Provider: events.ProviderGoogleAIUltra, Level: "none", Pct: 5, Discovered: true, Share: 2, Cap: 2},
	}}), nil)

	assertRoute(t, w.spawnedEvent(ids[0]).Data, events.ProviderAnthropic, false)
	if !hasAction(report, SpawnDeferredKind) {
		t.Fatalf("second pane not deferred: actions=%v errors=%q", report.Actions, report.Errors)
	}
	for _, ev := range w.journal(ids[1]) {
		if ev.Event == events.RunSpawned {
			t.Fatalf("%s spawned past anthropic's cap: %v", ids[1], ev.Data)
		}
	}
	if !slices.Contains(w.Beads.Released, ids[1]) || len(w.Beads.Blocked) != 0 {
		t.Errorf("released=%v blocked=%v, want %s released and nothing parked", w.Beads.Released, w.Beads.Blocked, ids[1])
	}
	notes := w.driftNotes()
	if len(notes) != 1 {
		t.Fatalf("drift notes = %q, want one per tick", notes)
	}
	for _, want := range []string{events.ProviderGoogleAIUltra, w.S.harnessSettingsPath(), "activate"} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("drift note %q does not name %q", notes[0], want)
		}
	}
}
