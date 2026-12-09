package telemetry

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// No test in this file calls t.Parallel: the otlpWrite/otlpFsync/otlpOpenDirAt seams are package
// globals.

const (
	writerSecret  = "s3cr3t-token"
	writerContent = "OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20" + writerSecret + "\n"
)

// writerRoot returns a symlink-free temp root (a symlinked TMPDIR would trip the writer).
func writerRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func writerRequireFile(t *testing.T, p, want string) {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %v, want regular 0600", p, fi.Mode())
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s content = %q, want %q", p, got, want)
	}
}

func writerNoSecret(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), writerSecret) {
		t.Fatalf("error leaks content: %v", err)
	}
}

func writerEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func TestWriteOTLPFileReplacesFinalSymlink(t *testing.T) {
	setup := func(t *testing.T) (cfg, link string) {
		root := writerRoot(t)
		cfg = filepath.Join(root, "cfg")
		if err := os.MkdirAll(filepath.Join(cfg, "target"), 0o700); err != nil {
			t.Fatal(err)
		}
		return cfg, filepath.Join(cfg, "otlp.env")
	}
	t.Run("same-bytes-target", func(t *testing.T) {
		cfg, link := setup(t)
		target := filepath.Join(cfg, "target", "otlp.env")
		if err := os.WriteFile(target, []byte(writerContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target/otlp.env", link); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(link, []byte(writerContent)); err != nil {
			t.Fatal(err)
		}
		writerRequireFile(t, link, writerContent) // Lstat: the link was replaced, not followed.
		writerRequireFile(t, target, writerContent)
	})
	t.Run("dangling", func(t *testing.T) {
		cfg, link := setup(t)
		if err := os.Symlink("target/otlp.env", link); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(link, []byte(writerContent)); err != nil {
			t.Fatal(err)
		}
		writerRequireFile(t, link, writerContent)
		if got := writerEntries(t, filepath.Join(cfg, "target")); len(got) != 0 {
			t.Fatalf("target dir = %v, want empty", got)
		}
	})
}

func TestWriteOTLPFileLeavesLooserParentAlone(t *testing.T) {
	root := writerRoot(t)
	cfg := filepath.Join(root, "cfg")
	sub := filepath.Join(cfg, "shachar")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{cfg, sub} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(sub, "otlp.env")
	for _, content := range []string{writerContent, writerContent + "# more\n"} {
		if err := WriteOTLPFile(p, []byte(content)); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{cfg, sub} {
			fi, err := os.Stat(d)
			if err != nil {
				t.Fatal(err)
			}
			if !fi.IsDir() || fi.Mode().Perm() != 0o755 {
				t.Fatalf("%s mode = %v, want dir 0755", d, fi.Mode())
			}
		}
		writerRequireFile(t, p, content)
	}
}

func TestWriteOTLPFileThroughExecuteOnlyAncestor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("relies on Linux O_PATH")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	root := writerRoot(t)
	a := filepath.Join(root, "a")
	if err := os.MkdirAll(filepath.Join(a, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(a, 0o700) })
	if err := os.Chmod(a, 0o111); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(a, "b", "otlp.env")
	// O_RDONLY directory descriptors fail here with EACCES; O_PATH ones do not.
	if err := WriteOTLPFile(p, []byte(writerContent)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a, 0o700); err != nil {
		t.Fatal(err)
	}
	writerRequireFile(t, p, writerContent)
}

// Root-proof (CI runs go test as uid 0, so permission-based failures cannot be used): the temp
// name "."+name+"."+16 hex+".tmp" exceeds NAME_MAX (255) at any privilege, forcing the create to
// fail while the final name itself is legal. A failed exclusive create makes nothing, so this
// proves the error is wrapped and content-free and nothing is left, not the cleanup path; the
// rename-failure test below proves cleanup after a real temp create.
func TestWriteOTLPFileCreateFailureLeavesNothing(t *testing.T) {
	root := writerRoot(t)
	cfg := filepath.Join(root, "cfg")
	p := filepath.Join(cfg, strings.Repeat("o", 250))
	err := WriteOTLPFile(p, []byte(writerContent))
	if err == nil || !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("err = %v, want ENAMETOOLONG", err)
	}
	writerNoSecret(t, err)
	if got := writerEntries(t, cfg); len(got) != 0 {
		t.Fatalf("cfg = %v, want empty", got)
	}
}

