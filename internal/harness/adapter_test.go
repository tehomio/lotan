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

var stealthRoots = assetroots.Roots{Scope: assetroots.ScopeConsumer, CoreRoot: "/home/u/.lotan/user-assets", RenderedRoot: "/home/u/.lotan/repos/k/rendered"}

// renderedRoots is a consumer's roots over a rendered root holding the given
// rendered paths (directories; a name ending in SKILL.md is a file).
func renderedRoots(t *testing.T, paths ...string) assetroots.Roots {
	t.Helper()
	rendered := t.TempDir()
	for _, p := range paths {
		writeOrMkdir(t, filepath.Join(rendered, filepath.FromSlash(p)))
	}
	return assetroots.Roots{Scope: assetroots.ScopeConsumer, CoreRoot: t.TempDir(), RenderedRoot: rendered}
}

func writeOrMkdir(t *testing.T, p string) {
	t.Helper()
	if filepath.Base(p) != "SKILL.md" {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("---\nname: x\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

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

// TestHarnessPiPassesOneSkillPerRenderedSkill: a consumer Pi launch passes
// one --skill per rendered skill, skipping each name the worktree commits
// itself (no duplicate-skill warning; the committed copy wins), and nothing
// when the rendered root is missing. Pi gets no --settings (it has no such
// flag).
func TestHarnessPiPassesOneSkillPerRenderedSkill(t *testing.T) {
	roots := renderedRoots(t, ".agents/skills/lotan-build/SKILL.md", ".agents/skills/lotan-drain/SKILL.md",
		".agents/skills/lotan-research/SKILL.md", ".agents/skills/not-a-skill")
	worktree := t.TempDir()
	writeOrMkdir(t, filepath.Join(worktree, ".agents", "skills", "lotan-drain", "SKILL.md"))
	lc := harness.LaunchContext{Fields: map[string]string{"bead": "b-1", "worktree": worktree}, Roots: roots}
	argv, _, err := adapter(t, "pi").BuildLaunch([]string{"pi", "{bead}"}, lc)
	skills := filepath.Join(roots.RenderedRoot, ".agents", "skills")
	want := []string{"pi", "--skill", filepath.Join(skills, "lotan-build"), "--skill", filepath.Join(skills, "lotan-research"), "b-1"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("consumer launch = %v, %v; want %v", argv, err, want)
	}

	lc.Roots = stealthRoots // its rendered root does not exist
	if argv, _, err := adapter(t, "pi").BuildLaunch([]string{"pi", "{bead}"}, lc); err != nil || !reflect.DeepEqual(argv, []string{"pi", "b-1"}) {
		t.Fatalf("launch without a rendered root = %v, %v; want no --skill", argv, err)
	}
}

// TestHarnessRenderedDirFlagsNeedTheDir: Claude's --add-dir and Codex's
// CODEX_HOME name the rendered .claude / .codex only when that directory
// exists.
func TestHarnessRenderedDirFlagsNeedTheDir(t *testing.T) {
	lc := harness.LaunchContext{Fields: map[string]string{"bead": "b"}, Roots: stealthRoots}
	if argv, _, err := adapter(t, "claude").BuildLaunch([]string{"claude", "-p", "{bead}"}, lc); err != nil || !reflect.DeepEqual(argv, []string{"claude", "-p", "b"}) {
		t.Errorf("claude without a rendered .claude = %v, %v; want no --add-dir", argv, err)
	}
	if _, env, err := adapter(t, "codex").BuildLaunch([]string{"codex", "{bead}"}, lc); err != nil || env["CODEX_HOME"] != "" {
		t.Errorf("codex without a rendered .codex env = %v, %v; want no CODEX_HOME", env, err)
	}

	lc.Roots = renderedRoots(t, ".claude", ".codex")
	argv, _, err := adapter(t, "claude").BuildLaunch([]string{"claude", "-p", "{bead}"}, lc)
	if want := []string{"claude", "--add-dir", filepath.Join(lc.Roots.RenderedRoot, ".claude"), "-p", "b"}; err != nil || !reflect.DeepEqual(argv, want) {
		t.Errorf("claude argv = %v, %v; want %v", argv, err, want)
	}
	_, env, err := adapter(t, "codex").BuildLaunch([]string{"codex", "{bead}"}, lc)
	if want := filepath.Join(lc.Roots.RenderedRoot, ".codex"); err != nil || env["CODEX_HOME"] != want {
		t.Errorf("codex env = %v, %v; want CODEX_HOME %s", env, err, want)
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
		"OPENAI_API_KEY": "secret", "AZURE_OPENAI_API_KEY": "secret",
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

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
// @spec-drift-reviewed: lotan-3ou1
func TestHarnessAgyBuildLaunch(t *testing.T) {
	if got := adapter(t, "agy").Kind(); got != harness.KindAgy {
		t.Fatalf("For(agy).Kind() = %q", got)
	}
	tmpl := []string{"agy", "acp", "--model", "{model}", "--add-dir", "{worktree}", "{bead}"}
	lc := harness.LaunchContext{
		Fields:   map[string]string{"bead": "b-1", "model": "m", "worktree": "/w"},
		Provider: "agy-gemini", Roots: renderedRoots(t, ".agents"),
	}
	argv, env, err := adapter(t, "agy").BuildLaunch(tmpl, lc)
	want := []string{"agy", "acp", "--process-per-session", "--add-dir", lc.Roots.RenderedRoot, "--model", "m", "--add-dir", "/w", "b-1"}
	if err != nil || !reflect.DeepEqual(argv, want) || !reflect.DeepEqual(env, map[string]string{"LOTAN_AGY_FAMILY": "gemini"}) {
		t.Fatalf("launch = %v %v %v; want %v", argv, env, err, want)
	}

	// An existing --process-per-session is not duplicated; a rendered root that
	// does not exist adds no --add-dir; agy-claude is the claude family.
	lc.Roots, lc.Provider = stealthRoots, "agy-claude"
	argv, env, err = adapter(t, "agy").BuildLaunch([]string{"agy", "acp", "--process-per-session", "{bead}"}, lc)
	if err != nil || !reflect.DeepEqual(argv, []string{"agy", "acp", "--process-per-session", "b-1"}) || env["LOTAN_AGY_FAMILY"] != "claude" {
		t.Fatalf("launch = %v %v %v", argv, env, err)
	}

	for _, bad := range [][]string{{"agy", "acp", "--server"}, {"agy", "--server", "acp"}, {"agy", "-p", "x"}, {"pi", "acp"}} {
		if _, _, err := adapter(t, "agy").BuildLaunch(bad, lc); err == nil {
			t.Errorf("BuildLaunch(%v) returned no error", bad)
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
func TestHarnessAgyLaunchEnvNeedsOnlyAKind(t *testing.T) {
	if _, err := harness.LaunchEnv("agy", harness.LaunchContext{}); err != nil {
		t.Errorf("LaunchEnv(agy) without a provider: %v", err)
	}
	env, err := harness.LaunchEnv("agy", harness.LaunchContext{Provider: "agy-gemini"})
	if err != nil || !reflect.DeepEqual(env, map[string]string{"LOTAN_AGY_FAMILY": "gemini"}) {
		t.Errorf("LaunchEnv(agy) = %v, %v", env, err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
func TestHarnessParseAgyACPWorkerArgv(t *testing.T) {
	spec, err := harness.ParseAgyACPWorkerArgv([]string{
		"agy", "acp", "--dangerously-skip-permissions", "--model", "gemini-x", "--agent", "a1", "--effort=high",
		"--add-dir", "/r", "do the", "thing"})
	want := harness.AgyACPLaunchSpec{
		SubprocessArgv: []string{"agy", "acp", "--dangerously-skip-permissions", "--agent", "a1", "--add-dir", "/r", "--process-per-session"},
		Model:          "gemini-x", Effort: "high", InitialPrompt: "do the thing",
	}
	if err != nil || !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v, %v; want %+v", spec, err, want)
	}

	spec, err = harness.ParseAgyACPWorkerArgv([]string{"agy", "acp", "--model=m", "--process-per-session"})
	if err != nil || spec.Model != "m" || spec.InitialPrompt != "" || !reflect.DeepEqual(spec.SubprocessArgv, []string{"agy", "acp", "--process-per-session"}) {
		t.Fatalf("spec = %+v, %v", spec, err)
	}

	for _, bad := range [][]string{{"agy", "acp", "--server"}, {"agy", "acp", "--model"}, {"agy"}} {
		if _, err := harness.ParseAgyACPWorkerArgv(bad); err == nil {
			t.Errorf("ParseAgyACPWorkerArgv(%v) returned no error", bad)
		}
	}
}
