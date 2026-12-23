package tiers

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
)

func writeRel(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// privateHome points HOME at a fresh directory and returns ~/.lotan and
// ~/.lotan/repos/k, both created 0700: the only place the loader accepts a
// home tiers.toml from.
func privateHome(t *testing.T) (global, repoHome string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	global = filepath.Join(home, ".lotan")
	repoHome = filepath.Join(global, "repos", "k")
	if err := os.MkdirAll(repoHome, 0o700); err != nil {
		t.Fatal(err)
	}
	return global, repoHome
}

// writePrivate writes dir/rel 0600, creating missing parents 0700.
func writePrivate(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every persona of the persona set has a tier
func TestLoadEmptyRootIsEmptyLadder(t *testing.T) {
	l, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(l.TierNames()) != 0 || len(l.PersonaNames()) != 0 || l.DefaultProvider() != "" {
		t.Fatalf("empty root must give an empty ladder")
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier ladder configuration has one schema in two layers
func TestLoadReadsAllThreeFiles(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, AdapterPath, testAdapter)
	writeRel(t, root, DefaultPath, testDefault)
	writeRel(t, root, OverridePath, "[tiers.frontier.anthropic]\neffort = \"max\"\n")

	l, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantPersona(t, l, "architect", Persona{Tier: "frontier", Bindings: map[string]Binding{
		"anthropic":    {"f-claude", "max"},
		"openai-codex": {"f-gpt", "xhigh"},
	}})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every persona of the persona set has a tier
func TestLoadMissingDefaultLayer(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, AdapterPath, testAdapter)
	writeRel(t, root, OverridePath, testDefault)
	_, err := Load(root)
	if err == nil || !strings.Contains(err.Error(), DefaultPath) || !strings.Contains(err.Error(), `"architect"`) {
		t.Fatalf("Load: %v, want missing %s refusal naming architect", err, DefaultPath)
	}
}

func TestLoadOtherReadErrorIsWrapped(t *testing.T) {
	root := t.TempDir()
	// A directory where the override file should be: a read error that is not "does not exist".
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(OverridePath)), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Load(root)
	if err == nil {
		t.Fatal("Load succeeded; want a read error")
	}
	if want := "tiers: read " + OverridePath + ": "; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("error = %q, want prefix %q", err, want)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Ladder refusals name the file, the persona or tier, and the provider
func TestLoadReportsStructuralErrorWithFile(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, AdapterPath, testAdapter)
	writeRel(t, root, DefaultPath, testDefault)
	writeRel(t, root, OverridePath, "[personas.architect]\nmodle = \"x\"\n")
	_, err := Load(root)
	want := `tiers: .agents/tiers.toml: unknown key "personas.architect.modle"`
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier ladder configuration has one schema in two layers
// @spec-ref: openspec/specs/lotan/tiers/spec.md#Four-layer tier ladder paths under `.lotan/` and `~/.lotan/`
func TestLoadLayeredMergesHomeLayersInOrder(t *testing.T) {
	repo := t.TempDir()
	global, home := privateHome(t)
	writeRel(t, repo, AdapterPath, testAdapter)
	writeRel(t, repo, DefaultPath, testDefault)
	writePrivate(t, global, "tiers.toml", `
default_provider = "corp-bedrock"
[providers.corp-bedrock]
backend = "bedrock"
region = "us-east-1"
auth_env = ["AWS_PROFILE"]
[tiers.frontier.corp-bedrock]
model = "global-f"
effort = "high"
[tiers.efficient.corp-bedrock]
model = "global-e"
effort = "low"
`)
	writeRel(t, repo, OverridePath, "[tiers.frontier.corp-bedrock]\nmodel = \"repo-f\"\n")
	writePrivate(t, home, "tiers.toml", "[tiers.efficient.corp-bedrock]\nmodel = \"home-e\"\n[providers.corp-bedrock]\nregion = \"eu-west-1\"\n")

	l, err := LoadLayered(LoadOptions{CoreRoot: repo, GlobalDir: global, RepoRoot: repo, RepoHomeDir: home})
	if err != nil {
		t.Fatalf("LoadLayered: %v", err)
	}
	if l.DefaultProvider() != "corp-bedrock" {
		t.Fatalf("DefaultProvider = %q, want corp-bedrock", l.DefaultProvider())
	}
	wantPersona(t, l, "architect", Persona{Tier: "frontier", Bindings: map[string]Binding{
		"anthropic": {"f-claude", "high"}, "openai-codex": {"f-gpt", "xhigh"}, "corp-bedrock": {"repo-f", "high"},
	}})
	wantPersona(t, l, "mechanic", Persona{Tier: "efficient", Bindings: map[string]Binding{
		"anthropic": {"e-claude", "low"}, "openai-codex": {"e-gpt", "low"}, "corp-bedrock": {"home-e", "low"},
	}})
	p, ok := l.ProviderConfig("corp-bedrock")
	if want := (ProviderConfig{Backend: "bedrock", Region: "eu-west-1", AuthEnv: []string{"AWS_PROFILE"}}); !ok || !reflect.DeepEqual(p, want) {
		t.Fatalf("ProviderConfig = %+v, %t; want %+v", p, ok, want)
	}
}

func TestLoadLayeredSkipsAbsentHomeLayers(t *testing.T) {
	repo := t.TempDir()
	global, home := privateHome(t)
	writeRel(t, repo, AdapterPath, testAdapter)
	writeRel(t, repo, DefaultPath, testDefault)
	l, err := LoadLayered(LoadOptions{RepoRoot: repo, GlobalDir: global, RepoHomeDir: filepath.Join(home, "absent")})
	if err != nil || l.DefaultProvider() != "anthropic" {
		t.Fatalf("LoadLayered = %v, %v; want the two-layer ladder", l, err)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier ladder configuration has one schema in two layers
func TestLoadLayeredRefusesUnsafeHomeTiersFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, dir string)
	}{
		{"mode 0644", func(t *testing.T, dir string) {
			writePrivate(t, dir, "tiers.toml", "default_provider = \"anthropic\"\n")
			if err := os.Chmod(filepath.Join(dir, "tiers.toml"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink", func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "elsewhere.toml")
			if err := os.WriteFile(target, []byte("default_provider = \"anthropic\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "tiers.toml")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, layer := range []string{"global", "repo-home"} {
			t.Run(tc.name+"/"+layer, func(t *testing.T) {
				repo := t.TempDir()
				global, home := privateHome(t)
				writeRel(t, repo, AdapterPath, testAdapter)
				writeRel(t, repo, DefaultPath, testDefault)
				dir := global
				if layer == "repo-home" {
					dir = home
				}
				tc.plant(t, dir)
				_, err := LoadLayered(LoadOptions{CoreRoot: repo, RepoRoot: repo, GlobalDir: global, RepoHomeDir: home})
				path := filepath.Join(dir, "tiers.toml")
				if !errors.Is(err, fspath.ErrUnsafePrivatePath) || !strings.Contains(err.Error(), path) {
					t.Fatalf("LoadLayered error = %v, want fspath.ErrUnsafePrivatePath naming %s", err, path)
				}
			})
		}
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier ladder keys
func TestLoadLayeredRefusesProvidersInRepoBackedCoreLayer(t *testing.T) {
	repo := t.TempDir()
	writeRel(t, repo, AdapterPath, testAdapter)
	writeRel(t, repo, DefaultPath, testDefault+"[providers.proxy]\nbackend = \"openai\"\n")
	// CoreRoot is the checkout, so DefaultPath is repository-tracked.
	_, err := LoadLayered(LoadOptions{RepoRoot: repo})
	if err == nil || !strings.Contains(err.Error(), DefaultPath) || !strings.Contains(err.Error(), "providers.proxy.backend") {
		t.Fatalf("LoadLayered error = %v, want a refusal naming %s and providers.proxy.backend", err, DefaultPath)
	}
	// A shipped core root distinct from the checkout is not committed.
	core := t.TempDir()
	writeRel(t, core, AdapterPath, testAdapter)
	writeRel(t, core, DefaultPath, testDefault+"[providers.proxy]\nbackend = \"openai\"\n")
	if _, err := LoadLayered(LoadOptions{CoreRoot: core, RepoRoot: repo}); err != nil {
		t.Fatalf("LoadLayered with a separate core root: %v", err)
	}
	// Stealth: no checkout, so no layer is committed.
	if _, err := LoadLayered(LoadOptions{CoreRoot: repo}); err != nil {
		t.Fatalf("LoadLayered with a blank RepoRoot: %v", err)
	}
}

func TestParseWithOverlayRefusesProvidersInDefaultLayer(t *testing.T) {
	_, err := Parse([]byte(testAdapter), []byte(testDefault+"[providers.proxy]\nbackend = \"openai\"\n"), nil)
	if err == nil || !strings.Contains(err.Error(), DefaultPath) || !strings.Contains(err.Error(), "providers.proxy.backend") {
		t.Fatalf("Parse error = %v, want a refusal naming %s and providers.proxy.backend", err, DefaultPath)
	}
}

// A checkout holding only the pre-Lotan .shachar/ core directory has no ladder: only .lotan/ is read.
func TestLoadIgnoresTheLegacyCoreDirectory(t *testing.T) {
	root := t.TempDir()
	legacy := func(rel string) string { return ".shachar/" + strings.TrimPrefix(rel, ".lotan/") }
	writeRel(t, root, legacy(AdapterPath), testAdapter)
	writeRel(t, root, legacy(DefaultPath), testDefault)
	l, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := l.Persona("architect"); ok {
		t.Fatal("a persona was read from the legacy .shachar/ core directory")
	}

	writeRel(t, root, AdapterPath, testAdapter)
	writeRel(t, root, DefaultPath, testDefault)
	l, err = Load(root)
	if err != nil {
		t.Fatalf("Load with .lotan/ beside .shachar/: %v", err)
	}
	if _, ok := l.Persona("architect"); !ok {
		t.Fatal("the .lotan/ core was not read beside a legacy .shachar/")
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#The shipped default ladder defines four tiers
// @spec-ref: openspec/specs/lotan/tiers/spec.md#The shipped default ladder reproduces the existing bindings
func TestShippedDefaultLadderResolution(t *testing.T) {
	// Load only the shipped core ladder (blank RepoRoot skips any repo override).
	l, err := LoadLayered(LoadOptions{CoreRoot: "../.."})
	if err != nil {
		t.Fatalf("LoadLayered(CoreRoot=../..): %v", err)
	}
	if got := l.DefaultProvider(); got != "anthropic" {
		t.Fatalf("DefaultProvider() = %q, want anthropic", got)
	}
	wantTiers := []string{"balanced", "capable", "efficient", "frontier"}
	if got := l.TierNames(); !reflect.DeepEqual(got, wantTiers) {
		t.Fatalf("TierNames() = %v, want %v", got, wantTiers)
	}
	wantUltra := map[string]Binding{
		"frontier":  {Model: "gemini-4-neon", Effort: "xhigh"},
		"capable":   {Model: "gemini-4-neon", Effort: "high"},
		"balanced":  {Model: "gemini-4-neon", Effort: "medium"},
		"efficient": {Model: "gemini-4-hydrogen", Effort: "low"},
	}
	for tierName, want := range wantUltra {
		bindings, ok := l.Tier(tierName)
		if !ok {
			t.Fatalf("Tier(%q) missing", tierName)
		}
		if got := bindings["google-ai-ultra"]; got != want {
			t.Errorf("Tier(%q)[google-ai-ultra] = %+v, want %+v", tierName, got, want)
		}
		if got := bindings["anthropic"]; got.Model == "" || got.Effort == "" {
			t.Errorf("Tier(%q)[anthropic] = %+v, want non-empty binding", tierName, got)
		}
	}
	orch, ok := l.Persona("build-orchestrator")
	if !ok {
		t.Fatal("build-orchestrator missing from shipped ladder")
	}
	if orch.Tier != "capable" {
		t.Errorf("build-orchestrator tier = %q, want capable", orch.Tier)
	}
	for _, prov := range []string{"anthropic", "google-ai-ultra"} {
		if b := orch.Bindings[prov]; b.Effort != "medium" {
			t.Errorf("build-orchestrator[%s].Effort = %q, want medium", prov, b.Effort)
		}
	}
	for _, name := range l.PersonaNames() {
		p, ok := l.Persona(name)
		if !ok {
			t.Fatalf("Persona(%q) not found", name)
		}
		for _, prov := range []string{"anthropic", "google-ai-ultra"} {
			if b := p.Bindings[prov]; b.Model == "" || b.Effort == "" {
				t.Errorf("Persona(%q)[%s] = %+v, want non-empty binding", name, prov, b)
			}
		}
	}
}
