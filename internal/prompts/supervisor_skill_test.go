package prompts

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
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
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Independent supervisor-skill fingerprinting
func TestSupervisorSkillMovesIndependently(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	root := cfg.RepoRoot
	core := CoreRoot(cfg)
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	// A supervisor list that names the skill body must still not couple.
	cfg.Prompts.Supervisor = []string{".lotan/skills/lotan-scheduler.md"}
	write(t, core, ".lotan/skills/lotan-scheduler.md", "scheduler")
	write(t, core, ".lotan/workflows/lotan-build.md", "worker")

	edits := map[string]string{
		"body":      filepath.Join(core, skillBody),
		"alerts":    filepath.Join(core, alertsBody),
		"leaf":      filepath.Join(core, alertsLeaf),
		"global":    filepath.Join(home, ".lotan", "overlay", overlayAlert),
		"repo-user": filepath.Join(layout.RepoLayerDir, overlayAlert),
		"manifest":  filepath.Join(home, ".lotan", "overlay", "overlay.toml"),
	}
	for _, name := range []string{"body", "alerts", "leaf", "global", "repo-user"} {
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

// TestSupervisorSkillAutoDiscoversPluginSkills: any lotan-supervisor-*.md, any
// lotan-supervisor-*/references/*.md and their user overlays move SupervisorSkill
// without a code change, and never the compaction fingerprint.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Auto-fingerprinting of all supervisor plugin skills and overlays
func TestSupervisorSkillAutoDiscoversPluginSkills(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	core := CoreRoot(cfg)
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Prompts.Supervisor = []string{".lotan/skills/lotan-scheduler.md"}
	write(t, core, ".lotan/skills/lotan-scheduler.md", "scheduler")

	for name, path := range map[string]string{
		"closeout":    filepath.Join(core, ".lotan/skills/lotan-supervisor-closeout.md"),
		"vault leaf":  filepath.Join(core, ".lotan/skills/lotan-supervisor-vault/references/runbook.md"),
		"hygiene ovl": filepath.Join(home, ".lotan", "overlay", "skills/lotan-supervisor-host-hygiene.md"),
		"deploy leaf": filepath.Join(layout.RepoLayerDir, "skills/lotan-supervisor-deploy/references/x.md"),
	} {
		write(t, "/", path, "one")
		before := Resolve(cfg)
		write(t, "/", path, "two")
		after := Resolve(cfg)
		if before.SupervisorSkill == "" || after.SupervisorSkill == before.SupervisorSkill {
			t.Errorf("%s edit did not move SupervisorSkill", name)
		}
		if after.Supervisor != before.Supervisor {
			t.Errorf("%s edit moved Supervisor", name)
		}
		if !slices.Contains(after.SupervisorSkillPaths, path) {
			t.Errorf("%s: %s missing from %v", name, path, after.SupervisorSkillPaths)
		}
	}
}

// TestSupervisorSkillCustomPlugins: an enabled custom plugin's skill file,
// absolute, ~-relative or repo-relative, is fingerprinted; a disabled one's is
// not.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Auto-fingerprinting of all supervisor plugin skills and overlays
func TestSupervisorSkillCustomPlugins(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	write(t, CoreRoot(cfg), skillBody, "body")
	abs := write(t, t.TempDir(), "abs.md", "one")
	tilde := write(t, home, "tilde.md", "one")
	rel := write(t, cfg.RepoRoot, "plugins/rel.md", "one")
	off := write(t, t.TempDir(), "off.md", "one")
	cfg.Supervisor.Plugins = map[string]config.SupervisorCustomPlugin{
		"abs":   {Enabled: true, Skill: abs},
		"tilde": {Enabled: true, Skill: "~/tilde.md"},
		"rel":   {Enabled: true, Skill: "plugins/rel.md"},
		"off":   {Enabled: false, Skill: off},
	}

	for name, path := range map[string]string{"abs": abs, "tilde": tilde, "rel": rel} {
		write(t, "/", path, "one")
		before := Resolve(cfg)
		write(t, "/", path, "two")
		after := Resolve(cfg)
		if after.SupervisorSkill == before.SupervisorSkill {
			t.Errorf("enabled %s plugin skill edit did not move SupervisorSkill", name)
		}
		if !slices.Contains(after.SupervisorSkillPaths, path) {
			t.Errorf("%s: %s missing from %v", name, path, after.SupervisorSkillPaths)
		}
	}

	before := Resolve(cfg)
	write(t, "/", off, "two")
	after := Resolve(cfg)
	if after.SupervisorSkill != before.SupervisorSkill || slices.Contains(after.SupervisorSkillPaths, off) {
		t.Error("disabled plugin skill edit moved SupervisorSkill")
	}
}

func TestSupervisorSkillHomeLocalOverlay(t *testing.T) {
	cfg := baseConfig(t)
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(layout.RepoLayerDir, overlayAlert)
	write(t, "/", path, "one")
	before := Resolve(cfg)
	write(t, "/", path, "two")
	after := Resolve(cfg)
	if before.SupervisorSkill == "" || before.SupervisorSkill == after.SupervisorSkill {
		t.Fatal("repo-user overlay edit did not move SupervisorSkill")
	}
}

// TestSupervisorSkillIgnoresUnrelatedFiles: an overlay manifest alone, a
// non-markdown leaf, a nested leaf and a linked leaf are not the skill surface.
func TestSupervisorSkillIgnoresUnrelatedFiles(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	core := CoreRoot(cfg)
	write(t, core, skillBody, "body")
	want := Resolve(cfg)

	write(t, "/", filepath.Join(home, ".lotan", "overlay", "overlay.toml"), "x")
	write(t, core, ".lotan/skills/lotan-supervisor-alerts/references/notes.txt", "x")
	write(t, core, ".lotan/skills/lotan-supervisor-alerts/references/sub/deep.md", "x")
	write(t, core, ".lotan/skills/lotan-scheduler.md", "x")
	outside := write(t, t.TempDir(), "outside.md", "x")
	if err := os.Symlink(outside, filepath.Join(core, ".lotan/skills/lotan-supervisor-alerts/references/link.md")); err != nil {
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

// TestSupervisorSkillIgnoresTheCheckout: ResolveAt reads the core root and user
// overlays; committed .agents/overlay/ and checkout skill bodies are ignored in
// every mode.
func TestSupervisorSkillIgnoresTheCheckout(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	checkout := cfg.RepoRoot
	core := config.UserLayout(home).UserCoreRoot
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

// TestSupervisorSkillOutsideRepoScope: with no repository, the surface is the
// user's own assets, overlay and ~-relative plugin skills. A decoy .lotan/ and a
// relative plugin skill in the CWD are never read, and any included file moves
// the digest.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#User-scoped `SupervisorSkill` fingerprinting outside repository scope
func TestSupervisorSkillOutsideRepoScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")

	cwd := t.TempDir()
	write(t, cwd, skillBody, "decoy body")
	write(t, cwd, "plugins/rel.md", "decoy plugin")
	t.Chdir(cwd)

	assets := filepath.Join(".lotan", "user-assets")
	body := write(t, home, filepath.Join(assets, skillBody), "user body")
	alerts := write(t, home, filepath.Join(".lotan", "overlay", overlayAlert), "user overlay")
	custom := write(t, home, "plugins/custom.md", "custom plugin")

	cfg := config.Config{}
	cfg.Supervisor.Plugins = map[string]config.SupervisorCustomPlugin{
		"tilde": {Enabled: true, Skill: "~/plugins/custom.md"},
		"rel":   {Enabled: true, Skill: "plugins/rel.md"},
	}

	before := Resolve(cfg)
	want := []string{body, alerts, custom}
	got := slices.Clone(before.SupervisorSkillPaths)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("SupervisorSkillPaths = %v, want exactly %v", got, want)
	}
	if before.SupervisorSkill == "" {
		t.Fatal("expected a non-empty SupervisorSkill outside repo scope")
	}
	write(t, cwd, skillBody, "decoy body edited")
	write(t, cwd, "plugins/rel.md", "decoy plugin edited")
	if after := Resolve(cfg); after.SupervisorSkill != before.SupervisorSkill {
		t.Fatal("editing CWD decoys moved SupervisorSkill outside repo scope")
	}
	originals := map[string]string{body: "user body", alerts: "user overlay", custom: "custom plugin"}
	for path, original := range originals {
		write(t, "/", path, "edited")
		if after := Resolve(cfg); after.SupervisorSkill == before.SupervisorSkill {
			t.Errorf("edit to %s did not move SupervisorSkill", path)
		}
		write(t, "/", path, original)
		if restored := Resolve(cfg); restored.SupervisorSkill != before.SupervisorSkill {
			t.Errorf("restoring %s did not restore the digest", path)
		}
	}
}
