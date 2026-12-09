package install

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestOpenChildDirSwappedComponent pins install's refusal text for a component
// that was a directory at stat but is replaced before the open.
func TestOpenChildDirSwappedComponent(t *testing.T) {
	cases := []struct {
		name string
		swap func(path string) error
		want string
	}{
		{"regular file", func(p string) error { return os.WriteFile(p, []byte("x"), 0o644) }, reasonNotDirFmt},
		{"symlink", func(p string) error { return os.Symlink(t.TempDir(), p) }, reasonSymlinkFmt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			child := filepath.Join(root, "child")
			if err := os.Mkdir(child, 0o755); err != nil {
				t.Fatal(err)
			}
			dirFd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := unix.Close(dirFd); err != nil {
					t.Errorf("I/O: %v", err)
				}
			}()

			orig := childDirOpenAt
			t.Cleanup(func() { childDirOpenAt = orig })
			ran := false
			childDirOpenAt = func(fd int, path string, flags int, mode uint32) (int, error) {
				ran = true
				if err := os.Remove(child); err != nil {
					t.Fatal(err)
				}
				if err := tc.swap(child); err != nil {
					t.Fatal(err)
				}
				return unix.Openat(fd, path, flags, mode)
			}

			fd, refusal, err := openChildDir(dirFd, "child", "pfx", 0o755)
			if !ran {
				t.Fatal("swap hook did not run")
			}
			if err != nil || fd != -1 {
				t.Fatalf("fd=%d err=%v, want -1, nil", fd, err)
			}
			if want := fmt.Sprintf(tc.want, "pfx"); refusal != want {
				t.Fatalf("refusal = %q, want %q", refusal, want)
			}
		})
	}
}

// An ELOOP open on a component that is still a directory is a policy refusal naming the change.
func TestOpenChildDirChangedComponent(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	dirFd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Close(dirFd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	orig := childDirOpenAt
	t.Cleanup(func() { childDirOpenAt = orig })
	childDirOpenAt = func(int, string, int, uint32) (int, error) { return -1, unix.ELOOP }

	fd, refusal, err := openChildDir(dirFd, "child", "pfx", 0o755)
	if err != nil || fd != -1 {
		t.Fatalf("fd=%d err=%v, want -1, nil", fd, err)
	}
	if want := fmt.Sprintf(reasonChangedFmt, "pfx"); refusal != want {
		t.Fatalf("refusal = %q, want %q", refusal, want)
	}
}
