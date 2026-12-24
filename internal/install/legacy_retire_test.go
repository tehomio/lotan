package install

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan replaces the user telemetry extension
func TestInstallRetiresApprovedLegacyBeforeActivation(t *testing.T) {
	fixture, err := os.ReadFile("testdata/legacy-tevel-telemetry-index.js")
	if err != nil {
		t.Fatal(err)
	}
	pi := t.TempDir()
	legacyFile(t, pi, fixture)
	target := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}
	entries := []archive.Entry{{Path: ".lotan/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
	report, err := Install(target, entries)
	if err != nil || len(report.Refused) != 0 {
		t.Fatalf("install: %+v %v", report, err)
	}
	if _, err := os.Lstat(filepath.Join(pi, "extensions/tevel-telemetry")); !os.IsNotExist(err) {
		t.Fatalf("legacy remains: %v", err)
	}
	saved, err := filepath.Glob(filepath.Join(pi, "shachar-retired/lotan-*/tevel-telemetry/index.js"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("backup: %v %v", saved, err)
	}
	b, err := os.ReadFile(saved[0])
	if err != nil || !bytes.Equal(b, fixture) {
		t.Fatalf("backup bytes: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(pi, "extensions/lotan/index.js"))
	if err != nil || string(b) != "new" {
		t.Fatalf("activation: %q %v", b, err)
	}
	report, err = Install(target, entries)
	if err != nil || len(report.Refused) != 0 || len(report.Written) != 0 {
		t.Fatalf("repeat: %+v %v", report, err)
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan replaces the user telemetry extension
func TestInstallRefusesUnsafeRetirementParent(t *testing.T) {
	fixture, err := os.ReadFile("testdata/legacy-tevel-telemetry-index.js")
	if err != nil {
		t.Fatal(err)
	}
	pi := t.TempDir()
	legacyFile(t, pi, fixture)
	if err := os.Symlink(t.TempDir(), filepath.Join(pi, "shachar-retired")); err != nil {
		t.Fatal(err)
	}
	target := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}
	entries := []archive.Entry{{Path: ".lotan/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
	report, err := Install(target, entries)
	if err != nil || len(report.Refused) != 1 || report.Refused[0].Path != legacyLotanPath {
		t.Fatalf("install: %+v %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(pi, "extensions/lotan/index.js")); !os.IsNotExist(err) {
		t.Fatalf("new activated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pi, "extensions/tevel-telemetry/index.js")); err != nil {
		t.Fatal(err)
	}
}
