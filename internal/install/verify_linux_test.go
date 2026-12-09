//go:build linux

package install

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestVerifySymlinkedSubdirectoryOpensNothingBehindIt pins that verify never opens or
// reads anything behind a symlinked subdirectory, observed with inotify rather than
// permissions, so it holds as root too. A positive control proves the watch fires.
// Mutation: making the walk follow the link (stat without AT_SYMLINK_NOFOLLOW, open
// without O_NOFOLLOW) turns it red.
func TestVerifySymlinkedSubdirectoryOpensNothingBehindIt(t *testing.T) {
	tg, entries := newInstall(t)
	const link = ".shachar/skills/linkdir"
	target := linkedDirFixture(t, tg, link, "stray.md")
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer func() {
		if err := unix.Close(fd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	for _, d := range []string{target, filepath.Join(target, "nested")} {
		if _, err := unix.InotifyAddWatch(fd, d, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
			t.Fatal(err)
		}
	}
	events := func() int {
		buf := make([]byte, 4096)
		n, err := unix.Read(fd, buf)
		if err == unix.EAGAIN {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	d, err := unix.Open(target, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(d); err != nil {
		t.Errorf("I/O: %v", err)
	}
	if events() == 0 {
		t.Fatal("positive control: opening the directory raised no inotify event")
	}

	wantOnlyLinkUnexpected(t, mustVerify(t, tg, entries), entries, link)
	if n := events(); n != 0 {
		t.Errorf("verify touched the directory behind the link (%d bytes of events)", n)
	}
}
