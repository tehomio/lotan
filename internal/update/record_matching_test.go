package update

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestRecordMatching(t *testing.T) {
	newTarget := func(t *testing.T) (install.Target, []archive.Entry) {
		t.Helper()
		isolateState(t)
		tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
		installPayload(t, tg)
		entries, err := install.ExpectedEntries(tg)
		if err != nil {
			t.Fatal(err)
		}
		return tg, entries
	}
	t.Run("absent", func(t *testing.T) {
		tg, es := newTarget(t)
		if err := RecordMatching(tg, "1.3.0", es); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, tg); got != "1.3.0" {
			t.Fatalf("recorded %q", got)
		}
	})
	t.Run("older", func(t *testing.T) {
		tg, es := newTarget(t)
		mustRecord(t, tg, "1.0.0")
		if err := RecordMatching(tg, "1.3.0", es); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, tg); got != "1.3.0" {
			t.Fatalf("recorded %q", got)
		}
	})
	t.Run("newer", func(t *testing.T) {
		tg, es := newTarget(t)
		mustRecord(t, tg, "2.0.0")
		if err := RecordMatching(tg, "1.3.0", es); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, tg); got != "2.0.0" {
			t.Fatalf("recorded %q", got)
		}
	})
	t.Run("equal is not rewritten", func(t *testing.T) {
		tg, es := newTarget(t)
		mustRecord(t, tg, "1.3.0")
		dir, err := RecordDir()
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, RecordName(tg)+".json")
		old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
		if err := RecordMatching(tg, "1.3.0", es); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(f)
		if err != nil || !fi.ModTime().Equal(old) {
			t.Fatalf("record rewritten: %v %v", fi, err)
		}
	})
	t.Run("dev records nothing", func(t *testing.T) {
		tg, es := newTarget(t)
		if err := RecordMatching(tg, "dev", es); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, tg); got != "" {
			t.Fatalf("recorded %q", got)
		}
	})
	t.Run("modified asset records nothing", func(t *testing.T) {
		tg, es := newTarget(t)
		var victim string
		for _, e := range es {
			if !install.IsHarnessPath(e.Path) {
				victim = e.Path
				break
			}
		}
		if err := os.WriteFile(tg.Path(victim), []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RecordMatching(tg, "1.3.0", es); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t, tg); got != "" {
			t.Fatalf("recorded %q", got)
		}
	})
}

// forceRecord writes v as tg's record directly.
func forceRecord(t *testing.T, tg install.Target, v string) {
	t.Helper()
	pv, err := ParseVersion(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := withRecordLock(tg, func(dirFd int, file string) error {
		return writeRecord(dirFd, file, tg, pv)
	}); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, tg); got != v {
		t.Fatalf("record = %q, want %q", got, v)
	}
}
