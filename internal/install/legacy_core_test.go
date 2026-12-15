package install

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

const lotanAdapterConfig = `
[targets.pi]
skills = ".agents/skills/{name}/SKILL.md"
workflows = ".agents/skills/{name}/SKILL.md"
personas = ".agents/agents/{name}.md"

[descriptions]
alpha = "desc"

[persona.pi.alpha]
effort = "high"
model = "m/x"
`

const lotanTiers = `
default_provider = "p"

[tiers.cheap.p]
model = "cheap-model"
effort = "low"

[personas.alpha]
tier = "cheap"
`

// lotanPayload is a minimal payload rooted at .lotan/ that ships lotan-*
// assets: enough for adapters.OutputPatterns, so Verify scans adapter outputs.
func lotanPayload(t *testing.T) []archive.Entry {
	t.Helper()
	tmpl := func(kind string) string {
		return "---\nname: \"{{name}}\"\n---\n" + adapters.LotanGeneratedMarker + "\n" + kind + " {{name}}\n"
	}
	persona := "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + adapters.LotanGeneratedMarker + "\n{{name}}\n"
	files := map[string]string{
		".lotan/adapters/adapter.toml":               lotanAdapterConfig,
		".lotan/adapters/tiers.toml":                 lotanTiers,
		".lotan/adapters/templates/skill.md.tmpl":    tmpl("skill"),
		".lotan/adapters/templates/workflow.md.tmpl": tmpl("workflow"),
		".lotan/adapters/templates/persona.md.tmpl":  persona,
		".lotan/skills/lotan-a.md":                   "x",
		".lotan/personas/alpha.md":                   "x",
		".beads/formulas/lotan-a.formula.toml":       "formula = 'lotan-a'\n",
		".beads/formulas/mol-lotan-b.formula.toml":   "formula = 'mol-lotan-b'\n",
	}
	var entries []archive.Entry
	for p, c := range files {
		entries = append(entries, archive.Entry{Path: p, Content: []byte(c)})
	}
	rendered, err := adapters.Render(entries)
	if err != nil {
		t.Fatalf("render the lotan payload's adapters: %v", err)
	}
	return append(entries, rendered...)
}

