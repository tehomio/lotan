package activation

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

// Both multi-provider profiles match the goldens (key order and positions of
// preserved keys, ensure_ascii escaping with <, > and & left alone, Python's
// number forms, and cross-family author/reviewer routing), and Activate writes
// no .pi/settings.same-family.json.
// @spec-ref: openspec/specs/lotan/tiers/spec.md#The shipped default ladder reproduces the existing bindings
func TestActivateMatchesGoldens(t *testing.T) {
	for _, profile := range []string{"claude", "codex"} {
		t.Run(profile, func(t *testing.T) {
			root := fixtureRoot(t)
			res, err := Activate(root, profile)
			if err != nil {
				t.Fatalf("Activate: %v", err)
			}
			got, err := os.ReadFile(res.Settings)
			if err != nil {
				t.Fatal(err)
			}
			golden := profile + ".settings.golden"
			want, err := os.ReadFile(filepath.Join("testdata", golden))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from testdata/%s\n got:\n%s", res.Settings, golden, got)
			}
			if _, err := os.Stat(filepath.Join(root, ".pi", "settings.same-family.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("same-family settings written unexpectedly: %v", err)
			}
		})
	}
}

func anthropicOnlyTiers(orchestratorTier string) string {
	var kept []string
	skip := false
	for _, line := range strings.Split(fixtureTiers, "\n") {
		if strings.HasPrefix(line, "[") {
			skip = strings.HasSuffix(line, ".openai-codex]")
		}
		if !skip {
			kept = append(kept, line)
		}
	}
	out := strings.Join(kept, "\n")
	if orchestratorTier != "" {
		out = strings.Replace(out, "[personas.build-orchestrator]\ntier = \"capable\"\neffort = \"medium\"", "[personas.build-orchestrator]\ntier = \""+orchestratorTier+"\"", 1)
	}
	return out
}

