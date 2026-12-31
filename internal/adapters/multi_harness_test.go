package adapters

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

// multiHarnessFixture is a payload whose persona alpha withholds edit and a
// Pi-only tool.
func multiHarnessFixture() map[string]*string {
	cfg := baseTOML + "excludeTools = \"edit, bg_run_pi_attested\"\n"
	return map[string]*string{ConfigPath: &cfg}
}

func TestHarnessRenderClaudeAndCodexAssets(t *testing.T) {
	rendered, err := Render(fixture(multiHarnessFixture()))
	if err != nil {
		t.Fatal(err)
	}
	derived, err := RenderHarnesses(rendered, "pi", HarnessClaude, HarnessCodex, HarnessClaude)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range derived {
		got[e.Path] = string(e.Content)
	}
	for _, want := range []string{
		".claude/agents/alpha.md", ".claude/skills/s1/SKILL.md", ".claude/skills/w1/SKILL.md",
		".codex/skills/s1/SKILL.md", ".codex/skills/w1/SKILL.md",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s; have %v", want, len(got))
		}
	}
	if len(got) != 5 {
		t.Errorf("derived %d entries, want 5 (no codex persona, no duplicate claude): %v", len(got), got)
	}
	agent := got[".claude/agents/alpha.md"]
	for _, want := range []string{"name: \"alpha\"\n", "description: \"desc\"\n", "model: \"cheap-model\"\n", "disallowedTools: Edit, MultiEdit, NotebookEdit\n", GeneratedMarker} {
		if !strings.Contains(agent, want) {
			t.Errorf("claude agent lacks %q:\n%s", want, agent)
		}
	}
	for _, unwanted := range []string{"thinking:", "excludeTools", "bg_run"} {
		if strings.Contains(agent, unwanted) {
			t.Errorf("claude agent keeps Pi-only %q:\n%s", unwanted, agent)
		}
	}
	if got[".codex/skills/s1/SKILL.md"] != got[".claude/skills/s1/SKILL.md"] {
		t.Error("codex and claude skill bodies differ")
	}
}

func TestHarnessRenderRefusesUnknownHarness(t *testing.T) {
	if _, err := RenderHarnesses(nil, "emacs"); err == nil {
		t.Fatal("RenderHarnesses accepted an unknown harness")
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
// @spec-drift-reviewed: lotan-3ou1
func TestHarnessRenderAgyDerivesNothing(t *testing.T) {
	rendered, err := Render(fixture(multiHarnessFixture()))
	if err != nil {
		t.Fatal(err)
	}
	derived, err := RenderHarnesses(rendered, "agy")
	if err != nil || len(derived) != 0 {
		t.Fatalf("RenderHarnesses(agy) = %v, %v; want no entries and no error", derived, err)
	}
}

func TestHarnessOrchestratorFloorForLadder(t *testing.T) {
	ladder := func(orchestratorTier string) *tiers.Ladder {
		l, err := tiers.Parse(
			[]byte("[persona.pi.build-orchestrator]\n[persona.pi.workflow-mechanic]\n[persona.pi.release-mechanic]\n"),
			[]byte("default_provider = \"p\"\n[tiers.cheap.p]\nmodel = \"cheap\"\neffort = \"low\"\n[tiers.deep.p]\nmodel = \"deep\"\neffort = \"high\"\n"+
				"[personas.build-orchestrator]\ntier = \""+orchestratorTier+"\"\n[personas.workflow-mechanic]\ntier = \"cheap\"\n[personas.release-mechanic]\ntier = \"cheap\"\n"),
			nil)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	if err := OrchestratorFloorFor(ladder("deep"), "p", "build-orchestrator"); err != nil {
		t.Errorf("distinct tiers: %v", err)
	}
	if err := OrchestratorFloorFor(ladder("cheap"), "p", "build-orchestrator"); err == nil || !strings.Contains(err.Error(), "shares model") {
		t.Errorf("shared tier: %v", err)
	}
	if err := OrchestratorFloorFor(ladder("deep"), "other", "build-orchestrator"); err == nil || !strings.Contains(err.Error(), `provider "other"`) {
		t.Errorf("unbound provider: %v", err)
	}
}
