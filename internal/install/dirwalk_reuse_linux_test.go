package install

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestReconcileTempNameShape watches the entry's directory with inotify and
// asserts the temp file reconcile creates is named
// ".<name>.shachar-tmp-<16 hex>" (the name install tooling and cleanup rely on).
// Seam-free: the kernel queues the IN_CREATE event, so no goroutine is needed.
func TestReconcileTempNameShape(t *testing.T) {
	tg, entries := newInstall(t)
	e := entries[0]
	target := tg.Path(e.Path)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	ifd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer func() {
		if err := unix.Close(ifd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	if _, err := unix.InotifyAddWatch(ifd, filepath.Dir(target), unix.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, tg, entries)

	buf := make([]byte, 8192)
	n, err := unix.Read(ifd, buf)
	if err != nil {
		t.Fatalf("no create events: %v", err)
	}
	re := regexp.MustCompile("^\\." + regexp.QuoteMeta(filepath.Base(target)) + "\\.shachar-tmp-[0-9a-f]{16}$")
	var names []string
	for off := 0; off < n; {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
		nameBytes := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
		names = append(names, strings.TrimRight(string(nameBytes), "\x00"))
		off += unix.SizeofInotifyEvent + int(ev.Len)
	}
	for _, nm := range names {
		if re.MatchString(nm) {
			return
		}
	}
	t.Fatalf("no temp named .%s.shachar-tmp-<16 hex>; created: %q", filepath.Base(target), names)
}
