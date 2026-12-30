package adapters

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

// floorTOML builds an adapter.toml whose [persona.pi] table binds each
// persona in models to its route. Every persona gets a description and an
// effort, so the only rule a case can trip is the orchestrator floor.
func floorTOML(models map[string]string) string {
	var b strings.Builder
	b.WriteString("[targets.pi]\nskills = \".agents/skills/{name}/SKILL.md\"\n" +
		"workflows = \".agents/skills/{name}/SKILL.md\"\npersonas = \".agents/agents/{name}.md\"\n\n[descriptions]\n")
	for _, p := range sortedKeys(models) {
		b.WriteString(p + " = \"desc\"\n")
	}
	for _, p := range sortedKeys(models) {
		b.WriteString("\n[persona.pi." + p + "]\neffort = \"low\"\nmodel = \"" + models[p] + "\"\n")
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func floorFixture(manifestRoutes, ladderRoutes map[string]string) map[string]*string {
	var ladder strings.Builder
	ladder.WriteString("default_provider = \"p\"\n")
	over := map[string]*string{ConfigPath: s(floorTOML(manifestRoutes)), ".lotan/personas/alpha.md": nil}
	for _, p := range sortedKeys(ladderRoutes) {
		over[".lotan/personas/"+p+".md"] = s("x")
		fmt.Fprintf(&ladder, "[tiers.%s.p]\nmodel = %q\neffort = \"low\"\n[personas.%s]\ntier = %q\n", p, strings.TrimPrefix(ladderRoutes[p], "p/"), p, p)
	}
	over[defaultTiersPath] = s(ladder.String())
	return over
}

func TestValidateOrchestratorFloorFromLadder(t *testing.T) {
	const (
		mech     = "p/mech-x"
		mechAlt  = "p/mech-y"
		distinct = "p/orch-x"
		other    = "p/orch-y"
	)
	for _, tc := range []struct {
		name    string
		models  map[string]string
		refused bool
		names   []string // substrings a refusal must name
	}{
		{
			name: "refused: bound to the route of workflow-mechanic",
			models: map[string]string{
				"build-orchestrator": mech, "workflow-mechanic": mech, "release-mechanic": mechAlt,
			},
			refused: true,
			names:   []string{"build-orchestrator", "workflow-mechanic", mech},
		},
		{
			name: "refused: bound to the route of release-mechanic",
			models: map[string]string{
				"build-orchestrator": mechAlt, "workflow-mechanic": mech, "release-mechanic": mechAlt,
			},
			refused: true,
			names:   []string{"build-orchestrator", "release-mechanic", mechAlt},
		},
		{
			name: "accepted: a distinct route",
			models: map[string]string{
				"build-orchestrator": distinct, "workflow-mechanic": mech, "release-mechanic": mech,
			},
		},
		{
			// The rule follows the bindings, not a family: mechanical personas
			// rebound to the route an orchestrator would usually hold do not
			// refuse an orchestrator on a different route.
			name: "accepted: mechanical personas rebound, orchestrator distinct",
			models: map[string]string{
				"build-orchestrator": mech, "workflow-mechanic": distinct, "release-mechanic": other,
			},
		},
		{
			name: "accepted: build-orchestrator not bound",
			models: map[string]string{
				"alpha": mech, "workflow-mechanic": mech, "release-mechanic": mech,
			},
		},
		{
			// D4: a mechanical persona with no model is a refusal, not a pass.
			name: "refused: build-orchestrator bound, a mechanical persona unbound",
			models: map[string]string{
				"build-orchestrator": distinct, "workflow-mechanic": mech,
			},
			refused: true,
			names:   []string{"build-orchestrator", "release-mechanic"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := make(map[string]string, len(tc.models))
			for p := range tc.models {
				manifest[p] = mech
				if tc.refused {
					manifest[p] = "p/" + p
				}
			}
			_, err := Render(fixture(floorFixture(manifest, tc.models)))
			if !tc.refused {
				if err != nil {
					t.Fatalf("Render refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Render accepted; want an orchestrator floor refusal")
			}
			for _, n := range tc.names {
				if !strings.Contains(err.Error(), n) {
					t.Errorf("refusal %q does not name %q", err, n)
				}
			}
		})
	}
}

// TestValidateOrchestratorFloorKeepsExistingRefusals checks the floor is
// additive: a file the validator already refused is still refused with the
// earlier error, not the floor's.
func TestValidateOrchestratorFloorKeepsExistingRefusals(t *testing.T) {
	models := map[string]string{"build-orchestrator": "p/x", "workflow-mechanic": "p/x", "release-mechanic": "p/x"}
	cfg := strings.Replace(floorTOML(models), "build-orchestrator = \"desc\"\n", "", 1)
	over := floorFixture(models, models)
	over[ConfigPath] = &cfg
	_, err := Render(fixture(over))
	if err == nil || !strings.Contains(err.Error(), `missing description for persona "build-orchestrator"`) {
		t.Fatalf("err = %v; want the missing-description refusal", err)
	}
}

const floorSettings = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "anthropic/orch"},
      "workflow-mechanic": {"model": "anthropic/mech"},
      "release-mechanic": {"model": "anthropic/mech"},
      "same-as-mech": {"model": "anthropic/mech"},
      "base-only": {"model": "anthropic/base-only"},
      "badmodel": {"model": "anthropic/bad model"}
    },
    "agentOverridesByProvider": {
      "openai-codex": {
        "build-orchestrator": {"model": "openai-codex/orch"},
        "workflow-mechanic": {"model": "openai-codex/mech"},
        "release-mechanic": {"model": "openai-codex/mech-rel"},
        "same-as-mech": {"model": "openai-codex/mech-rel"},
        "base-only": {"thinking": "high"}
      },
      "override-collides": {
        "build-orchestrator": {"model": "anthropic/mech"}
      },
      "override-separates": {
        "same-as-mech": {"model": "x/distinct"}
      },
      "mech-diverges": {
        "workflow-mechanic": {"model": "anthropic/orch"}
      },
      "mech-thinking-only": {
        "workflow-mechanic": {"thinking": "high"},
        "release-mechanic": {"model": "x/mech-rel"}
      },
      "bad-override": {
        "build-orchestrator": {"model": "not a route"}
      }
    }
  }
}`

func TestOrchestratorFloor(t *testing.T) {
	for _, tc := range []struct {
		name, provider, persona string
		wantNil                 bool
		names                   []string
	}{
		{name: "distinct models, anthropic base table", provider: "anthropic", persona: "build-orchestrator", wantNil: true},
		{name: "distinct models, codex provider table", provider: "openai-codex", persona: "build-orchestrator", wantNil: true},
		{name: "distinct models, empty provider reads the base table", provider: "", persona: "build-orchestrator", wantNil: true},
		{
			name: "equal models, anthropic base table", provider: "anthropic", persona: "same-as-mech",
			names: []string{"same-as-mech", "workflow-mechanic", "anthropic/mech"},
		},
		{
			name: "equal models, codex provider table, release-mechanic", provider: "openai-codex", persona: "same-as-mech",
			names: []string{"same-as-mech", "release-mechanic", "openai-codex/mech-rel"},
		},
		{
			// Kills a resolver that reads only agentOverrides: the base entry
			// is distinct, the provider entry collides.
			name: "provider override collides with a mechanical base model", provider: "override-collides", persona: "build-orchestrator",
			names: []string{"build-orchestrator", "workflow-mechanic", "anthropic/mech"},
		},
		{
			// Kills a resolver that reads only agentOverrides: the base entry
			// collides, the provider entry is distinct.
			name: "provider override separates a colliding base model", provider: "override-separates", persona: "same-as-mech", wantNil: true,
		},
		{
			// Kills a resolver that reads the mechanical personas' base entry
			// only: workflow-mechanic's provider entry equals the persona's.
			name: "mechanical provider override collides", provider: "mech-diverges", persona: "build-orchestrator",
			names: []string{"build-orchestrator", "workflow-mechanic", "anthropic/orch"},
		},
		{
			// Rejects a floor-local resolver that replaces a present provider
			// entry wholesale rather than overlaying its keys: workflow-mechanic's
			// provider entry sets only thinking, so its base model must be kept.
			// All resolved models are distinct.
			name: "mechanical thinking-only provider override keeps the base model", provider: "mech-thinking-only", persona: "build-orchestrator", wantNil: true,
		},
		{
			// The same overlay on the persona side: base-only's codex entry sets
			// only thinking, so it resolves to its base model, distinct from both
			// codex mechanical models.
			name: "persona thinking-only provider override keeps the base model", provider: "openai-codex", persona: "base-only", wantNil: true,
		},
		{
			name: "persona with no model for the provider", provider: "anthropic", persona: "unknown",
			names: []string{"unknown", "anthropic"},
		},
		{
			name: "persona with a non-route model", provider: "anthropic", persona: "badmodel",
			names: []string{"badmodel", "anthropic"},
		},
		{
			// A provider entry with a bad model does not fall back to the base
			// model, so the persona is unresolvable on that provider.
			name: "provider override with a bad model does not fall back", provider: "bad-override", persona: "build-orchestrator",
			names: []string{"build-orchestrator", "bad-override"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := OrchestratorFloor([]byte(floorSettings), tc.provider, tc.persona)
			if tc.wantNil {
				if err != nil {
					t.Fatalf("OrchestratorFloor = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("OrchestratorFloor = nil; want a refusal")
			}
			for _, n := range tc.names {
				if !strings.Contains(err.Error(), n) {
					t.Errorf("error %q does not name %q", err, n)
				}
			}
		})
	}
}

func TestOrchestratorFloorUnresolvableMechanical(t *testing.T) {
	for _, tc := range []struct{ provider, missing, settings string }{
		{"anthropic", "workflow-mechanic", `{"subagents":{"agentOverrides":{
			"build-orchestrator":{"model":"anthropic/orch"},
			"release-mechanic":{"model":"anthropic/mech"}}}}`},
		{"anthropic", "release-mechanic", `{"subagents":{"agentOverrides":{
			"build-orchestrator":{"model":"anthropic/orch"},
			"workflow-mechanic":{"model":"anthropic/mech"}}}}`},
		// The codex table overrides release-mechanic with a bad model, which
		// does not fall back to its valid base model.
		{"openai-codex", "release-mechanic", `{"subagents":{"agentOverrides":{
			"build-orchestrator":{"model":"anthropic/orch"},
			"workflow-mechanic":{"model":"anthropic/mech"},
			"release-mechanic":{"model":"anthropic/mech"}},
			"agentOverridesByProvider":{"openai-codex":{"release-mechanic":{"model":42}}}}}`},
	} {
		err := OrchestratorFloor([]byte(tc.settings), tc.provider, "build-orchestrator")
		if err == nil || !strings.Contains(err.Error(), tc.missing) || !strings.Contains(err.Error(), tc.provider) {
			t.Errorf("%s/%s: err = %v; want a refusal naming %q and %q", tc.provider, tc.missing, err, tc.missing, tc.provider)
		}
	}
}

func TestOrchestratorFloorMalformedSettings(t *testing.T) {
	for _, bad := range []string{`{`, `{"subagents":{}} trailing`} {
		if err := OrchestratorFloor([]byte(bad), "anthropic", "build-orchestrator"); err == nil {
			t.Errorf("OrchestratorFloor(%q) = nil; want a parse error", bad)
		}
	}
}

func TestOrchestratorFloorForAgy(t *testing.T) {
	loadAgyLadder := func(t *testing.T, personasTOML, agyTOML string) *tiers.Ladder {
		t.Helper()
		root := t.TempDir()
		write := func(rel, body string) {
			p := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var adapter strings.Builder
		adapter.WriteString("[targets.pi]\npersonas = \".agents/agents/{name}.md\"\n")
		for _, p := range []string{"build-orchestrator", "workflow-mechanic", "release-mechanic"} {
			if strings.Contains(personasTOML, "[personas."+p+"]") {
				adapter.WriteString("[persona.pi." + p + "]\n")
			}
		}
		write(ConfigPath, adapter.String())
		write(tiers.DefaultPath, "default_provider = \"p\"\n[tiers.mechanical.p]\nmodel = \"m-mech\"\neffort = \"low\"\n[tiers.capable.p]\nmodel = \"m-cap\"\neffort = \"high\"\n"+personasTOML)
		write(tiers.AgyDefaultPath, agyTOML)
		l, err := tiers.LoadLayered(tiers.LoadOptions{CoreRoot: root, RepoRoot: root})
		if err != nil {
			t.Fatalf("tiers.LoadLayered: %v", err)
		}
		if err := l.ValidateAgy(); err != nil {
			t.Fatalf("l.ValidateAgy: %v", err)
		}
		return l
	}
	const basePersonas = `
[personas.build-orchestrator]
tier = "capable"
[personas.workflow-mechanic]
tier = "mechanical"
[personas.release-mechanic]
tier = "mechanical"
`
	const agyTOML = `
default_family = "gemini"

[tiers.mechanical.gemini]
model = "gemini-2.5-flash"
effort = "low"

[tiers.mechanical.claude]
model = "claude-haiku-4-5"
effort = "low"

[tiers.capable.gemini]
model = "gemini-2.5-pro"
effort = "high"

[tiers.capable.claude]
model = "claude-sonnet-4-6"
effort = "high"

[research.gemini]
model = "gemini-2.5-pro"
effort = "high"

[research.claude]
model = "claude-sonnet-4-6"
effort = "high"
`
	distinct := loadAgyLadder(t, basePersonas, agyTOML)
	for _, family := range []string{"gemini", "claude"} {
		if err := OrchestratorFloorForAgy(distinct, family, "build-orchestrator"); err != nil {
			t.Errorf("OrchestratorFloorForAgy(%q) = %v; want nil", family, err)
		}
	}

	if err := OrchestratorFloorForAgy(nil, "gemini", "build-orchestrator"); err == nil || !strings.Contains(err.Error(), "build-orchestrator") {
		t.Errorf("OrchestratorFloorForAgy(nil) = %v; want refusal naming build-orchestrator", err)
	}

	for _, tc := range []struct {
		name, personas, family, persona string
		want                            []string
	}{
		{
			name:     "collides with workflow-mechanic on gemini",
			personas: strings.Replace(basePersonas, "[personas.build-orchestrator]\ntier = \"capable\"", "[personas.build-orchestrator]\ntier = \"mechanical\"", 1),
			family:   "gemini",
			persona:  "build-orchestrator",
			want:     []string{"build-orchestrator", "workflow-mechanic", "gemini-2.5-flash", "gemini"},
		},
		{
			name:     "collides with release-mechanic on claude",
			personas: strings.Replace(basePersonas, "[personas.release-mechanic]\ntier = \"mechanical\"", "[personas.release-mechanic]\ntier = \"capable\"", 1),
			family:   "claude",
			persona:  "build-orchestrator",
			want:     []string{"build-orchestrator", "release-mechanic", "claude-sonnet-4-6", "claude"},
		},
		{
			name:     "missing orchestrator binding",
			personas: basePersonas,
			family:   "gemini",
			persona:  "unknown-orch",
			want:     []string{"unknown-orch", "gemini"},
		},
		{
			name:     "missing mechanical persona binding",
			personas: strings.Replace(basePersonas, "[personas.release-mechanic]\ntier = \"mechanical\"", "", 1),
			family:   "gemini",
			persona:  "build-orchestrator",
			want:     []string{"release-mechanic", "build-orchestrator", "gemini"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := OrchestratorFloorForAgy(loadAgyLadder(t, tc.personas, agyTOML), tc.family, tc.persona)
			if err == nil {
				t.Fatal("OrchestratorFloorForAgy = nil; want refusal")
			}
			for _, sub := range tc.want {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing %q", err, sub)
				}
			}
		})
	}
}
