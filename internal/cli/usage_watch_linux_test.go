//go:build linux

package cli

import (
	"encoding/binary"
	"path/filepath"
	"syscall"
	"testing"
)

// watchUsageOpens reports, for the life of the test, every open or read of a
// child of dir that the kernel observed, as the child names, via inotify. It
// returns a drain that yields the names seen since the last call.
func watchUsageOpens(t *testing.T, dir string) func() []string {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, filepath.Clean(dir), syscall.IN_OPEN|syscall.IN_ACCESS); err != nil {
		t.Fatalf("inotify watch: %v", err)
	}
	return func() []string {
		var seen []string
		buf := make([]byte, 4096)
		for {
			n, err := syscall.Read(fd, buf)
			if err != nil || n <= 0 {
				return seen
			}
			for off := 0; off+syscall.SizeofInotifyEvent <= n; {
				// struct inotify_event: wd, mask, cookie, len (int32/uint32 each), then len name bytes.
				nameLen := int(binary.NativeEndian.Uint32(buf[off+12 : off+16]))
				name := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+nameLen]
				for i, b := range name {
					if b == 0 {
						name = name[:i]
						break
					}
				}
				if len(name) > 0 {
					seen = append(seen, string(name))
				}
				off += syscall.SizeofInotifyEvent + nameLen
			}
		}
	}
}
