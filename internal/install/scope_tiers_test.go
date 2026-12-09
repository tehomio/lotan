package install

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/tiers"
)

const architectAdapter = ".agents/agents/architect.md"

// overrideReassigningArchitect builds a repository override that defines a
// synthetic tier and moves architect onto it. The override works over whatever
// default ladder the payload carries: it binds the tier on every provider of
// that ladder (or on one synthetic provider when the payload carries none) and
// restates its default provider. It returns the override with the model and
// effort the tier binds for the default provider.
func overrideReassigningArchitect(t *testing.T) (override []byte, wantModel, wantEffort string) {
	t.Helper()
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var cfg, def []byte
	for _, e := range es {
		switch e.Path {
		case tiers.AdapterPath:
			cfg = e.Content
		case tiers.DefaultPath:
			def = e.Content
		}
	}
	providers, defProvider := []string{"probe"}, "probe"
	if def != nil {
		l, err := tiers.Parse(cfg, def, nil)
		if err != nil {
			t.Fatal(err)
		}
		providers, defProvider = l.Providers(), l.DefaultProvider()
	}
	var sb strings.Builder
	sb.WriteString("default_provider = \"" + defProvider + "\"\n")
	for _, p := range providers {
		sb.WriteString("[tiers.override-probe." + p + "]\nmodel = \"probe-" + p + "\"\neffort = \"low\"\n")
	}
	sb.WriteString("[personas.architect]\ntier = \"override-probe\"\n")
	return []byte(sb.String()), defProvider + "/probe-" + defProvider, "low"
}

func writeOverride(t *testing.T, root string, content []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(tiers.OverridePath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func entryContent(t *testing.T, es []archive.Entry, path string) string {
	t.Helper()
	for _, e := range es {
		if e.Path == path {
			return string(e.Content)
		}
	}
	t.Fatalf("no entry %s", path)
	return ""
}

func TestExpectedEntriesRepoScopeAppliesTiersOverride(t *testing.T) {
	override, model, effort := overrideReassigningArchitect(t)
	root := t.TempDir()
	writeOverride(t, root, override)
	got, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: root})
	if err != nil {
		t.Fatal(err)
	}
	body := entryContent(t, got, architectAdapter)
	for _, frag := range []string{`model: "` + model + `"`, `thinking: "` + effort + `"`} {
		if !strings.Contains(body, frag) {
			t.Errorf("architect adapter lacks %s:\n%s", frag, body)
		}
	}
}

func TestExpectedEntriesRepoScopeWithoutOverrideEqualsRender(t *testing.T) {
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	want, err := adapters.Render(es)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range want {
		if c := entryContent(t, got, w.Path); !bytes.Equal([]byte(c), w.Content) {
			t.Errorf("%s differs from adapters.Render", w.Path)
		}
	}
}

func TestExpectedEntriesUserScopeIgnoresRepositoryOverride(t *testing.T) {
	override, _, _ := overrideReassigningArchitect(t)
	root := t.TempDir()
	writeOverride(t, root, override)
	base, err := ExpectedEntries(Target{Scope: ScopeUser, Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ExpectedEntries(Target{Scope: ScopeUser, Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(base) {
		t.Fatalf("user scope has %d entries, want %d without an override", len(got), len(base))
	}
	for i := range base {
		if got[i].Path != base[i].Path || !bytes.Equal(got[i].Content, base[i].Content) {
			t.Fatalf("user scope entry %d differs with an override", i)
		}
	}
}

func TestExpectedEntriesRepoScopeNamesUnreadableOverride(t *testing.T) {
	root := t.TempDir()
	// A directory where the file should be makes the read fail with a
	// non-not-exist error, on any platform and as root.
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(tiers.OverridePath)), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: root})
	if err == nil || !strings.Contains(err.Error(), tiers.OverridePath) {
		t.Fatalf("err = %v, want one naming %s", err, tiers.OverridePath)
	}
}
