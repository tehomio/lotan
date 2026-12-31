// Per-pane harness selection over [worker] harnesses (panemodel.go,
// paneorchestrator.go, spawnpane.go, mainsync.go): the pane's provider picks
// its harness through harness.Select, an agy pane resolves its model from
// agy-tiers.toml under the agy orchestrator floor, the selected harness's
// profile command is launched behind `worker --harness`, and main-sync on agy
// runs through `worker --oneshot`.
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

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// multiAgyTiers binds the gemini family; the orchestrator's own entry is
// orchestratorModel.
func multiAgyTiers(orchestratorModel string) string {
	return "default_family = \"gemini\"\n" +
		"[tiers.cheap.gemini]\nmodel = \"gem-cheap\"\neffort = \"low\"\n" +
		"[tiers.deep.gemini]\nmodel = \"gem-deep\"\neffort = \"high\"\n" +
		"[personas.build-orchestrator.gemini]\nmodel = \"" + orchestratorModel + "\"\neffort = \"high\"\n"
}

// multiHarnessWorld lists agy then claude, each with its own command, routes
// panes over authKeys and installs the tier ladder and its agy companion.
func multiHarnessWorld(t *testing.T, authKeys []string, agyTiers string) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Harness = config.WorkerHarnessAgy
		c.Worker.Harnesses = []string{config.WorkerHarnessAgy, config.WorkerHarnessClaude}
		c.Worker.Command = []string{"agy", "acp", "--model", "{model}", "--effort", "{effort}", "/build {bead}"}
		c.Worker.Profiles = map[string]config.WorkerProfile{
			config.WorkerHarnessClaude: {Command: []string{"claude", "--model", "{model}", "--effort", "{effort}", "/build {bead}"}},
		}
		c.Worker.Wrapper = []string{"wrap"}
		c.Usage.AuthKeys = authKeys
	}))
	writeHarnessLadder(t, w.S.Config.RepoRoot, harnessLadder("deep"))
	path := filepath.Join(w.S.Config.RepoRoot, ".lotan", "adapters", "agy-tiers.toml")
	if err := os.WriteFile(path, []byte(agyTiers), 0o644); err != nil {
		t.Fatal(err)
	}
	return w
}

// agentAfterDashDash is the agent argv behind the wrapper's "--".
func agentAfterDashDash(t *testing.T, argv []string) (wrapper, agent []string) {
	t.Helper()
	i := slices.Index(argv, "--")
	if i < 0 {
		t.Fatalf("argv %q has no --", argv)
	}
	return argv[:i], argv[i+1:]
}

// TestPaneHarnessFollowsTheRoutedProvider: an agy-gemini route launches the
// agy profile behind `worker --harness agy` with its agy-tiers.toml model; an
// anthropic route launches the claude profile behind `--harness claude`.
//
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
// @spec-drift-reviewed: lotan-3ou1
func TestPaneHarnessFollowsTheRoutedProvider(t *testing.T) {
	for _, tc := range []struct {
		name, provider, harness, model string
		authKeys                       []string
		agent                          []string
	}{
		{
			name: "agy-gemini runs agy", provider: events.ProviderAgyGemini, harness: config.WorkerHarnessAgy,
			model: "gem-orchestrator", authKeys: []string{events.ProviderAgyGemini, events.ProviderAnthropic},
			agent: []string{"agy", "acp"},
		},
		{
			name: "anthropic runs claude", provider: events.ProviderAnthropic, harness: config.WorkerHarnessClaude,
			model: "deep-model", authKeys: []string{events.ProviderAnthropic, events.ProviderAgyGemini},
			agent: []string{"claude", "--model", "deep-model", "--effort", "high", "/build " + paneModelBead},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := multiHarnessWorld(t, tc.authKeys, multiAgyTiers("gem-orchestrator"))
			report := w.tickOne()
			if len(report.Errors) > 0 {
				t.Fatalf("tick errors: %v", report.Errors)
			}
			wrapper, agent := agentAfterDashDash(t, w.lastSpawnArgv())
			if i := slices.Index(wrapper, "--harness"); i < 0 || i+1 >= len(wrapper) || wrapper[i+1] != tc.harness {
				t.Errorf("wrapper argv %q, want --harness %s", wrapper, tc.harness)
			}
			if !slices.Equal(agent[:len(tc.agent)], tc.agent) {
				t.Errorf("agent argv %q, want it to start %q", agent, tc.agent)
			}
			if tc.harness == config.WorkerHarnessAgy && !strings.Contains(strings.Join(agent, " "), "--model gem-orchestrator --effort high") {
				t.Errorf("agy agent argv %q, want the agy-tiers.toml model and effort", agent)
			}
			data := w.spawnedData()
			if data["provider"] != tc.provider || data["model"] != tc.model || data[events.WorkerHarnessKey] != tc.harness {
				t.Errorf("run.spawned = %v, want provider %s, model %s, worker_harness %s", data, tc.provider, tc.model, tc.harness)
			}
		})
	}
}

