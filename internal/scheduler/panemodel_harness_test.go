// The Build pane's model resolution under a non-Pi harness and under stealth
// mode (panemodel.go, paneorchestrator.go, spawnpane.go): {model} and {effort}
// come from the tier ladder as the harness's own ids, the orchestrator floor
// still holds, and Research panes launch on every harness.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// harnessLadder binds the orchestrator to orchestratorTier on provider
// anthropic; the mechanics always sit on the cheap tier.
func harnessLadder(orchestratorTier string) string {
	return "default_provider = \"anthropic\"\n" +
		"[tiers.cheap.anthropic]\nmodel = \"cheap-model\"\neffort = \"low\"\n" +
		"[tiers.deep.anthropic]\nmodel = \"deep-model\"\neffort = \"high\"\n" +
		"[personas.build-orchestrator]\ntier = \"" + orchestratorTier + "\"\n" +
		"[personas.workflow-mechanic]\ntier = \"cheap\"\n[personas.release-mechanic]\ntier = \"cheap\"\n"
}

// writeHarnessLadder installs the ladder and the persona manifest under root,
// the core root of the ladder the scheduler loads.
func writeHarnessLadder(t *testing.T, root, ladder string) {
	t.Helper()
	dir := filepath.Join(root, ".lotan", "adapters")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "[persona.pi.build-orchestrator]\n[persona.pi.workflow-mechanic]\n[persona.pi.release-mechanic]\n"
	for name, content := range map[string]string{"adapter.toml": manifest, "tiers.toml": ladder} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func harnessWorld(t *testing.T, kind string, command []string, ladder string) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Harness = kind
		c.Worker.Command = command
		c.Worker.Wrapper = []string{"wrap"}
	}))
	writeHarnessLadder(t, w.S.Config.RepoRoot, ladder)
	return w
}

// TestPaneModelHarnessResolvesFromTheLadder: a Claude pane has no Pi settings
// file; {model} and {effort} are the ladder's provider-local ids for the
// orchestrator persona and run.spawned records them.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build pane model comes from the orchestrator persona
func TestPaneModelHarnessResolvesFromTheLadder(t *testing.T) {
	w := harnessWorld(t, config.WorkerHarnessClaude, []string{"claude", "--model", "{model}", "--effort", "{effort}", "/build {bead}"}, harnessLadder("deep"))
	w.tickOne()

	if got, want := argvTail(w.lastSpawnArgv(), 6), []string{"claude", "--model", "deep-model", "--effort", "high", "/build " + paneModelBead}; !reflect.DeepEqual(got, want) {
		t.Errorf("argv tail = %q, want %q", got, want)
	}
	data := w.spawnedData()
	if data["model"] != "deep-model" || data["effort"] != "high" || data["persona"] != "build-orchestrator" || data["provider"] != events.ProviderAnthropic {
		t.Errorf("run.spawned = %v", data)
	}
}

// TestPaneModelHarnessKeepsTheOrchestratorFloor: an orchestrator on the
// mechanical tier's model is refused for a non-Pi harness exactly as for Pi.
func TestPaneModelHarnessKeepsTheOrchestratorFloor(t *testing.T) {
	w := harnessWorld(t, config.WorkerHarnessCodex, []string{"codex", "exec", "{bead}", "{model}"}, harnessLadder("cheap"))
	report := w.tickOne()

	assertOrchestratorRefused(t, w, report, nil, "[worker] orchestrator_persona", "build-orchestrator", "workflow-mechanic", "cheap-model")
}

// TestPaneModelHarnessCodexPassesModelFlags: the Codex adapter hands the
// resolved model and effort to the CLI as -c overrides before the command.
func TestPaneModelHarnessCodexPassesModelFlags(t *testing.T) {
	w := harnessWorld(t, config.WorkerHarnessCodex, []string{"codex", "exec", "{bead} {effort}"}, harnessLadder("deep"))
	w.tickOne()

	want := []string{"codex", "-c", "model=deep-model", "-c", "model_reasoning_effort=high", "exec", paneModelBead + " high"}
	if got := argvTail(w.lastSpawnArgv(), len(want)); !reflect.DeepEqual(got, want) {
		t.Errorf("argv tail = %q, want %q", got, want)
	}
}

