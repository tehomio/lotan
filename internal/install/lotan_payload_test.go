package install

import (
	"path/filepath"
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
		return "---\nname: \"{{name}}\"\n---\n" + adapters.GeneratedMarker + "\n" + kind + " {{name}}\n"
	}
	persona := "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + adapters.GeneratedMarker + "\n{{name}}\n"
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

// A repository with nothing from either payload is not an install to reconcile.
func TestReconcileLotanPayloadIgnoresEmptyRoot(t *testing.T) {
	lotanRoots(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir()}
	r := mustReconcile(t, tg, lotanPayload(t))
	if r.Installed || len(r.Written) != 0 {
		t.Fatalf("Installed = %t, Written = %v; want nothing written into an empty root", r.Installed, r.Written)
	}
}

// Only the lotan spelling of the overlay source marker manages a materialized
// formula; the pre-rename shachar spelling does not.
func TestIsOverlayFormulaAcceptsOnlyTheLotanMarker(t *testing.T) {
	const p = ".beads/formulas/extra.formula.toml"
	const source = ".agents/overlay/formulas/extra.formula.toml\nformula = 'extra'\n"
	if e := (archive.Entry{Path: p, Content: []byte("# lotan-overlay-source: " + source)}); !IsOverlayFormula(e) {
		t.Error("a formula carrying the lotan marker is not an overlay formula")
	}
	if e := (archive.Entry{Path: p, Content: []byte("# shachar-overlay-source: " + source)}); IsOverlayFormula(e) {
		t.Error("a formula carrying the legacy shachar marker is an overlay formula")
	}
	other := archive.Entry{Path: p, Content: []byte("# lotan-overlay-source: .agents/overlay/formulas/other.formula.toml\n")}
	if IsOverlayFormula(other) {
		t.Error("a marker naming another source managed this path")
	}
}

// A repository holding only a legacy .shachar/ install is not an install of the
// lotan payload: nothing is written into it and its files are left alone.
func TestReconcileIgnoresLegacyShacharInstall(t *testing.T) {
	lotanRoots(t)
	root := t.TempDir()
	writeAt(t, filepath.Join(root, ".shachar/skills/shachar-a.md"), []byte("legacy source stays"))
	r := mustReconcile(t, Target{Scope: ScopeRepo, Root: root}, lotanPayload(t))
	if r.Installed || len(r.Written) != 0 || len(r.Removed) != 0 {
		t.Fatalf("Installed = %t, Written = %v, Removed = %v; want a legacy .shachar/ install left untouched", r.Installed, r.Written, r.Removed)
	}
	if got := readFile(t, filepath.Join(root, ".shachar/skills/shachar-a.md")); got != "legacy source stays" {
		t.Fatalf("legacy file changed: %q", got)
	}
}

// A .shachar/ harness bundle is not a harness path; only .lotan/ installs into
// the user directories.
func TestHarnessEntriesInstallIntoUserDirectoriesFromLotanOnly(t *testing.T) {
	home := harnessEnv(t)
	tg := Target{Scope: ScopeUser, Root: home, Harness: resolveHarnessDirs(home)}
	p := ".lotan/harness/pi/extensions/lotan/index.js"
	root, rel := tg.Split(p)
	if root != tg.Harness.Pi || rel != "extensions/lotan/index.js" {
		t.Errorf("Split(%s) = %q, %q; want the Pi directory and extensions/lotan/index.js", p, root, rel)
	}
	if !IsHarnessPath(p) {
		t.Errorf("%s is not a harness path", p)
	}
	if IsHarnessPath(".shachar/harness/pi/extensions/lotan/index.js") {
		t.Error("a legacy .shachar/ harness path is a harness path")
	}
}
