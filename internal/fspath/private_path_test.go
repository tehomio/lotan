package fspath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// privateHome points HOME at a fresh directory and returns it with its canonical private root.
func privateHome(t *testing.T) (home, root string) {
	t.Helper()
	home = t.TempDir()
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir is 0777 before the umask; the home must not be group/other writable.
	if err := os.Chmod(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", canonical)
	return canonical, filepath.Join(canonical, AppDirName)
}

func mkdirMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func writeMode(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func requireUnsafe(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrUnsafePrivatePath) {
		t.Fatalf("err = %v, want ErrUnsafePrivatePath", err)
	}
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %04o, want %04o", path, info.Mode().Perm(), want)
	}
}

func TestHomePrivateEnsureDirCreatesEveryComponentOwnerOnly(t *testing.T) {
	_, root := privateHome(t)
	dir := filepath.Join(root, "repos", "key", "state")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{root, filepath.Join(root, "repos"), filepath.Join(root, "repos", "key"), dir} {
		requireMode(t, p, 0o700)
	}
	// Idempotent.
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("second EnsurePrivateDir: %v", err)
	}
}

func TestHomePrivateEnsureDirAcceptsAnInstalledRootAsAnAncestor(t *testing.T) {
	_, root := privateHome(t)
	mkdirMode(t, root, 0o755) // what the installer leaves
	dir := filepath.Join(root, "repos", "key")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("an owner-controlled 0755 root was refused as an ancestor: %v", err)
	}
	requireMode(t, root, 0o755) // never changed implicitly
	requireMode(t, dir, 0o700)
}

func TestHomePrivateSnapshotParentNeedsAPrivateRootAndNamesTheChmod(t *testing.T) {
	_, root := privateHome(t)
	mkdirMode(t, root, 0o755)
	err := EnsurePrivateDir(root)
	requireUnsafe(t, err)
	if want := "chmod 700 " + root; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not name the chmod prerequisite %q", err, want)
	}
	requireMode(t, root, 0o755) // not fixed implicitly
	// A freshly created root is private.
	_, fresh := privateHome(t)
	if err := EnsurePrivateDir(fresh); err != nil {
		t.Fatal(err)
	}
	requireMode(t, fresh, 0o700)
}

func TestHomePrivateEnsureDirRefusesUnsafeComponents(t *testing.T) {
	t.Run("symlinked root", func(t *testing.T) {
		home, root := privateHome(t)
		target := t.TempDir()
		if err := os.Symlink(target, root); err != nil {
			t.Fatal(err)
		}
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos")))
		if entries, _ := os.ReadDir(target); len(entries) != 0 {
			t.Fatalf("created through the symlink: %v (home %s)", entries, home)
		}
	})
	t.Run("symlinked component", func(t *testing.T) {
		_, root := privateHome(t)
		mkdirMode(t, root, 0o700)
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "repos")); err != nil {
			t.Fatal(err)
		}
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos", "key")))
	})
	t.Run("group/other writable root is never chmodded", func(t *testing.T) {
		_, root := privateHome(t)
		mkdirMode(t, root, 0o775)
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos")))
		requireMode(t, root, 0o775)
	})
	t.Run("broader intermediate", func(t *testing.T) {
		_, root := privateHome(t)
		mkdirMode(t, filepath.Join(root, "repos"), 0o755)
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos", "key")))
	})
	t.Run("broader destination", func(t *testing.T) {
		_, root := privateHome(t)
		mkdirMode(t, filepath.Join(root, "state"), 0o750)
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "state")))
	})
	t.Run("a file where a directory belongs", func(t *testing.T) {
		_, root := privateHome(t)
		mkdirMode(t, root, 0o700)
		writeMode(t, filepath.Join(root, "repos"), "x", 0o600)
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos", "key")))
	})
	t.Run("outside the private root", func(t *testing.T) {
		privateHome(t)
		for _, p := range []string{t.TempDir(), "relative/path", filepath.Join(os.Getenv("HOME"), "other")} {
			if err := EnsurePrivateDir(p); !errors.Is(err, ErrOutsidePrivateRoot) {
				t.Errorf("EnsurePrivateDir(%q) = %v, want ErrOutsidePrivateRoot", p, err)
			}
		}
	})
}

