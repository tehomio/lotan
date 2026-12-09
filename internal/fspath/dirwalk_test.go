package fspath

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func openDir(t *testing.T) (string, int) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return dir, fd
}

func currentUmask() uint32 {
	m := unix.Umask(0)
	unix.Umask(m)
	return uint32(m)
}

func wantRefused(t *testing.T, err error, kind ChildKind) {
	t.Helper()
	var r *RefusedError
	if !errors.As(err, &r) || r.Kind != kind {
		t.Fatalf("err = %v, want RefusedError kind %d", err, kind)
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestOpenChildDirExisting(t *testing.T) {
	dir, fd := openDir(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfd, err := OpenChildDir(fd, "sub", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
	if err != nil || cfd < 0 {
		t.Fatalf("fd=%d err=%v", cfd, err)
	}
	defer func() {
		if err := unix.Close(cfd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	var st unix.Stat_t
	if err := unix.Fstat(cfd, &st); err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR {
		t.Fatalf("not a dir: %v mode=%o", err, st.Mode)
	}
	f, err := unix.Openat(cfd, "x", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(f); err != nil {
		t.Errorf("I/O: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "sub", "x")); err != nil {
		t.Fatal(err)
	}
}

func TestOpenChildDirCreatesMissing(t *testing.T) {
	umask := currentUmask()
	for _, mode := range []uint32{0o700, 0o755} {
		dir, fd := openDir(t)
		cfd, err := OpenChildDir(fd, "new", ChildDirOptions{Mode: mode, Access: unix.O_RDONLY})
		if err != nil || cfd < 0 {
			t.Fatalf("fd=%d err=%v", cfd, err)
		}
		if err := unix.Close(cfd); err != nil {
			t.Errorf("I/O: %v", err)
		}
		fi, err := os.Lstat(filepath.Join(dir, "new"))
		if err != nil || !fi.IsDir() {
			t.Fatalf("not created: %v", err)
		}
		if got, want := uint32(fi.Mode().Perm()), mode&^umask; got != want {
			t.Errorf("mode %o: perm = %o, want %o", mode, got, want)
		}
	}
}

func TestOpenChildDirRefusals(t *testing.T) {
	t.Run("symlink to dir", func(t *testing.T) {
		dir, fd := openDir(t)
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("fixture is not a symlink: %v", err)
		}
		cfd, err := OpenChildDir(fd, "link", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
		wantRefused(t, err, ChildSymlink)
		if cfd != -1 {
			t.Errorf("fd = %d", cfd)
		}
		if n := len(entries(t, target)); n != 0 {
			t.Errorf("target has %d entries", n)
		}
	})
	t.Run("dangling symlink", func(t *testing.T) {
		dir, fd := openDir(t)
		target := filepath.Join(dir, "gone")
		if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("fixture is not a symlink: %v", err)
		}
		if _, err := os.Stat(target); err == nil {
			t.Fatal("fixture target exists")
		}
		_, err := OpenChildDir(fd, "link", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
		wantRefused(t, err, ChildSymlink)
		if _, err := os.Lstat(target); err == nil {
			t.Error("target was created")
		}
	})
	t.Run("regular file", func(t *testing.T) {
		dir, fd := openDir(t)
		if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "f")); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("fixture is not regular: %v", err)
		}
		_, err := OpenChildDir(fd, "f", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
		wantRefused(t, err, ChildNotDir)
	})
}

func TestOpenChildDirOpErrors(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses permissions")
		}
		dir, fd := openDir(t)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		_, err := OpenChildDir(fd, "child", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
		var op *OpError
		if !errors.As(err, &op) || op.Op != "create" || !errors.Is(err, unix.EACCES) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("open", func(t *testing.T) {
		dir, fd := openDir(t)
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := OpenChildDir(fd, "sub", ChildDirOptions{Access: unix.O_RDONLY,
			OpenAt: func(int, string, int, uint32) (int, error) { calls++; return -1, unix.EACCES }})
		var op *OpError
		if !errors.As(err, &op) || op.Op != "open" || !errors.Is(err, unix.EACCES) {
			t.Fatalf("err = %v", err)
		}
		if calls != 1 {
			t.Errorf("hook calls = %d", calls)
		}
	})
}

func TestOpenChildDirSwapped(t *testing.T) {
	cases := []struct {
		name string
		swap func(t *testing.T, path string)
		want ChildKind
	}{
		{"symlink", func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), p); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("swap did not yield symlink: %v", err)
			}
		}, ChildSymlink},
		{"regular file", func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("swap did not yield file: %v", err)
			}
		}, ChildNotDir},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, fd := openDir(t)
			path := filepath.Join(dir, "sub")
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
			calls := 0
			_, err := OpenChildDir(fd, "sub", ChildDirOptions{Access: unix.O_RDONLY,
				OpenAt: func(d int, n string, fl int, m uint32) (int, error) {
					calls++
					tc.swap(t, path)
					return unix.Openat(d, n, fl, m)
				}})
			wantRefused(t, err, tc.want)
			if calls != 1 {
				t.Errorf("hook calls = %d", calls)
			}
		})
	}
	t.Run("ELOOP while still a dir", func(t *testing.T) {
		dir, fd := openDir(t)
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := OpenChildDir(fd, "sub", ChildDirOptions{Access: unix.O_RDONLY,
			OpenAt: func(int, string, int, uint32) (int, error) { calls++; return -1, unix.ELOOP }})
		wantRefused(t, err, ChildChanged)
		if calls != 1 {
			t.Errorf("hook calls = %d", calls)
		}
	})
	t.Run("removed before open", func(t *testing.T) {
		dir, fd := openDir(t)
		path := filepath.Join(dir, "sub")
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := OpenChildDir(fd, "sub", ChildDirOptions{Access: unix.O_RDONLY,
			OpenAt: func(int, string, int, uint32) (int, error) {
				calls++
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				return -1, unix.ENOTDIR
			}})
		wantRefused(t, err, ChildChanged)
		if calls != 1 {
			t.Errorf("hook calls = %d", calls)
		}
	})
}

