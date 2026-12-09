package containment

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenModuleFSRefusesASymlinkedFileThatEscapesTheRoot pins item I1 of bead
// tevel-m9zu6.68: the module walk is backed by os.Root, so a symlinked .go
// FILE pointing outside the module is refused on read, and the refusal
// carries none of the target's content. Under os.DirFS the same file was
// followed, and a parse failure echoed its first token into the CI log.
func TestOpenModuleFSRefusesASymlinkedFileThatEscapesTheRoot(t *testing.T) {
	const secret = "AWS_SECRET_ACCESS_KEY_PLANTED_BY_THIS_TEST"
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatalf("write outside target: %v", err)
	}
	module := t.TempDir()
	if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.com/m\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(module, "leak.go")); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}

	fsys := openModuleFS(t, module)

	// The walk still LISTS the link — refusal happens on read, which is where
	// parseGoFile would fail the guard loudly, on the path alone.
	var listed bool
	if err := fs.WalkDir(fsys, ".", func(p string, _ fs.DirEntry, err error) error {
		if p == "leak.go" {
			listed = true
		}
		return err
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}
	if !listed {
		t.Fatalf("the walk never listed leak.go, so this test proves nothing about reading it")
	}

	src, err := fs.ReadFile(fsys, "leak.go")
	if err == nil {
		t.Fatalf("read leak.go succeeded (%d bytes): a symlinked file escaping the module root was followed", len(src))
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the refusal echoed the escaped file's content: %v", err)
	}
}

// TestOpenModuleFSStillFollowsASymlinkInsideTheRoot is the other side of I1:
// os.Root confines, it does not ban symlinks, so a link that stays inside the
// module reads exactly as it did under os.DirFS.
func TestOpenModuleFSStillFollowsASymlinkInsideTheRoot(t *testing.T) {
	module := t.TempDir()
	const body = "package m\n"
	if err := os.WriteFile(filepath.Join(module, "real.go"), []byte(body), 0o600); err != nil {
		t.Fatalf("write real.go: %v", err)
	}
	if err := os.Symlink("real.go", filepath.Join(module, "alias.go")); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}

	src, err := fs.ReadFile(openModuleFS(t, module), "alias.go")
	if err != nil {
		t.Fatalf("read an in-root symlink: %v", err)
	}
	if string(src) != body {
		t.Fatalf("in-root symlink read %q, want %q", src, body)
	}
}
