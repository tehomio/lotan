package worker

import (
	"os"
	"path/filepath"
	"testing"
)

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
