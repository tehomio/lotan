package runrecord

import (
	"bytes"
	"errors"
	"path"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestBundledPhases(t *testing.T) {
	files, err := payload.FormulaFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no formulas")
	}
	entries, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string][]byte{}
	for _, e := range entries {
		if archive.UnderRoot([]string{archive.FormulasRoot}, e.Path) && archive.IsShacharFormula(path.Base(e.Path)) {
			expected[e.Path] = e.Content
		}
	}
	if len(files) != len(expected) {
		t.Fatal("formula count mismatch")
	}
	for p, b := range files {
		if !archive.UnderRoot([]string{archive.FormulasRoot}, p) || !archive.IsShacharFormula(path.Base(p)) || !bytes.Equal(b, expected[p]) {
			t.Fatalf("unexpected formula %s", p)
		}
	}
	_, err = BundledPhases()
	if err != nil && !errors.Is(err, ErrMissingPhase) {
		t.Fatal(err)
	}
}
