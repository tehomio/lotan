package install_test

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
)

func stealthRoots(t *testing.T) assetroots.Roots {
	t.Helper()
	home, repo := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return assetroots.Stealth(layout.RepoRoot, layout)
}

var absPointer = regexp.MustCompile("(?m)^Read `(/[^`]+)` now and follow it exactly\\.")

// TestInstallStealthWritesOnlyUnderTheHome: the whole install — core payload,
// tracker, formulas, rendered adapters, Pi settings and the home-local mode —
// lands under ~/.shachar; the checkout stays empty; every rendered core pointer
// names an absolute source that exists; a rerun keeps the tracker and an
// operator's own config edits.
func TestInstallStealthWritesOnlyUnderTheHome(t *testing.T) {
	roots := stealthRoots(t)
	cfgPath := filepath.Join(roots.RepoHomeDir, "config.toml")
	if err := os.MkdirAll(roots.RepoHomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	own := "# mine\n[tracker]\ncommit_interval_seconds = 60\n"
	if err := os.WriteFile(cfgPath, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	bd := &install.FakeBDInit{}
	rep, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: bd})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Assets.OK() || !rep.TrackerInitialized || len(bd.Inits) != 1 || len(rep.Rendered) == 0 || len(rep.Formulas) == 0 || !rep.ConfigWritten {
		t.Fatalf("report = %+v, bd inits %v", rep, bd.Inits)
	}
	if es, err := os.ReadDir(roots.RepoRoot); err != nil || len(es) != 0 {
		t.Fatalf("checkout touched: %v %v", es, err)
	}
	for _, p := range []string{
		filepath.Join(roots.CoreRoot, ".shachar", "adapters", "adapter.toml"),
		filepath.Join(roots.TrackerDir, ".beads", "formulas", filepath.Base(rep.Formulas[0])),
		filepath.Join(roots.RenderedRoot, ".pi", "settings.json"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	pointers := 0
	for _, rel := range rep.Rendered {
		data, err := os.ReadFile(filepath.Join(roots.RenderedRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("Read `.shachar/")) {
			t.Errorf("%s keeps a relative core pointer", rel)
		}
		for _, m := range absPointer.FindAllSubmatch(data, -1) {
			pointers++
			if src := string(m[1]); !strings.HasPrefix(src, roots.CoreRoot+"/.shachar/") {
				t.Errorf("%s points at %s", rel, src)
			} else if _, err := os.Stat(src); err != nil {
				t.Errorf("%s: %v", rel, err)
			}
		}
	}
	if pointers == 0 {
		t.Fatal("no absolute core pointer rendered")
	}

	again, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: bd})
	if err != nil || again.TrackerInitialized || len(bd.Inits) != 1 || again.ConfigWritten {
		t.Fatalf("rerun = %+v %v, bd inits %v", again, err, bd.Inits)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Repo    struct{ Mode string }
		Tracker struct {
			Shape                 string
			CommitIntervalSeconds int64 `toml:"commit_interval_seconds"`
		}
	}
	if _, err := toml.Decode(string(data), &got); err != nil {
		t.Fatalf("config %q: %v", data, err)
	}
	if got.Repo.Mode != "stealth" || got.Tracker.Shape != "local" || got.Tracker.CommitIntervalSeconds != 60 || !strings.HasPrefix(string(data), "# mine\n") {
		t.Fatalf("config = %q", data)
	}
	if info, err := os.Stat(cfgPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode: %v %v", info, err)
	}
}
