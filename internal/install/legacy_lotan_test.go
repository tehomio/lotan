package install

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan replaces the user telemetry extension
func TestLegacyLotanClassificationAndVerify(t *testing.T) {
	fixture, err := os.ReadFile("testdata/legacy-tevel-telemetry-index.js")
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture) != legacyLotanSize || fmt.Sprintf("%x", sha256.Sum256(fixture)) != legacyLotanDigest {
		t.Fatal("fixture is not approved historical bundle")
	}
	for _, tc := range []struct {
		name       string
		setup      func(string)
		want       legacyState
		detail     string
		unwritable bool
	}{
		{"absent", func(string) {}, legacyAbsent, "", false},
		{"approved", func(root string) { legacyFile(t, root, fixture) }, legacyApproved, legacyRecoverable, false},
		{"modified", func(root string) { legacyFile(t, root, []byte("unknown")) }, legacyUnsafe, legacyConflict, true},
		{"same-size-modified", func(root string) { b := append([]byte(nil), fixture...); b[0] ^= 1; legacyFile(t, root, b) }, legacyUnsafe, legacyConflict, true},
		{"extra", func(root string) {
			legacyFile(t, root, fixture)
			if err := os.WriteFile(filepath.Join(root, "extensions/tevel-telemetry/extra"), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
		}, legacyUnsafe, legacyConflict, true},
		{"leaf-symlink", func(root string) {
			p := filepath.Join(root, "extensions/tevel-telemetry")
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/etc/passwd", filepath.Join(p, "index.js")); err != nil {
				t.Fatal(err)
			}
		}, legacyUnsafe, legacyConflict, true},
		{"root-symlink", func(root string) {
			p := filepath.Join(root, "extensions")
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), filepath.Join(p, "tevel-telemetry")); err != nil {
				t.Fatal(err)
			}
		}, legacyUnsafe, legacyConflict, true},
		{"parent-symlink", func(root string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(root, "extensions")); err != nil {
				t.Fatal(err)
			}
		}, legacyAncestorUnsafe, "", false},
		{"root-file", func(root string) {
			p := filepath.Join(root, "extensions")
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p, "tevel-telemetry"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}, legacyUnsafe, legacyConflict, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(root)
			state, err := classifyLegacyLotan(root)
			if err != nil || state != tc.want {
				t.Fatalf("classification = %v, %v; want %v", state, err, tc.want)
			}
			target := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: root}}
			entries := []archive.Entry{{Path: ".lotan/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
			report, err := Verify(target, entries)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, a := range report.Assets {
				if a.Path == legacyLotanPath {
					found = true
					if a.State != Modified || a.Detail != tc.detail || Unwritable(a) != tc.unwritable {
						t.Fatalf("asset = %+v", a)
					}
				}
			}
			if found != (tc.want == legacyApproved || tc.want == legacyUnsafe) {
				t.Fatalf("legacy asset found = %v", found)
			}
			if tc.want == legacyAncestorUnsafe {
				a := find(t, report, entries[0].Path)
				if !Unwritable(a) {
					t.Fatalf("shared ancestor must refuse the new payload: %+v", a)
				}
			}
			target.Scope = ScopeRepo
			report, err = Verify(target, entries)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range report.Assets {
				if a.Path == legacyLotanPath {
					t.Fatalf("repo scope inspected legacy: %+v", a)
				}
			}
		})
	}
}

func legacyFile(t *testing.T, root string, content []byte) {
	t.Helper()
	p := filepath.Join(root, "extensions/tevel-telemetry")
	if err := os.MkdirAll(p, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "index.js"), content, 0600); err != nil {
		t.Fatal(err)
	}
}
