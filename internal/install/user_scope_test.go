package install_test

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/repos"
)

func verifyUser(t *testing.T, target install.Target) install.Report {
	t.Helper()
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := install.Verify(target, entries)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func reconcileUser(t *testing.T, target install.Target) install.ReconcileReport {
	t.Helper()
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := install.Reconcile(target, entries)
	if err != nil || !rep.OK() {
		t.Fatalf("reconcile = %+v, %v", rep.Refused, err)
	}
	return rep
}

func assetState(rep install.Report, path string) install.State {
	for _, a := range rep.Assets {
		if a.Path == path {
			return a.State
		}
	}
	return ""
}

// The user install lands under ~/.lotan/user-assets with its formulas in
// ~/.beads/formulas, every installed core file it names resolves from any
// directory, verify is clean, and a hand edit is Modified.
func TestUserInstallIsAbsoluteAndVerifiesClean(t *testing.T) {
	home := consumerHome(t)
	target := installUserCore(t, config.UserLayout(home))
	core := filepath.Join(home, ".lotan", "user-assets")
	formula := filepath.Join(home, ".beads", "formulas", "lotan-build.formula.toml")
	for _, p := range []string{
		filepath.Join(core, ".lotan", "workflows", "lotan-build.md"),
		formula,
		filepath.Join(core, "rendered", ".agents", "skills", "lotan-build", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("user install lacks %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".lotan", "skills")); !os.IsNotExist(err) {
		t.Errorf("the user install wrote the legacy home-root core: %v", err)
	}
	refs := 0
	for _, p := range []string{formula, filepath.Join(core, ".lotan", "workflows", "lotan-build.md")} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range regexp.MustCompile(regexp.QuoteMeta(core)+`/\.lotan/[A-Za-z0-9._/-]+[A-Za-z0-9_-]`).FindAll(data, -1) {
			refs++
			if _, err := os.Stat(string(ref)); err != nil {
				t.Errorf("%s names %s, which does not resolve: %v", filepath.Base(p), ref, err)
			}
		}
	}
	if refs == 0 {
		t.Fatal("the installed formula and workflow name no absolute core file")
	}
	if rep := verifyUser(t, target); !rep.Clean() {
		t.Fatalf("verify after install is not clean: %+v", rep.Counts())
	}
	edited := ".lotan/workflows/lotan-build.md"
	if err := os.WriteFile(target.Path(edited), []byte("hand edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := assetState(verifyUser(t, target), edited); got != install.Modified {
		t.Fatalf("hand-edited %s is %q, want modified", edited, got)
	}
}

// registerConsumer makes a registered consumer repository (origin) with a
// rendered root, and returns its layout.
func registerConsumer(t *testing.T, origin string) config.Layout {
	t.Helper()
	layout, err := config.ResolveLayout(gitRepo(t, origin))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.Touch(layout, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(layout.RepoDir, config.RenderedDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	return layout
}

func addOpsPersona(t *testing.T, layout config.Layout, body string) {
	t.Helper()
	writeFile(t, filepath.Join(layout.RepoLayerDir, "overlay.toml"), "[personas.ops]\ndescription = \"Ops\"\nrole = \"author\"\ntier = \"balanced\"\n", 0o600)
	writeFile(t, filepath.Join(layout.RepoLayerDir, "personas", "ops.md"), body, 0o600)
}

// An overlay persona of a registered repository installs a namespaced agy
// agent per repository; removing the overlay retires it at the next
// reconcile, and an unmarked agy-ovl-* file is reported, never removed.
func TestUserInstallPublishesAndRetiresOverlayAgyAgents(t *testing.T) {
	home := consumerHome(t)
	one := registerConsumer(t, "https://github.com/acme/one.git")
	two := registerConsumer(t, "https://github.com/acme/two.git")
	addOpsPersona(t, one, "# Ops for one\n")
	addOpsPersona(t, two, "# Ops for two\n")
	target := installUserCore(t, config.UserLayout(home))

	agents := filepath.Join(home, ".gemini", "config", "plugins", "lotan", "agents")
	fileOne := filepath.Join(agents, "agy-ovl-"+adapters.AgyOverlayHash("acme/one")+"-ops.md")
	fileTwo := filepath.Join(agents, "agy-ovl-"+adapters.AgyOverlayHash("acme/two")+"-ops.md")
	for file, key := range map[string]string{fileOne: "acme/one", fileTwo: "acme/two"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s's overlay agy agent: %v", key, err)
		}
		if !bytes.Contains(data, []byte("<!-- lotan-overlay-repo: "+key+" -->")) || !bytes.Contains(data, []byte("repos/"+key+"/personas/ops.md")) {
			t.Errorf("%s's agent does not carry its own repository:\n%s", key, data)
		}
	}
	if rep := verifyUser(t, target); !rep.Clean() {
		t.Fatalf("verify with overlay agy agents is not clean: %+v", rep.Counts())
	}

	stray := filepath.Join(agents, "agy-ovl-deadbeef-mine.md")
	writeFile(t, stray, "my own agent\n", 0o600)
	for _, f := range []string{"overlay.toml", "personas/ops.md"} {
		if err := os.Remove(filepath.Join(one.RepoLayerDir, f)); err != nil {
			t.Fatal(err)
		}
	}
	strayRel := adapters.UserAgyOverlayPrefix + "deadbeef-mine.md"
	goneRel := adapters.UserAgyOverlayPath(adapters.AgyOverlayHash("acme/one"), "ops")
	if rep := verifyUser(t, target); assetState(rep, goneRel) != install.Unexpected || assetState(rep, strayRel) != install.Unexpected {
		t.Fatalf("verify after removing the overlay: %s %q, %s %q; want both unexpected", goneRel, assetState(rep, goneRel), strayRel, assetState(rep, strayRel))
	}
	rep := reconcileUser(t, target)
	if !slices.Contains(rep.Retired, goneRel) || slices.Contains(rep.Retired, strayRel) {
		t.Fatalf("reconcile retired %v; want %s and not the unmarked %s", rep.Retired, goneRel, strayRel)
	}
	if _, err := os.Stat(fileOne); !os.IsNotExist(err) {
		t.Errorf("the retired agent is still there: %v", err)
	}
	if _, err := os.Stat(fileTwo); err != nil {
		t.Errorf("the other repository's agent went away: %v", err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("the unmarked agent was removed: %v", err)
	}
	if got := assetState(rep.After, strayRel); got != install.Unexpected {
		t.Errorf("the unmarked agent is %q after reconcile, want unexpected", got)
	}
}

// The legacy home-root core is retired by a user install except a file the
// user edited, which verify reports.
func TestUserInstallRetiresTheLegacyHomeRootCore(t *testing.T) {
	home := consumerHome(t)
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	copyOf := func(p string) archive.Entry {
		i := slices.IndexFunc(es, func(e archive.Entry) bool { return e.Path == p })
		if i < 0 {
			t.Fatalf("payload lacks %s", p)
		}
		return es[i]
	}
	build := copyOf(".lotan/skills/lotan-research.md")
	writeFile(t, filepath.Join(home, filepath.FromSlash(build.Path)), string(build.Content), 0o644)
	adapter := copyOf(".lotan/adapters/adapter.toml")
	writeFile(t, filepath.Join(home, filepath.FromSlash(adapter.Path)), string(adapter.Content), 0o644)
	wrapper := filepath.Join(home, ".lotan", "pi-resources", "skills", "lotan-skill-author", "SKILL.md")
	writeFile(t, wrapper, "---\nname: x\n---\n"+adapters.GeneratedMarker+"\n", 0o644)
	edited := filepath.Join(home, ".lotan", "scripts", "x.py")
	writeFile(t, edited, "print('mine')\n", 0o755)
	unrelated := filepath.Join(home, ".lotan", "config.toml")
	writeFile(t, unrelated, "[ux]\n", 0o600)

	target := installUserCore(t, config.UserLayout(home))
	for _, gone := range []string{filepath.Join(home, ".lotan", "skills"), filepath.Join(home, ".lotan", "adapters"), filepath.Join(home, ".lotan", "pi-resources")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s survived the retirement: %v", gone, err)
		}
	}
	for _, kept := range []string{edited, unrelated} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
	rep := verifyUser(t, target)
	if !slices.Equal(rep.LegacyUserCore, []string{edited}) || !rep.Clean() {
		t.Fatalf("verify legacy user core = %v (clean %v), want only %s", rep.LegacyUserCore, rep.Clean(), edited)
	}
}

// A legacy home-root file holding an older release's unedited payload copy is
// retired even though the current payload changed that file: an upgrade from
// v0.19.0 must leave no legacy-user-core finding for the health probe's
// verify (lotan-3yyzy.19).
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope core, formula and rendered roots
// @spec-drift-reviewed: lotan-3yyzy.21
func TestUserInstallRetiresAnOlderReleaseLegacyCopy(t *testing.T) {
	home := consumerHome(t)
	old, err := os.ReadFile(filepath.Join("testdata", "legacy-v0.19.0-lotan-persona-author.md.golden"))
	if err != nil {
		t.Fatal(err)
	}
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	const rel = ".lotan/skills/lotan-persona-author.md"
	if i := slices.IndexFunc(es, func(e archive.Entry) bool { return e.Path == rel }); i >= 0 && bytes.Equal(es[i].Content, old) {
		t.Fatalf("the fixture equals the current payload's %s; it no longer exercises an older release's copy", rel)
	}
	legacy := filepath.Join(home, filepath.FromSlash(rel))
	writeFile(t, legacy, string(old), 0o644)
	edited := filepath.Join(home, ".lotan", "skills", "lotan-video.md")
	writeFile(t, edited, string(old)+"\nmine\n", 0o644)

	target := installUserCore(t, config.UserLayout(home))
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		t.Errorf("the v0.19.0 copy survived the retirement: %v", err)
	}
	rep := verifyUser(t, target)
	if !slices.Equal(rep.LegacyUserCore, []string{edited}) {
		t.Fatalf("verify legacy user core = %v, want only the edited %s", rep.LegacyUserCore, edited)
	}
}

// A global overlay's append adapter inlines the core body and its formula
// lands in ~/.beads/formulas, both naming core files by absolute path, and
// verify judges them clean.
func TestUserInstallRewritesGlobalOverlayRefs(t *testing.T) {
	home := consumerHome(t)
	layout := config.UserLayout(home)
	writeFile(t, filepath.Join(layout.UserLayerDir, "overlay.toml"),
		"[personas.build-orchestrator]\nmode = \"append\"\n[formulas.lotan-local]\ndescription = \"Local\"\n", 0o600)
	writeFile(t, filepath.Join(layout.UserLayerDir, "personas", "build-orchestrator.md"), "Also run the checks.\n", 0o600)
	writeFile(t, filepath.Join(layout.UserLayerDir, "formulas", "lotan-local.formula.toml"),
		"formula = 'lotan-local'\n# follow .lotan/workflows/lotan-build.md\n", 0o600)
	target := installUserCore(t, layout)
	abs := filepath.Join(home, ".lotan", "user-assets", ".lotan", "workflows", "lotan-build.md")
	for _, p := range []string{
		filepath.Join(home, ".lotan", "user-assets", "rendered", ".agents", "agents", "build-orchestrator.md"),
		filepath.Join(home, ".beads", "formulas", "lotan-local.formula.toml"),
	} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte(abs)) || regexp.MustCompile("[`\\s]\\.lotan/workflows/lotan-build\\.md").Match(data) {
			t.Errorf("%s keeps a repo-relative core ref or lacks %s:\n%s", p, abs, data)
		}
	}
	if rep := verifyUser(t, target); !rep.Clean() {
		t.Fatalf("verify after install is not clean: %+v", rep.Counts())
	}
}