// An object owned by someone else is refused, per kind. Two seams stand in for the owner (one for
// directories, one for files), so each check is reached on its own, with every other object
// trusted, and the proof holds when the suite runs as root (CI), where a real chown to another
// user is not possible.
func TestHomePrivateForeignOwnerIsRefusedPerKind(t *testing.T) {
	_, root := privateHome(t)
	dir := filepath.Join(root, "state")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f")
	writeMode(t, file, "x", 0o600)
	foreign := func() int { return os.Geteuid() + 1 }

	// Control: with every owner as expected the file opens and the directory validates.
	f, err := OpenPrivateRegular(file)
	if err != nil {
		t.Fatalf("owner's own file refused: %v", err)
	}
	_ = f.Close()
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("owner's own directory refused: %v", err)
	}

	t.Run("file owner is checked on its own", func(t *testing.T) {
		previous := fileOwnerUID
		t.Cleanup(func() { fileOwnerUID = previous })
		fileOwnerUID = foreign
		// Every parent is still trusted, so only the file-owner check can refuse here.
		if err := EnsurePrivateDir(dir); err != nil {
			t.Fatalf("a foreign file-owner seam disturbed the directory walk: %v", err)
		}
		_, err := OpenPrivateRegular(file)
		requireUnsafe(t, err)
		if !strings.Contains(err.Error(), "owned by another user") || !strings.Contains(err.Error(), file) {
			t.Fatalf("the refusal is not the file-owner check on %s: %v", file, err)
		}
	})
	t.Run("directory owner is checked on its own", func(t *testing.T) {
		previous := dirOwnerUID
		t.Cleanup(func() { dirOwnerUID = previous })
		dirOwnerUID = foreign
		requireUnsafe(t, EnsurePrivateDir(dir))
		_, err := OpenPrivateRegular(file)
		requireUnsafe(t, err)
	})
}

// The home directory controls the ~/.lotan entry: a home another user can write to is refused
// before anything below it is traversed or created, even when ~/.lotan does not exist. This is
// mode-based, so it holds as root too.
func TestHomePrivateUnsafeHomeIsRefusedEvenWithoutTheRoot(t *testing.T) {
	// Group-writable is untrusted whoever is in the group (the group database is never consulted):
	// 0775 and 0770 are the user-private-group shapes, which must be refused like the rest.
	for _, mode := range []os.FileMode{0o775, 0o770, 0o720, 0o777, 0o757} {
		home, root := privateHome(t)
		if err := os.Chmod(home, mode); err != nil {
			t.Fatal(err)
		}
		requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos")))
		if _, err := OpenPrivateRegular(filepath.Join(root, "usage-writer")); !errors.Is(err, ErrUnsafePrivatePath) {
			t.Errorf("home %04o: OpenPrivateRegular = %v, want ErrUnsafePrivatePath, not an absence", mode, err)
		}
		if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("home %04o: ~/.lotan was created in an unsafe home (err = %v)", mode, err)
		}
	}
	// A foreign-owned home is refused too (directory owner seam).
	_, root := privateHome(t)
	previous := dirOwnerUID
	t.Cleanup(func() { dirOwnerUID = previous })
	dirOwnerUID = func() int { return os.Geteuid() + 1 }
	if _, err := OpenPrivateRegular(filepath.Join(root, "usage-writer")); !errors.Is(err, ErrUnsafePrivatePath) {
		t.Errorf("foreign-owned home: %v, want ErrUnsafePrivatePath", err)
	}
	// An owner-controlled 0755 or 0700 home with no .lotan is simply absence.
	dirOwnerUID = previous
	for _, mode := range []os.FileMode{0o755, 0o700} {
		home, root := privateHome(t)
		if err := os.Chmod(home, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenPrivateRegular(filepath.Join(root, "usage-writer")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("home %04o: %v, want fs.ErrNotExist", mode, err)
		}
	}
}

