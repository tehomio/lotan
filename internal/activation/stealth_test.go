package activation

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
)

// TestActivateRenderedSynthesizesTheProfileOutsideTheCheckout: a consumer
// repository's rendered root has no persona profiles, so the default provider and
// build-orchestrator's model on it stand in for one; the settings land in the
// rendered root and the checkout stays empty.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope core, formula and rendered roots
// @spec-drift-reviewed: lotan-3yyzy.21
func TestActivateRenderedSynthesizesTheProfileOutsideTheCheckout(t *testing.T) {
	core := fixtureRoot(t)
	if err := os.Remove(filepath.Join(core, SettingsPath)); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	roots := assetroots.Roots{
		Scope: assetroots.ScopeConsumer, RepoRoot: repo, CoreRoot: core,
		RenderedRoot: filepath.Join(t.TempDir(), "rendered"),
	}
	res, err := ActivateRendered(roots)
	if err != nil {
		t.Fatalf("ActivateRendered: %v", err)
	}
	if want := filepath.Join(roots.RenderedRoot, SettingsPath); res.Settings != want {
		t.Fatalf("settings at %s, want %s", res.Settings, want)
	}
	got, err := os.ReadFile(res.Settings)
	if err != nil {
		t.Fatal(err)
	}
	// The claude profile names exactly the ladder's default provider and
	// build-orchestrator's model on it, so the synthesized document matches it.
	committed, err := Activate(core, "claude")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(committed.Settings)
	if !bytes.Equal(got, want) {
		t.Fatalf("stealth settings:\n%s\nwant:\n%s", got, want)
	}
	if es, err := os.ReadDir(repo); err != nil || len(es) != 0 {
		t.Fatalf("checkout touched: %v %v", es, err)
	}
}
