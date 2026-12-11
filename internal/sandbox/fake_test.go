package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fakeHost is a Host whose PATH holds exactly the named binaries.
func fakeHost(goos string, present ...string) Host {
	have := map[string]bool{}
	for _, name := range present {
		have[name] = true
	}
	return Host{
		GOOS: goos,
		LookPath: func(name string) (string, error) {
			if have[name] {
				return "/fake/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
	}
}

// fakeHome makes a home directory holding the named entries (a trailing "/"
// makes a directory).
func fakeHome(t *testing.T, entries ...string) string {
	t.Helper()
	home := t.TempDir()
	for _, e := range entries {
		p := filepath.Join(home, e)
		if e[len(e)-1] == '/' {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}
