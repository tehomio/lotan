package usagewriter

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// The helper-process protocol. A test re-executes this test binary with
// helperModeEnv set; TestMain then runs the named helper instead of the tests.
// Every step is a line on the helper's stdout answered, where the helper
// waits, by a line (or EOF) on its stdin: no step depends on a sleep.
const (
	helperModeEnv = "USAGEWRITER_LEASE_HELPER"
	helperHome    = "USAGEWRITER_LEASE_HOME"

	// modeHold acquires the lease, prints "locked", and waits for stdin EOF,
	// then exits WITHOUT closing the lease (process exit releases it).
	modeHold = "hold"
	// modeExec acquires the lease, prints "locked", waits for one stdin line,
	// then execs this binary again in modeAfterExec, keeping the lease
	// unclosed across the exec.
	modeExec = "exec"
	// modeAfterExec is the new image: it reports whether any descriptor it
	// inherited refers to the lock file, prints "execd", and waits for EOF.
	modeAfterExec = "after-exec"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperModeEnv); mode != "" {
		os.Exit(runHelper(mode))
	}
	os.Exit(m.Run())
}

// runHelper is the helper process's main.
func runHelper(mode string) int {
	home := os.Getenv(helperHome)
	in := bufio.NewReader(os.Stdin)
	switch mode {
	case modeHold, modeExec:
		lease, err := Acquire(home)
		if err != nil {
			_, _ = os.Stdout.WriteString("error " + err.Error() + "\n")
			return 2
		}
		_, _ = os.Stdout.WriteString("locked\n")
		if mode == modeHold {
			_, _ = io.Copy(io.Discard, in)
			runtime.KeepAlive(lease)
			return 0
		}
		if _, err := in.ReadString('\n'); err != nil {
			return 3
		}
		env := []string{helperModeEnv + "=" + modeAfterExec}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, helperModeEnv+"=") {
				env = append(env, kv)
			}
		}
		err = syscall.Exec(os.Args[0], os.Args, env) //nolint:gosec // re-exec of the test binary by design
		runtime.KeepAlive(lease)
		_, _ = os.Stdout.WriteString("error exec " + err.Error() + "\n")
		return 4
	case modeAfterExec:
		if inheritsLock(filepath.Join(home, LockFileName)) {
			_, _ = os.Stdout.WriteString("inherited\n")
		}
		_, _ = os.Stdout.WriteString("execd\n")
		_, _ = io.Copy(io.Discard, in)
		return 0
	}
	return 5
}

// inheritsLock reports whether any open descriptor of this process refers to
// path.
func inheritsLock(path string) bool {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == path {
			return true
		}
	}
	return false
}

