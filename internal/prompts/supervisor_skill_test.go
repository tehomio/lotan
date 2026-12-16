package prompts

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

const (
	skillBody    = ".lotan/skills/lotan-supervisor.md"
	alertsBody   = ".lotan/skills/lotan-supervisor-alerts.md"
	alertsLeaf   = ".lotan/skills/lotan-supervisor-alerts/references/guide.md"
	overlayAlert = "skills/lotan-supervisor-alerts.md"
)

// skillHome isolates HOME so the host's ~/.lotan/overlay never leaks in, and
// returns it.
func skillHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")
	return home
}

// TestSupervisorSkillMovesIndependently: every file of the skill surface moves
// SupervisorSkill and never the compaction or worker fingerprints.
func TestSupervisorSkillMovesIndependently(t *testing.T) {
	home := skillHome(t)
	cfg := baseConfig(t)
	root := cfg.RepoRoot
	// A supervisor list that names the skill body must still not couple.
	cfg.Prompts.Supervisor = []string{".lotan/skills/lotan-scheduler.md"}
	write(t, root, ".lotan/skills/lotan-scheduler.md", "scheduler")
	write(t, root, ".lotan/workflows/lotan-build.md", "worker")

	edits := map[string]string{
		"body":     filepath.Join(root, skillBody),
		"alerts":   filepath.Join(root, alertsBody),
		"leaf":     filepath.Join(root, alertsLeaf),
		"global":   filepath.Join(home, ".lotan", "overlay", overlayAlert),
		"repo":     filepath.Join(root, ".agents", "overlay", overlayAlert),
		"manifest": filepath.Join(home, ".lotan", "overlay", "overlay.toml"),
	}
	for _, name := range []string{"body", "alerts", "leaf", "global", "repo"} {
		path := edits[name]
		write(t, "/", path, "one")
		before := Resolve(cfg)
		write(t, "/", path, "two")
		after := Resolve(cfg)
		if before.SupervisorSkill == "" || after.SupervisorSkill == before.SupervisorSkill {
			t.Errorf("%s edit did not move SupervisorSkill", name)
		}
		if !after.SupervisorSkillChangedFrom(before.SupervisorSkill) {
			t.Errorf("%s edit not reported as changed", name)
		}
		if after.Supervisor != before.Supervisor || after.Worker != before.Worker {
			t.Errorf("%s edit moved Supervisor or Worker", name)
		}
		if !slices.Contains(after.SupervisorSkillPaths, path) {
			t.Errorf("%s: %s missing from %v", name, path, after.SupervisorSkillPaths)
		}
	}

	// overlay.toml beside a matching skill entry is covered; elsewhere not.
	write(t, "/", edits["manifest"], "a")
	before := Resolve(cfg)
	write(t, "/", edits["manifest"], "b")
	if Resolve(cfg).SupervisorSkill == before.SupervisorSkill {
		t.Error("overlay.toml beside a skill did not move SupervisorSkill")
	}
}

func TestSupervisorSkillHomeLocalOverlay(t *testing.T) {
	skillHome(t)
	cfg := baseConfig(t)
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(layout.RepoDir, "overlay", overlayAlert)
	write(t, "/", path, "one")
	before := Resolve(cfg)
	write(t, "/", path, "two")
	after := Resolve(cfg)
	if before.SupervisorSkill == "" || before.SupervisorSkill == after.SupervisorSkill {
		t.Fatal("home-local overlay edit did not move SupervisorSkill")
	}
}

// TestSupervisorSkillIgnoresUnrelatedFiles: an overlay manifest alone, a
// non-markdown leaf, a nested leaf and a linked leaf are not the skill surface.
func TestSupervisorSkillIgnoresUnrelatedFiles(t *testing.T) {
	home := skillHome(t)
	cfg := baseConfig(t)
	root := cfg.RepoRoot
	write(t, root, skillBody, "body")
	want := Resolve(cfg)

	write(t, "/", filepath.Join(home, ".lotan", "overlay", "overlay.toml"), "x")
	write(t, root, ".lotan/skills/lotan-supervisor-alerts/references/notes.txt", "x")
	write(t, root, ".lotan/skills/lotan-supervisor-alerts/references/sub/deep.md", "x")
	write(t, root, ".lotan/skills/lotan-scheduler.md", "x")
	outside := write(t, t.TempDir(), "outside.md", "x")
	if err := os.Symlink(outside, filepath.Join(root, ".lotan/skills/lotan-supervisor-alerts/references/link.md")); err != nil {
		t.Fatal(err)
	}
	if got := Resolve(cfg); got.SupervisorSkill != want.SupervisorSkill || !slices.Equal(got.SupervisorSkillPaths, want.SupervisorSkillPaths) {
		t.Fatalf("unrelated files moved the fingerprint: %v -> %v", want.SupervisorSkillPaths, got.SupervisorSkillPaths)
	}
}

func TestSupervisorSkillAbsentIsEmpty(t *testing.T) {
	skillHome(t)
	got := Resolve(baseConfig(t))
	if got.SupervisorSkill != "" || len(got.SupervisorSkillPaths) != 0 {
		t.Fatalf("no skill files should fingerprint empty: %+v", got)
	}
}

// TestSupervisorSkillStealth: stealth reads the core root, not the checkout,
// and skips the checkout's overlay layer; the other layers still count.
func TestSupervisorSkillStealth(t *testing.T) {
	home := skillHome(t)
	cfg := baseConfig(t)
	cfg.Repo.Mode = config.RepoModeStealth
	checkout := cfg.RepoRoot
	core := filepath.Join(home, ".lotan", config.UserAssetsDirName)
	write(t, checkout, skillBody, "checkout")
	write(t, checkout, ".agents/overlay/"+overlayAlert, "checkout overlay")
	write(t, core, skillBody, "one")

	before := ResolveAt(cfg, core)
	if want := filepath.Join(core, skillBody); !slices.Equal(before.SupervisorSkillPaths, []string{want}) {
		t.Fatalf("paths = %v, want only %s", before.SupervisorSkillPaths, want)
	}
	write(t, checkout, skillBody, "checkout edited")
	write(t, checkout, ".agents/overlay/"+overlayAlert, "checkout overlay edited")
	if ResolveAt(cfg, core).SupervisorSkill != before.SupervisorSkill {
		t.Fatal("checkout files moved the stealth fingerprint")
	}
	write(t, core, skillBody, "two")
	if ResolveAt(cfg, core).SupervisorSkill == before.SupervisorSkill {
		t.Fatal("core root edit did not move the stealth fingerprint")
	}
	write(t, "/", filepath.Join(home, ".lotan", "overlay", overlayAlert), "global")
	if ResolveAt(cfg, core).SupervisorSkill == before.SupervisorSkill {
		t.Fatal("global overlay did not count in stealth mode")
	}
}

func TestSupervisorSkillChangedFrom(t *testing.T) {
	cases := []struct {
		current, recorded string
		want              bool
	}{
		{"a", "", false},
		{"", "a", false},
		{"", "", false},
		{"a", "a", false},
		{"a", "b", true},
	}
	for _, c := range cases {
		if got := (Prompts{SupervisorSkill: c.current}).SupervisorSkillChangedFrom(c.recorded); got != c.want {
			t.Errorf("current=%q recorded=%q: got %v want %v", c.current, c.recorded, got, c.want)
		}
	}
}
