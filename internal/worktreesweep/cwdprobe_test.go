package worktreesweep

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
)

// The fixtures are root-proof on purpose: CI runs as uid 0, where a chmod-made
// EACCES never happens. An unreadable cwd is a pid dir with no cwd symlink
// (readlink fails ENOENT), and "another user" is the Uid: line of the fake
// status file, so every case behaves the same as root and as a user.

// fakeProc points procRoot at a fresh directory for the test and restores it.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	return root
}

// addProc creates <root>/<pid>/ holding a cwd symlink to cwd (none when cwd is
// empty) and a status file with the given contents (none when status is empty).
func addProc(t *testing.T, root, pid, cwd, status string) {
	t.Helper()
	dir := filepath.Join(root, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if cwd != "" {
		if err := os.Symlink(cwd, filepath.Join(dir, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	if status != "" {
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func statusFor(state string, realUID, effUID int) string {
	return fmt.Sprintf("Name:\tfake\nState:\t%s\nPid:\t1\nUid:\t%d\t%d\t%d\t%d\nGid:\t0\t0\t0\t0\n",
		state, realUID, effUID, effUID, effUID)
}

func TestBusyPathsCollectsCwds(t *testing.T) {
	root := fakeProc(t)
	addProc(t, root, "100", "/a/tree/sub", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	addProc(t, root, "200", "/elsewhere/", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	addProc(t, root, "self", "/ignored", "")
	addProc(t, root, "1x", "/ignored", "")

	busy, err := busyPaths()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"/a/tree/sub": true, "/elsewhere": true}
	if len(busy) != len(want) {
		t.Fatalf("busy = %v, want %v", busy, want)
	}
	for p := range want {
		if !busy[p] {
			t.Errorf("busy = %v, missing %s", busy, p)
		}
	}
	if !inUse(busy, "/a/tree") || inUse(busy, "/a/other") {
		t.Errorf("inUse over %v gave the wrong answer", busy)
	}
}

func TestBusyPathsSkipsOtherUsersProcess(t *testing.T) {
	root := fakeProc(t)
	other := os.Getuid() + 1
	addProc(t, root, "100", "", statusFor("S (sleeping)", other, other))
	addProc(t, root, "200", "/a/tree", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))

	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("other user's process must be skipped: %v", err)
	}
	if !busy["/a/tree"] || len(busy) != 1 {
		t.Errorf("busy = %v", busy)
	}
}

func TestBusyPathsErrorsOnOwnUnreadableCwd(t *testing.T) {
	for name, uids := range map[string][2]int{
		"real and effective": {os.Getuid(), os.Getuid()},
		"real only":          {os.Getuid(), os.Getuid() + 1},
		"effective only":     {os.Getuid() + 1, os.Getuid()},
	} {
		t.Run(name, func(t *testing.T) {
			root := fakeProc(t)
			addProc(t, root, "100", "", statusFor("S (sleeping)", uids[0], uids[1]))
			if busy, err := busyPaths(); err == nil {
				t.Fatalf("same-uid process with unreadable cwd must error, got %v", busy)
			}
		})
	}
}

func TestBusyPathsSkipsExitedProcess(t *testing.T) {
	root := fakeProc(t)
	addProc(t, root, "100", "", "") // no cwd, no status: it exited
	addProc(t, root, "200", "/a/tree", statusFor("R (running)", os.Getuid(), os.Getuid()))

	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("exited process must be skipped: %v", err)
	}
	if !busy["/a/tree"] || len(busy) != 1 {
		t.Errorf("busy = %v", busy)
	}
}

func TestBusyPathsSkipsZombie(t *testing.T) {
	root := fakeProc(t)
	addProc(t, root, "100", "", statusFor("Z (zombie)", os.Getuid(), os.Getuid()))
	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("zombie must be skipped: %v", err)
	}
	if len(busy) != 0 {
		t.Errorf("busy = %v, want empty", busy)
	}
}

// An exiting process loses its cwd just before it reads as a zombie, so the
// first look finds a live status with no cwd.
func TestBusyPathsSkipsProcessCaughtExiting(t *testing.T) {
	root := fakeProc(t)
	addProc(t, root, "100", "", statusFor("R (running)", os.Getuid(), os.Getuid()))
	addProc(t, root, "200", "/a/tree", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	exiting := filepath.Join(root, "100", "cwd")
	looks := 0
	old := readlinkCwd
	readlinkCwd = func(path string) (string, error) {
		if path == exiting {
			if looks++; looks == 2 {
				addProc(t, root, "100", "", statusFor("Z (zombie)", os.Getuid(), os.Getuid()))
			}
		}
		return old(path)
	}
	t.Cleanup(func() { readlinkCwd = old })

	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("a process caught exiting must be skipped: %v", err)
	}
	if !busy["/a/tree"] || len(busy) != 1 {
		t.Errorf("busy = %v", busy)
	}
}

func TestBusyPathsErrorsOnUnparsableStatus(t *testing.T) {
	for name, status := range map[string]string{
		"garbage":      "this is not a status file\n",
		"no uid":       "Name:\tx\nState:\tS (sleeping)\n",
		"no state":     "Name:\tx\nUid:\t1\t1\t1\t1\n",
		"bad uid":      "State:\tS (sleeping)\nUid:\tabc\tdef\t0\t0\n",
		"short uid":    "State:\tS (sleeping)\nUid:\t1\n",
		"empty state":  "State:\nUid:\t1\t1\t1\t1\n",
		"only newline": "\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := fakeProc(t)
			addProc(t, root, "100", "", status)
			if busy, err := busyPaths(); err == nil {
				t.Fatalf("unparsable status must error, got %v", busy)
			}
		})
	}
}

func TestBusyPathsErrorsOnUnreadableStatus(t *testing.T) {
	root := fakeProc(t)
	addProc(t, root, "100", "", "")
	// A directory where the status file belongs: reading it fails with
	// something other than "does not exist", and no chmod is involved.
	if err := os.Mkdir(filepath.Join(root, "100", "status"), 0o755); err != nil {
		t.Fatal(err)
	}
	if busy, err := busyPaths(); err == nil {
		t.Fatalf("unreadable status must error, got %v", busy)
	}
}

func TestBusyPathsErrorsOnMissingProcRoot(t *testing.T) {
	root := fakeProc(t)
	procRoot = filepath.Join(root, "absent")
	if busy, err := busyPaths(); err == nil {
		t.Fatalf("missing procRoot must error, got %v", busy)
	}
}

func TestInUsePrefixEdgeCases(t *testing.T) {
	busy := map[string]bool{"/a/tree2": true, "/a/tre": true, "/b/x": true}
	for _, tc := range []struct {
		name string
		busy map[string]bool
		tree string
		want bool
	}{
		{"sibling sharing a name prefix", busy, "/a/tree", false},
		{"exact match", map[string]bool{"/a/tree": true}, "/a/tree", true},
		{"below the tree", map[string]bool{"/a/tree/sub/deep": true}, "/a/tree", true},
		{"tree is below the busy path", map[string]bool{"/a": true}, "/a/tree", false},
		{"trailing slash on tree", map[string]bool{"/a/tree/sub": true}, "/a/tree/", true},
		{"unclean tree", map[string]bool{"/a/tree/sub": true}, "/a/./x/../tree", true},
		{"unclean busy path", map[string]bool{"/a//tree/../tree/sub": true}, "/a/tree", true},
		{"root tree", map[string]bool{"/a/b": true}, "/", true},
		{"empty busy set", map[string]bool{}, "/a/tree", false},
		{"nil busy set", nil, "/a/tree", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := inUse(tc.busy, tc.tree); got != tc.want {
				t.Errorf("inUse(%v, %q) = %v, want %v", tc.busy, tc.tree, got, tc.want)
			}
		})
	}
}