// privateHome makes a temporary user home whose ~/.lotan is a private 0700
// directory and points HOME at it. It returns the canonical ~/.lotan.
func privateHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".lotan")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// mustAcquire acquires the lease of root and closes it at cleanup.
func mustAcquire(t *testing.T, root string) *Lease {
	t.Helper()
	l, err := Acquire(root)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// lockInode is the inode of root's lock file.
func lockInode(t *testing.T, root string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, LockFileName), &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// independentlyLocked reports whether an exclusive flock on root's lock file,
// through a descriptor opened here and not through Acquire, would contend.
func independentlyLocked(t *testing.T, root string) bool {
	t.Helper()
	fd, err := unix.Open(filepath.Join(root, LockFileName), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		_ = unix.Flock(fd, unix.LOCK_UN)
		return false
	}
	if !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return true
}

func TestUsageLeaseAcquiresAPrivateLockFile(t *testing.T) {
	root := privateHome(t)
	l := mustAcquire(t, root)
	info, err := os.Lstat(filepath.Join(root, LockFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 0 {
		t.Fatalf("lock file mode %v size %d, want an empty regular 0600 file", info.Mode(), info.Size())
	}
	if !independentlyLocked(t, root) {
		t.Fatal("the lease does not hold the flock")
	}
	runtime.KeepAlive(l)
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestUsageLeaseContentionLeavesTheHolderUntouched(t *testing.T) {
	root := privateHome(t)
	holder := mustAcquire(t, root)
	ino := lockInode(t, root)
	if _, err := Acquire(root); !errors.Is(err, ErrContended) {
		t.Fatalf("second Acquire = %v, want ErrContended", err)
	}
	if got := lockInode(t, root); got != ino {
		t.Fatalf("contention replaced the lock file: inode %d -> %d", ino, got)
	}
	if !independentlyLocked(t, root) {
		t.Fatal("a contender released the holder's lease")
	}
	runtime.KeepAlive(holder)
}

func TestUsageLeaseCloseIsIdempotentAndReacquiresTheSameInode(t *testing.T) {
	root := privateHome(t)
	l, err := Acquire(root)
	if err != nil {
		t.Fatal(err)
	}
	ino := lockInode(t, root)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	var nilLease *Lease
	if err := nilLease.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if independentlyLocked(t, root) {
		t.Fatal("Close left the flock held")
	}
	again := mustAcquire(t, root)
	if got := lockInode(t, root); got != ino {
		t.Fatalf("reacquisition used inode %d, want the stable %d (no deletion)", got, ino)
	}
	runtime.KeepAlive(again)
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestUsageLeaseRefusesUnsafeLocations(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  error
	}{
		{"missing home", func(t *testing.T, root string) {
			if err := os.Remove(root); err != nil {
				t.Fatal(err)
			}
		}, ErrMissing},
		{"home broader than owner-only", func(t *testing.T, root string) {
			if err := os.Chmod(root, 0o755); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"home is a symlink", func(t *testing.T, root string) {
			real := filepath.Join(filepath.Dir(root), "real-lotan")
			if err := os.Rename(root, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, root); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"parent writable by others", func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Dir(root), 0o777); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"lock is a symlink", func(t *testing.T, root string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, LockFileName)); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"lock is a directory", func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, LockFileName), 0o700); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"lock is a fifo", func(t *testing.T, root string) {
			if err := unix.Mkfifo(filepath.Join(root, LockFileName), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
		{"lock is permissive", func(t *testing.T, root string) {
			writeLock(t, root, 0o644)
		}, ErrUnsafe},
		{"lock is narrower than 0600", func(t *testing.T, root string) {
			writeLock(t, root, 0o400)
		}, ErrUnsafe},
		{"lock is hard-linked", func(t *testing.T, root string) {
			writeLock(t, root, 0o600)
			if err := os.Link(filepath.Join(root, LockFileName), filepath.Join(root, "alias")); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafe},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := privateHome(t)
			c.setup(t, root)
			before := snapshotTree(t, filepath.Dir(root))
			l, err := Acquire(root)
			if l != nil {
				_ = l.Close()
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("Acquire = %v, want %v", err, c.want)
			}
			if strings.Contains(err.Error(), root) {
				t.Fatalf("error %q embeds the path", err)
			}
			if after := snapshotTree(t, filepath.Dir(root)); after != before {
				t.Fatalf("a refused Acquire changed the tree:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// A lock file owned by another user is refused; the euid seam stands in for
// the foreign owner so the refusal is also reached when the suite runs as
// root, where no unprivileged chown fixture exists.
func TestUsageLeaseRefusesAForeignOwnedLock(t *testing.T) {
	root := privateHome(t)
	writeLock(t, root, 0o600)
	old := euid
	euid = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { euid = old })
	if _, err := Acquire(root); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("Acquire = %v, want ErrUnsafe", err)
	}
	euid = old
	runtime.KeepAlive(mustAcquire(t, root))
}

func writeLock(t *testing.T, root string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, LockFileName)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// snapshotTree is a description of every entry under dir (name, mode, inode),
// to show a refusal neither created, chmod-ed nor replaced anything.
func snapshotTree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		fmt.Fprintf(&b, "%s:%o:%d:%d;", rel, st.Mode, st.Nlink, st.Ino)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// helper is one running helper process with line-oriented stdio.
type helper struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Reader
}

func startHelper(t *testing.T, root, mode string) *helper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), helperModeEnv+"="+mode, helperHome+"="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{cmd: cmd, stdin: stdin, out: bufio.NewReader(stdout)}
	t.Cleanup(func() {
		_ = h.stdin.Close()
		_ = h.cmd.Process.Kill()
		_ = h.cmd.Wait()
	})
	return h
}

// expect reads the helper's next line and fails unless it is want.
func (h *helper) expect(t *testing.T, want string) {
	t.Helper()
	line, err := h.out.ReadString('\n')
	if err != nil {
		t.Fatalf("helper output ended (%v) before %q", err, want)
	}
	if got := strings.TrimSuffix(line, "\n"); got != want {
		t.Fatalf("helper said %q, want %q", got, want)
	}
}

// A lease held by another process contends; that process's death — clean exit
// without Close, or SIGKILL — releases it.
func TestUsageLeaseIsReleasedByProcessExit(t *testing.T) {
	for _, kill := range []bool{false, true} {
		name := map[bool]string{false: "clean exit", true: "killed"}[kill]
		t.Run(name, func(t *testing.T) {
			root := privateHome(t)
			h := startHelper(t, root, modeHold)
			h.expect(t, "locked")
			if _, err := Acquire(root); !errors.Is(err, ErrContended) {
				t.Fatalf("Acquire while the helper holds = %v, want ErrContended", err)
			}
			if kill {
				if err := h.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			} else if err := h.stdin.Close(); err != nil {
				t.Fatal(err)
			}
			_ = h.cmd.Wait()
			runtime.KeepAlive(mustAcquire(t, root))
		})
	}
}

// The lease is close-on-exec: a holder that execs keeps it until the exec,
// and the new image neither inherits the descriptor nor holds the lease.
func TestUsageLeaseDoesNotSurviveExec(t *testing.T) {
	root := privateHome(t)
	h := startHelper(t, root, modeExec)
	h.expect(t, "locked")
	if _, err := Acquire(root); !errors.Is(err, ErrContended) {
		t.Fatalf("Acquire before the exec = %v, want ErrContended", err)
	}
	if _, err := h.stdin.Write([]byte("exec\n")); err != nil {
		t.Fatal(err)
	}
	h.expect(t, "execd")
	l := mustAcquire(t, root)
	if err := h.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.cmd.Wait(); err != nil {
		t.Fatalf("helper after exec: %v", err)
	}
	runtime.KeepAlive(l)
}

// openFDs counts this process's open descriptors; the test is skipped where
// /proc/self/fd is unavailable.
func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	return len(entries)
}

// A follower calls Acquire once per poll: a contended Acquire must leave no
// descriptor open, however many times it repeats.
func TestUsageLeaseRepeatedContentionLeavesNoDescriptor(t *testing.T) {
	root := privateHome(t)
	holder := mustAcquire(t, root)
	before := openFDs(t)
	for i := 0; i < 200; i++ {
		l, err := Acquire(root)
		if l != nil || !errors.Is(err, ErrContended) {
			t.Fatalf("Acquire #%d = (%v, %v), want (nil, ErrContended)", i, l, err)
		}
	}
	if after := openFDs(t); after != before {
		t.Fatalf("200 contended Acquire calls leaked descriptors: %d -> %d", before, after)
	}
	if !independentlyLocked(t, root) {
		t.Fatal("repeated contention released the holder's lease")
	}
	runtime.KeepAlive(holder)
}

// A failed Acquire leaves no descriptor open either, and a later poll can
// still take the lease once the cause is gone.
func TestUsageLeaseRepeatedFailureLeavesNoDescriptor(t *testing.T) {
	root := privateHome(t)
	writeLock(t, root, 0o644)
	before := openFDs(t)
	for i := 0; i < 200; i++ {
		l, err := Acquire(root)
		if l != nil || !errors.Is(err, ErrUnsafe) {
			t.Fatalf("Acquire #%d = (%v, %v), want (nil, ErrUnsafe)", i, l, err)
		}
	}
	if after := openFDs(t); after != before {
		t.Fatalf("200 failed Acquire calls leaked descriptors: %d -> %d", before, after)
	}
	if err := os.Chmod(filepath.Join(root, LockFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(mustAcquire(t, root))
}

// A follower polling a held lease takes it over, on the same inode, as soon
// as the holder lets go.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestUsageLeaseFollowerTakesOverAfterRelease(t *testing.T) {
	root := privateHome(t)
	holder, err := Acquire(root)
	if err != nil {
		t.Fatal(err)
	}
	ino := lockInode(t, root)
	for i := 0; i < 3; i++ {
		if _, err := Acquire(root); !errors.Is(err, ErrContended) {
			t.Fatalf("follower poll #%d = %v, want ErrContended", i, err)
		}
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	follower := mustAcquire(t, root)
	if got := lockInode(t, root); got != ino {
		t.Fatalf("takeover used inode %d, want the stable %d", got, ino)
	}
	if !independentlyLocked(t, root) {
		t.Fatal("the follower that took over does not hold the flock")
	}
	runtime.KeepAlive(follower)
}
