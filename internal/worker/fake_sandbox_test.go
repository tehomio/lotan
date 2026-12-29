package worker

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/sandbox"
)

// fakeSandboxWrapper is an in-process sandbox.Wrapper for unit tests that
// verifies how worker.Run consumes WrapResult without invoking a real OS
// sandbox binary.
type fakeSandboxWrapper struct {
	name         string
	prefix       []string
	envOverrides map[string]string
	envUnset     []string
	wrapErr      error
}

func (f *fakeSandboxWrapper) Name() string {
	if f.name != "" {
		return f.name
	}
	return sandbox.BackendSandboxExec
}

func (f *fakeSandboxWrapper) Wrap(argv []string, _ sandbox.Spec) (sandbox.WrapResult, error) {
	if f.wrapErr != nil {
		return sandbox.WrapResult{Cleanup: func() {}}, f.wrapErr
	}
	out := make([]string, 0, len(f.prefix)+len(argv))
	out = append(out, f.prefix...)
	out = append(out, argv...)
	return sandbox.WrapResult{
		Argv:         out,
		EnvOverrides: maps.Clone(f.envOverrides),
		EnvUnset:     slices.Clone(f.envUnset),
		Cleanup:      func() {},
	}, nil
}

// fakeSandboxBinary writes an executable shell script standing in for a
// sandbox binary. It appends its own argv, one line per word, to record, then
// runs body ($@ is the argv it was given).
func fakeSandboxBinary(t *testing.T, name, record, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + record + "'; done\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil { //nolint:gosec // a test fixture the test must be able to exec
		t.Fatal(err)
	}
	return path
}
