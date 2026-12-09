//go:build linux

package fspath

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// openPathDir opens a fresh temp dir as an O_PATH descriptor, on which fsync itself fails.
func openPathDir(t *testing.T) (string, int) {
	t.Helper()
	dir := t.TempDir()
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return dir, fd
}

func TestWriteFileAtOPathDir(t *testing.T) {
	o := WriteOptions{Perm: 0o600, Temp: TempName{Infix: ".tmp-"}}
	t.Run("real fsync", func(t *testing.T) {
		dir, fd := openPathDir(t)
		if err := WriteFileAt(fd, "out.json", []byte("new"), o); err != nil {
			t.Fatal(err)
		}
		if got := readStr(t, filepath.Join(dir, "out.json")); got != "new" {
			t.Errorf("content = %q", got)
		}
	})
	t.Run("hook sees a readable descriptor", func(t *testing.T) {
		_, fd := openPathDir(t)
		calls := 0
		o := o
		o.DirFsync = func(f int) error {
			calls++
			if f == fd {
				t.Errorf("hook got dirFd itself")
			}
			flags, err := unix.FcntlInt(uintptr(f), unix.F_GETFL, 0)
			if err != nil {
				t.Fatal(err)
			}
			if flags&unix.O_PATH != 0 {
				t.Errorf("hook fd flags %#x include O_PATH", flags)
			}
			return nil
		}
		if err := WriteFileAt(fd, "out.json", []byte("new"), o); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Errorf("dir fsync calls = %d", calls)
		}
	})
}