// TestPaneHarnessAgyKeepsTheOrchestratorFloor: an agy Build pane whose
// orchestrator shares the mechanical tier's agy model is refused.
func TestPaneHarnessAgyKeepsTheOrchestratorFloor(t *testing.T) {
	w := multiHarnessWorld(t, []string{events.ProviderAgyGemini}, multiAgyTiers("gem-cheap"))
	report := w.tickOne()

	assertOrchestratorRefused(t, w, report, nil, "build-orchestrator", "workflow-mechanic", "gem-cheap")
}

// TestMainSyncOnAgyRunsThroughWorkerOneshot: main-sync on an agy-first fleet
// wraps the agy agent in `worker --oneshot --harness agy`, with no --run.
//
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
//
// A flags-only command (`agy acp`) has no prompt slot, so the merge-only
// prompt is appended rather than overwriting the acp subcommand.
func TestMainSyncOnAgyRunsThroughWorkerOneshot(t *testing.T) {
	for _, command := range [][]string{{"agy", "acp", "/build {bead}"}, {"agy", "acp"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			assertMainSyncAgyOneshot(t, command)
		})
	}
}

func assertMainSyncAgyOneshot(t *testing.T, command []string) {
	t.Helper()
	w, _, _ := mainSyncWorld(t, func(c *config.Config) {
		c.Worker.Harness = config.WorkerHarnessAgy
		c.Worker.Harnesses = []string{config.WorkerHarnessAgy}
		c.Worker.Command = command
		c.Worker.Wrapper = []string{"wrap"}
	})
	w.tick()

	spawns := mainSyncSpawns(w)
	if len(spawns) != 1 {
		t.Fatalf("main-sync spawns = %v, want one", spawns)
	}
	wrapper, agent := agentAfterDashDash(t, spawns[0].Argv)
	if want := []string{"wrap", "--repo", w.S.Config.RepoRoot, "--state-dir", w.S.Config.StateDir,
		"worker", "--oneshot", "--harness", "agy"}; !slices.Equal(wrapper, want) {
		t.Errorf("wrapper argv %q, want %q", wrapper, want)
	}
	if len(agent) < 3 || agent[0] != "agy" || agent[1] != "acp" ||
		!strings.Contains(agent[len(agent)-1], "git merge --no-edit origin/main") {
		t.Errorf("agent argv %q, want agy acp with the merge-only prompt last", agent)
	}
}

// TestMainSyncPinnedHarnessIgnoresProvidersItCannotServe: main-sync pinned to
// agy on a mixed fleet, with agy-gemini at its cap and anthropic (which agy
// cannot serve) spare, takes the ordinary throttle choice of agy-gemini —
// never an activation-drift deferral naming anthropic.
func TestMainSyncPinnedHarnessIgnoresProvidersItCannotServe(t *testing.T) {
	w := multiHarnessWorld(t, []string{events.ProviderAgyGemini, events.ProviderAnthropic}, multiAgyTiers("gem-orchestrator"))
	w.S.paneOrders = &ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAgyGemini, Level: "none", Pct: 10, Discovered: true, Share: 1, Cap: 1},
		{Provider: events.ProviderAnthropic, Level: "none", Pct: 10, Discovered: true, Share: 1, Cap: 2},
	}}
	mustRecord(t, w.Store, "live-1", events.RunClaimed, map[string]any{"bead": "live-1"}, events.ActorScheduler)
	mustRecord(t, w.Store, "live-1", events.RunSpawned, map[string]any{
		"pane_id": "terminal_live-1", "tab_id": int64(1), "spawn": "s1",
		events.RunSpawnedProviderKey: events.ProviderAgyGemini,
	}, events.ActorScheduler)

	pm, err := w.S.buildPaneModelOn(events.WorkflowBuild, "", config.WorkerHarnessAgy)
	if err != nil {
		t.Fatalf("buildPaneModelOn(agy) = %v, want the agy-gemini route", err)
	}
	if pm.Provider != events.ProviderAgyGemini || pm.drift != nil {
		t.Errorf("pane model provider %q drift %+v, want agy-gemini with no drift", pm.Provider, pm.drift)
	}
}

