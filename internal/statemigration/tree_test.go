package statemigration

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A symlink to the very file the caller expects is still refused: the identity alone must not
// let a link through.
func TestStateMigrationOpenRegularRefusesASymlinkToTheExpectedFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(target, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	dirFd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dirFd) }()
	want, ok, err := identAt(dirFd, "config.toml")
	if err != nil || !ok {
		t.Fatal(err)
	}
	if f, err := openRegularAt(dirFd, "config.toml", want); err != nil {
		t.Fatalf("the file itself is refused: %v", err)
	} else {
		_ = f.Close()
	}
	f, err := openRegularAt(dirFd, "link", want)
	if err == nil {
		_ = f.Close()
		t.Fatal("openRegularAt followed a symlink to the expected inode")
	}
	if !errors.Is(err, unix.ELOOP) {
		t.Fatalf("openRegularAt = %v; want ELOOP", err)
	}
}
