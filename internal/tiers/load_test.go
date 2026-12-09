package tiers

import (
	"os"
	"path/filepath"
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