func writerOldFile(t *testing.T) (dir, p string) {
	t.Helper()
	dir = filepath.Join(writerRoot(t), "cfg")
	p = filepath.Join(dir, "otlp.env")
	if err := WriteOTLPFile(p, []byte("OLD=1\n")); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func requireOldIntact(t *testing.T, dir, p string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	writerNoSecret(t, err)
	if got := writerEntries(t, dir); len(got) != 1 || got[0] != "otlp.env" {
		t.Fatalf("dir = %v, want [otlp.env]", got)
	}
	writerRequireFile(t, p, "OLD=1\n")
}

func TestWriteOTLPFileCleansUpAfterWriteFailure(t *testing.T) {
	dir, p := writerOldFile(t)
	otlpWrite = func(int, []byte) (int, error) { return 0, unix.EIO }
	t.Cleanup(func() { otlpWrite = unix.Write })
	requireOldIntact(t, dir, p, WriteOTLPFile(p, []byte(writerContent)), unix.EIO)
}

func TestWriteOTLPFileCleansUpAfterSyncFailure(t *testing.T) {
	dir, p := writerOldFile(t)
	otlpFsync = func(int) error { return unix.EIO }
	t.Cleanup(func() { otlpFsync = unix.Fsync })
	requireOldIntact(t, dir, p, WriteOTLPFile(p, []byte(writerContent)), unix.EIO)
}

func TestWriteOTLPFileShortWriteCleansUp(t *testing.T) {
	dir, p := writerOldFile(t)
	otlpWrite = func(int, []byte) (int, error) { return 0, nil }
	t.Cleanup(func() { otlpWrite = unix.Write })
	requireOldIntact(t, dir, p, WriteOTLPFile(p, []byte(writerContent)), io.ErrShortWrite)
}

func TestWriteOTLPFileCompletesPartialAndInterruptedWrites(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(fd int, b []byte) (int, error)
	}{
		{"one byte at a time", func(fd int, b []byte) (int, error) { return unix.Write(fd, b[:1]) }},
		{"EINTR then success", func() func(int, []byte) (int, error) {
			interrupted := false
			return func(fd int, b []byte) (int, error) {
				if !interrupted {
					interrupted = true
					return 0, unix.EINTR
				}
				return unix.Write(fd, b)
			}
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			otlpWrite = func(fd int, b []byte) (int, error) { calls++; return tc.write(fd, b) }
			t.Cleanup(func() { otlpWrite = unix.Write })
			dir := filepath.Join(writerRoot(t), "cfg")
			p := filepath.Join(dir, "otlp.env")
			if err := WriteOTLPFile(p, []byte(writerContent)); err != nil {
				t.Fatal(err)
			}
			if calls < 2 {
				t.Fatalf("otlpWrite calls = %d, want >= 2 (seam not exercised)", calls)
			}
			writerRequireFile(t, p, writerContent)
			if got := writerEntries(t, dir); len(got) != 1 || got[0] != "otlp.env" {
				t.Fatalf("dir = %v, want [otlp.env]", got)
			}
		})
	}
}

