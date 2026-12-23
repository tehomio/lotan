package harness_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/tiers"
)

var stealthRoots = assetroots.Roots{Stealth: true, CoreRoot: "/home/u/.lotan/user-assets", RenderedRoot: "/home/u/.lotan/repos/k/rendered"}

func adapter(t *testing.T, kind string) harness.Adapter {
	t.Helper()
	a, err := harness.For(kind)
	if err != nil {
		t.Fatalf("For(%q): %v", kind, err)
	}
	return a
}

func TestHarnessForRefusesAnUnknownHarness(t *testing.T) {
	if _, err := harness.For("bogus"); err == nil {
		t.Error("For(bogus) returned no error")
	}
}

// TestHarnessPiStealthMountsTheRenderedSkills: a stealth Pi launch points Pi
// at <rendered>/.agents/skills and passes no --settings (Pi has no such flag).
func TestHarnessPiStealthMountsTheRenderedSkills(t *testing.T) {
	lc := harness.LaunchContext{Fields: map[string]string{"bead": "b-1"}, Roots: stealthRoots}
	argv, _, err := adapter(t, "pi").BuildLaunch([]string{"pi", "{bead}"}, lc)
	want := []string{"pi", "--skill", stealthRoots.RenderedRoot + "/.agents/skills", "b-1"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("stealth launch = %v, %v; want %v", argv, err, want)
	}
}

func TestHarnessClaudeMapsEnterpriseProviders(t *testing.T) {
	getenv := func(k string) string { return map[string]string{"PROXY_TOKEN": "tok", "AWS_PROFILE": "corp"}[k] }
	for _, tc := range []struct {
		name string
		pc   tiers.ProviderConfig
		want map[string]string
	}{
		{"bedrock", tiers.ProviderConfig{Backend: "bedrock", Region: "us-east-1", AuthEnv: []string{"AWS_PROFILE"}},
			map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_REGION": "us-east-1", "ANTHROPIC_MODEL": "m", "AWS_PROFILE": "corp"}},
		{"vertex", tiers.ProviderConfig{Backend: "vertex", Region: "r1", Project: "p1"},
			map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "r1", "ANTHROPIC_VERTEX_PROJECT_ID": "p1", "ANTHROPIC_MODEL": "m"}},
		{"proxy", tiers.ProviderConfig{Backend: "anthropic-compat", BaseURL: "https://gw.example", APIKeyEnv: "PROXY_TOKEN", Headers: map[string]string{"X-B": "2", "X-A": "1"}},
			map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example", "ANTHROPIC_AUTH_TOKEN": "tok", "ANTHROPIC_CUSTOM_HEADERS": "X-A: 1\nX-B: 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc := tc.pc
			env, err := harness.LaunchEnv("claude", harness.LaunchContext{Model: "m", ProviderConfig: &pc, Getenv: getenv})
			if err != nil || !reflect.DeepEqual(env, tc.want) {
				t.Errorf("env = %v, %v; want %v", env, err, tc.want)
			}
		})
	}
	pc := tiers.ProviderConfig{Backend: "azure-openai", BaseURL: "https://x.openai.azure.com", Deployment: "d"}
	if _, err := harness.LaunchEnv("claude", harness.LaunchContext{ProviderConfig: &pc}); err == nil {
		t.Error("claude accepted an azure-openai provider")
	}
}

// TestHarnessPiAndCodexProviderEnv: Pi maps Bedrock and Vertex to the bare
// cloud variables (no Claude mode switch); Codex cannot reach either.
func TestHarnessPiAndCodexProviderEnv(t *testing.T) {
	bedrock := tiers.ProviderConfig{Backend: "bedrock", Region: "us-east-1"}
	vertex := tiers.ProviderConfig{Backend: "vertex", Region: "r1", Project: "p1"}
	for _, tc := range []struct {
		pc   tiers.ProviderConfig
		want map[string]string
	}{
		{bedrock, map[string]string{"AWS_REGION": "us-east-1"}},
		{vertex, map[string]string{"CLOUD_ML_REGION": "r1", "ANTHROPIC_VERTEX_PROJECT_ID": "p1", "GOOGLE_CLOUD_PROJECT": "p1"}},
	} {
		pc := tc.pc
		env, err := harness.LaunchEnv("pi", harness.LaunchContext{Model: "m", ProviderConfig: &pc})
		if err != nil || !reflect.DeepEqual(env, tc.want) {
			t.Errorf("pi %s env = %v, %v; want %v", pc.Backend, env, err, tc.want)
		}
		if _, err := harness.LaunchEnv("codex", harness.LaunchContext{ProviderConfig: &pc}); err == nil {
			t.Errorf("codex accepted a %s provider", pc.Backend)
		}
	}
}

