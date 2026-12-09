package activation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

// The synthetic checkout every test activates. The goldens under testdata
// are the real output of .config/mise/scripts/select_persona_profile.py
// activate over these exact files: fixtureAdapter's [persona.pi.*] model and
// effort equal each persona's anthropic binding in fixtureTiers, and each
// tier's openai-codex model is the script's CODEX_TIER_PAIRING counterpart
// with the same effort, so the script's one-effort-per-persona output and
// the ladder's per-provider efforts agree. Render itself ignores the
// [persona.pi.*] model and effort.
const fixtureAdapter = `[targets.pi]
personas = ".agents/agents/{name}.md"

[persona.pi.build-orchestrator]
model = "anthropic/claude-opus-5-5"
effort = "medium"

[persona.pi.principal-architect]
model = "anthropic/claude-fable-5-2"
effort = "max"

[persona.pi.release-mechanic]
model = "anthropic/claude-haiku-5-5"
effort = "low"

[persona.pi.review-sdet]
model = "anthropic/claude-sonnet-5-5"
effort = "medium"

[persona.pi.workflow-mechanic]
model = "anthropic/claude-haiku-5-5"
effort = "low"

[roles]
build-orchestrator = "author"
principal-architect = "author"
release-mechanic = "author"
review-sdet = "review"
workflow-mechanic = "author"
`

const fixtureTiers = `default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "claude-fable-5-2"
effort = "max"
[tiers.frontier.openai-codex]
model = "gpt-6.2-astra"
effort = "max"

[tiers.capable.anthropic]
model = "claude-opus-5-5"
effort = "high"
[tiers.capable.openai-codex]
model = "gpt-6.2-sol"
effort = "high"

[tiers.balanced.anthropic]
model = "claude-sonnet-5-5"
effort = "high"
[tiers.balanced.openai-codex]
model = "gpt-6.1-terra"
effort = "high"

[tiers.efficient.anthropic]
model = "claude-haiku-5-5"
effort = "low"
[tiers.efficient.openai-codex]
model = "gpt-6-luna"
effort = "low"

[personas.build-orchestrator]
tier = "capable"
effort = "medium"
[personas.principal-architect]
tier = "frontier"
[personas.release-mechanic]
tier = "efficient"
[personas.review-sdet]
tier = "balanced"
effort = "medium"
[personas.workflow-mechanic]
tier = "efficient"
`

// The profiles are in today's stage-1 shape, which the script requires;
// Render reads only defaultProvider and defaultModel.
const fixtureClaudeProfile = `{
  "defaultProvider": "anthropic",
  "defaultModel": "claude-opus-5-5",
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "anthropic/claude-opus-5-5"},
      "principal-architect": {"model": "anthropic/claude-fable-5-2"},
      "release-mechanic": {"model": "anthropic/claude-haiku-5-5"},
      "review-sdet": {"model": "anthropic/claude-sonnet-5-5"},
      "workflow-mechanic": {"model": "anthropic/claude-haiku-5-5"}
    }
  }
}
`

const fixtureCodexProfile = `{
  "defaultProvider": "openai-codex",
  "defaultModel": "gpt-6.2-sol",
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "openai-codex/gpt-6.2-sol"},
      "principal-architect": {"model": "openai-codex/gpt-6.2-astra"},
      "release-mechanic": {"model": "openai-codex/gpt-6-luna"},
      "review-sdet": {"model": "openai-codex/gpt-6.1-terra"},
      "workflow-mechanic": {"model": "openai-codex/gpt-6-luna"}
    }
  }
}
`

// fixtureSettings is the pre-existing settings file: preserved keys before
// and after the ones activation sets, a non-ASCII key and value holding
// <, > and &, control characters, an astral character, and numbers Python
// re-emits in its own form. Its subagents already holds modelScope first and
// an extra key, so the golden pins that an existing key keeps its position.
const fixtureSettings = `{
  "theme": "dark",
  "naïve <&> ключ": "日本 <b>&amp;</b> \"q\" \\ \u0001\t🎉",
  "defaultModel": "stale-model",
  "subagents": {
    "modelScope": {"stale": true},
    "maxDepth": 2,
    "agentOverrides": {"gone": {"model": "x/y"}}
  },
  "packages": [],
  "nested": {"empty": {}, "list": [1, "two", null, false, -0]},
  "ratio": 1.50,
  "tiny": 0.00001,
  "big": 12345678901234567890,
  "exp": 1E21,
  "lastKey": true
}
`

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeFixture lays out the synthetic checkout under root.
func writeFixture(t *testing.T, root string) {
	t.Helper()
	writeFile(t, root, tiers.AdapterPath, fixtureAdapter)
	writeFile(t, root, tiers.DefaultPath, fixtureTiers)
	writeFile(t, root, ProfileDir+"/claude.json", fixtureClaudeProfile)
	writeFile(t, root, ProfileDir+"/codex.json", fixtureCodexProfile)
	writeFile(t, root, SettingsPath, fixtureSettings)
}

// fixtureRoot returns a fresh synthetic checkout.
func fixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, root)
	return root
}
