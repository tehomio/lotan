package reload

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExecutableResolvesSymlinkedExePath(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(real, "shachar-real")
	if err := os.WriteFile(target, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(real, "shachar-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	prev := exePath
	exePath = func() (string, error) { return link, nil }
	t.Cleanup(func() { exePath = prev })

	got, err := Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got != target {
		t.Fatalf("Executable() = %q, want %q", got, target)
	}
}