func TestHarnessClaudeStealthAddsRenderedDir(t *testing.T) {
	argv, _, err := adapter(t, "claude").BuildLaunch([]string{"claude", "-p", "{bead}"}, harness.LaunchContext{Fields: map[string]string{"bead": "b"}, Roots: stealthRoots})
	want := []string{"claude", "--add-dir", stealthRoots.RenderedRoot + "/.claude", "-p", "b"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %v, %v; want %v", argv, err, want)
	}
}

func TestHarnessCodexPassesModelAndAzureEnv(t *testing.T) {
	pc := tiers.ProviderConfig{Backend: "azure-openai", BaseURL: "https://x.openai.azure.com", Deployment: "d", APIVersion: "2025-01-01", APIKeyEnv: "AZ_KEY"}
	lc := harness.LaunchContext{
		Fields: map[string]string{"bead": "b"}, Model: "gpt-x", Effort: "high", Roots: stealthRoots, ProviderConfig: &pc,
		Getenv: func(k string) string { return map[string]string{"AZ_KEY": "secret"}[k] },
	}
	argv, env, err := adapter(t, "codex").BuildLaunch([]string{"codex", "exec", "{bead}"}, lc)
	wantArgv := []string{"codex", "-c", "model=gpt-x", "-c", "model_reasoning_effort=high", "exec", "b"}
	wantEnv := map[string]string{
		"OPENAI_BASE_URL": "https://x.openai.azure.com", "OPENAI_API_VERSION": "2025-01-01", "AZURE_OPENAI_DEPLOYMENT": "d",
		"OPENAI_API_KEY": "secret", "AZURE_OPENAI_API_KEY": "secret", "CODEX_HOME": stealthRoots.RenderedRoot + "/.codex",
	}
	if err != nil || !reflect.DeepEqual(argv, wantArgv) || !reflect.DeepEqual(env, wantEnv) {
		t.Fatalf("launch = %v %v %v", argv, env, err)
	}
}

func TestHarnessGenericExpandsFullPlaceholderSet(t *testing.T) {
	lc := harness.LaunchContext{
		Fields:   map[string]string{"bead": "b", "model": "m"},
		Provider: "anthropic", Persona: "build-orchestrator", ExternalRef: "JIRA-1", Roots: stealthRoots,
	}
	argv, env, err := adapter(t, "generic").BuildLaunch([]string{"agent", "{bead}", "{provider}", "{persona}", "{external_ref}", "{assets_root}", "{rendered_root}", "{model}"}, lc)
	want := []string{"agent", "b", "anthropic", "build-orchestrator", "JIRA-1", stealthRoots.CoreRoot, stealthRoots.RenderedRoot, "m"}
	if err != nil || !reflect.DeepEqual(argv, want) || len(env) != 0 {
		t.Fatalf("argv = %v, %v, %v; want %v", argv, env, err, want)
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Worker usage summary event (R6)
func TestHarnessParseUsage(t *testing.T) {
	dir := t.TempDir()
	for _, kind := range []string{"pi", "claude", "codex", "generic"} {
		if got, err := adapter(t, kind).ParseUsage(dir); got != nil || err != nil {
			t.Errorf("%s ParseUsage without a file = %v, %v; want nil, nil", kind, got, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, harness.UsageFileName), []byte(`{"input_tokens": 7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := adapter(t, "claude").ParseUsage(dir); err != nil || got["input_tokens"] != float64(7) {
		t.Errorf("ParseUsage = %v, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, harness.UsageFileName), []byte(`[1]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter(t, "codex").ParseUsage(dir); err == nil {
		t.Error("ParseUsage accepted a non-object document")
	}
}