// TestPaneHarnessAgyResearchTakesTheResearchEntry: an agy Research pane
// starts on agy-tiers.toml's [research.<family>] entry, not the research
// persona's own agy binding.
func TestPaneHarnessAgyResearchTakesTheResearchEntry(t *testing.T) {
	w := multiHarnessWorld(t, []string{events.ProviderAgyGemini},
		multiAgyTiers("gem-orchestrator")+"[research.gemini]\nmodel = \"gem-research\"\neffort = \"medium\"\n")
	w.S.Config.Worker.ResearchPersona = "build-orchestrator"
	w.S.Config.Worker.ResearchCommand = []string{"agy", "acp", "--model", "{model}", "--effort", "{effort}", "/research {bead}"}

	pm, err := w.S.buildPaneModel(events.WorkflowResearch, "")
	if err != nil {
		t.Fatalf("buildPaneModel(research) = %v", err)
	}
	if pm.Model != "gem-research" || pm.Effort != "medium" {
		t.Errorf("research pane model %q effort %q, want the [research.gemini] gem-research/medium", pm.Model, pm.Effort)
	}
}

// TestPaneHarnessAgyCommandWithoutModelRunsOnAnAgyProvider: an agy pane
// whose command has no {model} is accounted to the first agy auth key, never
// anthropic.
func TestPaneHarnessAgyCommandWithoutModelRunsOnAnAgyProvider(t *testing.T) {
	w := multiHarnessWorld(t, []string{events.ProviderAgyClaude}, multiAgyTiers("gem-orchestrator"))
	w.S.Config.Worker.Command = []string{"agy", "acp", "/build {bead}"}

	pm, err := w.S.buildPaneModel(events.WorkflowBuild, "")
	if err != nil {
		t.Fatalf("buildPaneModel = %v", err)
	}
	if pm.Harness != config.WorkerHarnessAgy || pm.Provider != events.ProviderAgyClaude {
		t.Errorf("pane harness %q provider %q, want agy on agy-claude", pm.Harness, pm.Provider)
	}
}

// TestPaneHarnessPiFirstAgyPaneReviewsCrossFamily: on a pi-first fleet a pane
// routed to agy-gemini is cross-family while agy-claude is routable, though
// Pi's reviewerBindings name no agy provider, and it fills the agy profile's
// {effort} that the Pi command lacks.
func TestPaneHarnessPiFirstAgyPaneReviewsCrossFamily(t *testing.T) {
	agyTiers := multiAgyTiers("gem-orchestrator") +
		"[tiers.cheap.claude]\nmodel = \"cl-cheap\"\neffort = \"low\"\n" +
		"[tiers.deep.claude]\nmodel = \"cl-deep\"\neffort = \"high\"\n"
	w := multiHarnessWorld(t, []string{events.ProviderAgyGemini, events.ProviderAgyClaude}, agyTiers)
	w.S.Config.Worker.Harness = config.WorkerHarnessPi
	w.S.Config.Worker.Harnesses = []string{config.WorkerHarnessPi, config.WorkerHarnessAgy}
	w.S.Config.Worker.Command = paneModelCommand
	w.S.Config.Worker.Profiles = map[string]config.WorkerProfile{
		config.WorkerHarnessAgy: {Command: []string{"agy", "acp", "--model", "{model}", "--effort", "{effort}", "/build {bead}"}},
	}
	writePaneModelSettings(t, w.S, paneModelSettings)
	w.S.paneOrders = &ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAgyGemini, Level: "none", Pct: 10, Discovered: true, Share: 1, Cap: 2},
		{Provider: events.ProviderAgyClaude, Level: "none", Pct: 50, Discovered: true, Share: 1, Cap: 2},
	}}

	pm, err := w.S.buildPaneModel(events.WorkflowBuild, "")
	if err != nil {
		t.Fatalf("buildPaneModel = %v", err)
	}
	if pm.Harness != config.WorkerHarnessAgy || pm.Provider != events.ProviderAgyGemini || !pm.CrossFamily || pm.Effort != "high" {
		t.Errorf("pane %q on %q cross_family %v effort %q, want agy on agy-gemini, cross-family, effort high",
			pm.Harness, pm.Provider, pm.CrossFamily, pm.Effort)
	}
}
