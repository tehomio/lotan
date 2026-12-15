package assetroots_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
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
// (explicit, or auto with .shachar/) keeps every asset in the checkout and
// gives a worker no extra environment; explicit stealth moves every root under
// the private root and exports them; auto without .lotan/ or .shachar/ is
// stealth but keeps bd in the checkout until the externalized tracker exists.
func TestStealthModeResolution(t *testing.T) {
	t.Run("auto with .shachar is committed", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".shachar"))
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
	t.Run("explicit committed without .shachar", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		cfg.Repo.Mode = config.RepoModeCommitted
		if r := assetroots.Resolve(cfg, layout); r.Stealth || r.CoreRoot != layout.RepoRoot {
			t.Fatalf("roots = %+v", r)
		}
	})
	t.Run("explicit stealth", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".shachar"))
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
			"SHACHAR_STEALTH":       "1",
			"BEADS_DIR":             filepath.Join(tracker, ".beads"),
			"SHACHAR_ASSETS_ROOT":   r.CoreRoot,
			"SHACHAR_RENDERED_ROOT": r.RenderedRoot,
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
	t.Run("auto without .shachar", func(t *testing.T) {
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

// TestCoreAndPrivateRootDualLookup: a checkout with .lotan/ is committed just as
// one with the legacy .shachar/ is; a home holding only the legacy ~/.shachar
// keeps every global root there; and a checkout holding both .lotan/ and
// .shachar/ is refused by Load.
func TestCoreAndPrivateRootDualLookup(t *testing.T) {
	t.Run("auto with .lotan is committed", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.RepoRoot, ".lotan"))
		if r := assetroots.Resolve(cfg, layout); r.Stealth || r.CoreRoot != layout.RepoRoot {
			t.Fatalf("roots = %+v", r)
		}
	})
	t.Run("legacy home keeps ~/.shachar", func(t *testing.T) {
		cfg, layout := layoutFor(t)
		mkdir(t, filepath.Join(layout.HomeDir, ".shachar"))
		cfg.Repo.Mode = config.RepoModeStealth
		r := assetroots.Resolve(cfg, layout)
		if r.GlobalDir != filepath.Join(layout.HomeDir, ".shachar") || r.CoreRoot != filepath.Join(layout.HomeDir, ".shachar", "user-assets") {
			t.Fatalf("roots = %+v", r)
		}
	})
	t.Run("both core directories are refused", func(t *testing.T) {
		home, repo := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		mkdir(t, filepath.Join(repo, ".lotan"))
		mkdir(t, filepath.Join(repo, ".shachar"))
		if _, err := assetroots.Load(config.DefaultConfig(repo)); !errors.Is(err, fspath.ErrAmbiguousCoreDir) {
			t.Fatalf("Load error = %v, want fspath.ErrAmbiguousCoreDir", err)
		}
	})
}