func TestActivateSingleProvider(t *testing.T) {
	t.Run("anthropic routes all personas and account mirrors without codex", func(t *testing.T) {
		root := fixtureRoot(t)
		writeFile(t, root, tiers.DefaultPath, anthropicOnlyTiers(""))
		res, err := Activate(root, "claude")
		if err != nil {
			t.Fatalf("Activate: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, ".pi", "settings.same-family.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("same-family settings written unexpectedly: %v", err)
		}
		data, err := os.ReadFile(res.Settings)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Subagents struct {
				AgentOverrides           map[string]map[string]string            `json:"agentOverrides"`
				AgentOverridesByProvider map[string]map[string]map[string]string `json:"agentOverridesByProvider"`
				ModelScope               struct {
					Agents map[string]struct {
						Allow []string `json:"allow"`
					} `json:"agents"`
				} `json:"modelScope"`
			} `json:"subagents"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if _, hasCodex := doc.Subagents.AgentOverridesByProvider["openai-codex"]; hasCodex {
			t.Fatalf("agentOverridesByProvider unexpectedly contains openai-codex")
		}
		if got := doc.Subagents.AgentOverridesByProvider["anthropic"]["review-sdet"]; got["model"] != "anthropic/claude-sonnet-5-5" || got["thinking"] != "medium" {
			t.Errorf("anthropic reviewer = %v, want anthropic/claude-sonnet-5-5 (medium)", got)
		}
		if got := doc.Subagents.AgentOverridesByProvider["anthropic-account-7"]["review-sdet"]; got["model"] != "anthropic-account-7/claude-sonnet-5-5" || got["thinking"] != "medium" {
			t.Errorf("account-7 reviewer = %v, want anthropic-account-7/claude-sonnet-5-5 (medium)", got)
		}
		for _, r := range doc.Subagents.ModelScope.Agents["review-sdet"].Allow {
			if strings.HasPrefix(r, "openai-codex/") {
				t.Errorf("modelScope unexpectedly contains %q", r)
			}
		}
	})

	t.Run("non-anthropic single provider omits account mirrors", func(t *testing.T) {
		ladder := stubLadder{"solo": {Tier: "t", Bindings: map[string]tiers.Binding{
			"custom": {Model: "m-1", Effort: "medium"},
		}}}
		settings, err := Render(Inputs{
			Ladder:      ladder,
			AdapterTOML: []byte("[roles]\nsolo = \"review\"\n"),
			Profile:     []byte(`{"defaultProvider": "custom", "defaultModel": "m-1"}`),
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		o := decodeOverrides(t, settings)
		if len(o.Subagents.AgentOverridesByProvider) != 1 {
			t.Fatalf("providers = %v, want only custom", o.Subagents.AgentOverridesByProvider)
		}
		if got := o.Subagents.AgentOverridesByProvider["custom"]["solo"]["model"]; got != "custom/m-1" {
			t.Errorf("custom solo model = %q, want custom/m-1", got)
		}
	})
}

// A second activation over the first one's output is stable, and a checkout
// with no settings file gets one.
func TestActivateWithoutExistingSettings(t *testing.T) {
	root := fixtureRoot(t)
	if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
		t.Fatal(err)
	}
	res, err := Activate(root, "claude")
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	first, _ := os.ReadFile(res.Settings)
	if !bytes.HasPrefix(first, []byte("{\n  \"defaultProvider\": \"anthropic\",\n  \"defaultModel\": \"claude-opus-5-5\",\n  \"subagents\": {\n    \"agentOverrides\": {")) {
		t.Fatalf("fresh settings start:\n%s", first)
	}
	if _, err := Activate(root, "claude"); err != nil {
		t.Fatalf("second Activate: %v", err)
	}
	second, _ := os.ReadFile(res.Settings)
	if !bytes.Equal(first, second) {
		t.Fatal("re-activation changed settings.json")
	}
}

// overrides decodes subagents.agentOverrides and agentOverridesByProvider.
type overrides struct {
	Subagents struct {
		AgentOverrides           map[string]map[string]string
		AgentOverridesByProvider map[string]map[string]map[string]string
	}
}

func decodeOverrides(t *testing.T, data []byte) overrides {
	t.Helper()
	var o overrides
	if err := json.Unmarshal(data, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

// Each entry carries the effort of its own provider's binding: the goldens
// cannot show this because the script has one effort per persona.
func TestRenderEffortFollowsEntryProvider(t *testing.T) {
	const over = `
[personas.review-sdet.providers.openai-codex]
model = "gpt-6.1-terra"
effort = "xhigh"
[personas.principal-architect.providers.openai-codex]
model = "gpt-6.2-astra"
effort = "minimal"
`
	ladder, err := tiers.Parse([]byte(fixtureAdapter), []byte(fixtureTiers), []byte(over))
	if err != nil {
		t.Fatal(err)
	}
	settings, err := Render(Inputs{Ladder: ladder, AdapterTOML: []byte(fixtureAdapter), Profile: []byte(fixtureCodexProfile)})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	o := decodeOverrides(t, settings)
	for _, c := range []struct {
		name, got, effort string
	}{
		{"agentOverrides author", o.Subagents.AgentOverrides["principal-architect"]["thinking"], "minimal"},
		{"anthropic reviewer", o.Subagents.AgentOverridesByProvider["anthropic"]["review-sdet"]["thinking"], "xhigh"},
		{"account reviewer", o.Subagents.AgentOverridesByProvider["anthropic-account-7"]["review-sdet"]["thinking"], "xhigh"},
		{"codex reviewer", o.Subagents.AgentOverridesByProvider["openai-codex"]["review-sdet"]["thinking"], "medium"},
		{"anthropic author", o.Subagents.AgentOverridesByProvider["anthropic"]["principal-architect"]["thinking"], "max"},
		{"codex author", o.Subagents.AgentOverridesByProvider["openai-codex"]["principal-architect"]["thinking"], "minimal"},
	} {
		if c.got != c.effort {
			t.Errorf("%s: thinking = %q, want %q", c.name, c.got, c.effort)
		}
	}
}

func TestActivateUsesOverlayRoleAndEffectiveTier(t *testing.T) {
	root := fixtureRoot(t)
	writeFile(t, root, ".agents/overlay/overlay.toml", `[personas.repo-author]
role = 'author'
tier = 'efficient'
[personas.repo-reviewer]
role = 'review'
tier = 'repo-tier'
`)
	for _, name := range []string{"repo-author", "repo-reviewer"} {
		writeFile(t, root, ".agents/overlay/personas/"+name+".md", "# Repo persona\n")
	}
	writeFile(t, root, tiers.OverridePath, `[tiers.repo-tier.anthropic]
model = 'claude-repo'
effort = 'medium'
[tiers.repo-tier.openai-codex]
model = 'gpt-repo'
effort = 'xhigh'
`)
	result, err := Activate(root, "claude")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(result.Settings)
	if err != nil {
		t.Fatal(err)
	}
	o := decodeOverrides(t, data).Subagents
	if got := o.AgentOverrides["repo-reviewer"]; got["model"] != "anthropic/claude-repo" || got["thinking"] != "medium" {
		t.Errorf("%s: profile reviewer = %v", result.Settings, got)
	}
	account := o.AgentOverridesByProvider["anthropic-account-7"]
	if got := account["repo-author"]; got["model"] != "anthropic-account-7/claude-haiku-5-5" || got["thinking"] != "low" {
		t.Errorf("%s: account author = %v", result.Settings, got)
	}
	if got := account["repo-reviewer"]; got["model"] != "openai-codex/gpt-repo" || got["thinking"] != "xhigh" {
		t.Errorf("%s: account reviewer = %v, want openai-codex/gpt-repo (xhigh)", result.Settings, got)
	}
	// A role in core cannot configure an overlay persona or bypass validation.
	writeFile(t, root, tiers.AdapterPath, fixtureAdapter+"repo-reviewer = 'author'\n")
	if _, err := Activate(root, "claude"); err == nil || !strings.Contains(err.Error(), `roles for unknown personas ["repo-reviewer"]`) {
		t.Fatalf("Activate with overlay persona in core roles = %v", err)
	}
}

func TestActivateOverlayWithoutCorePersonas(t *testing.T) {
	root := fixtureRoot(t)
	writeFile(t, root, tiers.AdapterPath, "[targets.pi]\npersonas = '.pi/agents/{name}.md'\n")
	coreTiers, _, _ := strings.Cut(fixtureTiers, "[personas.")
	writeFile(t, root, tiers.DefaultPath, coreTiers)
	writeFile(t, root, ".agents/overlay/personas/local.md", "# Local persona\n")
	writeFile(t, root, ".agents/overlay/overlay.toml", "[personas.local]\nrole = 'review'\ntier = 'efficient'\n")
	res, err := Activate(root, "claude")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(res.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeOverrides(t, data).Subagents.AgentOverridesByProvider["anthropic"]["local"]["model"]; got != "openai-codex/gpt-6-luna" {
		t.Errorf("local reviewer = %q", got)
	}
}

// stubLadder is a ladder whose bindings a loaded ladder cannot hold: an
// empty effort, or dynamic provider list.
type stubLadder map[string]tiers.Persona

func (s stubLadder) PersonaNames() []string { return []string{"solo"} }
func (s stubLadder) Persona(name string) (tiers.Persona, bool) {
	p, ok := s[name]
	return p, ok
}
func (s stubLadder) Providers() []string {
	var out []string
	for _, p := range s {
		for pv := range p.Bindings {
			out = append(out, pv)
		}
	}
	return out
}

func TestRenderOmitsThinkingWhenEffortEmpty(t *testing.T) {
	ladder := stubLadder{"solo": {Tier: "t", Bindings: map[string]tiers.Binding{
		"anthropic":    {Model: "claude-x"},
		"openai-codex": {Model: "gpt-x"},
	}}}
	settings, err := Render(Inputs{
		Ladder:      ladder,
		AdapterTOML: []byte("[roles]\nsolo = \"author\"\n"),
		Profile:     []byte(`{"defaultProvider": "anthropic", "defaultModel": "claude-x"}`),
		Settings:    []byte(`{"z": "\u00e9<&>", "subagents": {"keep": 1}, "a": 2}`),
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if bytes.Contains(settings, []byte("thinking")) {
		t.Fatalf("thinking present for an empty effort:\n%s", settings)
	}
	const wantStart = "{\n  \"z\": \"\\u00e9<&>\",\n  \"subagents\": {\n    \"keep\": 1,\n    \"agentOverrides\": {\n      \"solo\": {\n        \"model\": \"anthropic/claude-x\"\n      }\n    },"
	if !strings.HasPrefix(string(settings), wantStart) {
		t.Fatalf("settings start:\n%s\nwant prefix:\n%s", settings, wantStart)
	}
	if !strings.HasSuffix(string(settings), "  },\n  \"a\": 2,\n  \"defaultProvider\": \"anthropic\",\n  \"defaultModel\": \"claude-x\"\n}\n") {
		t.Fatalf("settings end:\n%s", settings)
	}
}

func TestPyFloatRepr(t *testing.T) {
	for in, want := range map[string]string{
		"1.50": "1.5", "0.00001": "1e-05", "0.0001": "0.0001", "1E21": "1e+21",
		"1e15": "1000000000000000.0", "1e16": "1e+16", "-0.0": "-0.0", "123.456e2": "12345.6",
		"1e400": "Infinity", "-1e400": "-Infinity", "-0": "0", "12345678901234567890": "12345678901234567890",
	} {
		got, err := pyNumber(json.Number(in))
		if err != nil || got != want {
			t.Errorf("pyNumber(%s) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// Every refusal leaves the existing settings untouched and writes no
// same-family file.
func TestActivateRefusalsWriteNothing(t *testing.T) {
	for _, c := range []struct {
		name    string
		profile string
		mutate  func(t *testing.T, root string)
		want    string
		ladder  bool // the error is tiers.Load's, returned unchanged
	}{
		{name: "unknown profile", profile: "gemini", want: `unknown profile "gemini"`},
		{name: "empty profile", profile: "", want: `profile name ""`},
		{name: "path-like profile", profile: "../persona-profiles/claude", want: "must name a file directly"},
		{name: "nested profile", profile: "sub/claude", want: "must name a file directly"},
		{name: "untiered persona", profile: "claude", ladder: true, want: `persona "stranger" has no tier assignment`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.AdapterPath, fixtureAdapter+"\n[persona.pi.stranger]\n")
			}},
		{name: "missing tiers.toml", profile: "claude", ladder: true, want: "missing default layer",
			mutate: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, filepath.FromSlash(tiers.DefaultPath))); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "provider unbound", profile: "claude", want: `defaultProvider "openrouter" is bound by no tier`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, ProfileDir+"/claude.json", `{"defaultProvider": "openrouter", "defaultModel": "m"}`)
			}},
		{name: "missing default model", profile: "claude", want: "defaultModel must be a non-empty string",
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, ProfileDir+"/claude.json", `{"defaultProvider": "anthropic", "defaultModel": ""}`)
			}},
		{name: "persona missing provider binding", profile: "claude", ladder: true,
			want: `persona "build-orchestrator" (tier "capable") has no binding for provider "openai-codex"`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.DefaultPath, strings.Replace(fixtureTiers, "[tiers.capable.openai-codex]\nmodel = \"gpt-6.2-sol\"\neffort = \"high\"\n", "", 1))
			}},
		{name: "bad role", profile: "claude", want: `role for persona "review-sdet" must be "author" or "review", got reviewer`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.AdapterPath, strings.Replace(fixtureAdapter, `review-sdet = "review"`, `review-sdet = "reviewer"`, 1))
			}},
		{name: "missing role", profile: "claude", want: `missing role for persona "review-sdet"`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.AdapterPath, strings.Replace(fixtureAdapter, `review-sdet = "review"`, "", 1))
			}},
		{name: "role for unknown persona", profile: "claude", want: `roles for unknown personas ["ghost"]`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.AdapterPath, fixtureAdapter+"ghost = \"author\"\n")
			}},
		{name: "no roles table", profile: "claude", want: "must declare a [roles] table",
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.AdapterPath, fixtureAdapter[:strings.Index(fixtureAdapter, "[roles]")])
			}},
		{name: "settings not an object", profile: "claude", want: "must contain a JSON object",
			mutate: func(t *testing.T, root string) { writeFile(t, root, SettingsPath, "[]\n") }},
		{name: "settings subagents not an object", profile: "claude", want: "subagents must be an object",
			mutate: func(t *testing.T, root string) { writeFile(t, root, SettingsPath, `{"subagents": []}`) }},
		{name: "floor violation", profile: "claude",
			want: `persona "build-orchestrator" shares model "openai-codex/gpt-6-luna" with mechanical persona "workflow-mechanic"`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.OverridePath, "[personas.build-orchestrator.providers.openai-codex]\nmodel = \"gpt-6-luna\"\neffort = \"low\"\n")
			}},
		{name: "single-provider floor violation", profile: "claude",
			want: `persona "build-orchestrator" shares model "anthropic/claude-haiku-5-5" with mechanical persona "workflow-mechanic"`,
			mutate: func(t *testing.T, root string) {
				writeFile(t, root, tiers.DefaultPath, anthropicOnlyTiers("efficient"))
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := fixtureRoot(t)
			if c.mutate != nil {
				c.mutate(t, root)
			}
			before, readErr := os.ReadFile(filepath.Join(root, SettingsPath))
			_, err := Activate(root, c.profile)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Activate = %v, want error containing %q", err, c.want)
			}
			if c.ladder {
				if _, loadErr := tiers.Load(root); loadErr == nil || loadErr.Error() != err.Error() {
					t.Fatalf("ladder refusal %q is not tiers.Load's %v", err, loadErr)
				}
			}
			after, afterErr := os.ReadFile(filepath.Join(root, SettingsPath))
			if (readErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
				t.Fatal("settings.json changed on refusal")
			}
			if _, err := os.Stat(filepath.Join(root, ".pi", "settings.same-family.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("same-family settings written on refusal: %v", err)
			}
			entries, _ := os.ReadDir(filepath.Join(root, ".pi"))
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".tmp") {
					t.Fatalf("temporary file %s left behind", e.Name())
				}
			}
		})
	}
}

// A ladder binding google-ai-ultra alongside anthropic and openai-codex gets a
// reviewer binding per bound provider and a strict, route-exact modelScope
// entry for every native reviewer agent, so the Lotan extension's runtime
// agents pass strict model scoping.
func TestRenderMultiProviderReviewerBindings(t *testing.T) {
	const ultra = `
[tiers.balanced.google-ai-ultra]
model = "gemini-4-neon"
effort = "medium"
[tiers.frontier.google-ai-ultra]
model = "gemini-4-neon"
effort = "xhigh"
[tiers.capable.google-ai-ultra]
model = "gemini-4-neon"
effort = "high"
[tiers.efficient.google-ai-ultra]
model = "gemini-4-hydrogen"
effort = "low"
`
	ladder, err := tiers.Parse([]byte(fixtureAdapter), []byte(fixtureTiers+ultra), nil)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := Render(Inputs{Ladder: ladder, AdapterTOML: []byte(fixtureAdapter), Profile: []byte(fixtureClaudeProfile)})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var doc struct {
		Subagents struct {
			ReviewerBindings map[string]map[string]map[string]string
			ModelScope       struct {
				Agents map[string]struct{ Allow []string }
			}
		}
	}
	if err := json.Unmarshal(settings, &doc); err != nil {
		t.Fatal(err)
	}
	sub := doc.Subagents

	bindings := sub.ReviewerBindings["review-sdet"]
	want := map[string][2]string{
		"anthropic":       {"anthropic/claude-sonnet-5-5", "medium"},
		"openai-codex":    {"openai-codex/gpt-6.1-terra", "medium"},
		"google-ai-ultra": {"google-ai-ultra/gemini-4-neon", "medium"},
	}
	if len(bindings) != len(want) {
		t.Errorf("reviewer providers = %v, want %d providers", bindings, len(want))
	}
	for pv, w := range want {
		if got := bindings[pv]; got["model"] != w[0] || got["thinking"] != w[1] {
			t.Errorf("reviewerBindings[review-sdet][%s] = %v, want %s (%s)", pv, got, w[0], w[1])
		}
	}

	ultraScope, ok := sub.ModelScope.Agents["shachar-review-google-ai-ultra-review-sdet"]
	if !ok || len(ultraScope.Allow) != 1 || ultraScope.Allow[0] != "google-ai-ultra/gemini-4-neon" {
		t.Errorf("google-ai-ultra reviewer scope = %v, want exactly google-ai-ultra/gemini-4-neon", ultraScope.Allow)
	}
}

// A video-producer assigned below its capable floor is refused by Render
// before any settings are produced; at capable it renders.
// @spec-ref: openspec/specs/lotan/tiers/spec.md#Video-producer persona enforces a minimum capable tier floor
func TestRenderRefusesVideoProducerBelowTierFloor(t *testing.T) {
	adapter := fixtureAdapter + "video-producer = 'author'\n\n[persona.pi.video-producer]\n"
	for tier, wantErr := range map[string]bool{"capable": false, "balanced": true} {
		over := "[personas.video-producer]\ntier = \"" + tier + "\"\n"
		ladder, err := tiers.Parse([]byte(adapter), []byte(fixtureTiers), []byte(over))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Render(Inputs{Ladder: ladder, AdapterTOML: []byte(adapter), Profile: []byte(fixtureClaudeProfile)})
		if !wantErr {
			if err != nil {
				t.Errorf("tier %s: Render = %v; want nil", tier, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "video-producer") || !strings.Contains(err.Error(), `minimum tier "capable"`) {
			t.Errorf("tier %s: Render = %v; want a video-producer floor refusal", tier, err)
		}
	}
}