func TestRefusedErrorText(t *testing.T) {
	for _, tc := range []struct {
		kind ChildKind
		want string
	}{
		{ChildSymlink, "fspath: component is a symbolic link"},
		{ChildNotDir, "fspath: component is not a directory"},
		{ChildChanged, "fspath: component changed during the walk"},
	} {
		if got := (&RefusedError{Kind: tc.kind}).Error(); got != tc.want {
			t.Errorf("kind %d: %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestOpenChildDirAccessFlags(t *testing.T) {
	dir, fd := openDir(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	var got int
	calls := 0
	cfd, err := OpenChildDir(fd, "sub", ChildDirOptions{Access: unix.O_RDONLY,
		OpenAt: func(d int, n string, fl int, m uint32) (int, error) {
			calls++
			got = fl
			return unix.Openat(d, n, fl, m)
		}})
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(cfd); err != nil {
		t.Errorf("I/O: %v", err)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d", calls)
	}
	for _, f := range []int{unix.O_DIRECTORY, unix.O_NOFOLLOW, unix.O_CLOEXEC} {
		if got&f != f {
			t.Errorf("flags %#x missing %#x", got, f)
		}
	}
	if got&unix.O_ACCMODE != unix.O_RDONLY {
		t.Errorf("access bits = %#x", got&unix.O_ACCMODE)
	}
}

func TestWriteAllNoProgress(t *testing.T) {
	for _, n := range []int{0, -1} {
		calls := 0
		err := writeAll(-1, []byte("abc"), func(int, []byte) (int, error) {
			calls++
			if calls >= 3 {
				return 0, unix.EIO
			}
			return n, nil
		})
		if !errors.Is(err, io.ErrShortWrite) || calls != 1 {
			t.Errorf("n=%d: err=%v calls=%d", n, err, calls)
		}
	}
}

func TestWriteAllPartialAndEINTR(t *testing.T) {
	var got []byte
	calls := 0
	err := writeAll(-1, []byte("hello"), func(_ int, b []byte) (int, error) {
		calls++
		if calls == 1 {
			return 0, unix.EINTR
		}
		got = append(got, b[0])
		return 1, nil
	})
	if err != nil || string(got) != "hello" {
		t.Fatalf("err=%v got=%q", err, got)
	}
}

var writeShapes = []struct {
	name string
	o    WriteOptions
}{
	{"install", WriteOptions{Perm: 0o644, Temp: TempName{Infix: ".shachar-tmp-"}}},
	{"update", WriteOptions{Perm: 0o600, Temp: TempName{Infix: ".tmp-"}}},
	{"telemetry", WriteOptions{Perm: 0o600, Temp: TempName{Infix: ".", Suffix: ".tmp"}}},
}

func seed(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
}

func readStr(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWriteFileAt(t *testing.T) {
	const name = "out.json"
	for _, sh := range writeShapes {
		t.Run(sh.name+"/success", func(t *testing.T) {
			// umask is process-wide: keep this subtest non-parallel. 0o277 strips
			// owner-write and all group/other bits, so it changes every shape's Perm
			// (0644 and 0600); the exact Perm only results if Fchmod ran.
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			old := unix.Umask(0o277)
			t.Cleanup(func() { unix.Umask(old) })
			if err := WriteFileAt(fd, name, []byte("new"), sh.o); err != nil {
				t.Fatal(err)
			}
			if got := readStr(t, filepath.Join(dir, name)); got != "new" {
				t.Errorf("content = %q", got)
			}
			fi, _ := os.Lstat(filepath.Join(dir, name))
			if uint32(fi.Mode().Perm()) != sh.o.Perm {
				t.Errorf("perm = %o, want %o", fi.Mode().Perm(), sh.o.Perm)
			}
			if es := entries(t, dir); len(es) != 1 {
				t.Errorf("entries = %v", es)
			}
		})
		t.Run(sh.name+"/dir fsync after rename", func(t *testing.T) {
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			o := sh.o
			calls, fsyncs := 0, 0
			var hookFd int
			o.Fsync = func(int) error { fsyncs++; return nil }
			o.DirFsync = func(f int) error {
				calls++
				hookFd = f
				var a, b unix.Stat_t
				if err := unix.Fstat(f, &a); err != nil {
					t.Fatal(err)
				}
				if err := unix.Fstat(fd, &b); err != nil {
					t.Fatal(err)
				}
				if a.Dev != b.Dev || a.Ino != b.Ino {
					t.Errorf("hook fd is dev/ino %d/%d, want %d/%d", a.Dev, a.Ino, b.Dev, b.Ino)
				}
				if got := readStr(t, filepath.Join(dir, name)); got != "new" {
					t.Errorf("content at dir fsync = %q, want new", got)
				}
				if es := entries(t, dir); len(es) != 1 || es[0] != name {
					t.Errorf("entries at dir fsync = %v", es)
				}
				return nil
			}
			if err := WriteFileAt(fd, name, []byte("new"), o); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || fsyncs != 1 {
				t.Fatalf("dir fsync calls = %d, file fsync calls = %d", calls, fsyncs)
			}
			if _, e := unix.FcntlInt(uintptr(hookFd), unix.F_GETFD, 0); !errors.Is(e, unix.EBADF) {
				_ = unix.Close(hookFd)
				t.Errorf("hook fd %d still open (F_GETFD err = %v)", hookFd, e)
			}
		})
		t.Run(sh.name+"/dir fsync failure", func(t *testing.T) {
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			o := sh.o
			o.DirFsync = func(int) error { return unix.EIO }
			if err := WriteFileAt(fd, name, []byte("new"), o); !errors.Is(err, unix.EIO) {
				t.Fatalf("err = %v, want EIO", err)
			}
			if got := readStr(t, filepath.Join(dir, name)); got != "new" {
				t.Errorf("content = %q", got)
			}
			if es := entries(t, dir); len(es) != 1 || es[0] != name {
				t.Errorf("entries = %v", es)
			}
		})
		t.Run(sh.name+"/dir fsync unsupported", func(t *testing.T) {
			for _, errno := range []error{unix.EINVAL, unix.ENOTSUP} {
				dir, fd := openDir(t)
				seed(t, dir, name, "old")
				o := sh.o
				calls := 0
				o.DirFsync = func(int) error { calls++; return errno }
				if err := WriteFileAt(fd, name, []byte("new"), o); err != nil {
					t.Fatalf("%v: err = %v", errno, err)
				}
				if calls != 1 {
					t.Errorf("%v: dir fsync calls = %d", errno, calls)
				}
				if got := readStr(t, filepath.Join(dir, name)); got != "new" {
					t.Errorf("%v: content = %q", errno, got)
				}
			}
		})
		t.Run(sh.name+"/unreadable dir skips sync", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			if err := os.Chmod(dir, 0o300); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			o := sh.o
			calls := 0
			o.DirFsync = func(int) error { calls++; return nil }
			if err := WriteFileAt(fd, name, []byte("new"), o); err != nil {
				t.Fatal(err)
			}
			if calls != 0 {
				t.Errorf("dir fsync calls = %d, want 0", calls)
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if got := readStr(t, filepath.Join(dir, name)); got != "new" {
				t.Errorf("content = %q", got)
			}
		})
		t.Run(sh.name+"/temp name", func(t *testing.T) {
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			re := regexp.MustCompile(`^\.` + regexp.QuoteMeta(name) + regexp.QuoteMeta(sh.o.Temp.Infix) +
				`[0-9a-f]{16}` + regexp.QuoteMeta(sh.o.Temp.Suffix) + `$`)
			o := sh.o
			calls := 0
			o.Fsync = func(int) error {
				calls++
				var extra []string
				for _, e := range entries(t, dir) {
					if e != name {
						extra = append(extra, e)
					}
				}
				if len(extra) != 1 || !re.MatchString(extra[0]) {
					t.Errorf("extra entries = %v", extra)
				}
				return nil
			}
			if err := WriteFileAt(fd, name, []byte("new"), o); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Errorf("fsync calls = %d", calls)
			}
		})
		t.Run(sh.name+"/zero write", func(t *testing.T) {
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			o := sh.o
			calls := 0
			o.Write = func(int, []byte) (int, error) {
				calls++
				if calls >= 3 {
					return 0, unix.EIO
				}
				return 0, nil
			}
			err := WriteFileAt(fd, name, []byte("new"), o)
			if !errors.Is(err, io.ErrShortWrite) || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
			if got := readStr(t, filepath.Join(dir, name)); got != "old" {
				t.Errorf("content = %q", got)
			}
			if es := entries(t, dir); len(es) != 1 {
				t.Errorf("entries = %v", es)
			}
		})
		t.Run(sh.name+"/fsync failure", func(t *testing.T) {
			dir, fd := openDir(t)
			seed(t, dir, name, "old")
			o := sh.o
			o.Fsync = func(int) error { return unix.EIO }
			if err := WriteFileAt(fd, name, []byte("new"), o); !errors.Is(err, unix.EIO) {
				t.Fatalf("err = %v", err)
			}
			if got := readStr(t, filepath.Join(dir, name)); got != "old" {
				t.Errorf("content = %q", got)
			}
			if es := entries(t, dir); len(es) != 1 {
				t.Errorf("entries = %v", es)
			}
		})
		t.Run(sh.name+"/rename failure", func(t *testing.T) {
			dir, fd := openDir(t)
			if err := os.MkdirAll(filepath.Join(dir, name, "keep"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := WriteFileAt(fd, name, []byte("new"), sh.o); err == nil {
				t.Fatal("want error")
			}
			if es := entries(t, dir); len(es) != 1 || es[0] != name {
				t.Errorf("entries = %v", es)
			}
			if _, err := os.Lstat(filepath.Join(dir, name, "keep")); err != nil {
				t.Errorf("directory damaged: %v", err)
			}
		})
		t.Run(sh.name+"/symlink name", func(t *testing.T) {
			dir, fd := openDir(t)
			elsewhere := t.TempDir()
			target := filepath.Join(elsewhere, "target")
			if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Lstat(filepath.Join(dir, name)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("fixture is not a symlink: %v", err)
			}
			if err := WriteFileAt(fd, name, []byte("new"), sh.o); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("name is not a regular file: %v", err)
			}
			if got := readStr(t, target); got != "keep" {
				t.Errorf("target = %q", got)
			}
		})
	}
}

func TestOpenChildDirPostOpenChecks(t *testing.T) {
	t.Run("hook fd is a regular file: refused and closed", func(t *testing.T) {
		dir, fd := openDir(t)
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "plain")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		hookFd := -1
		got, err := OpenChildDir(fd, "sub", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY,
			OpenAt: func(int, string, int, uint32) (int, error) {
				var e error
				hookFd, e = unix.Open(file, unix.O_RDONLY|unix.O_CLOEXEC, 0)
				if e != nil {
					t.Fatal(e)
				}
				return hookFd, nil
			}})
		wantRefused(t, err, ChildNotDir)
		if got != -1 {
			t.Errorf("fd = %d, want -1", got)
		}
		if _, e := unix.FcntlInt(uintptr(hookFd), unix.F_GETFD, 0); !errors.Is(e, unix.EBADF) {
			_ = unix.Close(hookFd)
			t.Errorf("hook fd %d still open (F_GETFD err = %v)", hookFd, e)
		}
	})
	t.Run("hook fd already closed: stat failure", func(t *testing.T) {
		dir, fd := openDir(t)
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := OpenChildDir(fd, "sub", ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY,
			OpenAt: func(int, string, int, uint32) (int, error) {
				f, e := unix.Open(dir, unix.O_RDONLY|unix.O_CLOEXEC, 0)
				if e != nil {
					t.Fatal(e)
				}
				_ = unix.Close(f)
				return f, nil
			}})
		var oe *OpError
		if !errors.As(err, &oe) || oe.Op != "stat" || !errors.Is(err, unix.EBADF) {
			t.Fatalf("err = %v, want stat OpError EBADF", err)
		}
		if got != -1 {
			t.Errorf("fd = %d, want -1", got)
		}
	})
	t.Run("name longer than NAME_MAX: stat failure", func(t *testing.T) {
		_, fd := openDir(t)
		got, err := OpenChildDir(fd, strings.Repeat("a", 300), ChildDirOptions{Mode: 0o700, Access: unix.O_RDONLY})
		var oe *OpError
		if !errors.As(err, &oe) || oe.Op != "stat" || !errors.Is(err, unix.ENAMETOOLONG) {
			t.Fatalf("err = %v, want stat OpError ENAMETOOLONG", err)
		}
		if got != -1 {
			t.Errorf("fd = %d, want -1", got)
		}
	})
}

// invalidNames are names that are not a single path component. O_NOFOLLOW covers only the last
// component of a path, so a name with a "/" would follow links in its leading components.
var invalidNames = []string{"", ".", "..", "a/b", "/abs", "sub/", "../escape"}

func TestOpenChildDirRefusesInvalidName(t *testing.T) {
	for _, name := range invalidNames {
		t.Run(name, func(t *testing.T) {
			dir, fd := openDir(t)
			// A link at the leading component: a multi-component name must not reach through it.
			if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real", filepath.Join(dir, "a")); err != nil {
				t.Fatal(err)
			}
			opened := false
			got, err := OpenChildDir(fd, name, ChildDirOptions{
				Mode:   0o755,
				Access: unix.O_RDONLY,
				OpenAt: func(int, string, int, uint32) (int, error) { opened = true; return -1, unix.EIO },
			})
			if !errors.Is(err, ErrInvalidName) {
				t.Fatalf("err = %v, want ErrInvalidName", err)
			}
			if got != -1 {
				t.Errorf("fd = %d, want -1", got)
			}
			if opened {
				t.Error("open was attempted for an invalid name")
			}
			if es := entries(t, filepath.Join(dir, "real")); len(es) != 0 {
				t.Errorf("created through the link: %v", es)
			}
		})
	}
}

func TestWriteFileAtRefusesInvalidName(t *testing.T) {
	for _, name := range invalidNames {
		t.Run(name, func(t *testing.T) {
			dir, fd := openDir(t)
			if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real", filepath.Join(dir, "a")); err != nil {
				t.Fatal(err)
			}
			err := WriteFileAt(fd, name, []byte("x"), WriteOptions{Perm: 0o600, Temp: TempName{Infix: ".tmp-"}})
			if !errors.Is(err, ErrInvalidName) {
				t.Fatalf("err = %v, want ErrInvalidName", err)
			}
			if es := entries(t, dir); len(es) != 2 {
				t.Errorf("entries = %v, want only real and a", es)
			}
			if es := entries(t, filepath.Join(dir, "real")); len(es) != 0 {
				t.Errorf("wrote through the link: %v", es)
			}
		})
	}
}

func TestWriteFileAtMasksPerm(t *testing.T) {
	// umask is process-wide: keep this test non-parallel.
	dir, fd := openDir(t)
	old := unix.Umask(0)
	t.Cleanup(func() { unix.Umask(old) })
	perm := uint32(unix.S_ISUID | unix.S_ISGID | unix.S_ISVTX | 0o640)
	if err := WriteFileAt(fd, "out", []byte("x"), WriteOptions{Perm: perm, Temp: TempName{Infix: ".tmp-"}}); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(dir, "out"), &st); err != nil {
		t.Fatal(err)
	}
	if got := uint32(st.Mode) &^ unix.S_IFMT; got != 0o640 {
		t.Errorf("mode = %o, want 640 (special bits masked)", got)
	}
}