// TestPaneModelHarnessStealthPi: a consumer Pi pane reads
// <RenderedRoot>/.pi/settings.json and is launched with one --skill per
// rendered skill (and no --settings flag, which Pi lacks).
func TestPaneModelHarnessStealthPi(t *testing.T) {
	w := paneModelWorld(t, "")
	rendered := t.TempDir()
	w.S.Roots = &assetroots.Roots{Scope: assetroots.ScopeConsumer, RepoRoot: w.S.Config.RepoRoot, CoreRoot: t.TempDir(), RenderedRoot: rendered}
	writeHarnessFile(t, filepath.Join(rendered, ".pi", "settings.json"), paneModelSettings)
	writeHarnessFile(t, filepath.Join(rendered, ".agents", "skills", "lotan-build", "SKILL.md"), "---\nname: lotan-build\n---\n")
	w.tickOne()

	want := []string{
		"pi", "--skill", filepath.Join(rendered, ".agents", "skills", "lotan-build"),
		"--model", orchestratorTestModel, "/build " + paneModelBead,
	}
	if got := argvTail(w.lastSpawnArgv(), len(want)); !reflect.DeepEqual(got, want) {
		t.Errorf("argv tail = %q, want %q", got, want)
	}
}

func writeHarnessFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPaneModelHarnessStealthPiFallsBackToTheLadder: with no activated
// settings in a stealth repository the Pi pane resolves its route
// (<provider>/<model>) from the ladder under CoreRoot.
func TestPaneModelHarnessStealthPiFallsBackToTheLadder(t *testing.T) {
	w := paneModelWorld(t, "")
	core := t.TempDir()
	writeHarnessLadder(t, core, harnessLadder("deep"))
	w.S.Roots = &assetroots.Roots{Scope: assetroots.ScopeConsumer, RepoRoot: w.S.Config.RepoRoot, CoreRoot: core, RenderedRoot: t.TempDir()}
	w.tickOne()

	if got := w.spawnedData()["model"]; got != "anthropic/deep-model" {
		t.Errorf("model = %v, want anthropic/deep-model", got)
	}
}

// TestPaneModelHarnessConsumerNeverReadsTheCommittedSettings: a consumer
// that still commits a .pi/settings.json binds its orchestrator from the
// rendered settings, else from the ladder under CoreRoot — never from the
// committed file.
func TestPaneModelHarnessConsumerNeverReadsTheCommittedSettings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rendered  bool
		wantModel string
	}{
		{"rendered settings", true, orchestratorTestModel},
		{"no rendered settings", false, "anthropic/deep-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := paneModelWorld(t, "")
			core, rendered := t.TempDir(), t.TempDir()
			writeHarnessLadder(t, core, harnessLadder("deep"))
			committed := strings.Replace(paneModelSettings, orchestratorTestModel, "anthropic/committed-model", 1)
			writeHarnessFile(t, filepath.Join(w.S.Config.RepoRoot, ".pi", "settings.json"), committed)
			if tc.rendered {
				writeHarnessFile(t, filepath.Join(rendered, ".pi", "settings.json"), paneModelSettings)
			}
			w.S.Roots = &assetroots.Roots{Scope: assetroots.ScopeConsumer, RepoRoot: w.S.Config.RepoRoot, CoreRoot: core, RenderedRoot: rendered}
			w.tickOne()

			if got := w.spawnedData()["model"]; got != tc.wantModel {
				t.Errorf("model = %v, want %v", got, tc.wantModel)
			}
		})
	}
}

