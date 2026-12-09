package runrecord

import (
	"encoding/json"
	"strings"
	"testing"
)

func goldenComponents() Components {
	return Components{
		ShacharVersion: ptr("1.2.3"),
		Harness:        &Harness{Name: "pi", Version: "0.9.0"},
		Personas: []PersonaRow{
			{Persona: "senior-engineer", Provider: "anthropic", Model: "opus", Effort: "high", Tier: "heavy"},
			{Persona: "mid-engineer", Provider: "openai", Model: "gpt", Effort: "medium", Tier: "balanced"},
		},
		Files: []FileHash{
			{Path: ".beads/formulas/b.toml", SHA256: "bb"},
			{Path: ".beads/formulas/a.toml", SHA256: "aa"},
		},
	}
}

// The canonical bytes and composite are pinned: an accidental change of the
// canonical form changes every stored fingerprint and must fail here. The
// composite was computed independently with sha256sum over these bytes.
const (
	goldenCanonical = `{"files":[{"path":".beads/formulas/a.toml","sha256":"aa"},{"path":".beads/formulas/b.toml","sha256":"bb"}],` +
		`"harness":{"name":"pi","version":"0.9.0"},` +
		`"personas":[{"effort":"medium","model":"gpt","persona":"mid-engineer","provider":"openai","tier":"balanced"},` +
		`{"effort":"high","model":"opus","persona":"senior-engineer","provider":"anthropic","tier":"heavy"}],` +
		`"shachar_version":"1.2.3"}`
	goldenComposite = "327522d2e81a3fad81831f318a0fc59e940c2fd7bfac6683f93ad3390c1832ac"
)

func TestGoldenCanonicalForm(t *testing.T) {
	if got := string(canonicalBytes(goldenComponents())); got != goldenCanonical {
		t.Fatalf("canonical bytes changed:\n got %s\nwant %s", got, goldenCanonical)
	}
	fp := ComputeFingerprint(goldenComponents())
	if fp.Composite != goldenComposite {
		t.Fatalf("composite = %s, want %s", fp.Composite, goldenComposite)
	}
	if fp.Composite12 != goldenComposite[:12] {
		t.Fatalf("composite12 = %s, want the first 12 characters", fp.Composite12)
	}
}

func TestAbsentComponentsAreNull(t *testing.T) {
	if got := string(canonicalBytes(Components{})); got != `{"files":null,"harness":null,"personas":[],"shachar_version":null}` {
		t.Fatalf("empty components canonical = %s", got)
	}
}

func TestRowOrderAndDuplicatesDoNotChangeComposite(t *testing.T) {
	base := ComputeFingerprint(goldenComponents())
	c := goldenComponents()
	c.Personas = []PersonaRow{c.Personas[1], c.Personas[0], c.Personas[1]}
	c.Files = []FileHash{c.Files[1], c.Files[0], c.Files[0]}
	got := ComputeFingerprint(c)
	if got.Composite != base.Composite || got.Composite12 != base.Composite12 {
		t.Fatalf("permuted rows changed composite: %s vs %s", got.Composite, base.Composite)
	}
	// Sorting is by every field in order, not by persona alone.
	c = Components{Personas: []PersonaRow{
		{Persona: "p", Provider: "x", Model: "m2"}, {Persona: "p", Provider: "x", Model: "m1"},
	}}
	if !strings.Contains(string(canonicalBytes(c)), `"model":"m1"`) ||
		strings.Index(string(canonicalBytes(c)), `"m1"`) > strings.Index(string(canonicalBytes(c)), `"m2"`) {
		t.Fatalf("personas not sorted by all fields: %s", canonicalBytes(c))
	}
}

func TestComputeDoesNotMutateInput(t *testing.T) {
	c := goldenComponents()
	ComputeFingerprint(c)
	if c.Files[0].Path != ".beads/formulas/b.toml" || c.Personas[0].Persona != "senior-engineer" {
		t.Fatalf("input reordered: %+v", c)
	}
}

func TestEachComponentChangesComposite(t *testing.T) {
	base := ComputeFingerprint(goldenComponents()).Composite
	mutations := map[string]func(*Components){
		"shachar version": func(c *Components) { c.ShacharVersion = ptr("1.2.4") },
		"harness version": func(c *Components) { c.Harness = &Harness{Name: "pi", Version: "0.9.1"} },
		"one model":       func(c *Components) { c.Personas[0].Model = "sonnet" },
		"one file hash":   func(c *Components) { c.Files[0].SHA256 = "cc" },
		"extra file":      func(c *Components) { c.Files = append(c.Files, FileHash{Path: "z", SHA256: "zz"}) },
	}
	for name, mutate := range mutations {
		c := goldenComponents()
		mutate(&c)
		if got := ComputeFingerprint(c).Composite; got == base {
			t.Errorf("%s did not change the composite", name)
		}
	}
}

func TestAbsentDiffersFromEmpty(t *testing.T) {
	var absent, empty Components
	empty.Harness = &Harness{}
	if ComputeFingerprint(absent).Composite == ComputeFingerprint(empty).Composite {
		t.Error("nil Harness hashes like an empty harness")
	}
	absent, empty = Components{}, Components{Files: []FileHash{}}
	if ComputeFingerprint(absent).Composite == ComputeFingerprint(empty).Composite {
		t.Error("nil Files hash like empty Files")
	}
	absent, empty = Components{}, Components{ShacharVersion: ptr("")}
	if ComputeFingerprint(absent).Composite == ComputeFingerprint(empty).Composite {
		t.Error("nil ShacharVersion hashes like an empty version")
	}
}

func TestDriftNeverEntersTheComposite(t *testing.T) {
	fp := ComputeFingerprint(goldenComponents())
	if fp.Drift == nil || len(fp.Drift) != 0 {
		t.Fatalf("ComputeFingerprint drift = %#v, want empty non-nil", fp.Drift)
	}
	withDrift := fp
	withDrift.Drift = []DriftRow{{Ordinal: 2, ShacharVersion: ptr("9"), Files: []FileHash{{Path: "a", SHA256: "1"}}}}
	// Re-deriving from the components alone gives the same values whatever
	// drift a fold attached afterwards.
	again := ComputeFingerprint(goldenComponents())
	if again.Composite != withDrift.Composite || again.Composite12 != withDrift.Composite12 {
		t.Fatal("composite depends on drift")
	}
}

func TestFingerprintJSONKeys(t *testing.T) {
	b, err := json.Marshal(ComputeFingerprint(Components{}))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"shachar_version", "harness", "personas", "files", "drift", "composite", "composite12"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing key %s", k)
		}
	}
	if len(m) != 7 {
		t.Errorf("%d keys, want 7", len(m))
	}
	if string(m["files"]) != "null" || string(m["harness"]) != "null" || string(m["drift"]) != "[]" {
		t.Errorf("absent components: files=%s harness=%s drift=%s", m["files"], m["harness"], m["drift"])
	}
}

func TestCanonicalStringsAreNotHTMLEscaped(t *testing.T) {
	got := string(canonicalBytes(Components{ShacharVersion: ptr("a<b>&c")}))
	if !strings.Contains(got, `"a<b>&c"`) {
		t.Fatalf("canonical bytes escape HTML: %s", got)
	}
}