// Root-proof: renaming a file over a non-empty directory fails at any uid, after the temp file was
// really created, written and synced — so this proves the temp file is removed.
func TestWriteOTLPFileCleansUpAfterRenameFailure(t *testing.T) {
	dir := filepath.Join(writerRoot(t), "cfg")
	p := filepath.Join(dir, "otlp.env")
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(p, "keep")
	if err := os.WriteFile(keep, []byte("KEEP=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := WriteOTLPFile(p, []byte(writerContent))
	if err == nil || !strings.HasPrefix(err.Error(), "write "+p+": ") {
		t.Fatalf("err = %v, want a wrapped rename failure", err)
	}
	writerNoSecret(t, err)
	if got := writerEntries(t, dir); len(got) != 1 || got[0] != "otlp.env" {
		t.Fatalf("dir = %v, want [otlp.env] (temp file left behind?)", got)
	}
	writerRequireDirKeep(t, p, keep)
}

// writerRequireDirKeep asserts p is still a directory holding only keep, unchanged.
func writerRequireDirKeep(t *testing.T, p, keep string) {
	t.Helper()
	if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
		t.Fatalf("final name no longer a directory: %v, %v", fi, err)
	}
	if got := writerEntries(t, p); len(got) != 1 || got[0] != "keep" {
		t.Fatalf("directory = %v, want [keep]", got)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "KEEP=1\n" {
		t.Fatalf("keep = %q, %v", got, err)
	}
}

// otlpSwapBeforeOpen makes the walk's directory open of name swap it, first, for what replace
// creates at its path (the original directory moves to "<path>.moved").
func otlpSwapBeforeOpen(t *testing.T, name string, replace func(path string) error) *error {
	t.Helper()
	var swapErr error
	otlpOpenDirAt = func(dirFd int, n string, flags int, mode uint32) (int, error) {
		if n == name {
			path := filepath.Join(fdPath(t, dirFd), n)
			swapErr = errors.Join(os.Rename(path, path+".moved"), replace(path))
		}
		return unix.Openat(dirFd, n, flags, mode)
	}
	t.Cleanup(func() { otlpOpenDirAt = unix.Openat })
	return &swapErr
}

// fdPath names the directory dirFd refers to; Linux-only (/proc), as the swap tests are.
func fdPath(t *testing.T, dirFd int) string {
	t.Helper()
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(dirFd))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A component that passes the stat but is swapped before the open is refused and nothing is
// written behind it.
func TestWriteOTLPFileRefusesComponentSwappedMidWalk(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("locates the walk's directory through /proc")
	}
	for _, tc := range []struct {
		name    string
		replace func(root string) func(path string) error
		want    string
	}{
		{"symlink", func(root string) func(string) error {
			return func(path string) error { return os.Symlink(filepath.Join(root, "elsewhere"), path) }
		}, "is a symbolic link; refusing to write through it"},
		{"regular file", func(string) func(string) error {
			return func(path string) error { return os.WriteFile(path, nil, 0o600) }
		}, "is not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writerRoot(t)
			cfg := filepath.Join(root, "cfg")
			elsewhere := filepath.Join(root, "elsewhere")
			for _, d := range []string{filepath.Join(cfg, "shachar"), elsewhere} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			swapErr := otlpSwapBeforeOpen(t, "cfg", tc.replace(root))
			err := WriteOTLPFile(filepath.Join(cfg, "shachar", "otlp.env"), []byte(writerContent))
			if *swapErr != nil {
				t.Fatal(*swapErr)
			}
			if want := cfg + " " + tc.want; err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if got := writerEntries(t, elsewhere); len(got) != 0 {
				t.Fatalf("elsewhere = %v, want empty", got)
			}
			if got := writerEntries(t, filepath.Join(cfg+".moved", "shachar")); len(got) != 0 {
				t.Fatalf("original shachar dir = %v, want empty", got)
			}
		})
	}
}

// The path-based writer renamed by path and would have resolved through the swapped-in link; the
// descriptor-relative one renames inside the directory it checked.
func TestWriteOTLPFileRenamesInTheCheckedDirectory(t *testing.T) {
	root := writerRoot(t)
	cfg := filepath.Join(root, "cfg")
	moved := filepath.Join(root, "moved")
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	var swapErr error
	otlpFsync = func(fd int) error {
		swapErr = errors.Join(os.Rename(cfg, moved), os.Mkdir(elsewhere, 0o700), os.Symlink(elsewhere, cfg))
		return unix.Fsync(fd)
	}
	t.Cleanup(func() { otlpFsync = unix.Fsync })
	err := WriteOTLPFile(filepath.Join(cfg, "otlp.env"), []byte(writerContent))
	if swapErr != nil {
		t.Fatal(swapErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	writerRequireFile(t, filepath.Join(moved, "otlp.env"), writerContent)
	if got := writerEntries(t, elsewhere); len(got) != 0 {
		t.Fatalf("elsewhere = %v, want empty", got)
	}
}

func TestWriteOTLPFileRefusalMessages(t *testing.T) {
	root := writerRoot(t)
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	err := WriteOTLPFile(filepath.Join(root, "link", "shachar", "otlp.env"), []byte(writerContent))
	if want := root + "/link is a symbolic link; refusing to write through it"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if got := writerEntries(t, real); len(got) != 0 {
		t.Fatalf("real = %v, want empty", got)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = WriteOTLPFile(filepath.Join(root, "file", "otlp.env"), []byte(writerContent))
	if want := root + "/file is not a directory"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// An open that fails with ELOOP on a component that is still a directory is reported as a change
// during the walk, not as a symlink or a non-directory.
func TestOpenOTLPChildChangedMessage(t *testing.T) {
	root := writerRoot(t)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, otlpDirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	otlpOpenDirAt = func(int, string, int, uint32) (int, error) { return -1, unix.ELOOP }
	t.Cleanup(func() { otlpOpenDirAt = unix.Openat })
	got, err := openOTLPChild(fd, "sub", "/shown/sub")
	if got != -1 {
		t.Errorf("fd = %d, want -1", got)
	}
	const want = "/shown/sub changed during the walk; refusing to write through it"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}
