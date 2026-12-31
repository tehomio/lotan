package assetroots_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
)

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p string) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repoWith is a fresh Git checkout under a private HOME whose origin is
// origin ("" for none), carrying the Lotan source marker when marker is set
// and a .lotan/ core directory when core is set. It returns the checkout's
// config and resolved layout.
func repoWith(t *testing.T, origin string, marker, core bool) (config.Config, config.Layout) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	if origin != "" {
		git(t, repo, "remote", "add", "origin", origin)
	}
	if marker {
		writeFile(t, filepath.Join(repo, "internal", "payload", "gen", "main.go"))
	}
	if core {
		mkdir(t, filepath.Join(repo, ".lotan", "adapters"))
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return config.DefaultConfig(repo), layout
}

// TestRootsByScope: the Lotan source checkout keeps every root in the
// checkout and gives a worker no extra environment; any other repository —
// one committing .lotan/, or forging the source marker without the Lotan
// remote — is a consumer on the user core, its rendered root under the
// private root and its OpenSpec root in the checkout.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope core, formula and rendered roots
// @spec-drift-reviewed: lotan-3yyzy.21
func TestRootsByScope(t *testing.T) {
	t.Run("source", func(t *testing.T) {
		cfg, layout := repoWith(t, "https://github.com/tehomio/lotan.git", true, true)
		r := assetroots.Resolve(cfg, layout)
		repo := layout.RepoRoot
		if r.Scope != assetroots.ScopeSource || r.CoreRoot != repo || r.RenderedRoot != repo || r.TrackerDir != repo ||
			r.FormulasDir != filepath.Join(repo, ".beads", "formulas") || r.OpenSpecRoot != filepath.Join(repo, "openspec") {
			t.Fatalf("source roots = %+v, want the checkout for every root", r)
		}
		if env := r.WorkerEnv(); env != nil {
			t.Fatalf("source worker env = %v, want none", env)
		}
		if got := r.TierLoadOptions(); got.CoreRoot != repo || got.RepoRoot != repo ||
			got.GlobalDir != layout.UserLayerDir || got.RepoHomeDir != layout.RepoLayerDir {
			t.Fatalf("source tier options = %+v", got)
		}
	})
	for name, tc := range map[string]struct {
		origin       string
		marker, core bool
	}{
		"consumer committing .lotan": {"git@github.com:acme/app.git", false, true},
		"forged source marker":       {"https://github.com/evil/lotan.git", true, true},
		"no origin":                  {"", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, layout := repoWith(t, tc.origin, tc.marker, tc.core)
			r := assetroots.Resolve(cfg, layout)
			repo := layout.RepoRoot
			if r.Scope != assetroots.ScopeConsumer || r.CoreRoot != layout.UserCoreRoot || r.FormulasDir != layout.FormulasDir ||
				r.RenderedRoot != filepath.Join(layout.RepoDir, "rendered") || r.TrackerDir != repo ||
				r.OpenSpecRoot != filepath.Join(repo, "openspec") ||
				r.UserLayerDir != layout.UserLayerDir || r.RepoLayerDir != layout.RepoLayerDir {
				t.Fatalf("consumer roots = %+v (layout %+v)", r, layout)
			}
			// The checkout's committed layers are still read.
			if got := r.TierLoadOptions(); got.CoreRoot != layout.UserCoreRoot || got.RepoRoot != repo ||
				got.GlobalDir != layout.UserLayerDir || got.RepoHomeDir != layout.RepoLayerDir {
				t.Fatalf("consumer tier options = %+v", got)
			}
		})
	}
	t.Run("user scope outside a repository", func(t *testing.T) {
		home := t.TempDir()
		layout := config.UserLayout(home)
		r := assetroots.Resolve(config.Config{}, layout)
		if r.Scope != assetroots.ScopeUser || r.CoreRoot != layout.UserCoreRoot ||
			r.FormulasDir != layout.FormulasDir || r.RenderedRoot != layout.UserRenderedRoot ||
			r.UserLayerDir != layout.UserLayerDir || r.WorkerEnv() != nil {
			t.Fatalf("user roots = %+v", r)
		}
	})
	t.Run("no home layout keeps the checkout", func(t *testing.T) {
		repo := t.TempDir()
		if r := assetroots.Resolve(config.DefaultConfig(repo), config.Layout{}); r.Scope != assetroots.ScopeSource || r.CoreRoot != repo || r.RenderedRoot != repo {
			t.Fatalf("roots = %+v", r)
		}
	})
}

// TestConsumerTrackerDir: a consumer's tracker is the checkout until `lotan
// init` externalized it, and stays the checkout while the checkout has its
// own .beads/.
func TestConsumerTrackerDir(t *testing.T) {
	cfg, layout := repoWith(t, "", false, false)
	external := filepath.Join(layout.RepoDir, "tracker")
	if r := assetroots.Resolve(cfg, layout); r.TrackerDir != layout.RepoRoot {
		t.Fatalf("before init: TrackerDir = %q, want the checkout", r.TrackerDir)
	}
	mkdir(t, filepath.Join(external, ".beads"))
	if r := assetroots.Resolve(cfg, layout); r.TrackerDir != external {
		t.Fatalf("externalized: TrackerDir = %q, want %q", r.TrackerDir, external)
	}
	if got := config.TrackerDir(layout); got != external {
		t.Fatalf("config.TrackerDir = %q, want the same %q", got, external)
	}
	mkdir(t, filepath.Join(layout.RepoRoot, ".beads"))
	if r := assetroots.Resolve(cfg, layout); r.TrackerDir != layout.RepoRoot {
		t.Fatalf("checkout .beads/: TrackerDir = %q, want the checkout", r.TrackerDir)
	}
}

// TestWorkerEnvKeys: a consumer worker learns its core, rendered, OpenSpec
// and tracker roots, and BEADS_DIR only for an externalized tracker.
func TestWorkerEnvKeys(t *testing.T) {
	cfg, layout := repoWith(t, "", false, false)
	r := assetroots.Resolve(cfg, layout)
	want := map[string]string{
		"LOTAN_ASSETS_ROOT":   layout.UserCoreRoot,
		"LOTAN_RENDERED_ROOT": filepath.Join(layout.RepoDir, "rendered"),
		"LOTAN_OPENSPEC_ROOT": filepath.Join(layout.RepoRoot, "openspec"),
		"LOTAN_TRACKER_DIR":   layout.RepoRoot,
	}
	assertEnv(t, r.WorkerEnv(), want)

	tracker := filepath.Join(layout.RepoDir, "tracker")
	mkdir(t, filepath.Join(tracker, ".beads"))
	want["LOTAN_TRACKER_DIR"] = tracker
	want["BEADS_DIR"] = filepath.Join(tracker, ".beads")
	assertEnv(t, assetroots.Resolve(cfg, layout).WorkerEnv(), want)
}

func assertEnv(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("worker env = %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}
