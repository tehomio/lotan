// Package payload is the bundled agent-asset suite: a deterministic gzip(tar)
// of the repository's runbooks, workflows, personas, formulas, scripts,
// schemas and adapter render inputs (see Roots), embedded in the binary.
//
// Only the compressed artifact is embedded; the plaintext tree is never
// compiled in. The artifact is generated, never committed. The mise task
// `go:generate` builds it, building the Lotan bundle first, before every mise
// Go task that compiles or embeds (go:test, go:lint, go:test:race), and the
// release build runs it too. A bare `go build` or `go install` fails at
// compile on the missing embed and is unsupported. A stale archive under a
// bare `go test` is accepted: nothing compares it to the source tree. Details
// are in docs/scheduler-payload.md.
//
// The init, verify and update subcommands (tevel-g0xvi.13, .8, .11) consume
// Entries, Digest and Roots; the per-scope expected set (payload plus rendered
// adapters in the repo scope) is install.ExpectedEntries.
package payload

import (
	_ "embed"

	"crypto/sha256"
	"encoding/hex"
	"path"
	"sync"

	"github.com/tehomio/lotan/internal/payload/archive"
)

//go:generate go run ./gen -repo ../.. -out payload.tar.gz

//go:embed payload.tar.gz
var compressed []byte

var (
	decodedOnce    sync.Once
	decodedEntries []archive.Entry
	decodedErr     error
)

// Compressed returns a copy of the embedded gzip(tar) bytes.
func Compressed() []byte { return append([]byte(nil), compressed...) }

// Entries returns a fresh copy of the embedded archive's entries, decoding the
// immutable embedded gzip(tar) once per process.
func Entries() ([]archive.Entry, error) {
	decodedOnce.Do(func() {
		decodedEntries, decodedErr = archive.Read(compressed)
	})
	if decodedErr != nil {
		return nil, decodedErr
	}
	out := make([]archive.Entry, len(decodedEntries))
	for i, e := range decodedEntries {
		out[i] = archive.Entry{
			Path:    e.Path,
			Content: append([]byte(nil), e.Content...),
		}
	}
	return out, nil
}

// Entry returns a fresh copy of the embedded entry at the payload-relative
// path rel (for example ".lotan/scripts/spec_check.py"). The second result is
// false when no entry matches rel.
func Entry(rel string) ([]byte, bool, error) {
	entries, err := Entries()
	if err != nil {
		return nil, false, err
	}
	want := path.Clean(rel)
	for _, e := range entries {
		if e.Path == want {
			return append([]byte(nil), e.Content...), true, nil
		}
	}
	return nil, false, nil
}

// HarnessBundle returns copies of the embedded entries of a worker harness's
// runtime bundle (archive.HarnessBundles), failing closed on an unknown
// harness or a bundle missing or emptying a required file.
func HarnessBundle(harness string) ([]archive.Entry, error) {
	entries, err := Entries()
	if err != nil {
		return nil, err
	}
	return archive.HarnessBundle(entries, harness)
}

// Digest is the lowercase hex sha256 of the entry's content: what verify
// compares against the file on disk.
func Digest(e archive.Entry) string {
	sum := sha256.Sum256(e.Content)
	return hex.EncodeToString(sum[:])
}

// Roots returns a copy of the repository-relative roots the payload bundles.
func Roots() []string { return append([]string(nil), archive.Roots...) }

// FormulaFiles returns copies of the embedded shachar formula contents, keyed
// by their payload-relative paths.
func FormulaFiles() (map[string][]byte, error) {
	entries, err := Entries()
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte)
	for _, e := range entries {
		if archive.UnderRoot([]string{archive.FormulasRoot}, e.Path) && archive.IsCoreFormula(path.Base(e.Path)) {
			files[e.Path] = append([]byte(nil), e.Content...)
		}
	}
	return files, nil
}