// TestPaneModelHarnessResearchOnEveryHarness: a Research pane launches on
// every harness, and its {rendered_root}/{persona} placeholders are the
// generic harness's alone.
func TestPaneModelHarnessResearchOnEveryHarness(t *testing.T) {
	for kind, command := range map[string][]string{
		config.WorkerHarnessPi:      {"pi", "/research {bead}"},
		config.WorkerHarnessClaude:  {"claude", "/research {bead}"},
		config.WorkerHarnessCodex:   {"codex", "/research {bead}"},
		config.WorkerHarnessGeneric: {"my-agent", "/research {bead}", "{rendered_root}"},
	} {
		t.Run(kind, func(t *testing.T) {
			w := researchDrainsWorld(t, worldConfig(func(c *config.Config) {
				c.Worker.Harness = kind
				c.Worker.Command = []string{command[0], "/build {bead}"} // spawn requires both bindings
				c.Worker.ResearchCommand = command
			}))
			w.tick()

			if len(w.Zellij.Spawns) != 1 || !w.run(researchBead).IsResearch() {
				t.Fatalf("spawns = %d, research run = %v", len(w.Zellij.Spawns), w.run(researchBead).IsResearch())
			}
			argv := w.Zellij.Spawns[0].Argv
			if !strings.Contains(strings.Join(argv, " "), command[0]+" /research "+researchBead) {
				t.Errorf("argv = %q does not run %s", argv, command[0])
			}
			if kind == config.WorkerHarnessGeneric && argv[len(argv)-1] != w.S.Config.RepoRoot {
				t.Errorf("{rendered_root} = %q, want the checkout %q", argv[len(argv)-1], w.S.Config.RepoRoot)
			}
		})
	}
}

// bedrockLadder binds every persona on provider bedrock only, as an enterprise
// ladder with no anthropic binding does.
func bedrockLadder() string {
	return "default_provider = \"bedrock\"\n" +
		"[tiers.cheap.bedrock]\nmodel = \"cheap-bedrock\"\neffort = \"low\"\n" +
		"[tiers.deep.bedrock]\nmodel = \"deep-bedrock\"\neffort = \"high\"\n" +
		"[personas.build-orchestrator]\ntier = \"deep\"\n" +
		"[personas.workflow-mechanic]\ntier = \"cheap\"\n[personas.release-mechanic]\ntier = \"cheap\"\n"
}

// TestPaneModelHarnessStartsOnTheLadderDefaultProvider: a Claude pane on a
// ladder that binds only bedrock starts there — run.spawned carries provider
// bedrock with the bedrock model and effort, and the argv carries that model.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
// @spec-drift-reviewed: lotan-3ou1
func TestPaneModelHarnessStartsOnTheLadderDefaultProvider(t *testing.T) {
	w := harnessWorld(t, config.WorkerHarnessClaude, []string{"claude", "--model", "{model}", "--effort", "{effort}", "/build {bead}"}, bedrockLadder())
	w.tickOne()

	if got, want := argvTail(w.lastSpawnArgv(), 6), []string{"claude", "--model", "deep-bedrock", "--effort", "high", "/build " + paneModelBead}; !reflect.DeepEqual(got, want) {
		t.Errorf("argv tail = %q, want %q", got, want)
	}
	data := w.spawnedData()
	if data["provider"] != "bedrock" || data["model"] != "deep-bedrock" || data["effort"] != "high" {
		t.Errorf("run.spawned = %v, want provider bedrock, deep-bedrock, high", data)
	}
}

// TestPaneModelHarnessRefusesAnArgvUnsafeLadderModel: a ladder model that
// could read as a flag ("-x") is a configuration refusal, never an argv word.
func TestPaneModelHarnessRefusesAnArgvUnsafeLadderModel(t *testing.T) {
	ladder := strings.Replace(harnessLadder("deep"), "deep-model", "-x", 1)
	w := harnessWorld(t, config.WorkerHarnessClaude, []string{"claude", "--model", "{model}", "/build {bead}"}, ladder)
	report := w.tickOne()

	assertOrchestratorRefused(t, w, report, nil, "[worker] orchestrator_persona", "build-orchestrator", "the persona has no model")
}