func TestHomePrivateOpenRegularChecksTypeModeLinksAndPath(t *testing.T) {
	_, root := privateHome(t)
	dir := filepath.Join(root, "repos", "k")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "config.toml")
	writeMode(t, good, "hello", 0o600)
	f, err := OpenPrivateRegular(good)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, _ := f.Read(buf)
	_ = f.Close()
	if string(buf[:n]) != "hello" {
		t.Fatalf("read %q", buf[:n])
	}

	for name, arrange := range map[string]func(path string){
		"mode 0644": func(p string) { writeMode(t, p, "x", 0o644) },
		"mode 0640": func(p string) { writeMode(t, p, "x", 0o640) },
		"mode 0400": func(p string) { writeMode(t, p, "x", 0o400) },
		"symlink to a good file": func(p string) {
			if err := os.Symlink(good, p); err != nil {
				t.Fatal(err)
			}
		},
		"hard link": func(p string) {
			if err := os.Link(good, p); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
		},
		"directory": func(p string) { mkdirMode(t, p, 0o700) },
		"fifo": func(p string) {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Skipf("mkfifo unavailable: %v", err)
			}
		},
	} {
		p := filepath.Join(dir, "bad")
		_ = os.Remove(p)
		arrange(p)
		f, err := OpenPrivateRegular(p)
		if err == nil {
			_ = f.Close()
			t.Errorf("%s: opened", name)
			continue
		}
		if !errors.Is(err, ErrUnsafePrivatePath) {
			t.Errorf("%s: err = %v, want ErrUnsafePrivatePath", name, err)
		}
		_ = os.Remove(p)
	}

	// Missing file and missing parent are ENOENT-shaped and create nothing.
	for _, p := range []string{filepath.Join(dir, "missing"), filepath.Join(root, "nope", "x")} {
		if _, err := OpenPrivateRegular(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("OpenPrivateRegular(%s) = %v, want fs.ErrNotExist", p, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenPrivateRegular created a parent (err = %v)", err)
	}
	// No private root at all.
	privateHome(t)
	if _, err := OpenPrivateRegular(filepath.Join(os.Getenv("HOME"), AppDirName, "usage-writer")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("without ~/.lotan: %v, want fs.ErrNotExist", err)
	}
}

func TestHomePrivateOpenRegularAcceptsAnInstalledRootAsAnAncestor(t *testing.T) {
	_, root := privateHome(t)
	mkdirMode(t, root, 0o755)
	writeMode(t, filepath.Join(root, "usage-writer"), "k", 0o600)
	f, err := OpenPrivateRegular(filepath.Join(root, "usage-writer"))
	if err != nil {
		t.Fatalf("a private file directly under an installer-made 0755 root was refused: %v", err)
	}
	_ = f.Close()
}

func TestHomePrivateCreateRegularMakesPrivateFilesAndParentsFromTheStart(t *testing.T) {
	_, root := privateHome(t)
	path := filepath.Join(root, "repos", "k", "state", "loop.lock")
	f, err := CreatePrivateRegular(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("pid"); err != nil {
		t.Fatalf("not writable: %v", err)
	}
	_ = f.Close()
	requireMode(t, path, 0o600)
	for _, p := range []string{root, filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
		requireMode(t, p, 0o700)
	}
	// An existing file is validated, not repaired.
	writeMode(t, path, "x", 0o644)
	if _, err := CreatePrivateRegular(path); !errors.Is(err, ErrUnsafePrivatePath) {
		t.Fatalf("CreatePrivateRegular on a 0644 file = %v, want ErrUnsafePrivatePath", err)
	}
	requireMode(t, path, 0o644)
}

// ActivePrivateRoot is always ~/.lotan, even when a pre-Lotan ~/.lotan exists, and a symlinked
// ~/.lotan is selected and refused; a path under ~/.lotan is outside the private root.
func TestActivePrivateRootIsLotanOnly(t *testing.T) {
	home, root := privateHome(t)
	other := filepath.Join(home, ".shachar")
	if got, err := ActivePrivateRoot(); err != nil || got != root {
		t.Fatalf("fresh home: ActivePrivateRoot = %q, %v; want %q", got, err, root)
	}

	mkdirMode(t, other, 0o700)
	if got, err := ActivePrivateRoot(); err != nil || got != root {
		t.Fatalf("home with ~/.lotan: ActivePrivateRoot = %q, %v; want %q", got, err, root)
	}
	if err := EnsurePrivateDir(filepath.Join(other, "repos")); !errors.Is(err, ErrOutsidePrivateRoot) {
		t.Fatalf("EnsurePrivateDir under ~/.lotan = %v, want ErrOutsidePrivateRoot", err)
	}

	if err := os.Symlink(t.TempDir(), root); err != nil {
		t.Fatal(err)
	}
	if got, _ := ActivePrivateRoot(); got != root {
		t.Fatalf("symlinked ~/.lotan: ActivePrivateRoot = %q, want %q", got, root)
	}
	requireUnsafe(t, EnsurePrivateDir(filepath.Join(root, "repos")))
}

// OpenPrivateRegularAt applies OpenPrivateRegular's object checks relative to a verified
// directory, refuses anything but a single name, and leaves the directory usable.
func TestHomePrivateOpenRegularAtChecksTheObjectAndKeepsTheDirectory(t *testing.T) {
	_, root := privateHome(t)
	path := filepath.Join(root, "supervisor")
	dir, err := OpenPrivateDir(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	writeMode(t, filepath.Join(path, "good"), "hello", 0o600)
	f, err := OpenPrivateRegularAt(dir, "good")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, _ := f.Read(buf)
	_ = f.Close()
	if string(buf[:n]) != "hello" {
		t.Fatalf("read %q", buf[:n])
	}
	// The directory descriptor is still open: a second open through it works.
	if f, err := OpenPrivateRegularAt(dir, "good"); err != nil {
		t.Fatalf("dir closed by the first open: %v", err)
	} else {
		_ = f.Close()
	}

	for name, arrange := range map[string]func(p string){
		"mode 0644": func(p string) { writeMode(t, p, "x", 0o644) },
		"symlink":   func(p string) { mustSymlink(t, filepath.Join(path, "good"), p) },
		"hard link": func(p string) {
			if err := os.Link(filepath.Join(path, "good"), p); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
		},
		"fifo": func(p string) {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Skipf("mkfifo unavailable: %v", err)
			}
		},
	} {
		p := filepath.Join(path, "bad")
		_ = os.Remove(p)
		arrange(p)
		if f, err := OpenPrivateRegularAt(dir, "bad"); !errors.Is(err, ErrUnsafePrivatePath) {
			if f != nil {
				_ = f.Close()
			}
			t.Errorf("%s: err = %v, want ErrUnsafePrivatePath", name, err)
		}
		_ = os.Remove(p)
	}

	t.Run("foreign owner", func(t *testing.T) {
		previous := fileOwnerUID
		t.Cleanup(func() { fileOwnerUID = previous })
		fileOwnerUID = func() int { return os.Geteuid() + 1 }
		_, err := OpenPrivateRegularAt(dir, "good")
		requireUnsafe(t, err)
	})

	for _, name := range []string{"", ".", "..", "../good", "x/good"} {
		_, err := OpenPrivateRegularAt(dir, name)
		requireUnsafe(t, err)
	}
	if _, err := OpenPrivateRegularAt(dir, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: err = %v, want fs.ErrNotExist", err)
	}
}
