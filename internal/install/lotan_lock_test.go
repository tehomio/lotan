package install

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/payload/archive"
	"golang.org/x/sys/unix"
)

func TestLotanInstallWaitsForDestinationLock(t *testing.T) {
	pi := t.TempDir()
	fd, err := unix.Open(pi, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Close(fd); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()
	target := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}
	entries := []archive.Entry{{Path: ".shachar/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
	done := make(chan error, 1)
	go func() { _, err := Install(target, entries); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("install completed while destination locked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(pi, "extensions/lotan/index.js")); !os.IsNotExist(err) {
		t.Fatalf("premature write: %v", err)
	}
	if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install did not resume")
	}
	if _, err := os.Stat(filepath.Join(pi, "extensions/lotan/index.js")); err != nil {
		t.Fatal(err)
	}
}
