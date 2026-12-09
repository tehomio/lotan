package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestVerifyLegacyEvenWhenNewBundleMatches(t *testing.T) {
	fixture, err := os.ReadFile("testdata/legacy-tevel-telemetry-index.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		old        []byte
		detail     string
		unwritable bool
	}{{"approved", fixture, legacyRecoverable, false}, {"unknown", []byte("custom"), legacyConflict, true}} {
		t.Run(tc.name, func(t *testing.T) {
			pi := t.TempDir()
			legacyFile(t, pi, tc.old)
			dir := filepath.Join(pi, "extensions/lotan")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			entries := []archive.Entry{{Path: ".shachar/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
			r, err := Verify(Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}, entries)
			if err != nil {
				t.Fatal(err)
			}
			if r.Clean() {
				t.Fatal("duplicate bundle reported clean")
			}
			a := find(t, r, legacyLotanPath)
			if a.State != Modified || a.Detail != tc.detail || Unwritable(a) != tc.unwritable {
				t.Fatalf("legacy = %+v", a)
			}
			a = find(t, r, entries[0].Path)
			if a.State != Matches {
				t.Fatalf("new = %+v", a)
			}
		})
	}
}