// The scan is pointed at a root holding only a link to this process's real
// /proc entry, not at all of /proc: a full scan legitimately errors (fail
// closed) on hosts where some same-user process, such as an sshd privilege
// separation child, is non-dumpable and its cwd is unreadable.
func TestBusyPathsFindsOwnCwdInRealProc(t *testing.T) {
	pid := strconv.Itoa(os.Getpid())
	if _, err := os.Stat("/proc/" + pid + "/cwd"); err != nil {
		t.Skip("no /proc on this system")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wd, err = filepath.EvalSymlinks(wd)
	if err != nil {
		t.Fatal(err)
	}
	root := fakeProc(t)
	if err := os.Symlink("/proc/"+pid, filepath.Join(root, pid)); err != nil {
		t.Fatal(err)
	}
	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("busyPaths over the real /proc entry: %v", err)
	}
	if !inUse(busy, wd) {
		t.Errorf("own cwd %s not found in busy set %v", wd, busy)
	}
}

// denyCwd makes readlinkCwd fail with EACCES for the cwd link of each pid
// under root, as a non-dumpable process's does, and restores it.
func denyCwd(t *testing.T, root string, pids ...string) {
	t.Helper()
	denied := map[string]bool{}
	for _, pid := range pids {
		denied[filepath.Join(root, pid, "cwd")] = true
	}
	old := readlinkCwd
	readlinkCwd = func(path string) (string, error) {
		if denied[path] {
			return "", &fs.PathError{Op: "readlink", Path: path, Err: syscall.EACCES}
		}
		return old(path)
	}
	t.Cleanup(func() { readlinkCwd = old })
}

