package update

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/payload/archive"

	"github.com/tehomio/lotan/internal/install"
)

// refusalOnlyTarget is an installed scope whose one non-harness asset is a
// directory where a file belongs: install.Install refuses it and has nothing
// else to write.
func refusalOnlyTarget(t *testing.T) install.Target {
	t.Helper()
	isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	es := installPayload(t, tg)
	var victim string
	for _, e := range es {
		if !install.IsHarnessPath(e.Path) {
			victim = e.Path
			break
		}
	}
	if err := os.Remove(tg.Path(victim)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	return tg
}

// An init that writes nothing (refusal-only) never lowers a newer record:
// nothing was reconciled.
func TestInstallRecordedWritingNothingKeepsNewerRecord(t *testing.T) {
	tg := refusalOnlyTarget(t)
	forceRecord(t, tg, "2.0.0")
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InstallRecorded(tg, "1.3.0", entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Written) != 0 || len(rep.Refused) == 0 {
		t.Fatalf("fixture not refusal-only: written %v refused %v", rep.Written, rep.Refused)
	}
	if got := recorded(t, tg); got != "2.0.0" {
		t.Errorf("scope recorded %q, want 2.0.0 kept", got)
	}
}

// ... but it still raises an absent or older record, as init's no-op does.
func TestInstallRecordedWritingNothingRaisesOlderRecord(t *testing.T) {
	tg := refusalOnlyTarget(t)
	forceRecord(t, tg, "1.0.0")
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InstallRecorded(tg, "1.3.0", entries)
	if err != nil || len(rep.Written) != 0 {
		t.Fatalf("install: written %v, %v", rep.Written, err)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Errorf("scope recorded %q, want 1.3.0", got)
	}
}

// An init that wrote something records its own version even over a newer
// record, unchanged from the CLI reconcile.
func TestInstallRecordedThatWritesOverwritesNewerRecord(t *testing.T) {
	isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	forceRecord(t, tg, "2.0.0")
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InstallRecorded(tg, "1.3.0", entries)
	if err != nil || len(rep.Written) == 0 {
		t.Fatalf("install: written %v, %v", rep.Written, err)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Errorf("scope recorded %q, want 1.3.0", got)
	}
}

// An init that wrote nothing leaves a record equal to its version untouched —
// not even rewritten — whether
// through the no-op (RecordMatching) or a refusal-only InstallRecorded.
func TestWriteNothingInitDoesNotRewriteEqualRecord(t *testing.T) {
	cases := []struct {
		name   string
		target func(*testing.T) install.Target
		run    func(install.Target, []archive.Entry) error
	}{
		{"RecordMatching", func(t *testing.T) install.Target {
			isolateState(t)
			tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
			installPayload(t, tg)
			return tg
		}, func(tg install.Target, es []archive.Entry) error {
			return RecordMatching(tg, "1.3.0", es)
		}},
		{"InstallRecorded refusal-only", refusalOnlyTarget, func(tg install.Target, es []archive.Entry) error {
			rep, err := InstallRecorded(tg, "1.3.0", es)
			if err == nil && (len(rep.Written) != 0 || len(rep.Refused) == 0) {
				return fmt.Errorf("fixture not refusal-only: written %v refused %v", rep.Written, rep.Refused)
			}
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tg := c.target(t)
			all := []install.Target{tg}
			past := time.Now().Add(-time.Hour).Truncate(time.Second)
			for _, rt := range all {
				forceRecord(t, rt, "1.3.0")
				if err := os.Chtimes(recordFile(t, rt), past, past); err != nil {
					t.Fatal(err)
				}
			}
			entries, err := install.ExpectedEntries(tg)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.run(tg, entries); err != nil {
				t.Fatal(err)
			}
			for _, rt := range all {
				fi, err := os.Stat(recordFile(t, rt))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.ModTime().Equal(past) {
					t.Errorf("record %s rewritten (mtime %v, want %v)", rt.Root, fi.ModTime(), past)
				}
				if got := recorded(t, rt); got != "1.3.0" {
					t.Errorf("record %s = %q, want 1.3.0", rt.Root, got)
				}
			}
		})
	}
}

// recordFile is the path of tg's record file.
func recordFile(t *testing.T, tg install.Target) string {
	t.Helper()
	dir, err := RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, RecordName(tg)+".json")
}