func lotanRoots(t *testing.T) {
	t.Helper()
	old := payloadRoots
	t.Cleanup(func() { payloadRoots = old })
	payloadRoots = func() []string {
		return []string{".lotan/adapters/adapter.toml", ".lotan/adapters/tiers.toml", ".lotan/adapters/templates", ".lotan/skills", ".lotan/personas", ".beads/formulas"}
	}
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// A repository still holding a .shachar/ install is upgraded in place by a
// lotan-* payload: the new assets are written, and what the old payload
// generated and the new one obsoletes is removed, nothing else.
func TestReconcileUpgradesLegacyShacharInstallToLotanPayload(t *testing.T) {
	lotanRoots(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir()}
	legacyMarked := adapters.LegacyGeneratedMarker + "\nold\n"
	obsolete := []string{
		".agents/skills/shachar-a/SKILL.md",
		".shachar/agy-agents/agy-shachar-research.md",
	}
	for _, p := range obsolete {
		writeAt(t, tg.Path(p), []byte(legacyMarked))
	}
	formulas := []string{".beads/formulas/shachar-old.formula.toml", ".beads/formulas/mol-shachar-old.formula.toml"}
	for _, p := range formulas {
		writeAt(t, tg.Path(p), []byte("formula = 'old'\n"))
	}
	kept := map[string]string{
		".shachar/skills/shachar-a.md":         "legacy source stays",
		".agents/skills/shachar-mine/SKILL.md": "user authored, no marker",
		".beads/formulas/custom.formula.toml":  "someone else's formula",
		".agents/skills/other-tool/SKILL.md":   adapters.LegacyGeneratedMarker + "\nnot shachar-named\n",
	}
	for p, c := range kept {
		writeAt(t, tg.Path(p), []byte(c))
	}

	entries := lotanPayload(t)
	r := mustReconcile(t, tg, entries)
	if !r.Installed {
		t.Fatal("an existing .shachar/ install was not recognised: Installed = false")
	}
	if !r.OK() {
		t.Fatalf("refusals: %v", r.Refused)
	}
	for _, p := range []string{".lotan/skills/lotan-a.md", ".beads/formulas/lotan-a.formula.toml", ".agents/skills/lotan-a/SKILL.md"} {
		if !slices.Contains(r.Written, p) {
			t.Errorf("%s not written; Written = %v", p, r.Written)
		}
	}
	for _, p := range append(slices.Clone(obsolete), formulas...) {
		if exists(t, tg.Path(p)) {
			t.Errorf("obsolete %s was not removed", p)
		}
		if !slices.Contains(r.Removed, p) {
			t.Errorf("%s missing from Removed %v", p, r.Removed)
		}
	}
	for p, c := range kept {
		if got := readFile(t, tg.Path(p)); got != c {
			t.Errorf("%s changed to %q", p, got)
		}
	}
	if !exists(t, tg.Path(".agents/skills")) || exists(t, tg.Path(".agents/skills/shachar-a")) {
		t.Error("the emptied shachar-a wrapper directory should be gone and its parent kept")
	}
}

func TestReconcileLeavesLegacyWrapperBehindSymlink(t *testing.T) {
	lotanRoots(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir()}
	outside := t.TempDir()
	victim := outside + "/SKILL.md"
	writeAt(t, victim, []byte(adapters.LegacyGeneratedMarker+"\nforeign\n"))
	writeAt(t, tg.Path(".shachar/skills/seed.md"), []byte("x"))
	if err := os.MkdirAll(tg.Path(".agents/skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, tg.Path(".agents/skills/shachar-link")); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, tg, lotanPayload(t))
	if got := readFile(t, victim); got != adapters.LegacyGeneratedMarker+"\nforeign\n" {
		t.Fatalf("a file reached through a symlink was changed: %q", got)
	}
}

// A repository with nothing from either payload is not an install to reconcile.
func TestReconcileLotanPayloadIgnoresEmptyRoot(t *testing.T) {
	lotanRoots(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir()}
	r := mustReconcile(t, tg, lotanPayload(t))
	if r.Installed || len(r.Written) != 0 {
		t.Fatalf("Installed = %t, Written = %v; want nothing written into an empty root", r.Installed, r.Written)
	}
}

// Both spellings of the overlay source marker manage a materialized formula.
func TestIsOverlayFormulaAcceptsEitherMarker(t *testing.T) {
	const p = ".beads/formulas/extra.formula.toml"
	for _, marker := range []string{"# lotan-overlay-source: ", "# shachar-overlay-source: "} {
		e := archive.Entry{Path: p, Content: []byte(marker + ".agents/overlay/formulas/extra.formula.toml\nformula = 'extra'\n")}
		if !IsOverlayFormula(e) {
			t.Errorf("a formula marked %q is not an overlay formula", marker)
		}
	}
	other := archive.Entry{Path: p, Content: []byte("# lotan-overlay-source: .agents/overlay/formulas/other.formula.toml\n")}
	if IsOverlayFormula(other) {
		t.Error("a marker naming another source managed this path")
	}
}

// A .lotan/ harness bundle installs into the same user directory as the legacy
// .shachar/ one.
func TestLotanHarnessEntriesInstallIntoUserDirectories(t *testing.T) {
	home := harnessEnv(t)
	tg := Target{Scope: ScopeUser, Root: home, Harness: resolveHarnessDirs(home)}
	for _, p := range []string{".lotan/harness/pi/extensions/lotan/index.js", ".shachar/harness/pi/extensions/lotan/index.js"} {
		root, rel := tg.Split(p)
		if root != tg.Harness.Pi || rel != "extensions/lotan/index.js" {
			t.Errorf("Split(%s) = %q, %q; want the Pi directory and extensions/lotan/index.js", p, root, rel)
		}
		if !IsHarnessPath(p) || !isLotanEntry(p) {
			t.Errorf("%s is not a harness path of the Lotan bundle", p)
		}
	}
}