func requireLinuxProbe(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the permission-denied skip is the Linux probe's")
	}
}

func TestBusyPathsSkipsSameUIDPermissionDeniedOnceOwnCwdReads(t *testing.T) {
	requireLinuxProbe(t)
	root := fakeProc(t)
	self := strconv.Itoa(os.Getpid())
	addProc(t, root, self, "/own/cwd", statusFor("R (running)", os.Getuid(), os.Getuid()))
	addProc(t, root, "100", "/locker/cwd", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	addProc(t, root, "200", "/a/tree", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	denyCwd(t, root, "100")

	busy, err := busyPaths()
	if err != nil {
		t.Fatalf("a same-uid non-dumpable process must be skipped: %v", err)
	}
	if !busy["/a/tree"] || !busy["/own/cwd"] || busy["/locker/cwd"] || len(busy) != 2 {
		t.Errorf("busy = %v", busy)
	}
}

func TestBusyPathsFailsClosedOnPermissionDeniedWhenOwnCwdIsUnreadable(t *testing.T) {
	requireLinuxProbe(t)
	root := fakeProc(t)
	self := strconv.Itoa(os.Getpid())
	addProc(t, root, self, "/own/cwd", statusFor("R (running)", os.Getuid(), os.Getuid()))
	addProc(t, root, "100", "/locker/cwd", statusFor("S (sleeping)", os.Getuid(), os.Getuid()))
	denyCwd(t, root, "100", self)

	if busy, err := busyPaths(); err == nil {
		t.Fatalf("an unreadable own cwd must fail the probe, got %v", busy)
	}
}

func TestBusyPathsFailsClosedOnPermissionDeniedWithBadStatus(t *testing.T) {
	requireLinuxProbe(t)
	root := fakeProc(t)
	self := strconv.Itoa(os.Getpid())
	addProc(t, root, self, "/own/cwd", statusFor("R (running)", os.Getuid(), os.Getuid()))
	addProc(t, root, "100", "/locker/cwd", "garbage\n")
	denyCwd(t, root, "100")

	if busy, err := busyPaths(); err == nil {
		t.Fatalf("a denied cwd with an unparsable status must fail the probe, got %v", busy)
	}
}

func TestParseLsofCwd(t *testing.T) {
	self := 4242
	out := "p4242\nfcwd\nn/Users/me/repo\np77\nfcwd\nn/private/var/tree/sub/\np88\nfcwd\nnrelative\n"
	busy, err := parseLsofCwd([]byte(out), self)
	if err != nil {
		t.Fatal(err)
	}
	if !busy["/Users/me/repo"] || !busy["/private/var/tree/sub"] || len(busy) != 2 {
		t.Errorf("busy = %v", busy)
	}
	if !inUse(busy, "/private/var/tree") {
		t.Errorf("a process inside the tree was not found in %v", busy)
	}
	for name, bad := range map[string]string{
		"empty":             "",
		"own pid missing":   "p77\nfcwd\nn/elsewhere\n",
		"malformed pid":     "pabc\nn/x\np4242\nn/own\n",
		"name before a pid": "n/x\np4242\nn/own\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseLsofCwd([]byte(bad), self); err == nil {
				t.Fatalf("parseLsofCwd(%q) = %v, want an error", bad, got)
			}
		})
	}
}
