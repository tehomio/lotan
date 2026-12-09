package runrecord

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// provenanceSpawn is a spawn event of the given kind carrying spawn-time
// provenance.
func provenanceSpawn(sec int, name, token, version string, hashes map[string]any) events.Event {
	return ev(sec, name, map[string]any{
		"spawn": token, "persona": "engineer", "provider": "anthropic", "model": "m", "effort": "high",
		"shachar_version": version, "asset_hashes": hashes,
	})
}

func TestDriftIsListedAndGappedOutsideTheComposite(t *testing.T) {
	first := map[string]any{buildFormula: "aa", reviewFormula: "bb", "persona.md": "cc"}
	later := map[string]any{buildFormula: "aa", reviewFormula: "b2", "new.md": "dd"}
	head := []events.Event{
		ev(0, events.RunClaimed, nil),
		provenanceSpawn(1, events.RunSpawned, "s1", "1.0.0", first),
	}
	tail := []events.Event{
		provenanceSpawn(5, events.RunRevived, "s2", "1.1.0", later),
		ev(9, events.RunArchived, nil),
	}
	drifted := Fold(journal(append(slices.Clone(head), tail...)...), Inputs{})
	firstOnly := Fold(journal(append(slices.Clone(head), ev(9, events.RunArchived, nil))...), Inputs{})

	fp := drifted.Fingerprint
	want := []DriftRow{{Ordinal: 2, ShacharVersion: ptr("1.1.0"), Files: []FileHash{
		{Path: reviewFormula, SHA256: "b2"}, {Path: "new.md", SHA256: "dd"}, {Path: "persona.md"},
	}}}
	if len(fp.Drift) != 1 || fp.Drift[0].Ordinal != want[0].Ordinal || *fp.Drift[0].ShacharVersion != "1.1.0" ||
		!slices.Equal(fp.Drift[0].Files, want[0].Files) {
		t.Errorf("drift = %+v, want %+v", fp.Drift, want)
	}
	wantGaps(t, drifted, GapFingerprintFilesDrift, GapFingerprintFilesSkills)
	if fp.ShacharVersion == nil || *fp.ShacharVersion != "1.0.0" || len(fp.Files) != 3 || fp.Files[1] != (FileHash{Path: reviewFormula, SHA256: "bb"}) {
		t.Errorf("components %v %+v: want the first spawn's", deref(fp.ShacharVersion), fp.Files)
	}
	if fp.Composite != firstOnly.Fingerprint.Composite {
		t.Errorf("composite %s differs from the first spawn's %s", fp.Composite, firstOnly.Fingerprint.Composite)
	}
	wantNoGaps(t, firstOnly, GapFingerprintFilesDrift)
}

func TestCompositeDependsOnlyOnTheEvents(t *testing.T) {
	evs := readJournal(t, "build.jsonl")
	base := Fold(evs, Inputs{}).Fingerprint.Composite
	for name, in := range map[string]Inputs{
		"phases":     {Phases: testPhases(t)},
		"derived":    {Derived: true, Controlled: true},
		"summary":    {Summary: map[string]any{"run": "other", "shachar_version": "9.9.9"}},
		"review":     {Review: &ReviewSource{Counts: map[string]int64{"research:critical": 1}, Rounds: 4}},
		"usage file": {FoldedUsage: map[string]any{"harness": map[string]any{"name": "x", "version": "y"}}},
	} {
		if got := Fold(evs, in).Fingerprint.Composite; got != base {
			t.Errorf("%s input changed the composite: %s, want %s", name, got, base)
		}
	}

	changed := slices.Clone(evs)
	for i, e := range changed {
		if e.Event == events.RunSpawned {
			data := map[string]any{}
			for k, v := range e.Data {
				data[k] = v
			}
			data["shachar_version"] = "9.9.9"
			changed[i].Data = data
		}
	}
	if Fold(changed, Inputs{}).Fingerprint.Composite == base {
		t.Error("a different spawn-time shachar_version left the composite unchanged")
	}
}
