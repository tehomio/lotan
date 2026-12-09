package update

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/install"
)

// TestWriteRecordWritesThroughFspath fails if record.go carries its own
// temp-file write (the cheapest wrong implementation: a kept private copy).
func TestWriteRecordWritesThroughFspath(t *testing.T) {
	src, err := os.ReadFile("record.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, bad := range []string{"unix.Renameat(", "O_EXCL", "rand.Read(", "unix.Write(", ".Sync()",
		// "os.Mkdir(" with the paren: record.go legitimately calls os.MkdirAll (withRecordLock).
		"os.Rename(", "syscall.Rename", "unix.Rename(", "syscall.Write(", "syscall.Mkdir", "os.Mkdir(", "unix.Fsync(", "crypto/rand",
		"os.WriteFile(", "os.Create(", "os.OpenFile("} {
		if strings.Contains(s, bad) {
			t.Errorf("record.go contains %q: the record write must go through fspath.WriteFileAt", bad)
		}
	}
	if !strings.Contains(s, "fspath.WriteFileAt(") {
		t.Error(`record.go does not call "fspath.WriteFileAt("`)
	}
}

// TestWriteRecordMode: the record is exactly 0600 and leaves no temp file. The
// second write runs under umask 0277, where a plain create(0600) would leave
// 0400, so only an explicit chmod to 0600 passes.
func TestWriteRecordMode(t *testing.T) {
	dir := isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	installPayload(t, tg)
	mustRecord(t, tg, "1.0.0")
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })
	_, rerr := ReconcileRecorded(tg, "1.1.0", entries)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if got := recorded(t, tg); got != "1.1.0" {
		t.Fatalf("record = %q, want 1.1.0", got)
	}
	fi, err := os.Stat(filepath.Join(dir, RecordName(tg)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if p := fi.Mode().Perm(); p != 0o600 {
		t.Errorf("record mode = %o, want 600", p)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp residue %q", e.Name())
		}
	}
}
