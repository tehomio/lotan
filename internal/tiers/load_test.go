package tiers

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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

func TestLoadEmptyRootIsEmptyLadder(t *testing.T) {
	l, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(l.TierNames()) != 0 || len(l.PersonaNames()) != 0 || l.DefaultProvider() != "" {
		t.Fatalf("empty root must give an empty ladder")
	}
}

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

func TestLoadLayeredMergesHomeLayersInOrder(t *testing.T) {
	repo, global, home := t.TempDir(), t.TempDir(), t.TempDir()
	writeRel(t, repo, AdapterPath, testAdapter)
	writeRel(t, repo, DefaultPath, testDefault)
	writeRel(t, global, "tiers.toml", `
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
	writeRel(t, repo, OverridePath, "[tiers.frontier.corp-bedrock]\nmodel = \"repo-f\"\n[providers.corp-bedrock]\nregion = \"eu-west-1\"\n")
	writeRel(t, home, "tiers.toml", "[tiers.efficient.corp-bedrock]\nmodel = \"home-e\"\n")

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
	writeRel(t, repo, AdapterPath, testAdapter)
	writeRel(t, repo, DefaultPath, testDefault)
	l, err := LoadLayered(LoadOptions{RepoRoot: repo, GlobalDir: filepath.Join(repo, "absent"), RepoHomeDir: filepath.Join(repo, "absent-too")})
	if err != nil || l.DefaultProvider() != "anthropic" {
		t.Fatalf("LoadLayered = %v, %v; want the two-layer ladder", l, err)
	}
}

// legacyRel maps a .lotan/ core path onto the legacy .shachar/.
func legacyRel(rel string) string { return ".shachar/" + strings.TrimPrefix(rel, ".lotan/") }

func TestLoadReadsTheLegacyCoreDirectoryAndRefusesBoth(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, legacyRel(AdapterPath), testAdapter)
	writeRel(t, root, legacyRel(DefaultPath), testDefault)
	l, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantPersona(t, l, "architect", Persona{Tier: "frontier", Bindings: map[string]Binding{
		"anthropic":    {"f-claude", "high"},
		"openai-codex": {"f-gpt", "xhigh"},
	}})
	writeRel(t, root, legacyRel(AgyDefaultPath), "default_family = 'gemini'\n[tiers.frontier.gemini]\nmodel='legacy-agy'\neffort='low'\n")
	l, err = Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := l.ValidateAgy(); err != nil {
		t.Fatalf("ValidateAgy: %v", err)
	}
	if got, ok := l.AgyBinding("architect", "gemini"); !ok || got.Model != "legacy-agy" {
		t.Fatalf("agy binding from .shachar = %v %v", got, ok)
	}

	writeRel(t, root, DefaultPath, testDefault) // the .lotan/ core
	if _, err := Load(root); err == nil || !strings.Contains(err.Error(), ".lotan/") || !strings.Contains(err.Error(), ".shachar/") {
		t.Fatalf("Load with both .lotan/ and .shachar/ = %v, want an ambiguity refusal naming both", err)
	}
}
