package assetroots_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
)

func layoutFor(t *testing.T) (config.Config, config.Layout) {
	t.Helper()
	home, repo := t.TempDir(), t.TempDir()
	repoDir := filepath.Join(home, ".lotan", "repos", "key")
	cfg := config.DefaultConfig(repo)
	return cfg, config.Layout{HomeDir: home, RepoRoot: repo, RepoDir: repoDir}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestStealthModeResolution covers the [repo] mode table: a committed checkout
// (explicit, or auto with .lotan/) keeps every asset in the checkout and
// gives a worker no extra environment; explicit stealth moves every root under
// the private root and exports them; auto without .lotan/ is
// stealth but keeps bd in the checkout until the externalized tracker exists.
// @spec-ref: openspec/specs/lotan/payload/spec.md#Zero-commit stealth asset and tracker resolution
func TestStealthModeResolution(t *testing.T) {
	t.Run("auto with .lotan is committed", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".lotan"))
		r := assetroots.Resolve(cfg, layout)
		if r.Stealth || r.CoreRoot != layout.RepoRoot || r.TrackerDir != layout.RepoRoot || r.RenderedRoot != layout.RepoRoot {
			t.Fatalf("roots = %+v", r)
		}
		if env := r.WorkerEnv(); env != nil {
			t.Fatalf("committed worker env = %v", env)
		}
		if got := r.TierLoadOptions(); got.CoreRoot != layout.RepoRoot || got.GlobalDir != filepath.Join(layout.HomeDir, ".lotan") || got.RepoHomeDir != layout.RepoDir {
			t.Fatalf("tier options = %+v", got)
		}
	})
	t.Run("explicit committed without .lotan", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		cfg.Repo.Mode = config.RepoModeCommitted
		if r := assetroots.Resolve(cfg, layout); r.Stealth || r.CoreRoot != layout.RepoRoot {
			t.Fatalf("roots = %+v", r)
		}
	})
	t.Run("explicit stealth", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".lotan"))
		cfg.Repo.Mode = config.RepoModeStealth
		r := assetroots.Resolve(cfg, layout)
		tracker := filepath.Join(layout.RepoDir, "tracker")
		if !r.Stealth || r.CoreRoot != filepath.Join(layout.HomeDir, ".lotan", "user-assets") ||
			r.TrackerDir != tracker || r.RenderedRoot != filepath.Join(layout.RepoDir, "rendered") ||
			r.OpenSpecRoot != filepath.Join(layout.RepoDir, "openspec") {
			t.Fatalf("roots = %+v", r)
		}
		env := r.WorkerEnv()
		want := map[string]string{
			"LOTAN_STEALTH":       "1",
			"BEADS_DIR":           filepath.Join(tracker, ".beads"),
			"LOTAN_ASSETS_ROOT":   r.CoreRoot,
			"LOTAN_RENDERED_ROOT": r.RenderedRoot,
		}
		for k, v := range want {
			if env[k] != v {
				t.Errorf("%s = %q, want %q", k, env[k], v)
			}
		}
		// Explicit stealth reads nothing committed in the checkout.
		if got := r.TierLoadOptions(); got.CoreRoot != r.CoreRoot || got.RepoRoot != "" || !r.SkipRepoLayer {
			t.Fatalf("tier options = %+v", got)
		}
	})
	t.Run("auto without .lotan", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		r := assetroots.Resolve(cfg, layout)
		if !r.Stealth || r.TrackerDir != layout.RepoRoot {
			t.Fatalf("before the tracker exists: %+v", r)
		}
		// A user-scope install keeps its checkout's committed layers.
		if got := r.TierLoadOptions(); r.SkipRepoLayer || got.RepoRoot != layout.RepoRoot {
			t.Fatalf("tier options = %+v", got)
		}
		if _, ok := r.WorkerEnv()["BEADS_DIR"]; ok {
			t.Fatal("BEADS_DIR exported for an in-checkout tracker")
		}
		mkdir(t, filepath.Join(layout.RepoDir, "tracker", ".beads"))
		if r := assetroots.Resolve(cfg, layout); r.TrackerDir != filepath.Join(layout.RepoDir, "tracker") {
			t.Fatalf("after the tracker exists: %+v", r)
		}
	})
}

// TestCoreAndPrivateRootAreLotanOnly: a checkout with .lotan/ is committed; a checkout holding
// only the pre-Lotan .shachar/ counts as having no core directory (stealth under mode auto), and a
// home holding a pre-Lotan ~/.lotan still resolves every global root under ~/.lotan.
func TestCoreAndPrivateRootAreLotanOnly(t *testing.T) {
	t.Run("auto with .lotan is committed", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".lotan"))
		if r := assetroots.Resolve(cfg, layout); r.Stealth || r.CoreRoot != layout.RepoRoot {
			t.Fatalf("roots = %+v", r)
		}
	})
	t.Run("a checkout with only .shachar is not committed", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".shachar"))
		if r := assetroots.Resolve(cfg, layout); !r.Stealth {
			t.Fatalf("roots = %+v, want stealth", r)
		}
	})
	t.Run("a home with ~/.lotan keeps ~/.lotan", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.HomeDir, ".shachar"))
		cfg.Repo.Mode = config.RepoModeStealth
		r := assetroots.Resolve(cfg, layout)
		if r.GlobalDir != filepath.Join(layout.HomeDir, ".lotan") || r.CoreRoot != filepath.Join(layout.HomeDir, ".lotan", "user-assets") {
			t.Fatalf("roots = %+v", r)
		}
	})
}
