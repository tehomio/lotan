package install

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestLegacyPersonaRefusalsPreserveBothSlots(t *testing.T) {
	const old = ".pi/agents/alpha.md"
	const newPath = ".agents/agents/alpha.md"
	const seed = ".shachar/personas/alpha.md"
	entries := []archive.Entry{
		{Path: newPath, Content: []byte(adapters.GeneratedMarker + "\nnew")},
		{Path: seed, Content: []byte("new source")},
	}
	for _, tc := range []struct {
		kind      string
		want      []string
		preflight bool
	}{
		{kind: "user old", want: []string{old}, preflight: true},
		{kind: "symlink leaf", want: []string{old}, preflight: true},
		{kind: "symlink parent", want: []string{".pi/agents"}, preflight: true},
		{kind: "user replacement", want: []string{newPath, old}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			tg := Target{Scope: ScopeRepo, Root: t.TempDir()}
			writeAt(t, tg.Path(seed), []byte("old source"))
			preserved := stageLegacyPersonaRefusal(t, tg, tc.kind, old, newPath)
			b, err := os.ReadFile(preserved)
			if err != nil {
				t.Fatal(err)
			}
			r := mustReconcile(t, tg, entries)
			assertLegacyPersonaRefusal(t, r, tc.want, preserved, b)
			if tc.preflight {
				assertLegacyPersonaPreflight(t, r, tg.Path(old))
			}
		})
	}
}

// stageLegacyPersonaRefusal returns the file whose bytes must survive reconciliation.
func stageLegacyPersonaRefusal(t *testing.T, tg Target, kind, old, replacement string) string {
	t.Helper()
	oldPath := tg.Path(old)
	switch kind {
	case "user old":
		writeAt(t, oldPath, []byte("my persona"))
		return oldPath
	case "user replacement":
		writeAt(t, oldPath, []byte(marked))
		writeAt(t, tg.Path(replacement), []byte("my replacement"))
		return oldPath
	case "symlink leaf", "symlink parent":
		outside := t.TempDir()
		preserved := filepath.Join(outside, filepath.Base(old))
		writeAt(t, preserved, []byte(marked))
		link, target := oldPath, preserved
		if kind == "symlink parent" {
			link, target = filepath.Dir(oldPath), outside
		}
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return preserved
	default:
		t.Fatalf("unknown refusal scenario: %s", kind)
		return ""
	}
}

func assertLegacyPersonaRefusal(t *testing.T, r ReconcileReport, want []string, preserved string, b []byte) {
	t.Helper()
	var paths []string
	for _, refusal := range r.Refused {
		paths = append(paths, refusal.Path)
	}
	if !slices.Equal(paths, want) || len(r.Retired) != 0 {
		t.Fatalf("refusals = %v, retired = %v", r.Refused, r.Retired)
	}
	if got, err := os.ReadFile(preserved); err != nil || string(got) != string(b) {
		t.Fatalf("%s changed: %q, %v", preserved, got, err)
	}
}

func assertLegacyPersonaPreflight(t *testing.T, r ReconcileReport, oldPath string) {
	t.Helper()
	if len(r.Written) != 0 {
		t.Fatalf("preflight allowed writes: %v", r.Written)
	}
	if _, err := os.Lstat(oldPath); err != nil {
		t.Fatalf("legacy path changed: %v", err)
	}
}
