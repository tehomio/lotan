package activation

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
)

// TestActivateStealthSynthesizesTheProfileOutsideTheCheckout: a stealth
// repository has no persona profiles, so the default provider and
// build-orchestrator's model on it stand in for one; the settings land in the
// rendered root and the checkout stays empty.
// @spec-ref: openspec/specs/lotan/payload/spec.md#Zero-commit stealth asset and tracker resolution
func TestActivateStealthSynthesizesTheProfileOutsideTheCheckout(t *testing.T) {
	core := fixtureRoot(t)
	if err := os.Remove(filepath.Join(core, SettingsPath)); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	roots := assetroots.Roots{
		Stealth: true, RepoRoot: repo, CoreRoot: core,
		RenderedRoot: filepath.Join(t.TempDir(), "rendered"),
	}
	res, err := ActivateStealth(roots)
	if err != nil {
		t.Fatalf("ActivateStealth: %v", err)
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
