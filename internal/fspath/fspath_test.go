package fspath

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
)

func TestExpandUser(t *testing.T) {
	t.Setenv("HOME", "/h")
	for in, want := range map[string]string{"~": "/h", "~/x": "/h/x", "~//x/./y": "/h/x/y"} {
		if got, ok := ExpandUser(in); !ok || got != want {
			t.Errorf("ExpandUser(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"~root", "~nosuchuser/x", "~~/x"} {
		if got, ok := ExpandUser(in); ok || got != "" {
			t.Errorf("ExpandUser(%q) = %q,%v want refusal", in, got, ok)
		}
	}
	for _, in := range []string{"/abs/../p", "rel/~x", ""} {
		if got, ok := ExpandUser(in); !ok || got != in {
			t.Errorf("ExpandUser(%q) = %q,%v want unchanged", in, got, ok)
		}
	}
}

func TestExpandUserEmptyHomeIsRoot(t *testing.T) {
	t.Setenv("HOME", "")
	if got, ok := ExpandUser("~/x"); !ok || got != "/x" {
		t.Errorf("got %q,%v want /x", got, ok)
	}
	if got, ok := ExpandUser("~"); !ok || got != "/" {
		t.Errorf("got %q,%v want /", got, ok)
	}
}

func TestExpandUserUnsetHomeUsesPasswd(t *testing.T) {
	t.Setenv("HOME", "x")
	if err := os.Unsetenv("HOME"); err != nil {
		t.Fatal(err)
	}
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("no passwd home")
	}
	if got, ok := ExpandUser("~"); !ok || got != filepath.Clean(u.HomeDir) {
		t.Errorf("got %q,%v want %q", got, ok, u.HomeDir)
	}
}

func realTmp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestResolvePrefix(t *testing.T) {
	tmp := realTmp(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(tmp, "real", "sub"), 0o755))
	must(os.WriteFile(filepath.Join(tmp, "real", "f"), nil, 0o644))
	mustSymlink(t, filepath.Join(tmp, "real"), filepath.Join(tmp, "link"))
	mustSymlink(t, filepath.Join(tmp, "nowhere"), filepath.Join(tmp, "dangling"))
	mustSymlink(t, filepath.Join(tmp, "l2"), filepath.Join(tmp, "l1"))
	mustSymlink(t, filepath.Join(tmp, "l1"), filepath.Join(tmp, "l2"))
	mustSymlink(t, filepath.Join(tmp, "real", "sub"), filepath.Join(tmp, "deeplink"))

	check := func(in, want string) {
		t.Helper()
		got, err := ResolvePrefix(in)
		if err != nil || got != want {
			t.Errorf("ResolvePrefix(%q) = %q,%v want %q", in, got, err, want)
		}
	}
	check(filepath.Join(tmp, "link", "f"), filepath.Join(tmp, "real", "f"))
	check(filepath.Join(tmp, "link", "missing", "deeper"), filepath.Join(tmp, "real", "missing", "deeper"))
	check(filepath.Join(tmp, "deeplink", ".."), tmp) // lexical, not kernel ("<tmp>/real")
	// A component that is a REGULAR FILE is ENOTDIR, not ENOENT: the path cannot exist, the same
	// verdict IsRegularFile gives it, so the walk keeps going up and re-appends the tail.
	check(filepath.Join(tmp, "real", "f", "child"), filepath.Join(tmp, "real", "f", "child"))
	check(filepath.Join(tmp, "link", "f", "a", "b"), filepath.Join(tmp, "real", "f", "a", "b"))

	t.Chdir(tmp)
	check("link/missing", filepath.Join(tmp, "real", "missing"))

	for _, in := range []string{"dangling", "dangling/below"} {
		if _, err := ResolvePrefix(filepath.Join(tmp, in)); !errors.Is(err, ErrDanglingSymlink) {
			t.Errorf("ResolvePrefix(%q) err = %v want ErrDanglingSymlink", in, err)
		}
	}
	_, err := ResolvePrefix(filepath.Join(tmp, "l1"))
	if err == nil || errors.Is(err, ErrDanglingSymlink) {
		t.Errorf("loop err = %v want non-dangling error", err)
	}
}

func TestIsRegularFile(t *testing.T) {
	tmp := realTmp(t)
	file := filepath.Join(tmp, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, file, filepath.Join(tmp, "lf"))
	mustSymlink(t, filepath.Join(tmp, "gone"), filepath.Join(tmp, "dang"))
	if err := syscall.Mkfifo(filepath.Join(tmp, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"f", "lf"} {
		if ok, err := IsRegularFile(filepath.Join(tmp, n)); !ok || err != nil {
			t.Errorf("%s: %v,%v want true,nil", n, ok, err)
		}
	}
	for _, p := range []string{tmp, filepath.Join(tmp, "fifo"), filepath.Join(tmp, "missing"),
		filepath.Join(tmp, "f", "child"), filepath.Join(tmp, "dang"), "a\x00b"} {
		if ok, err := IsRegularFile(p); ok || err != nil {
			t.Errorf("%q: %v,%v want false,nil", p, ok, err)
		}
	}
	locked := filepath.Join(tmp, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	ok, err := IsRegularFile(filepath.Join(locked, "x"))
	if os.Geteuid() != 0 && (err == nil || ok) {
		t.Errorf("under mode-0000 dir: %v,%v want error", ok, err)
	}
}
