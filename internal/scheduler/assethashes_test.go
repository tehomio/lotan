package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
)

// sha256Hex is the lowercase hex sha256 of content.
func sha256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// writeAsset writes content at rel (slash-separated) under cwd.
func writeAsset(t *testing.T, cwd, rel, content string) {
	t.Helper()
	path := filepath.Join(cwd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// payloadAssets returns two formula paths and one persona path from the
// hashed payload path list.
func payloadAssets(t *testing.T) (formulaA, formulaB, persona string) {
	t.Helper()
	var formulas, personas []string
	for _, p := range hashedAssetPaths() {
		if strings.HasPrefix(p, ".beads/formulas/") {
			formulas = append(formulas, p)
		} else {
			personas = append(personas, p)
		}
	}
	if len(formulas) < 2 || len(personas) < 1 {
		t.Fatalf("payload path list = %v, want at least two formulas and a persona", hashedAssetPaths())
	}
	return formulas[0], formulas[1], personas[0]
}

// installBuildVersion makes telemetry.BuildVersion report version for the
// duration of t, restoring the previous Current providers and an empty
// version afterwards.
func installBuildVersion(t *testing.T, version string) {
	t.Helper()
	t.Setenv("OTEL_SDK_DISABLED", "true")
	prev := telemetry.Current()
	prevVersion := telemetry.BuildVersion()
	if _, err := telemetry.Install(context.Background(), telemetry.Options{Version: version}); err != nil {
		t.Fatalf("telemetry.Install: %v", err)
	}
	t.Cleanup(func() {
		_, _ = telemetry.Install(context.Background(), telemetry.Options{Version: prevVersion})
		telemetry.SetCurrent(prev)
	})
}

func TestAssetHashesHashesTheBundledFormulaAndPersonaFilesUnderCwd(t *testing.T) {
	formulaA, formulaB, persona := payloadAssets(t)
	cwd := t.TempDir()
	writeAsset(t, cwd, formulaA, "formula a")
	writeAsset(t, cwd, formulaB, "formula b")
	writeAsset(t, cwd, persona, "persona")
	// Not on the payload formula/persona list: never hashed.
	writeAsset(t, cwd, "docs/notes.md", "notes")
	writeAsset(t, cwd, ".shachar/personas/not-in-the-payload.md", "extra")

	want := map[string]string{
		formulaA: sha256Hex("formula a"),
		formulaB: sha256Hex("formula b"),
		persona:  sha256Hex("persona"),
	}
	if got := assetHashes(cwd); !reflect.DeepEqual(got, want) {
		t.Errorf("assetHashes = %v, want %v", got, want)
	}
}

func TestAssetHashesSkipsSymlinkedAndMissingFiles(t *testing.T) {
	formulaA, formulaB, persona := payloadAssets(t)
	cwd := t.TempDir()
	writeAsset(t, cwd, formulaA, "formula a")
	// formulaB is a symlink to a real file with valid content; persona is absent.
	target := filepath.Join(t.TempDir(), "real.toml")
	if err := os.WriteFile(target, []byte("real content"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(cwd, filepath.FromSlash(formulaB))
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	got := assetHashes(cwd)
	want := map[string]string{formulaA: sha256Hex("formula a")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("assetHashes = %v, want only %v (symlink %q and missing %q skipped)", got, want, formulaB, persona)
	}
}

func TestAssetHashesSkipsANonRegularFile(t *testing.T) {
	formulaA, _, _ := payloadAssets(t)
	cwd := t.TempDir()
	// A directory sits where the formula file belongs.
	if err := os.MkdirAll(filepath.Join(cwd, filepath.FromSlash(formulaA)), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := assetHashes(cwd); got != nil {
		t.Errorf("assetHashes = %v, want nil", got)
	}
}

func TestAssetHashesIsNilWhenNothingIsFound(t *testing.T) {
	cwd := t.TempDir()
	writeAsset(t, cwd, "README.md", "unrelated")
	if got := assetHashes(cwd); got != nil {
		t.Errorf("assetHashes = %v, want nil", got)
	}
	if got := assetHashes(filepath.Join(cwd, "absent")); got != nil {
		t.Errorf("assetHashes of a missing directory = %v, want nil", got)
	}
}
