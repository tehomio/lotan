// Golden files (this file): the one golden-file helper the Go-native tests share,
// used where a converted test pins shachar's CURRENT output so that a later change
// updates the golden deliberately. Regenerate with SHACHAR_UPDATE_GOLDEN=1.
//
// UPDATE MODE IS REFUSED UNDER CI. In update mode every golden assertion passes
// by construction, so the variable leaking into a CI environment would turn the
// whole golden suite vacuous while staying green. Golden therefore fails the test
// outright when CI is set alongside it: regenerating is a local, deliberate act.
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md. The directive below is therefore no
// longer read either: reporoot.go's copy is the one that declares this
// package test-only to the containment guard.
//
//shachar:testonly

package testutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// UpdateGoldenEnv names the environment variable that makes Golden rewrite the file
// instead of comparing against it.
const UpdateGoldenEnv = "SHACHAR_UPDATE_GOLDEN"

// CIEnv names the environment variable CI systems set (GitHub Actions, the
// runner of .github/workflows/go.yml, and most others export CI=true or similar).
// Any non-empty value counts.
const CIEnv = "CI"

// Golden compares got with the file at path. path is relative to the calling test's
// package directory, conventionally "testdata/golden/<TestName>.golden".
func Golden(t testing.TB, path string, got []byte) {
	t.Helper()
	if os.Getenv(UpdateGoldenEnv) != "" {
		if ci := os.Getenv(CIEnv); ci != "" {
			t.Fatalf("golden %s: %s is set while %s=%q: update mode rewrites goldens "+
				"instead of comparing, so it is refused under CI (to regenerate locally, unset %s)",
				path, UpdateGoldenEnv, CIEnv, ci, CIEnv)
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("golden %s: creating its directory: %v", path, err)
			return
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("golden %s: writing: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (generate it with %s=1 go test -run '^%s$')",
			path, err, UpdateGoldenEnv, t.Name())
		return
	}
	if bytes.Equal(want, got) {
		return
	}
	line, wantLine, gotLine := firstDifferentLine(want, got)
	t.Errorf("golden %s differs at line %d:\n want: %q\n  got: %q\n"+
		"(if the change is deliberate, regenerate with %s=1 go test -run '^%s$')",
		path, line, wantLine, gotLine, UpdateGoldenEnv, t.Name())
}

// firstDifferentLine returns the 1-based number of the first line on which want and
// got differ, and the two lines; a side that has run out of lines reads "<EOF>".
func firstDifferentLine(want, got []byte) (int, string, string) {
	w := strings.Split(string(want), "\n")
	g := strings.Split(string(got), "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		wl, gl := "<EOF>", "<EOF>"
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return i + 1, wl, gl
		}
	}
	return len(w) + 1, "<EOF>", "<EOF>"
}

// GoldenDigest pins a large stream by its digest: write is handed a writer, and
// the sha256 of everything it writes is compared (via Golden, so update mode and
// diagnostics are identical) with the file at path. The file holds the digest as
// lowercase hex followed by one newline. A mismatch also logs the computed digest.
func GoldenDigest(t testing.TB, path string, write func(w io.Writer)) {
	t.Helper()
	h := sha256.New()
	write(h)
	digest := hex.EncodeToString(h.Sum(nil))
	Golden(t, path, []byte(digest+"\n"))
}
